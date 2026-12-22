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
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// wsReadLimit matches go-ethereum's HTTP body limit, which every forwarded message must pass anyway.
	wsReadLimit = 5 << 20
	// wsWriteTimeout matches go-ethereum's RPC write timeout.
	wsWriteTimeout = 10 * time.Second
	wsPingInterval = 30 * time.Second
	// wsProxyMaxIdleConns stays small: idle forwarding conns count against the HTTP max-open-connections.
	wsProxyMaxIdleConns  = 16
	wsProxyTimeoutMargin = time.Second
	// The dial and idle values match http.DefaultTransport.
	wsProxyDialTimeout     = 30 * time.Second
	wsProxyIdleConnTimeout = 90 * time.Second
)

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

type wsConn struct {
	conn         *websocket.Conn
	mux          *sync.Mutex
	writeTimeout time.Duration
	readTimeout  time.Duration
}

// WriteJSON fails once a peer stops reading for writeTimeout, which releases the lock for other writers.
func (w *wsConn) WriteJSON(v interface{}) error {
	w.mux.Lock()
	defer w.mux.Unlock()

	if err := w.conn.SetWriteDeadline(time.Now().Add(w.writeTimeout)); err != nil {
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
	return w.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(w.writeTimeout))
}

// Close takes no lock, since WriteJSON calls it holding the lock; gorilla allows it during a write and it unblocks the writer.
func (w *wsConn) Close() error {
	return w.conn.Close()
}

// ReadMessage is not protected by the write mutex. The idle deadline restarts here rather than
// running while a request is handled, since requests are handled one at a time.
func (w *wsConn) ReadMessage() (messageType int, p []byte, err error) {
	if err := w.conn.SetReadDeadline(time.Now().Add(w.readTimeout)); err != nil {
		return 0, nil, err
	}
	return w.conn.ReadMessage()
}

// newProxyClient forwards to this node's own JSON-RPC server; a zero timeout waits forever,
// matching http-timeout.
func newProxyClient(timeout time.Duration, maxOpenConns int) *http.Client {
	idle := proxyIdleConns(maxOpenConns)
	// Not cloned from http.DefaultTransport, which an app may replace; no Proxy, since this targets the local node.
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: wsProxyDialTimeout, KeepAlive: wsProxyDialTimeout}).DialContext,
		MaxIdleConns:        idle,
		MaxIdleConnsPerHost: idle,
		// A zero MaxIdleConnsPerHost means the default of 2, so turn keep-alives off to keep none.
		DisableKeepAlives: idle == 0,
		IdleConnTimeout:   wsProxyIdleConnTimeout,
	}
	if timeout > 0 {
		// Outlast the server's own deadline, so its last-moment reply (such as a sync tx's hash) still arrives.
		timeout += wsProxyTimeoutMargin
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// Idle forwarding conns hold HTTP listener slots, so keep at most half of max-open-connections idle.
func proxyIdleConns(maxOpenConns int) int {
	if maxOpenConns <= 0 {
		return wsProxyMaxIdleConns
	}
	return min(wsProxyMaxIdleConns, maxOpenConns/2)
}
