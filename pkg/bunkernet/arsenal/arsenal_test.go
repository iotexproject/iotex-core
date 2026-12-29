// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package arsenal

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	xmss "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/xmss10"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/stretchr/testify/require"
)

type storageKey struct {
	Addr common.Address
	Key  common.Hash
}

type memLog struct {
	Addr   common.Address
	Topics []common.Hash
	Data   []byte
}

type memoryBackend struct {
	State                           map[storageKey]common.Hash
	Balances                        map[common.Address]*big.Int
	Logs                            []memLog
	Height, Finalized, Chain, Epoch uint64
	Delegates                       [24]bunkernet.DelegateKeyInfo
	Set                             [32]byte
	SnapshotOK                      bool
}

func newMemoryBackend() *memoryBackend {
	return &memoryBackend{
		State:     make(map[storageKey]common.Hash),
		Balances:  make(map[common.Address]*big.Int),
		Height:    100,
		Finalized: 100,
		Chain:     bunkernet.BunkerNetEVMChainID,
	}
}

func (m *memoryBackend) GetState(a common.Address, k common.Hash) common.Hash {
	return m.State[storageKey{a, k}]
}

func (m *memoryBackend) SetState(a common.Address, k, v common.Hash) {
	m.State[storageKey{a, k}] = v
}

func (m *memoryBackend) GetBalance(a common.Address) *big.Int {
	if b := m.Balances[a]; b != nil {
		return new(big.Int).Set(b)
	}
	return new(big.Int)
}

func (m *memoryBackend) Transfer(a, b common.Address, n *big.Int) error {
	if n == nil || n.Sign() < 0 || m.GetBalance(a).Cmp(n) < 0 {
		return bunkernet.ErrInvalidInput
	}
	m.Balances[a] = new(big.Int).Sub(m.GetBalance(a), n)
	m.Balances[b] = new(big.Int).Add(m.GetBalance(b), n)
	return nil
}

func (m *memoryBackend) AddLog(a common.Address, t []common.Hash, d []byte) {
	m.Logs = append(m.Logs, memLog{a, t, bytes.Clone(d)})
}

func (m *memoryBackend) BlockNumber() uint64 { return m.Height }

func (m *memoryBackend) BlockHash(h uint64) common.Hash {
	if h >= m.Height || m.Height-h > 256 {
		return common.Hash{}
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], h)
	return crypto.Keccak256Hash(b[:])
}

func (m *memoryBackend) ChainID() uint64         { return m.Chain }
func (m *memoryBackend) FinalizedHeight() uint64 { return m.Finalized }

func (m *memoryBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
	return m.Epoch, m.Set, m.Delegates, m.SnapshotOK
}

func (m *memoryBackend) advance(n uint64) {
	m.Height += n
	m.Finalized = m.Height
}

func rau(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
}

func callPrecompile(t *testing.T, m *memoryBackend, cache *bunkernet.SandboxCache, to, caller common.Address, val *big.Int, method string, args ...any) []byte {
	t.Helper()
	if val == nil {
		val = new(big.Int)
	}
	if val.Sign() > 0 {
		m.Balances[to] = new(big.Int).Add(m.GetBalance(to), val)
	}
	ctx := bunkernet.CallContext{Caller: caller, To: to, Value: val}
	var out []byte
	var err error
	var reqGas uint64
	if to == bunkernet.AddrCipherRegistry {
		in, e := bunkernet.PackRegistryCall(method, args...)
		require.NoError(t, e)
		p := &bunkernet.CipherRegistry{Backend: m, Context: ctx, IsBunkerNet: true, Cache: cache}
		reqGas = p.RequiredGas(in)
		out, err = p.Run(in)
	} else {
		in, e := bunkernet.PackVaultCall(method, args...)
		require.NoError(t, e)
		p := &bunkernet.BountyVaultRegistry{Backend: m, Context: ctx, Cache: cache}
		reqGas = p.RequiredGas(in)
		out, err = p.Run(in)
	}
	require.NoError(t, err, "method %s failed", method)
	if method == "createSignatureVault" {
		t.Logf("createSignatureVault RequiredGas=%d", reqGas)
		schemeID := args[0].(uint16)
		rec, rErr := bunkernet.GetScheme(m, schemeID)
		require.NoError(t, rErr)
		if rec.MaxVerifyGas > rv64im.MaxVerifyGasMainnet {
			// XMSS-SHA2_10_192 runs 3 full verifications (~27M gas) inside selfTestsGas,
			// which fits within the Tsunami 50M block gas configuration.
			require.LessOrEqual(t, reqGas, uint64(50000000), "createSignatureVault must fit within 50M Tsunami block gas")
		} else {
			require.LessOrEqual(t, reqGas, uint64(25000000), "createSignatureVault must fit within 25M Wake block gas")
		}
	} else {
		require.LessOrEqual(t, reqGas, uint64(25000000), "method %s must fit within 25M Wake block gas", method)
	}
	require.NoError(t, bunkernet.VerifyConservation(m))
	return out
}

