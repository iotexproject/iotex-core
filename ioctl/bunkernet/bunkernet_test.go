// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func abcKeygen(secret []byte) []byte {
	h := sha256.New()
	h.Write([]byte("ABC-PK-v1"))
	h.Write(secret)
	return h.Sum(nil)
}

func abcSign(secret, pk, digest []byte) []byte {
	rh := sha256.New()
	rh.Write([]byte("ABC-NONCE-v1"))
	rh.Write(secret)
	rh.Write(digest)
	r := rh.Sum(nil)

	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(pk)
	th.Write(digest)
	th.Write(r)
	tag := th.Sum(nil)

	sig := make([]byte, 64)
	copy(sig[:32], r)
	copy(sig[32:], tag)
	return sig
}

func abcForge(pk, digest []byte) []byte {
	r := bytes.Repeat([]byte{0x42}, 32)
	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(pk)
	th.Write(digest)
	th.Write(r)
	tag := th.Sum(nil)

	sig := make([]byte, 64)
	copy(sig[:32], r)
	copy(sig[32:], tag)
	return sig
}

func loadFixtureModule(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(rel))
	require.NoError(t, err)
	return b
}

func TestTypesAndHelpers(t *testing.T) {
	r := require.New(t)

	k, m, err := ParseWitnessMode("forgery")
	r.NoError(err)
	r.Equal(bn.Signature, k)
	r.Equal(bn.SigEUFCMA, m)

	k, m, err = ParseWitnessMode("collision")
	r.NoError(err)
	r.Equal(bn.Hash, k)
	r.Equal(bn.HashCollision, m)

	_, _, err = ParseWitnessMode("bogus")
	r.Error(err)

	addr := common.HexToAddress("0x0000000000000000000000000000000000670001")
	ioStr := IoAddress(addr)
	parsed, err := ParseCommonAddress(ioStr)
	r.NoError(err)
	r.Equal(addr, parsed)

	parsedHex, err := ParseCommonAddress(addr.Hex())
	r.NoError(err)
	r.Equal(addr, parsedHex)

	rau, err := ParseIOTXToRau("10000")
	r.NoError(err)
	r.Equal(0, rau.Cmp(bn.MinBountyStake))
	r.Equal("10000", FormatRauToIOTX(rau))

	colProof, err := ResolveProofBytes("", "0x6161", "0x6262")
	r.NoError(err)
	r.NotEmpty(colProof)

	_, err = ResolveProofBytes("0x1234", "0x6161", "0x6262")
	r.Error(err)
}

func TestSandboxLocalRPCAndOffline(t *testing.T) {
	r := require.New(t)
	code := loadFixtureModule(t, "../../pkg/rv64im/testdata/canary_hash.bin")

	// Hash mode local
	rep, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "collision",
		HashInput:   []byte("hello-bunkernet"),
		Local:       true,
	}, nil)
	r.NoError(err)
	r.Equal("SELF_TEST_READY", rep.Status)
	r.Len(rep.Checks, 2)
	r.True(rep.Checks[0].Passed)
	r.True(rep.Checks[1].Passed)
	r.LessOrEqual(rep.GasUsed, uint64(rv64im.MaxVerifyGasMainnet))

	// Hash mode via 0x67000C RPC (LocalBackend)
	backend := NewLocalBackend(common.HexToAddress("0xcafe"), 100000)
	repRPC, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "collision",
		HashInput:   []byte("hello-bunkernet"),
	}, backend)
	r.NoError(err)
	r.Equal("SELF_TEST_READY", repRPC.Status)
	r.Equal(rep.GasUsed, repRPC.GasUsed)

	// Offline mode
	repOff, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "collision",
		HashInput:   []byte("hello-bunkernet"),
		Offline:     true,
	}, nil)
	r.NoError(err)
	r.Equal("OFFLINE_CALLDATA", repOff.Status)
	r.Len(repOff.OfflineCalls, 2)
	r.Equal(bn.AddrSandbox.Hex(), repOff.OfflineCalls[0].ContractEVM)
}

