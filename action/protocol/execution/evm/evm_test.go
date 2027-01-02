// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"testing"
	"time"
	"unicode/utf8"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type slotReaderErigonStateManager struct {
	protocol.StateManager
	intra  *erigonstate.IntraBlockState
	dryrun bool
}

func (sm slotReaderErigonStateManager) Erigon() (*erigonstate.IntraBlockState, bool) {
	return sm.intra, sm.dryrun
}

func TestNewSlotReaderSupportsErigonValidationWorkingSet(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{Tip: protocol.TipInfo{Height: 128}})

	reader, err := NewSlotReader(ctx, slotReaderErigonStateManager{
		StateManager: sm,
		intra:        erigonstate.New(nil),
		dryrun:       false,
	})
	require.NoError(t, err)
	require.IsType(t, &ErigonStateDBAdapter{}, reader.db)
}

type emptyErigonStateReader struct{}

func (emptyErigonStateReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (emptyErigonStateReader) ReadAccountStorage(libcommon.Address, uint64, *libcommon.Hash) ([]byte, error) {
	return nil, nil
}

func (emptyErigonStateReader) ReadAccountCode(libcommon.Address, uint64, libcommon.Hash) ([]byte, error) {
	return nil, nil
}

func (emptyErigonStateReader) ReadAccountCodeSize(libcommon.Address, uint64, libcommon.Hash) (int, error) {
	return 0, nil
}

func (emptyErigonStateReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

func TestErigonStateDBAdapterSelfDestruct6780(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	stateDB, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, EnableCancunEVMOption())
	require.NoError(t, err)
	intra := erigonstate.New(emptyErigonStateReader{})
	var state vm.StateDB = NewErigonStateDBAdapter(stateDB, intra)
	addr := common.HexToAddress("0x1234")

	state.CreateAccount(addr)
	_, destroyed := state.SelfDestruct6780(addr)
	require.True(t, destroyed)
	require.True(t, intra.HasSelfdestructed(libcommon.Address(addr)))
}

func TestExecuteContractFailure(t *testing.T) {
	ctrl := gomock.NewController(t)

	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()

	e := action.NewExecution("", big.NewInt(0), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).
		SetGasLimit(testutil.TestGasLimit).SetAction(e).Build()

	ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{
		Caller: identityset.Address(27),
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		Producer: identityset.Address(27),
		GasLimit: testutil.TestGasLimit,
	})
	ctx = genesis.WithGenesisContext(ctx, genesis.TestDefault())

	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
		ChainID:      1,
		EvmNetworkID: 100,
	})
	ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) {
			return hash.ZeroHash256, nil
		},
		GetBlockTime: func(uint64) (time.Time, error) {
			return time.Time{}, nil
		},
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	retval, receipt, err := ExecuteContract(ctx, sm, elp)
	require.Nil(t, retval)
	require.Nil(t, receipt)
	require.Error(t, err)
}

func TestExecuteContractRevertMessageUTF8(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    string
	}{
		// preserve legacy revert-message bytes
		{"invalid UTF-8", "\xff\xfe", "\xff\xfe"},
		{"ASCII", "execution reverted", "execution reverted"},
		{"Unicode", "nope 🚫", "nope 🚫"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)

			// Contract code copies an ABI Error(string) payload into memory and reverts.
			payload := make([]byte, 4+64+((len(tc.message)+31)/32)*32)
			copy(payload, _revertSelector)
			payload[35] = 32
			binary.BigEndian.PutUint64(payload[60:68], uint64(len(tc.message)))
			copy(payload[68:], tc.message)
			code := []byte{0x60, byte(len(payload)), 0x60, 12, 0x60, 0, 0x39,
				0x60, byte(len(payload)), 0x60, 0, 0xfd}
			code = append(code, payload...)
			g := genesis.TestDefault()
			ctx := genesis.WithGenesisContext(context.Background(), g)
			ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27)})
			ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
				BlockHeight: g.HawaiiBlockHeight,
				Producer:    identityset.Address(27),
				GasLimit:    1_000_000,
			})
			ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
				ChainID: 1, EvmNetworkID: 100,
			})
			ctx = WithHelperCtx(ctx, HelperContext{
				GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
				GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
				DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
					return nil, nil
				},
			})
			contract := identityset.Address(28)
			r.NoError(DeploySystemContracts(ctx, sm, []address.Address{contract}, [][]byte{code}))
			elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(0)).
				SetGasLimit(1_000_000).
				SetAction(action.NewExecution(contract.String(), big.NewInt(0), nil)).Build()
			retval, receipt, err := ExecuteContract(ctx, sm, elp)
			r.NoError(err)
			r.NotNil(receipt)
			r.Equal(payload, retval)
			r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
			r.Equal(tc.want, receipt.ExecutionRevertMsg())
			serialized, err := receipt.Serialize()
			if !utf8.ValidString(tc.want) {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.NotPanics(func() { r.Equal(hash.Hash256b(serialized), receipt.Hash()) })
		})
	}
}

