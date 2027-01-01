// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ws

import (
	"context"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

const (
	testSenderAddr   = "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r"
	testContractAddr = "io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7"
)

func newTestContractCaller(t *testing.T) (*ContractCaller, *stubAPIClient) {
	t.Helper()
	r := require.New(t)
	parsedABI, err := abi.JSON(strings.NewReader(`[{"name":"ping","type":"function","inputs":[],"outputs":[]}]`))
	r.NoError(err)
	sender, err := address.FromString(testSenderAddr)
	r.NoError(err)
	contract, err := address.FromString(testContractAddr)
	r.NoError(err)

	stub := &stubAPIClient{}
	caller := &ContractCaller{
		sender:   sender,
		contract: contract,
		client:   stub,
		ctx:      context.Background(),
		abi:      parsedABI,
		chainID:  1,
		amount:   big.NewInt(0),
	}
	return caller, stub
}

func withConfirmationState(t *testing.T, nonInteractive, assumeYes bool) {
	t.Helper()
	origNonInteractive := output.NonInteractive
	origAssumeYes := AssumeYes
	output.NonInteractive = nonInteractive
	AssumeYes = assumeYes
	t.Cleanup(func() {
		output.NonInteractive = origNonInteractive
		AssumeYes = origAssumeYes
	})
}

func withStdinResponse(t *testing.T, response string) {
	t.Helper()
	r := require.New(t)
	origStdin := os.Stdin
	stdinR, stdinW, err := os.Pipe()
	r.NoError(err)
	_, err = stdinW.WriteString(response)
	r.NoError(err)
	r.NoError(stdinW.Close())
	os.Stdin = stdinR
	t.Cleanup(func() {
		os.Stdin = origStdin
		_ = stdinR.Close()
	})
}

type stubAPIClient struct {
	iotexapi.APIServiceClient
	sendCalled bool
}

func (s *stubAPIClient) SuggestGasPrice(context.Context, *iotexapi.SuggestGasPriceRequest, ...grpc.CallOption) (*iotexapi.SuggestGasPriceResponse, error) {
	return &iotexapi.SuggestGasPriceResponse{GasPrice: 1_000_000_000_000}, nil
}

func (s *stubAPIClient) GetAccount(context.Context, *iotexapi.GetAccountRequest, ...grpc.CallOption) (*iotexapi.GetAccountResponse, error) {
	return &iotexapi.GetAccountResponse{
		AccountMeta: &iotextypes.AccountMeta{
			Address:      "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r",
			Balance:      "1000000000000000000000",
			PendingNonce: 5,
		},
	}, nil
}

func (s *stubAPIClient) EstimateActionGasConsumption(context.Context, *iotexapi.EstimateActionGasConsumptionRequest, ...grpc.CallOption) (*iotexapi.EstimateActionGasConsumptionResponse, error) {
	return &iotexapi.EstimateActionGasConsumptionResponse{Gas: 100000}, nil
}

func (s *stubAPIClient) SendAction(context.Context, *iotexapi.SendActionRequest, ...grpc.CallOption) (*iotexapi.SendActionResponse, error) {
	s.sendCalled = true
	return &iotexapi.SendActionResponse{ActionHash: "0xdeadbeef"}, nil
}

func TestContractCallerFormatCallSummary(t *testing.T) {
	r := require.New(t)
	sender, err := address.FromString("io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r")
	r.NoError(err)
	contract, err := address.FromString("io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7")
	r.NoError(err)

	caller := &ContractCaller{
		sender:   sender,
		contract: contract,
		chainID:  1,
		amount:   big.NewInt(1_000_000_000_000_000_000),
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(5).
		SetGasLimit(100000).
		SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetChainID(1).
		SetAction(action.NewExecution(contract.String(), caller.amount, nil)).
		Build()

	summary := caller.formatCallSummary("applyIoIDs", elp)
	r.Contains(summary, sender.String())
	r.Contains(summary, contract.String())
	r.Contains(summary, "applyIoIDs")
	r.Contains(summary, "gasLimit: 100000")
	r.Contains(summary, "gasPrice: 1000000000000 rau")
	r.Contains(summary, "1 IOTX")

	// Overloaded ABI methods (e.g. register0 -> register) display their RawName.
	overloadedABI, err := abi.JSON(strings.NewReader(`[
		{"name":"register","type":"function","inputs":[{"name":"name","type":"string"}],"outputs":[]},
		{"name":"register","type":"function","inputs":[{"name":"name","type":"string"},{"name":"typ","type":"uint8"}],"outputs":[]}
	]`))
	r.NoError(err)
	caller.abi = overloadedABI
	regSummary := caller.formatCallSummary("register0", elp)
	r.Contains(regSummary, "method: register\n")
	r.NotContains(regSummary, "register0")
}

func TestUpdateProjectConfirmsBeforeUpload(t *testing.T) {
	r := require.New(t)
	withConfirmationState(t, false, false)
	withStdinResponse(t, "no\n")

	// Passing a non-existent file proves confirmation happened before reading/uploading.
	_, err := updateProject(big.NewInt(7), "/nonexistent/path/project.wasm", "")
	r.True(errors.Is(err, ErrUserCancelled))
}

func TestContractCallerCallRequiresConfirmation(t *testing.T) {
	r := require.New(t)
	withConfirmationState(t, true, false)

	caller, stub := newTestContractCaller(t)
	_, err := caller.Call("ping")
	r.Error(err)
	r.Contains(err.Error(), "use -y flag to skip confirmation")
	var outErr output.ErrorMessage
	r.True(errors.As(err, &outErr))
	r.Equal(output.InputError, outErr.Code)
	r.False(stub.sendCalled)
}

func TestContractCallerSetAssumeYesSkipsConfirmation(t *testing.T) {
	origWallet := config.ReadConfig.Wallet
	config.ReadConfig.Wallet = t.TempDir()
	t.Cleanup(func() { config.ReadConfig.Wallet = origWallet })

	cases := []struct {
		name           string
		nonInteractive bool
		stdin          string
	}{
		{name: "non-interactive", nonInteractive: true},
		{name: "interactive declined stdin ignored", nonInteractive: false, stdin: "no\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			withConfirmationState(t, tc.nonInteractive, false)
			if tc.stdin != "" {
				withStdinResponse(t, tc.stdin)
			}

			caller, stub := newTestContractCaller(t)
			caller.SetAssumeYes(true)

			_, err := caller.Call("ping")
			r.Error(err)
			r.Contains(err.Error(), "failed to get private key")
			r.NotContains(err.Error(), "use -y flag to skip confirmation")
			r.False(errors.Is(err, ErrUserCancelled))
			r.False(stub.sendCalled)
		})
	}
}

func TestHandleCallAndCommandError(t *testing.T) {
	r := require.New(t)
	origFormat := output.Format
	output.Format = ""
	t.Cleanup(func() { output.Format = origFormat })

	// User cancellation propagates unwrapped and handleCommandError exits cleanly (nil).
	wrappedCancel := handleCallError(ErrUserCancelled, "failed to call contract")
	r.True(errors.Is(wrappedCancel, ErrUserCancelled))
	r.NoError(handleCommandError(wrappedCancel))

	// Non-interactive confirmation InputError preserves its ErrorCode across handleCallError and handleCommandError.
	inputErr := output.NewError(output.InputError, "use -y flag to skip confirmation", errors.New("non-interactive"))
	wrappedInput := handleCallError(inputErr, "failed to call contract")
	var outErr output.ErrorMessage
	r.True(errors.As(wrappedInput, &outErr))
	r.Equal(output.InputError, outErr.Code)
	r.Contains(outErr.Info, "failed to call contract")
	r.Contains(outErr.Info, "use -y flag to skip confirmation")

	cmdErr := handleCommandError(wrappedInput)
	r.Error(cmdErr)
	var cmdOutErr output.ErrorMessage
	r.True(errors.As(cmdErr, &cmdOutErr))
	r.Equal(output.InputError, cmdOutErr.Code)

	// Plain non-output errors remain wrapped errors.
	plainErr := handleCallError(errors.New("rpc timeout"), "failed to call contract")
	r.Error(plainErr)
	r.Contains(plainErr.Error(), "failed to call contract")
	r.Contains(plainErr.Error(), "rpc timeout")
}

func TestContractCallerCallUserCancelled(t *testing.T) {
	r := require.New(t)
	withConfirmationState(t, false, false)
	withStdinResponse(t, "no\n")

	origFormat := output.Format
	output.Format = "json"
	t.Cleanup(func() { output.Format = origFormat })

	caller, stub := newTestContractCaller(t)
	_, err := caller.Call("ping")
	r.True(errors.Is(err, ErrUserCancelled))
	r.False(stub.sendCalled)

	// Command-level error handler must return nil (clean exit 0, no second JSON error).
	r.NoError(handleCommandError(handleCallError(err, "failed to call contract")))
}
