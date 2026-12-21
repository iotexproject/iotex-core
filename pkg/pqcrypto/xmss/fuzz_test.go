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
// signatures to Verify and LeafIndex. Neither may panic; every rejection
// must be one of the documented sentinel errors; and the only accepted
// inputs are the reference signatures themselves (a single accepted
// encoding). The corpus starts from the reference vectors, valid and with
// the index, OID and length at their boundaries.
func FuzzXMSSVerify(f *testing.F) {
	vs := loadVectors(f, vectors16)
	type triple struct{ pk, msg, sig []byte }
	var valid []triple
	for _, v := range vs.sigs {
		valid = append(valid, triple{vs.pk, mustHex(f, v.Msg), mustHex(f, v.Sig)})
	}
	for _, v := range valid {
		f.Add(v.pk, v.msg, v.sig)
		for _, idx := range []uint32{NumLeaves - 1, NumLeaves, 0xffffffff} {
			s := bytes.Clone(v.sig)
			binary.BigEndian.PutUint32(s, idx)
			f.Add(v.pk, v.msg, s)
		}
		k := bytes.Clone(v.pk)
		binary.BigEndian.PutUint32(k, OIDSHAKE256_16_192)
		f.Add(k, v.msg, v.sig)
		f.Add(v.pk[:PublicKeySize-1], v.msg, v.sig)
		f.Add(v.pk, v.msg, v.sig[:SignatureSize-1])
		f.Add(v.pk, v.msg, append(bytes.Clone(v.sig), 0))
	}
	f.Add([]byte{}, []byte{}, []byte{})

	f.Fuzz(func(t *testing.T, pk, msg, sig []byte) {
		err := Verify(pqcrypto.AlgXMSSSHA2_16_192, pk, msg, sig)
		if err == nil {
			for _, v := range valid {
				if bytes.Equal(pk, v.pk) && bytes.Equal(msg, v.msg) && bytes.Equal(sig, v.sig) {
					return
				}
			}
			t.Fatalf("accepted an input that is not a reference signature")
		}
		known := false
		for _, target := range []error{
			pqcrypto.ErrInvalidPublicKey, ErrInvalidOID, pqcrypto.ErrInvalidSignature,
			ErrInvalidLeafIndex, pqcrypto.ErrVerifyFailed,
		} {
			known = known || errors.Is(err, target)
		}
		if !known {
			t.Fatalf("undocumented error: %v", err)
		}
		idx, lerr := LeafIndex(pqcrypto.AlgXMSSSHA2_16_192, sig)
		if lerr == nil && (len(sig) != SignatureSize || idx >= NumLeaves) {
			t.Fatalf("LeafIndex accepted a malformed signature")
		}
	})
}
