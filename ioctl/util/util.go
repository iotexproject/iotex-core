// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh/terminal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/validator"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	// IotxDecimalNum defines the number of decimal digits for IoTeX
	IotxDecimalNum = 18
	// GasPriceDecimalNum defines the number of decimal digits for gas price
	GasPriceDecimalNum = 12
)

// ErrInsecureJwtAuth indicates that attaching a JWT bearer token was refused on an insecure non-loopback connection.
var ErrInsecureJwtAuth = errors.New("refusing to attach JWT bearer token over insecure non-loopback connection")

// IsLoopbackEndpoint reports whether endpoint targets a loopback host (localhost, 127.0.0.0/8, or ::1).
func IsLoopbackEndpoint(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	host := endpoint
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func stripAuthorizationMD(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		return ctx
	}
	hasAuth := false
	for k := range md {
		if strings.EqualFold(k, "authorization") {
			hasAuth = true
			break
		}
	}
	if !hasAuth {
		return ctx
	}
	mdCopy := md.Copy()
	for k := range mdCopy {
		if strings.EqualFold(k, "authorization") {
			delete(mdCopy, k)
		}
	}
	return metadata.NewOutgoingContext(ctx, mdCopy)
}

// InsecureNoAuthDialOptions returns gRPC dial options that strip authorization headers
// so bearer tokens are never sent over plaintext non-loopback connections.
func InsecureNoAuthDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(stripAuthorizationMD(ctx), method, req, reply, cc, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return streamer(stripAuthorizationMD(ctx), desc, cc, method, opts...)
		}),
	}
}

// ExecuteCmd executes cmd with args, and return system output, e.g., help info, and error
func ExecuteCmd(cmd *cobra.Command, args ...string) (string, error) {
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// ConnectToEndpoint starts a new connection
func ConnectToEndpoint(secure bool) (*grpc.ClientConn, error) {
	endpoint := config.ReadConfig.Endpoint
	if endpoint == "" {
		return nil, output.NewError(output.ConfigError, `use "ioctl config set endpoint" to config endpoint first`, nil)
	}
	if !secure {
		opts := []grpc.DialOption{grpc.WithInsecure()}
		if !IsLoopbackEndpoint(endpoint) {
			opts = append(opts, InsecureNoAuthDialOptions()...)
		}
		return grpc.Dial(endpoint, opts...)
	}
	return grpc.Dial(endpoint, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
}

// StringToRau converts different unit string into Rau big int
func StringToRau(amount string, numDecimals int) (*big.Int, error) {
	amountStrings := strings.Split(amount, ".")
	if len(amountStrings) != 1 {
		if len(amountStrings) > 2 || len(amountStrings[1]) > numDecimals {
			return nil, output.NewError(output.ConvertError, "failed to convert string into big int", nil)
		}
		amountStrings[0] += amountStrings[1]
		numDecimals -= len(amountStrings[1])
	}
	if len(amountStrings[0]) == 0 {
		return nil, output.NewError(output.ConvertError, "failed to convert string into big int", nil)
	}
	zeroString := strings.Repeat("0", numDecimals)
	amountStrings[0] += zeroString
	amountRau, ok := new(big.Int).SetString(amountStrings[0], 10)
	if !ok {
		return nil, output.NewError(output.ConvertError, "failed to convert string into big int", nil)
	}
	if amountRau.Sign() < 0 {
		return nil, output.NewError(output.ConvertError, "invalid number that is minus", nil)
	}
	return amountRau, nil
}

// RauToString converts Rau big int into Iotx string
func RauToString(amount *big.Int, numDecimals int) string {
	if numDecimals == 0 {
		return amount.String()
	}
	targetUnit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(numDecimals)), nil)
	amountInt, amountDec := big.NewInt(0), big.NewInt(0)
	amountInt.DivMod(amount, targetUnit, amountDec)
	if amountDec.Sign() != 0 {
		decString := strings.TrimRight(amountDec.String(), "0")
		zeroString := strings.Repeat("0", numDecimals-len(amountDec.String()))
		decString = zeroString + decString
		return amountInt.String() + "." + decString
	}
	return amountInt.String()
}

// StringToIOTX converts Rau string to Iotx string
func StringToIOTX(amount string) (string, error) {
	amountInt, err := StringToRau(amount, 0)
	if err != nil {
		return "", output.NewError(output.ConvertError, "", err)
	}
	return RauToString(amountInt, IotxDecimalNum), nil
}

// stdinLineReader is a shared bufio.Reader for non-TTY stdin.
// It must be reused across calls to avoid losing buffered data when multiple
// passwords are read in sequence (e.g. account create reads password twice).
var stdinLineReader *bufio.Reader

