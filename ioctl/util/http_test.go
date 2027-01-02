// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func mustReq(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	return &http.Request{URL: u}
}

func TestNewHardenedHTTPClientCheckRedirect(t *testing.T) {
	r := require.New(t)

	t.Run("nil validate does not panic", func(t *testing.T) {
		c := NewHardenedHTTPClient(5*time.Second, 3, nil)
		r.NotPanics(func() {
			err := c.CheckRedirect(
				mustReq(t, "https://example.com/final"),
				[]*http.Request{mustReq(t, "https://example.com/start")},
			)
			r.NoError(err)
		})
	})

	t.Run("enforces max redirects", func(t *testing.T) {
		c := NewHardenedHTTPClient(5*time.Second, 2, nil)
		err := c.CheckRedirect(
			mustReq(t, "https://example.com/3"),
			[]*http.Request{
				mustReq(t, "https://example.com/1"),
				mustReq(t, "https://example.com/2"),
			},
		)
		r.Error(err)
		r.Contains(err.Error(), "stopped after 2 redirects")
	})

	t.Run("blocks direct HTTPS to HTTP downgrade", func(t *testing.T) {
		c := NewHardenedHTTPClient(5*time.Second, 5, nil)
		err := c.CheckRedirect(
			mustReq(t, "http://example.com/downgraded"),
			[]*http.Request{mustReq(t, "https://example.com/start")},
		)
		r.Error(err)
		r.Contains(err.Error(), "refusing HTTPS to http redirect")
	})

	t.Run("blocks multi-hop HTTP to HTTPS to HTTP downgrade", func(t *testing.T) {
		c := NewHardenedHTTPClient(5*time.Second, 5, nil)
		err := c.CheckRedirect(
			mustReq(t, "http://example.com/downgraded"),
			[]*http.Request{
				mustReq(t, "http://localhost:8080/start"),
				mustReq(t, "https://example.com/mid"),
			},
		)
		r.Error(err)
		r.Contains(err.Error(), "refusing HTTPS to http redirect")
	})

	t.Run("invokes custom validator on redirect target", func(t *testing.T) {
		wantErr := errors.New("blocked host")
		var validatedTarget string
		c := NewHardenedHTTPClient(5*time.Second, 5, func(target string) error {
			validatedTarget = target
			return wantErr
		})
		err := c.CheckRedirect(
			mustReq(t, "https://blocked.example.com/target"),
			[]*http.Request{mustReq(t, "https://allowed.example.com/start")},
		)
		r.Equal(wantErr, err)
		r.Equal("https://blocked.example.com/target", validatedTarget)
	})
}
