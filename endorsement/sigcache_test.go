// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package endorsement

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestVerifyEndorsementSigCache(t *testing.T) {
	r := require.New(t)
	resetEndorsementSigCache()

	sk := identityset.PrivateKey(0)
	ts := time.Unix(1700000000, 123456)
	ens, err := Endorse(testDocument{}, ts, sk)
	r.NoError(err)
	r.Len(ens, 1)

	// First verification populates cache; second hits cache.
	r.True(VerifyEndorsement(testDocument{}, ens[0]))
	h, err := hashDocWithTime(testDocument{}, ts)
	r.NoError(err)
	r.True(hasVerifiedEndorsementSig(h, sk.PublicKey().Bytes(), ens[0].Signature()))
	r.True(VerifyEndorsement(testDocument{}, ens[0]))

	// Mutated timestamp, endorser, or signature must fail verification and miss cache.
	badTS := NewEndorsement(ts.Add(time.Nanosecond), sk.PublicKey(), ens[0].Signature())
	r.False(VerifyEndorsement(testDocument{}, badTS))

	badKey := NewEndorsement(ts, identityset.PrivateKey(1).PublicKey(), ens[0].Signature())
	r.False(VerifyEndorsement(testDocument{}, badKey))

	badSigBytes := ens[0].Signature()
	badSigBytes[0] ^= 0xff
	badSig := NewEndorsement(ts, sk.PublicKey(), badSigBytes)
	r.False(VerifyEndorsement(testDocument{}, badSig))
}

func TestVerifyEndorsementSigCacheSameDocMultipleSigners(t *testing.T) {
	r := require.New(t)
	resetEndorsementSigCache()

	// All 24 delegates endorsing the exact same (doc, ts) share the same msgHash;
	// every delegate's endorsement must remain cached instead of overwriting one slot.
	const numDelegates = 24
	ts := time.Unix(1700000100, 0)
	h, err := hashDocWithTime(testDocument{}, ts)
	r.NoError(err)

	ens := make([]*Endorsement, numDelegates)
	for i := 0; i < numDelegates; i++ {
		e, err := Endorse(testDocument{}, ts, identityset.PrivateKey(i))
		r.NoError(err)
		ens[i] = e[0]
		r.True(VerifyEndorsement(testDocument{}, ens[i]))
	}

	hits := 0
	for i, en := range ens {
		if hasVerifiedEndorsementSig(h, identityset.PrivateKey(i).PublicKey().Bytes(), en.Signature()) {
			hits++
		}
	}
	r.Equal(numDelegates, hits)
}

func TestVerifyEndorsementSigCacheConcurrent(t *testing.T) {
	r := require.New(t)
	resetEndorsementSigCache()

	const n = 32
	ens := make([]*Endorsement, n)
	for i := 0; i < n; i++ {
		sk := identityset.PrivateKey(i % 10)
		e, err := Endorse(testDocument{}, time.Unix(1700000000+int64(i), 0), sk)
		r.NoError(err)
		ens[i] = e[0]
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 500; iter++ {
				r.True(VerifyEndorsement(testDocument{}, ens[(id+iter)%n]))
			}
		}(g)
	}
	wg.Wait()
}

