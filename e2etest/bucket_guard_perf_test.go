// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"math/big"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

const (
	qsbPerfEnv       = "QSB_PERF"
	qsbPerfRoundsEnv = "QSB_PERF_ROUNDS"
)

// TestBucketGuardBlockPerf times blocks filled to the block gas limit with
// guarded ops, through the full node path (IIP-65 §8). Set QSB_PERF=1 to run.
func TestBucketGuardBlockPerf(t *testing.T) {
	if os.Getenv(qsbPerfEnv) == "" {
		t.Skipf("set %s=1 to run the bucket guard block benchmark", qsbPerfEnv)
	}
	rounds := 5
	if v := os.Getenv(qsbPerfRoundsEnv); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		rounds = n
	}
	r := require.New(t)
	f := newGuardFixture(t, func(cfg *config.Config) {
		cfg.Genesis.BlockGasLimit = 25_000_000
		cfg.Genesis.TsunamiBlockGasLimit = 25_000_000
		cfg.Genesis.WakeBlockGasLimit = 25_000_000
		cfg.API.GRPCPort = testutil.RandomPort()
		cfg.API.HTTPPort = testutil.RandomPort()
		cfg.API.WebSocketPort = testutil.RandomPort()
		cfg.Network.Port = testutil.RandomPort()
		cfg.System.HTTPStatsPort = 0
	})
	defer f.teardown()
	f.gasPrice = big.NewInt(unit.Qev * 1000)
	const ownerID, sponsorID = 2, 1
	owner := identityset.Address(ownerID)
	bc, ap := f.test.cs.Blockchain(), f.test.cs.ActionPool()
	g := f.test.cfg.Genesis

	add := func(se *action.SealedEnvelope) {
		ctx, err := bc.Context(context.Background())
		r.NoError(err)
		ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: bc.TipHeight() + 1}))
		r.NoError(ap.Add(ctx, se))
	}
	signExact := func(id int, p guardPayload) *action.SealedEnvelope {
		gas, err := p.IntrinsicGas()
		r.NoError(err)
		elp := (&action.EnvelopeBuilder{}).SetNonce(f.nonce(id)).
			SetGasLimit(gas).SetGasPrice(f.gasPrice).SetChainID(f.chainID).SetAction(p).Build()
		return mustNoErr(action.Sign(elp, identityset.PrivateKey(id)))
	}
	now := func() time.Time {
		nowT := time.Now()
		if !nowT.After(f.blockTime) {
			nowT = f.blockTime.Add(time.Millisecond)
		}
		f.blockTime = nowT
		return nowT
	}
	mint := func() *block.Block {
		blk := mustNoErr(bc.MintNewBlock(now()))
		r.NoError(bc.CommitBlock(blk))
		ap.Reset()
		return blk
	}
	drain := func() {
		for n := 0; len(ap.PendingActionMap()) > 0; n++ {
			r.Less(n, 100, "the pool does not drain")
			blk := mint()
			for i, rcpt := range blk.Receipts {
				if _, ok := blk.Actions[i].Envelope.Action().(*action.GrantReward); ok {
					continue
				}
				r.EqualValues(iotextypes.ReceiptStatus_Success, rcpt.Status, "height %d: %T", blk.Height(), blk.Actions[i].Envelope.Action())
			}
		}
	}
	parallel := func(n int, fn func(i int)) {
		var wg sync.WaitGroup
		sem := make(chan struct{}, runtime.NumCPU())
		for i := 0; i < n; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				fn(i)
			}(i)
		}
		wg.Wait()
	}

	probe1 := f.guarded(guardKey(0xaa), owner, &bucketguard.GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 100, AnchorHeight: 5, AnchorHash: make([]byte, 32), Op: bucketguard.OpUnstake,
	})
	probe2Op := &bucketguard.GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 100, AnchorHeight: 5, AnchorHash: make([]byte, 32), Op: bucketguard.OpRotate,
	}
	f.newGuard(probe2Op, owner, guardKey(0xbb), owner)
	probe2 := f.guarded(guardKey(0xaa), owner, probe2Op)
	n1 := int(g.WakeBlockGasLimit / mustNoErr(probe1.IntrinsicGas()))
	n2 := int(g.WakeBlockGasLimit / mustNoErr(probe2.IntrinsicGas()))
	nBuckets := n2 + n1*rounds

	add(f.register(1, "cand1").act)
	drain()
	stake := unit.ConvertIotxToRau(100)
	for i := 0; i < nBuckets; i++ {
		add(f.createStake(ownerID, "cand1", stake).act)
		if (i+1)%200 == 0 {
			drain()
		}
	}
	drain()
	for bc.TipHeight()+1 < guardFork {
		mint()
	}

	keys := []*signer.PrivateKey{guardKey(0xa), guardKey(0xb)}
	binds := make([]*action.BindBucketGuard, nBuckets)
	parallel(nBuckets, func(i int) { binds[i] = f.bind(uint64(i+1), keys[0], 1, owner) })
	for _, b := range binds {
		add(signExact(ownerID, b))
	}
	drain()

	type state struct{ gen, nonce uint64 }
	guards := make(map[uint64]*state, nBuckets)
	for i := 1; i <= nBuckets; i++ {
		guards[uint64(i)] = &state{gen: 1}
	}
	keyOf := func(s *state) *signer.PrivateKey { return keys[(s.gen-1)%2] }

	type sample struct {
		mint, commit, decode time.Duration
		ops                  int
		gas                  uint64
	}
	results := map[string][]sample{}
	measure := func(name string, ops []*action.GuardedBucketOp, want iotextypes.ReceiptStatus) {
		hashes := map[hash.Hash256]bool{}
		for _, op := range ops {
			se := signExact(sponsorID, op)
			hashes[mustNoErr(se.Hash())] = true
			add(se)
		}
		runtime.GC()
		start := time.Now()
		blk := mustNoErr(bc.MintNewBlock(now()))
		minted := time.Since(start)
		start = time.Now()
		r.NoError(bc.CommitBlock(blk))
		committed := time.Since(start)
		ap.Reset()
		buf := mustNoErr(blk.Serialize())
		start = time.Now()
		_, err := block.NewDeserializer(f.test.cfg.Chain.EVMNetworkID).DeserializeBlock(buf)
		decoded := time.Since(start)
		r.NoError(err)
		var n int
		var gas uint64
		for _, rcpt := range blk.Receipts {
			if hashes[rcpt.ActionHash] {
				n++
				gas += rcpt.GasConsumed
				r.EqualValues(want, rcpt.Status, name)
			}
		}
		r.Equal(len(ops), n, "%s: every op must be in the block", name)
		results[name] = append(results[name], sample{minted, committed, decoded, n, gas})
		t.Logf("qsb-perf scenario=%s height=%d ops=%d gas=%d bytes=%d mint=%v commit=%v decode=%v",
			name, blk.Height(), n, gas, len(buf), minted, committed, decoded)
	}
	sign := func(k *signer.PrivateKey, op *bucketguard.GuardedBucketOp) *action.GuardedBucketOp {
		return f.guarded(k, owner, op)
	}

	for round := 0; round < rounds; round++ {
		measure("empty", nil, iotextypes.ReceiptStatus_Success)

		ops := make([]*action.GuardedBucketOp, n1)
		parallel(n1, func(i int) {
			idx := uint64(n2 + n1*round + i + 1)
			s := guards[idx]
			ops[i] = sign(keyOf(s), f.op(idx, bucketguard.OpUnstake, s.gen, s.nonce))
		})
		measure("unstake", ops, iotextypes.ReceiptStatus_Success)

		ops = make([]*action.GuardedBucketOp, n2)
		parallel(n2, func(i int) {
			idx := uint64(i + 1)
			s := guards[idx]
			op := f.op(idx, bucketguard.OpRotate, s.gen, s.nonce)
			f.newGuard(op, owner, keys[s.gen%2], owner)
			ops[i] = sign(keyOf(s), op)
		})
		measure("rotate", ops, iotextypes.ReceiptStatus_Success)
		for i := 1; i <= n2; i++ {
			guards[uint64(i)].gen++
			guards[uint64(i)].nonce++
		}
	}

	median := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2]
	}
	medians := func(name string) (mint, commit, decode time.Duration) {
		var m, c, d []time.Duration
		for _, s := range results[name] {
			m, c, d = append(m, s.mint), append(c, s.commit), append(d, s.decode)
		}
		return median(m), median(c), median(d)
	}
	emptyMint, emptyCommit, _ := medians("empty")
	for _, name := range []string{"unstake", "rotate"} {
		mint, commit, decode := medians(name)
		s := results[name][0]
		perOp := (mint - emptyMint) / time.Duration(s.ops)
		t.Logf("qsb-perf summary scenario=%s ops=%d gas_per_op=%d median_mint=%v empty_mint=%v exec_per_op=%v median_commit=%v empty_commit=%v median_decode=%v",
			name, s.ops, s.gas/uint64(s.ops), mint, emptyMint, perOp, commit, emptyCommit, decode)
	}
}
