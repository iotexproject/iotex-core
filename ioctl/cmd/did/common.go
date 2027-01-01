// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package did

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	iotexcrypto "github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/account"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/util/addrutil"
	"golang.org/x/crypto/sha3"
)

const (
	_resolverHTTPTimeout      = 15 * time.Second
	_resolverMaxResponseBytes = 1 << 20 // 1 MiB
	_resolverMaxRedirects     = 10
)

type (
	// Permit permit content for DID
	Permit struct {
		Separator  string `json:"DOMAIN_SEPARATOR"`
		PermitHash string `json:"permitHash"`
	}

	// Signature signature for typed message
	Signature struct {
		R string `json:"r"`
		S string `json:"s"`
		V uint64 `json:"v"`
	}

	// CreateRequest create DID request
	CreateRequest struct {
		Signature
		PublicKey string `json:"publicKey"`
	}

	// ServiceAddRequest add service to DID request
	ServiceAddRequest struct {
		Signature
		Tag             string `json:"tag"`
		Type            string `json:"type"`
		ServiceEndpoint string `json:"serviceEndpoint"`
	}

	// ServiceRemoveRequest remove service from DID request
	ServiceRemoveRequest struct {
		Signature
		Tag string `json:"tag"`
	}
)

func resolverHTTPClient() *http.Client {
	return &http.Client{
		Timeout: _resolverHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= _resolverMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", _resolverMaxRedirects)
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return output.NewError(output.ValidationError,
					fmt.Sprintf("refusing HTTPS to %s redirect to %s", req.URL.Scheme, req.URL.Host), nil)
			}
			return validateResolverEndpoint(req.URL.String())
		},
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// validateResolverEndpoint enforces https:// by default and only allows http://
// for loopback hosts (localhost, 127.0.0.1, ::1) or when --insecure is set.
func validateResolverEndpoint(endpoint string) error {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return output.NewError(output.ValidationError, "invalid resolver endpoint URL", err)
	}
	if u.Host == "" {
		return output.NewError(output.ValidationError, "resolver endpoint must include a host", nil)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if config.Insecure || isLoopbackHost(u.Hostname()) {
			return nil
		}
		return output.NewError(output.ValidationError,
			"resolver endpoint must use https:// (use --insecure to allow plain http:// for non-loopback hosts)", nil)
	default:
		return output.NewError(output.ValidationError,
			fmt.Sprintf("unsupported resolver endpoint scheme %q (expected https)", u.Scheme), nil)
	}
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds maximum size of %d bytes", maxBytes)
	}
	return body, nil
}

func decodeHash32(name, hexStr string) ([]byte, error) {
	b, err := hexutil.Decode(hexStr)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", name, err)
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("invalid %s length: got %d bytes, want 32", name, len(b))
	}
	return b, nil
}

