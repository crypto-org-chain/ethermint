// Copyright 2021 Evmos Foundation
// This file is part of Evmos' Ethermint library.
//
// The Ethermint library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The Ethermint library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the Ethermint library. If not, see https://github.com/evmos/ethermint/blob/main/LICENSE
package rpc

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/pkg/errors"
	"golang.org/x/net/netutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/rpc"

	"cosmossdk.io/log/v2"

	originutil "github.com/evmos/ethermint/internal/origin"
	rpcfilters "github.com/evmos/ethermint/rpc/namespaces/ethereum/eth/filters"
	"github.com/evmos/ethermint/rpc/stream"
	rpctypes "github.com/evmos/ethermint/rpc/types"
	"github.com/evmos/ethermint/server/config"
)

const (
	methodEthSubscribe   = "eth_subscribe"
	methodEthUnsubscribe = "eth_unsubscribe"
	// Blocked over WS: the proxy forwards serially and cannot cancel a call when the client
	// leaves, so a receipt wait would stall the connection and outlive the client.
	_methodEthSendRawTransactionSync = "eth_sendRawTransactionSync"

	errCodeInvalidRequest  = -32600
	_errCodeMethodNotFound = -32601

	_errMsgSyncOverWS = _methodEthSendRawTransactionSync + " is not supported over WebSocket; use HTTP"
)

// maxSubscriptionsPerConn bounds the number of concurrently active
// eth_subscribe subscriptions on a single WebSocket connection. Each
// subscription holds a per-connection entry and a streaming goroutine
const maxSubscriptionsPerConn = 500

const (
	// wsReadLimit matches go-ethereum's HTTP body limit, which every forwarded message must pass anyway.
	wsReadLimit = 5 << 20
	// wsWriteTimeout matches go-ethereum's RPC write timeout.
	wsWriteTimeout = 10 * time.Second
	wsPingInterval = 30 * time.Second
	// wsProxyMaxIdleConns stays small: idle forwarding conns count against the HTTP max-open-connections.
	wsProxyMaxIdleConns  = 16
	wsProxyTimeoutMargin = time.Second
)

type WebsocketsServer interface {
	Start() error
	// Stop gracefully shuts the server down, respecting the context deadline.
	Stop(ctx context.Context) error
}

type SubscriptionResponseJSON struct {
	Jsonrpc string      `json:"jsonrpc"`
	Result  interface{} `json:"result"`
	ID      float64     `json:"id"`
}

type SubscriptionNotification struct {
	Jsonrpc string              `json:"jsonrpc"`
	Method  string              `json:"method"`
	Params  *SubscriptionResult `json:"params"`
}

type SubscriptionResult struct {
	Subscription rpc.ID      `json:"subscription"`
	Result       interface{} `json:"result"`
}

type ErrorResponseJSON struct {
	Jsonrpc string            `json:"jsonrpc"`
	Error   *ErrorMessageJSON `json:"error"`
	ID      *big.Int          `json:"id"`
}

type ErrorMessageJSON struct {
	Code    *big.Int `json:"code"`
	Message string   `json:"message"`
}

type websocketsServer struct {
	rpcAddr  string // listen address of rest-server
	wsAddr   string // listen address of ws server
	certFile string
	keyFile  string
	api      *pubSubAPI
	logger   log.Logger
	httpSrv  *http.Server

	readHeaderTimeout time.Duration
	maxOpenConns      int
	proxy             *http.Client
	// Zero disables the write deadline or the pings and idle read deadline.
	writeTimeout time.Duration
	pingInterval time.Duration

	wsOriginAllowAll bool
	wsOrigins        map[string]struct{}
	allowedAPIs      map[string]struct{}
}

