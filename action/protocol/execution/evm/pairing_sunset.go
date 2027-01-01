// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

// ErrPairingPrecompileDisabled is returned by every call to a BN254 or
// BLS12-381 precompile after the pairing precompile sunset (IIP-64).
var ErrPairingPrecompileDisabled = errors.New("elliptic curve pairing precompile is disabled")

// _pairingPrecompileAddrs lists, in address order, the elliptic curve
// precompiles sunset by protocol.FeatureCtx.DisablePairingPrecompiles.
var _pairingPrecompileAddrs = []common.Address{
	// BN254 (alt_bn128), EIP-196 and EIP-197
	common.BytesToAddress([]byte{0x06}), // ecAdd
	common.BytesToAddress([]byte{0x07}), // ecMul
	common.BytesToAddress([]byte{0x08}), // ecPairing
	// BLS12-381, EIP-2537 (IIP-60)
	common.BytesToAddress([]byte{0x0b}), // G1ADD
	common.BytesToAddress([]byte{0x0c}), // G1MSM
	common.BytesToAddress([]byte{0x0d}), // G2ADD
	common.BytesToAddress([]byte{0x0e}), // G2MSM
	common.BytesToAddress([]byte{0x0f}), // PAIRING_CHECK
	common.BytesToAddress([]byte{0x10}), // MAP_FP_TO_G1
	common.BytesToAddress([]byte{0x11}), // MAP_FP2_TO_G2
}

// IsPairingPrecompile reports whether addr is one of the BN254 or BLS12-381
// precompiles sunset by protocol.FeatureCtx.DisablePairingPrecompiles.
func IsPairingPrecompile(addr common.Address) bool {
	b := addr[common.AddressLength-1]
	if b < 0x06 || b > 0x11 || b == 0x09 || b == 0x0a {
		return false
	}
	return addr == (common.Address{common.AddressLength - 1: b})
}

// precompileActiveAtHeight reports whether addr is present in geth's
// vm.ActivePrecompiles(rules) for g at height (before any sunset override).
func precompileActiveAtHeight(addr common.Address, g genesis.Blockchain, height uint64) (bool, error) {
	return precompileActiveAtHeightWithTime(addr, g, height, func(forkHeight uint64) (*time.Time, error) {
		if forkHeight > height {
			return nil, nil
		}
		zero := time.Unix(0, 0)
		return &zero, nil
	})
}

func precompileActiveAtHeightWithTime(
	addr common.Address,
	g genesis.Blockchain,
	height uint64,
	getBlockTime func(uint64) (*time.Time, error),
) (bool, error) {
	chainCfg, err := getChainConfig(g, height, 0, getBlockTime)
	if err != nil {
		return false, err
	}
	rules := chainCfg.Rules(new(big.Int).SetUint64(height), g.IsSumatra(height), 1)
	return slices.Contains(vm.ActivePrecompiles(rules), addr), nil
}

// IsPairingPrecompileAtHeight reports whether addr is a BN254 or BLS12-381
// precompile that is active at height under g (before sunset), derived from
// geth's vm.ActivePrecompiles(rules). BN254 (0x06-0x08) activates at Greenland
// (Byzantium) and BLS12-381 (0x0b-0x11) activates at Yap (Prague, gated on
// Sumatra/Merge and Okhotsk/London). Non-pairing addresses fast-return
// (false, nil) without constructing a ChainConfig.
func IsPairingPrecompileAtHeight(addr common.Address, g genesis.Blockchain, height uint64) (bool, error) {
	if !IsPairingPrecompile(addr) {
		return false, nil
	}
	return precompileActiveAtHeight(addr, g, height)
}

// IsKZGPrecompileAtHeight reports whether addr is the EIP-4844 KZG point
// evaluation precompile (0x0a) and is active at height under g (before sunset),
// derived from geth's vm.ActivePrecompiles(rules). KZG activates at Vanuatu
// (Cancun, gated on Sumatra/Merge and Okhotsk/London). Non-KZG addresses
// fast-return (false, nil) without constructing a ChainConfig.
func IsKZGPrecompileAtHeight(addr common.Address, g genesis.Blockchain, height uint64) (bool, error) {
	if addr != kzgPrecompileAddr {
		return false, nil
	}
	return precompileActiveAtHeight(addr, g, height)
}

// disabledPairingPrecompile occupies a BN254 or BLS12-381 precompile address
// after the pairing sunset, the same way disabledKZGPrecompile occupies 0x0a
// after the blob/KZG sunset. The address stays an active precompile, so it
// stays in the EIP-2929 warm set and CALL/STATICCALL/DELEGATECALL gas is the
// same before and after the fork, but every call fails. A verifier that only
// checks the call's success flag can therefore never accept a proof, unlike an
// empty account, which would succeed with empty return data.
//
// Run returns an error other than ErrExecutionReverted, so the EVM reverts the
// call frame and consumes all gas forwarded to it, the same as a failed call
// before the fork. RequiredGas returns the price of the replaced precompile,
// which depends on the input for the pairing and multi-scalar multiplication
// precompiles: a failing call burns the forwarded gas anyway, so the value
// does not change the gas charged, but it keeps the out-of-gas boundary and
// tracer gas events identical to a failed call before the fork.
type disabledPairingPrecompile struct {
	inner vm.PrecompiledContract
}

func (p disabledPairingPrecompile) Name() string {
	return "DISABLED_" + p.inner.Name()
}

func (p disabledPairingPrecompile) RequiredGas(input []byte) uint64 {
	return p.inner.RequiredGas(input)
}

func (disabledPairingPrecompile) Run([]byte) ([]byte, error) {
	return nil, ErrPairingPrecompileDisabled
}

// disablePairingPrecompiles replaces every BN254 and BLS12-381 precompile
// present in precompiles with disabledPairingPrecompile, and reports whether
// it replaced any. An address missing from the table (e.g. 0x0b-0x11 before
// EIP-2537 is active) is left missing, so the sunset never activates a
// precompile or changes the active precompile address list.
func disablePairingPrecompiles(precompiles vm.PrecompiledContracts) bool {
	var replaced bool
	for _, addr := range _pairingPrecompileAddrs {
		inner, ok := precompiles[addr]
		if !ok {
			continue
		}
		precompiles[addr] = disabledPairingPrecompile{inner: inner}
		replaced = true
	}
	return replaced
}
