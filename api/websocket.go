package api

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
)

const (
	// Time allowed to write a message to the peer.
	writeWait                   = 10 * time.Second
	maxWebsocketConnections     = 400
	websocketAcquireTimeout     = 10 * time.Second
	websocketMessageReadTimeout = 10 * time.Second

	// Time allowed to read the next pong message from the peer.
	pongWait = 60 * time.Second

	// Send pings to peer with this period. Must be less than pongWait.
	pingPeriod = (pongWait * 9) / 10

	// Maximum message size allowed from peer.
	maxMessageSize = 15 * 1024 * 1024
)

// WebsocketHandler handles requests from websocket protocol
type WebsocketHandler struct {
	coreService    CoreService
	msgHandler     Web3Handler
	limiter        *rate.Limiter
	sem            *semaphore.Weighted
	connections    *semaphore.Weighted
	bodyBudget     *semaphore.Weighted
	responseBudget *apitypes.ResponseBudget
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     func(_ *http.Request) bool { return true },
}

// type safeWebsocketConn wraps websocket.Conn with a mutex
// to avoid concurrent write to the connection
// https://pkg.go.dev/github.com/gorilla/websocket#hdr-Concurrency
type safeWebsocketConn struct {
	ws *websocket.Conn
	mu sync.Mutex
}

// WriteJSON writes a JSON message to the connection in a thread-safe way
func (c *safeWebsocketConn) WriteJSON(message interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws.WriteJSON(message)
}

// WriteMessage writes a message to the connection in a thread-safe way
func (c *safeWebsocketConn) WriteMessage(messageType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws.WriteMessage(messageType, data)
}

// Close closes the underlying network connection without sending or waiting for a close frame
func (c *safeWebsocketConn) Close() error {
	return c.ws.Close()
}

// SetWriteDeadline sets the write deadline on the underlying network connection
func (c *safeWebsocketConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws.SetWriteDeadline(t)
}

// wsResponseWriter makes every write that the response budget rejects end the
// connection with a 1013 Try Again Later close frame. That includes the pushes
// of a subscription, which are written from the listener's goroutine long
// after the request that subscribed has returned: without it the subscription
// would be dropped while the socket stays open and looks healthy.
type wsResponseWriter struct {
	apitypes.Web3ResponseWriter
	onBudgetExhausted func()
}

func (w *wsResponseWriter) Write(in interface{}) (int, error) {
	n, err := w.Web3ResponseWriter.Write(in)
	if errors.Is(err, apitypes.ErrResponseBudgetExhausted) {
		w.onBudgetExhausted()
	}
	return n, err
}

// RawWriter implements apitypes.RawResponseWriter, so batches stay budgeted
func (w *wsResponseWriter) RawWriter() (*apitypes.ResponseBudget, func([]byte) (int, error)) {
	if rw, ok := w.Web3ResponseWriter.(apitypes.RawResponseWriter); ok {
		return rw.RawWriter()
	}
	return nil, nil
}

// NewWebsocketHandler creates a new websocket handler
func NewWebsocketHandler(coreService CoreService, web3Handler Web3Handler, limiter *rate.Limiter, limits ...int) *WebsocketHandler {
	limit := DefaultConfig.ConcurrentRequestLimit
	if len(limits) > 0 {
		limit = limits[0]
	}
	if limit <= 0 {
		limit = 1
	}
	if limiter == nil {
		// set the limiter to the maximum possible rate
		limiter = rate.NewLimiter(rate.Limit(math.MaxFloat64), 1)
	}
	return &WebsocketHandler{
		msgHandler:     web3Handler,
		sem:            semaphore.NewWeighted(int64(limit)),
		connections:    semaphore.NewWeighted(maxWebsocketConnections),
		bodyBudget:     semaphore.NewWeighted(maxBufferedRequestBytes),
		responseBudget: apitypes.NewPartitionedResponseBudget(maxBufferedResponseBytes, int64(apitypes.MaxResponseSize), 1<<20),
		limiter:        limiter,
		coreService:    coreService,
	}
}

func (wsSvr *WebsocketHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !wsSvr.connections.TryAcquire(1) {
		http.Error(w, "too many websocket connections", http.StatusTooManyRequests)
		return
	}
	defer wsSvr.connections.Release(1)
	// upgrade this connection to a WebSocket connection
	ws, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		log.Logger("api").Warn("failed to upgrade http server to websocket", zap.Error(err))
		return
	}

	wsSvr.handleConnection(req.Context(), ws)
}

