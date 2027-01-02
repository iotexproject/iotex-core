// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestSigCacheScalarBoundaries(t *testing.T) {
	r := require.New(t)

	// Zero S is rejected.
	r.False(isLowSecp256k1S(make([]byte, 32)))

	// S = 1 is accepted.
	one := make([]byte, 32)
	one[31] = 1
	r.True(isLowSecp256k1S(one))

	// Exact floor(N/2) is accepted.
	halfN := new(big.Int).Rsh(ethcrypto.S256().Params().N, 1)
	halfNBytes := make([]byte, 32)
	halfN.FillBytes(halfNBytes)
	r.Equal(secp256k1HalfN[:], halfNBytes)
	r.True(isLowSecp256k1S(halfNBytes))

	// floor(N/2) + 1 is rejected (matches secp256k1 VerifySignature high-S rejection).
	overHalf := new(big.Int).Add(halfN, big.NewInt(1))
	overHalfBytes := make([]byte, 32)
	overHalf.FillBytes(overHalfBytes)
	r.False(isLowSecp256k1S(overHalfBytes))

	// Canonical V values.
	for _, v := range []byte{0, 1, 27, 28} {
		r.True(canonicalSecp256k1V(v), "v=%d", v)
	}
	for _, v := range []byte{2, 3, 26, 29, 35, 255} {
		r.False(canonicalSecp256k1V(v), "v=%d", v)
	}
}

func TestSigCacheHighSAndNonCanonicalVNotCached(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	sk := identityset.PrivateKey(0)
	pub := sk.PublicKey().Bytes()
	msgHash := hash.Hash256b([]byte("sigcache-high-s-test"))
	sig, err := sk.Sign(msgHash[:])
	r.NoError(err)
	r.Len(sig, 65)
	r.True(sk.PublicKey().Verify(msgHash[:], sig))

	// Craft high-S malleable signature: s' = N - s, v' = v ^ 1.
	n := ethcrypto.S256().Params().N
	s := new(big.Int).SetBytes(sig[32:64])
	highS := new(big.Int).Sub(n, s)
	highSig := make([]byte, 65)
	copy(highSig[:32], sig[:32])
	highS.FillBytes(highSig[32:64])
	highSig[64] = sig[64] ^ 1

	// RecoverPubkey accepts high-S, while VerifySignature rejects it.
	rec, err := crypto.RecoverPubkey(msgHash[:], highSig)
	r.NoError(err)
	r.Equal(pub, rec.Bytes())
	r.False(sk.PublicKey().Verify(msgHash[:], highSig))

	// Cache MUST refuse to store high-S or non-canonical V.
	putVerifiedSecp256k1Recovery(msgHash[:], pub, highSig)
	r.False(hasVerifiedSecp256k1Recovery(msgHash[:], pub, highSig))

	badVSig := append([]byte(nil), sig...)
	badVSig[64] = 2
	putVerifiedSecp256k1Recovery(msgHash[:], pub, badVSig)
	r.False(hasVerifiedSecp256k1Recovery(msgHash[:], pub, badVSig))

	// Canonical valid signature is cached and lookup matches exact (hash, pub, sig).
	putVerifiedSecp256k1Recovery(msgHash[:], pub, sig)
	r.True(hasVerifiedSecp256k1Recovery(msgHash[:], pub, sig))
	gotPub, ok := lookupRecoveredSecp256k1(msgHash[:], sig)
	r.True(ok)
	r.Equal(pub, gotPub.Bytes())

	// Wrong pubkey, wrong hash, or mutated signature must miss.
	otherPub := identityset.PrivateKey(1).PublicKey().Bytes()
	r.False(hasVerifiedSecp256k1Recovery(msgHash[:], otherPub, sig))
	mutSig := append([]byte(nil), sig...)
	mutSig[0] ^= 0xff
	r.False(hasVerifiedSecp256k1Recovery(msgHash[:], pub, mutSig))
	mutHash := msgHash
	mutHash[31] ^= 0x01
	r.False(hasVerifiedSecp256k1Recovery(mutHash[:], pub, sig))
}