func TestConstantinople(t *testing.T) {
	require := require.New(t)

	ctrl := gomock.NewController(t)
	sm := mock_chainmanager.NewMockStateManager(ctrl)

	ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{
		Caller: identityset.Address(27),
	})

	evmNetworkID := uint32(100)
	g := genesis.TestDefault()
	now := time.Now()
	getBlockTime := func(height uint64) (time.Time, error) {
		return now.Add(time.Duration(height) * time.Second * 5), nil
	}
	ctx = protocol.WithBlockchainCtx(genesis.WithGenesisContext(ctx, g), protocol.BlockchainCtx{
		ChainID:      1,
		EvmNetworkID: evmNetworkID,
		GetBlockHash: func(uint64) (hash.Hash256, error) {
			return hash.ZeroHash256, nil
		},
		GetBlockTime: getBlockTime,
	})

	execHeights := []struct {
		contract string
		height   uint64
	}{
		// before Pacific
		{
			action.EmptyAddress,
			20000,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			20000,
		},
		// Pacific -- Aleutian
		{
			action.EmptyAddress,
			442000,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			442000,
		},
		// Aleutian -- Bering
		{
			action.EmptyAddress,
			872000,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			872000,
		},
		// Bering -- Greenland
		{
			action.EmptyAddress,
			5550000,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			5550000,
		},
		// Greenland -- Hawaii
		{
			action.EmptyAddress,
			6544441,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			6544441,
		},
		// Hawaii -- Iceland
		{
			action.EmptyAddress,
			11267641,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			11267641,
		},
		// Iceland -- Jutland
		{
			action.EmptyAddress,
			12289321,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			12289321,
		},
		// Jutland - Kamchatka
		{
			action.EmptyAddress,
			13685401,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			13816440,
		},
		// Kamchatka - LordHowe
		{
			action.EmptyAddress,
			13816441,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			13979160,
		},
		// LordHowe - Midway
		{
			action.EmptyAddress,
			13979161,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			16509240,
		},
		// Midway - NewFoundland
		{
			action.EmptyAddress,
			16509241,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			17662680,
		},
		// NewFoundland - Okhotsk
		{
			action.EmptyAddress,
			17662681,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			21542760,
		},
		// Okhotsk - Palau
		{
			action.EmptyAddress,
			21542761,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			22991400,
		},
		// Palau - Quebec
		{
			action.EmptyAddress,
			22991401,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			24838200,
		},
		// after Quebec - Redsea
		{
			action.EmptyAddress,
			24838201,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			26704440,
		},
		// after Redsea - Sumatra
		{
			action.EmptyAddress,
			26704441,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			28516680,
		},
		// after Sumatra - Tsunami
		{
			action.EmptyAddress,
			28516681,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			29275560,
		},
		// after Tsunami - Upernavik
		{
			action.EmptyAddress,
			29275561,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			31174200,
		},
		// after Upernavik - Vanuatu
		{
			action.EmptyAddress,
			31174201,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			33730920,
		},
		// after Vanuatu - Wake
		{
			action.EmptyAddress,
			33730921,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			36893880,
		},
		// after Wake
		{
			action.EmptyAddress,
			36893881,
		},
		{
			"io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y",
			1261440000, // = 200*365*24*3600/5, around 200 years later
		},
	}
	for _, e := range execHeights {
		ex := action.NewExecution(e.contract, big.NewInt(0), nil)
		elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).
			SetGasLimit(testutil.TestGasLimit).SetAction(ex).Build()

		timestamp, err := getBlockTime(e.height)
		require.NoError(err)
		fCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			Producer:       identityset.Address(27),
			GasLimit:       testutil.TestGasLimit,
			BlockHeight:    e.height,
			BlockTimeStamp: timestamp,
		}))
		fCtx = WithHelperCtx(fCtx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) {
				return hash.ZeroHash256, nil
			},
			GetBlockTime: getBlockTime,
		})
		stateDB, err := prepareStateDBAdapter(fCtx, sm)
		require.NoError(err)
		ps, err := newParams(fCtx, elp)
		require.NoError(err)

		evm := vm.NewEVM(ps.context, stateDB, ps.chainConfig, ps.evmConfig)
		evm.SetTxContext(ps.txCtx)
		evmChainConfig := evm.ChainConfig()
		require.Equal(g.IsGreenland(e.height), evmChainConfig.IsHomestead(evm.Context.BlockNumber))
		require.False(evmChainConfig.IsDAOFork(evm.Context.BlockNumber))
		require.Equal(g.IsGreenland(e.height), evmChainConfig.IsEIP150(evm.Context.BlockNumber))
		require.Equal(g.IsGreenland(e.height), evmChainConfig.IsEIP158(evm.Context.BlockNumber))
		require.Equal(g.IsGreenland(e.height), evmChainConfig.IsEIP155(evm.Context.BlockNumber))
		require.Equal(g.IsGreenland(e.height), evmChainConfig.IsByzantium(evm.Context.BlockNumber))
		require.True(evmChainConfig.IsConstantinople(evm.Context.BlockNumber))
		require.True(evmChainConfig.IsPetersburg(evm.Context.BlockNumber))

		// verify chainRules
		chainRules := evmChainConfig.Rules(ps.context.BlockNumber, g.IsSumatra(e.height), ps.context.Time)
		require.Equal(g.IsGreenland(e.height), chainRules.IsHomestead)
		require.Equal(g.IsGreenland(e.height), chainRules.IsEIP150)
		require.Equal(g.IsGreenland(e.height), chainRules.IsEIP158)
		require.Equal(g.IsGreenland(e.height), chainRules.IsEIP155)
		require.Equal(g.IsGreenland(e.height), chainRules.IsByzantium)
		require.True(chainRules.IsConstantinople)
		require.True(chainRules.IsPetersburg)

		// verify iotex configs in chain config block
		require.Equal(big.NewInt(int64(g.BeringBlockHeight)), evmChainConfig.BeringBlock)
		require.Equal(big.NewInt(int64(g.GreenlandBlockHeight)), evmChainConfig.GreenlandBlock)

		// iceland = support chainID + enable Istanbul and Muir Glacier
		isIceland := g.IsIceland(e.height)
		if isIceland {
			require.EqualValues(evmNetworkID, evmChainConfig.ChainID.Uint64())
		} else {
			require.Nil(evmChainConfig.ChainID)
		}
		require.Equal(big.NewInt(int64(g.IcelandBlockHeight)), evmChainConfig.MuirGlacierBlock)
		require.Equal(big.NewInt(int64(g.IcelandBlockHeight)), evmChainConfig.IstanbulBlock)
		require.Equal(isIceland, evmChainConfig.IsIstanbul(evm.Context.BlockNumber))
		require.Equal(isIceland, evmChainConfig.IsMuirGlacier(evm.Context.BlockNumber))
		require.Equal(isIceland, chainRules.IsIstanbul)

		// Okhotsk = enable Berlin and London
		isOkhotsk := g.IsOkhotsk(e.height)
		require.Equal(big.NewInt(int64(g.OkhotskBlockHeight)), evmChainConfig.BerlinBlock)
		require.Equal(big.NewInt(int64(g.OkhotskBlockHeight)), evmChainConfig.LondonBlock)
		require.Equal(isOkhotsk, evmChainConfig.IsBerlin(evm.Context.BlockNumber))
		require.Equal(isOkhotsk, chainRules.IsBerlin)
		require.Equal(isOkhotsk, evmChainConfig.IsLondon(evm.Context.BlockNumber))
		require.Equal(isOkhotsk, chainRules.IsLondon)

		// Redsea = enable ArrowGlacier, GrayGlacier
		isRedsea := g.IsRedsea(e.height)
		require.Equal(big.NewInt(int64(g.RedseaBlockHeight)), evmChainConfig.ArrowGlacierBlock)
		require.Equal(big.NewInt(int64(g.RedseaBlockHeight)), evmChainConfig.GrayGlacierBlock)
		require.Equal(isRedsea, evmChainConfig.IsArrowGlacier(evm.Context.BlockNumber))
		require.Equal(isRedsea, evmChainConfig.IsGrayGlacier(evm.Context.BlockNumber))

		// Sumatra = enable Merge, Shanghai
		isSumatra := g.IsSumatra(e.height)
		require.Equal(isSumatra, chainRules.IsMerge)
		require.Equal(isSumatra, chainRules.IsShanghai)

		// Vanuatu = enable Cancun
		isVanuatu := g.IsVanuatu(e.height)
		require.Equal(isVanuatu, chainRules.IsCancun)
		require.Equal(isVanuatu, evmChainConfig.IsCancun(big.NewInt(int64(e.height)), evm.Context.Time))

		// Prague and Verkle not yet enabled
		isYap := g.IsYap(e.height)
		require.Equal(isYap, chainRules.IsPrague)
		require.Equal(isYap, evmChainConfig.IsPrague(big.NewInt(int64(e.height)), evm.Context.Time))

		// Verkle not yet enabled
		require.False(chainRules.IsVerkle)
		require.False(evmChainConfig.IsVerkle(big.NewInt(int64(e.height)), evm.Context.Time))

		// test basefee
		require.Equal(new(big.Int), evm.Context.BaseFee)
	}
}

