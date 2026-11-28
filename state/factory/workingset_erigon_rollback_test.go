// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/erigontech/erigon-lib/kv"
	"github.com/erigontech/erigon-lib/kv/mdbx"
	erigonlog "github.com/erigontech/erigon-lib/log/v3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// The tests in this file mint, with every hard fork MainNet has activated,
// a block in which an action is dropped after the EVM ran it, and check that
// the producer reverts it on both stores. On the erigon store this used to
// fail from Berlin on: the security deposit journals access list entries on
// erigon, and Prepare then replaced the erigon access list, so reverting the
// action replayed entries against a list that no longer held them.

// withMainnetForks activates, from block 1, every hard fork MainNet has
// activated, and funds the test senders.
func withMainnetForks(t *testing.T, env *poisonEnv) {
	g := &env.cfg.Genesis
	g.YapBetaBlockHeight = 1
	g.ZanzibarBlockHeight = 1
	g.ZanzibarBetaBlockHeight = 1
	g.ZanzibarGammaBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	for _, i := range []int{26, 28} {
		g.InitBalanceMap[identityset.Address(i).String()] = unit.ConvertIotxToRau(1000).String()
	}
}

// requireEVMForks fails the test unless the EVM runs ctx's block with the
// rules of the latest EVM fork, so the access list is prepared (Berlin) and
// warm coinbase, transient storage and the Prague floor apply.
func requireEVMForks(t *testing.T, ctx context.Context) {
	cfg, err := evm.NewChainConfig(ctx)
	require.NoError(t, err)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	g := genesis.MustExtractGenesisContext(ctx)
	rules := cfg.Rules(new(big.Int).SetUint64(blkCtx.BlockHeight), g.IsSumatra(blkCtx.BlockHeight), uint64(blkCtx.BlockTimeStamp.Unix()))
	require.True(t, rules.IsBerlin && rules.IsLondon && rules.IsShanghai && rules.IsCancun && rules.IsPrague, "%+v", rules)
	require.True(t, g.IsZanzibar(blkCtx.BlockHeight))
}

// initCodeReturning returns init code that ends with op (RETURN or REVERT)
// over data.
func initCodeReturning(op byte, data []byte) []byte {
	if len(data) > 0xff {
		panic("data too long")
	}
	code := []byte{0x60, byte(len(data)), 0x60, 12, 0x60, 0, 0x39, 0x60, byte(len(data)), 0x60, 0, op}
	return append(code, data...)
}

// revertingCode deploys a contract that always reverts with Error(msg).
func revertingCode(msg string) []byte {
	payload := make([]byte, 4+64+((len(msg)+31)/32)*32)
	copy(payload, []byte{0x08, 0xc3, 0x79, 0xa0})
	payload[35] = 32
	binary.BigEndian.PutUint64(payload[60:68], uint64(len(msg)))
	copy(payload[68:], msg)
	return initCodeReturning(0xf3, initCodeReturning(0xfd, payload))
}

var (
	// counterCode deploys a contract that adds 1 to slot 0 on every call
	counterCode = initCodeReturning(0xf3, []byte{0x60, 0x01, 0x60, 0x00, 0x54, 0x01, 0x60, 0x00, 0x55, 0x00})
	// storeCode stores 0x2a at slot 0, then deploys a contract whose code is STOP
	storeCode = []byte{0x60, 0x2a, 0x60, 0x00, 0x55, 0x60, 0x01, 0x60, 0x00, 0xf3}
)

func execTo(to string, amount *big.Int, data []byte) func(*action.EnvelopeBuilder) *action.EnvelopeBuilder {
	return func(b *action.EnvelopeBuilder) *action.EnvelopeBuilder {
		return b.SetAction(action.NewExecution(to, amount, data))
	}
}

// accessListExecTo is execTo with an EIP-2930 access list naming slot 0 of
// to and of an address the tx never touches.
func accessListExecTo(to string, data []byte) func(*action.EnvelopeBuilder) *action.EnvelopeBuilder {
	return func(b *action.EnvelopeBuilder) *action.EnvelopeBuilder {
		addr, err := address.FromString(to)
		if err != nil {
			panic(err)
		}
		return b.SetAction(action.NewExecution(to, big.NewInt(0), data)).
			SetTxType(action.AccessListTxType).
			SetAccessList(types.AccessList{
				{Address: common.BytesToAddress(addr.Bytes()), StorageKeys: []common.Hash{{}}},
				{Address: common.HexToAddress("0x1234"), StorageKeys: []common.Hash{{1}}},
			})
	}
}

