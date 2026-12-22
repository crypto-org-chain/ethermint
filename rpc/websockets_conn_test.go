package rpc

import (
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/evmos/ethermint/rpc/stream"
)

func countServing(s *websocketsServer) (http.Handler, *atomic.Int32) {
	serving := new(atomic.Int32)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.Add(1)
		defer serving.Add(-1)
		s.ServeHTTP(w, r)
	}), serving
}

func TestServeHTTP_ReadLimit(t *testing.T) {
	tests := []struct {
		name      string
		send      func(t *testing.T, conn *websocket.Conn)
		wantClose bool
	}{
		{
			name: "message at the limit is answered",
			send: func(t *testing.T, conn *websocket.Conn) {
				prefix, suffix := `{"jsonrpc":"2.0","id":1,"method":"eth_unsubscribe","params":["`, `"]}`
				msg := prefix + strings.Repeat("a", wsReadLimit-len(prefix)-len(suffix)) + suffix
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(msg)))
			},
		},
		{
			name: "message over the limit closes with 1009",
			// Only the frame header goes out: unread payload on the server would turn its close into a reset.
			send: func(t *testing.T, conn *websocket.Conn) {
				// Final text frame, masked, 64-bit length, zero mask key.
				header := []byte{0x81, 0x80 | 127, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
				binary.BigEndian.PutUint64(header[2:10], wsReadLimit+1)
				_, err := conn.UnderlyingConn().Write(header)
				require.NoError(t, err)
			},
			wantClose: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialTestWS(t, newTestServer(nil))
			tc.send(t, conn)

			var res struct {
				Result *bool `json:"result"`
			}
			err := conn.ReadJSON(&res)
			if tc.wantClose {
				require.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, res.Result)
			require.False(t, *res.Result)
		})
	}
}

func TestServeHTTP_StalledSubscriberIsDropped(t *testing.T) {
	const clients = 4
	events := stream.NewRPCStreams(nil, log.NewNopLogger(), nil, nil)
	s := newTestServer(events)
	s.writeTimeout = 200 * time.Millisecond
	handler, serving := countServing(s)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	for range clients {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.WriteMessage(websocket.TextMessage,
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newPendingTransactions"]}`)))
		var res SubscriptionResponseJSON
		require.NoError(t, conn.ReadJSON(&res))
	}
	require.EqualValues(t, clients, serving.Load())

	// The clients never read again: keep publishing until their socket buffers fill and the writes time out.
	var next int64
	require.Eventually(t, func() bool {
		for range 4096 {
			next++
			events.ListenPendingTx(common.BigToHash(big.NewInt(next)))
		}
		return serving.Load() == 0
	}, 20*time.Second, 20*time.Millisecond, "connections of clients that stopped reading were not dropped")
}

func TestServeHTTP_PingPong(t *testing.T) {
	tests := []struct {
		name        string
		answerPings bool
	}{
		{"peer answering pings stays connected", true},
		{"silent peer is dropped", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(nil)
			// Leaves a pong 500ms of slack on a loaded runner before the 1s idle deadline.
			s.pingInterval = 500 * time.Millisecond
			handler, serving := countServing(s)
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })

			if !tc.answerPings {
				// The client never reads, so it never sees or answers a ping.
				require.Eventually(t, func() bool { return serving.Load() == 0 }, 5*time.Second, 10*time.Millisecond,
					"server kept a peer that does not answer pings")
				return
			}

			pings := make(chan struct{}, 1)
			conn.SetPingHandler(func(data string) error {
				select {
				case pings <- struct{}{}:
				default:
				}
				return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
			})
			go func() {
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}()
			// Two idle read deadlines (two ping intervals each) pass.
			for range 4 {
				select {
				case <-pings:
				case <-time.After(5 * time.Second):
					t.Fatal("server sent no ping")
				}
			}
			require.EqualValues(t, 1, serving.Load(), "server dropped a peer that answers pings")
		})
	}
}

func TestWebsocketsServerMaxOpenConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	s := newTestServer(nil)
	s.wsAddr = addr
	s.maxOpenConns = 1
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop(context.Background()) })

	url := "ws://" + addr
	first, _, err := websocket.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	dialer := websocket.Dialer{HandshakeTimeout: 300 * time.Millisecond}
	_, _, err = dialer.Dial(url, nil)
	require.Error(t, err, "a connection beyond the limit must wait for a free slot")

	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		conn, _, err := dialer.Dial(url, nil)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 50*time.Millisecond, "closing a connection did not free its slot")
}