func TestSigCacheFlippedRecoveryIDPreservesVerifyBehavior(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	sk := identityset.PrivateKey(0)
	elp := (&EnvelopeBuilder{}).SetChainID(1).SetNonce(1).SetGasLimit(21000).
		SetGasPrice(big.NewInt(1)).
		SetAction(NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)).Build()
	selp, err := Sign(elp, sk)
	r.NoError(err)

	// Flip recovery ID parity (0 <-> 1): Verify ignores sig[64] parity so
	// VerifySignature must still succeed, cache Verify-only (recovered == false),
	// and must NOT satisfy RecoverPubkey cache lookups.
	flipped := *selp
	flipped.signature = append([]byte(nil), selp.signature...)
	flipped.signature[64] ^= 1
	r.NoError(flipped.VerifySignature())

	h, err := flipped.envelopeHash()
	r.NoError(err)
	r.True(hasVerifiedSecp256k1Sig(h[:], flipped.srcPubkey.Bytes(), flipped.signature))
	r.False(hasVerifiedSecp256k1Recovery(h[:], flipped.srcPubkey.Bytes(), flipped.signature))
	_, ok := lookupRecoveredSecp256k1(h[:], flipped.signature)
	r.False(ok)

	// Invalid native signature must fail without populating cache.
	bad := *selp
	bad.signature = append([]byte(nil), selp.signature...)
	bad.signature[0] ^= 0xff
	r.ErrorIs(bad.VerifySignature(), ErrInvalidSender)
	r.False(hasVerifiedSecp256k1Sig(h[:], bad.srcPubkey.Bytes(), bad.signature))
}

func TestSigCacheVerifyOnlyDoesNotDowngradeRecovered(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	sk := identityset.PrivateKey(0)
	pub := sk.PublicKey().Bytes()
	msgHash := hash.Hash256b([]byte("sigcache-no-downgrade"))
	sig, err := sk.Sign(msgHash[:])
	r.NoError(err)

	putVerifiedSecp256k1Recovery(msgHash[:], pub, sig)
	r.True(hasVerifiedSecp256k1Recovery(msgHash[:], pub, sig))
	putVerifiedSecp256k1Sig(msgHash[:], pub, sig)
	r.True(hasVerifiedSecp256k1Recovery(msgHash[:], pub, sig))
	_, ok := lookupRecoveredSecp256k1(msgHash[:], sig)
	r.True(ok)
}

