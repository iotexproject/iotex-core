// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ws

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
)

func TestWsRuntimeIPFSEndpoint(t *testing.T) {
	r := require.New(t)
	orig := config.ReadConfig.IPFSEndpoint
	t.Cleanup(func() { config.ReadConfig.IPFSEndpoint = orig })

	config.ReadConfig.IPFSEndpoint = ""
	r.Equal(_defaultIPFSEndpoint, wsIPFSEndpoint())

	config.ReadConfig.IPFSEndpoint = "custom.ipfs.example.com"
	r.Equal("custom.ipfs.example.com", wsIPFSEndpoint())
}

func TestBuildWsMessageURLAndSecurity(t *testing.T) {
	r := require.New(t)
	origInsecure := config.Insecure
	origEndpoint := config.ReadConfig.WsEndpoint
	t.Cleanup(func() {
		config.Insecure = origInsecure
		config.ReadConfig.WsEndpoint = origEndpoint
	})

	config.Insecure = false
	cases := []struct {
		name     string
		endpoint string
		suffix   string
		hasTok   bool
		insecure bool
		want     string
		wantErr  bool
	}{
		{"bare host defaults to https", "ws.example.com:9000", "/message", true, false, "https://ws.example.com:9000/message", false},
		{"https allowed", "https://ws.example.com/api/", "/message", true, false, "https://ws.example.com/api/message", false},
		{"remote http refused with token", "http://ws.example.com", "/message", true, false, "", true},
		{"remote http refused without token", "http://ws.example.com", "/message", false, false, "", true},
		{"loopback http allowed", "http://127.0.0.1:9000", "/message", true, false, "http://127.0.0.1:9000/message", false},
		{"remote http allowed with insecure", "http://ws.example.com", "/message", true, true, "http://ws.example.com/message", false},
		{"unsupported scheme rejected", "ftp://ws.example.com", "/message", false, false, "", true},
		{"empty endpoint rejected", "", "/message", false, false, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config.Insecure = tc.insecure
			got, err := buildWsMessageURL(tc.endpoint, tc.suffix, tc.hasTok)
			if tc.wantErr {
				r.Error(err)
			} else {
				r.NoError(err)
				r.Equal(tc.want, got)
			}
		})
	}

	// queryMessageStatus escapes message ID path segments and enforces body size bounds.
	config.Insecure = false
	var gotRawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotRawPath = req.URL.EscapedPath()
		_ = json.NewEncoder(w).Encode(&queryMessageRsp{MessageID: "ok"})
	}))
	defer srv.Close()

	config.ReadConfig.WsEndpoint = srv.URL
	_, err := queryMessageStatus("../admin", "secret-tok")
	r.NoError(err)
	r.Equal("/message/..%2Fadmin", gotRawPath)

	oversizeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", _wsMaxResponseBytes+64)))
	}))
	defer oversizeSrv.Close()
	config.ReadConfig.WsEndpoint = oversizeSrv.URL
	_, err = queryMessageStatus("abc", "")
	r.Error(err)
	r.Contains(err.Error(), "exceeds maximum size")
}