func NewWebsocketsServer(
	ctx context.Context, clientCtx client.Context, logger log.Logger, stream *stream.RPCStream, cfg *config.Config,
) WebsocketsServer {
	logger = logger.With("api", "websocket-server")
	allowAll, origins, errs := originutil.BuildAllowlist(cfg.JSONRPC.WsOrigins)
	if len(errs) > 0 {
		// Config validation in JSONRPCConfig.Validate() should prevent this.
		// Reaching here means validation was bypassed; panic rather than silently
		// starting with a partial or empty allowlist.
		panic(fmt.Sprintf("invalid websocket origin allowlist: %v", errs))
	}

	return &websocketsServer{
		rpcAddr:           cfg.JSONRPC.Address,
		wsAddr:            cfg.JSONRPC.WsAddress,
		certFile:          cfg.TLS.CertificatePath,
		keyFile:           cfg.TLS.KeyPath,
		api:               newPubSubAPI(ctx, clientCtx, logger, stream),
		logger:            logger,
		readHeaderTimeout: cfg.JSONRPC.HTTPTimeout,
		maxOpenConns:      cfg.JSONRPC.MaxOpenConnections,
		proxy:             newProxyClient(cfg.JSONRPC.HTTPTimeout),
		writeTimeout:      wsWriteTimeout,
		pingInterval:      wsPingInterval,
		wsOriginAllowAll:  allowAll,
		wsOrigins:         origins,
		allowedAPIs:       buildAllowedAPIs(cfg.JSONRPC.API),
	}
}

func (s *websocketsServer) Start() error {
	ws := mux.NewRouter()
	ws.Handle("/", s)

	// bind synchronously so a startup failure reaches the caller instead of a log line
	ln, err := net.Listen("tcp", s.wsAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s for WS: %w", s.wsAddr, err)
	}
	if s.maxOpenConns > 0 {
		ln = netutil.LimitListener(ln, s.maxOpenConns)
	}

	s.httpSrv = &http.Server{Handler: ws, ReadHeaderTimeout: s.readHeaderTimeout}

	serveTLS := s.certFile != "" && s.keyFile != ""
	if serveTLS {
		// load the keypair here so a bad cert/key surfaces to the caller, not the goroutine
		cert, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("failed to load WS TLS keypair: %w", err)
		}
		s.httpSrv.TLSConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}

	go func() {
		var err error
		if serveTLS {
			err = s.httpSrv.ServeTLS(ln, "", "") // certs already in TLSConfig
		} else {
			err = s.httpSrv.Serve(ln)
		}
		// both are expected on shutdown, not real errors
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.logger.Error("failed to serve WS", "error", err.Error())
		}
	}()
	return nil
}

// Stop is safe to call before Start (no-op) or after the server has stopped.
func (s *websocketsServer) Stop(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	err := s.httpSrv.Shutdown(ctx)
	if s.proxy != nil {
		s.proxy.CloseIdleConnections()
	}
	return err
}

func (s *websocketsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return s.isOriginAllowed(r.Header.Get("Origin"))
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Debug("websocket upgrade failed", "error", err.Error())
		return
	}
	conn.SetReadLimit(wsReadLimit)

	wc := &wsConn{
		mux:          new(sync.Mutex),
		conn:         conn,
		writeTimeout: s.writeTimeout,
	}
	if s.pingInterval <= 0 {
		s.readLoop(wc)
		return
	}

	// A pong is due before the next ping, so a peer that stops answering is dropped.
	wc.readTimeout = 2 * s.pingInterval
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wc.readTimeout))
	})
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { s.pingLoop(wc, done) })
	defer wg.Wait()
	defer close(done)
	s.readLoop(wc)
}

func (s *websocketsServer) pingLoop(wsConn *wsConn, done <-chan struct{}) {
	ticker := time.NewTicker(s.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if err := wsConn.WritePing(); err != nil {
				_ = wsConn.Close()
				return
			}
		}
	}
}

func (s *websocketsServer) sendErrResponse(wsConn *wsConn, msg string) {
	s.sendErr(wsConn, nil, errCodeInvalidRequest, msg)
}

func (s *websocketsServer) sendErrResponseWithID(wsConn *wsConn, id float64, msg string) {
	s.sendErr(wsConn, bigID(id), errCodeInvalidRequest, msg)
}

func (s *websocketsServer) sendErr(wsConn *wsConn, id *big.Int, code int, msg string) {
	res := &ErrorResponseJSON{
		Jsonrpc: "2.0",
		Error: &ErrorMessageJSON{
			Code:    big.NewInt(int64(code)),
			Message: msg,
		},
		ID: id,
	}

	_ = wsConn.WriteJSON(res)
}

