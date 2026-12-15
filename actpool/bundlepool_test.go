package actpool

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func newTestBundle(t *testing.T, nonce uint64, targetHeight uint64) *action.Bundle {
	t.Helper()
	se, err := action.SignedTransfer(
		identityset.Address(1).String(),
		identityset.PrivateKey(2),
		nonce,
		big.NewInt(1),
		nil,
		21000,
		big.NewInt(1),
	)
	require.NoError(t, err)
	b := action.NewBundle()
	require.NoError(t, b.Add(se))
	b.SetTargetBlockHeight(targetHeight)
	return b
}

func newTestBlock(t *testing.T, height uint64) block.Block {
	t.Helper()
	blk, err := block.NewTestingBuilder().SetHeight(height).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	return blk
}

func TestBundlePool_ReceiveBlock(t *testing.T) {
	ctx := context.Background()
	sender := identityset.Address(2)

	t.Run("nil block", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		require.ErrorIs(t, bp.ReceiveBlock(nil), ErrNilBlock)
	})

	t.Run("height too low", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		blk100 := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk100))
		// same height
		blk100again := newTestBlock(t, 100)
		require.ErrorIs(t, bp.ReceiveBlock(&blk100again), ErrBlockHeightTooLow)
		// lower height
		blk99 := newTestBlock(t, 99)
		require.ErrorIs(t, bp.ReceiveBlock(&blk99), ErrBlockHeightTooLow)
	})

	t.Run("removes expired bundles and keeps future bundles", func(t *testing.T) {
		// Future bundles survive block reception.
		bp := NewBundlePool(genesis.Default)
		blk100 := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk100))

		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-101", newTestBundle(t, 1, 101)))
		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-102", newTestBundle(t, 2, 102)))
		require.Equal(t, 2, bp.Size())

		blk101 := newTestBlock(t, 101)
		require.NoError(t, bp.ReceiveBlock(&blk101))

		require.Equal(t, 1, bp.Size())
		_, _, bundles, err := bp.BundlesAtHeight(102)
		require.NoError(t, err)
		require.Equal(t, 1, len(bundles))
		_, _, _, err = bp.BundlesAtHeight(101)
		require.ErrorIs(t, err, ErrNoBundlesForHeight)
	})

	t.Run("initial state prunes stale bundles on first block", func(t *testing.T) {
		// When height == 0 (pool just created / after Reset), the first ReceiveBlock
		// prunes all bundles whose targetHeight <= received block height.
		bp := NewBundlePool(genesis.Default)

		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-50", newTestBundle(t, 1, 50)))
		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-90", newTestBundle(t, 2, 90)))
		require.Equal(t, 2, bp.Size())

		blk60 := newTestBlock(t, 60)
		require.NoError(t, bp.ReceiveBlock(&blk60))

		// height=50 bundle pruned (50 <= 60); height=90 bundle survives (90 > 60)
		require.Equal(t, 1, bp.Size())
		_, _, _, err := bp.BundlesAtHeight(50)
		require.ErrorIs(t, err, ErrNoBundlesForHeight)
		_, _, bundles, err := bp.BundlesAtHeight(90)
		require.NoError(t, err)
		require.Equal(t, 1, len(bundles))
	})

	t.Run("Reset clears pool and resets height", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		blk100 := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk100))

		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-101", newTestBundle(t, 1, 101)))
		require.Equal(t, 1, bp.Size())

		bp.Reset()
		require.Equal(t, 0, bp.Size())

		// After Reset height is 0; bundles for any height 1..maxLookahead are accepted again.
		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-50-after-reset", newTestBundle(t, 2, 50)))
		require.Equal(t, 1, bp.Size())
	})
}

