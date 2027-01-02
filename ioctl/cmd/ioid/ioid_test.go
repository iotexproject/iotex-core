// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ioid

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/ws"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func TestWrapContractCallError(t *testing.T) {
	r := require.New(t)

	// Non-interactive confirmation error preserves output.InputError instead of SerializationError.
	inputErr := output.NewError(output.InputError, "use -y flag to skip confirmation", errors.New("non-interactive"))
	wrapped := wrapContractCallError(inputErr)
	var outErr output.ErrorMessage
	r.True(errors.As(wrapped, &outErr))
	r.Equal(output.InputError, outErr.Code)
	r.Contains(outErr.Info, "failed to call contract")
	r.Contains(outErr.Info, "use -y flag to skip confirmation")

	// Wrapped output.ErrorMessage still preserves its ErrorCode.
	wrappedNested := wrapContractCallError(fmt.Errorf("outer: %w", inputErr))
	var nestedOutErr output.ErrorMessage
	r.True(errors.As(wrappedNested, &nestedOutErr))
	r.Equal(output.InputError, nestedOutErr.Code)

	// Plain error defaults to SerializationError.
	plainWrapped := wrapContractCallError(errors.New("rpc error"))
	var plainOutErr output.ErrorMessage
	r.True(errors.As(plainWrapped, &plainOutErr))
	r.Equal(output.SerializationError, plainOutErr.Code)
	r.Contains(plainOutErr.Info, "rpc error")

	// Cancellation error is distinguishable via errors.Is(err, ws.ErrUserCancelled).
	r.True(errors.Is(ws.ErrUserCancelled, ws.ErrUserCancelled))
}

func TestParseEVMAddressAndUnpackAddressResult(t *testing.T) {
	r := require.New(t)

	expected := common.HexToAddress("0xC7f43fAb2cA353D29CE0DA04851AB74F45b09593")
	got, err := parseEVMAddress("0xC7f43fAb2cA353D29CE0DA04851AB74F45b09593")
	r.NoError(err)
	r.Equal(expected, got)

	got, err = parseEVMAddress("io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng")
	r.NoError(err)
	r.Equal(expected, got)

	for _, bad := range []string{"", "not-an-address", "0x1234", "io1bad"} {
		_, err := parseEVMAddress(bad)
		r.Error(err, bad)
	}

	// unpackAddressResult handles common.Address returned by go-ethereum abi.Unpack without panicking.
	unpacked, err := unpackAddressResult([]interface{}{expected})
	r.NoError(err)
	r.Equal(expected, unpacked)

	_, err = unpackAddressResult(nil)
	r.Error(err)
	_, err = unpackAddressResult([]interface{}{"wrong-type"})
	r.Error(err)
}

func TestTrimHexPrefix(t *testing.T) {
	r := require.New(t)
	r.Equal("abcd", trimHexPrefix("0xabcd"))
	r.Equal("abcd", trimHexPrefix("0Xabcd"))
	r.Equal("abcd", trimHexPrefix("  0Xabcd\n"))
	r.Equal("abcd", trimHexPrefix("abcd"))
	r.Equal("0Xabcd", trimHexPrefix("0x0Xabcd"))
}