// bigID is exact for any integral id; readLoop rejects ids that are not integers.
// NaN and ±Inf map to nil (a null id) rather than panicking in big.Float.
func bigID(id float64) *big.Int {
	if math.IsNaN(id) {
		return nil
	}
	n, _ := new(big.Float).SetFloat64(id).Int(nil)
	return n
}

// errCode keeps the JSON-RPC code an error carries, so WS clients see the same code as HTTP ones.
func errCode(err error) int {
	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.ErrorCode()
	}
	return errCodeInvalidRequest
}

type wsConn struct {
	conn *websocket.Conn
	mux  *sync.Mutex
	// Zero disables the deadline.
	writeTimeout time.Duration
	readTimeout  time.Duration
}

// WriteJSON fails once a peer stops reading for writeTimeout, which releases the lock for other writers.
func (w *wsConn) WriteJSON(v interface{}) error {
	w.mux.Lock()
	defer w.mux.Unlock()

	if err := w.conn.SetWriteDeadline(w.deadline(w.writeTimeout)); err != nil {
		return err
	}
	if err := w.conn.WriteJSON(v); err != nil {
		// gorilla keeps failing every later write, so drop the peer instead of serving it blind.
		_ = w.Close()
		return err
	}
	return nil
}

// WritePing needs no lock: gorilla allows WriteControl concurrently with other writes.
func (w *wsConn) WritePing() error {
	return w.conn.WriteControl(websocket.PingMessage, nil, w.deadline(w.writeTimeout))
}

func (w *wsConn) deadline(timeout time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	return time.Now().Add(timeout)
}

// Close needs no lock: gorilla allows Close concurrently with writes, and it unblocks a stuck writer.
func (w *wsConn) Close() error {
	return w.conn.Close()
}

// ReadMessage is not protected by the write mutex. The idle deadline restarts here rather than
// running while a request is handled, since requests are handled one at a time.
func (w *wsConn) ReadMessage() (messageType int, p []byte, err error) {
	if err := w.conn.SetReadDeadline(w.deadline(w.readTimeout)); err != nil {
		return 0, nil, err
	}
	return w.conn.ReadMessage()
}

func (s *websocketsServer) readLoop(wsConn *wsConn) {
	// subscriptions of current connection
	subscriptions := make(map[rpc.ID]context.CancelFunc)
	defer func() {
		// cancel all subscriptions when connection closed
		for _, unsubFn := range subscriptions {
			unsubFn()
		}
	}()

	for {
		_, mb, err := wsConn.ReadMessage()
		if err != nil {
			_ = wsConn.Close()
			s.logger.Error("read message error, breaking read loop", "error", err.Error())
			return
		}

		if isBatch(mb) {
			var rejected []json.RawMessage
			mb, rejected = filterBatch(mb, s.rejectionFor)
			if err := s.sendBatchResponse(wsConn, mb, rejected); err != nil {
				s.sendErrResponse(wsConn, err.Error())
			}
			continue
		}

		if err = json.Unmarshal(mb, new(json.RawMessage)); err != nil {
			s.sendErrResponse(wsConn, err.Error())
			continue
		}
		// Parsed once, the way the RPC server does, so the method checked, the method
		// dispatched and the id and params it uses all agree.
		msg, ok := parseWSRequest(mb)
		if !ok || msg.Method == "" {
			// Not an object or no string method: let the RPC server produce the error.
			if err := s.tcpGetAndSendResponse(wsConn, mb); err != nil {
				s.sendErrResponse(wsConn, err.Error())
			}
			continue
		}
		if r, ok := s.rejectionFor(msg.Method); ok {
			if res := r.response(msg.ID); res != nil {
				_ = wsConn.WriteJSON(res)
			}
			continue
		}
		method := msg.Method

		connID, err := parseConnID(msg.ID)
		if err != nil {
			s.sendErrResponse(wsConn, err.Error())
			continue
		}
		// Also rejects NaN; non-integer ids could not be echoed back exactly.
		if math.IsInf(connID, 0) || connID != math.Trunc(connID) {
			s.sendErrResponse(wsConn, "connection ID must be an integer")
			continue
		}

		switch method {
		case methodEthSubscribe:
			params, ok := s.getParamsAndCheckValid(msg.Params, wsConn, connID)
			if !ok {
				continue
			}

			if len(subscriptions) >= maxSubscriptionsPerConn {
				s.sendErrResponseWithID(wsConn, connID, fmt.Sprintf(
					"subscription limit reached: max %d active subscriptions per connection", maxSubscriptionsPerConn))
				continue
			}

			subID := rpc.NewID()
			unsubFn, err := s.api.subscribe(wsConn, subID, params)
			if err != nil {
				s.sendErr(wsConn, bigID(connID), errCode(err), err.Error())
				continue
			}
			subscriptions[subID] = unsubFn

			res := &SubscriptionResponseJSON{
				Jsonrpc: "2.0",
				ID:      connID,
				Result:  subID,
			}

			if err := wsConn.WriteJSON(res); err != nil {
				break
			}
		case methodEthUnsubscribe:
			params, ok := s.getParamsAndCheckValid(msg.Params, wsConn, connID)
			if !ok {
				continue
			}

			id, ok := params[0].(string)
			if !ok {
				s.sendErrResponseWithID(wsConn, connID, "invalid parameters")
				continue
			}

			subID := rpc.ID(id)
			unsubFn, ok := subscriptions[subID]
			if ok {
				delete(subscriptions, subID)
				unsubFn()
			}

			res := &SubscriptionResponseJSON{
				Jsonrpc: "2.0",
				ID:      connID,
				Result:  ok,
			}

			if err := wsConn.WriteJSON(res); err != nil {
				break
			}
		default:
			// otherwise, call the usual rpc server to respond
			if err := s.tcpGetAndSendResponse(wsConn, mb); err != nil {
				s.sendErrResponseWithID(wsConn, connID, err.Error())
			}
		}
	}
}

