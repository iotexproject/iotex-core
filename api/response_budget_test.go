package api

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/test/bufconn"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
)

// slowResponseWriter is a client that has not read the response yet.
type slowResponseWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

func (w *slowResponseWriter) Write(p []byte) (int, error) {
	w.entered <- struct{}{}
	<-w.release
	return w.ResponseRecorder.Write(p)
}

func responseOf(size int) string {
	return strings.Repeat("x", size-2) // quotes
}

func TestHTTPResponseBudget(t *testing.T) {
	const respSize = 1024
	h := newHTTPHandler(resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		_, err := w.Write(responseOf(respSize))
		return err
	}), 10)
	// room for two buffered responses, however many requests are executing
	h.responseBudget = apitypes.NewResponseBudget(2*respSize + respSize/2)
	post := func(w http.ResponseWriter) {
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)))
	}

	entered, release := make(chan struct{}, 2), make(chan struct{})
	slow := make([]*slowResponseWriter, 2)
	var wg sync.WaitGroup
	for i := range slow {
		slow[i] = &slowResponseWriter{ResponseRecorder: httptest.NewRecorder(), entered: entered, release: release}
		wg.Add(1)
		go func(w http.ResponseWriter) {
			defer wg.Done()
			post(w)
		}(slow[i])
	}
	<-entered
	<-entered

	// both slow readers hold their response; further ones are rejected cleanly
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		post(rec)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Zero(t, rec.Body.Len())
	}

	close(release)
	wg.Wait()
	for _, w := range slow {
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, respSize, w.Body.Len())
		require.True(t, json.Valid(w.Body.Bytes()))
	}
	// the budget is whole again, and requests are served
	rec := httptest.NewRecorder()
	post(rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, respSize, rec.Body.Len())
	require.True(t, h.responseBudget.TryAcquire(2*respSize+respSize/2))
}

func TestHTTPResponseBudgetReleasedOnError(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	h := newHTTPHandler(NewWeb3Handler(core, "", 10), 10)
	const (
		req    = `{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1}`
		budget = 60
	)
	h.responseBudget = apitypes.NewResponseBudget(budget)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec
	}

	// one response fits
	rec := post(`[` + req + `]`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Less(t, rec.Body.Len(), budget)
	require.Greater(t, 2*rec.Body.Len(), budget)

	// a batch that outgrows the budget half way is rejected, and returns the
	// bytes it had already buffered
	rec = post(`[` + req + `,` + req + `]`)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Zero(t, rec.Body.Len())
	require.True(t, h.responseBudget.TryAcquire(budget))
	h.responseBudget.Release(budget)

	// so does a response whose transport write fails
	h.responseBudget = apitypes.NewResponseBudget(4096)
	h.msgHandler = resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		_, err := w.Write(responseOf(1024))
		return err
	})
	h.ServeHTTP(&failingResponseWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)))
	require.True(t, h.responseBudget.TryAcquire(4096))
}

