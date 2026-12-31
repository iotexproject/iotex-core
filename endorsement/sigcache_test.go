// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package endorsement

import (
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