func installDelegates(t *testing.T, m *memoryBackend) {
	t.Helper()
	keys := make([]*ecdsa.PrivateKey, 24)
	for i := range keys {
		key, e := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 1)}, 32))
		require.NoError(t, e)
		keys[i] = key
		m.Delegates[i] = bunkernet.DelegateKeyInfo{
			OperatorAddr: crypto.PubkeyToAddress(key.PublicKey),
			AuthAlgID:    0,
			AuthPubKey:   crypto.FromECDSAPub(&key.PublicKey),
		}
	}
	m.Epoch = 1
	m.Set = bunkernet.DelegateSetHash(m.Epoch, m.Delegates)
	m.SnapshotOK = true
}

func TestAllSixModulesCrossVerifyAndGasCaps(t *testing.T) {
	all, err := Day1Arsenal()
	require.NoError(t, err)
	require.Len(t, all, 6)

	digest := sha256.Sum256([]byte("IoTeX-BunkerNet-Day1-CrossVerify-Message"))
	seed := []byte("day1-arsenal-test-seed")

	for _, c := range all {
		t.Run(string(c.ID), func(t *testing.T) {
			require.NoError(t, rv64im.ValidateCode(c.Code))
			require.NotEmpty(t, c.ManifestJSON)
			var manifest CorpusManifest
			require.NoError(t, json.Unmarshal(c.ManifestJSON, &manifest))
			require.Equal(t, c.ID, manifest.CipherID)
			require.Len(t, manifest.SourceSHA256, 64)
			require.Len(t, manifest.CargoTomlSHA256, 64)
			require.Len(t, manifest.BuildScriptSHA256, 64)
			require.Len(t, manifest.LinkerSHA256, 64)
			require.Len(t, manifest.BinarySHA256, 64)
			require.Equal(t, c.PubKeySize, manifest.ABI.PubKeyBytes)
			require.Equal(t, c.SigSize, manifest.ABI.SigBytes)
			mSum := sha256.Sum256(c.ManifestJSON)
			require.Equal(t, "sha256:"+hex.EncodeToString(mSum[:])+"#bunkernet/"+string(c.ID), c.CorpusURI)

			// Verify embedded binary and manifest match source checkout artifacts byte-for-byte.
			diskBin, err := os.ReadFile(filepath.Join(testdataDir(), string(c.ID)+".bin"))
			require.NoError(t, err)
			require.Equal(t, diskBin, c.Code)
			liveManifest, liveURI, err := BuildCorpusManifest(c.ID, c.Name, c.Family, c.PubKeySize, c.SigSize, c.MaxVerifyGas, diskBin)
			require.NoError(t, err)
			require.Equal(t, liveManifest, c.ManifestJSON)
			require.Equal(t, liveURI, c.CorpusURI)

			pk, sig, err := c.Sign(seed, digest)
			require.NoError(t, err)
			require.Len(t, pk, int(c.PubKeySize))
			require.Len(t, sig, int(c.SigSize))

			// Cross-verify Go reference libraries for ML-DSA-44 and XMSS-SHA2_10_192.
			if c.ID == CipherMLDSA44 {
				var parsedPK mldsa44.PublicKey
				require.NoError(t, parsedPK.UnmarshalBinary(pk))
				require.True(t, mldsa44.Verify(&parsedPK, digest[:], nil, sig))
			}
			if c.ID == CipherXMSS10192 {
				require.True(t, xmss.VerifyRaw(pk, digest[:], sig))
			}

			frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], sig)
			require.NoError(t, err)

			res := rv64im.Execute(c.Code, frame, c.MaxVerifyGas)
			require.True(t, res.Success, "trap=%v gas=%d", res.Trap, res.GasUsed)
			require.True(t, res.Valid)
			t.Logf("%s: code=%dB insts=%d gas=%d", c.Name, len(c.Code), res.Steps, res.GasUsed)

			if c.ID == CipherLamportOTS256 {
				require.Less(t, res.GasUsed, uint64(200000), "Lamport OTS must fit under 200k gas")
			}
			if c.ID != CipherXMSS10192 {
				require.LessOrEqual(t, res.GasUsed, uint64(rv64im.MaxVerifyGasMainnet))
			} else {
				require.LessOrEqual(t, res.GasUsed, uint64(rv64im.MaxVerifyGasBunkerNet))
			}

			// Negative 1: flip digest bit 0
			badDigest := digest
			badDigest[0] ^= 1
			badFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, badDigest[:], sig)
			require.NoError(t, err)
			badRes := rv64im.Execute(c.Code, badFrame, c.MaxVerifyGas)
			require.True(t, badRes.Success, "trap=%v", badRes.Trap)
			require.False(t, badRes.Valid)

			// Negative 2: flip signature bit 0
			badSig := bytes.Clone(sig)
			badSig[0] ^= 1
			badFrame2, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], badSig)
			require.NoError(t, err)
			badRes2 := rv64im.Execute(c.Code, badFrame2, c.MaxVerifyGas)
			require.True(t, badRes2.Success, "trap=%v", badRes2.Trap)
			require.False(t, badRes2.Valid)
		})
	}
}