func TestBundlePool_Validator(t *testing.T) {
	ctx := context.Background()
	sender := identityset.Address(2)

	t.Run("validator rejects bundle", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		bp.SetValidator(func(_ context.Context, _ *action.SealedEnvelope) error {
			return errors.New("rejected by validator")
		})
		blk := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk))

		err := bp.AddBundle(ctx, sender, "uuid-1", newTestBundle(t, 1, 101))
		require.Error(t, err)
		require.Equal(t, 0, bp.Size())
	})

	t.Run("validator passes bundle", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		bp.SetValidator(func(_ context.Context, _ *action.SealedEnvelope) error {
			return nil
		})
		blk := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk))

		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-1", newTestBundle(t, 1, 101)))
		require.Equal(t, 1, bp.Size())
	})

	t.Run("validator called for each action in bundle", func(t *testing.T) {
		bp := NewBundlePool(genesis.Default)
		callCount := 0
		bp.SetValidator(func(_ context.Context, _ *action.SealedEnvelope) error {
			callCount++
			return nil
		})
		blk := newTestBlock(t, 100)
		require.NoError(t, bp.ReceiveBlock(&blk))

		// Bundle with 2 actions
		se1 := newTestBundle(t, 1, 101)
		se2, err := action.SignedTransfer(
			identityset.Address(1).String(), identityset.PrivateKey(3),
			2, big.NewInt(1), nil, 21000, big.NewInt(1),
		)
		require.NoError(t, err)
		require.NoError(t, se1.Add(se2))

		require.NoError(t, bp.AddBundle(ctx, sender, "uuid-1", se1))
		require.Equal(t, 2, callCount)
	})
}

func TestBundlePool_AddAndGetBundles(t *testing.T) {
	require := require.New(t)
	bp := NewBundlePool(genesis.Default)
	blk, err := block.NewTestingBuilder().SetHeight(100).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	se, err := action.SignedTransfer(
		identityset.Address(1).String(),
		identityset.PrivateKey(2),
		0,
		big.NewInt(1000),
		[]byte("test"),
		100000,
		big.NewInt(1),
	)
	require.NoError(err)
	se2, err := action.SignedTransfer(
		identityset.Address(2).String(),
		identityset.PrivateKey(3),
		0,
		big.NewInt(1000),
		[]byte("test"),
		100000,
		big.NewInt(1),
	)
	require.NoError(err)
	require.NoError(bp.ReceiveBlock(&blk))
	ctx := context.Background()
	sender := identityset.Address(2)
	t.Run("nil bundle", func(t *testing.T) {
		require.Error(bp.AddBundle(ctx, sender, "uuid-1", nil))
	})
	t.Run("empty bundle", func(t *testing.T) {
		require.Error(bp.AddBundle(ctx, sender, "uuid-empty", action.NewBundle()))
	})

	t.Run("non-empty bundle", func(t *testing.T) {
		bundle := action.NewBundle()
		require.NoError(bundle.Add(se))
		require.NoError(bundle.Add(se2))
		bundle.SetTargetBlockHeight(102)
		require.Equal(0, bp.Size())
		require.NoError(bp.AddBundle(ctx, sender, "uuid-valid", bundle))
		require.Equal(1, bp.Size())
		t.Run("get bundle by target height", func(t *testing.T) {
			uuids, senders, bundles, err := bp.BundlesAtHeight(102)
			require.NoError(err)
			require.Equal(1, len(bundles))
			require.Equal(1, len(uuids))
			require.Equal(1, len(senders))
			require.Equal("uuid-valid", uuids[0])
			require.Equal(sender.String(), senders[0].String())
			require.Equal(2, bundles[0].Len())
			require.Equal(uint64(102), bundles[0].TargetBlockHeight())
		})
		t.Run("invalid target height", func(t *testing.T) {
			bundle.SetTargetBlockHeight(99)
			require.Error(bp.AddBundle(ctx, sender, "uuid-less", bundle))
			bundle.SetTargetBlockHeight(100)
			require.Error(bp.AddBundle(ctx, sender, "uuid-equal", bundle))
			// beyond max lookahead
			bundle.SetTargetBlockHeight(100 + DefaultMaxBundleLookahead + 1)
			require.ErrorIs(bp.AddBundle(ctx, sender, "uuid-far-future", bundle), ErrBundleTargetHeight)
			bundle.SetTargetBlockHeight(102)
		})
		t.Run("pool size limit", func(t *testing.T) {
			bp.SetMaxSize(1) // pool already has 1 bundle
			bundle2 := action.NewBundle()
			require.NoError(bundle2.Add(se))
			bundle2.SetTargetBlockHeight(103)
			require.ErrorIs(bp.AddBundle(ctx, sender, "uuid-overflow", bundle2), ErrBundlePoolFull)
			bp.SetMaxSize(DefaultMaxBundlePoolSize) // restore
		})
		t.Run("add dup bundle", func(t *testing.T) {
			require.Error(bp.AddBundle(ctx, sender, "uuid-dup-hash", bundle))
			bundle.SetTargetBlockHeight(103)
			require.Error(bp.AddBundle(ctx, sender, "uuid-valid", bundle))
			require.Equal(1, bp.Size())
			bundle.SetTargetBlockHeight(102)
		})
		t.Run("Delete bundle", func(t *testing.T) {
			require.NoError(bp.DeleteBundle("uuid-valid"))
			require.Equal(0, bp.Size())
			_, _, _, err := bp.BundlesAtHeight(102)
			require.Error(err)
		})
	})
}

