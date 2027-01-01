// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestVerifyBeforeReleaseWithholdsFaultedSignatureAndZeroizesSecrets(t *testing.T) {
	r := require.New(t)

	spec, err := ParseAccountScheme("ML-DSA-65")
	r.NoError(err)
	pub, priv, err := spec.GenerateKeyPair(nil)
	r.NoError(err)

	uk := &unlockedPQKey{
		Spec:      spec,
		PubBytes:  pub,
		PrivBytes: priv,
	}

	msg := crypto.Keccak256([]byte("fault-injection-check"))
	var leakedBuf []byte
	faultySign := func(s AccountSchemeSpec, sk, m, c []byte) ([]byte, error) {
		sig, sErr := s.Sign(sk, m, c)
		if sErr != nil {
			return nil, sErr
		}
		sig[17] ^= 0xff // simulate transient bit-flip fault during signing
		leakedBuf = sig
		return sig, nil
	}

	sig, err := signAndVerify(faultySign, uk.Spec, uk.PrivBytes, uk.PubBytes, msg, []byte(CtxFrameTx))
	r.ErrorIs(err, errSignatureWithheld)
	r.Nil(sig)
	r.NotEmpty(leakedBuf)
	for i, b := range leakedBuf {
		r.Zero(b, "withheld signature buffer must be zeroized at byte %d", i)
	}

	// Verify Close() zeroizes PQ private key bytes.
	uk.Close()
	for i, b := range priv {
		r.Zero(b, "unlockedPQKey.Close() must zeroize PrivBytes at byte %d", i)
	}

	// Verify wipeECDSAPrivateKey zeroizes secp256k1 scalar D.
	ecdsaKey, err := crypto.GenerateKey()
	r.NoError(err)
	dWords := ecdsaKey.D.Bits()
	wipeECDSAPrivateKey(ecdsaKey)
	for i, w := range dWords {
		r.Zero(w, "wipeECDSAPrivateKey must zeroize D word %d", i)
	}
}

func TestResolveRPCURLDefaultsToHTTPS(t *testing.T) {
	r := require.New(t)

	got, err := resolveRPCURL("rpc.example.org:8545")
	r.NoError(err)
	r.Equal("https://rpc.example.org:8545", got)

	gotHTTPS, err := resolveRPCURL("https://babel-api.mainnet.iotex.io")
	r.NoError(err)
	r.Equal("https://babel-api.mainnet.iotex.io", gotHTTPS)

	_, err = resolveRPCURL("ftp://rpc.example.org")
	r.Error(err)
}
