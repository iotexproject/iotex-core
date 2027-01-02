// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

// IsLoopbackHost reports whether host is localhost or a loopback IP address.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ValidateHTTPEndpoint parses and validates an HTTP(S) endpoint URL.
// When defaultHTTPS is true and no scheme is present, "https://" is prepended.
// Plain http:// is allowed only for loopback hosts or when config.Insecure is set.
func ValidateHTTPEndpoint(raw, label string, defaultHTTPS bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, output.NewError(output.ValidationError, label+" endpoint is empty", nil)
	}
	if defaultHTTPS && !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, output.NewError(output.ValidationError, "invalid "+label+" endpoint URL", err)
	}
	if u.Host == "" {
		return nil, output.NewError(output.ValidationError, label+" endpoint must include a host", nil)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u, nil
	case "http":
		if config.Insecure || IsLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, output.NewError(output.ValidationError,
			label+" endpoint must use https:// (use --insecure to allow plain http:// for non-loopback hosts)", nil)
	default:
		return nil, output.NewError(output.ValidationError,
			fmt.Sprintf("unsupported %s endpoint scheme %q (expected https)", label, u.Scheme), nil)
	}
}

// NewHardenedHTTPClient returns an HTTP client with timeout, bounded redirect
// depth, HTTPS downgrade protection, and per-hop endpoint validation.
func NewHardenedHTTPClient(timeout time.Duration, maxRedirects int, validate func(string) error) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				for _, prev := range via {
					if strings.EqualFold(prev.URL.Scheme, "https") {
						return output.NewError(output.ValidationError,
							fmt.Sprintf("refusing HTTPS to %s redirect to %s", req.URL.Scheme, req.URL.Host), nil)
					}
				}
			}
			if validate != nil {
				return validate(req.URL.String())
			}
			return nil
		},
	}
}

// ReadBoundedBody reads at most maxBytes from r, returning an error if the
// stream contains more than maxBytes bytes.
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds maximum size of %d bytes", maxBytes)
	}
	return body, nil
}

// ParseEVMAddress parses either an EVM 0x-hex address or an IoTeX io1...
// address into a common.Address, rejecting invalid strings instead of falling
// back to the zero address.
func ParseEVMAddress(raw string) (common.Address, error) {
	raw = strings.TrimSpace(raw)
	if common.IsHexAddress(raw) {
		return common.HexToAddress(raw), nil
	}
	ioAddr, err := address.FromString(raw)
	if err != nil {
		return common.Address{}, output.NewError(output.AddressError,
			fmt.Sprintf("invalid address %q (expected io1... or 0x...)", raw), err)
	}
	return common.BytesToAddress(ioAddr.Bytes()), nil
}