func TestSigCacheCrossEncodingAndLoadProtoEquivalence(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	const evmID uint32 = 4689
	sk := identityset.PrivateKey(0)
	ecdsaSK, err := ethcrypto.ToECDSA(sk.Bytes())
	r.NoError(err)
	to := common.BytesToAddress(identityset.Address(1).Bytes())
	signer := types.NewEIP155Signer(big.NewInt(int64(evmID)))
	signed, err := types.SignTx(
		types.NewTransaction(1, to, big.NewInt(10), 100000, big.NewInt(1_000_000_000_000), []byte("hello")),
		signer, ecdsaSK,
	)
	r.NoError(err)

	// 1. TX_CONTAINER loadProto binds outer Signature/SenderPubKey via recovery
	// (recording a recovered entry, just like ETHEREUM_EIP155), and VerifySignature hits the cache.
	rawBytes, err := signed.MarshalBinary()
	r.NoError(err)
	_, sig, pub, err := ExtractTypeSigPubkey(signed)
	r.NoError(err)
	ResetSigCaches()

	rawHash := signer.Hash(signed)
	// First verify a Verify-only entry upgrades to recovered via TX_CONTAINER loadProto.
	putVerifiedSecp256k1Sig(rawHash[:], pub.Bytes(), sig)
	r.False(hasVerifiedSecp256k1Recovery(rawHash[:], pub.Bytes(), sig))
	r.True(hasVerifiedSecp256k1Sig(rawHash[:], pub.Bytes(), sig))

	containerPb := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			ChainID: 1,
			Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: rawBytes}},
		},
		SenderPubKey: pub.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	}
	deser := (&Deserializer{}).SetEvmNetworkID(evmID)
	containerSelp, err := deser.ActionToSealedEnvelope(containerPb)
	r.NoError(err)
	r.NoError(containerSelp.VerifySignature())

	r.True(hasVerifiedSecp256k1Recovery(rawHash[:], pub.Bytes(), sig))
	r.True(hasVerifiedSecp256k1Sig(rawHash[:], pub.Bytes(), sig))

	// 2. Unfolded ETHEREUM_EIP155 loadProto reuses the recovered entry,
	// and subsequent VerifySignature and ExtractTypeSigPubkey calls hit the cache.
	elp, err := (&EnvelopeBuilder{}).SetChainID(1).BuildTransfer(signed)
	r.NoError(err)
	eip155Pb := &iotextypes.Action{
		Core:         elp.Proto(),
		SenderPubKey: pub.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_ETHEREUM_EIP155,
	}
	eip155Selp, err := deser.ActionToSealedEnvelope(eip155Pb)
	r.NoError(err)
	r.True(hasVerifiedSecp256k1Recovery(rawHash[:], pub.Bytes(), sig))
	r.True(hasVerifiedSecp256k1Sig(rawHash[:], pub.Bytes(), sig))
	r.NoError(eip155Selp.VerifySignature())
	r.NoError(containerSelp.VerifySignature())

	// 3. Mutating an envelope after loadProto (e.g. SetGas) MUST cause VerifySignature
	// to compute the fresh envelope hash and reject, even while the original hash is cached.
	eip155Selp.SetGas(eip155Selp.Gas() + 1)
	r.ErrorIs(eip155Selp.VerifySignature(), ErrInvalidSender)

	// 4. Wrong sender MUST NOT hit cache.
	wrongSenderPb := &iotextypes.Action{
		Core:         elp.Proto(),
		SenderPubKey: identityset.PrivateKey(2).PublicKey().Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_ETHEREUM_EIP155,
	}
	_, err = deser.ActionToSealedEnvelope(wrongSenderPb)
	r.ErrorIs(err, ErrInvalidSender)
}