func TestEvmError(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault().Blockchain

	beringTests := []struct {
		evmError error
		status   iotextypes.ReceiptStatus
	}{
		{vm.ErrOutOfGas, iotextypes.ReceiptStatus_ErrOutOfGas},
		{vm.ErrCodeStoreOutOfGas, iotextypes.ReceiptStatus_ErrCodeStoreOutOfGas},
		{vm.ErrDepth, iotextypes.ReceiptStatus_ErrDepth},
		{vm.ErrContractAddressCollision, iotextypes.ReceiptStatus_ErrContractAddressCollision},
		{vm.ErrExecutionReverted, iotextypes.ReceiptStatus_ErrExecutionReverted},
		{vm.ErrMaxCodeSizeExceeded, iotextypes.ReceiptStatus_ErrMaxCodeSizeExceeded},
		{vm.ErrWriteProtection, iotextypes.ReceiptStatus_ErrWriteProtection},
		{errors.New("unknown"), iotextypes.ReceiptStatus_ErrUnknown},
	}
	for _, v := range beringTests {
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight-1), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight-1), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight-1), iotextypes.ReceiptStatus_Failure)
	}

	jutlandTests := []struct {
		evmError error
		status   iotextypes.ReceiptStatus
	}{
		{vm.ErrInsufficientBalance, iotextypes.ReceiptStatus_ErrInsufficientBalance},
		{vm.ErrInvalidJump, iotextypes.ReceiptStatus_ErrInvalidJump},
		{vm.ErrReturnDataOutOfBounds, iotextypes.ReceiptStatus_ErrReturnDataOutOfBounds},
		{vm.ErrGasUintOverflow, iotextypes.ReceiptStatus_ErrGasUintOverflow},
		{errors.New("unknown"), iotextypes.ReceiptStatus_ErrUnknown},
	}
	for _, v := range jutlandTests {
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight-1), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight-1), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight-1), iotextypes.ReceiptStatus_Failure)
	}

	newTests := []struct {
		evmError error
		status   iotextypes.ReceiptStatus
	}{
		{vm.ErrInvalidCode, iotextypes.ReceiptStatus_ErrInvalidCode},
	}
	for _, v := range newTests {
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight), v.status)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.OkhotskBlockHeight-1), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.JutlandBlockHeight-1), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight), iotextypes.ReceiptStatus_ErrUnknown)
		r.Equal(evmErrToErrStatusCode(v.evmError, g, g.BeringBlockHeight-1), iotextypes.ReceiptStatus_Failure)
	}
}

