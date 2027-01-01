// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

var (
	// runtime PUSH1 1 PUSH1 0 SSTORE STOP
	_mintTestStoreCode = common.FromHex("0x600160005500")
	// runtime PUSH1 0 SLOAD POP STOP
	_mintTestLoadCode = common.FromHex("0x6000545000")
	// runtime CALLER SELFDESTRUCT
	_mintTestPayCallerCode = common.FromHex("0x33ff")
)

// mintTestStateReader is an empty erigon state underneath the test state
type mintTestStateReader struct{}

func (mintTestStateReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (mintTestStateReader) ReadAccountStorage(libcommon.Address, uint64, *libcommon.Hash) ([]byte, error) {
	return nil, nil
}

func (mintTestStateReader) ReadAccountCode(libcommon.Address, uint64, libcommon.Hash) ([]byte, error) {
	return nil, nil
}

func (mintTestStateReader) ReadAccountCodeSize(libcommon.Address, uint64, libcommon.Hash) (int, error) {
	return 0, nil
}

func (mintTestStateReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

// mintTest runs ExecuteContract for caller (identityset 27) on its own state,
// with a gas deposit that debits the caller in sm and credits a fund account.
type mintTest struct {
	t      *testing.T
	sm     protocol.StateManager
	ctx    context.Context
	caller address.Address
	fund   address.Address
	fee    *big.Int
}

func newMintTest(t *testing.T, erigon bool, initial *big.Int) *mintTest {
	t.Helper()
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	var msm protocol.StateManager = sm
	if erigon {
		msm = slotReaderErigonStateManager{StateManager: sm, intra: erigonstate.New(mintTestStateReader{})}
	}
	g := genesis.TestDefault()
	g.AleutianBlockHeight = 0
	g.BeringBlockHeight = 0
	g.HawaiiBlockHeight = 0
	g.GreenlandBlockHeight = 0
	g.IcelandBlockHeight = 0
	g.KamchatkaBlockHeight = 0
	g.MidwayBlockHeight = 0
	g.TsunamiBlockHeight = 0
	g.OkhotskBlockHeight = 0
	g.SumatraBlockHeight = 0
	g.VanuatuBlockHeight = 0
	g.YapBlockHeight = 0
	const height = 100
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight: height, BlockTimeStamp: time.Unix(g.Timestamp+height, 0),
		Producer: identityset.Address(0), GasLimit: 10000000,
	})
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 1})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27)})
	ctx = protocol.WithFeatureCtx(ctx)
	mt := &mintTest{t: t, sm: msm, caller: identityset.Address(27), fund: identityset.Address(2), fee: new(big.Int)}
	mt.ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime: func(h uint64) (time.Time, error) { return time.Unix(g.Timestamp+int64(h), 0), nil },
		DepositGasFunc: func(ctx context.Context, sm protocol.StateManager, base *big.Int, opts ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			cfg := protocol.DepositOptionCfg{}
			for _, opt := range opts {
				opt(&cfg)
			}
			fee := new(big.Int).Set(base)
			if cfg.PriorityFee != nil {
				fee.Add(fee, cfg.PriorityFee)
			}
			mt.fee.Add(mt.fee, fee)
			acc, err := accountutil.LoadAccount(sm, protocol.MustGetActionCtx(ctx).Caller)
			if err != nil {
				return nil, err
			}
			if err := acc.SubBalance(fee); err != nil {
				return nil, err
			}
			if err := accountutil.StoreAccount(sm, protocol.MustGetActionCtx(ctx).Caller, acc); err != nil {
				return nil, err
			}
			f, err := accountutil.LoadAccount(sm, mt.fund)
			if err != nil {
				return nil, err
			}
			if err := f.AddBalance(fee); err != nil {
				return nil, err
			}
			return nil, accountutil.StoreAccount(sm, mt.fund, f)
		},
	})
	acc, err := state.NewAccount()
	require.NoError(t, err)
	acc.Balance.Set(initial)
	require.NoError(t, accountutil.StoreAccount(msm, mt.caller, acc))
	return mt
}

// setCode installs code, and optionally a balance, on addr.
func (mt *mintTest) setCode(addr address.Address, code []byte, balance int64) {
	db, err := prepareStateDB(mt.ctx, mt.sm)
	require.NoError(mt.t, err)
	evmAddr := common.BytesToAddress(addr.Bytes())
	db.SetCode(evmAddr, code, tracing.CodeChangeUnspecified)
	if balance > 0 {
		db.AddBalance(evmAddr, uint256.NewInt(uint64(balance)), 0)
	}
	require.NoError(mt.t, db.CommitContracts())
}

func (mt *mintTest) balance(addr address.Address) *big.Int {
	acc, err := accountutil.LoadAccount(mt.sm, addr)
	require.NoError(mt.t, err)
	return acc.Balance
}

