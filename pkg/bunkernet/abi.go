// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"strings"
)

func mustABI(s string) abi.ABI {
	a, e := abi.JSON(strings.NewReader(s))
	if e != nil {
		panic(e)
	}
	return a
}

var RegistryABI = mustABI(`[{"type":"function","name":"registerArenaScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint8"},{"name":"a1","type":"bytes"},{"name":"a2","type":"uint32"},{"name":"a3","type":"uint32"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint64"},{"name":"a6","type":"string"}],"outputs":[{"name":"a0","type":"uint16"}]},{"type":"function","name":"enactGovernedScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint8"},{"name":"a3","type":"bytes"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint32"},{"name":"a6","type":"uint32"},{"name":"a7","type":"uint64"},{"name":"a8","type":"uint64"},{"name":"a9","type":"string"}],"outputs":[]},{"type":"function","name":"enactGovernedSchemeByQuorum","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint8"},{"name":"a3","type":"bytes"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint32"},{"name":"a6","type":"uint32"},{"name":"a7","type":"uint64"},{"name":"a8","type":"uint64"},{"name":"a9","type":"string"},{"name":"a10","type":"uint64"},{"name":"a11","type":"bytes32"},{"name":"a12","type":"uint64"},{"name":"a13","type":"bytes[]"}],"outputs":[]},{"type":"function","name":"proveHashCollision","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"},{"name":"a2","type":"bytes"}],"outputs":[]},{"type":"function","name":"quarantineScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes32"},{"name":"a3","type":"uint64"},{"name":"a4","type":"uint64"},{"name":"a5","type":"bytes32"},{"name":"a6","type":"bytes[]"}],"outputs":[]},{"type":"function","name":"reserveCanonicalPreimage","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"materializeCanonicalPreimage","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"bytes32"}]},{"type":"function","name":"registerDelegateCanaryKey","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"revealCanaryBreak","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"proposePromotion","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"bytes32"}],"outputs":[]},{"type":"function","name":"vetoPromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"finalizePromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[]},{"type":"function","name":"expirePromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[]},{"type":"function","name":"finalizedBlock","stateMutability":"view","inputs":[],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"getScheme","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"record","type":"tuple","components":[{"name":"schemeId","type":"uint16"},{"name":"kind","type":"uint8"},{"name":"tier","type":"uint8"},{"name":"codeHash","type":"bytes32"},{"name":"pubKeyMinBytes","type":"uint32"},{"name":"pubKeyMaxBytes","type":"uint32"},{"name":"sigMaxBytes","type":"uint32"},{"name":"maxVerifyGas","type":"uint64"},{"name":"registrant","type":"address"},{"name":"registeredBlock","type":"uint64"},{"name":"tierUpdatedBlock","type":"uint64"},{"name":"metadataURI","type":"string"}]}]},{"type":"function","name":"getModuleCode","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"bytes"}]}]`)

func PackRegistryCall(method string, args ...any) ([]byte, error) {
	return RegistryABI.Pack(method, args...)
}