type rollbackFixture struct {
	proposer, validator Factory
	ctx                 context.Context
	revertBad           string // reverts with a non-UTF-8 reason
	revertGood          string // reverts with a valid reason
	counter             string // adds 1 to slot 0
	price               int64
	env                 *poisonEnv
}

func tipOf(blk *block.Block) protocol.TipInfo {
	return protocol.TipInfo{Height: blk.Height(), Hash: blk.HashBlock(), Timestamp: blk.Timestamp(),
		GasUsed: blk.GasUsed(), BaseFee: blk.BaseFee(), BlobGasUsed: blk.BlobGasUsed(), ExcessBlobGas: blk.ExcessBlobGas()}
}

// newRollbackFixture deploys the test contracts in block 1 on a proposer,
// which writes erigon history if withHistory, and a validator, which then
// writes erigon history too, and returns the context to mint block 2 in.
func newRollbackFixture(t *testing.T, poison *poisonProtocol, withHistory bool, historyRoot string) *rollbackFixture {
	r := require.New(t)
	f := &rollbackFixture{price: int64(action.InitialBaseFee)}
	var cfg *Config
	proposer, validator, _ := newPoisonMintEnv(t, poison, withHistory, context.Background(), withExecution, withMainnetForks,
		func(_ *testing.T, env *poisonEnv) {
			env.validatorHistory = withHistory
			env.historyRoot = historyRoot
			cfg = env.cfg
			f.env = env
		})
	f.proposer, f.validator = proposer, validator
	ctx := gasFieldCtx(*cfg, protocol.TipInfo{})
	requireEVMForks(t, ctx)
	deploys := []*action.SealedEnvelope{
		signFrom(t, 26, 0, 2*f.price, 1000000, execTo(action.EmptyAddress, big.NewInt(0), revertingCode("\xff\xfe"))),
		signFrom(t, 26, 1, 2*f.price, 1000000, execTo(action.EmptyAddress, big.NewInt(0), revertingCode("plain"))),
		signFrom(t, 26, 2, 2*f.price, 1000000, execTo(action.EmptyAddress, big.NewInt(0), counterCode)),
	}
	blk, err := proposer.Mint(ctx, newDiffActPool(t, map[string][]*action.SealedEnvelope{_honestSender.String(): deploys}), identityset.PrivateKey(27))
	r.NoError(err)
	requireBlockActions(t, blk, deploys...)
	for _, rc := range blk.Receipts {
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
		r.NotEmpty(rc.ContractAddress)
	}
	f.revertBad, f.revertGood, f.counter = blk.Receipts[0].ContractAddress, blk.Receipts[1].ContractAddress, blk.Receipts[2].ContractAddress
	r.NoError(validator.Validate(ctx, blk))
	r.NoError(validator.PutBlock(ctx, blk))
	r.NoError(proposer.PutBlock(ctx, blk))
	f.ctx = gasFieldCtx(*cfg, tipOf(blk))
	requireEVMForks(t, f.ctx)
	return f
}

// mint mints a block from ap, turning a panic into an error, has the
// validator check and commit it, and commits it on the proposer.
func (f *rollbackFixture) mint(t *testing.T, ap *mock_actpool.MockActPool) *block.Block {
	r := require.New(t)
	blk, err := f.tryMint(t, ap)
	r.NoError(err, "the producer must revert the dropped action and carry on")
	r.NoError(f.validator.Validate(f.ctx, blk), "an independent validator must accept the block")
	r.NoError(f.validator.PutBlock(f.ctx, blk))
	r.NoError(f.proposer.PutBlock(f.ctx, blk))
	return blk
}

// tryMint mints a block from ap, failing the test if Mint panics.
func (f *rollbackFixture) tryMint(t *testing.T, ap *mock_actpool.MockActPool) (blk *block.Block, err error) {
	defer func() {
		require.Nil(t, recover(), "Mint must not panic")
	}()
	return f.proposer.Mint(f.ctx, ap, identityset.PrivateKey(27))
}

// blockOutcome is what a block commits to, without the producer signature
type blockOutcome struct {
	actions        []hash.Hash256
	deltaState     hash.Hash256
	receiptRoot    hash.Hash256
	txRoot         hash.Hash256
	gasUsed        uint64
	logsBloom      string
	receiptDigests []string
}

