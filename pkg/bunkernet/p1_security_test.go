// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/stretchr/testify/require"
)

func TestP1SecurityControls(t *testing.T) {
	t.Run("CallDepthZeroRequiredOnCommitRevealCollision", func(t *testing.T) {
		m := newMemory()
		sid := register(t, m, "canary_hash", Hash)
		attacker := common.HexToAddress("0xaaa1")
		m.Balances[attacker] = rau(100000)

		// proveHashCollision from CallDepth=1 MUST fail with ErrUnauthorized.
		inCol, err := PackRegistryCall("proveHashCollision", sid, []byte("a"), []byte("b"))
		require.NoError(t, err)
		reg := &CipherRegistry{
			Backend:     m,
			IsBunkerNet: true,
			Context: CallContext{
				Caller:    attacker,
				To:        AddrCipherRegistry,
				CallDepth: 1,
			},
		}
		_, err = reg.Run(inCol)
		require.ErrorIs(t, err, ErrUnauthorized)

		// commitBreak from CallDepth=1 MUST fail with ErrUnauthorized.
		vid := createHashVaultHelper(t, m, sid, HashCollision)
		inCommit, err := PackVaultCall("commitBreak", vid, [32]byte{1})
		require.NoError(t, err)
		vault := &BountyVaultRegistry{
			Backend:     m,
			IsBunkerNet: true,
			Context: CallContext{
				Caller:    attacker,
				To:        AddrBountyVault,
				Value:     ClaimBond,
				CallDepth: 1,
			},
		}
		_, err = vault.Run(inCommit)
		require.ErrorIs(t, err, ErrUnauthorized)
	})

	t.Run("NonRevertingFailedRevealSlashAndCooldown", func(t *testing.T) {
		m := newMemory()
		sid := register(t, m, "canary_hash", Hash)
		vid := createHashVaultHelper(t, m, sid, HashCollision)
		v := getVault(t, m, vid)
		bountyBefore := new(big.Int).Set(v.BountyBalance)

		attacker := common.HexToAddress("0xaaa2")
		m.Balances[attacker] = rau(100000)
		salt := [32]byte{0x42}
		// Commit to an INVALID collision proof (non-colliding inputs)
		badProof, err := PackCollisionProof([]byte("non-colliding-1"), []byte("non-colliding-2"))
		require.NoError(t, err)
		ch := CommitHash(m.Chain, v, attacker, salt, badProof)

		out := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, ch)
		cid := new(big.Int).SetBytes(out).Uint64()
		m.advance(MinRevealBlocks)

		// Reveal matching commitment with invalid proof -> MUST NOT revert; MUST slash 10% bond into bounty + impose 12-block cooldown!
		mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, cid, salt, badProof)
		vAfter := getVault(t, m, vid)
		require.Equal(t, Active, vAfter.Status, "vault must stay Active after failed reveal")
		require.EqualValues(t, 0, vAfter.ActiveUnrevealedCommits, "failed commit slot must be cleared")
		expectedSlash := new(big.Int).Div(ClaimBond, big.NewInt(10))
		require.Equal(t, new(big.Int).Add(bountyBefore, expectedSlash), vAfter.BountyBalance, "10% of bond must be slashed into bounty")

		// During 12-block cooldown, attacker cannot commitBreak again
		_, err = call(m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, [32]byte{9})
		require.ErrorIs(t, err, ErrUnauthorized, "attacker must be blocked during 12-block failed-reveal cooldown")

		// After 12 blocks, attacker can commitBreak again
		m.advance(FailedRevealCooldownBlocks)
		mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, [32]byte{9})
	})

	t.Run("ArenaSingleTx40KiBCapAndPubKey64KiBBlockCap", func(t *testing.T) {
		m := newMemory()
		oversized := make([]byte, rv64im.MaxModuleBytesSingleTx+4)
		_, err := call(m, AddrCipherRegistry, common.HexToAddress("0x1111"), nil,
			"registerArenaScheme", uint8(Signature), oversized, uint32(32), uint32(64), uint32(64), uint64(5_000_000), "")
		require.ErrorIs(t, err, ErrInvalidInput, "registerArenaScheme > 40 KiB must be rejected")

		// Per-block 64 KiB PubKey-ID write cap
		budget := NewBunkerNetTwoLaneSandboxBudget()
		require.True(t, budget.TryReservePubKeyBytes(45056))
		require.False(t, budget.TryReservePubKeyBytes(21000), "aggregate > 64 KiB/block must be rejected")
		require.True(t, budget.TryReservePubKeyBytes(65536-45056))
	})
}

func createHashVaultHelper(t *testing.T, m *memoryState, sid uint16, mode ChallengeMode) uint64 {
	t.Helper()
	creator := common.HexToAddress("0xccc1")
	m.Balances[creator] = rau(1000000)
	lock := m.Height + MinLockBlocks + 100
	seed := []byte("collision-seed")
	cfg := ChallengeConfigHash(sid, creator, lock, mode, nil, seed)
	out := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", cfg)
	anchor := new(big.Int).SetBytes(out).Uint64()
	m.advance(AnchorDelayBlocks + 1)
	out = mustCall(t, m, AddrBountyVault, creator, MinBountyStake, "createHashVault", sid, uint8(mode), lock, anchor, seed, "ipfs://test")
	return new(big.Int).SetBytes(out).Uint64()
}