func TestCanarySolversLatencyAndDeterminism(t *testing.T) {
	da := sha256.Sum256([]byte("honest-self-test-A"))
	db := sha256.Sum256([]byte("honest-self-test-B"))
	target := sha256.Sum256([]byte("target-forgery-digest"))
	seed := []byte("canary-solver-seed")

	// Rung 1: < 50 ms
	r1, err := GetCipher(CipherCanaryRung1Trunc)
	require.NoError(t, err)
	pk1, sig1A, _, err := r1.SignSelfTests(seed, da, db)
	require.NoError(t, err)
	t0 := time.Now()
	forged1, err := SolveCanaryRung1(pk1, da, sig1A, target)
	d1 := time.Since(t0)
	require.NoError(t, err)
	f1, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk1, target[:], forged1)
	require.NoError(t, err)
	res1 := rv64im.Execute(r1.Code, f1, r1.MaxVerifyGas)
	require.True(t, res1.Success && res1.Valid)
	t.Logf("Rung 1 solver latency: %v", d1)

	// Rung 2: small-dimension Ring-LWE/SIS
	r2, err := GetCipher(CipherCanaryRung2Tiny)
	require.NoError(t, err)
	pk2, err := r2.PublicKey(seed)
	require.NoError(t, err)
	t0 = time.Now()
	forged2, err := SolveCanaryRung2(pk2, target)
	d2 := time.Since(t0)
	require.NoError(t, err)
	f2, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk2, target[:], forged2)
	require.NoError(t, err)
	res2 := rv64im.Execute(r2.Code, f2, r2.MaxVerifyGas)
	require.True(t, res2.Success && res2.Valid)
	t.Logf("Rung 2 solver latency: %v", d2)

	// Rung 3: algebraic affine nonce recovery
	r3, err := GetCipher(CipherCanaryRung3Affine)
	require.NoError(t, err)
	pk3, sig3A, sig3B, err := r3.SignSelfTests(seed, da, db)
	require.NoError(t, err)
	t0 = time.Now()
	forged3, err := SolveCanaryRung3(pk3, da, sig3A, db, sig3B, target)
	d3 := time.Since(t0)
	require.NoError(t, err)
	f3, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk3, target[:], forged3)
	require.NoError(t, err)
	res3 := rv64im.Execute(r3.Code, f3, r3.MaxVerifyGas)
	require.True(t, res3.Success && res3.Valid)
	t.Logf("Rung 3 solver latency: %v", d3)

	// Verify Rung 3 retry branch when initial yA yields cB == 2*cA preserves yB = 2*yA + 1.
	seedA, s, pkColl := rung3Keygen(seed)
	matA := rung3ExpandA(seedA)
	yBase := rung3BaseY(seed)
	var collDA, collDB [32]byte
	var yB [rung3Cols]int64
	for j := 0; j < rung3Cols; j++ {
		yB[j] = 2*yBase[j] + 1
	}
	var cA int64
	for idx := uint64(0); idx < 100; idx++ {
		var cand [32]byte
		binary.LittleEndian.PutUint64(cand[:], idx)
		_, c := rung3SignWithY(matA, s, pkColl, cand, yBase)
		if c <= 511 {
			collDA = cand
			cA = c
			break
		}
	}
	require.NotZero(t, cA)
	foundColl := false
	for idx := uint64(0); idx < 20000; idx++ {
		var cand [32]byte
		binary.LittleEndian.PutUint64(cand[:], idx)
		_, cB := rung3SignWithY(matA, s, pkColl, cand, yB)
		if modRung3(cB-2*cA) == 0 {
			collDB = cand
			foundColl = true
			break
		}
	}
	require.True(t, foundColl, "expected to find a challenge collision cB == 2*cA")
	_, sA, sB, err := rung3SignPairWithInitialY(matA, s, pkColl, collDA, collDB, yBase)
	require.NoError(t, err)
	forgedColl, err := SolveCanaryRung3(pkColl, collDA, sA, collDB, sB, target)
	require.NoError(t, err)
	fColl, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pkColl, target[:], forgedColl)
	require.NoError(t, err)
	resColl := rv64im.Execute(r3.Code, fColl, r3.MaxVerifyGas)
	require.True(t, resColl.Success && resColl.Valid)

	// Verify Fiat-Shamir 256-bit challenge commitment prevents 1-bit digest flip
	// false positives even on anchors that collide mod 729 or mod 1023.
	for _, cid := range []CipherID{CipherCanaryRung2Tiny, CipherCanaryRung3Affine} {
		c, err := GetCipher(cid)
		require.NoError(t, err)
		pkRev, err := c.PublicKey([]byte("review"))
		require.NoError(t, err)
		for _, anchorIdx := range []int64{0, 645, 1337} {
			anchorHash := common.BigToHash(big.NewInt(anchorIdx))
			revDA, revDB := bunkernet.SelfTestDigests(bunkernet.BunkerNetEVMChainID, 3, anchorHash, pkRev)
			_, sigRevA, _, err := c.SignSelfTests([]byte("review"), revDA, revDB)
			require.NoError(t, err)
			badRevDA := revDA
			badRevDA[0] ^= 1
			fNeg, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pkRev, badRevDA[:], sigRevA)
			require.NoError(t, err)
			resNeg := rv64im.Execute(c.Code, fNeg, c.MaxVerifyGas)
			require.True(t, resNeg.Success && !resNeg.Valid, "cid=%s anchor=%d accepted flipped digest", cid, anchorIdx)
		}
	}
}

