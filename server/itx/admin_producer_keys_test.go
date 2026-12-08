// Copyright (c) 2025 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestAuthorizeProducerKeyAdmin(t *testing.T) {
	cases := []struct {
		name    string
		token   string
		headers map[string]string
		want    bool
	}{
		{name: "token unset rejects request", token: "", want: false},
		{
			name:    "token unset rejects even with header",
			token:   "",
			headers: map[string]string{"X-Admin-Token": "anything"},
			want:    false,
		},
		{name: "token set but no header rejects", token: "secret", want: false},
		{
			name:    "wrong bearer rejects",
			token:   "secret",
			headers: map[string]string{"Authorization": "Bearer wrong"},
			want:    false,
		},
		{
			name:    "matching bearer accepts",
			token:   "secret",
			headers: map[string]string{"Authorization": "Bearer secret"},
			want:    true,
		},
		{
			name:    "matching X-Admin-Token accepts",
			token:   "secret",
			headers: map[string]string{"X-Admin-Token": "secret"},
			want:    true,
		},
		{
			name:    "wrong X-Admin-Token rejects",
			token:   "secret",
			headers: map[string]string{"X-Admin-Token": "wrong"},
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IOTEX_ADMIN_TOKEN", tc.token)
			r := httptest.NewRequest(http.MethodGet, "/producer-keys", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			require.Equal(t, tc.want, authorizeProducerKeyAdmin(r))
		})
	}
}

func TestDecodeProducerKeyRequest(t *testing.T) {
	t.Run("valid payload decodes", func(t *testing.T) {
		body := bytes.NewBufferString(`{"private_keys":["a","b"]}`)
		r := httptest.NewRequest(http.MethodPut, "/producer-keys", body)
		w := httptest.NewRecorder()
		var got producerKeysApplyRequest
		require.NoError(t, decodeProducerKeyRequest(w, r, &got))
		require.Equal(t, []string{"a", "b"}, got.PrivateKeys)
	})

	t.Run("malformed json rejected", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPut, "/producer-keys", bytes.NewBufferString(`{"private_keys"`))
		w := httptest.NewRecorder()
		var got producerKeysApplyRequest
		require.Error(t, decodeProducerKeyRequest(w, r, &got))
	})

	t.Run("unknown field rejected", func(t *testing.T) {
		body := bytes.NewBufferString(`{"private_keys":["a"],"extra":"x"}`)
		r := httptest.NewRequest(http.MethodPut, "/producer-keys", body)
		w := httptest.NewRecorder()
		var got producerKeysApplyRequest
		require.Error(t, decodeProducerKeyRequest(w, r, &got))
	})

	t.Run("body over max size rejected", func(t *testing.T) {
		// One byte over the cap.
		oversized := strings.Repeat("a", producerKeysMaxBodyBytes+1)
		r := httptest.NewRequest(http.MethodPut, "/producer-keys", bytes.NewBufferString(oversized))
		w := httptest.NewRecorder()
		var got producerKeysApplyRequest
		require.Error(t, decodeProducerKeyRequest(w, r, &got))
	})
}

func TestProducerKeysAdminHandler_Unauthorized(t *testing.T) {
	t.Setenv("IOTEX_ADMIN_TOKEN", "")
	handler := NewProducerKeysAdmin(nil)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			r := httptest.NewRequest(method, "/producer-keys", bytes.NewBufferString("{}"))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})
	}
}

func TestProducerKeysAdminHandler_MethodNotAllowed(t *testing.T) {
	t.Setenv("IOTEX_ADMIN_TOKEN", "secret")
	handler := NewProducerKeysAdmin(nil)
	r := httptest.NewRequest(http.MethodPost, "/producer-keys", bytes.NewBufferString("{}"))
	r.Header.Set("X-Admin-Token", "secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)
	require.Equal(t, "GET, PUT, PATCH", w.Header().Get("Allow"))
}

func TestProducerKeysResponseRoundTrip(t *testing.T) {
	w := httptest.NewRecorder()
	writeProducerKeyResponse(w, http.StatusOK, producerKeysResponse{
		OperatorAddresses: []string{"io1abc", "io1def"},
	})
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	var got producerKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, []string{"io1abc", "io1def"}, got.OperatorAddresses)
}

func TestConcurrentProducerKeyPatches(t *testing.T) {
	t.Setenv("IOTEX_ADMIN_TOKEN", "test-token")
	s := newProducerKeyTestServer(t)
	handler := NewProducerKeysAdmin(s)
	const updates = 8
	responses := make(chan *httptest.ResponseRecorder, updates)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 1; i <= updates; i++ {
		body, err := json.Marshal(producerKeysPatchRequest{AddKeys: []string{identityset.PrivateKey(i).HexString()}})
		require.NoError(t, err)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r := httptest.NewRequest(http.MethodPatch, "/producer-keys", bytes.NewReader(body))
			r.Header.Set("X-Admin-Token", "test-token")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			responses <- w
		}()
	}
	close(start)
	wg.Wait()
	close(responses)
	for w := range responses {
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	chainCfg := s.Config().Chain
	got := make([]string, 0, updates+1)
	for _, addr := range chainCfg.ProducerAddress() {
		got = append(got, addr.String())
	}
	want := make([]string, 0, updates+1)
	for i := 0; i <= updates; i++ {
		want = append(want, identityset.PrivateKey(i).PublicKey().Address().String())
	}
	require.ElementsMatch(t, want, got)
}

func newProducerKeyTestServer(t *testing.T) *Server {
	t.Helper()
	cfg, cleanup := newConfig(t)
	t.Cleanup(cleanup)
	cfg.Consensus.Scheme = config.RollDPoSScheme
	cfg.Genesis.PollMode = "lifeLong"
	cfg.ActPool.Store = nil
	cfg.Consensus.RollDPoS.ConsensusDBPath = filepath.Join(t.TempDir(), "consensus.db")
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
	s, err := NewInMemTestServer(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = s.rootChainService.Blockchain().Stop(context.Background())
		_ = s.rootChainService.ActionPool().Stop(context.Background())
	})
	return s
}

type waitingEncodedKey struct {
	crypto.PrivateKey
	entered, release chan struct{}
}

func (k *waitingEncodedKey) HexString() string {
	close(k.entered)
	<-k.release
	return k.PrivateKey.HexString()
}

func TestProducerKeyUpdatesIncludeConfig(t *testing.T) {
	s := newProducerKeyTestServer(t)
	first := &waitingEncodedKey{
		PrivateKey: identityset.PrivateKey(1),
		entered:    make(chan struct{}), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(first.release) })
	defer release()
	second := identityset.PrivateKey(2)
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.UpdateProducerKeys([]crypto.PrivateKey{first})
		firstDone <- err
	}()
	<-first.entered
	go func() {
		_, err := s.UpdateProducerKeys([]crypto.PrivateKey{second})
		secondDone <- err
	}()
	select {
	case <-secondDone:
		t.Fatal("second update completed before the first config update")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	require.Equal(t, second.HexString(), s.Config().Chain.ProducerPrivKey)
}
