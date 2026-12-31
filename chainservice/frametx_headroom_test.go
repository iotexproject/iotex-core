// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// frameNode is a single NOOP-consensus node with Atlantic active, minting
// blocks at chosen times.
type frameNode struct {
	t      *testing.T
	r      *require.Assertions
	cs     *ChainService
	fNonce uint64
}

func newFrameNode(t *testing.T) *frameNode {
	r := require.New(t)
	dir := t.TempDir()
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Consensus.Scheme = config.NOOPScheme
	cfg.Chain.ID = 1
	cfg.Chain.EVMNetworkID = 4689
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
	cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
	cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
	cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
	cfg.ActPool.Store = nil
	g := genesis.TestDefault()
	g.PacificBlockHeight, g.AleutianBlockHeight, g.BeringBlockHeight, g.CookBlockHeight = 0, 0, 0, 0
	g.DardanellesBlockHeight, g.DaytonaBlockHeight, g.EasterBlockHeight, g.FairbankBlockHeight = 0, 0, 0, 0
	g.FbkMigrationBlockHeight, g.GreenlandBlockHeight, g.HawaiiBlockHeight, g.IcelandBlockHeight = 0, 0, 0, 0
	g.JutlandBlockHeight, g.KamchatkaBlockHeight, g.LordHoweBlockHeight, g.MidwayBlockHeight = 0, 0, 0, 0
	g.NewfoundlandBlockHeight, g.OkhotskBlockHeight, g.PalauBlockHeight, g.QuebecBlockHeight = 0, 0, 0, 0
	g.RedseaBlockHeight, g.SumatraBlockHeight, g.TsunamiBlockHeight, g.UpernavikBlockHeight = 0, 0, 0, 0
	g.VanuatuBlockHeight, g.WakeBlockHeight, g.XinguBlockHeight, g.XinguBetaBlockHeight = 1, 1, 1, 1
	g.YapBlockHeight, g.YapBetaBlockHeight = 1, 1
	g.ZanzibarBlockHeight, g.ZanzibarBetaBlockHeight, g.ZanzibarGammaBlockHeight = math.MaxUint64, math.MaxUint64, math.MaxUint64
	g.AtlanticBlockHeight = 2
	g.InitBalanceMap[identityset.Address(28).String()] = "100000000000000000000000"
	cfg.Genesis = g
	cs, err := NewBuilder(cfg).Build()
	r.NoError(err)
	r.NoError(cs.Start(context.Background()))
	t.Cleanup(func() { _ = cs.Stop(context.Background()) })
	n := &frameNode{t: t, r: r, cs: cs}
	n.mintAt(time.Unix(g.Timestamp, 0).Add(10 * time.Second))
	return n
}

func (n *frameNode) tipTime() time.Time {
	hdr, err := n.cs.Blockchain().BlockHeaderByHeight(n.cs.Blockchain().TipHeight())
	n.r.NoError(err)
	return hdr.Timestamp()
}

func (n *frameNode) mintAt(ts time.Time) *block.Block {
	previous, err := n.cs.FrameTxBroadcastState()
	n.r.NoError(err)
	blk, err := n.cs.Blockchain().MintNewBlock(ts)
	n.r.NoError(err)
	n.r.NoError(n.cs.Blockchain().CommitBlock(blk))
	n.r.Eventually(func() bool {
		version, err := n.cs.FrameTxBroadcastState()
		return err == nil && version.ParentHash == blk.HashBlock() && version.PoolGeneration != previous.PoolGeneration
	}, time.Second, time.Millisecond, "wait for the block subscriber to reset the pool")
	return blk
}

func (n *frameNode) mintAfter(d time.Duration) *block.Block { return n.mintAt(n.tipTime().Add(d)) }

// deploySenders creates k contract accounts whose VERIFY frame approves
// execution and payment, funded for FrameTx fees.
func (n *frameNode) deploySenders(k int) []common.Address {
	return n.deployApprovers(k, types.ApproveExecutionAndPayment, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))
}