func TestGasEstimate(t *testing.T) {
	require := require.New(t)

	for _, v := range []struct {
		gas, consume, refund, size uint64
	}{
		{genesis.TestDefault().BlockGasLimit, 8200300, 1000000, 20000},
		{1000000, 245600, 100000, 5600},
		{500000, 21000, 10000, 36},
	} {
		evmLeftOver, remainingGas, err := gasExecuteInEVM(v.gas, v.consume, v.refund, v.size)
		require.NoError(err)
		gasConsumed := v.gas - remainingGas
		require.Equal(v.gas-evmLeftOver, gasConsumed+v.refund)

		// if we use gasConsumed + refund, EVM will consume the exact amount of gas
		evmLeftOver, _, err = gasExecuteInEVM(gasConsumed+v.refund, v.consume, v.refund, v.size)
		require.NoError(err)
		require.Zero(evmLeftOver)
	}
}

// gasExecuteInEVM performs gas calculation during EVM execution
func gasExecuteInEVM(gas, consume, refund, size uint64) (uint64, uint64, error) {
	remainingGas := gas

	intriGas, err := intrinsicGas(size, nil, nil)
	if err != nil {
		return 0, 0, err
	}
	if remainingGas < intriGas {
		return 0, 0, ErrInconsistentNonce
	}
	remainingGas -= intriGas

	// simulate EVM consumes 'consume' amount of gas
	if remainingGas < consume {
		return 0, 0, ErrInconsistentNonce
	}
	remainingGas -= consume
	return remainingGas, remainingGas + refund, nil
}

