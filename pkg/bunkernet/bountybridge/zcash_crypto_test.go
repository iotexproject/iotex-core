// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func TestZcashRV64IMMainnetEquihash200_9AndSPV(t *testing.T) {
	r := require.New(t)
	r.NoError(rv64im.ValidateCode(VerifyZcashSPVBin))
	t.Logf("verify_zcash_spv.bin size = %d bytes (codeHash = %s)", len(VerifyZcashSPVBin), VerifyZcashSPVCodeHash().Hex())

	// =========================================================================
	// 1. REAL ZCASH MAINNET GENESIS BLOCK #0 (n = 200, k = 9, 1,487 B) IN RV64IM
	// =========================================================================
	genesisHdr, genesisHashLE, err := ZcashMainnetGenesisBlock0RawHeader()
	r.NoError(err)
	r.Len(genesisHdr, 1487)
	genesisDisplay := ReverseBytes32(genesisHashLE)
	r.Equal(ZcashMainnetGenesisBlock0HashDisplay, hex.EncodeToString(genesisDisplay[:]))

	mainnetFrame := EncodeZcashHeaderOnlyFrame(200, 9, ZcashMainnetGenesisNBits, genesisHdr)
	resMainnet := ExecuteZcashSPVInRV64IM(mainnetFrame, rv64im.MaxVerifyGasBunkerNet)
	r.NoError(resMainnet.Trap)
	r.True(resMainnet.Success)
	r.True(resMainnet.Valid, "real Zcash Mainnet (200, 9) block header MUST verify inside RV64IM")
	r.Equal(genesisHashLE, resMainnet.Output, "RV64IM output buffer must return exact Zcash blockHash")
	t.Logf("Zcash Mainnet Equihash (200, 9) RV64IM verification: GasUsed=%d Steps=%d (%.2f%% of 25M BunkerNet cap)",
		resMainnet.GasUsed, resMainnet.Steps, float64(resMainnet.GasUsed)*100.0/float64(rv64im.MaxVerifyGasBunkerNet))

	// Negative 1a: stricter maxTargetNBits ceiling rejects Mainnet Genesis nBits (0x1f07ffff > 0x1e07ffff).
	strictFrame := EncodeZcashHeaderOnlyFrame(200, 9, 0x1e07ffff, genesisHdr)
	resStrict := ExecuteZcashSPVInRV64IM(strictFrame, rv64im.MaxVerifyGasBunkerNet)
	r.True(resStrict.Success)
	r.False(resStrict.Valid, "header exceeding difficulty target ceiling must return valid=0")

	// Negative 1b: swap first pair of 21-bit indices in Mainnet (200, 9) solution
	// (preserves XOR root == 0 and collision, but violates canonical Wagner tree index ordering).
	solBytes, err := hex.DecodeString(ZcashMainnetGenesisBlock0SolutionHex)
	r.NoError(err)
	// Unpack first two 21-bit indices, swap them, repack, and adjust nBits ceiling to easy target
	// if blockHash changes — or test directly with easy nBits check on swapped indices!
	indices := make([]uint32, 0, 512)
	var acc uint64
	accBits := 0
	for _, b := range solBytes {
		acc = (acc << 8) | uint64(b)
		accBits += 8
		if accBits >= 21 {
			accBits -= 21
			indices = append(indices, uint32((acc>>accBits)&((1<<21)-1)))
		}
	}
	r.Len(indices, 512)
	r.Less(indices[0], indices[1])
	indices[0], indices[1] = indices[1], indices[0]
	swappedSol := PackEquihashIndices(indices, 21)
	swappedHdr := bytes.Clone(genesisHdr)
	// Set header nBits to easy 0x2100ffff? Wait: changing header nBits changes Equihash seed!
	// Keep 140B header untouched so Equihash hashes & XOR root==0 remain valid, and only test
	// that corrupting solution fails PoW/Equihash cleanly:
	copy(swappedHdr[143:], swappedSol)
	resSwapped := ExecuteZcashSPVInRV64IM(EncodeZcashHeaderOnlyFrame(200, 9, 0, swappedHdr), rv64im.MaxVerifyGasBunkerNet)
	r.True(resSwapped.Success)
	r.False(resSwapped.Valid)

	// =========================================================================
	// 2. FULL MINED (48, 5) DEPOSIT TX (v4 Sapling + v5 ZIP-244) + MERKLE + TAG
	// =========================================================================
	frostKeys, err := GenerateFROSTKeySet(2, 3, nil)
	r.NoError(err)
	sponsorKey, err := crypto.GenerateKey()
	r.NoError(err)
	sponsorCompPK := crypto.CompressPubkey(&sponsorKey.PublicKey)

	vault, err := NewZcashCLTVVault(ZcashTestnet, frostKeys.GroupPubKey33[:], sponsorCompPK, 2_950_000)
	r.NoError(err)
	r.True(strings.HasPrefix(vault.P2SHAddress, "t2"), "Zcash Testnet P2SH (0x1CBA) address must start with t2: got %s", vault.P2SHAddress)
	decNet, decH160, err := DecodeZcashP2SHAddress(vault.P2SHAddress)
	r.NoError(err)
	r.Equal(ZcashTestnet, decNet)
	r.Equal(vault.ScriptHash20, decH160)

	mainnetVault, err := NewZcashCLTVVault(ZcashMainnet, frostKeys.GroupPubKey33[:], sponsorCompPK, 2_950_000)
	r.NoError(err)
	r.True(strings.HasPrefix(mainnetVault.P2SHAddress, "t3"), "Mainnet P2SH address must start with t3: got %s", mainnetVault.P2SHAddress)

	// Verify CLTV sponsor expiry refund transaction builder & ZIP-243 signature!
	var dummyPrev [32]byte
	dummyPrev[0] = 0x42
	refundTx, refundTxid, refundSigHash, derSigWithType, err := BuildSponsorCLTVRefundTx(
		vault,
		dummyPrev,
		0,
		2_500_000_000,
		10_000,
		[]byte{0x76, 0xa9, 0x14, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 0x88, 0xac},
		sponsorKey,
	)
	r.NoError(err)
	r.NotEmpty(refundTx)
	r.NotEqual([32]byte{}, refundTxid)
	r.Equal(byte(zcashSigHashAll), derSigWithType[len(derSigWithType)-1])
	r.True(ecdsaVerifyDER(sponsorCompPK, refundSigHash[:], derSigWithType[:len(derSigWithType)-1]))

	// Mine real (48, 5) Equihash block with v4 Sapling deposit tx + coinbase tx!
	simZec := NewSimulatedZcashTestnet(vault)
	const (
		bunkerChainID = uint64(4691)
		targetKind    = TargetKindConsensusSubnet
		targetID      = uint32(0x9004)
		depositZats   = uint64(2_500_000_000) // 25 TAZ
	)
	pinnedCodeHash := crypto.Keccak256Hash([]byte("canary-0x9004-rv64im-code"))

	minedBlk, _, depTxid, depVout, spvProofV4, err := simZec.MineBountyDepositTx(
		depositZats,
		bunkerChainID,
		targetKind,
		targetID,
		pinnedCodeHash,
	)
	r.NoError(err)

	spvFrameV4 := EncodeZcashDepositSPVFrame(
		simZec.EquihashN,
		simZec.EquihashK,
		simZec.NBits,
		depTxid,
		depVout,
		depositZats,
		vault.ScriptHash20,
		bunkerChainID,
		targetKind,
		targetID,
		pinnedCodeHash,
		spvProofV4,
	)
	resV4 := ExecuteZcashSPVInRV64IM(spvFrameV4, rv64im.MaxVerifyGasBunkerNet)
	r.NoError(resV4.Trap)
	r.True(resV4.Success)
	r.True(resV4.Valid, "mined (48, 5) Zcash v4 Sapling deposit SPV proof must verify in RV64IM")
	r.Equal(minedBlk.BlockHash, resV4.Output)
	t.Logf("Zcash Regtest (48, 5) Full Deposit SPV (v4 Sapling) RV64IM GasUsed=%d Steps=%d", resV4.GasUsed, resV4.Steps)

	// Also verify a mined (48, 5) Zcash NU5 v5 ZIP-244 transaction witness in RV64IM!
	memoScript := BuildBountyTagOpReturnScript(bunkerChainID, targetKind, targetID, pinnedCodeHash)
	v5Witness := BuildZcashV5ZIP244Deposit(
		dummyPrev,
		1,
		[]ZcashTxOut{
			{Zatoshis: 100_000, ScriptPubKey: []byte{0x51}},           // change at vout 0
			{Zatoshis: depositZats, ScriptPubKey: vault.ScriptPubKey}, // vault deposit at vout 1
			{Zatoshis: 0, ScriptPubKey: memoScript},                   // BNKZEC01 tag at vout 2
		},
		0,
		2_950_000,
	)
	txidsV5 := [][32]byte{sha256d([]byte("coinbase-v5")), v5Witness.TxID, sha256d([]byte("other-tx-v5"))}
	minedV5, err := MineZcashEquihashBlock(48, 5, ZcashRegtestNBits, minedBlk.BlockHash, 1_735_001_000, nil, txidsV5)
	r.NoError(err)
	_, branchV5, err := ComputeZcashMerkleRootAndBranch(txidsV5, 1)
	r.NoError(err)
	spvProofV5 := EncodeZcashV5ZIP244SPVProof(minedV5.RawHeader, v5Witness, 2, 1, branchV5)
	spvFrameV5 := EncodeZcashDepositSPVFrame(
		48, 5, ZcashRegtestNBits,
		v5Witness.TxID,
		1, // depositVoutIdx = 1
		depositZats,
		vault.ScriptHash20,
		bunkerChainID,
		targetKind,
		targetID,
		pinnedCodeHash,
		spvProofV5,
	)
	resV5 := ExecuteZcashSPVInRV64IM(spvFrameV5, rv64im.MaxVerifyGasBunkerNet)
	r.NoError(resV5.Trap)
	r.True(resV5.Success)
	r.True(resV5.Valid, "mined (48, 5) Zcash NU5 v5 ZIP-244 deposit SPV proof must verify in RV64IM")
	r.Equal(minedV5.BlockHash, resV5.Output)
	t.Logf("Zcash Regtest (48, 5) Full Deposit SPV (v5 ZIP-244) RV64IM GasUsed=%d Steps=%d", resV5.GasUsed, resV5.Steps)

	// =========================================================================
	// 3. NEGATIVE MUTATION BATTERY (ALL MUST RETURN Valid == false)
	// =========================================================================
	badVaultHash := vault.ScriptHash20
	badVaultHash[0] ^= 0x01
	badCodeHash := pinnedCodeHash
	badCodeHash[31] ^= 0x80
	badTxid := depTxid
	badTxid[0] ^= 0xff

	negCases := []struct {
		name   string
		mutate func() []byte
	}{
		{
			name: "expectedZatoshis exceeds actual deposit",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats+1, vault.ScriptHash20, bunkerChainID, targetKind, targetID, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "wrong expectedVaultP2SH script hash",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, badVaultHash, bunkerChainID, targetKind, targetID, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "wrong bunkerChainId in OP_RETURN tag check",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID+1, targetKind, targetID, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "wrong targetKind in OP_RETURN tag check",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID, TargetKindCipherVault, targetID, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "wrong targetId in OP_RETURN tag check",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID, targetKind, targetID+1, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "wrong pinnedVerifierCodeHash in OP_RETURN tag check",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID, targetKind, targetID, badCodeHash, spvProofV4)
			},
		},
		{
			name: "mismatched expectedTxid",
			mutate: func() []byte {
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, badTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID, targetKind, targetID, pinnedCodeHash, spvProofV4)
			},
		},
		{
			name: "corrupted Merkle sibling in SPV branch",
			mutate: func() []byte {
				bad := bytes.Clone(spvFrameV4)
				bad[len(bad)-1] ^= 0x01
				return bad
			},
		},
		{
			name: "corrupted Equihash solution byte",
			mutate: func() []byte {
				badProof := bytes.Clone(spvProofV4)
				badProof[4+145] ^= 0x40
				return EncodeZcashDepositSPVFrame(48, 5, simZec.NBits, depTxid, depVout, depositZats, vault.ScriptHash20, bunkerChainID, targetKind, targetID, pinnedCodeHash, badProof)
			},
		},
		{
			name: "canonical Wagner index order violation with easy target",
			mutate: func() []byte {
				// Unpack the 32 9-bit indices of minedBlk, swap first pair, repack into a header with huge target.
				sol36 := minedBlk.RawHeader[141:177]
				var idxs []uint32
				var a uint64
				ab := 0
				for _, b := range sol36 {
					a = (a << 8) | uint64(b)
					ab += 8
					for ab >= 9 {
						ab -= 9
						idxs = append(idxs, uint32((a>>ab)&0x1ff))
					}
				}
				idxs[0], idxs[1] = idxs[1], idxs[0]
				badHdr := bytes.Clone(minedBlk.RawHeader)
				copy(badHdr[141:177], PackEquihashIndices(idxs, 9))
				return EncodeZcashHeaderOnlyFrame(48, 5, 0, badHdr)
			},
		},
	}

	for _, tc := range negCases {
		res := ExecuteZcashSPVInRV64IM(tc.mutate(), rv64im.MaxVerifyGasBunkerNet)
		r.NoError(res.Trap, "negative case %q must not trap", tc.name)
		r.True(res.Success, "negative case %q must exit cleanly", tc.name)
		r.False(res.Valid, "negative case %q MUST return valid=0", tc.name)
	}
}