// getPermit fetch DID permit from resolver
func getPermit(endpoint, address string) (*Permit, error) {
	if err := validateResolverEndpoint(endpoint); err != nil {
		return nil, err
	}
	resp, err := resolverHTTPClient().Get(strings.TrimRight(endpoint, "/") + "/did/" + address + "/permit")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, _resolverMaxResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("resolver returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var data Permit
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

// signType sign typed message
func signType(key *ecdsa.PrivateKey, separator, hash string) (*Signature, error) {
	separatorBytes, err := decodeHash32("DOMAIN_SEPARATOR", separator)
	if err != nil {
		return nil, err
	}
	hashBytes, err := decodeHash32("permitHash", hash)
	if err != nil {
		return nil, err
	}

	data := make([]byte, 0, 2+len(separatorBytes)+len(hashBytes))
	data = append(data, 0x19, 0x01)
	data = append(data, separatorBytes...)
	data = append(data, hashBytes...)
	sha := sha3.NewLegacyKeccak256()
	sha.Write(data)
	signHash := sha.Sum(nil)

	sig, err := crypto.Sign(signHash, key)
	if err != nil {
		return nil, err
	}
	v := new(big.Int).SetBytes([]byte{sig[64] + 27})

	return &Signature{
		R: hexutil.Encode(sig[:32]),
		S: hexutil.Encode(sig[32:64]),
		V: v.Uint64(),
	}, nil
}

// loadPrivateKey load private key and address from signer
func loadPrivateKey() (iotexcrypto.PrivateKey, *ecdsa.PrivateKey, string, error) {
	signer, err := action.Signer()
	if err != nil {
		return nil, nil, "", output.NewError(output.InputError, "failed to get signer addr", err)
	}
	fmt.Printf("Enter password #%s:\n", signer)
	password, err := util.ReadSecretFromStdin()
	if err != nil {
		return nil, nil, "", output.NewError(output.InputError, "failed to get password", err)
	}
	pri, err := account.PrivateKeyFromSigner(signer, password)
	if err != nil {
		return nil, nil, "", output.NewError(output.InputError, "failed to decrypt key", err)
	}
	ecKey, ok := pri.EcdsaPrivateKey().(*ecdsa.PrivateKey)
	if !ok {
		pri.Zero()
		return nil, nil, "", output.NewError(output.CryptoError, "signer key is not an ECDSA key", nil)
	}
	ethAddress, err := addrutil.IoAddrToEvmAddr(signer)
	if err != nil {
		pri.Zero()
		return nil, nil, "", output.NewError(output.AddressError, "", err)
	}

	return pri, ecKey, ethAddress.String(), nil
}

// loadPublicKey load public key by private key
func loadPublicKey(key *ecdsa.PrivateKey) ([]byte, error) {
	publicKey := key.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, output.NewError(output.ConvertError, "generate public key error", nil)
	}
	return crypto.FromECDSAPub(publicKeyECDSA), nil
}

func formatPermitSummary(endpoint, addr string, permit *Permit) string {
	return fmt.Sprintf(
		"DID permit signing request:\n  endpoint: %s\n  signer: %s\n  DOMAIN_SEPARATOR: %s\n  permitHash: %s",
		endpoint, addr, permit.Separator, permit.PermitHash,
	)
}

var (
	_resolveSignerAddress = resolveSignerAddress
	_loadPrivateKey       = loadPrivateKey
)

func resolveSignerAddress() (string, error) {
	signer, err := action.Signer()
	if err != nil {
		return "", output.NewError(output.InputError, "failed to get signer addr", err)
	}
	ethAddress, err := addrutil.IoAddrToEvmAddr(signer)
	if err != nil {
		return "", output.NewError(output.AddressError, "", err)
	}
	return ethAddress.String(), nil
}

// signPermit fetch permit and sign and return signature, publicKey and address
func signPermit(endpoint string) (*Signature, []byte, string, error) {
	if err := validateResolverEndpoint(endpoint); err != nil {
		return nil, nil, "", err
	}

	addr, err := _resolveSignerAddress()
	if err != nil {
		return nil, nil, "", err
	}

	permit, err := getPermit(endpoint, addr)
	if err != nil {
		return nil, nil, "", output.NewError(output.InputError, "failed to fetch permit", err)
	}
	if _, err := decodeHash32("DOMAIN_SEPARATOR", permit.Separator); err != nil {
		return nil, nil, "", output.NewError(output.ValidationError, "invalid permit from resolver", err)
	}
	if _, err := decodeHash32("permitHash", permit.PermitHash); err != nil {
		return nil, nil, "", output.NewError(output.ValidationError, "invalid permit from resolver", err)
	}

	if !action.AssumeYes() {
		confirmed, err := output.Confirm(formatPermitSummary(endpoint, addr, permit) + "\nPlease confirm signing this DID permit.\n")
		if err != nil {
			return nil, nil, "", output.NewError(output.InputError, "use -y flag to skip confirmation", err)
		}
		if !confirmed {
			return nil, nil, "", nil
		}
	}

	pri, key, _, err := _loadPrivateKey()
	if err != nil {
		return nil, nil, "", err
	}
	defer pri.Zero()

	publicKey, err := loadPublicKey(key)
	if err != nil {
		return nil, nil, "", err
	}

	signature, err := signType(key, permit.Separator, permit.PermitHash)
	if err != nil {
		return nil, nil, "", output.NewError(output.InputError, "failed to sign typed permit", err)
	}
	return signature, publicKey, addr, nil
}

// postToResolver post data to resolver
func postToResolver(endpointURL string, reqBytes []byte) error {
	if err := validateResolverEndpoint(endpointURL); err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, endpointURL, bytes.NewBuffer(reqBytes))
	if err != nil {
		return output.NewError(output.ConvertError, "failed to create request", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolverHTTPClient().Do(req)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to post request", err)
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, _resolverMaxResponseBytes)
	if err != nil {
		return output.NewError(output.ConvertError, "failed to read response", err)
	}
	output.PrintResult(string(body))
	return nil
}
