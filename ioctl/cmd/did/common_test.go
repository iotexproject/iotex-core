// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package did

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	iotexcrypto "github.com/iotexproject/go-pkgs/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func TestValidateResolverEndpoint(t *testing.T) {
	r := require.New(t)
	origInsecure := config.Insecure
	t.Cleanup(func() { config.Insecure = origInsecure })

	config.Insecure = false
	r.NoError(validateResolverEndpoint("https://resolver.example.com"))
	r.NoError(validateResolverEndpoint("http://localhost:8080"))
	r.NoError(validateResolverEndpoint("http://127.0.0.1:8080"))
	r.NoError(validateResolverEndpoint("http://[::1]:8080"))

	r.Error(validateResolverEndpoint("http://resolver.example.com"))
	r.Error(validateResolverEndpoint("ftp://resolver.example.com"))
	r.Error(validateResolverEndpoint("https://"))
	r.Error(validateResolverEndpoint("not-a-url"))

	config.Insecure = true
	r.NoError(validateResolverEndpoint("http://resolver.example.com"))
	r.Error(validateResolverEndpoint("ftp://resolver.example.com"))
}

func TestReadBoundedBody(t *testing.T) {
	r := require.New(t)

	got, err := readBoundedBody(bytes.NewReader([]byte("hello")), 5)
	r.NoError(err)
	r.Equal([]byte("hello"), got)

	_, err = readBoundedBody(bytes.NewReader([]byte("hello!")), 5)
	r.Error(err)
	r.Contains(err.Error(), "exceeds maximum size")
}

func TestSignTypeValidatesHashLengths(t *testing.T) {
	r := require.New(t)

	key, err := crypto.GenerateKey()
	r.NoError(err)

	validSep := hexutil.Encode(bytes.Repeat([]byte{0x11}, 32))
	validHash := hexutil.Encode(bytes.Repeat([]byte{0x22}, 32))

	sig, err := signType(key, validSep, validHash)
	r.NoError(err)
	r.NotEmpty(sig.R)
	r.NotEmpty(sig.S)
	r.True(sig.V == 27 || sig.V == 28)

	// Short/long separator or permitHash must be rejected.
	_, err = signType(key, "0x1234", validHash)
	r.Error(err)
	r.Contains(err.Error(), "DOMAIN_SEPARATOR")

	_, err = signType(key, validSep, "0x1234")
	r.Error(err)
	r.Contains(err.Error(), "permitHash")

	_, err = signType(key, hexutil.Encode(bytes.Repeat([]byte{0x11}, 33)), validHash)
	r.Error(err)
}

func TestGetPermit(t *testing.T) {
	r := require.New(t)
	origInsecure := config.Insecure
	config.Insecure = false
	t.Cleanup(func() { config.Insecure = origInsecure })

	validSep := hexutil.Encode(bytes.Repeat([]byte{0xaa}, 32))
	validHash := hexutil.Encode(bytes.Repeat([]byte{0xbb}, 32))

	t.Run("valid loopback permit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(Permit{
				Separator:  validSep,
				PermitHash: validHash,
			})
		}))
		defer srv.Close()

		p, err := getPermit(srv.URL, "0x1234")
		r.NoError(err)
		r.Equal(validSep, p.Separator)
		r.Equal(validHash, p.PermitHash)
	})

	t.Run("non-2xx status rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal error"))
		}))
		defer srv.Close()

		_, err := getPermit(srv.URL, "0x1234")
		r.Error(err)
		r.Contains(err.Error(), "HTTP 500")
	})

	t.Run("oversized response rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", _resolverMaxResponseBytes+10)))
		}))
		defer srv.Close()

		_, err := getPermit(srv.URL, "0x1234")
		r.Error(err)
		r.Contains(err.Error(), "exceeds maximum size")
	})
}

func TestFormatPermitSummary(t *testing.T) {
	r := require.New(t)
	validSep := hexutil.Encode(bytes.Repeat([]byte{0x11}, 32))
	validHash := hexutil.Encode(bytes.Repeat([]byte{0x22}, 32))
	summary := formatPermitSummary("https://resolver.example.com", "0xabc", &Permit{
		Separator:  validSep,
		PermitHash: validHash,
	})
	r.Contains(summary, "https://resolver.example.com")
	r.Contains(summary, "0xabc")
	r.Contains(summary, validSep)
	r.Contains(summary, validHash)
	r.Contains(summary, "signingDigest:")
	r.Contains(summary, "WARNING:")
}

