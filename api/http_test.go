package api

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/sync/semaphore"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_web3server"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestServeHTTP(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	handler := mock_web3server.NewMockWeb3Handler(ctrl)
	handler.EXPECT().HandlePOSTReq(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	svr := newHTTPHandler(handler, 10)

	t.Run("WrongHTTPMethod", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://url.com", nil)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		svr.ServeHTTP(resp, req)
		require.Equal(http.StatusOK, resp.Result().StatusCode)
		bytes, _ := io.ReadAll(resp.Result().Body)
		require.Equal("IoTeX RPC endpoint is ready.", string(bytes))
	})

	t.Run("Success", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		svr.ServeHTTP(resp, req)
		require.Equal(http.StatusOK, resp.Result().StatusCode)
	})
}

func TestServeHTTPRequestBodyLimit(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	handler := mock_web3server.NewMockWeb3Handler(ctrl)
	var readErr error
	handler.EXPECT().HandlePOSTReq(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, r io.Reader, _ apitypes.Web3ResponseWriter) error {
			_, readErr = io.Copy(io.Discard, r)
			return readErr
		}).Times(1)
	svr := newHTTPHandler(handler, 10)

	for _, c := range []struct {
		size    int
		tooLong bool
	}{
		{maxMessageSize, false},
		{maxMessageSize + 1, true},
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://url.com", bytes.NewReader(make([]byte, c.size)))
		resp := httptest.NewRecorder()
		svr.ServeHTTP(resp, req)
		require.NoError(readErr)
		if c.tooLong {
			require.Equal(http.StatusRequestEntityTooLarge, resp.Code)
		} else {
			require.Equal(http.StatusOK, resp.Code)
		}
	}
}

func TestHTTPServerStopWithActiveRequest(t *testing.T) {
	for _, name := range []string{"Background", "Deadline", "Canceled"} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			started := make(chan struct{})
			release := make(chan struct{})
			svr := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				close(started)
				<-release
			}))
			defer svr.Close()
			defer close(release)

			requestDone := make(chan error, 1)
			go func() {
				client := &http.Client{Timeout: 15 * time.Second}
				resp, err := client.Get(svr.URL)
				if resp != nil {
					resp.Body.Close()
				}
				requestDone <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("request handler did not start")
			}

			ctx := context.Background()
			switch name {
			case "Deadline":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			case "Canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			stopDone := make(chan error, 1)
			go func() {
				stopDone <- (&HTTPServer{svr: svr.Config}).Stop(ctx)
			}()
			select {
			case err := <-stopDone:
				require.NoError(err)
			case <-time.After(10 * time.Second):
				t.Fatal("HTTP server stop did not complete")
			}
			select {
			case err := <-requestDone:
				require.Error(err)
			case <-time.After(3 * time.Second):
				t.Fatal("active connection was not closed")
			}
		})
	}
}

func TestServerStartStop(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	handler := mock_web3server.NewMockWeb3Handler(ctrl)
	svr := NewHTTPServer("", testutil.RandomPort(), newHTTPHandler(handler, 10))

	err := svr.Start(context.Background())
	require.NoError(err)
	err = testutil.WaitUntil(100*time.Millisecond, 3*time.Second, func() (bool, error) {
		err = svr.Stop(context.Background())
		return err == nil, err
	})
	require.NoError(err)
}

func TestHTTPServerStartBindError(t *testing.T) {
	r := require.New(t)
	occupied, err := net.Listen("tcp", ":0")
	r.NoError(err)
	defer occupied.Close()

	port := occupied.Addr().(*net.TCPAddr).Port
	svr := NewHTTPServer("", port, http.NewServeMux())
	r.Error(svr.Start(context.Background()))
}

func TestHTTPServerRapidStartStopRestart(t *testing.T) {
	r := require.New(t)
	port := testutil.RandomPort()
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		svr := NewHTTPServer("", port, http.NewServeMux())
		r.NoError(svr.Start(ctx))
		r.NoError(svr.Stop(ctx))
	}
}

// A pipe write completes only once ServeHTTP has started reading the body.
func TestHTTPIncompleteBodyDoesNotAcquireSemaphore(t *testing.T) {
	h := newHTTPHandler(nil, 1)
	reader, writer := io.Pipe()
	defer reader.Close()
	req := httptest.NewRequest(http.MethodPost, "/", reader)
	done := make(chan struct{})
	resp := httptest.NewRecorder()
	go func() { defer close(done); h.ServeHTTP(resp, req) }()
	_, err := writer.Write([]byte("{"))
	require.NoError(t, err)
	acquired := h.sem.TryAcquire(1)
	if acquired {
		h.sem.Release(1)
	}
	require.True(t, acquired)
	require.NoError(t, writer.CloseWithError(io.ErrClosedPipe))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("body read did not finish")
	}
	require.Equal(t, http.StatusBadRequest, resp.Code)
}

type failingRequestBody struct{ err error }

func (r failingRequestBody) Read([]byte) (int, error) { return 0, r.err }

func TestHTTPBodyReadTimeout(t *testing.T) {
	h := newHTTPHandler(nil, 1)
	req := httptest.NewRequest(http.MethodPost, "/", failingRequestBody{context.DeadlineExceeded})
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	require.Equal(t, http.StatusRequestTimeout, resp.Code)
	require.True(t, h.sem.TryAcquire(1))
	h.sem.Release(1)
}

func TestHTTPBodyBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	msgHandler := mock_web3server.NewMockWeb3Handler(ctrl)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	msgHandler.EXPECT().HandlePOSTReq(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ io.Reader, _ apitypes.Web3ResponseWriter) error {
			close(started)
			<-release
			return nil
		})
	h := newHTTPHandler(msgHandler, 2)
	const chunkSize = 32 << 10
	h.bodyBudget = semaphore.NewWeighted(2 * chunkSize)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, chunkSize))))
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first request did not start")
	}
	// The first body remains charged while processing. The second request can
	// reserve one chunk, but must fail immediately before buffering its second chunk.
	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, 2*chunkSize)))
	req.ContentLength = -1
	start := time.Now()
	h.ServeHTTP(resp, req)
	require.Less(t, time.Since(start), time.Second)
	require.Equal(t, http.StatusServiceUnavailable, resp.Code)
	require.True(t, h.bodyBudget.TryAcquire(chunkSize))
	require.False(t, h.bodyBudget.TryAcquire(1))
	h.bodyBudget.Release(chunkSize)
	release <- struct{}{}
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("first request did not finish")
	}
	require.True(t, h.bodyBudget.TryAcquire(2*chunkSize))
	h.bodyBudget.Release(2 * chunkSize)
}

func TestHTTPBodyBudgetSaturatedBlocksBeforeRead(t *testing.T) {
	h := newHTTPHandler(nil, 1)
	h.bodyBudget = semaphore.NewWeighted(bodyReadChunkSize)
	require.True(t, h.bodyBudget.TryAcquire(bodyReadChunkSize))
	defer h.bodyBudget.Release(bodyReadChunkSize)

	readCalled := false
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", readerFunc(func([]byte) (int, error) {
		readCalled = true
		return 0, io.EOF
	})).WithContext(ctx)
	h.ServeHTTP(resp, req)
	require.Equal(t, http.StatusRequestTimeout, resp.Code)
	require.False(t, readCalled, "saturated body budget must block before reading from req.Body")
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestHTTPStalledBodyReturns408AndClosesConn(t *testing.T) {
	h := newHTTPHandler(nil, 1)
	h.bodyReadTimeout = 100 * time.Millisecond
	srv := httptest.NewServer(h)
	defer srv.Close()

	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

	_, err = conn.Write([]byte("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n{"))
	require.NoError(t, err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	require.True(t, resp.Close)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	// Connection must be closed by server right after 408.
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	require.ErrorIs(t, err, io.EOF)
}

func TestHTTPDeclaredContentLengthDoesNotPreReserve(t *testing.T) {
	// 1. Oversized Content-Length is rejected immediately without reading or acquiring budget.
	h := newHTTPHandler(nil, 1)
	h.bodyBudget = semaphore.NewWeighted(bodyReadChunkSize)
	require.True(t, h.bodyBudget.TryAcquire(bodyReadChunkSize))
	defer h.bodyBudget.Release(bodyReadChunkSize)
	readCalled := false
	req := httptest.NewRequest(http.MethodPost, "/", readerFunc(func([]byte) (int, error) {
		readCalled = true
		return 0, io.EOF
	}))
	req.ContentLength = maxMessageSize + 1
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.Code)
	require.False(t, readCalled)

	// 2. Large declared Content-Length only reserves one chunk while stalled, never 15 MiB.
	h2 := newHTTPHandler(nil, 1)
	h2.bodyBudget = semaphore.NewWeighted(2 * bodyReadChunkSize)
	pr, pw := io.Pipe()
	defer pr.Close()
	req2 := httptest.NewRequest(http.MethodPost, "/", pr)
	req2.ContentLength = maxMessageSize
	resp2 := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h2.ServeHTTP(resp2, req2) }()
	_, err := pw.Write([]byte("{"))
	require.NoError(t, err)
	require.True(t, h2.bodyBudget.TryAcquire(bodyReadChunkSize), "stalled request with large Content-Length must only hold one chunk")
	h2.bodyBudget.Release(bodyReadChunkSize)
	// Truncated body (io.ErrUnexpectedEOF) must return 400 and release all budget.
	require.NoError(t, pw.CloseWithError(io.ErrUnexpectedEOF))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("request did not finish")
	}
	require.Equal(t, http.StatusBadRequest, resp2.Code)
	require.True(t, h2.bodyBudget.TryAcquire(2*bodyReadChunkSize))
	h2.bodyBudget.Release(2 * bodyReadChunkSize)
}

func TestHTTPChunkedBodyReader(t *testing.T) {
	for _, size := range []int{0, 1, bodyReadChunkSize, bodyReadChunkSize + 1} {
		budget := semaphore.NewWeighted(3 * bodyReadChunkSize)
		body := bytes.Repeat([]byte("x"), size)
		r, acquired, err := readBodyWithBudget(context.Background(), bytes.NewReader(body), budget)
		require.NoError(t, err)
		require.Equal(t, int64((size+bodyReadChunkSize-1)/bodyReadChunkSize*bodyReadChunkSize), acquired)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Equal(t, body, data)
		budget.Release(acquired)
		require.True(t, budget.TryAcquire(3*bodyReadChunkSize))
		budget.Release(3 * bodyReadChunkSize)
	}
}

func TestHTTPServerV2SharedBodyBudget(t *testing.T) {
	h, ws := newServerV2BodyHandlers(nil, nil, Config{ConcurrentRequestLimit: 1})
	require.Same(t, h.bodyBudget, ws.bodyBudget)
	require.True(t, h.bodyBudget.TryAcquire(maxBufferedRequestBytes))
	require.False(t, ws.bodyBudget.TryAcquire(1))
	h.bodyBudget.Release(maxBufferedRequestBytes)
	require.True(t, ws.bodyBudget.TryAcquire(maxBufferedRequestBytes))
	ws.bodyBudget.Release(maxBufferedRequestBytes)
}