type failingResponseWriter struct {
	*httptest.ResponseRecorder
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestResponseBudgetServerV2Shared(t *testing.T) {
	h, ws := newServerV2BodyHandlers(nil, nil, Config{ConcurrentRequestLimit: 1})
	require.Same(t, h.responseBudget, ws.responseBudget)
	large := int64(apitypes.MaxResponseSize)
	require.True(t, h.responseBudget.TryAcquire(large))
	require.False(t, ws.responseBudget.TryAcquire((1<<20)+1))
	require.True(t, ws.responseBudget.TryAcquire(1<<20))
	ws.responseBudget.Release(1 << 20)
	h.responseBudget.Release(large)
	require.True(t, ws.responseBudget.TryAcquire(large))
	ws.responseBudget.Release(large)
}

func TestWebsocketResponseBudget(t *testing.T) {
	const respSize = 1024
	wsHandler := NewWebsocketHandler(nil, resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		_, err := w.Write(responseOf(respSize))
		return err
	}), nil)
	budget := apitypes.NewResponseBudget(respSize)
	wsHandler.responseBudget = budget
	srv := httptest.NewServer(wsHandler)
	defer srv.Close()
	dial := func() *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		require.NoError(t, err)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		return conn
	}

	// the budget is held elsewhere, e.g. by HTTP responses: reject and say why
	require.True(t, budget.TryAcquire(1))
	conn := dial()
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{}`)))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseTryAgainLater), "got %v", err)
	budget.Release(1)

	// once released, responses are delivered and nothing stays charged
	conn2 := dial()
	defer conn2.Close()
	for i := 0; i < 3; i++ {
		require.NoError(t, conn2.WriteMessage(websocket.TextMessage, []byte(`{}`)))
		_, msg, err := conn2.ReadMessage()
		require.NoError(t, err)
		require.Len(t, msg, respSize)
		require.True(t, json.Valid(msg))
	}
	require.Eventually(t, func() bool {
		if !budget.TryAcquire(respSize) {
			return false
		}
		budget.Release(respSize)
		return true
	}, time.Second, 10*time.Millisecond)
}

func TestHTTPResponseBudgetReleasedOnPanic(t *testing.T) {
	const (
		mining   = `{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1}`
		gasPrice = `{"jsonrpc":"2.0","method":"eth_gasPrice","params":[],"id":2}`
		budget   = 4096
	)
	core := NewMockCoreService(gomock.NewController(t))
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	h := newHTTPHandler(NewWeb3Handler(core, "", 10), 10)
	h.responseBudget = apitypes.NewResponseBudget(budget)
	panicked := 0
	core.EXPECT().SuggestGasPrice().DoAndReturn(func() (uint64, error) {
		panicked++
		// the elements answered before this one are buffered and charged
		require.False(t, h.responseBudget.TryAcquire(budget))
		panic("mid-batch panic")
	}).Times(1)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(`[`+mining+`,`+mining+`,`+gasPrice+`,`+mining+`]`)))
	require.Equal(t, 1, panicked)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Zero(t, rec.Body.Len())
	// all of it is back, not a byte more or less
	require.True(t, h.responseBudget.TryAcquire(budget))
	require.False(t, h.responseBudget.TryAcquire(1))
}

func TestHTTPSingleResponseTooLarge(t *testing.T) {
	maxResponseSize := apitypes.MaxResponseSize
	defer func() { apitypes.MaxResponseSize = maxResponseSize }()
	apitypes.MaxResponseSize = 1024
	h := newHTTPHandler(resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		_, err := w.Write(responseOf(1025))
		return err
	}), 10)
	h.responseBudget = apitypes.NewResponseBudget(4096)

	// retrying cannot help, so the client is not told to
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, rec.Header().Get("Retry-After"))
	require.Zero(t, rec.Body.Len())
	require.True(t, h.responseBudget.TryAcquire(4096))
}

func TestResponseBudgetExhaustedErrorOmitsRequest(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	handler := NewWeb3Handler(core, "", 10)
	const marker = "0123456789abcdef"
	writer := apitypes.NewBudgetedResponseWriter(apitypes.NewResponseBudget(1), func(raw []byte) (int, error) {
		return len(raw), nil
	})
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"eth_mining","params":["` + marker + `"],"id":1}`,
		`[{"jsonrpc":"2.0","method":"eth_mining","params":["` + marker + `"],"id":1}]`,
	} {
		err := handler.HandlePOSTReq(context.Background(), strings.NewReader(body), writer)
		require.ErrorIs(t, err, apitypes.ErrResponseBudgetExhausted)
		// the request, up to 15 MiB of it, is not carried into the log
		require.NotContains(t, err.Error(), marker)
	}
}

