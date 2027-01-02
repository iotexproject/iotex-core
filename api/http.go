package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/pkg/util/httputil"
)

const (
	maxBufferedRequestBytes = 64 << 20
	bodyReadChunkSize       = 32 << 10
	httpBodyReadTimeout     = 10 * time.Second
)

// maxBufferedResponseBytes bounds the encoded responses held in memory at once
// across HTTP and WebSocket, whatever the number of slow readers. Large
// responses are also capped at MaxResponseSize in aggregate, leaving 28 MiB
// available to responses of at most 1 MiB under the default limits.
const maxBufferedResponseBytes = 128 << 20

var errBodyBudgetExhausted = errors.New("request body buffer budget exhausted")

type (
	// HTTPServer crates a http server
	HTTPServer struct {
		svr *http.Server

		mu        sync.Mutex
		lis       net.Listener
		serveDone chan struct{}
	}

	// hTTPHandler handles requests from http protocol
	hTTPHandler struct {
		msgHandler      Web3Handler
		sem             *semaphore.Weighted
		bodyBudget      *semaphore.Weighted
		responseBudget  *apitypes.ResponseBudget
		bodyReadTimeout time.Duration
	}
)

// NewHTTPServer creates a new http server
func NewHTTPServer(route string, port int, handler http.Handler) *HTTPServer {
	if port == 0 {
		return nil
	}
	mux := http.NewServeMux()
	mux.Handle("/"+route, handler)

	svr := httputil.NewServer(":"+strconv.Itoa(port), mux, httputil.ReadHeaderTimeout(10*time.Second))
	return &HTTPServer{
		svr: &svr,
	}
}

// Start starts the http server
func (hSvr *HTTPServer) Start(_ context.Context) error {
	addr := hSvr.svr.Addr
	if addr == "" {
		addr = ":http"
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	hSvr.mu.Lock()
	hSvr.lis = lis
	hSvr.serveDone = done
	hSvr.mu.Unlock()
	go func() {
		defer close(done)
		if err := hSvr.svr.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.L().Error("Node failed to serve.", zap.Error(err))
		}
	}()
	return nil
}

// Stop stops the http server
func (hSvr *HTTPServer) Stop(ctx context.Context) error {
	hSvr.mu.Lock()
	lis := hSvr.lis
	done := hSvr.serveDone
	hSvr.lis = nil
	hSvr.serveDone = nil
	hSvr.mu.Unlock()

	shutdownCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		shutdownCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	err := hSvr.svr.Shutdown(shutdownCtx)
	if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		err = hSvr.svr.Close()
	}
	if lis != nil {
		_ = lis.Close()
	}
	if done != nil {
		<-done
	}
	return err
}

// newHTTPHandler creates a new http handler
func newHTTPHandler(web3Handler Web3Handler, limit int) *hTTPHandler {
	return &hTTPHandler{
		msgHandler:      web3Handler,
		bodyBudget:      semaphore.NewWeighted(maxBufferedRequestBytes),
		responseBudget:  apitypes.NewPartitionedResponseBudget(maxBufferedResponseBytes, int64(apitypes.MaxResponseSize), 1<<20),
		sem:             semaphore.NewWeighted(int64(limit)),
		bodyReadTimeout: httpBodyReadTimeout,
	}
}

func (handler *hTTPHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != "POST" {
		w.Write([]byte("IoTeX RPC endpoint is ready."))
		return
	}

	// same bound as a websocket message
	if req.ContentLength > maxMessageSize {
		w.Header().Set("Connection", "close")
		http.Error(w, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, maxMessageSize)
	timeout := handler.bodyReadTimeout
	if timeout <= 0 {
		timeout = httpBodyReadTimeout
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(timeout))
	readCtx, readCancel := context.WithTimeout(req.Context(), timeout)
	defer readCancel()
	body, acquired, err := readBodyWithBudget(readCtx, req.Body, handler.bodyBudget)
	if err != nil {
		// Keep the expired read deadline and close the connection so net/http
		// does not block trying to drain a stalled unread request body.
		w.Header().Set("Connection", "close")
		code := http.StatusBadRequest
		var maxErr *http.MaxBytesError
		var netErr net.Error
		switch {
		case errors.Is(err, errBodyBudgetExhausted):
			code = http.StatusServiceUnavailable
		case errors.As(err, &maxErr):
			code = http.StatusRequestEntityTooLarge
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
			code = http.StatusRequestTimeout
		}
		http.Error(w, http.StatusText(code), code)
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	if handler.bodyBudget != nil && acquired > 0 {
		defer handler.bodyBudget.Release(acquired)
	}
	ctx, span := tracer.NewSpan(req.Context(), "http")
	defer span.End()
	acquireCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := handler.sem.Acquire(acquireCtx, 1); err != nil {
		w.WriteHeader(http.StatusTooManyRequests)
		log.L().Error("fail to acquire semaphore", zap.Error(err))
		return
	}
	// TODO: add metrics
	defer handler.sem.Release(1)

	wrote := false
	if err := handler.msgHandler.HandlePOSTReq(ctx, body,
		apitypes.NewBudgetedResponseWriter(handler.responseBudget,
			func(raw []byte) (int, error) {
				wrote = true
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Content-Type", "application/json; charset=UTF-8")
				return w.Write(raw)
			}),
	); err != nil {
		code := http.StatusInternalServerError
		if !wrote && errors.Is(err, apitypes.ErrResponseBudgetExhausted) {
			code = http.StatusServiceUnavailable
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(code)
		log.T(ctx).Error("fail to respond request.", zap.Error(err))
	}
}

// chunksReader reads buffered chunks without joining or copying them.
type chunksReader struct {
	chunks [][]byte
}

func (r *chunksReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.chunks) > 0 {
		n := copy(p, r.chunks[0])
		r.chunks[0] = r.chunks[0][n:]
		if len(r.chunks[0]) == 0 {
			r.chunks = r.chunks[1:]
		}
		if n > 0 {
			return n, nil
		}
	}
	return 0, io.EOF
}

// readBodyWithBudget charges fixed-size chunks as bytes arrive and releases
// everything immediately if growth hits an exhausted budget.
func readBodyWithBudget(ctx context.Context, r io.Reader, budget *semaphore.Weighted) (io.Reader, int64, error) {
	var chunks [][]byte
	var acquired int64
	for {
		if budget != nil {
			if acquired == 0 {
				if err := budget.Acquire(ctx, bodyReadChunkSize); err != nil {
					return nil, 0, err
				}
			} else if !budget.TryAcquire(bodyReadChunkSize) {
				budget.Release(acquired)
				return nil, 0, errBodyBudgetExhausted
			}
		}
		acquired += bodyReadChunkSize
		chunk := make([]byte, bodyReadChunkSize)
		filled := 0
		var readErr error
		for filled < len(chunk) {
			n, err := r.Read(chunk[filled:])
			filled += n
			if err != nil {
				readErr = err
				break
			}
		}
		if readErr != nil && readErr != io.EOF {
			if budget != nil {
				budget.Release(acquired)
			}
			return nil, 0, readErr
		}
		if filled > 0 {
			chunks = append(chunks, chunk[:filled])
		} else {
			if budget != nil {
				budget.Release(bodyReadChunkSize)
			}
			acquired -= bodyReadChunkSize
		}
		if readErr == io.EOF {
			return &chunksReader{chunks: chunks}, acquired, nil
		}
	}
}