var VaultABI = mustABI(`[{"type":"function","name":"reserveChallenge","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"bytes32"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"createSignatureVault","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes"},{"name":"a3","type":"bytes32"},{"name":"a4","type":"string"},{"name":"a5","type":"uint64"},{"name":"a6","type":"bytes"},{"name":"a7","type":"bytes"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"createHashVault","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint64"},{"name":"a3","type":"uint64"},{"name":"a4","type":"bytes"},{"name":"a5","type":"string"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"topUpBounty","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"backShield","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"backSword","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"submitAttackTicket","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"bytes"}],"outputs":[{"name":"a0","type":"bool"}]},{"type":"function","name":"commitBreak","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"bytes32"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"revealBreak","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes32"},{"name":"a3","type":"bytes"}],"outputs":[]},{"type":"function","name":"slashExpiredCommit","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"}],"outputs":[]},{"type":"function","name":"pruneExpiredCommits","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"releaseAward","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"withdrawExpiredVault","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"claimCredit","stateMutability":"nonpayable","inputs":[],"outputs":[]},{"type":"function","name":"claimCreditRange","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"}],"outputs":[{"name":"a0","type":"uint256"}]},{"type":"function","name":"advanceExposure","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"getVault","stateMutability":"view","inputs":[{"name":"a0","type":"uint64"}],"outputs":[{"name":"record","type":"tuple","components":[{"name":"vaultId","type":"uint64"},{"name":"schemeId","type":"uint16"},{"name":"mode","type":"uint8"},{"name":"status","type":"uint8"},{"name":"creator","type":"address"},{"name":"bountyBalance","type":"uint256"},{"name":"createdBlock","type":"uint64"},{"name":"lockUntilBlock","type":"uint64"},{"name":"pinnedCodeHash","type":"bytes32"},{"name":"brokenBlock","type":"uint64"},{"name":"winner","type":"address"},{"name":"winnerEscrow","type":"uint256"},{"name":"qualificationCommitment","type":"bytes32"},{"name":"activeUnrevealedCommits","type":"uint32"},{"name":"challengePubKey","type":"bytes"},{"name":"oracleCorpusRoot","type":"bytes32"},{"name":"targetHash","type":"bytes32"},{"name":"seedInputHash","type":"bytes32"},{"name":"corpusURI","type":"string"}]}]},{"type":"function","name":"survivedBountyBlocks","stateMutability":"view","inputs":[{"name":"a0","type":"uint64"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"schemeSurvivedBountyBlocks","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"pendingCredit","stateMutability":"view","inputs":[{"name":"a0","type":"address"}],"outputs":[{"name":"a0","type":"uint256"}]},{"type":"function","name":"accountingTotals","stateMutability":"view","inputs":[],"outputs":[{"name":"a0","type":"uint256"},{"name":"a1","type":"uint256"},{"name":"a2","type":"uint256"},{"name":"a3","type":"uint256"},{"name":"a4","type":"uint256"},{"name":"a5","type":"uint256"},{"name":"a6","type":"uint256"},{"name":"a7","type":"uint256"},{"name":"a8","type":"uint256"},{"name":"a9","type":"uint256"}]}]`)

func PackVaultCall(method string, args ...any) ([]byte, error) { return VaultABI.Pack(method, args...) }

var SandboxABI = mustABI(`[{"type":"function","name":"execute","stateMutability":"view","inputs":[{"name":"a0","type":"bytes"},{"name":"a1","type":"bytes"},{"name":"a2","type":"uint64"}],"outputs":[{"name":"a0","type":"bool"},{"name":"a1","type":"bool"},{"name":"a2","type":"uint64"},{"name":"a3","type":"bytes32"}]}]`)

func PackSandboxCall(method string, args ...any) ([]byte, error) {
	return SandboxABI.Pack(method, args...)
}

func decodeCall(a *abi.ABI, input []byte) (*abi.Method, []any, error) {
	if len(input) < 4 {
		return nil, nil, ErrInvalidInput
	}
	m, e := a.MethodById(input[:4])
	if e != nil {
		return nil, nil, ErrInvalidInput
	}
	v, e := m.Inputs.Unpack(input[4:])
	if e != nil {
		return nil, nil, ErrInvalidInput
	}
	b, e := m.Inputs.Pack(v...)
	if e != nil || !bytes.Equal(b, input[4:]) {
		return nil, nil, ErrInvalidInput
	}
	return m, v, nil
}
func arguments(types ...string) abi.Arguments {
	a := make(abi.Arguments, len(types))
	for i, s := range types {
		t, e := abi.NewType(s, "", nil)
		if e != nil {
			panic(e)
		}
		a[i] = abi.Argument{Type: t}
	}
	return a
}
func unpack(a abi.Arguments, b []byte) ([]any, error) {
	v, e := a.Unpack(b)
	if e != nil {
		return nil, ErrInvalidInput
	}
	p, e := a.Pack(v...)
	if e != nil || !bytes.Equal(p, b) {
		return nil, ErrInvalidInput
	}
	return v, nil
}