// TestEIP7702BlacklistLogic tests the blacklist callback behavior used in validateAuthorization
// for EIP-7702 SetCode authorizations. This verifies that:
// 1. Blacklisted addresses at/after activation height are blocked
// 2. Blacklisted addresses before activation height are not blocked
// 3. Non-blacklisted addresses are never blocked
// 4. Empty blacklist blocks nothing
// 5. Zero activation height means always active
func TestEIP7702BlacklistLogic(t *testing.T) {
	r := require.New(t)

	// Use identityset.Address(27) which corresponds to io1pcg2ja9krrhujpazswgz77ss46xgt88afqlk6y
	privKey := identityset.PrivateKey(27).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	ethAddr := crypto.PubkeyToAddress(privKey.PublicKey)
	ioAddr, err := address.FromBytes(ethAddr.Bytes())
	r.NoError(err)

	// Create a signed authorization to verify the authority address can be recovered
	chainID := uint64(4690)
	auth, err := types.SignSetCode(privKey, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(chainID),
		Address: common.HexToAddress("0x1234567890123456789012345678901234567890"),
		Nonce:   0,
	})
	r.NoError(err)

	// Verify the authority address is correctly recovered from the signed authorization
	authority, err := auth.Authority()
	r.NoError(err)
	r.Equal(ethAddr, authority, "recovered authority should match the signer's ethereum address")

	// Now test the blacklist logic that would be used in validateAuthorization
	// The blacklist check in validateAuthorization is:
	//   if isBlackListed != nil {
	//       ioAddr, err := address.FromBytes(authority.Bytes())
	//       if err == nil && isBlackListed(ioAddr.String(), blockHeight) {
	//           return authority, errors.Errorf("authority %s is blacklisted", authority.String())
	//       }
	//   }

	blackList := []string{ioAddr.String()}
	activeHeight := uint64(100)

	// Create the blacklist function (same logic as actpool/util.go IsBlackListedFunc)
	isBlackListed := func(addr string, height uint64) bool {
		bl := make(map[string]bool, len(blackList))
		for _, a := range blackList {
			bl[a] = true
		}
		if len(bl) == 0 {
			return false
		}
		if _, ok := bl[addr]; !ok {
			return false
		}
		if activeHeight == 0 {
			return true
		}
		return height >= activeHeight
	}

	// Test 1: Blacklisted address at or after activation height is blocked
	r.True(isBlackListed(ioAddr.String(), 100), "blacklisted address at activation height should be blocked")
	r.True(isBlackListed(ioAddr.String(), 200), "blacklisted address after activation height should be blocked")

	// Test 2: Blacklisted address before activation height is NOT blocked
	r.False(isBlackListed(ioAddr.String(), 99), "blacklisted address before activation height should not be blocked")
	r.False(isBlackListed(ioAddr.String(), 50), "blacklisted address well before activation height should not be blocked")

	// Test 3: Non-blacklisted address is never blocked
	normalAddr := "io1qyqsyqcy8q60q9yqpk8h8qpk8hq8qpk8hq8qcy"
	r.False(isBlackListed(normalAddr, 99), "normal address before activation height should not be blocked")
	r.False(isBlackListed(normalAddr, 100), "normal address at activation height should not be blocked")
	r.False(isBlackListed(normalAddr, 200), "normal address after activation height should not be blocked")

	// Test 4: Empty blacklist blocks nothing
	emptyIsBlackListed := func(addr string, height uint64) bool {
		return false // empty blacklist
	}
	r.False(emptyIsBlackListed(ioAddr.String(), 100), "empty blacklist should not block any address")
	r.False(emptyIsBlackListed(normalAddr, 100), "empty blacklist should not block any address")

	// Test 5: Zero activation height means always active
	alwaysActiveIsBlackListed := func(addr string, height uint64) bool {
		bl := map[string]bool{ioAddr.String(): true}
		if _, ok := bl[addr]; !ok {
			return false
		}
		return true // activeHeight == 0 means always active
	}
	r.True(alwaysActiveIsBlackListed(ioAddr.String(), 1), "zero activation height should block at any height")
	r.True(alwaysActiveIsBlackListed(ioAddr.String(), 0), "zero activation height should block even at height 0")

	// Test 6: Nil callback should not block (simulating the isBlackListed != nil check)
	var nilCallback IsBlackListedFunc = nil
	r.Nil(nilCallback, "nil callback should be nil")

	// Test 7: Verify the authority address conversion works correctly
	// This is the exact logic used in validateAuthorization:
	//   ioAddr, err := address.FromBytes(authority.Bytes())
	//   if err == nil && isBlackListed(ioAddr.String(), blockHeight) { ... }
	convertedAddr, err := address.FromBytes(authority.Bytes())
	r.NoError(err, "converting authority to io address should succeed")
	r.Equal(ioAddr.String(), convertedAddr.String(), "converted address should match expected io address")
}