// TestWebsocketSubscriptionResponseBudget covers the writes a subscription
// makes after its request has returned, from the listener's goroutine.
func TestWebsocketSubscriptionResponseBudget(t *testing.T) {
	const respSize = 1024
	writers := make(chan apitypes.Web3ResponseWriter, 1)
	wsHandler := NewWebsocketHandler(nil, resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		// like eth_subscribe: keep the writer for later pushes, answer now
		writers <- w
		_, err := w.Write(responseOf(respSize))
		return err
	}), nil)
	budget := apitypes.NewResponseBudget(respSize)
	wsHandler.responseBudget = budget
	served := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsHandler.ServeHTTP(w, r)
		served <- struct{}{}
	}))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	// the client never answers a close frame: the server must not wait for it
	conn.SetCloseHandler(func(int, string) error { return nil })

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{}`)))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Len(t, msg, respSize)
	push := (<-writers).Write
	// the handler goroutine releases the reply's budget after its write
	// returns, which can be after the client has read it
	require.Eventually(t, func() bool {
		if !budget.TryAcquire(respSize) {
			return false
		}
		budget.Release(respSize)
		return true
	}, 5*time.Second, time.Millisecond)

	// pushes are delivered while the budget covers them
	_, err = push(responseOf(respSize))
	require.NoError(t, err)
	_, msg, err = conn.ReadMessage()
	require.NoError(t, err)
	require.Len(t, msg, respSize)

	// the budget is held elsewhere when the next one comes, with the read loop
	// idle: the client is told to retry, and the connection ends
	require.True(t, budget.TryAcquire(respSize))
	_, err = push(responseOf(respSize))
	require.ErrorIs(t, err, apitypes.ErrResponseBudgetExhausted)
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseTryAgainLater), "got %v", err)
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("connection left open after the response budget rejected a push")
	}

	// a listener that has not been removed yet may push again
	_, err = push(responseOf(respSize))
	require.ErrorIs(t, err, apitypes.ErrResponseBudgetExhausted)
	budget.Release(respSize)
	require.True(t, budget.TryAcquire(respSize))
}

func TestWebsocketBatchResponseBudget(t *testing.T) {
	const respSize = 1024
	wsHandler := NewWebsocketHandler(nil, resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		batch := apitypes.NewBatchWriter(w)
		defer batch.Close()
		for i := 0; i < 2; i++ {
			if _, err := batch.Write(responseOf(respSize)); err != nil {
				return err
			}
		}
		return batch.Flush()
	}), nil)
	// the second element of the batch does not fit
	budget := apitypes.NewResponseBudget(respSize + respSize/2)
	wsHandler.responseBudget = budget
	srv := httptest.NewServer(wsHandler)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`[]`)))
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseTryAgainLater), "got %v", err)
	require.Eventually(t, func() bool {
		if !budget.TryAcquire(respSize + respSize/2) {
			return false
		}
		budget.Release(respSize + respSize/2)
		return true
	}, time.Second, 10*time.Millisecond)
}

func TestHTTPResponseBudgetPartitionKeepsRPCAndWSPushes(t *testing.T) {
	const largeSize = 100 << 10
	budget := apitypes.NewPartitionedResponseBudget(128<<10, largeSize, 1<<10)
	writers := make(chan apitypes.Web3ResponseWriter, 1)
	ws := NewWebsocketHandler(nil, resourceBoundsWeb3(func(_ context.Context, _ io.Reader, w apitypes.Web3ResponseWriter) error {
		writers <- w
		_, err := w.Write("subscription-id")
		return err
	}), nil)
	ws.responseBudget = budget
	listener := bufconn.Listen(64 << 10)
	defer listener.Close()
	srv := &http.Server{Handler: ws, ReadHeaderTimeout: time.Second}
	defer srv.Close()
	go func() { _ = srv.Serve(listener) }()
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	}}
	conn, _, err := dialer.Dial("ws://budget-test/", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"method":"eth_subscribe","params":["newHeads"]}`)))
	_, _, err = conn.ReadMessage()
	require.NoError(t, err)
	push := <-writers
	h := newHTTPHandler(resourceBoundsWeb3(func(_ context.Context, r io.Reader, w apitypes.Web3ResponseWriter) error {
		body, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		size := 64
		if string(body) == "large" {
			size = largeSize
		}
		_, err = w.Write(responseOf(size))
		return err
	}), 10)
	h.responseBudget = budget
	post := func(w http.ResponseWriter, body string) {
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	}
	entered, release, done := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	slow := &slowResponseWriter{ResponseRecorder: httptest.NewRecorder(), entered: entered, release: release}
	go func() { defer close(done); post(slow, "large") }()
	defer func() { close(release); <-done }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("large response did not reach transport")
	}
	rec := httptest.NewRecorder()
	post(rec, "large")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	for i := 0; i < 10; i++ {
		rec = httptest.NewRecorder()
		post(rec, `{"method":"eth_blockNumber"}`)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Len(t, rec.Body.Bytes(), 64)
		_, err = push.Write(json.RawMessage(`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"subscription-id","result":{}}}`))
		require.NoError(t, err)
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(msg), "eth_subscription")
	}
}