func outcomeOf(t *testing.T, blk *block.Block) blockOutcome {
	o := blockOutcome{
		deltaState:  blk.DeltaStateDigest(),
		receiptRoot: blk.ReceiptRoot(),
		txRoot:      blk.TxRoot(),
		gasUsed:     blk.GasUsed(),
	}
	if bf := blk.LogsBloomfilter(); bf != nil {
		o.logsBloom = hex.EncodeToString(bf.Bytes())
	}
	for _, act := range blk.Actions {
		h, err := act.Hash()
		require.NoError(t, err)
		o.actions = append(o.actions, h)
	}
	for _, rc := range blk.Receipts {
		b, err := rc.Serialize()
		require.NoError(t, err)
		o.receiptDigests = append(o.receiptDigests, hex.EncodeToString(b))
	}
	return o
}

// erigonTables returns, for each table in the erigon database at dir, a
// digest of every key and value in it. The factory owning dir must have
// stopped.
func erigonTables(t *testing.T, dir string) map[string]string {
	db, err := mdbx.NewMDBX(erigonlog.New()).Path(dir).WithTableCfg(func(defaultBuckets kv.TableCfg) kv.TableCfg {
		defaultBuckets["erigonsystem"] = kv.TableCfgItem{}
		return defaultBuckets
	}).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	tx, err := db.BeginRo(context.Background())
	require.NoError(t, err)
	defer tx.Rollback()
	tables, err := tx.ListBuckets()
	require.NoError(t, err)
	out := make(map[string]string, len(tables))
	for _, table := range tables {
		h, n := sha256.New(), 0
		require.NoError(t, tx.ForEach(table, nil, func(k, v []byte) error {
			var l [8]byte
			binary.BigEndian.PutUint64(l[:], uint64(len(k)))
			h.Write(l[:])
			h.Write(k)
			binary.BigEndian.PutUint64(l[:], uint64(len(v)))
			h.Write(l[:])
			h.Write(v)
			n++
			return nil
		}))
		if n > 0 {
			out[table] = fmt.Sprintf("%d:%x", n, h.Sum(nil))
		}
	}
	return out
}

// requireSameHistory registers, ahead of the factories' own cleanup, a check
// that once both factories stopped the proposer and validator erigon
// databases hold exactly the same data: a reverted action left nothing in
// the proposer's history.
func requireSameHistory(t *testing.T, env **poisonEnv) string {
	root := t.TempDir()
	t.Cleanup(func() {
		if t.Failed() || *env == nil || len((*env).historyDirs) == 0 {
			return
		}
		dirs := (*env).historyDirs
		require.Len(t, dirs, 2)
		proposer, validator := erigonTables(t, dirs[0]), erigonTables(t, dirs[1])
		require.NotEmpty(t, proposer["PlainState"])
		require.Equal(t, validator, proposer, "proposer and validator erigon history differ")
	})
	return root
}

// forEachStore runs fn on the statedb store and on the erigon history store,
// and requires the two to mint the same block.
func forEachStore(t *testing.T, fn func(t *testing.T, withHistory bool) *block.Block) {
	outcomes := map[bool]blockOutcome{}
	for _, withHistory := range []bool{false, true} {
		name := "statedb"
		if withHistory {
			name = "erigon"
		}
		t.Run(name, func(t *testing.T) {
			if blk := fn(t, withHistory); blk != nil {
				outcomes[withHistory] = outcomeOf(t, blk)
			}
		})
	}
	if t.Failed() {
		return
	}
	require.Equal(t, outcomes[false], outcomes[true], "statedb and erigon producers minted different blocks")
}