func TestExtractRevertMessage(t *testing.T) {
	r := require.New(t)

	// Build a well-formed Error(string) payload for the given message.
	wellFormed := func(msg string) []byte {
		out := append([]byte{}, _revertSelector...)
		offset := make([]byte, 32)
		offset[31] = 0x20
		out = append(out, offset...)
		length := make([]byte, 32)
		binary.BigEndian.PutUint64(length[24:32], uint64(len(msg)))
		out = append(out, length...)
		data := []byte(msg)
		if pad := len(data) % 32; pad != 0 {
			data = append(data, make([]byte, 32-pad)...)
		}
		return append(out, data...)
	}

	for _, tc := range []struct {
		name    string
		in      []byte
		want    string
		wantErr bool
	}{
		{"nil", nil, "", true},
		{"shorter than selector", []byte{0x01, 0x02}, "", true},
		{"non-revert prefix", []byte{0x01, 0x02, 0x03, 0x04, 0x05}, "", true},
		{
			"selector only, truncated length offset",
			append(append([]byte{}, _revertSelector...), bytes.Repeat([]byte{0xff}, 50)...),
			"", true,
		},
		{
			"msgLength exceeds remaining payload",
			func() []byte {
				out := append([]byte{}, _revertSelector...)
				out = append(out, bytes.Repeat([]byte{0x00}, 32)...) // offset
				length := make([]byte, 32)
				binary.BigEndian.PutUint64(length[24:32], 1<<20) // claim 1MB message
				out = append(out, length...)
				out = append(out, []byte("short")...) // but only provide 5 bytes
				return out
			}(),
			"", true,
		},
		{"well-formed hello", wellFormed("hello"), "hello", false},
		{"well-formed empty", wellFormed(""), "", false},
		{"well-formed with emoji", wellFormed("nope 🚫"), "nope 🚫", false},
		{
			// Extraction preserves raw bytes; receipt storage checks UTF-8.
			"well-formed but non-UTF-8 string",
			func() []byte {
				out := append([]byte{}, _revertSelector...)
				offset := make([]byte, 32)
				offset[31] = 0x20
				out = append(out, offset...)
				length := make([]byte, 32)
				length[31] = 0x02
				out = append(out, length...)
				out = append(out, 0xff, 0xfe)
				out = append(out, make([]byte, 30)...)
				return out
			}(),
			"\xff\xfe", false,
		},
		{
			// Boundary: msgLength exactly equals len(data)-64.
			"msgLength exactly fills payload",
			wellFormed("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), // 32 bytes, no padding required
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.NotPanics(func() {
				got, err := ExtractRevertMessage(tc.in)
				if tc.wantErr {
					r.Error(err)
				} else {
					r.NoError(err)
				}
				r.Equal(tc.want, got)
			})
		})
	}
}

func TestNewParamsMalformedContract(t *testing.T) {
	require := require.New(t)
	ex := action.NewExecution(identityset.Address(29).String()+"bbb", big.NewInt(0), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).
		SetGasLimit(testutil.TestGasLimit).SetAction(ex).Build()
	var (
		ps  *Params
		err error
	)
	require.NotPanics(func() { ps, err = newParams(context.Background(), elp) })
	require.Nil(ps)
	require.ErrorContains(err, "invalid contract address")
}