func buildAllowedAPIs(apis []string) map[string]struct{} {
	if len(apis) == 0 {
		return nil
	}

	allowed := make(map[string]struct{}, len(apis))
	for _, api := range apis {
		trimmed := strings.TrimSpace(api)
		if trimmed == "" {
			continue
		}
		allowed[strings.ToLower(trimmed)] = struct{}{}
	}

	return allowed
}

func filterBatch(raw []byte, reject func(method string) (rejection, bool)) ([]byte, []json.RawMessage) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		// Unparseable or empty batch: let the RPC server produce the error.
		return raw, nil
	}

	kept := make([]json.RawMessage, 0, len(items))
	var rejected []json.RawMessage
	for _, item := range items {
		if req, ok := parseWSRequest(item); ok {
			if r, ok := reject(req.Method); ok {
				if res := r.response(req.ID); res != nil {
					rejected = append(rejected, res)
				}
				continue
			}
		}
		kept = append(kept, item)
	}

	if len(kept) == len(items) {
		return raw, nil
	}
	if len(kept) == 0 {
		return nil, rejected
	}
	marshaled, err := json.Marshal(kept)
	if err != nil {
		// Fail closed rather than forwarding rejected methods.
		return nil, rejected
	}
	return marshaled, rejected
}

type wsRequest struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// parseWSRequest must match go-ethereum's rpc fillMessage, or a request could be checked as one
// method and run as another: exact keys after unescaping, last wins, non-string method ignored.
func parseWSRequest(raw []byte) (wsRequest, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return wsRequest{}, false
	}
	var req wsRequest
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return wsRequest{}, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return wsRequest{}, false
		}
		switch keyTok {
		case "id":
			req.ID = value
		case "method":
			_ = json.Unmarshal(value, &req.Method)
		case "params":
			req.Params = value
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return wsRequest{}, false
	}
	return req, true
}

// rejectionErrorJSON echoes the request id verbatim, so string and numeric ids
// both round-trip unchanged.
type rejectionErrorJSON struct {
	Jsonrpc string            `json:"jsonrpc"`
	Error   *ErrorMessageJSON `json:"error"`
	ID      json.RawMessage   `json:"id"`
}

type rejection struct {
	code int
	msg  string
}

