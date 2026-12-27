// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// sdFrameSM records snapshots, reverts and account writes in order.
type sdFrameSM struct {
	protocol.StateManager
	names map[hash.Hash160]string
	on    bool
	ev    []string
}

func (r *sdFrameSM) PutState(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	if r.on {
		cfg, _ := protocol.CreateStateConfig(opts...)
		name, named := r.names[hash.BytesToHash160(cfg.Key)]
		acct, isAcct := s.(*state.Account)
		switch {
		case isAcct && named && name == "C":
			r.ev = append(r.ev, fmt.Sprintf("C=%s", acct.Balance))
		case isAcct && named:
			r.ev = append(r.ev, "put "+name)
		default:
			r.ev = append(r.ev, "put "+cfg.Namespace)
		}
	}
	return r.StateManager.PutState(s, opts...)
}

func (r *sdFrameSM) DelState(opts ...protocol.StateOption) (uint64, error) {
	if r.on {
		cfg, _ := protocol.CreateStateConfig(opts...)
		r.ev = append(r.ev, "del "+cfg.Namespace)
	}
	return r.StateManager.DelState(opts...)
}

func (r *sdFrameSM) Snapshot() int {
	n := r.StateManager.Snapshot()
	if r.on {
		r.ev = append(r.ev, fmt.Sprintf("snap %d", n))
	}
	return n
}

func (r *sdFrameSM) Revert(n int) error {
	if r.on {
		r.ev = append(r.ev, fmt.Sprintf("revert %d", n))
	}
	return r.StateManager.Revert(n)
}