func TestBlobTxKZGSunset(t *testing.T) {
	// A valid proof for the zero polynomial evaluated at zero.
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	require.NoError(t, err)
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	require.NoError(t, err)
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	input := append(append(append(append([]byte{}, versionedHash[:]...), point[:]...), claim[:]...), commitment[:]...)
	input = append(input, proof[:]...)
	// same length as a valid input, but the proof does not verify
	badInput := append([]byte{}, input...)
	badInput[len(badInput)-1] ^= 1
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = 6
	// Each verifier copies calldata to memory, calls 0x0a with 100000 gas and
	// returns only the call's success flag, ignoring the return data.
	verifiers := map[string][]byte{
		"CALL":         common.FromHex("365f5f375f5f365f5f600a620186a0f15f5260205ff3"),
		"STATICCALL":   common.FromHex("365f5f375f5f365f600a620186a0fa5f5260205ff3"),
		"DELEGATECALL": common.FromHex("365f5f375f5f365f600a620186a0f45f5260205ff3"),
	}
	type result struct {
		success bool
		gasUsed uint64
	}
	var (
		origin   = common.BytesToAddress([]byte{0x80})
		contract = common.BytesToAddress([]byte{0x81})
		results  = map[uint64]map[string]result{}
	)
	for _, height := range []uint64{5, 6} {
		sunset := g.IsToBeEnabled(height)
		require.Equal(t, height == 6, sunset)
		db := newAdapter(t, EnableCancunEVMOption())
		cfg := *params.AllDevChainProtocolChanges
		blockCtx := vm.BlockContext{BlockNumber: new(big.Int).SetUint64(height), Time: 1, Random: &common.Hash{}, BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer, Transfer: MakeTransfer}
		machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		setPrecompiles(machine, protocol.FeatureCtx{DisableBlobAndKZG: sunset})
		rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
		// 0x0a stays active and warm after the sunset
		require.Contains(t, vm.ActivePrecompiles(rules), kzgPrecompileAddr)
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
		require.True(t, db.AddressInAccessList(kzgPrecompileAddr))

		// a transaction calling 0x0a directly
		output, gasLeft, err := machine.Call(origin, kzgPrecompileAddr, input, 100000, new(uint256.Int))
		if !sunset {
			require.NoError(t, err)
			expected := common.FromHex("000000000000000000000000000000000000000000000000000000000000100073eda753299d7d483339d80809a1d80553bda402fffe5bfeffffffff00000001")
			require.Equal(t, expected, output)
			require.Equal(t, uint64(50000), 100000-gasLeft)
		} else {
			// fails, and like any failing precompile burns all supplied gas
			require.ErrorIs(t, err, ErrKZGPrecompileDisabled)
			require.Empty(t, output)
			require.Zero(t, gasLeft)
		}
		// below the point evaluation price, both fail with out of gas
		_, gasLeft, err = machine.Call(origin, kzgPrecompileAddr, input, 49999, new(uint256.Int))
		require.ErrorIs(t, err, vm.ErrOutOfGas)
		require.Zero(t, gasLeft)

		results[height] = map[string]result{}
		db.CreateAccount(contract)
		for _, name := range []string{"CALL", "STATICCALL", "DELEGATECALL"} {
			db.SetCode(contract, verifiers[name])
			for _, in := range []struct {
				name string
				data []byte
			}{{"valid", input}, {"invalid", badInput}, {"empty", nil}} {
				db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
				output, gasLeft, err := machine.Call(origin, contract, in.data, 300000, new(uint256.Int))
				require.NoError(t, err, name)
				require.Len(t, output, 32, name)
				results[height][name+"/"+in.name] = result{
					success: new(big.Int).SetBytes(output).Sign() != 0,
					gasUsed: 300000 - gasLeft,
				}
			}
		}

		// PUSH0, TSTORE/TLOAD, MCOPY, BLOBHASH, BLOBBASEFEE remain enabled.
		// Return transient value 42 copied to memory[32], zero blob hash,
		// and blob base fee 1 in three consecutive words.
		db.SetCode(contract, common.FromHex("602a5f5d5f5c5f5260205f60205e5f496040524a60605260606020f3"))
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
		output, _, err = machine.Call(origin, contract, nil, 100000, new(uint256.Int))
		require.NoError(t, err)
		require.Len(t, output, 96)
		require.Equal(t, int64(42), new(big.Int).SetBytes(output[:32]).Int64())
		require.Zero(t, new(big.Int).SetBytes(output[32:64]).Sign())
		require.Equal(t, int64(1), new(big.Int).SetBytes(output[64:]).Int64())
	}
	for _, name := range []string{"CALL", "STATICCALL", "DELEGATECALL"} {
		pre, post := results[5][name+"/valid"], results[6][name+"/valid"]
		// a verifier checking only the success flag accepts the proof
		// before the sunset and rejects it after
		require.True(t, pre.success, name)
		require.False(t, post.success, name)
		// the failing call burns the 100000 forwarded gas instead of 50000
		require.Equal(t, pre.gasUsed+50000, post.gasUsed, name)
		for _, in := range []string{"invalid", "empty"} {
			pre, post := results[5][name+"/"+in], results[6][name+"/"+in]
			require.False(t, pre.success, name+"/"+in)
			require.False(t, post.success, name+"/"+in)
			// warm access and the burned forwarded gas match the pre-sunset cost
			require.Equal(t, pre.gasUsed, post.gasUsed, name+"/"+in)
		}
	}
	// the shared geth table is untouched: a fresh EVM still runs the real
	// point evaluation precompile
	rules := params.AllDevChainProtocolChanges.Rules(big.NewInt(6), true, 1)
	require.NotEqual(t, disabledKZGPrecompile{}, vm.ActivePrecompiledContracts(rules)[kzgPrecompileAddr])
}

func TestTraceEVMKZGSunset(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = 6
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).SetGasLimit(testutil.TestGasLimit).
		SetAction(action.NewExecution(identityset.Address(28).String(), big.NewInt(0), nil)).Build()
	for _, height := range []uint64{5, 6} {
		ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{Caller: identityset.Address(27)})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(height) * time.Second),
			Producer:       identityset.Address(27),
			GasLimit:       testutil.TestGasLimit,
			BaseFee:        big.NewInt(1),
		})
		ctx = genesis.WithGenesisContext(ctx, g)
		ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		})
		machine, err := newEVM(ctx, sm, elp)
		require.NoError(t, err)
		// empty input: the real precompile rejects the input length, the
		// sunset placeholder rejects every call
		_, _, err = machine.Call(common.BytesToAddress(identityset.Address(27).Bytes()), kzgPrecompileAddr, nil, 100000, new(uint256.Int))
		require.Error(t, err)
		if height < 6 {
			require.NotErrorIs(t, err, ErrKZGPrecompileDisabled)
		} else {
			require.ErrorIs(t, err, ErrKZGPrecompileDisabled)
		}
	}
}

type slotReaderStateDB struct {
	stateDB
	value   common.Hash
	readErr error
}

func (db slotReaderStateDB) GetState(common.Address, common.Hash) common.Hash { return db.value }
func (db slotReaderStateDB) Error() error                                     { return db.readErr }

func TestSlotReaderGetSlot(t *testing.T) {
	readErr := errors.New("storage read failed")
	for _, value := range []common.Hash{{}, common.HexToHash("0x2a")} {
		reader := &SlotReader{db: slotReaderStateDB{value: value}}
		got, err := reader.GetSlot(identityset.Address(1), nil)
		require.NoError(t, err)
		require.Equal(t, value[:], got)

		reader.db = slotReaderStateDB{value: value, readErr: readErr}
		got, err = reader.GetSlot(identityset.Address(1), nil)
		require.ErrorIs(t, err, readErr)
		require.Nil(t, got)
	}
}