func TestBunkerNetDay1ArsenalAndCanaryBreaks(t *testing.T) {
	all, err := Day1Arsenal()
	require.NoError(t, err)

	m := newMemoryBackend()
	installDelegates(t, m)
	cache := &bunkernet.SandboxCache{}

	creator := common.HexToAddress("0xCAFe000000000000000000000000000000000001")
	shield := common.HexToAddress("0x5100000000000000000000000000000000000001")
	sword := common.HexToAddress("0x5200000000000000000000000000000000000001")
	attacker := common.HexToAddress("0xbEEF000000000000000000000000000000000001")

	type deployed struct {
		desc       CipherDescriptor
		schemeID   uint16
		vaultID    uint64
		pk         []byte
		da, db     [32]byte
		sigA, sigB []byte
	}
	items := make([]deployed, 0, len(all))

	// 1. Register all 6 ciphers on 0x670001 and open BountyVaults on 0x670002.
	for idx, desc := range all {
		out := callPrecompile(t, m, cache, bunkernet.AddrCipherRegistry, creator, nil,
			"registerArenaScheme", uint8(desc.Kind), desc.Code, desc.PubKeySize, desc.PubKeySize, desc.SigSize, desc.MaxVerifyGas, desc.MetadataURI)
		schemeID := uint16(new(big.Int).SetBytes(out).Uint64())

		seed := []byte(fmt.Sprintf("vault-seed-%s-%d", desc.ID, idx))
		pk, err := desc.PublicKey(seed)
		require.NoError(t, err)

		lock := m.Height + bunkernet.MinLockBlocks + 1000
		conf := bunkernet.ChallengeConfigHash(schemeID, creator, lock, bunkernet.SigEUFCMA, pk, nil)
		out = callPrecompile(t, m, cache, bunkernet.AddrBountyVault, creator, nil, "reserveChallenge", conf)
		anchor := new(big.Int).SetBytes(out).Uint64()
		m.advance(25)

		da, db := bunkernet.SelfTestDigests(m.Chain, schemeID, m.BlockHash(anchor), pk)
		pk2, sigA, sigB, err := desc.SignSelfTests(seed, da, db)
		require.NoError(t, err)
		require.Equal(t, pk, pk2)

		// Verify 0x67000C positive and 1-bit-flipped negative self-tests via SandboxPrecompile & PQVerifier.
		for _, tc := range []struct {
			name string
			m, s []byte
			want byte
		}{
			{"posA", da[:], sigA, 1},
			{"posB", db[:], sigB, 1},
			{"negMsg", func() []byte { b := da; b[0] ^= 1; return b[:] }(), sigA, 0},
			{"negSig", da[:], func() []byte { b := bytes.Clone(sigA); b[0] ^= 1; return b }(), 0},
		} {
			pqIn, err := bunkernet.PackPQInput(schemeID, pk, tc.m, tc.s)
			require.NoError(t, err)
			pqOut, err := (&bunkernet.PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache}).Run(pqIn)
			require.NoError(t, err, "%s %s", desc.ID, tc.name)
			require.Equal(t, tc.want, pqOut[31], "%s %s", desc.ID, tc.name)
		}

		sandbox := &bunkernet.SandboxPrecompile{MaxVerifyGas: 25000000, Cache: cache}
		posFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, da[:], sigA)
		require.NoError(t, err)
		sbIn, err := bunkernet.PackSandboxCall("execute", desc.Code, posFrame, desc.MaxVerifyGas)
		require.NoError(t, err)
		sbOut, err := sandbox.Run(sbIn)
		require.NoError(t, err)
		sbVals, err := bunkernet.SandboxABI.Methods["execute"].Outputs.Unpack(sbOut)
		require.NoError(t, err)
		require.Equal(t, true, sbVals[0])
		require.Equal(t, true, sbVals[1])

		// Create BountyVault (runs 2 positive + 2 1-bit-flipped negative self-tests inside 0x670002).
		t.Logf("Creating SignatureVault for %s (schemeID=%d)", desc.ID, schemeID)
		out = callPrecompile(t, m, cache, bunkernet.AddrBountyVault, creator, bunkernet.MinBountyStake,
			"createSignatureVault", schemeID, lock, pk, [32]byte{}, desc.CorpusURI, anchor, sigA, sigB)
		vaultID := new(big.Int).SetBytes(out).Uint64()

		callPrecompile(t, m, cache, bunkernet.AddrBountyVault, shield, rau(20), "backShield", vaultID)
		callPrecompile(t, m, cache, bunkernet.AddrBountyVault, sword, rau(30), "backSword", vaultID)
		m.advance(bunkernet.MinRevealBlocks)

		items = append(items, deployed{
			desc:     desc,
			schemeID: schemeID,
			vaultID:  vaultID,
			pk:       pk,
			da:       da,
			db:       db,
			sigA:     sigA,
			sigB:     sigB,
		})
	}

	// 2. Attack all 3 Shield-grade ciphers with invalid/forged tickets -> must fail and survive intact.
	expectedBurn := new(big.Int)
	for _, it := range items {
		if it.desc.IsCanary {
			continue
		}
		badProof := bytes.Clone(it.sigA)
		badProof[len(badProof)-1] ^= 0xff

		out := callPrecompile(t, m, cache, bunkernet.AddrBountyVault, attacker, bunkernet.MinAttackTicketFee,
			"submitAttackTicket", it.vaultID, badProof)
		require.Equal(t, byte(0), out[31], "%s must reject forged ticket", it.desc.Name)

		// Exact 40%/40%/20% conservation check on failed 10 IOTX ticket: 4 to bounty, 4 to defender yield, 2 to 0x...dEaD.
		expectedBurn.Add(expectedBurn, rau(2))
		require.Equal(t, 0, expectedBurn.Cmp(m.GetBalance(bunkernet.AddrBurnSink)))

		v, err := bunkernet.GetVault(m, it.vaultID)
		require.NoError(t, err)
		require.Equal(t, bunkernet.Active, v.Status)
		require.Equal(t, 0, new(big.Int).Add(bunkernet.MinBountyStake, rau(4)).Cmp(v.BountyBalance))
		require.False(t, bunkernet.SchemeBroken(m, it.schemeID))

		rec, err := bunkernet.GetScheme(m, it.schemeID)
		require.NoError(t, err)
		require.Equal(t, bunkernet.Tier0Shadow, rec.Tier)
	}

	// 3. Break all 3 Canary Rungs on 0x670002 (40%/40%/20% burn + jackpot + Sword settlement)
	// AND trigger zero-vote Tier3Quarantined auto-isolation via 8/24 Canary breaks on 0x670001.
	expectedAttackerClaim := new(big.Int)
	expectedSwordClaim := new(big.Int)
	expectedCreatorClaim := new(big.Int)

	for _, it := range items {
		if !it.desc.IsCanary {
			continue
		}
		v, err := bunkernet.GetVault(m, it.vaultID)
		require.NoError(t, err)
		target := bunkernet.TargetDigest(m.Chain, v, attacker)

		var forged []byte
		switch it.desc.Rung {
		case 1:
			forged, err = SolveCanaryRung1(it.pk, it.da, it.sigA, target)
		case 2:
			forged, err = SolveCanaryRung2(it.pk, target)
		case 3:
			forged, err = SolveCanaryRung3(it.pk, it.da, it.sigA, it.db, it.sigB, target)
		}
		require.NoError(t, err)

		// Submit paid submitAttackTicket on 0x670002 -> 40% bounty, 40% defender yield, 20% 0x...dEaD burn + instant break!
		out := callPrecompile(t, m, cache, bunkernet.AddrBountyVault, attacker, bunkernet.MinAttackTicketFee,
			"submitAttackTicket", it.vaultID, forged)
		require.Equal(t, byte(1), out[31], "%s forgery must break vault", it.desc.Name)

		expectedBurn.Add(expectedBurn, rau(2))
		require.Equal(t, 0, expectedBurn.Cmp(m.GetBalance(bunkernet.AddrBurnSink)))

		vAfter, err := bunkernet.GetVault(m, it.vaultID)
		require.NoError(t, err)
		require.Equal(t, bunkernet.Broken, vAfter.Status)
		require.Equal(t, attacker, vAfter.Winner)
		wantEscrow := new(big.Int).Add(bunkernet.MinBountyStake, rau(4))
		require.Equal(t, 0, wantEscrow.Cmp(vAfter.WinnerEscrow))
		require.Zero(t, vAfter.BountyBalance.Sign())
		require.False(t, bunkernet.SchemeBroken(m, it.schemeID))

		expectedAttackerClaim.Add(expectedAttackerClaim, wantEscrow)
		expectedSwordClaim.Add(expectedSwordClaim, rau(50)) // Shield 20 + Sword 30
		expectedCreatorClaim.Add(expectedCreatorClaim, rau(4))

		// Now execute zero-vote 8/24 Canary quarantine flow on 0x670001.
		rec, err := bunkernet.GetScheme(m, it.schemeID)
		require.NoError(t, err)
		canaryAnchor := m.Height + 24
		canaryPKs := make([][]byte, 8)
		canaryDAs := make([][32]byte, 8)
		canaryDBs := make([][32]byte, 8)
		canarySAs := make([][]byte, 8)
		canarySBs := make([][]byte, 8)

		for slot := uint64(0); slot < 8; slot++ {
			cSeed := []byte(fmt.Sprintf("canary-%s-slot-%d", it.desc.ID, slot))
			canaryPKs[slot], err = it.desc.PublicKey(cSeed)
			require.NoError(t, err)
			reg0, err := bunkernet.PackCanaryRegistration(0, m.Epoch, slot, canaryPKs[slot], 0, nil, nil)
			require.NoError(t, err)
			callPrecompile(t, m, cache, bunkernet.AddrCipherRegistry, m.Delegates[slot].OperatorAddr, nil,
				"registerDelegateCanaryKey", it.schemeID, reg0)
		}
		m.advance(25)

		canaryProofs := make([][]byte, 8)
		for slot := uint64(0); slot < 8; slot++ {
			cSeed := []byte(fmt.Sprintf("canary-%s-slot-%d", it.desc.ID, slot))
			canaryDAs[slot], canaryDBs[slot] = bunkernet.SelfTestDigests(m.Chain, it.schemeID, m.BlockHash(canaryAnchor), canaryPKs[slot])
			_, canarySAs[slot], canarySBs[slot], err = it.desc.SignSelfTests(cSeed, canaryDAs[slot], canaryDBs[slot])
			require.NoError(t, err)

			reg1, err := bunkernet.PackCanaryRegistration(1, m.Epoch, slot, canaryPKs[slot], canaryAnchor, canarySAs[slot], canarySBs[slot])
			require.NoError(t, err)
			callPrecompile(t, m, cache, bunkernet.AddrCipherRegistry, m.Delegates[slot].OperatorAddr, nil,
				"registerDelegateCanaryKey", it.schemeID, reg1)

			cTarget := bunkernet.CanaryTarget(m.Chain, rec, m.Epoch, m.Set, slot, attacker)
			switch it.desc.Rung {
			case 1:
				canaryProofs[slot], err = SolveCanaryRung1(canaryPKs[slot], canaryDAs[slot], canarySAs[slot], cTarget)
			case 2:
				canaryProofs[slot], err = SolveCanaryRung2(canaryPKs[slot], cTarget)
			case 3:
				canaryProofs[slot], err = SolveCanaryRung3(canaryPKs[slot], canaryDAs[slot], canarySAs[slot], canaryDBs[slot], canarySBs[slot], cTarget)
			}
			require.NoError(t, err)

			salt := [32]byte{byte(slot + 1)}
			cCommit := bunkernet.CanaryCommit(cTarget, salt, canaryProofs[slot])
			body0, err := bunkernet.PackCanaryProof(0, m.Epoch, slot, 0, cCommit, [32]byte{}, nil)
			require.NoError(t, err)
			callPrecompile(t, m, cache, bunkernet.AddrCipherRegistry, attacker, bunkernet.ClaimBond,
				"revealCanaryBreak", it.schemeID, body0)
		}
		m.advance(24)

		for slot := uint64(0); slot < 8; slot++ {
			salt := [32]byte{byte(slot + 1)}
			body1, err := bunkernet.PackCanaryProof(1, m.Epoch, slot, 1, [32]byte{}, salt, canaryProofs[slot])
			require.NoError(t, err)
			callPrecompile(t, m, cache, bunkernet.AddrCipherRegistry, attacker, nil,
				"revealCanaryBreak", it.schemeID, body1)
		}

		// Zero-vote TIER_3_QUARANTINED auto-isolation must now be active.
		require.True(t, bunkernet.SchemeBroken(m, it.schemeID))
		qRec, err := bunkernet.GetScheme(m, it.schemeID)
		require.NoError(t, err)
		require.Equal(t, bunkernet.Tier3Quarantined, qRec.Tier)

		// PQVerifier 0x64000B must reject quarantined Canary Rungs immediately.
		pq := &bunkernet.PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache}
		pqIn, err := bunkernet.PackPQInput(it.schemeID, it.pk, it.da[:], it.sigA)
		require.NoError(t, err)
		_, err = pq.Run(pqIn)
		require.Error(t, err)
	}

	// 4. Advance past LockUntilBlock, release jackpot awards, and claim all credits.
	var maxLock uint64
	for _, it := range items {
		v, err := bunkernet.GetVault(m, it.vaultID)
		require.NoError(t, err)
		if v.LockUntilBlock > maxLock {
			maxLock = v.LockUntilBlock
		}
	}
	m.Height = maxLock
	m.Finalized = maxLock

	for _, it := range items {
		if !it.desc.IsCanary {
			continue
		}
		callPrecompile(t, m, cache, bunkernet.AddrBountyVault, attacker, nil, "releaseAward", it.vaultID)
	}

	// Attacker also received 8*3 = 24 ClaimBond refunds from the 24 revealed canary breaks.
	canaryBondRefunds := new(big.Int).Mul(bunkernet.ClaimBond, big.NewInt(24))
	expectedAttackerClaim.Add(expectedAttackerClaim, canaryBondRefunds)

	callPrecompile(t, m, cache, bunkernet.AddrBountyVault, attacker, nil, "claimCredit")
	callPrecompile(t, m, cache, bunkernet.AddrBountyVault, sword, nil, "claimCredit")
	callPrecompile(t, m, cache, bunkernet.AddrBountyVault, creator, nil, "claimCredit")

	require.Equal(t, 0, expectedAttackerClaim.Cmp(m.GetBalance(attacker)))
	require.Equal(t, 0, expectedSwordClaim.Cmp(m.GetBalance(sword)))
	require.Equal(t, 0, expectedCreatorClaim.Cmp(m.GetBalance(creator)))

	// 5. Verify all 3 Shield-grade ciphers are STILL operational on 0x64000B.
	pq := &bunkernet.PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache}
	for _, it := range items {
		if it.desc.IsCanary {
			continue
		}
		pqIn, err := bunkernet.PackPQInput(it.schemeID, it.pk, it.da[:], it.sigA)
		require.NoError(t, err)
		out, err := pq.Run(pqIn)
		require.NoError(t, err)
		require.Equal(t, byte(1), out[31], "%s must remain valid and unquarantined", it.desc.Name)
	}
}