func (s *websocketsServer) rejectionFor(method string) (rejection, bool) {
	switch {
	case method == _methodEthSendRawTransactionSync:
		return rejection{code: _errCodeMethodNotFound, msg: _errMsgSyncOverWS}, true
	case (method == methodEthSubscribe || method == methodEthUnsubscribe) && !s.namespaceAllowed("eth"):
		return rejection{code: errCodeInvalidRequest, msg: "eth namespace is disabled"}, true
	}
	return rejection{}, false
}

// response returns nil for notifications; like geth, only a missing id marks one, so "id":null is answered.
func (r rejection) response(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return nil
	}
	res, err := json.Marshal(rejectionErrorJSON{
		Jsonrpc: "2.0",
		Error:   &ErrorMessageJSON{Code: big.NewInt(int64(r.code)), Message: r.msg},
		ID:      id,
	})
	if err != nil {
		return nil
	}
	return res
}

// sendBatchResponse forwards the remaining batch items and writes a single array
// holding their responses plus the rejections, so clients can match every id.
func (s *websocketsServer) sendBatchResponse(wsConn *wsConn, mb []byte, rejected []json.RawMessage) error {
	if mb == nil {
		if len(rejected) == 0 {
			return nil
		}
		return wsConn.WriteJSON(rejected)
	}
	body, err := s.tcpGetResponse(mb)
	if err != nil {
		// The caller reports err without an id; the rejections still answer their ids.
		if len(rejected) > 0 {
			_ = wsConn.WriteJSON(rejected)
		}
		return err
	}
	if len(body) == 0 {
		// Every forwarded item was a notification, so the server sent no response.
		if len(rejected) == 0 {
			return nil
		}
		return wsConn.WriteJSON(rejected)
	}
	if len(rejected) == 0 {
		return wsConn.WriteJSON(body)
	}
	responses := make([]json.RawMessage, 0, len(rejected))
	if err := json.Unmarshal(body, &responses); err != nil {
		// The server rejected the whole batch with one error object; that answers it.
		return wsConn.WriteJSON(body)
	}
	return wsConn.WriteJSON(append(responses, rejected...))
}

func parseConnID(raw json.RawMessage) (float64, error) {
	// Unmarshal treats null as a no-op, which would silently yield id 0.
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, errors.New("invalid type for connection ID")
	}
	var num float64
	if err := json.Unmarshal(raw, &num); err == nil {
		return num, nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return 0, errors.New("invalid type for connection ID")
	}
	num, err := strconv.ParseFloat(str, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid connection ID %q: %w", str, err)
	}
	return num, nil
}

func (s *websocketsServer) isOriginAllowed(origin string) bool {
	return originutil.IsAllowed(origin, s.wsOriginAllowAll, s.wsOrigins)
}

func (s *websocketsServer) namespaceAllowed(namespace string) bool {
	if len(s.allowedAPIs) == 0 {
		return false
	}
	_, ok := s.allowedAPIs[strings.ToLower(namespace)]
	return ok
}

// getParamsAndCheckValid replies with an error carrying the request id when params are missing or empty.
func (s *websocketsServer) getParamsAndCheckValid(raw json.RawMessage, wsConn *wsConn, id float64) ([]interface{}, bool) {
	var params []interface{}
	if err := json.Unmarshal(raw, &params); err != nil || params == nil {
		s.sendErrResponseWithID(wsConn, id, "invalid parameters")
		return nil, false
	}

	if len(params) == 0 {
		s.sendErrResponseWithID(wsConn, id, "empty parameters")
		return nil, false
	}

	return params, true
}

// tcpGetAndSendResponse connects to the rest-server over tcp, posts a JSON-RPC request, and sends the response
// to the client over websockets
func (s *websocketsServer) tcpGetAndSendResponse(wsConn *wsConn, mb []byte) error {
	body, err := s.tcpGetResponse(mb)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("failed to unmarshal rest-server response")
	}
	return wsConn.WriteJSON(body)
}