// TestFrameTxSelfDestructToSelf: after Atlantic, a frame in which an
// existing contract self-destructs to itself leaves the Sub(this)+Add(this)
// pair pending in the adapter. go-ethereum takes a snapshot before each frame,
// and the adapter writes the pair at that snapshot, so the pair lands in the
// frame that made it: it is not reverted when the next frame fails, it is
// reverted with an atomic batch that fails, and nothing is left for the next
// transaction. The expected sequences are written out: with the writes made
// at the opcode, as on the previous base, the pair would sit at the same
// place (between the frame's snapshot and the next one).
func TestFrameTxSelfDestructToSelf(t *testing.T) {
	approve := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	var (
		sender = common.HexToAddress("0x000000000000000000000000000000000000aa01")
		c      = common.HexToAddress("0x000000000000000000000000000000000000cc01") // ADDRESS SELFDESTRUCT, balance 1000
		rv     = common.HexToAddress("0x000000000000000000000000000000000000cc02") // REVERT
		st     = common.HexToAddress("0x000000000000000000000000000000000000cc03") // SSTORE
		pool   = common.HexToAddress("0x000000000000000000000000000000000000fee1")
	)
	frame := func(target common.Address, flags uint64) types.Frame {
		tg := target
		return types.Frame{Mode: types.ModeSender, Target: &tg, Flags: flags, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int)}
	}
	verify := types.Frame{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)}

	for _, tc := range []struct {
		name    string
		frames  []types.Frame
		deposit bool
		status  []uint64 // frame receipt statuses
		want    [2][]string
	}{
		{
			// the pair is written at the snapshot of the failing frame (snap 5),
			// so reverting that frame (revert 6, 5) keeps it
			name: "self then failing frame", frames: []types.Frame{verify, frame(c, 0), frame(rv, 0)}, deposit: true,
			status: []uint64{1, 1, 0},
			want: [2][]string{
				{"snap 0", "snap 1", "snap 2", "put sender", "put sender", "snap 3", "snap 4", "C=0", "C=1000", "snap 5", "snap 6", "revert 6", "revert 5", "put sender", "put sender", "put pool", "put pool"},
				{"snap 6", "snap 7", "snap 8", "put sender", "put sender", "snap 9", "snap 10", "C=0", "C=1000", "snap 11", "snap 12", "revert 12", "revert 11", "put sender", "put sender", "put pool"},
			},
		},
		{
			// the frame with the self-destruct and the failing frame form an
			// atomic batch: the pair is written, then reverted with the batch
			// (revert 3)
			name: "atomic batch fails after self", frames: []types.Frame{verify, frame(c, types.AtomicBatchFlag), frame(rv, 0), frame(st, 0)}, deposit: true,
			status: []uint64{1, 1, 0, 1},
			want: [2][]string{
				{"snap 0", "snap 1", "snap 2", "put sender", "put sender", "snap 3", "snap 4", "snap 5", "C=0", "C=1000", "snap 6", "snap 7", "revert 7", "revert 6", "revert 3", "snap 4", "snap 5", "del Contract", "put sender", "put sender", "put Contract", "put Contract", "put S", "put pool", "put pool"},
				{"snap 6", "snap 7", "snap 8", "put sender", "put sender", "snap 9", "snap 10", "snap 11", "C=0", "C=1000", "snap 12", "snap 13", "revert 13", "revert 12", "revert 9", "snap 10", "snap 11", "del Contract", "del Contract", "put sender", "put sender", "put Contract", "put Contract", "put S", "put pool"},
			},
		},
		{
			// last frame, no gas deposit: the pair is written by the payer
			// refund at the end of the transaction
			name: "self in the last frame", frames: []types.Frame{verify, frame(c, 0)}, deposit: false,
			status: []uint64{1, 1},
			want: [2][]string{
				{"snap 0", "snap 1", "snap 2", "put sender", "put sender", "snap 3", "snap 4", "C=0", "C=1000", "put sender"},
				{"snap 5", "snap 6", "snap 7", "put sender", "put sender", "snap 8", "snap 9", "C=0", "C=1000", "put sender"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			g := genesis.TestDefault()
			fork := g.YapBlockHeight + 10
			g.AtlanticBlockHeight = fork
			mock, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			mock.EXPECT().Height().Return(fork, nil).AnyTimes()
			sm := &sdFrameSM{StateManager: mock, names: map[hash.Hash160]string{}}
			for a, n := range map[common.Address]string{sender: "sender", c: "C", rv: "R", st: "S", pool: "pool"} {
				sm.names[hash.BytesToHash160(a[:])] = n
			}
			mkCtx := func(caller address.Address, ah hash.Hash256) context.Context {
				ctx := genesis.WithGenesisContext(context.Background(), g)
				ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
					BlockHeight: fork, BlockTimeStamp: time.Unix(1_800_000_000, 0), Producer: identityset.Address(1),
					GasLimit: 50_000_000, BaseFee: big.NewInt(1),
				})
				ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{EvmNetworkID: 4689})
				ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, ActionHash: ah, GasPrice: big.NewInt(10), Nonce: 1})
				hc := HelperContext{GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil }}
				if tc.deposit {
					// writes the working set directly, like the rewarding protocol
					hc.DepositGasFunc = func(_ context.Context, sm protocol.StateManager, amount *big.Int, _ ...protocol.DepositOption) ([]*action.TransactionLog, error) {
						pa, _ := address.FromBytes(pool.Bytes())
						acc, err := accountutil.LoadOrCreateAccount(sm, pa)
						if err != nil {
							return nil, err
						}
						if err := acc.AddBalance(amount); err != nil {
							return nil, err
						}
						return nil, accountutil.StoreAccount(sm, pa, acc)
					}
				}
				return protocol.WithFeatureCtx(WithHelperCtx(ctx, hc))
			}
			setup := mkCtx(identityset.Address(1), hash.Hash256{0x11})
			deploy := func(a common.Address, code []byte, balance *big.Int) {
				io, err := address.FromBytes(a.Bytes())
				r.NoError(err)
				if balance.Sign() > 0 {
					acc, err := accountutil.LoadOrCreateAccount(sm, io)
					r.NoError(err)
					r.NoError(acc.AddBalance(balance))
					r.NoError(accountutil.StoreAccount(sm, io, acc))
				}
				r.NoError(DeploySystemContracts(setup, sm, []address.Address{io}, [][]byte{code}))
			}
			deploy(sender, approve, new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))
			deploy(c, []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}, big.NewInt(1000))
			deploy(rv, []byte{byte(vm.PUSH1), 0, byte(vm.DUP1), byte(vm.REVERT)}, new(big.Int))
			deploy(st, []byte{byte(vm.PUSH1), 1, byte(vm.PUSH1), 1, byte(vm.SSTORE), byte(vm.STOP)}, new(big.Int))
			senderIo, _ := address.FromBytes(sender.Bytes())

			for i := 0; i < 2; i++ {
				acc, err := accountutil.LoadOrCreateAccount(sm, senderIo)
				r.NoError(err)
				selp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
					ChainID: uint256.NewInt(4689),
					Nonce:   acc.PendingNonceConsideringFreshAccount(),
					Sender:  sender,
					Fees:    types.Fees{MaxFee: uint256.NewInt(1_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
					Frames:  tc.frames,
				}))
				r.NoError(err)
				h, err := selp.Hash()
				r.NoError(err)
				sm.on, sm.ev = true, nil
				rc, err := ExecuteFrameTx(mkCtx(senderIo, h), sm, selp.Envelope)
				sm.on = false
				r.NoError(err)
				var status []uint64
				for _, f := range rc.FrameReceipts {
					status = append(status, f.Status)
				}
				r.Equal(tc.status, status, "tx %d", i)
				r.Equal(tc.want[i], sm.ev, "tx %d", i)
			}
		})
	}
}