func TestSigCacheCachedSigRejectedWithDifferentPubKey(t *testing.T) {
	const evmID uint32 = 4689
	deser := (&Deserializer{}).SetEvmNetworkID(evmID)
	sk := identityset.PrivateKey(0)
	otherPub := identityset.PrivateKey(1).PublicKey()

	t.Run("native", func(t *testing.T) {
		r := require.New(t)
		ResetSigCaches()
		elp := (&EnvelopeBuilder{}).SetChainID(1).SetNonce(7).SetGasLimit(21000).
			SetGasPrice(big.NewInt(1)).
			SetAction(NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)).Build()
		nativeSelp, err := Sign(elp, sk)
		r.NoError(err)
		r.NoError(nativeSelp.VerifySignature())
		nativeHash, err := nativeSelp.envelopeHash()
		r.NoError(err)
		r.True(hasVerifiedSecp256k1Sig(nativeHash[:], sk.PublicKey().Bytes(), nativeSelp.signature))

		wrongNativePb := nativeSelp.Proto()
		wrongNativePb.SenderPubKey = otherPub.Bytes()
		wrongNativeSelp, err := deser.ActionToSealedEnvelope(wrongNativePb)
		r.NoError(err)
		r.ErrorIs(wrongNativeSelp.VerifySignature(), ErrInvalidSender)
		r.False(hasVerifiedSecp256k1Sig(nativeHash[:], otherPub.Bytes(), nativeSelp.signature))
	})

	t.Run("ethereum_and_container", func(t *testing.T) {
		r := require.New(t)
		ecdsaSK, err := ethcrypto.ToECDSA(sk.Bytes())
		r.NoError(err)
		to := common.BytesToAddress(identityset.Address(2).Bytes())
		signer := types.NewEIP155Signer(big.NewInt(int64(evmID)))
		signed, err := types.SignTx(
			types.NewTransaction(2, to, big.NewInt(10), 100000, big.NewInt(1_000_000_000_000), []byte("payload")),
			signer, ecdsaSK,
		)
		r.NoError(err)
		rawBytes, err := signed.MarshalBinary()
		r.NoError(err)
		_, sig, pub, err := ExtractTypeSigPubkey(signed)
		r.NoError(err)
		rawHash := signer.Hash(signed)

		containerPb := &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: 1,
				Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: rawBytes}},
			},
			SenderPubKey: pub.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		}
		wrongContainerPb := &iotextypes.Action{
			Core:         containerPb.Core,
			SenderPubKey: otherPub.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		}

		// Warm recovered entry via TX_CONTAINER loadProto + VerifySignature.
		ResetSigCaches()
		containerSelp, err := deser.ActionToSealedEnvelope(containerPb)
		r.NoError(err)
		r.NoError(containerSelp.VerifySignature())
		r.True(hasVerifiedSecp256k1Sig(rawHash[:], pub.Bytes(), sig))

		_, err = deser.ActionToSealedEnvelope(wrongContainerPb)
		r.ErrorIs(err, ErrInvalidSender)
		r.False(hasVerifiedSecp256k1Sig(rawHash[:], otherPub.Bytes(), sig))

		// Mutating srcPubkey on a loaded TX_CONTAINER must also fail VerifySignature.
		wrongContainerSelp := *containerSelp
		wrongContainerSelp.srcPubkey = otherPub
		wrongContainerSelp.srcAddress = nil
		r.ErrorIs(wrongContainerSelp.VerifySignature(), ErrInvalidSender)
		r.False(hasVerifiedSecp256k1Sig(rawHash[:], otherPub.Bytes(), sig))

		// Warm recovered entry via ETHEREUM_EIP155 loadProto, then check both TX_CONTAINER and
		// ETHEREUM_EIP155 envelopes with a different SenderPubKey.
		ResetSigCaches()
		ethElp, err := (&EnvelopeBuilder{}).SetChainID(1).BuildTransfer(signed)
		r.NoError(err)
		eip155Selp, err := deser.ActionToSealedEnvelope(&iotextypes.Action{
			Core:         ethElp.Proto(),
			SenderPubKey: pub.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_ETHEREUM_EIP155,
		})
		r.NoError(err)
		r.True(hasVerifiedSecp256k1Recovery(rawHash[:], pub.Bytes(), sig))

		r.ErrorIs(wrongContainerSelp.VerifySignature(), ErrInvalidSender)
		wrongEIP155 := *eip155Selp
		wrongEIP155.srcPubkey = otherPub
		wrongEIP155.srcAddress = nil
		r.ErrorIs(wrongEIP155.VerifySignature(), ErrInvalidSender)
		r.False(hasVerifiedSecp256k1Sig(rawHash[:], otherPub.Bytes(), sig))
	})
}

