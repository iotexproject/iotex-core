// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// Known-answer tests against the RFC 8391 authors' reference implementation
// (testdata/README.md). Signing is deterministic in (seed, leaf, message),
// so public keys and signatures must match byte for byte, and Verify must
// accept and reject exactly what the reference does.

const (
	vectors16 = "testdata/vectors-sha2_16_192.jsonl"
	vectors4  = "testdata/vectors-sha2_4_192.jsonl"
)

// checkNegatives applies every recorded mutation of a reference signature
// and checks that verify rejects it exactly when the reference does.
func checkNegatives(t *testing.T, p *params, pk []byte, v vectorSig) {
	msg := mustHex(t, v.Msg)
	sig := mustHex(t, v.Sig)
	for _, ng := range v.Neg {
		var err error
		switch ng.Kind {
		case "sig":
			s := bytes.Clone(sig)
			s[ng.Off] ^= ng.Xor
			err = p.verify(pk, msg, s)
		case "msg_append":
			err = p.verify(pk, append(bytes.Clone(msg), 0), sig)
		case "msg_flip0":
			m := bytes.Clone(msg)
			m[0] ^= 1
			err = p.verify(pk, m, sig)
		case "pk":
			k := bytes.Clone(pk)
			k[ng.Off] ^= ng.Xor
			err = p.verify(k, msg, sig)
		default:
			t.Fatalf("unknown mutation %q", ng.Kind)
		}
		require.NotZero(t, ng.Ref, "reference accepted mutation %+v", ng)
		require.Error(t, err, "mutation %+v at leaf %d", ng, v.Idx)
	}
}

// TestVectorsVerify checks every XMSS-SHA2_16_192 reference signature and
// its mutations through the public Verify. It needs no private key, so it
// always runs.
func TestVectorsVerify(t *testing.T) {
	vs := loadVectors(t, vectors16)
	require.Equal(t, OIDSHA2_16_192, vs.OID)
	require.Equal(t, Height, vs.Height)
	require.Len(t, vs.pk, PublicKeySize)
	require.Equal(t, OIDSHA2_16_192, binary.BigEndian.Uint32(vs.pk))

	var leaves []uint32
	for _, v := range vs.sigs {
		sig := mustHex(t, v.Sig)
		require.Len(t, sig, SignatureSize)
		require.Zero(t, v.OK)
		require.NoError(t, Verify(pqcrypto.AlgXMSSSHA2_16_192, vs.pk, mustHex(t, v.Msg), sig), "leaf %d", v.Idx)
		idx, err := LeafIndex(pqcrypto.AlgXMSSSHA2_16_192, sig)
		require.NoError(t, err)
		require.Equal(t, v.Idx, idx)
		checkNegatives(t, sha2_16_192, vs.pk, v)
		leaves = append(leaves, v.Idx)
	}
	// First, middle, standby-threshold and last leaves are all covered.
	for _, want := range []uint32{0, 1, 32767, 32768, StandbyThreshold, NumLeaves - 2, NumLeaves - 1} {
		require.Contains(t, leaves, want)
	}
}

// TestVectorsSmallTree reproduces the whole h = 4 reference key: public key
// and all 16 signatures, signed through the public Sign path in leaf order,
// then checks the mutations and that the 17th signature fails closed.
func TestVectorsSmallTree(t *testing.T) {
	vs := loadVectors(t, vectors4)
	require.Equal(t, 4, vs.Height)
	require.Len(t, vs.sigs, 16)
	p := testParams(4, 12)
	k := newTestKey(t, p, vs.seed, &Options{Parallelism: 3})
	require.Equal(t, vs.pk, k.PublicKey())
	for i, v := range vs.sigs {
		require.Equal(t, uint32(i), v.Idx)
		msg := mustHex(t, v.Msg)
		sig, err := k.Sign(msg)
		require.NoError(t, err)
		require.Equal(t, v.Sig, fmt.Sprintf("%x", sig), "leaf %d", i)
		require.NoError(t, p.verify(vs.pk, msg, sig))
		checkNegatives(t, p, vs.pk, v)
	}
	_, err := k.Sign(nil)
	require.ErrorIs(t, err, ErrLeavesExhausted)
}

// TestVectorsFullTree builds the full h = 16 reference key and reproduces
// its public key and the reference signatures at the first, middle,
// threshold and last leaves. It also checks that the last leaf 65,535
// signs and verifies, and that the next Sign fails closed.
func TestVectorsFullTree(t *testing.T) {
	skipFullTree(t)
	vs := loadVectors(t, vectors16)
	k := full16(t)
	require.Equal(t, vs.pk, k.PublicKey())
	defer k.next.Store(0)
	for _, v := range vs.sigs {
		k.next.Store(uint64(v.Idx))
		msg := mustHex(t, v.Msg)
		sig, err := k.Sign(msg)
		require.NoError(t, err)
		require.Equal(t, v.Sig, fmt.Sprintf("%x", sig), "leaf %d", v.Idx)
	}

	// The last leaf, then fail closed.
	k.next.Store(NumLeaves - 1)
	require.False(t, k.Exhausted())
	msg := []byte("last leaf")
	sig, err := k.Sign(msg)
	require.NoError(t, err)
	idx, err := LeafIndex(pqcrypto.AlgXMSSSHA2_16_192, sig)
	require.NoError(t, err)
	require.EqualValues(t, NumLeaves-1, idx)
	require.NoError(t, Verify(pqcrypto.AlgXMSSSHA2_16_192, k.PublicKey(), msg, sig))
	require.True(t, k.Exhausted())
	for range 3 {
		sig, err = k.Sign(msg)
		require.ErrorIs(t, err, ErrLeavesExhausted)
		require.Nil(t, sig)
	}
	require.EqualValues(t, NumLeaves, k.next.Load(), "counter must stop at NumLeaves")
}