func BenchmarkDay1ArsenalRV64IM(b *testing.B) {
	all, err := Day1Arsenal()
	if err != nil {
		b.Fatal(err)
	}
	digest := sha256.Sum256([]byte("IoTeX-BunkerNet-Arsenal-Benchmark"))
	seed := []byte("benchmark-seed-v1")

	for _, c := range all {
		pk, sig, err := c.Sign(seed, digest)
		if err != nil {
			b.Fatalf("%s sign: %v", c.Name, err)
		}
		frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], sig)
		if err != nil {
			b.Fatalf("%s frame: %v", c.Name, err)
		}
		probe := rv64im.Execute(c.Code, frame, c.MaxVerifyGas)
		if !probe.Success || !probe.Valid {
			b.Fatalf("%s probe failed: %+v", c.Name, probe)
		}

		b.Run(c.Name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res := rv64im.Execute(c.Code, frame, c.MaxVerifyGas)
				if !res.Success || !res.Valid {
					b.Fatalf("%s failed: %+v", c.Name, res)
				}
			}
			elapsed := b.Elapsed()
			b.ReportMetric(float64(len(c.Code)), "code_bytes")
			b.ReportMetric(float64(probe.Steps), "insts/op")
			b.ReportMetric(float64(probe.GasUsed), "gas/op")
			b.ReportMetric(float64(probe.Steps)*float64(b.N)/elapsed.Seconds()/1e6, "MIPS")
		})
	}
}