// newProxyClient forwards to this node's own JSON-RPC server; a zero timeout waits forever,
// matching http-timeout.
func newProxyClient(timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = wsProxyMaxIdleConns
	if timeout > 0 {
		// Outlast the server's own deadline, so its last-moment reply (such as a sync tx's hash) still arrives.
		timeout += wsProxyTimeoutMargin
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

func (s *websocketsServer) tcpGetResponse(mb []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(context.Background(), "POST", "http://"+s.rpcAddr, bytes.NewBuffer(mb))
	if err != nil {
		return nil, errors.Wrap(err, "Could not build request")
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := s.proxy.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "Could not perform request")
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Wrap(err, "could not read body from response")
	}

	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, nil
	}
	if !json.Valid(body) {
		return nil, errors.New("failed to unmarshal rest-server response")
	}
	return body, nil
}

// pubSubAPI is the eth_ prefixed set of APIs in the Web3 JSON-RPC spec
type pubSubAPI struct {
	events        *stream.RPCStream
	logger        log.Logger
	clientCtx     client.Context
	cancelContext context.Context
}

// newPubSubAPI creates an instance of the ethereum PubSub API.
func newPubSubAPI(ctx context.Context, clientCtx client.Context, logger log.Logger, stream *stream.RPCStream) *pubSubAPI {
	logger = logger.With("module", "websocket-client")
	return &pubSubAPI{
		events:        stream,
		logger:        logger,
		clientCtx:     clientCtx,
		cancelContext: ctx,
	}
}

func (api *pubSubAPI) subscribe(wsConn *wsConn, subID rpc.ID, params []interface{}) (context.CancelFunc, error) {
	method, ok := params[0].(string)
	if !ok {
		return nil, errors.New("invalid parameters")
	}

	switch method {
	case "newHeads":
		// TODO: handle extra params
		return api.subscribeNewHeads(wsConn, subID)
	case "logs":
		if len(params) > 1 {
			return api.subscribeLogs(wsConn, subID, params[1])
		}
		return api.subscribeLogs(wsConn, subID, nil)
	case "newPendingTransactions":
		return api.subscribePendingTransactions(wsConn, subID)
	case "syncing":
		return api.subscribeSyncing(wsConn, subID)
	default:
		return nil, errors.Errorf("unsupported method %s", method)
	}
}

// https://github.com/ethereum/go-ethereum/blob/release/1.11/core/types/gen_header_json.go#L18
type Header struct {
	ParentHash common.Hash `json:"parentHash"       gencodec:"required"`
	UncleHash  common.Hash `json:"sha3Uncles"       gencodec:"required"`
	// update string avoid lost checksumed miner after MarshalText
	Coinbase         string              `json:"miner"`
	Root             common.Hash         `json:"stateRoot"        gencodec:"required"`
	TxHash           common.Hash         `json:"transactionsRoot" gencodec:"required"`
	ReceiptHash      common.Hash         `json:"receiptsRoot"     gencodec:"required"`
	Bloom            ethtypes.Bloom      `json:"logsBloom"        gencodec:"required"`
	Difficulty       *hexutil.Big        `json:"difficulty"       gencodec:"required"`
	Number           *hexutil.Big        `json:"number"           gencodec:"required"`
	GasLimit         hexutil.Uint64      `json:"gasLimit"         gencodec:"required"`
	GasUsed          hexutil.Uint64      `json:"gasUsed"          gencodec:"required"`
	Time             hexutil.Uint64      `json:"timestamp"        gencodec:"required"`
	TimestampMs      *hexutil.Uint64     `json:"timestampMs,omitempty"`
	Extra            hexutil.Bytes       `json:"extraData"        gencodec:"required"`
	MixDigest        common.Hash         `json:"mixHash"`
	Nonce            ethtypes.BlockNonce `json:"nonce"`
	BaseFee          *hexutil.Big        `json:"baseFeePerGas" rlp:"optional"`
	WithdrawalsHash  *common.Hash        `json:"withdrawalsRoot,omitempty" rlp:"optional"`
	BlobGasUsed      *hexutil.Uint64     `json:"blobGasUsed,omitempty" rlp:"optional"`
	ExcessBlobGas    *hexutil.Uint64     `json:"excessBlobGas,omitempty" rlp:"optional"`
	ParentBeaconRoot *common.Hash        `json:"parentBeaconBlockRoot,omitempty" rlp:"optional"`
	RequestsHash     *common.Hash        `json:"requestsHash,omitempty" rlp:"optional"`
	// overwrite rlpHash
	Hash common.Hash `json:"hash"`
}

