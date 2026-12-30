// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// FuzzXMSSVerify feeds attacker-shaped public keys, messages and
// signatures to Verify and LeafIndex. Neither may panic, and for every
// input the result must be exactly the one predicted from the input's
// structure alone (lengths, OID, leaf index), checked in Verify's
// documented order:
//
//   - a malformed input gets the matching sentinel error;
//   - a well-formed input is either accepted or gets ErrVerifyFailed;
//   - LeafIndex agrees with the same checks and returns the encoded index;
//   - a registered reference vector (public key, message, signature) is
//     accepted;
//   - a signature that differs from a registered vector's signature but
//     keeps its public key, message and leaf index is rejected. Signing is
//     deterministic in (key, leaf, message), so the key holder cannot make
//     any other signature for that triple; one that verified would be a
//     forgery or a second encoding. Other inputs under the reference key
//     (for example the same message at another leaf) are not judged: they
//     could be valid signatures that simply are not in the vectors.
//
// The corpus starts from the reference vectors, valid and with the index,
// OID, length and signature bytes changed at their boundaries.
func FuzzXMSSVerify(f *testing.F) {
	vs := loadVectors(f, vectors16)
	// Reference message -> its registered signatures (leaves 0 and 60,000
	// both sign the empty message).
	refSigs := make(map[string][][]byte)
	for _, v := range vs.sigs {
		msg, sig := mustHex(f, v.Msg), mustHex(f, v.Sig)
		refSigs[string(msg)] = append(refSigs[string(msg)], sig)

		f.Add(vs.pk, msg, sig)
		for _, idx := range []uint32{v.Idx ^ 1, NumLeaves - 1, NumLeaves, NumLeaves | v.Idx, 0xffffffff} {
			s := bytes.Clone(sig)
			binary.BigEndian.PutUint32(s, idx)
			f.Add(vs.pk, msg, s)
		}
		for _, off := range []int{4, 4 + n, 4 + n + wotsLen*n, SignatureSize - 1} {
			s := bytes.Clone(sig)
			s[off] ^= 0x80
			f.Add(vs.pk, msg, s)
		}
		k := bytes.Clone(vs.pk)
		binary.BigEndian.PutUint32(k, OIDSHAKE256_16_192)
		f.Add(k, msg, sig)
		f.Add(vs.pk[:PublicKeySize-1], msg, sig)
		f.Add(vs.pk, msg, sig[:SignatureSize-1])
		f.Add(vs.pk, msg, append(bytes.Clone(sig), 0))
		f.Add(vs.pk, append(bytes.Clone(msg), 0), sig)
	}
	f.Add([]byte{}, []byte{}, []byte{})

	f.Fuzz(func(t *testing.T, pk, msg, sig []byte) {
		err := Verify(pqcrypto.AlgXMSSSHA2_16_192, pk, msg, sig)

		// Structural prediction, independent of the implementation.
		var want error
		sigOK := len(sig) == SignatureSize
		var idx uint32
		if sigOK {
			idx = binary.BigEndian.Uint32(sig)
		}
		switch {
		case len(pk) != PublicKeySize:
			want = pqcrypto.ErrInvalidPublicKey
		case binary.BigEndian.Uint32(pk) != OIDSHA2_16_192:
			want = ErrInvalidOID
		case !sigOK:
			want = pqcrypto.ErrInvalidSignature
		case idx >= NumLeaves:
			want = ErrInvalidLeafIndex
		}
		switch {
		case want != nil:
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		case err != nil && !errors.Is(err, pqcrypto.ErrVerifyFailed):
			t.Fatalf("well-formed input: got %v, want nil or ErrVerifyFailed", err)
		}
		if err2 := Verify(pqcrypto.AlgXMSSSHA2_16_192, pk, msg, sig); (err == nil) != (err2 == nil) {
			t.Fatalf("Verify is not deterministic")
		}

		// Registered vectors and their same-(key, message, leaf) variants.
		if refs, ok := refSigs[string(msg)]; ok && bytes.Equal(pk, vs.pk) && sigOK {
			for _, r := range refs {
				switch {
				case bytes.Equal(sig, r):
					if err != nil {
						t.Fatalf("registered vector rejected: %v", err)
					}
				case binary.BigEndian.Uint32(r) == idx:
					if err == nil {
						t.Fatalf("accepted a second signature for a registered (key, message, leaf)")
					}
				}
			}
		}

		// LeafIndex applies the signature checks alone.
		gotIdx, lerr := LeafIndex(pqcrypto.AlgXMSSSHA2_16_192, sig)
		switch {
		case !sigOK:
			if !errors.Is(lerr, pqcrypto.ErrInvalidSignature) {
				t.Fatalf("LeafIndex: got %v, want ErrInvalidSignature", lerr)
			}
		case idx >= NumLeaves:
			if !errors.Is(lerr, ErrInvalidLeafIndex) {
				t.Fatalf("LeafIndex: got %v, want ErrInvalidLeafIndex", lerr)
			}
		case lerr != nil || gotIdx != idx:
			t.Fatalf("LeafIndex: got (%d, %v), want (%d, nil)", gotIdx, lerr, idx)
		}
	})
}