func TestZIP316UnifiedAddressAndMLKEM768Claim(t *testing.T) {
	r := require.New(t)

	// 1. Official librustzcash F4Jumble test vectors.
	msgA := []byte("The package from Alice arrives tomorrow morning.")
	jumA, err := F4Jumble(msgA)
	r.NoError(err)
	r.Equal("861c51ee746b0313476967a3483e7e1ff77a2952a17d3ed9e0ab0f502e1179430322da9967b613545b1c36353046ca27", hex.EncodeToString(jumA))
	unjumA, err := F4JumbleInv(jumA)
	r.NoError(err)
	r.Equal(msgA, unjumA)

	msgB := []byte("The package from Sarah arrives tomorrow morning.")
	jumB, err := F4Jumble(msgB)
	r.NoError(err)
	r.Equal("af1d55f2695aea02440867bbbfae3b08e8da55b625de3fa91432ab7b2c0a7dff9033ee666db1513ba5761ef482919fb8", hex.EncodeToString(jumB))

	// 2. Official librustzcash ZIP-316 Mainnet Unified Address vector (P2PKH + Sapling + Orchard).
	officialUA := "u1pg2aaph7jp8rpf6yhsza25722sg5fcn3vaca6ze27hqjw7jvvhhuxkpcg0ge9xh6drsgdkda8qjq5chpehkcpxf87rnjryjqwymdheptpvnljqqrjqzjwkc2ma6hcq666kgwfytxwac8eyex6ndgr6ezte66706e3vaqrd25dzvzkc69kw0jgywtd0cmq52q5lkw6uh7hyvzjse8ksx"
	parsedOfficial, err := DecodeShieldedUnifiedAddress(officialUA, ZcashMainnet)
	r.NoError(err)
	r.True(parsedOfficial.HasOrchard())
	r.True(parsedOfficial.HasSapling())
	reEncodedOfficial, err := EncodeUnifiedAddress(ZcashMainnet, parsedOfficial.Receivers)
	r.NoError(err)
	r.Equal(officialUA, reEncodedOfficial)

	// 3. Round-trip Orchard-only Testnet ("utest1...") & Mainnet ("u1...") Unified Addresses.
	var orchardRaw [43]byte
	for i := range orchardRaw {
		orchardRaw[i] = byte(0x31 + i)
	}
	utestUA, err := NewOrchardUnifiedAddress(ZcashTestnet, orchardRaw)
	r.NoError(err)
	r.True(strings.HasPrefix(utestUA, "utest1"))
	decTest, err := DecodeShieldedUnifiedAddress(utestUA, ZcashTestnet)
	r.NoError(err)
	gotOrc, ok := decTest.OrchardReceiver()
	r.True(ok)
	r.Equal(orchardRaw, gotOrc)

	// 4. Reject transparent-only Unified Address (both at encode time and decode time!).
	_, err = EncodeUnifiedAddress(ZcashMainnet, []UAReceiver{{
		Typecode: ReceiverTypeP2PKH,
		Data:     bytes.Repeat([]byte{0x11}, 20),
	}})
	r.ErrorIs(err, ErrTransparentOnlyUnifiedAddress)

	// Hand-craft a raw F4Jumbled + Bech32m transparent-only UA (20B P2PKH + 22B unknown -> >= 48B)
	// or two P2PKH? No, single P2PKH + 16B pad = 38B (or Typecode 0x00 20B with pad); let's craft a
	// 54-byte transparent-only TLV (P2PKH 20B? Wait: 1+1+20+16 = 38B < 48B, whereas with unknown or
	// P2SH): test both <48B rejection AND >=48B non-shielded rejection!
	var rawTransparent []byte
	rawTransparent = AppendCompactSize(rawTransparent, ReceiverTypeP2PKH)
	rawTransparent = AppendCompactSize(rawTransparent, 20)
	rawTransparent = append(rawTransparent, bytes.Repeat([]byte{0xaa}, 20)...)
	rawTransparent = AppendCompactSize(rawTransparent, 0x55) // unknown non-shielded receiver
	rawTransparent = AppendCompactSize(rawTransparent, 20)
	rawTransparent = append(rawTransparent, bytes.Repeat([]byte{0xbb}, 20)...)
	var padU [16]byte
	padU[0] = 'u'
	rawTransparent = append(rawTransparent, padU[:]...)
	jumbledTrans, err := F4Jumble(rawTransparent)
	r.NoError(err)
	forgedTransparentUA, err := bech32mEncode("u", jumbledTrans)
	r.NoError(err)
	_, err = DecodeShieldedUnifiedAddress(forgedTransparentUA, ZcashMainnet)
	r.ErrorIs(err, ErrTransparentOnlyUnifiedAddress)

	// 5. ML-KEM-768 + HKDF-SHA256 + ChaCha20-Poly1305 Shielded Claim Encryption & Tamper Rejection.
	dk, ekBytes, err := GenerateMLKEM768KeyPair(nil)
	r.NoError(err)
	r.Len(ekBytes, MLKEM768EncapKeyBytes)

	winnerAddr := common.HexToAddress("0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	codeHash := crypto.Keccak256Hash([]byte("canary-0x9004"))
	memo := "BunkerNet Canary 0x9004 Bounty Claim"

	ctBlob, err := EncryptShieldedPayoutClaim(
		ekBytes,
		ZcashTestnet,
		utestUA,
		memo,
		4691,
		TargetKindConsensusSubnet,
		0x9004,
		codeHash,
		winnerAddr,
	)
	r.NoError(err)
	r.False(bytes.Contains(ctBlob, []byte("utest1")), "ciphertext MUST NOT leak plaintext Unified Address")

	decClaim, err := DecryptShieldedPayoutClaim(
		dk,
		ctBlob,
		ZcashTestnet,
		4691,
		TargetKindConsensusSubnet,
		0x9004,
		codeHash,
		winnerAddr,
	)
	r.NoError(err)
	r.Equal(utestUA, decClaim.UnifiedAddress)
	r.Equal(memo, decClaim.ShieldedMemo)

	// Tamper 5a: flip 1 bit inside ML-KEM-768 ciphertext (implicit rejection -> AEAD failure).
	tamperedKEM := bytes.Clone(ctBlob)
	tamperedKEM[100] ^= 0x04
	_, err = DecryptShieldedPayoutClaim(dk, tamperedKEM, ZcashTestnet, 4691, TargetKindConsensusSubnet, 0x9004, codeHash, winnerAddr)
	r.Error(err)

	// Tamper 5b: flip 1 bit inside AEAD tag.
	tamperedTag := bytes.Clone(ctBlob)
	tamperedTag[len(tamperedTag)-1] ^= 0x01
	_, err = DecryptShieldedPayoutClaim(dk, tamperedTag, ZcashTestnet, 4691, TargetKindConsensusSubnet, 0x9004, codeHash, winnerAddr)
	r.Error(err)

	// Tamper 5c: replay encrypted claim under a different winnerAddr or targetId (AAD mismatch).
	otherWinner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	_, err = DecryptShieldedPayoutClaim(dk, ctBlob, ZcashTestnet, 4691, TargetKindConsensusSubnet, 0x9004, codeHash, otherWinner)
	r.Error(err)
	_, err = DecryptShieldedPayoutClaim(dk, ctBlob, ZcashTestnet, 4691, TargetKindConsensusSubnet, 0x9005, codeHash, winnerAddr)
	r.Error(err)
}

func TestFROST2Of3ThresholdSigning(t *testing.T) {
	r := require.New(t)

	ks, err := GenerateFROSTKeySet(2, 3, nil)
	r.NoError(err)
	r.Len(ks.Shares, 3)

	pubShares := make(map[uint16][33]byte, 3)
	for _, sh := range ks.Shares {
		r.NoError(VerifyFROSTKeyShareVSS(sh.ID, sh.SecretShare, sh.PublicShare33, ks.VSSCommitments))
		pubShares[sh.ID] = sh.PublicShare33
	}

	msg := crypto.Keccak256([]byte("zcash-orchard-payout-25-TAZ"))

	// Test every 2-of-3 quorum subset ({0,1}, {0,2}, {1,2}) and full 3-of-3 ({0,1,2}).
	for _, quorum := range [][]int{{0, 1}, {0, 2}, {1, 2}, {0, 1, 2}} {
		commits := make([]FROSTCommitment, len(quorum))
		nonces := make([]*FROSTNonceState, len(quorum))
		for i, idx := range quorum {
			c, n, cErr := ks.Shares[idx].Round1Commit(nil)
			r.NoError(cErr)
			commits[i] = c
			nonces[i] = n
		}
		shares := make([]FROSTSignatureShare, len(quorum))
		for i, idx := range quorum {
			sh, sErr := ks.Shares[idx].Round2Sign(nonces[i], msg, commits)
			r.NoError(sErr)
			shares[i] = sh

			// Nonce reuse attempt MUST fail immediately.
			_, reuseErr := ks.Shares[idx].Round2Sign(nonces[i], msg, commits)
			r.Error(reuseErr)
		}

		sig, aErr := AggregateFROSTSignature(ks.GroupPubKey33, pubShares, msg, commits, shares, ks.Threshold)
		r.NoError(aErr)
		r.True(VerifyFROSTSignature(ks.GroupPubKey33, msg, sig))

		raw65 := sig.MarshalBinary()
		r.Len(raw65, FROSTSignatureBytes)
		parsedSig, pErr := UnmarshalFROSTSignature(raw65)
		r.NoError(pErr)
		r.True(VerifyFROSTSignature(ks.GroupPubKey33, msg, parsedSig))
		r.False(VerifyFROSTSignature(ks.GroupPubKey33, []byte("wrong-msg"), parsedSig))
	}

	// Malicious share identifiable abort: Participant #3 corrupts z_3.
	c1, n1, err := ks.Shares[0].Round1Commit(nil)
	r.NoError(err)
	c3, n3, err := ks.Shares[2].Round1Commit(nil)
	r.NoError(err)
	commits := []FROSTCommitment{c1, c3}
	sh1, err := ks.Shares[0].Round2Sign(n1, msg, commits)
	r.NoError(err)
	sh3, err := ks.Shares[2].Round2Sign(n3, msg, commits)
	r.NoError(err)

	sh3Corrupt := FROSTSignatureShare{
		ID: sh3.ID,
		Z:  new(big.Int).Add(sh3.Z, big.NewInt(1)),
	}
	_, err = AggregateFROSTSignature(ks.GroupPubKey33, pubShares, msg, commits, []FROSTSignatureShare{sh1, sh3Corrupt}, 2)
	r.Error(err)
	var culpritErr *FROSTInvalidShareError
	r.True(errors.As(err, &culpritErr))
	r.Equal(uint16(3), culpritErr.CulpritID, "FROST aggregator must pinpoint participant #3 as malicious")
}

func ecdsaVerifyDER(compPubKey []byte, digest []byte, derSig []byte) bool {
	pub, err := crypto.DecompressPubkey(compPubKey)
	if err != nil || len(derSig) < 8 || derSig[0] != 0x30 {
		return false
	}
	if derSig[2] != 0x02 {
		return false
	}
	rLen := int(derSig[3])
	if 4+rLen+2 > len(derSig) || derSig[4+rLen] != 0x02 {
		return false
	}
	sLen := int(derSig[4+rLen+1])
	if 4+rLen+2+sLen != len(derSig) {
		return false
	}
	rInt := new(big.Int).SetBytes(derSig[4 : 4+rLen])
	sInt := new(big.Int).SetBytes(derSig[4+rLen+2:])
	var rs [64]byte
	rInt.FillBytes(rs[0:32])
	sInt.FillBytes(rs[32:64])
	return crypto.VerifySignature(compPubKey, digest, rs[:]) && pub != nil
}