func TestTCPGetResponse(t *testing.T) {
	const req = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`

	t.Run("hanging backend times out", func(t *testing.T) {
		release := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(backend.Close)
		t.Cleanup(func() { close(release) })
		s := newTestServer(nil)
		s.rpcAddr = strings.TrimPrefix(backend.URL, "http://")
		s.proxy = newProxyClient(200*time.Millisecond, 0)

		errc := make(chan error, 1)
		go func() {
			_, err := s.tcpGetResponse([]byte(req))
			errc <- err
		}()
		select {
		case err := <-errc:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("forwarded request did not time out")
		}
	})

	t.Run("reply after http-timeout but inside the margin arrives", func(t *testing.T) {
		const httpTimeout = 100 * time.Millisecond
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(httpTimeout + wsProxyTimeoutMargin/2)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		}))
		t.Cleanup(backend.Close)
		s := newTestServer(nil)
		s.rpcAddr = strings.TrimPrefix(backend.URL, "http://")
		s.proxy = newProxyClient(httpTimeout, 0)

		_, err := s.tcpGetResponse([]byte(req))
		require.NoError(t, err)
	})

	t.Run("connections are reused across concurrent requests", func(t *testing.T) {
		const workers = 8
		var newConns atomic.Int64
		backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		}))
		backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		backend.Start()
		t.Cleanup(backend.Close)
		s := newTestServer(nil)
		s.rpcAddr = strings.TrimPrefix(backend.URL, "http://")

		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range 50 {
					if _, err := s.tcpGetResponse([]byte(req)); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		wg.Wait()
		// A dial still in flight when an idle conn frees up completes anyway, so allow slack over one conn per worker.
		require.LessOrEqual(t, newConns.Load(), int64(4*workers))
	})
}

type failWritesConn struct {
	net.Conn
	fail *atomic.Bool
}

func (c failWritesConn) Write(b []byte) (int, error) {
	if c.fail.Load() {
		return 0, errors.New("injected write failure")
	}
	return c.Conn.Write(b)
}

type failWritesListener struct {
	net.Listener
	fail *atomic.Bool
}

func (l failWritesListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return failWritesConn{Conn: c, fail: l.fail}, nil
}

func TestServeHTTP_WriteFailureDropsPeer(t *testing.T) {
	testCases := []struct {
		name         string
		pingInterval time.Duration
		send         func(conn *websocket.Conn) error
	}{
		{
			name:         "reply write fails",
			pingInterval: wsPingInterval,
			send: func(conn *websocket.Conn) error {
				return conn.WriteMessage(websocket.TextMessage, []byte("not json"))
			},
		},
		{
			// Unsolicited pongs keep extending the read deadline, so only the failed ping can drop the peer.
			name:         "ping write fails",
			pingInterval: 100 * time.Millisecond,
			send: func(conn *websocket.Conn) error {
				return conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second))
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(stream.NewRPCStreams(nil, log.NewNopLogger(), nil, nil))
			s.pingInterval = tc.pingInterval
			handler, serving := countServing(s)
			srv := httptest.NewUnstartedServer(handler)
			var failWrites atomic.Bool
			srv.Listener = failWritesListener{Listener: srv.Listener, fail: &failWrites}
			srv.Start()
			t.Cleanup(srv.Close)

			conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			require.EqualValues(t, 1, serving.Load())

			failWrites.Store(true)
			require.Eventually(t, func() bool {
				_ = tc.send(conn)
				return serving.Load() == 0
			}, 10*time.Second, 20*time.Millisecond, "the peer was kept after a failed write")
		})
	}
}

func TestNewProxyClientIdleConns(t *testing.T) {
	testCases := []struct {
		name          string
		maxOpenConns  int
		wantIdle      int
		wantKeepAlive bool
	}{
		{"no limit", 0, wsProxyMaxIdleConns, true},
		{"negative limit", -1, wsProxyMaxIdleConns, true},
		{"one slot keeps no idle conn", 1, 0, false},
		{"two slots", 2, 1, true},
		{"small limit", 10, 5, true},
		{"large limit", 100, wsProxyMaxIdleConns, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tr, ok := newProxyClient(0, tc.maxOpenConns).Transport.(*http.Transport)
			require.True(t, ok)
			require.Equal(t, tc.wantIdle, tr.MaxIdleConns)
			require.Equal(t, tc.wantIdle, tr.MaxIdleConnsPerHost)
			require.Equal(t, tc.wantKeepAlive, !tr.DisableKeepAlives)
		})
	}
}