func TestHashCollisionFullLifecycle(t *testing.T) {
	r := require.New(t)
	code := loadFixtureModule(t, "../../pkg/rv64im/testdata/canary_hash.bin")
	creator := common.HexToAddress("0xcafe")
	challenger := common.HexToAddress("0xbeef")
	defender := common.HexToAddress("0x5151")

	backend := NewLocalBackend(creator, 200000)
	backend.Balances[challenger] = new(big.Int).Set(bn.MinBountyStake)
	backend.Balances[defender] = new(big.Int).Set(bn.MinBountyStake)

	// 1. Publish cipher
	pubRes, err := PublishCipher(PublishCipherParams{
		Code:        code,
		WitnessMode: "collision",
		CorpusURI:   "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}, backend)
	r.NoError(err)
	r.Equal(uint16(0x8000), pubRes.SchemeID)
	r.True(pubRes.SchemeRegisteredEvent)

	// Non-zero deposit on publish-cipher must fail cleanly
	_, err = PublishCipher(PublishCipherParams{
		Code:        code,
		WitnessMode: "collision",
		DepositRau:  big.NewInt(1),
		Offline:     true,
	}, nil)
	r.Error(err)

	// 2. Reserve + Create hash vault
	seed := []byte("IoTeX-Canary-Input-Block-0000001")
	lockUntil := backend.Height + bn.MinLockBlocks + 100
	resv, err := CreateVault(CreateVaultParams{
		Phase:          "reserve",
		SchemeID:       pubRes.SchemeID,
		WitnessMode:    "collision",
		Creator:        creator,
		LockUntilBlock: lockUntil,
		Seed:           seed,
	}, backend)
	r.NoError(err)
	r.Equal("reserve", resv.Phase)
	r.Greater(resv.AnchorBlock, backend.Height)

	backend.AdvanceBlocks(25)

	created, err := CreateVault(CreateVaultParams{
		Phase:          "create",
		SchemeID:       pubRes.SchemeID,
		WitnessMode:    "collision",
		Creator:        creator,
		BountyRau:      bn.MinBountyStake,
		LockUntilBlock: lockUntil,
		AnchorBlock:    resv.AnchorBlock,
		Seed:           seed,
		CorpusURI:      "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}, backend)
	r.NoError(err)
	r.Equal(uint64(1), created.VaultID)

	// 3. Back shield and sword pools
	backend.Caller = defender
	_, err = BackPool(created.VaultID, "shield", bn.ClaimBond, false, backend)
	r.NoError(err)

	backend.Caller = challenger
	_, err = BackPool(created.VaultID, "sword", bn.ClaimBond, false, backend)
	r.NoError(err)

	// 4. Submit invalid attack ticket (40/40/20 fee split)
	ticketRes, err := SubmitBreak(created.VaultID, bn.MinAttackTicketFee, []byte("bad-proof"), false, backend)
	r.NoError(err)
	r.True(ticketRes.HasReturnResult)
	r.False(ticketRes.BreakSucceeded)
	r.Equal("4", ticketRes.JackpotShare)
	r.Equal("4", ticketRes.ShieldYield)
	r.Equal("2", ticketRes.BurnedToDead)
	r.Equal("2000000000000000000", backend.GetBalance(bn.AddrBurnSink).String())

	// 5. Commit + Reveal collision break
	a := []byte("IoTeX-Canary-Input-Block-0000001")
	colProof, err := bn.PackCollisionProof(a, bytes.Repeat(a, 3))
	r.NoError(err)

	commitRes, err := CommitBreak(CommitBreakParams{
		VaultID: created.VaultID,
		Caller:  challenger,
		Proof:   colProof,
	}, backend)
	r.NoError(err)
	r.Equal(uint64(1), commitRes.CommitID)
	r.Equal("100", commitRes.BondIOTX)

	salt, err := DecodeHex32(commitRes.Salt)
	r.NoError(err)

	backend.AdvanceBlocks(24)

	revRes, err := RevealBreak(created.VaultID, commitRes.CommitID, salt, colProof, false, backend)
	r.NoError(err)
	r.NotEmpty(revRes.TxHash)

	// 6. Verify quarantine + status
	st, err := QueryStatus(backend, &pubRes.SchemeID, &created.VaultID, &challenger)
	r.NoError(err)
	r.NotNil(st.Scheme)
	r.True(st.Scheme.Quarantined)
	r.Equal("Tier3Quarantined", st.Scheme.Tier)
	r.NotNil(st.Vault)
	r.Equal("Broken", st.Vault.Status)
	r.Equal("10004", st.Vault.WinnerEscrowIOTX)
	r.Equal("100", st.PendingCreditIOTX) // refunded commit bond

	// 7. Release award and claim credit after lock expiry
	backend.Height = lockUntil
	backend.Finalized = lockUntil
	_, err = ReleaseAward(created.VaultID, false, backend)
	r.NoError(err)

	_, err = ClaimCredit(false, backend)
	r.NoError(err)
}

func TestABCSupplierTemplateFullLifecycle(t *testing.T) {
	abcPath := filepath.Clean("../../sdk/bunkernet-supplier-template/build/abc.bin")
	code, err := os.ReadFile(abcPath)
	if err != nil {
		t.Skipf("pre-built %s not present (run sdk/bunkernet-supplier-template/build.sh to enable): %v", abcPath, err)
	}

	r := require.New(t)
	secret := []byte("bunkernet-abc-demo-secret-key-01")
	pk := abcKeygen(secret)
	msgDigest := sha256.Sum256([]byte("hello-bunkernet-abc"))
	sig := abcSign(secret, pk, msgDigest[:])

	// 1. Test-sandbox local (positive + 1-bit flipped digest + 1-bit flipped sig)
	st, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "forgery",
		Digest:      msgDigest[:],
		PubKey:      pk,
		Sig:         sig,
		Local:       true,
	}, nil)
	r.NoError(err)
	r.Equal("SELF_TEST_READY", st.Status)
	r.Len(st.Checks, 3)
	r.True(st.Checks[0].Passed)
	r.True(st.Checks[1].Passed)
	r.True(st.Checks[2].Passed)
	r.LessOrEqual(st.GasUsed, uint64(rv64im.MaxVerifyGasMainnet))

	// Negative test: tampered sig fails self-test
	badSig := bytes.Clone(sig)
	badSig[0] ^= 0xff
	stFail, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "forgery",
		Digest:      msgDigest[:],
		PubKey:      pk,
		Sig:         badSig,
		Local:       true,
	}, nil)
	r.NoError(err)
	r.Equal("SELF_TEST_FAILED", stFail.Status)

	// 2. Test-sandbox via 0x67000C RPC + PublishCipher
	creator := common.HexToAddress("0xcafe")
	challenger := common.HexToAddress("0xbeef")
	backend := NewLocalBackend(creator, 200000)
	backend.Balances[challenger] = new(big.Int).Set(bn.MinBountyStake)

	stRPC, err := RunSandboxTest(SandboxTestParams{
		Code:        code,
		WitnessMode: "forgery",
		Digest:      msgDigest[:],
		PubKey:      pk,
		Sig:         sig,
	}, backend)
	r.NoError(err)
	r.Equal("SELF_TEST_READY", stRPC.Status)

	pubRes, err := PublishCipher(PublishCipherParams{
		Code:           code,
		WitnessMode:    "forgery",
		PubKeyMinBytes: 32,
		PubKeyMaxBytes: 32,
		SigMaxBytes:    64,
		CorpusURI:      "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PubKey:         pk,
		SigA:           sig,
		Digest:         msgDigest[:],
	}, backend)
	r.NoError(err)
	r.Equal("SELF_TEST_READY", pubRes.SelfTestStatus)
	r.Equal(uint16(0x8000), pubRes.SchemeID)

	// 3. Reserve + Create Signature Vault
	lockUntil := backend.Height + bn.MinLockBlocks + 500
	resv, err := CreateVault(CreateVaultParams{
		Phase:          "reserve",
		SchemeID:       pubRes.SchemeID,
		WitnessMode:    "forgery",
		Creator:        creator,
		LockUntilBlock: lockUntil,
		PubKey:         pk,
	}, backend)
	r.NoError(err)
	backend.AdvanceBlocks(25)

	ah, err := backend.BlockHash(resv.AnchorBlock)
	r.NoError(err)
	digA, digB := bn.SelfTestDigests(backend.ChainIDVal, pubRes.SchemeID, ah, pk)
	sigA := abcSign(secret, pk, digA[:])
	sigB := abcSign(secret, pk, digB[:])

	vaultRes, err := CreateVault(CreateVaultParams{
		Phase:          "create",
		SchemeID:       pubRes.SchemeID,
		WitnessMode:    "forgery",
		Creator:        creator,
		BountyRau:      bn.MinBountyStake,
		LockUntilBlock: lockUntil,
		AnchorBlock:    resv.AnchorBlock,
		PubKey:         pk,
		SigA:           sigA,
		SigB:           sigB,
		CorpusURI:      "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, backend)
	r.NoError(err)
	r.Equal(uint64(1), vaultRes.VaultID)

	// 4. Whitehat computes TargetDigest, forges ABC signature, commits & reveals break
	backend.Caller = challenger
	v, err := QueryVault(backend, vaultRes.VaultID)
	r.NoError(err)
	td := bn.TargetDigest(backend.ChainIDVal, v, challenger)
	forged := abcForge(pk, td[:])

	commitRes, err := CommitBreak(CommitBreakParams{
		VaultID: vaultRes.VaultID,
		Caller:  challenger,
		Proof:   forged,
	}, backend)
	r.NoError(err)
	r.Equal(uint64(1), commitRes.CommitID)
	r.Equal(EncodeHex(td[:]), commitRes.TargetDigest)

	salt, err := DecodeHex32(commitRes.Salt)
	r.NoError(err)
	backend.AdvanceBlocks(24)

	_, err = RevealBreak(vaultRes.VaultID, commitRes.CommitID, salt, forged, false, backend)
	r.NoError(err)

	statusRep, err := QueryStatus(backend, &pubRes.SchemeID, &vaultRes.VaultID, nil)
	r.NoError(err)
	r.Equal("Broken", statusRep.Vault.Status)
	r.Equal("10000", statusRep.Vault.WinnerEscrowIOTX)
	r.Equal(challenger.Hex(), statusRep.Vault.Winner)
}

type stubReceiptClient struct {
	*LocalBackend
	reserveHeight    uint64
	postBroadcastErr error
}

func (s *stubReceiptClient) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*TxResult, error) {
	if s.postBroadcastErr != nil {
		return &TxResult{TxHash: "0xdeadbeef"}, s.postBroadcastErr
	}
	res, err := s.LocalBackend.SendExecution(to, amountRau, calldata)
	if err != nil {
		return nil, err
	}
	// Simulate live rpcClient --wait: no ReturnData, only BlockHeight from receipt.
	res.ReturnData = nil
	res.BlockHeight = s.reserveHeight
	return res, nil
}

func TestReserveAnchorAndSaltPreservation(t *testing.T) {
	r := require.New(t)
	creator := common.HexToAddress("0xcafe")
	backend := NewLocalBackend(creator, 100000)

	// 1. Reserve with insufficient duration (< MinLockBlocks + AnchorDelayBlocks) must fail.
	_, err := CreateVault(CreateVaultParams{
		Phase:          "reserve",
		SchemeID:       0x8000,
		WitnessMode:    "collision",
		Creator:        creator,
		DurationBlocks: bn.MinLockBlocks,
		Seed:           []byte("seed"),
	}, backend)
	r.Error(err)

	// 1b. Create phase without explicit LockUntilBlock must fail.
	_, err = CreateVault(CreateVaultParams{
		Phase:       "create",
		SchemeID:    0x8000,
		WitnessMode: "collision",
		Creator:     creator,
		AnchorBlock: 124,
		BountyRau:   bn.MinBountyStake,
		Seed:        []byte("seed"),
	}, backend)
	r.Error(err)

	// 2. Reserve with default duration (0) uses DefaultReserveDurationBlocks and derives anchor from receipt height.
	stub := &stubReceiptClient{LocalBackend: backend, reserveHeight: 150}
	resv, err := CreateVault(CreateVaultParams{
		Phase:       "reserve",
		SchemeID:    0x8000,
		WitnessMode: "collision",
		Creator:     creator,
		Seed:        []byte("seed"),
	}, stub)
	r.NoError(err)
	r.Equal(uint64(150+bn.AnchorDelayBlocks), resv.AnchorBlock)
	r.Equal(backend.Height+DefaultReserveDurationBlocks, resv.LockUntilBlock)

	// Without receipt height (no --wait), AnchorBlock stays 0 and EstimatedAnchor is populated.
	stub.reserveHeight = 0
	resvNoWait, err := CreateVault(CreateVaultParams{
		Phase:       "reserve",
		SchemeID:    0x8000,
		WitnessMode: "collision",
		Creator:     creator,
		Seed:        []byte("seed2"),
	}, stub)
	r.NoError(err)
	r.Zero(resvNoWait.AnchorBlock)
	r.Equal(backend.Height+bn.AnchorDelayBlocks, resvNoWait.EstimatedAnchor)

	// 3. Post-broadcast receipt timeout in CommitBreak preserves Salt and TxHash.
	code := loadFixtureModule(t, "../../pkg/rv64im/testdata/canary_hash.bin")
	pubRes, err := PublishCipher(PublishCipherParams{Code: code, WitnessMode: "collision"}, backend)
	r.NoError(err)
	seed := []byte("IoTeX-Canary-Input-Block-0000001")
	r2, err := CreateVault(CreateVaultParams{
		Phase:       "reserve",
		SchemeID:    pubRes.SchemeID,
		WitnessMode: "collision",
		Creator:     creator,
		Seed:        seed,
	}, backend)
	r.NoError(err)
	backend.AdvanceBlocks(25)
	_, err = CreateVault(CreateVaultParams{
		Phase:          "create",
		SchemeID:       pubRes.SchemeID,
		WitnessMode:    "collision",
		Creator:        creator,
		BountyRau:      bn.MinBountyStake,
		LockUntilBlock: r2.LockUntilBlock,
		AnchorBlock:    r2.AnchorBlock,
		Seed:           seed,
	}, backend)
	r.NoError(err)

	failStub := &stubReceiptClient{LocalBackend: backend, postBroadcastErr: errors.New("timeout waiting for receipt")}
	cbRes, cbErr := CommitBreak(CommitBreakParams{
		VaultID: 1,
		Caller:  creator,
		Proof:   []byte("proof"),
	}, failStub)
	r.Error(cbErr)
	r.NotNil(cbRes)
	r.NotEmpty(cbRes.Salt)
	r.Equal("0xdeadbeef", cbRes.TxHash)
	r.Contains(cbErr.Error(), cbRes.Salt)
	r.Contains(cbErr.Error(), "0xdeadbeef")

	// 4. Expired commitment in slot 1 is automatically pruned before computing bond (100 IOTX, not 400 IOTX).
	otherChallenger := common.HexToAddress("0xbeef")
	backend.Balances[otherChallenger] = new(big.Int).Set(bn.MinBountyStake)
	backend.Caller = otherChallenger
	_, err = CommitBreak(CommitBreakParams{
		VaultID: 1,
		Caller:  otherChallenger,
		Proof:   []byte("stale"),
	}, backend)
	r.NoError(err)

	// Advance past MaxRevealBlocks (1440) so otherChallenger's commit expires.
	backend.AdvanceBlocks(bn.MaxRevealBlocks + 1)
	backend.Caller = creator

	// ExplicitNonce with active commits and no explicit bond must be rejected before pruning.
	_, err = CommitBreak(CommitBreakParams{
		VaultID:       1,
		Caller:        creator,
		Proof:         []byte("fresh"),
		ExplicitNonce: true,
	}, backend)
	r.Error(err)

	resAfterPrune, err := CommitBreak(CommitBreakParams{
		VaultID: 1,
		Caller:  creator,
		Proof:   []byte("fresh"),
	}, backend)
	r.NoError(err)
	r.Equal("100", resAfterPrune.BondIOTX)
}