func (api *pubSubAPI) subscribeNewHeads(wsConn *wsConn, subID rpc.ID) (context.CancelFunc, error) {
	headerStream, err := api.events.TryHeaderStream()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(api.cancelContext)

	//nolint: errcheck
	go headerStream.Subscribe(ctx, func(headers []stream.RPCHeader, _ int) error {
		for _, header := range headers {
			h := header.EthHeader
			var enc Header
			enc.ParentHash = h.ParentHash
			enc.UncleHash = h.UncleHash
			enc.Coinbase = h.Coinbase.Hex()
			enc.Root = h.Root
			enc.TxHash = h.TxHash
			enc.ReceiptHash = h.ReceiptHash
			enc.Bloom = h.Bloom
			enc.Difficulty = (*hexutil.Big)(h.Difficulty)
			enc.Number = (*hexutil.Big)(h.Number)
			enc.GasLimit = hexutil.Uint64(h.GasLimit)
			enc.GasUsed = hexutil.Uint64(h.GasUsed)
			enc.Time = hexutil.Uint64(h.Time)
			enc.TimestampMs = header.TimestampMs
			enc.Extra = h.Extra
			enc.MixDigest = h.MixDigest
			enc.Nonce = h.Nonce
			enc.BaseFee = (*hexutil.Big)(h.BaseFee)
			enc.WithdrawalsHash = h.WithdrawalsHash
			if h.BlobGasUsed != nil {
				bgu := hexutil.Uint64(*h.BlobGasUsed)
				enc.BlobGasUsed = &bgu
			}
			if h.ExcessBlobGas != nil {
				ebg := hexutil.Uint64(*h.ExcessBlobGas)
				enc.ExcessBlobGas = &ebg
			}
			enc.ParentBeaconRoot = h.ParentBeaconRoot
			enc.RequestsHash = h.RequestsHash
			enc.Hash = header.Hash
			// write to ws conn
			res := &SubscriptionNotification{
				Jsonrpc: "2.0",
				Method:  "eth_subscription",
				Params: &SubscriptionResult{
					Subscription: subID,
					Result:       enc,
				},
			}

			if err := wsConn.WriteJSON(res); err != nil {
				api.logger.Error("error writing header, will drop peer", "error", err.Error())

				try(func() {
					if err != websocket.ErrCloseSent {
						_ = wsConn.Close()
					}
				}, api.logger, "closing websocket peer sub")
				return err
			}
		}
		return nil
	})

	return cancel, nil
}

func try(fn func(), l log.Logger, desc string) {
	defer func() {
		if x := recover(); x != nil {
			if err, ok := x.(error); ok {
				// debug.PrintStack()
				l.Debug("panic during "+desc, "error", err.Error())
				return
			}

			l.Debug(fmt.Sprintf("panic during %s: %+v", desc, x))
			return
		}
	}()

	fn()
}