func writtenBackCount(t *testing.T, phase string) float64 {
	var m dto.Metric
	require.NoError(t, _originWrittenBackMtc.WithLabelValues(phase).Write(&m))
	return m.GetCounter().GetValue()
}

func (mt *mintTest) run(elp action.Envelope, mint bool) (*action.Receipt, error) {
	ctx := mt.ctx
	if mint {
		ctx = WithBlockProductionCtx(ctx)
	}
	_, receipt, err := ExecuteContract(ctx, mt.sm, elp)
	return receipt, err
}

var _mintTestGasPrice = big.NewInt(7)

func mintTestDynamicTx(to address.Address, value int64) action.Envelope {
	return (&action.EnvelopeBuilder{}).SetTxType(action.DynamicFeeTxType).SetNonce(0).
		SetGasPrice(_mintTestGasPrice).SetDynamicGas(_mintTestGasPrice, _mintTestGasPrice).SetGasLimit(100000).
		SetAction(action.NewExecution(to.String(), big.NewInt(value), nil)).Build()
}

// TestExecuteContractOriginWrittenBack covers both cases the monitor counts:
// a SetCode tx that authorizes its own sender, and an already delegated
// sender whose code stores to its own storage. The result is what it was
// before the monitor was added, on every path. The monitor counts it by
// phase.
func TestExecuteContractOriginWrittenBack(t *testing.T) {
	initial := big.NewInt(10000000)
	target := identityset.Address(1)
	delegate := identityset.Address(3)
	cases := []struct {
		name  string
		setup func(*mintTest)
		tx    func(*testing.T) action.Envelope
	}{
		{
			name: "SetCode authorizing its sender",
			setup: func(mt *mintTest) {
				mt.setCode(target, []byte{0x00}, 0)
			},
			tx: func(t *testing.T) action.Envelope {
				auth, err := types.SignSetCode(identityset.PrivateKey(27).EcdsaPrivateKey().(*ecdsa.PrivateKey), types.SetCodeAuthorization{
					ChainID: *uint256.NewInt(1), Address: common.BytesToAddress(target.Bytes()), Nonce: 1,
				})
				require.NoError(t, err)
				return (&action.EnvelopeBuilder{}).SetTxType(action.SetCodeTxType).SetNonce(0).
					SetGasPrice(_mintTestGasPrice).SetDynamicGas(_mintTestGasPrice, _mintTestGasPrice).SetGasLimit(100000).
					SetAuthList([]types.SetCodeAuthorization{auth}).
					SetAction(action.NewExecution(target.String(), big.NewInt(0), nil)).Build()
			},
		},
		{
			name: "delegated sender calls itself and stores",
			setup: func(mt *mintTest) {
				mt.setCode(delegate, _mintTestStoreCode, 0)
				mt.setCode(mt.caller, types.AddressToDelegation(common.BytesToAddress(delegate.Bytes())), 0)
			},
			tx: func(*testing.T) action.Envelope {
				return mintTestDynamicTx(identityset.Address(27), 0)
			},
		},
	}
	for _, erigon := range []bool{false, true} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("erigon=%t/%s", erigon, c.name), func(t *testing.T) {
				r := require.New(t)
				// not producing a block: result unchanged
				mt := newMintTest(t, erigon, initial)
				c.setup(mt)
				process, mint := writtenBackCount(t, "process"), writtenBackCount(t, "mint")
				receipt, err := mt.run(c.tx(t), false)
				r.NoError(err)
				// the monitor counts the case, as block validation, without changing it
				r.Equal(process+1, writtenBackCount(t, "process"))
				r.Equal(mint, writtenBackCount(t, "mint"))
				r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
				r.Positive(mt.fee.Sign())
				r.Equal(new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasConsumed), _mintTestGasPrice), mt.fee)
				r.Equal(initial, mt.balance(mt.caller))
				r.Equal(mt.fee, mt.balance(mt.fund))

				// API simulations (ReadOnly action, or Simulate block) are
				// unchanged too and counted apart
				for _, simulate := range []func(context.Context) context.Context{
					func(ctx context.Context) context.Context {
						actCtx := protocol.MustGetActionCtx(ctx)
						actCtx.ReadOnly = true
						return protocol.WithActionCtx(ctx, actCtx)
					},
					func(ctx context.Context) context.Context {
						blkCtx := protocol.MustGetBlockCtx(ctx)
						blkCtx.Simulate = true
						return protocol.WithBlockCtx(ctx, blkCtx)
					},
				} {
					mt = newMintTest(t, erigon, initial)
					c.setup(mt)
					mt.ctx = simulate(mt.ctx)
					process, simulated := writtenBackCount(t, "process"), writtenBackCount(t, "simulate")
					receipt, err = mt.run(c.tx(t), false)
					r.NoError(err)
					r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
					r.Equal(initial, mt.balance(mt.caller))
					r.Equal(mt.fee, mt.balance(mt.fund))
					r.Equal(process, writtenBackCount(t, "process"))
					r.Equal(simulated+1, writtenBackCount(t, "simulate"))
				}

				// under the block production mark: unchanged, only labeled
				mt = newMintTest(t, erigon, initial)
				c.setup(mt)
				mint = writtenBackCount(t, "mint")
				receipt, err = mt.run(c.tx(t), true)
				r.NoError(err)
				r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
				r.Equal(initial, mt.balance(mt.caller))
				r.Equal(mt.fee, mt.balance(mt.fund))
				r.Equal(mint+1, writtenBackCount(t, "mint"))
			})
		}
	}
}