// deployApprovers creates k contract accounts whose VERIFY frame approves
// scope, each funded with value.
func (n *frameNode) deployApprovers(k int, scope uint64, value *big.Int) []common.Address {
	approve := []byte{0x60, byte(scope), 0x5f, 0x5f, 0xaa}
	initcode := append([]byte{0x60, byte(len(approve)), 0x80, 0x60, 0x0b, 0x60, 0x00, 0x39, 0x60, 0x00, 0xf3}, approve...)
	var deps []*action.SealedEnvelope
	for i := 0; i < k; i++ {
		elp := (&action.EnvelopeBuilder{}).SetNonce(n.fNonce).SetGasLimit(1_000_000).
			SetGasPrice(big.NewInt(1_000_000_000_000)).SetChainID(1).
			SetAction(action.NewExecution(action.EmptyAddress, value, initcode)).Build()
		selp, err := action.Sign(elp, identityset.PrivateKey(28))
		n.r.NoError(err)
		n.r.NoError(n.cs.ActionPool().Add(context.Background(), selp))
		n.fNonce++
		deps = append(deps, selp)
	}
	blk := n.mintAfter(2500 * time.Millisecond)
	var out []common.Address
	for _, d := range deps {
		h, _ := d.Hash()
		for _, rc := range blk.Receipts {
			if rc.ActionHash == h && rc.Status == uint64(iotextypes.ReceiptStatus_Success) && rc.ContractAddress != "" {
				a, err := address.FromString(rc.ContractAddress)
				n.r.NoError(err)
				out = append(out, common.BytesToAddress(a.Bytes()))
			}
		}
	}
	n.r.Len(out, k)
	return out
}

func (n *frameNode) nonce(a common.Address) uint64 {
	io, _ := address.FromBytes(a.Bytes())
	nonce, err := n.cs.ActionPool().GetPendingNonce(io.String())
	n.r.NoError(err)
	return nonce
}

func (n *frameNode) strikes(a common.Address) uint64 {
	s, ok := n.cs.ActionPool().(interface {
		FrameTxStrikes(address.Address, uint64) uint64
	})
	n.r.True(ok)
	io, _ := address.FromBytes(a.Bytes())
	return s.FrameTxStrikes(io, n.cs.Blockchain().TipHeight()+1)
}

func expiryFrameTx(t *testing.T, sender common.Address, nonce uint64, expiry time.Time) *action.SealedEnvelope {
	exp := params.FrameTxExpiryVerifier
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, uint64(expiry.Unix()))
	bob := common.HexToAddress("0x000000000000000000000000000000000000b0b0")
	ftx := &types.FrameTx{
		ChainID: uint256.NewInt(4689), Nonce: nonce, Sender: sender,
		Fees: types.Fees{
			MaxFee:               new(uint256.Int).Mul(uint256.NewInt(6_000_000), uint256.NewInt(1_000_000_000_000)),
			MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
		},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &exp, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: data},
			{Mode: types.ModeSender, Target: &bob, GasLimits: types.Limits{Execution: 21_000}, Value: new(uint256.Int)},
		},
	}
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
	require.NoError(t, err)
	return selp
}

// TestFrameTxExpiryHeadroomSameForGossipAndLocal: gossip and local
// submissions check the expiry frame against the same time, tip + 2 block
// intervals. A transaction expiring before that is rejected on both paths
// as expired (no EVM run, no strike); one expiring at or after it is
// accepted on both paths and included when the next block comes one slot
// late. First-time senders with a far expiry are included throughout.
func TestFrameTxExpiryHeadroomSameForGossipAndLocal(t *testing.T) {
	n := newFrameNode(t)
	offsets := []time.Duration{3 * time.Second, 4500 * time.Millisecond, 5 * time.Second, 7500 * time.Millisecond, 60 * time.Second}
	blockAfter := []time.Duration{2500 * time.Millisecond, 5 * time.Second, 7500 * time.Millisecond}
	senders := n.deploySenders(2*len(offsets)*len(blockAfter) + 3*len(offsets)*len(blockAfter))
	next := 0
	take := func() common.Address { s := senders[next]; next++; return s }
	n.mintAfter(2500 * time.Millisecond)
	for _, after := range blockAfter {
		for _, off := range offsets {
			tip := n.tipTime()
			gossipSender, localSender := take(), take()
			gossipTx := expiryFrameTx(t, gossipSender, n.nonce(gossipSender), tip.Add(off))
			localTx := expiryFrameTx(t, localSender, n.nonce(localSender), tip.Add(off))
			gErr := n.cs.ValidateFrameTxBroadcast(gossipTx)
			if gErr == nil {
				gErr = n.cs.ActionPool().Add(context.Background(), gossipTx)
			}
			lErr := n.cs.ActionPool().Add(context.Background(), localTx)
			var honest []*action.SealedEnvelope
			for i := 0; i < 3; i++ {
				s := take()
				tx := expiryFrameTx(t, s, n.nonce(s), tip.Add(time.Hour))
				n.r.NoError(n.cs.ActionPool().Add(context.Background(), tx))
				honest = append(honest, tx)
			}
			name := fmt.Sprintf("expiry tip+%v, block tip+%v", off, after)
			// TIMESTAMP is in whole seconds: expired when the block second is
			// past the expiry second
			expiry := tip.Add(off).Unix()
			if tip.Add(5*time.Second).Unix() > expiry {
				n.r.ErrorIs(gErr, action.ErrFrameTxExpired, name)
				n.r.ErrorIs(lErr, action.ErrFrameTxExpired, name)
			} else {
				n.r.NoError(gErr, name)
				n.r.NoError(lErr, name)
			}
			blk := n.mintAfter(after)
			in := make(map[[32]byte]bool)
			for _, a := range blk.Actions {
				h, _ := a.Hash()
				in[h] = true
			}
			for _, tx := range honest {
				h, _ := tx.Hash()
				n.r.True(in[h], name+": first-time sender included")
			}
			for _, tx := range []*action.SealedEnvelope{gossipTx, localTx} {
				h, _ := tx.Hash()
				// accepted transactions expire at or after tip + 5 s, so they
				// fit a block up to one slot late
				accepted := tip.Add(5*time.Second).Unix() <= expiry
				n.r.Equal(accepted && tip.Add(after).Unix() <= expiry, in[h], name)
				if after <= 5*time.Second {
					n.r.Equal(accepted, in[h], name)
				}
			}
			n.r.Zero(n.strikes(gossipSender), name)
			n.r.Zero(n.strikes(localSender), name)
		}
	}
}

