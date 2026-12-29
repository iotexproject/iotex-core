// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package signer

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// TestSignIsHedged checks that Sign uses fresh randomness (IIP-65 §12.3):
// two signatures of one message differ and both verify, while
// SignDeterministic, kept for vectors, repeats.
func TestSignIsHedged(t *testing.T) {
	alg := pqcrypto.AlgSLHDSASHA2192s
	k, err := NewKeyFromSeeds(alg, bytes.Repeat([]byte{7}, SeedSize(alg)))
	require.NoError(t, err)
	defer k.Close()

	ctx, msg := []byte("IoTeX-PQ-Bucket-Call-v1"), []byte("transcript")
	sign := func(f func(context, msg []byte) ([]byte, error)) []byte {
		t.Helper()
		sig, err := f(ctx, msg)
		require.NoError(t, err)
		require.True(t, k.PublicKey().Verify(ctx, msg, sig))
		return sig
	}
	require.False(t, bytes.Equal(sign(k.Sign), sign(k.Sign)), "Sign returned the same signature twice")
	require.True(t, bytes.Equal(sign(k.SignDeterministic), sign(k.SignDeterministic)), "SignDeterministic is not deterministic")
}

func TestParsePublicKeyRejectsWideAlgID(t *testing.T) {
	// 0x10012 would truncate to 0x0012 if cast unchecked.
	_, err := ParsePublicKey(0x10012, make([]byte, 48))
	require.ErrorIs(t, err, pqcrypto.ErrUnsupportedAlg)
}