func TestCacheSlotCollisionDoesNotFalseHit(t *testing.T) {
	r := require.New(t)
	resetEndorsementSigCache()

	sk0 := identityset.PrivateKey(0)
	sk1 := identityset.PrivateKey(1)
	pub0 := sk0.PublicKey().Bytes()
	pub1 := sk1.PublicKey().Bytes()
	ts := time.Unix(1700000000, 123456)

	ens, err := Endorse(testDocument{}, ts, sk0)
	r.NoError(err)
	r.Len(ens, 1)
	sig0 := ens[0].Signature()
	h, err := hashDocWithTime(testDocument{}, ts)
	r.NoError(err)

	r.True(VerifyEndorsement(testDocument{}, ens[0]))
	slot := endorsementSigSlot(h, pub0, sig0)
	r.True(hasVerifiedEndorsementSig(h, pub0, sig0))

	// Same msgHash and pubKey, different signature byte outside the slot index bits.
	badSigSameSlot := append([]byte(nil), sig0...)
	badSigSameSlot[8] ^= 0xff
	r.Equal(slot, endorsementSigSlot(h, pub0, badSigSameSlot))
	r.False(hasVerifiedEndorsementSig(h, pub0, badSigSameSlot))
	r.False(VerifyEndorsement(testDocument{}, NewEndorsement(ts, sk0.PublicKey(), badSigSameSlot)))

	// Same msgHash, different signer key, signature adjusted to land in the same slot.
	forgedSigSameSlot := append([]byte(nil), sig0...)
	for i := 0; i < 8; i++ {
		forgedSigSameSlot[i] ^= pub0[1+i] ^ pub1[1+i]
	}
	r.Equal(slot, endorsementSigSlot(h, pub1, forgedSigSameSlot))
	r.False(hasVerifiedEndorsementSig(h, pub1, forgedSigSameSlot))
	r.False(VerifyEndorsement(testDocument{}, NewEndorsement(ts, sk1.PublicKey(), forgedSigSameSlot)))

	// Same msgHash and signature, different pubKey bytes outside the slot index bits.
	badPubSameSlot := append([]byte(nil), pub0...)
	badPubSameSlot[10] ^= 0xff
	r.Equal(slot, endorsementSigSlot(h, badPubSameSlot, sig0))
	r.False(hasVerifiedEndorsementSig(h, badPubSameSlot, sig0))

	// Different message hash (different timestamp), same pubKey and signature, same slot.
	var (
		ts2   time.Time
		h2    []byte
		found bool
	)
	for i := 1; i <= 100000; i++ {
		candTS := ts.Add(time.Duration(i) * time.Nanosecond)
		candH, err := hashDocWithTime(testDocument{}, candTS)
		r.NoError(err)
		if !bytes.Equal(candH, h) && endorsementSigSlot(candH, pub0, sig0) == slot {
			ts2 = candTS
			h2 = candH
			found = true
			break
		}
	}
	r.True(found, "failed to find colliding message hash for same cache slot")
	r.Equal(slot, endorsementSigSlot(h2, pub0, sig0))
	r.False(hasVerifiedEndorsementSig(h2, pub0, sig0))
	r.False(VerifyEndorsement(testDocument{}, NewEndorsement(ts2, sk0.PublicKey(), sig0)))

	// Failed colliding checks must not evict the cached valid entry.
	r.True(hasVerifiedEndorsementSig(h, pub0, sig0))
}

func TestCacheInvalidSignatureNotCached(t *testing.T) {
	r := require.New(t)
	resetEndorsementSigCache()

	sk := identityset.PrivateKey(0)
	pub := sk.PublicKey().Bytes()
	ts := time.Unix(1700000200, 0)
	ens, err := Endorse(testDocument{}, ts, sk)
	r.NoError(err)
	r.Len(ens, 1)
	h, err := hashDocWithTime(testDocument{}, ts)
	r.NoError(err)

	// Invalid signature checked twice against an empty slot must fail both times
	// and never populate the cache.
	badSigBytes := ens[0].Signature()
	badSigBytes[0] ^= 0xff
	badEn := NewEndorsement(ts, sk.PublicKey(), badSigBytes)
	badSlot := endorsementSigSlot(h, pub, badSigBytes)

	r.False(VerifyEndorsement(testDocument{}, badEn))
	r.False(hasVerifiedEndorsementSig(h, pub, badSigBytes))
	r.Nil(endorsementSigCache[badSlot].Load())
	r.False(VerifyEndorsement(testDocument{}, badEn))
	r.False(hasVerifiedEndorsementSig(h, pub, badSigBytes))
	r.Nil(endorsementSigCache[badSlot].Load())

	// Invalid signature colliding with a cached valid entry checked twice must
	// fail both times and leave the valid entry intact.
	r.True(VerifyEndorsement(testDocument{}, ens[0]))
	collidingBadSig := ens[0].Signature()
	collidingBadSig[8] ^= 0xff
	collidingBadEn := NewEndorsement(ts, sk.PublicKey(), collidingBadSig)
	r.Equal(endorsementSigSlot(h, pub, ens[0].Signature()), endorsementSigSlot(h, pub, collidingBadSig))

	r.False(VerifyEndorsement(testDocument{}, collidingBadEn))
	r.False(VerifyEndorsement(testDocument{}, collidingBadEn))
	r.True(hasVerifiedEndorsementSig(h, pub, ens[0].Signature()))
}