// TestExecuteContractOriginNotWrittenBack checks that the monitor stays
// quiet, and the mark changes nothing, when the sender's balance
// legitimately changes during execution or the sender is cached but not
// written back.
func TestExecuteContractOriginNotWrittenBack(t *testing.T) {
	initial := big.NewInt(10000000)
	payer := identityset.Address(4)
	storer := identityset.Address(5)
	loadDelegate := identityset.Address(6)
	storeDelegate := identityset.Address(7)
	delegateTo := func(mt *mintTest, d address.Address, code []byte) {
		mt.setCode(d, code, 0)
		mt.setCode(mt.caller, types.AddressToDelegation(common.BytesToAddress(d.Bytes())), 0)
	}
	cases := []struct {
		name  string
		setup func(*mintTest)
		tx    action.Envelope
		delta int64 // change of the sender's balance besides the fee
	}{
		{
			name:  "transfer to itself",
			setup: func(*mintTest) {},
			tx:    mintTestDynamicTx(identityset.Address(27), 123),
		},
		{
			name:  "contract pays the sender by selfdestruct",
			setup: func(mt *mintTest) { mt.setCode(payer, _mintTestPayCallerCode, 1000) },
			tx:    mintTestDynamicTx(payer, 0),
			delta: 1000,
		},
		{
			name:  "contract pays the sender by selfdestruct, with value sent",
			setup: func(mt *mintTest) { mt.setCode(payer, _mintTestPayCallerCode, 1000) },
			tx:    mintTestDynamicTx(payer, 50),
			delta: 1000,
		},
		{
			name:  "delegated sender calls itself and only reads",
			setup: func(mt *mintTest) { delegateTo(mt, loadDelegate, _mintTestLoadCode) },
			tx:    mintTestDynamicTx(identityset.Address(27), 5),
		},
		{
			name: "delegated sender calls another contract that stores",
			setup: func(mt *mintTest) {
				delegateTo(mt, storeDelegate, _mintTestStoreCode)
				mt.setCode(storer, _mintTestStoreCode, 0)
			},
			tx:    mintTestDynamicTx(storer, 9),
			delta: -9,
		},
		{
			name: "delegated sender is paid by selfdestruct",
			setup: func(mt *mintTest) {
				delegateTo(mt, storeDelegate, _mintTestStoreCode)
				mt.setCode(payer, _mintTestPayCallerCode, 1000)
			},
			tx:    mintTestDynamicTx(payer, 0),
			delta: 1000,
		},
	}
	for _, erigon := range []bool{false, true} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("erigon=%t/%s", erigon, c.name), func(t *testing.T) {
				r := require.New(t)
				var results [2]*big.Int
				for i, mint := range []bool{false, true} {
					mt := newMintTest(t, erigon, initial)
					c.setup(mt)
					process, minted := writtenBackCount(t, "process"), writtenBackCount(t, "mint")
					receipt, err := mt.run(c.tx, mint)
					r.NoError(err)
					r.Equal(process, writtenBackCount(t, "process"))
					r.Equal(minted, writtenBackCount(t, "mint"))
					r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
					r.Positive(mt.fee.Sign())
					expected := new(big.Int).Sub(initial, mt.fee)
					expected.Add(expected, big.NewInt(c.delta))
					r.Equal(expected, mt.balance(mt.caller))
					r.Equal(mt.fee, mt.balance(mt.fund))
					results[i] = mt.balance(mt.caller)
				}
				r.Equal(results[0], results[1])
			})
		}
	}
}

func TestBlockProductionCtx(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	r.False(isBlockProduction(ctx))
	r.True(isBlockProduction(WithBlockProductionCtx(ctx)))
	// derived contexts keep the mark
	r.True(isBlockProduction(protocol.WithActionCtx(WithBlockProductionCtx(ctx), protocol.ActionCtx{})))
}