func (wsSvr *WebsocketHandler) handleConnection(ctx context.Context, ws *websocket.Conn) {
	defer ws.Close()
	if err := ws.SetReadDeadline(time.Now().Add(pongWait)); err != nil {
		log.Logger("api").Warn("failed to set read deadline timeout.", zap.Error(err))
	}
	ws.SetReadLimit(maxMessageSize)
	ws.SetPongHandler(func(string) error {
		if err := ws.SetReadDeadline(time.Now().Add(pongWait)); err != nil {
			log.Logger("api").Warn("failed to set read deadline timeout.", zap.Error(err))
		}
		return nil
	})

	// each connection gets its own budget at the configured rate
	limiter := rate.NewLimiter(wsSvr.limiter.Limit(), wsSvr.limiter.Burst())
	ctx, cancel := context.WithCancel(WithStreamContext(ctx))
	defer cancel()
	safeWs := &safeWebsocketConn{ws: ws}
	go ping(ctx, safeWs, cancel)
	// tell the client to retry instead of dropping it silently. Closing the
	// connection unblocks the read loop, which may be waiting for a message
	// when the rejected write is a subscription push.
	var tryAgainOnce sync.Once
	tryAgainLater := func() {
		tryAgainOnce.Do(func() {
			_ = safeWs.SetWriteDeadline(time.Now().Add(writeWait))
			_ = safeWs.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "response buffer budget exhausted"))
			cancel()
			_ = safeWs.Close()
		})
	}

	defer func() {
		// clean up the stream context
		sc, _ := StreamFromContext(ctx)
		for _, id := range sc.ListenerIDs() {
			wsSvr.coreService.ChainListener().RemoveResponder(id)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
			if err := limiter.Wait(ctx); err != nil {
				cancel()
				return
			}
			_, reader, err := ws.NextReader()
			if err != nil {
				log.Logger("api").Debug("Client Disconnected", zap.Error(err))
				cancel()
				return
			}
			// Pong frames may refresh the idle deadline, but cannot extend this message's budget.
			timer := time.AfterFunc(websocketMessageReadTimeout, func() { _ = safeWs.Close() })
			readCtx, readCancel := context.WithTimeout(ctx, websocketMessageReadTimeout)
			msg, acquired, err := readBodyWithBudget(readCtx, reader, wsSvr.bodyBudget)
			readCancel()
			timer.Stop()
			if err != nil {
				cancel()
				return
			}
			func() {
				if wsSvr.bodyBudget != nil && acquired > 0 {
					defer wsSvr.bodyBudget.Release(acquired)
				}
				wsCtx, span := tracer.NewSpan(ctx, "wss")
				defer span.End()
				err = wsSvr.handleRequest(wsCtx, msg, &wsResponseWriter{
					Web3ResponseWriter: apitypes.NewBudgetedResponseWriter(wsSvr.responseBudget,
						func(raw []byte) (int, error) {
							if setErr := safeWs.SetWriteDeadline(time.Now().Add(writeWait)); setErr != nil {
								log.T(wsCtx).Warn("failed to set write deadline timeout.", zap.Error(setErr))
							}
							return 0, safeWs.WriteMessage(websocket.TextMessage, raw)
						}),
					onBudgetExhausted: tryAgainLater,
				})
				if err != nil {
					if errors.Is(err, apitypes.ErrResponseBudgetExhausted) {
						// a batch is rejected by its own writer as it grows
						tryAgainLater()
					}
					log.T(wsCtx).Warn("fail to respond request.", zap.Error(err))
					cancel()
					return
				}
			}()
		}
	}
}

// handleRequest shares the execution budget across all connections.
func (wsSvr *WebsocketHandler) handleRequest(ctx context.Context, reader io.Reader, writer apitypes.Web3ResponseWriter) error {
	acquireCtx, cancel := context.WithTimeout(ctx, websocketAcquireTimeout)
	defer cancel()
	if err := wsSvr.sem.Acquire(acquireCtx, 1); err != nil {
		return err
	}
	defer wsSvr.sem.Release(1)
	return wsSvr.msgHandler.HandlePOSTReq(ctx, reader, writer)
}

func ping(ctx context.Context, ws *safeWebsocketConn, cancel context.CancelFunc) {
	pingTicker := time.NewTicker(pingPeriod)
	defer func() {
		pingTicker.Stop()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pingTicker.C:
			if err := ws.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
				log.Logger("api").Warn("failed to set write deadline timeout.", zap.Error(err))
			}
			if err := ws.WriteMessage(websocket.PingMessage, []byte{}); err != nil {
				log.Logger("api").Warn("fail to respond request.", zap.Error(err))
				cancel()
				return
			}
		}
	}
}