type relayValidationWindow struct {
	action.SealedEnvelopeValidator
	validateRelay func(context.Context, *action.SealedEnvelope) (uint64, address.Address, *big.Int, error)
	after         func()
}

func (v *relayValidationWindow) ValidateForRelay(ctx context.Context, tx *action.SealedEnvelope) (uint64, address.Address, *big.Int, error) {
	gas, payer, cost, err := v.validateRelay(ctx, tx)
	v.after()
	return gas, payer, cost, err
}

func TestFrameTxRelayRetriesAfterParentOrPoolChanges(t *testing.T) {
	n := newFrameNode(t)
	sender := n.deploySenders(1)[0]
	tx := expiryFrameTx(t, sender, n.nonce(sender), n.tipTime().Add(time.Hour))
	original := n.cs.frameTxAdmission
	relay := original.(interface {
		ValidateForRelay(context.Context, *action.SealedEnvelope) (uint64, address.Address, *big.Int, error)
	})
	start, err := n.cs.FrameTxBroadcastState()
	n.r.NoError(err)
	n.cs.frameTxAdmission = &relayValidationWindow{
		SealedEnvelopeValidator: original,
		validateRelay:           relay.ValidateForRelay,
		after: func() {
			// Commit an ordinary signed transfer after prefix execution and
			// before the relay's pool check finishes.
			elp := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(n.fNonce).SetGasLimit(10_000).
				SetGasPrice(big.NewInt(1_000_000_000_000)).
				SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)).Build()
			ordinary, err := action.Sign(elp, identityset.PrivateKey(28))
			n.r.NoError(err)
			n.r.NoError(n.cs.ActionPool().Add(context.Background(), ordinary))
			blk := n.mintAfter(2500 * time.Millisecond)
			oh, err := ordinary.Hash()
			n.r.NoError(err)
			var included bool
			for _, rec := range blk.Receipts {
				included = included || rec.ActionHash == oh
			}
			n.r.True(included)
		},
	}
	gas, err := n.cs.ValidateFrameTxBroadcastAt(tx, start)
	n.r.ErrorIs(err, action.ErrFrameTxStateChanged)
	n.r.Positive(gas, "work performed on the preceding parent is still metered")
	n.cs.frameTxAdmission = original
	afterCommit, err := n.cs.FrameTxBroadcastState()
	n.r.NoError(err)
	n.r.NotEqual(start.ParentHash, afterCommit.ParentHash)
	n.r.NoError(n.cs.ValidateFrameTxBroadcast(tx))

	n.cs.frameTxAdmission = &relayValidationWindow{
		SealedEnvelopeValidator: original, validateRelay: relay.ValidateForRelay,
		after: n.cs.ActionPool().Reset,
	}
	_, err = n.cs.ValidateFrameTxBroadcastAt(tx, afterCommit)
	n.r.ErrorIs(err, action.ErrFrameTxStateChanged)
	afterReset, err := n.cs.FrameTxBroadcastState()
	n.r.NoError(err)
	n.r.Equal(afterCommit.ParentHash, afterReset.ParentHash)
	n.r.NotEqual(afterCommit.PoolGeneration, afterReset.PoolGeneration)
	n.cs.frameTxAdmission = original
	n.r.NoError(n.cs.ValidateFrameTxBroadcast(tx))
	n.r.NoError(n.cs.ActionPool().Add(context.Background(), tx))
	n.mintAfter(2500 * time.Millisecond)
	_, err = n.cs.ValidateFrameTxBroadcastWithGas(tx)
	n.r.ErrorIs(err, action.ErrNonceTooLow, "the selected workspace confirms that the nonce was consumed")
}