func TestBundlePoolCountBounds(t *testing.T) {
	ctx := context.Background()
	for _, perSender := range []bool{false, true} {
		t.Run(fmt.Sprintf("perSender=%t", perSender), func(t *testing.T) {
			bp := NewBundlePool(genesis.Default)
			for i := 0; i < 16; i++ {
				sender, height := identityset.Address(i), uint64(1)
				if perSender {
					sender, height = identityset.Address(0), uint64(i+1)
				}
				require.NoError(t, bp.AddBundle(ctx, sender, fmt.Sprint(i), newTestBundle(t, uint64(i), height)))
			}
			sender, height := identityset.Address(20), uint64(1)
			if perSender {
				sender, height = identityset.Address(0), uint64(17)
			}
			b := newTestBundle(t, 99, height)
			require.ErrorIs(t, bp.AddBundle(ctx, sender, "overflow", b), ErrBundlePoolFull)
			require.NoError(t, bp.DeleteBundle("0"))
			require.NoError(t, bp.AddBundle(ctx, sender, "overflow", b))
			require.Equal(t, 16, bp.Size())
		})
	}
}

func payloadBundle(t *testing.T, nonce, height uint64, payloadSize int) *action.Bundle {
	t.Helper()
	se, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(2), nonce, big.NewInt(1), make([]byte, payloadSize), 21000, big.NewInt(1))
	require.NoError(t, err)
	b := action.NewBundle()
	require.NoError(t, b.Add(se))
	b.SetTargetBlockHeight(height)
	return b
}

func TestBundlePoolBundleByteBoundary(t *testing.T) {
	bp := NewBundlePool(genesis.Default)
	payloadSize := defaultMaxBundleBytes - 1024
	b := payloadBundle(t, 1, 1, payloadSize)
	payloadSize += defaultMaxBundleBytes - b.ByteSize() - len("at-limit")
	b = payloadBundle(t, 1, 1, payloadSize)
	require.Equal(t, defaultMaxBundleBytes, b.ByteSize()+len("at-limit"))
	require.NoError(t, bp.AddBundle(context.Background(), identityset.Address(2), "at-limit", b))
	b = payloadBundle(t, 2, 1, payloadSize+1)
	require.Equal(t, defaultMaxBundleBytes+1, b.ByteSize()+len("at-limit"))
	require.ErrorIs(t, bp.AddBundle(context.Background(), identityset.Address(2), "at-limit", b), ErrBundleTooLarge)
	require.Equal(t, defaultMaxBundleBytes, bp.totalBytes)
}

func TestBundlePoolByteBoundsAndAccounting(t *testing.T) {
	ctx, sender := context.Background(), identityset.Address(2)
	bp := NewBundlePool(genesis.Default)
	require.ErrorIs(t, bp.AddBundle(ctx, sender, "too-big", payloadBundle(t, 0, 1, defaultMaxBundleBytes)), ErrBundleTooLarge)
	require.Zero(t, bp.totalBytes)
	var total int
	for i := 0; i < 32; i++ {
		b := payloadBundle(t, uint64(i), uint64(i+1), defaultMaxBundleBytes-1024)
		require.NoError(t, bp.AddBundle(ctx, identityset.Address(i%4), fmt.Sprint(i), b))
		total += b.ByteSize() + len(fmt.Sprint(i))
	}
	require.Equal(t, total, bp.totalBytes)
	b := payloadBundle(t, 99, 40, defaultMaxBundleBytes-1024)
	require.ErrorIs(t, bp.AddBundle(ctx, sender, "pool-full", b), ErrBundlePoolFull)
	require.Equal(t, total, bp.totalBytes)
	require.NoError(t, bp.DeleteBundle("0"))
	require.NoError(t, bp.AddBundle(ctx, sender, "pool-full", b))
	blk := newTestBlock(t, 10)
	require.NoError(t, bp.ReceiveBlock(&blk))
	blk = newTestBlock(t, 35) // prune skipped heights after the initial ReceiveBlock
	require.NoError(t, bp.ReceiveBlock(&blk))
	require.Equal(t, b.ByteSize()+len("pool-full"), bp.totalBytes)
	require.Equal(t, map[string]int{sender.String(): 1}, bp.senderCounts)
	require.Len(t, bp.targetHeightToBundles, 1)
	require.Len(t, bp.uuids, 1)
	require.Equal(t, 1, bp.Size())
	require.NoError(t, bp.DeleteBundle("pool-full"))
	require.Zero(t, bp.totalBytes)
	require.Empty(t, bp.senderCounts)
	require.NoError(t, bp.AddBundle(ctx, sender, "reset", newTestBundle(t, 1, 40)))
	bp.Reset()
	require.Zero(t, bp.totalBytes)
	require.Empty(t, bp.senderCounts)
	require.Empty(t, bp.uuids)
	require.Empty(t, bp.targetHeightToBundles)
	require.NoError(t, bp.AddBundle(ctx, sender, "reset", newTestBundle(t, 1, 1)))
}