// ReadSecretFromStdin used to safely get password input.
// When stdin is not a terminal (e.g. piped input), it reads a line from stdin instead of using terminal raw mode.
func ReadSecretFromStdin() (string, error) {
	// Non-TTY mode: read password from stdin as a line (supports piped input)
	if !terminal.IsTerminal(int(syscall.Stdin)) {
		if stdinLineReader == nil {
			stdinLineReader = bufio.NewReader(os.Stdin)
		}
		line, err := stdinLineReader.ReadString('\n')
		if err != nil && len(line) == 0 {
			return "", output.NewError(output.InputError, "failed to read password from stdin", err)
		}
		return strings.TrimRight(line, "\r\n"), nil
	}

	// TTY mode: use terminal raw mode for secure input
	signalListener := make(chan os.Signal, 1)
	signal.Notify(signalListener, os.Interrupt)
	routineTerminate := make(chan struct{})
	sta, err := terminal.GetState(int(syscall.Stdin))
	if err != nil {
		return "", output.NewError(output.RuntimeError, "", err)
	}
	go func() {
		for {
			select {
			case <-signalListener:
				err = terminal.Restore(int(syscall.Stdin), sta)
				if err != nil {
					log.L().Error("failed restore terminal", zap.Error(err))
					return
				}
				os.Exit(130)
			case <-routineTerminate:
				return
			}
		}
	}()
	bytePass, err := terminal.ReadPassword(int(syscall.Stdin))
	close(routineTerminate)
	if err != nil {
		return "", output.NewError(output.RuntimeError, "failed to read password", nil)
	}
	return string(bytePass), nil
}

// GetAddress get address from address or alias or context
func GetAddress(in string) (string, error) {
	addr, err := config.GetAddressOrAlias(in)
	if err != nil {
		return "", output.NewError(output.AddressError, "", err)
	}
	return Address(addr)
}

// Address returns the address corresponding to alias. if 'in' is an IoTeX address, returns 'in'
func Address(in string) (string, error) {
	// if in is an eth address, convert it to IoTeX address
	if common.IsHexAddress(in) {
		add, err := address.FromHex(in)
		if err != nil {
			return "", output.NewError(output.AddressError, "", err)
		}
		return add.String(), nil
	}
	if len(in) >= validator.IoAddrLen {
		if err := validator.ValidateAddress(in); err != nil {
			return "", output.NewError(output.ValidationError, in, err)
		}
		return in, nil
	}
	addr, ok := config.ReadConfig.Aliases[in]
	if ok {
		return addr, nil
	}
	return "", output.NewError(output.ConfigError, "cannot find address for alias "+in, nil)
}

// JwtAuth used for ioctl set auth and send for every grpc request
func JwtAuth() (jwt metadata.MD, err error) {
	if config.ReadConfig.Endpoint != "" {
		secure := config.ReadConfig.SecureConnect && !config.Insecure
		if !secure && !IsLoopbackEndpoint(config.ReadConfig.Endpoint) {
			return nil, ErrInsecureJwtAuth
		}
	}
	jwtFile := filepath.Join(os.Getenv("HOME"), ".config", "ioctl", "default", "auth.jwt")
	jwtString, err := os.ReadFile(filepath.Clean(jwtFile))
	if err != nil {
		return nil, err
	}
	return metadata.Pairs("authorization", "bearer "+strings.TrimSpace(string(jwtString))), nil
}

// CheckArgs used for check ioctl cmd arg(s)'s num
func CheckArgs(validNum ...int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if slices.Contains(validNum, len(args)) {
			return nil
		}
		nums := strings.Replace(strings.Trim(fmt.Sprint(validNum), "[]"), " ", " or ", -1)
		return fmt.Errorf("accepts "+nums+" arg(s), received %d", len(args))
	}
}

// TrimHexPrefix removes 0x prefix from a string if it has
func TrimHexPrefix(s string) string {
	return strings.TrimPrefix(s, "0x")
}

// ParseHdwPath parse hdwallet path
func ParseHdwPath(addressOrAlias string) (uint32, uint32, uint32, error) {
	// parse derive path
	// for hdw::1/1/2, return 1, 1, 2
	// for hdw::1/2, treat as default account = 0, return 0, 1, 2
	args := strings.Split(addressOrAlias[5:], "/")
	if len(args) < 2 || len(args) > 3 {
		return 0, 0, 0, output.NewError(output.ValidationError, "derivation path error", nil)
	}

	arg := make([]uint32, 3)
	j := 0
	for i := 3 - len(args); i < 3; i++ {
		u64, err := strconv.ParseUint(args[j], 10, 32)
		if err != nil {
			return 0, 0, 0, output.NewError(output.InputError, fmt.Sprintf("%v must be integer value", args[j]), err)
		}
		arg[i] = uint32(u64)
		j++
	}
	return arg[0], arg[1], arg[2], nil
}

// AliasIsHdwalletKey check whether to use hdwallet key
func AliasIsHdwalletKey(addressOrAlias string) bool {
	return strings.HasPrefix(strings.ToLower(addressOrAlias), "hdw::")
}