// TestMint_ErigonRevertAfterEVM_RevertReason drops a call that reverts with a
// reason that is not valid UTF-8 (its receipt cannot be serialized), alone
// and after an honest action that is kept.
func TestMint_ErigonRevertAfterEVM_RevertReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		honest bool
	}{
		{"alone", false},
		{"after_honest_action", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachStore(t, func(t *testing.T, withHistory bool) *block.Block {
				var env *poisonEnv
				root := requireSameHistory(t, &env)
				f := newRollbackFixture(t, &poisonProtocol{bad: map[string]bool{}}, withHistory, root)
				env = f.env
				bad := signFrom(t, 28, 0, f.price, 1000000, execTo(f.revertBad, big.NewInt(0), nil))
				pending := map[string][]*action.SealedEnvelope{_poisonSender.String(): {bad}}
				var want []*action.SealedEnvelope
				if tc.honest {
					ok := signFrom(t, 26, 3, 2*f.price, 1000000, accessListExecTo(f.counter, nil))
					pending[_honestSender.String()] = []*action.SealedEnvelope{ok}
					want = append(want, ok)
				}
				blk := f.mint(t, newDiffActPool(t, pending, _poisonSender))
				requireBlockActions(t, blk, want...)
				for _, rc := range blk.Receipts {
					require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rc.Status)
				}
				return blk
			})
		})
	}
	// a valid reason is a plain failed execution, which stays in the block
	t.Run("valid_reason_kept", func(t *testing.T) {
		forEachStore(t, func(t *testing.T, withHistory bool) *block.Block {
			var env *poisonEnv
			root := requireSameHistory(t, &env)
			f := newRollbackFixture(t, &poisonProtocol{bad: map[string]bool{}}, withHistory, root)
			env = f.env
			call := signFrom(t, 28, 0, f.price, 1000000, execTo(f.revertGood, big.NewInt(0), nil))
			blk := f.mint(t, newDiffActPool(t, map[string][]*action.SealedEnvelope{_poisonSender.String(): {call}}))
			requireBlockActions(t, blk, call)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), blk.Receipts[0].Status)
			require.Equal(t, "plain", blk.Receipts[0].ExecutionRevertMsg())
			return blk
		})
	})
}

// TestMint_ErigonRevertAfterEVM_FailedReceipt drops a create or a call that
// ran through the EVM, wrote storage, and then failed in receipt handling,
// right after an honest action that is kept.
func TestMint_ErigonRevertAfterEVM_FailedReceipt(t *testing.T) {
	for _, stage := range []struct {
		name  string
		stage poisonStage
	}{
		{"receipt_error", failReceipt},
		{"receipt_unserializable", invalidReceipt},
	} {
		for _, kind := range []string{"create", "call", "call_with_access_list"} {
			t.Run(stage.name+"/"+kind, func(t *testing.T) {
				forEachStore(t, func(t *testing.T, withHistory bool) *block.Block {
					var env *poisonEnv
					root := requireSameHistory(t, &env)
					f := newRollbackFixture(t, &poisonProtocol{stage: stage.stage}, withHistory, root)
					env = f.env
					var bad *action.SealedEnvelope
					switch kind {
					case "create":
						bad = signFrom(t, 28, 0, f.price, 1000000, execTo(action.EmptyAddress, big.NewInt(0), storeCode))
					case "call":
						bad = signFrom(t, 28, 0, f.price, 1000000, execTo(f.counter, big.NewInt(1), nil))
					case "call_with_access_list":
						bad = signFrom(t, 28, 0, f.price, 1000000, accessListExecTo(f.counter, nil))
					}
					ok := signFrom(t, 26, 3, 2*f.price, 1000000, execTo(f.counter, big.NewInt(0), nil))
					blk := f.mint(t, newDiffActPool(t, map[string][]*action.SealedEnvelope{
						_honestSender.String(): {ok},
						_poisonSender.String(): {bad},
					}, _poisonSender))
					requireBlockActions(t, blk, ok)
					require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), blk.Receipts[0].Status)
					return blk
				})
			})
		}
	}
}

// bundleActPoolAt is bundleActPool for a bundle targeting height, followed
// by the pending actions.
func bundleActPoolAt(t *testing.T, height uint64, bundle []*action.SealedEnvelope, pending map[string][]*action.SealedEnvelope) *mock_actpool.MockActPool {
	bp := actpool.NewBundlePool(genesis.TestDefault())
	b := action.NewBundle()
	require.NoError(t, b.Add(bundle...))
	b.SetTargetBlockHeight(height)
	require.NoError(t, bp.AddBundle(context.Background(), identityset.Address(28), "bundle", b))
	ap := mock_actpool.NewMockActPool(gomock.NewController(t))
	ap.EXPECT().BundlePool().Return(bp).AnyTimes()
	ap.EXPECT().PendingActionMap().Return(pending).AnyTimes()
	ap.EXPECT().DeleteAction(gomock.Any()).AnyTimes()
	return ap
}