func TestNormalizeDIDAddressAndGetTraversal(t *testing.T) {
	r := require.New(t)

	got, err := normalizeDIDAddress("0x1111111111111111111111111111111111111111")
	r.NoError(err)
	r.Equal("0x1111111111111111111111111111111111111111", got)

	got, err = normalizeDIDAddress("io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng")
	r.NoError(err)
	r.Equal("0xc7F43FaB2ca353d29cE0DA04851aB74f45B09593", got)

	for _, bad := range []string{"../admin", "0x1234/../../secret", "not-an-address", ""} {
		_, err := normalizeDIDAddress(bad)
		r.Error(err, bad)
	}

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		_, _ = w.Write([]byte(`{"id":"did:io:ok"}`))
	}))
	defer srv.Close()

	r.Error(get([]string{srv.URL, "../../admin"}))
	r.Empty(gotPath)

	r.NoError(get([]string{srv.URL, "0x1111111111111111111111111111111111111111"}))
	r.Equal("/did/0x1111111111111111111111111111111111111111", gotPath)
}

func TestResolverHTTPClientCheckRedirect(t *testing.T) {
	r := require.New(t)
	origInsecure := config.Insecure
	config.Insecure = false
	t.Cleanup(func() { config.Insecure = origInsecure })

	client := resolverHTTPClient()
	r.NotNil(client.CheckRedirect)

	httpsReq, err := http.NewRequest(http.MethodGet, "https://resolver.example.com/did/0x1/permit", nil)
	r.NoError(err)

	// HTTPS -> HTTP downgrade to remote host must be blocked.
	httpRemoteReq, err := http.NewRequest(http.MethodGet, "http://evil.example.com/permit", nil)
	r.NoError(err)
	err = client.CheckRedirect(httpRemoteReq, []*http.Request{httpsReq})
	r.Error(err)
	r.Contains(err.Error(), "refusing HTTPS to http redirect")

	// HTTPS -> HTTP downgrade even to loopback must be blocked.
	httpLoopbackReq, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/permit", nil)
	r.NoError(err)
	err = client.CheckRedirect(httpLoopbackReq, []*http.Request{httpsReq})
	r.Error(err)
	r.Contains(err.Error(), "refusing HTTPS to http redirect")

	// Loopback HTTP -> non-loopback HTTP must be blocked by validateResolverEndpoint.
	err = client.CheckRedirect(httpRemoteReq, []*http.Request{httpLoopbackReq})
	r.Error(err)
	r.Contains(err.Error(), "https://")

	// HTTPS -> HTTPS within redirect limit is allowed.
	httpsNextReq, err := http.NewRequest(http.MethodGet, "https://resolver2.example.com/permit", nil)
	r.NoError(err)
	r.NoError(client.CheckRedirect(httpsNextReq, []*http.Request{httpsReq}))

	// Redirect count >= 10 must be rejected.
	via := make([]*http.Request, _resolverMaxRedirects)
	for i := range via {
		via[i] = httpsReq
	}
	err = client.CheckRedirect(httpsNextReq, via)
	r.Error(err)
	r.Contains(err.Error(), "stopped after 10 redirects")

	// End-to-end: loopback server redirecting to non-loopback HTTP is rejected by getPermit.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "http://evil.example.com/permit", http.StatusFound)
	}))
	defer srv.Close()
	_, err = getPermit(srv.URL, "0x1234")
	r.Error(err)
	r.Contains(err.Error(), "https://")
}

func TestSignPermitDoesNotDecryptKeyBeforeConfirmation(t *testing.T) {
	r := require.New(t)
	origInsecure := config.Insecure
	origNonInteractive := output.NonInteractive
	origResolve := _resolveSignerAddress
	origLoad := _loadPrivateKey
	t.Cleanup(func() {
		config.Insecure = origInsecure
		output.NonInteractive = origNonInteractive
		_resolveSignerAddress = origResolve
		_loadPrivateKey = origLoad
	})

	config.Insecure = false
	output.NonInteractive = true

	validSep := hexutil.Encode(bytes.Repeat([]byte{0xaa}, 32))
	validHash := hexutil.Encode(bytes.Repeat([]byte{0xbb}, 32))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(Permit{
			Separator:  validSep,
			PermitHash: validHash,
		})
	}))
	defer srv.Close()

	loadCalls := 0
	_resolveSignerAddress = func() (string, error) {
		return "0x1111111111111111111111111111111111111111", nil
	}
	_loadPrivateKey = func() (iotexcrypto.PrivateKey, *ecdsa.PrivateKey, string, error) {
		loadCalls++
		return nil, nil, "", errors.New("loadPrivateKey must not be called before confirmation")
	}

	// Non-interactive confirmation failure must happen before key decryption.
	_, _, _, err := signPermit(srv.URL)
	r.Error(err)
	r.Contains(err.Error(), "use -y flag to skip confirmation")
	var outErr output.ErrorMessage
	r.True(errors.As(err, &outErr))
	r.Equal(output.InputError, outErr.Code)
	r.Zero(loadCalls)

	// Invalid permit payload must also fail before key decryption.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(Permit{
			Separator:  "0x1234",
			PermitHash: validHash,
		})
	}))
	defer badSrv.Close()
	_, _, _, err = signPermit(badSrv.URL)
	r.Error(err)
	r.Zero(loadCalls)
}