func BenchmarkCanarySolvers(b *testing.B) {
	da := sha256.Sum256([]byte("bench-self-test-A"))
	db := sha256.Sum256([]byte("bench-self-test-B"))
	target := sha256.Sum256([]byte("bench-target-forgery"))
	seed := []byte("bench-canary-solver-seed")

	r1, err := GetCipher(CipherCanaryRung1Trunc)
	if err != nil {
		b.Fatal(err)
	}
	pk1, sig1A, _, err := r1.SignSelfTests(seed, da, db)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Rung1_Trunc20", func(b *testing.B) {
		for b.Loop() {
			if _, err := SolveCanaryRung1(pk1, da, sig1A, target); err != nil {
				b.Fatal(err)
			}
		}
	})

	r2, err := GetCipher(CipherCanaryRung2Tiny)
	if err != nil {
		b.Fatal(err)
	}
	pk2, err := r2.PublicKey(seed)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Rung2_TinyLWE", func(b *testing.B) {
		for b.Loop() {
			if _, err := SolveCanaryRung2(pk2, target); err != nil {
				b.Fatal(err)
			}
		}
	})

	r3, err := GetCipher(CipherCanaryRung3Affine)
	if err != nil {
		b.Fatal(err)
	}
	pk3, sig3A, sig3B, err := r3.SignSelfTests(seed, da, db)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Rung3_AffineLeak", func(b *testing.B) {
		for b.Loop() {
			if _, err := SolveCanaryRung3(pk3, da, sig3A, db, sig3B, target); err != nil {
				b.Fatal(err)
			}
		}
	})
}