func TestBundlePoolRejectsBlobs(t *testing.T) {
	for _, sidecarOnly := range []bool{false, true} {
		hashes, sidecar := []common.Hash{{1}}, (*types.BlobTxSidecar)(nil)
		if sidecarOnly {
			hashes, sidecar = nil, &types.BlobTxSidecar{}
		}
		elp := (&action.EnvelopeBuilder{}).SetTxType(action.BlobTxType).
			SetGasLimit(21000).SetBlobTxData(uint256.NewInt(1), hashes, sidecar).
			SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)).Build()
		se, err := action.Sign(elp, identityset.PrivateKey(2))
		require.NoError(t, err)
		b := action.NewBundle()
		require.NoError(t, b.Add(se))
		b.SetTargetBlockHeight(1)
		bp := NewBundlePool(genesis.Default)
		bp.SetValidator(func(context.Context, *action.SealedEnvelope) error { t.Fatal("blob reached validator"); return nil })
		require.ErrorContains(t, bp.AddBundle(context.Background(), identityset.Address(2), "blob", b), "blob transactions")
		require.Zero(t, bp.Size())
		require.Zero(t, bp.totalBytes)
		require.Empty(t, bp.senderCounts)
	}
}

func TestBundlePoolAnonymousSenderDoesNotConsumeQuota(t *testing.T) {
	zero, err := address.FromString(address.ZeroAddress)
	require.NoError(t, err)
	for _, sender := range []address.Address{nil, zero} {
		t.Run(fmt.Sprint(sender), func(t *testing.T) {
			ctx := context.Background()
			bp := NewBundlePool(genesis.Default)
			// Reuse a signer's transaction across target heights.
			for i := 1; i <= defaultMaxBundlesPerSender+1; i++ {
				require.NoError(t, bp.AddBundle(ctx, sender, fmt.Sprint(i), newTestBundle(t, 1, uint64(i))))
			}
			require.Empty(t, bp.senderCounts)
			// The signer still has their full authenticated quota.
			signer := identityset.Address(2)
			for i := 1; i <= defaultMaxBundlesPerSender; i++ {
				require.NoError(t, bp.AddBundle(ctx, signer, fmt.Sprintf("signer-%d", i), newTestBundle(t, 2, uint64(i))))
			}
			require.ErrorIs(t, bp.AddBundle(ctx, signer, "overflow", newTestBundle(t, 2, 17)), ErrBundlePoolFull)
			// Anonymous ingress is still bounded by the per-height cap.
			for i := 0; i < defaultMaxBundlesPerHeight; i++ {
				require.NoError(t, bp.AddBundle(ctx, sender, fmt.Sprintf("height-%d", i), newTestBundle(t, uint64(i), 50)))
			}
			require.ErrorIs(t, bp.AddBundle(ctx, sender, "height-overflow", newTestBundle(t, 99, 50)), ErrBundlePoolFull)
			require.NoError(t, bp.DeleteBundle("1"))
			require.Equal(t, map[string]int{signer.String(): defaultMaxBundlesPerSender}, bp.senderCounts)
			blk := newTestBlock(t, 50)
			require.NoError(t, bp.ReceiveBlock(&blk))
			require.Empty(t, bp.senderCounts)
			require.Zero(t, bp.totalBytes)
		})
	}
}