func TestSigCacheTxContainerWrongSenderPubKeyColdCache(t *testing.T) {
	const evmID uint32 = 4689
	deser := (&Deserializer{}).SetEvmNetworkID(evmID)
	sk := identityset.PrivateKey(0)
	ecdsaSK, err := ethcrypto.ToECDSA(sk.Bytes())
	require.NoError(t, err)
	otherPub := identityset.PrivateKey(1).PublicKey()
	to := common.BytesToAddress(identityset.Address(2).Bytes())

	cases := []struct {
		name   string
		signer types.Signer
		tx     *types.Transaction
	}{
		{
			name:   "legacy_eip155",
			signer: types.NewEIP155Signer(big.NewInt(int64(evmID))),
			tx:     types.NewTransaction(1, to, big.NewInt(10), 100000, big.NewInt(1_000_000_000_000), []byte("eip155")),
		},
		{
			name:   "legacy_unprotected",
			signer: types.HomesteadSigner{},
			tx:     types.NewTransaction(2, to, big.NewInt(10), 100000, big.NewInt(1_000_000_000_000), []byte("unprotected")),
		},
		{
			name:   "dynamic_fee",
			signer: types.LatestSignerForChainID(big.NewInt(int64(evmID))),
			tx: types.NewTx(&types.DynamicFeeTx{
				ChainID:   big.NewInt(int64(evmID)),
				Nonce:     3,
				GasTipCap: big.NewInt(1),
				GasFeeCap: big.NewInt(1_000_000_000_000),
				Gas:       100000,
				To:        &to,
				Value:     big.NewInt(10),
				Data:      []byte("eip1559"),
			}),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			signed, signErr := types.SignTx(tc.tx, tc.signer, ecdsaSK)
			r.NoError(signErr)
			rawBytes, marshalErr := signed.MarshalBinary()
			r.NoError(marshalErr)
			_, sig, truePub, extractErr := ExtractTypeSigPubkey(signed)
			r.NoError(extractErr)
			rawHash := tc.signer.Hash(signed)

			// Start from a completely cold cache.
			ResetSigCaches()

			wrongSenderPb := &iotextypes.Action{
				Core: &iotextypes.ActionCore{
					ChainID: 1,
					Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: rawBytes}},
				},
				SenderPubKey: otherPub.Bytes(),
				Signature:    sig,
				Encoding:     iotextypes.Encoding_TX_CONTAINER,
			}
			_, deserErr := deser.ActionToSealedEnvelope(wrongSenderPb)
			r.ErrorIs(deserErr, ErrInvalidSender)

			// Neither the declared wrong key nor the true signer key may be cached.
			r.False(hasVerifiedSecp256k1Sig(rawHash[:], otherPub.Bytes(), sig))
			r.False(hasVerifiedSecp256k1Recovery(rawHash[:], otherPub.Bytes(), sig))
			r.False(hasVerifiedSecp256k1Sig(rawHash[:], truePub.Bytes(), sig))
			r.False(hasVerifiedSecp256k1Recovery(rawHash[:], truePub.Bytes(), sig))
		})
	}
}

func TestSigCacheConcurrentAccess(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	sk := identityset.PrivateKey(0)
	pub := sk.PublicKey().Bytes()
	const n = 64
	hashes := make([][32]byte, n)
	sigs := make([][]byte, n)
	for i := 0; i < n; i++ {
		hashes[i] = hash.Hash256b([]byte{byte(i), byte(i >> 8), 0x42})
		sig, err := sk.Sign(hashes[i][:])
		r.NoError(err)
		sigs[i] = sig
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 500; iter++ {
				i := (id + iter) % n
				putVerifiedSecp256k1Recovery(hashes[i][:], pub, sigs[i])
				putVerifiedSecp256k1Sig(hashes[i][:], pub, sigs[i])
				_ = hasVerifiedSecp256k1Recovery(hashes[i][:], pub, sigs[i])
				_ = hasVerifiedSecp256k1Sig(hashes[i][:], pub, sigs[i])
				_, _ = lookupRecoveredSecp256k1(hashes[i][:], sigs[i])
			}
		}(g)
	}
	wg.Wait()
}

func TestSigCacheConcurrentPutSigNeverDowngradesRecovery(t *testing.T) {
	r := require.New(t)
	ResetSigCaches()

	sk := identityset.PrivateKey(0)
	pub := sk.PublicKey().Bytes()

	for round := 0; round < 64; round++ {
		msgHash := hash.Hash256b(append([]byte("cas-no-downgrade"), byte(round)))
		sig, err := sk.Sign(msgHash[:])
		r.NoError(err)
		ResetSigCaches()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(5)
		go func() {
			defer wg.Done()
			<-start
			putVerifiedSecp256k1Recovery(msgHash[:], pub, sig)
		}()
		for g := 0; g < 4; g++ {
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 64; i++ {
					putVerifiedSecp256k1Sig(msgHash[:], pub, sig)
				}
			}()
		}
		close(start)
		wg.Wait()

		r.True(hasVerifiedSecp256k1Recovery(msgHash[:], pub, sig),
			"concurrent putVerifiedSecp256k1Sig must never downgrade a recovered entry (round %d)", round)
	}
}