func (api *pubSubAPI) subscribeLogs(wsConn *wsConn, subID rpc.ID, extra interface{}) (context.CancelFunc, error) {
	crit := filters.FilterCriteria{}

	if extra != nil {
		params, ok := extra.(map[string]interface{})
		if !ok {
			err := errors.New("invalid criteria")
			api.logger.Debug("invalid criteria", "type", fmt.Sprintf("%T", extra))
			return nil, err
		}

		if params["address"] != nil {
			switch address := params["address"].(type) {
			case string:
				crit.Addresses = []common.Address{common.HexToAddress(address)}
			case []interface{}:
				for _, addr := range address {
					address, ok := addr.(string)
					if !ok {
						return nil, errors.New("invalid address")
					}

					crit.Addresses = append(crit.Addresses, common.HexToAddress(address))
				}
			default:
				return nil, errors.New("invalid addresses; must be address or array of addresses")
			}
		}

		if params["topics"] != nil {
			topics, ok := params["topics"].([]interface{})
			if !ok {
				err := errors.Errorf("invalid topics: %s", topics)
				api.logger.Error("invalid topics", "type", fmt.Sprintf("%T", topics))
				return nil, err
			}

			crit.Topics = make([][]common.Hash, len(topics))

			addCritTopic := func(topicIdx int, topic interface{}) error {
				tstr, ok := topic.(string)
				if !ok {
					err := errors.Errorf("invalid topic: %s", topic)
					api.logger.Error("invalid topic", "type", fmt.Sprintf("%T", topic))
					return err
				}

				crit.Topics[topicIdx] = []common.Hash{common.HexToHash(tstr)}
				return nil
			}

			for topicIdx, subtopics := range topics {
				if subtopics == nil {
					continue
				}

				// in case we don't have list, but a single topic value
				if topic, ok := subtopics.(string); ok {
					if err := addCritTopic(topicIdx, topic); err != nil {
						return nil, err
					}

					continue
				}

				// in case we actually have a list of subtopics
				subtopicsList, ok := subtopics.([]interface{})
				if !ok {
					err := errors.New("invalid subtopics")
					api.logger.Error("invalid subtopic", "type", fmt.Sprintf("%T", subtopics))
					return nil, err
				}

				subtopicsCollect := make([]common.Hash, len(subtopicsList))
				for idx, subtopic := range subtopicsList {
					tstr, ok := subtopic.(string)
					if !ok {
						err := errors.Errorf("invalid subtopic: %s", subtopic)
						api.logger.Error("invalid subtopic", "type", fmt.Sprintf("%T", subtopic))
						return nil, err
					}

					subtopicsCollect[idx] = common.HexToHash(tstr)
				}

				crit.Topics[topicIdx] = subtopicsCollect
			}
		}
	}

	if err := rpcfilters.ValidateCriteria(crit); err != nil {
		return nil, err
	}

	logStream, err := api.events.TryLogStream()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(api.cancelContext)
	//nolint: errcheck
	go logStream.Subscribe(ctx, func(txLogs []*rpctypes.RPCLog, _ int) error {
		logs := rpcfilters.FilterLogs(txLogs, crit.FromBlock, crit.ToBlock, crit.Addresses, crit.Topics)
		if len(logs) == 0 {
			return nil
		}

		for _, ethLog := range logs {
			res := &SubscriptionNotification{
				Jsonrpc: "2.0",
				Method:  "eth_subscription",
				Params: &SubscriptionResult{
					Subscription: subID,
					Result:       ethLog,
				},
			}

			err := wsConn.WriteJSON(res)
			if err != nil {
				api.logger.Error("error writing header, will drop peer", "error", err.Error())
				try(func() {
					if err != websocket.ErrCloseSent {
						_ = wsConn.Close()
					}
				}, api.logger, "closing websocket peer sub")

				return err
			}
		}
		return nil
	})

	return cancel, nil
}

func (api *pubSubAPI) subscribePendingTransactions(wsConn *wsConn, subID rpc.ID) (context.CancelFunc, error) {
	ctx, cancel := context.WithCancel(api.cancelContext)
	//nolint: errcheck
	go api.events.PendingTxStream().Subscribe(ctx, func(items []common.Hash, _ int) error {
		for _, hash := range items {
			// write to ws conn
			res := &SubscriptionNotification{
				Jsonrpc: "2.0",
				Method:  "eth_subscription",
				Params: &SubscriptionResult{
					Subscription: subID,
					Result:       hash,
				},
			}

			err := wsConn.WriteJSON(res)
			if err != nil {
				api.logger.Debug("error writing header, will drop peer", "error", err.Error())

				try(func() {
					if err != websocket.ErrCloseSent {
						_ = wsConn.Close()
					}
				}, api.logger, "closing websocket peer sub")
				return err
			}
		}
		return nil
	})

	return cancel, nil
}

func (api *pubSubAPI) subscribeSyncing(_ *wsConn, _ rpc.ID) (context.CancelFunc, error) {
	return nil, errors.New("syncing subscription is not implemented")
}

// copy from github.com/ethereum/go-ethereum/rpc/json.go
// isBatch returns true when the first non-whitespace characters is '['
func isBatch(raw []byte) bool {
	for _, c := range raw {
		// skip insignificant whitespace (http://www.ietf.org/rfc/rfc4627.txt)
		if c == 0x20 || c == 0x09 || c == 0x0a || c == 0x0d {
			continue
		}
		return c == '['
	}
	return false
}
