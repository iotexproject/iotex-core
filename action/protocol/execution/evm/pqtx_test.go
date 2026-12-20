// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"crypto/rand"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

func TestValidatePQTxAgainstRegistry_SLHDSA_ModesAndLegacyBlocking(t *testing.T) {
	r := require.New(t)
	const (
		chainID       = uint64(4689)
		height        = uint64(100)
		deadlineBlock = uint64(200)
		gasLimit      = uint64(20_000_000)
	)
	machine, db, regABI := setupPQKeyRegistryEVM(t, height)
	relayer := common.HexToAddress("0x000000000000000000000000000000000000BEEF")
	recipient := common.HexToAddress("0x000000000000000000000000000000000000CAFE")

	eoaKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaAddr := crypto.PubkeyToAddress(eoaKey.PublicKey)

	slhPub1, slhPriv1, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)

	newSLHTx := func(pub, priv []byte) *action.PQTx {
		tx := &action.PQTx{
			ChainID:       chainID,
			Nonce:         1,
			GasTipCap:     big.NewInt(1),
			GasFeeCap:     big.NewInt(10),
			GasLimit:      100_000,
			To:            &recipient,
			Value:         big.NewInt(100),
			PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
			PQPublicKey:   pub,
		}
		r.NoError(tx.SignPQ(priv, nil))
		return tx
	}

	// 1. UNREGISTERED: legacy allowed, Type 0x05 rejected.
	r.NoError(ValidateLegacyTxAllowedForAccount(db, eoaAddr))
	_, err = ValidatePQTxAgainstRegistry(db, newSLHTx(slhPub1, slhPriv1), chainID)
	r.ErrorIs(err, action.ErrInvalidSender)

	// 2. Enroll in TRANSITIONAL_HYBRID (enablePQOnly = false).
	bHash1 := PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub1, 0, nil)
	regDigest := PQRegisterDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash1, false, false, 0, deadlineBlock)
	regPQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, regDigest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)
	regECDSASig := signECDSADigest(t, eoaKey, regDigest)
	regCall, err := regABI.Pack(
		"registerDualSignature",
		eoaAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub1, false, deadlineBlock, regPQSig, regECDSASig,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, regCall, gasLimit, new(uint256.Int))
	r.NoError(err)

	// TRANSITIONAL_HYBRID: legacy still allowed in Stage 1; Type 0x05 requires BOTH PQ + ECDSA.
	r.NoError(ValidateLegacyTxAllowedForAccount(db, eoaAddr))
	txNoECDSA := newSLHTx(slhPub1, slhPriv1)
	_, err = ValidatePQTxAgainstRegistry(db, txNoECDSA, chainID)
	r.Error(err)

	txWithECDSA := newSLHTx(slhPub1, slhPriv1)
	r.NoError(txWithECDSA.SignLegacyECDSA(eoaKey))
	gotSender, err := ValidatePQTxAgainstRegistry(db, txWithECDSA, chainID)
	r.NoError(err)
	r.Equal(eoaAddr, gotSender)

	// 3. Activate PQ_ONLY: legacy ECDSA now REJECTED; Type 0x05 MUST omit legacy fields.
	actCall, err := regABI.Pack("activatePQOnly")
	r.NoError(err)
	_, _, err = machine.Call(eoaAddr, PQKeyRegistryAddr, actCall, gasLimit, new(uint256.Int))
	r.NoError(err)
	r.NoError(applyPQKeyRegistryPostEffects(db))

	r.ErrorIs(ValidateLegacyTxAllowedForAccount(db, eoaAddr), action.ErrPQOnlyLegacyRejected)
	_, err = ValidatePQTxAgainstRegistry(db, txWithECDSA, chainID)
	r.ErrorIs(err, action.ErrInvalidPQTx)

	gotSender, err = ValidatePQTxAgainstRegistry(db, txNoECDSA, chainID)
	r.NoError(err)
	r.Equal(eoaAddr, gotSender)

	// 4. Rotate to SLH-DSA key #2: key #1 immediately rejected, key #2 accepted.
	slhPub2, slhPriv2, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	bHash2 := PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub2, 0, nil)
	rotDigest := PQRotateDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash1, bHash2, false, 2, deadlineBlock)
	curSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, rotDigest.Bytes(), []byte(PQDomainRotate))
	r.NoError(err)
	newPoP, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv2, rotDigest.Bytes(), []byte(PQDomainRotate))
	r.NoError(err)
	rotCall, err := regABI.Pack(
		"rotateKey",
		eoaAddr, deadlineBlock, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub2, curSig, newPoP,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, rotCall, gasLimit, new(uint256.Int))
	r.NoError(err)

	_, err = ValidatePQTxAgainstRegistry(db, txNoECDSA, chainID)
	r.ErrorIs(err, action.ErrInvalidSender)

	gotSender, err = ValidatePQTxAgainstRegistry(db, newSLHTx(slhPub2, slhPriv2), chainID)
	r.NoError(err)
	r.Equal(eoaAddr, gotSender)
}