func TestBundlePoolRollbackGasBoundary(t *testing.T) {
	g := genesis.TestDefault()
	budget := g.BlockGasLimitByHeight(1) / 10
	for _, gas := range []uint64{budget, budget + 1} {
		t.Run(fmt.Sprint(gas), func(t *testing.T) {
			bp := NewBundlePool(g)
			validated := false
			bp.SetValidator(func(context.Context, *action.SealedEnvelope) error {
				validated = true
				return nil
			})
			act, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(2), 1, big.NewInt(1), nil, gas, big.NewInt(1))
			require.NoError(t, err)
			b := action.NewBundle()
			require.NoError(t, b.Add(act))
			b.SetTargetBlockHeight(1)
			err = bp.AddBundle(context.Background(), nil, "boundary", b)
			if gas == budget {
				require.NoError(t, err)
				require.True(t, validated)
			} else {
				require.ErrorIs(t, err, ErrBundleTooLarge)
				require.False(t, validated)
				require.Zero(t, bp.Size())
				require.Zero(t, bp.totalBytes)
			}
		})
	}
}

// Invalid signatures must not hide cheap admission failures on public ingress.
func TestBundlePool_CheapChecksBeforeSignature(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*BundlePool, *action.Bundle)
		want  error
	}{
		{"past height", func(bp *BundlePool, b *action.Bundle) { b.SetTargetBlockHeight(0) }, ErrBundleTargetHeight},
		{"future height", func(bp *BundlePool, b *action.Bundle) { b.SetTargetBlockHeight(DefaultMaxBundleLookahead + 1) }, ErrBundleTargetHeight},
		{"duplicate hash", func(bp *BundlePool, b *action.Bundle) { bp.metas[b.Hash()] = &meta{} }, ErrBundleExists},
		{"duplicate uuid", func(bp *BundlePool, b *action.Bundle) { bp.uuids["test"] = b.Hash() }, ErrBundleUUIDExists},
		{"height cap", func(bp *BundlePool, b *action.Bundle) {
			for i := 0; i < defaultMaxBundlesPerHeight; i++ {
				bp.targetHeightToBundles[1] = append(bp.targetHeightToBundles[1], b.Hash())
			}
		}, ErrBundlePoolFull},
		{"byte cap", func(bp *BundlePool, b *action.Bundle) { bp.totalBytes = defaultMaxBundlePoolBytes }, ErrBundlePoolFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp := NewBundlePool(genesis.TestDefault())
			envelope := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(21000).SetGasPrice(big.NewInt(1)).SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)).Build()
			invalid := action.FakeSeal(envelope, identityset.PrivateKey(2).PublicKey())
			require.Error(t, invalid.VerifySignature())
			b := action.NewBundle()
			require.NoError(t, b.Add(invalid))
			b.SetTargetBlockHeight(1)
			tc.setup(bp, b)
			require.ErrorIs(t, bp.AddBundle(context.Background(), nil, "test", b), tc.want)
		})
	}
}

func TestBundlePoolUUIDOwnership(t *testing.T) {
	bp := NewBundlePool(genesis.Default)
	b := newTestBundle(t, 1, 1)
	require.ErrorIs(t, bp.AddBundle(context.Background(), nil, strings.Repeat("x", 65), b), ErrBundleTooLarge)
	require.Zero(t, bp.totalBytes)
	backing := strings.Repeat("x", 4<<20)
	uuid := backing[100:102]
	require.NoError(t, bp.AddBundle(context.Background(), nil, uuid, b))
	m := bp.metas[b.Hash()]
	require.Equal(t, uuid, m.uuid)
	require.False(t, unsafe.StringData(uuid) == unsafe.StringData(m.uuid))
	for key := range bp.uuids {
		require.False(t, unsafe.StringData(uuid) == unsafe.StringData(key))
	}
	require.Equal(t, b.ByteSize()+len(uuid), m.bytes)
	require.Equal(t, m.bytes, bp.totalBytes)
	require.NoError(t, bp.DeleteBundle(uuid))
	require.Zero(t, bp.totalBytes)
	require.NoError(t, bp.AddBundle(context.Background(), nil, strings.Repeat("x", 64), b))
}