// TestMint_ErigonBundleRevert has the second action of a bundle fail after
// the first one ran through, with an honest action in the pool.
//
// Statedb reverts the failed bundle. History stores skip multi-action bundles
// because FinalizeTx discards the journal needed to roll back earlier actions.
// Both producers keep the draft and mint the honest pending action.
func TestMint_ErigonBundleRevert(t *testing.T) {
	for _, tc := range []string{"drain_then_send", "second_fails_after_evm", "second_reverts_bad_reason"} {
		t.Run(tc, func(t *testing.T) {
			forEachStore(t, func(t *testing.T, withHistory bool) *block.Block {
				var env *poisonEnv
				root := requireSameHistory(t, &env)
				poison := &poisonProtocol{bad: map[string]bool{}}
				if tc == "second_fails_after_evm" {
					poison = &poisonProtocol{stage: failReceipt}
				}
				f := newRollbackFixture(t, poison, withHistory, root)
				env = f.env
				var bundle []*action.SealedEnvelope
				switch tc {
				case "drain_then_send":
					// the first call moves almost all of the balance into the
					// contract, so the transfer after it cannot be paid
					bundle = []*action.SealedEnvelope{
						signFrom(t, 28, 0, f.price, 100000, execTo(f.counter, unit.ConvertIotxToRau(999), nil)),
						signFrom(t, 28, 1, f.price, 100000, func(b *action.EnvelopeBuilder) *action.EnvelopeBuilder {
							return b.SetAction(action.NewTransfer(unit.ConvertIotxToRau(500), identityset.Address(29).String(), nil))
						}),
					}
				case "second_fails_after_evm":
					bundle = []*action.SealedEnvelope{
						signFrom(t, 26, 3, f.price, 1000000, execTo(f.counter, big.NewInt(0), nil)),
						signFrom(t, 28, 0, f.price, 1000000, execTo(f.counter, big.NewInt(0), nil)),
					}
				case "second_reverts_bad_reason":
					bundle = []*action.SealedEnvelope{
						signFrom(t, 26, 3, f.price, 1000000, execTo(f.counter, big.NewInt(0), nil)),
						signFrom(t, 28, 0, f.price, 1000000, execTo(f.revertBad, big.NewInt(0), nil)),
					}
				}
				ok := signFrom(t, 26, 3, 2*f.price, 1000000, execTo(f.counter, big.NewInt(0), nil))
				pending := map[string][]*action.SealedEnvelope{_honestSender.String(): {ok}}
				ap := bundleActPoolAt(t, 2, bundle, pending)
				blk := f.mint(t, ap)
				requireBlockActions(t, blk, ok)
				require.Equal(t, uint64(2), blk.Height())
				return blk
			})
		})
	}
}

// The native store crosses the bundle deadline after action one finalized.
// History stores must skip that same bundle before its first action can run.
func TestMint_ErigonBundleDeadline(t *testing.T) {
	forEachStore(t, func(t *testing.T, withHistory bool) *block.Block {
		poison := &poisonProtocol{bad: map[string]bool{}}
		f := newRollbackFixture(t, poison, withHistory, "")
		calls := 0
		poison.beforeReceipt = func(ctx context.Context) {
			if protocol.MustGetActionCtx(ctx).Caller.String() != identityset.Address(28).String() {
				return
			}
			calls++
			dl, ok := ctx.Deadline()
			require.True(t, ok)
			time.Sleep(time.Until(dl.Add(10 * time.Millisecond)))
		}
		f.ctx = mintDeadlineContext{Context: f.ctx, deadline: time.Now().Add(2 * time.Second)}
		bundle := []*action.SealedEnvelope{
			signFrom(t, 28, 0, f.price, 100000, execTo(f.counter, big.NewInt(0), nil)),
			signFrom(t, 28, 1, f.price, 100000, execTo(f.counter, big.NewInt(0), nil)),
		}
		honest := signFrom(t, 26, 3, 2*f.price, 100000, execTo(f.counter, big.NewInt(0), nil))
		blk := f.mint(t, bundleActPoolAt(t, 2, bundle, map[string][]*action.SealedEnvelope{_honestSender.String(): {honest}}))
		requireBlockActions(t, blk, honest)
		if withHistory {
			require.Zero(t, calls)
		} else {
			require.Equal(t, 1, calls)
		}
		return blk
	})
}