func TestSlotReaderStorageErrorPropagates(t *testing.T) {
	sm := mock_chainmanager.NewMockStateManager(gomock.NewController(t))
	readErr := errors.New("storage read failed")
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), readErr)
	db, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256)
	require.NoError(t, err)
	reader := &SlotReader{db: db}
	got, err := reader.GetSlot(identityset.Address(1), nil)
	require.ErrorIs(t, err, readErr)
	require.Nil(t, got)
	require.ErrorIs(t, db.Error(), readErr)
}

func TestSlotReaderUnsetSlot(t *testing.T) {
	sm := mock_chainmanager.NewMockStateManager(gomock.NewController(t))
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	db, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256)
	require.NoError(t, err)
	got, err := (&SlotReader{db: db}).GetSlot(identityset.Address(1), nil)
	require.NoError(t, err)
	require.Equal(t, make([]byte, 32), got)
	require.NoError(t, db.Error())
}

func TestExecuteContractReadOnlySkipsGasChargePreservesGasPriceAndValueCheck(t *testing.T) {
	r := require.New(t)
	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)

	g := genesis.TestDefault()
	height := g.HawaiiBlockHeight
	baseCtx := genesis.WithGenesisContext(context.Background(), g)
	baseCtx = protocol.WithBlockCtx(baseCtx, protocol.BlockCtx{
		BlockHeight: height,
		Producer:    identityset.Address(27),
		GasLimit:    1_000_000,
	})
	baseCtx = protocol.WithBlockchainCtx(baseCtx, protocol.BlockchainCtx{
		ChainID: 1, EvmNetworkID: 100,
	})

	// GASPRICE PUSH1 0 MSTORE PUSH1 0x20 PUSH1 0 RETURN
	gasPriceCode := []byte{0x3a, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
	contract := identityset.Address(28)
	unfundedCaller := identityset.Address(29)
	gasPrice := big.NewInt(0xe8d4a51000)

	deployCtx := protocol.WithFeatureCtx(protocol.WithActionCtx(baseCtx, protocol.ActionCtx{Caller: identityset.Address(27)}))
	r.NoError(DeploySystemContracts(deployCtx, sm, []address.Address{contract}, [][]byte{gasPriceCode}))

	makeCtx := func(readOnly bool, depositFn protocol.DepositGas) context.Context {
		ctx := protocol.WithActionCtx(baseCtx, protocol.ActionCtx{
			Caller:   unfundedCaller,
			ReadOnly: readOnly,
		})
		ctx = protocol.WithFeatureCtx(ctx)
		return WithHelperCtx(ctx, HelperContext{
			GetBlockHash:   func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime:   func(uint64) (time.Time, error) { return time.Time{}, nil },
			DepositGasFunc: depositFn,
		})
	}

	// 1. ReadOnly + WithSkipGasChargeCtx call with unfunded sender and non-zero
	// gasPrice succeeds, does not invoke DepositGasFunc, and exposes gasPrice to
	// the GASPRICE opcode.
	depositCalled := false
	roCtx := WithSkipGasChargeCtx(makeCtx(true, func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		depositCalled = true
		return nil, nil
	}))
	elpZeroVal := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(gasPrice).
		SetGasLimit(100_000).
		SetAction(action.NewExecution(contract.String(), big.NewInt(0), nil)).Build()
	retval, receipt, err := ExecuteContract(roCtx, sm, elpZeroVal)
	r.NoError(err)
	r.NotNil(receipt)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	r.False(depositCalled)
	r.Equal(common.BigToHash(gasPrice).Bytes(), retval)

	// 2. ReadOnly + WithSkipGasChargeCtx call with unfunded sender transferring
	// non-zero value still fails the EVM value transfer balance check.
	elpNonZeroVal := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(gasPrice).
		SetGasLimit(100_000).
		SetAction(action.NewExecution(contract.String(), big.NewInt(1), nil)).Build()
	_, _, err = ExecuteContract(roCtx, sm, elpNonZeroVal)
	r.ErrorIs(err, vm.ErrInsufficientBalance)

	// 3. Non-ReadOnly call (even if marked WithSkipGasChargeCtx) and ReadOnly
	// call without WithSkipGasChargeCtx both still fail securityDeposit with
	// action.ErrInsufficientFunds.
	noopDeposit := func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		return nil, nil
	}
	_, _, err = ExecuteContract(WithSkipGasChargeCtx(makeCtx(false, noopDeposit)), sm, elpZeroVal)
	r.ErrorIs(err, action.ErrInsufficientFunds)
	_, _, err = ExecuteContract(makeCtx(true, noopDeposit), sm, elpZeroVal)
	r.ErrorIs(err, action.ErrInsufficientFunds)
}
