// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	erigonaccounts "github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func loadRustRV64IMFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "pkg", "rv64im", "testdata", name+".bin"))
	require.NoError(t, err)
	return b
}

func evmAddrToIoTeX(t *testing.T, addr common.Address) address.Address {
	t.Helper()
	ioAddr, err := address.FromBytes(addr[:])
	require.NoError(t, err)
	return ioAddr
}

func fundEVMAddress(t *testing.T, sm protocol.StateManager, addr common.Address, amount *big.Int) {
	t.Helper()
	ioAddr := evmAddrToIoTeX(t, addr)
	acc, err := accountutil.LoadOrCreateAccount(sm, ioAddr)
	require.NoError(t, err)
	require.NoError(t, acc.AddBalance(amount))
	require.NoError(t, accountutil.StoreAccount(sm, ioAddr, acc))
}

func readBalance(t *testing.T, sm protocol.StateManager, addr common.Address) *big.Int {
	t.Helper()
	ioAddr := evmAddrToIoTeX(t, addr)
	acc, err := accountutil.LoadAccount(sm, ioAddr)
	if err != nil {
		return new(big.Int)
	}
	return new(big.Int).Set(acc.Balance)
}

func bunkerNetTestGenesis(forkHeight uint64) genesis.Genesis {
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	g.ToBeEnabledBlockHeight = 1
	g.BunkerNetBlockHeight = forkHeight
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.BunkerNetBlockHeight = forkHeight
	return g
}

func makeBunkerNetCtx(
	g genesis.Genesis,
	height uint64,
	caller address.Address,
	snapshotFn DelegateSnapshotFunc,
) context.Context {
	ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{
		Caller:     caller,
		ActionHash: hash.BytesToHash256([]byte{byte(height), byte(height >> 8)}),
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    height,
		BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(height) * 2500 * time.Millisecond),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1),
	})
	ctx = genesis.WithGenesisContext(ctx, g)
	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
		ChainID:      genesis.BunkerNetNativeChainID,
		EvmNetworkID: genesis.BunkerNetEVMChainID,
	})
	ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash: func(h uint64) (hash.Hash256, error) {
			return hash.BytesToHash256(crypto.Keccak256([]byte("bunkernet-block"), binary.BigEndian.AppendUint64(nil, h))), nil
		},
		GetBlockTime: func(h uint64) (time.Time, error) {
			return time.Unix(g.Timestamp, 0).Add(time.Duration(h) * 2500 * time.Millisecond), nil
		},
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	if snapshotFn != nil {
		ctx = WithDelegateSnapshot(ctx, snapshotFn)
	}
	return ctx
}

func execPrecompileTx(
	t *testing.T,
	sm protocol.StateManager,
	g genesis.Genesis,
	height uint64,
	callerAddr common.Address,
	to common.Address,
	value *big.Int,
	data []byte,
	snapshotFn DelegateSnapshotFunc,
) ([]byte, *action.Receipt) {
	t.Helper()
	callerIo := evmAddrToIoTeX(t, callerAddr)
	ctx := makeBunkerNetCtx(g, height, callerIo, snapshotFn)
	if value == nil {
		value = big.NewInt(0)
	}
	exec := action.NewExecution(evmAddrToIoTeX(t, to).String(), value, data)
	nonce := uint64(1)
	if acc, err := accountutil.LoadAccount(sm, callerIo); err == nil {
		nonce = acc.PendingNonceConsideringFreshAccount()
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(25_000_000).
		SetAction(exec).
		Build()

	out, receipt, err := ExecuteContract(ctx, sm, elp)
	require.NoError(t, err)
	return out, receipt
}

type noopErigonStateReader struct{}

func (noopErigonStateReader) ReadAccountData(libcommon.Address) (*erigonaccounts.Account, error) {
	return nil, nil
}
func (noopErigonStateReader) ReadAccountStorage(libcommon.Address, uint64, *libcommon.Hash) ([]byte, error) {
	return nil, nil
}
func (noopErigonStateReader) ReadAccountCode(libcommon.Address, uint64, libcommon.Hash) ([]byte, error) {
	return nil, nil
}
func (noopErigonStateReader) ReadAccountCodeSize(libcommon.Address, uint64, libcommon.Hash) (int, error) {
	return 0, nil
}
func (noopErigonStateReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

func TestBunkerNetHardforkAndFourWayWiring(t *testing.T) {
	const forkHeight = 6
	g := bunkerNetTestGenesis(forkHeight)

	// 1. Verify activePrecompileAddrs & EIP-2929 warm list parity on both StateDBAdapter and ErigonStateDBAdapter.
	for _, height := range []uint64{forkHeight - 1, forkHeight} {
		enable := g.IsBunkerNet(height)
		require.Equal(t, height == forkHeight, enable)

		cfg := *params.AllDevChainProtocolChanges
		rules := cfg.Rules(new(big.Int).SetUint64(height), true, 1)
		addrs := activePrecompileAddrs(rules, enable)

		ctrl := gomock.NewController(t)
		sm, err := initMockStateManager(ctrl)
		require.NoError(t, err)
		adapter, err := NewStateDBAdapter(sm, height, hash.ZeroHash256, EnableCancunEVMOption())
		require.NoError(t, err)
		erigonDB := NewErigonStateDBAdapter(adapter, erigonstate.New(noopErigonStateReader{}))

		origin := common.HexToAddress("0x1001")
		contract := common.HexToAddress("0x2002")
		erigonDB.Prepare(rules, origin, common.Address{}, &contract, addrs, nil)

		for _, pAddr := range bunkerNetPrecompileAddrs {
			require.Equal(t, enable, adapter.AddressInAccessList(pAddr), "StateDBAdapter warm mismatch at height %d for %s", height, pAddr)
			require.Equal(t, enable, erigonDB.intra.AddressInAccessList(libcommon.Address(pAddr)), "ErigonStateDBAdapter warm mismatch at height %d for %s", height, pAddr)
		}

		// 2. Cold vs warm STATICCALL parity via EVM bytecode calling 0x670001.finalizedBlock().
		// Contract bytecode: copies calldata to memory, calls STATICCALL(100000, 0x670001, 0, calldatasize, 0, 32),
		// stores success flag in mem[32] and return data in mem[0..32], returns 64 bytes.
		// Build minimal EVM caller calling 0x670001 via STATICCALL and DELEGATECALL.
		staticCaller := common.FromHex(
			"365f5f37" + // CALLDATASIZE, PUSH0, PUSH0, CALLDATACOPY
				"60205f" + // retSize=32, retOffset=0
				"365f" + // argSize=CALLDATASIZE, argOffset=0
				"730000000000000000000000000000000000670001" + // addr=0x670001
				"620186a0" + // gas=100000
				"fa" + // STATICCALL
				"602052" + // MSTORE(32, success)
				"60405ff3", // RETURN(0, 64)
		)
		delegateCaller := common.FromHex(
			"365f5f37" +
				"60205f" +
				"365f" +
				"730000000000000000000000000000000000670001" +
				"620186a0" +
				"f4" + // DELEGATECALL
				"5f52" + // MSTORE(0, success)
				"60205ff3", // RETURN(0, 32)
		)
		finalizedCalldata, err := bunkernet.PackRegistryCall("finalizedBlock")
		require.NoError(t, err)
		reserveCalldata, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Hash), loadRustRV64IMFixture(t, "canary_hash"), uint32(0), uint32(0), uint32(0), uint64(5_000_000), "test")
		require.NoError(t, err)

		machine := vm.NewEVM(vm.BlockContext{
			BlockNumber: new(big.Int).SetUint64(height),
			Time:        1,
			Random:      &common.Hash{},
			CanTransfer: CanTransfer,
			Transfer:    MakeTransfer,
		}, adapter, &cfg, vm.Config{})
		configurePrecompiles(context.Background(), machine, false, enable)
		adapter.CreateAccount(contract)

		// STATICCALL finalizedBlock(): verify cold vs warm EIP-2929 gas parity (#5090)
		adapter.SetCode(contract, staticCaller)
		adapter.Prepare(rules, origin, common.Address{}, &contract, addrs, nil)
		out, gasLeft1, err := machine.Call(origin, contract, finalizedCalldata, 300_000, new(uint256.Int))
		require.NoError(t, err)
		require.Len(t, out, 64)
		retVal := new(big.Int).SetBytes(out[:32]).Uint64()
		successFlag := new(big.Int).SetBytes(out[32:64]).Sign() != 0
		require.True(t, successFlag)
		if !enable {
			require.Zero(t, retVal, "pre-fork call to empty account returns zero")
		} else {
			require.Equal(t, uint64(height-1), retVal, "post-fork finalizedBlock returns height-1")
			// Repeat in same warmed context: identical gas proves 0x670001 was already warm on call 1.
			out2, gasLeft2, err2 := machine.Call(origin, contract, finalizedCalldata, 300_000, new(uint256.Int))
			require.NoError(t, err2)
			require.Equal(t, out, out2)
			require.Equal(t, 300_000-gasLeft1, 300_000-gasLeft2, "warm precompile STATICCALL gas parity")
		}

		// STATICCALL write protection post-fork
		adapter.Prepare(rules, origin, common.Address{}, &contract, addrs, nil)
		out, _, err = machine.Call(origin, contract, reserveCalldata, 300_000, new(uint256.Int))
		require.NoError(t, err)
		writeSuccess := new(big.Int).SetBytes(out[32:64]).Sign() != 0
		if !enable {
			require.True(t, writeSuccess, "pre-fork empty account does not execute registry")
		} else {
			require.False(t, writeSuccess, "post-fork mutating call via STATICCALL must fail write protection")
		}

		// DELEGATECALL rejection post-fork
		adapter.SetCode(contract, delegateCaller)
		adapter.Prepare(rules, origin, common.Address{}, &contract, addrs, nil)
		out, _, err = machine.Call(origin, contract, finalizedCalldata, 300_000, new(uint256.Int))
		require.NoError(t, err)
		delSuccess := new(big.Int).SetBytes(out).Sign() != 0
		if enable {
			require.False(t, delSuccess, "DELEGATECALL into stateful singleton 0x670001 must fail")
		}

		// 3. Verify tracer.go:newEVM & evm.go:HandleSystemContractCall wire precompiles at forkHeight.
		elp := (&action.EnvelopeBuilder{}).
			SetNonce(1).
			SetGasPrice(big.NewInt(1)).
			SetGasLimit(500_000).
			SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), finalizedCalldata)).
			Build()
		ctx := makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, origin), nil)

		tracedEVM, err := newEVM(ctx, sm, elp)
		require.NoError(t, err)
		tracedOut, _, err := tracedEVM.Call(origin, bunkernet.AddrCipherRegistry, finalizedCalldata, 100_000, new(uint256.Int))
		require.NoError(t, err)
		if !enable {
			require.Empty(t, tracedOut)
		} else {
			require.Equal(t, uint64(height-1), new(big.Int).SetBytes(tracedOut).Uint64())
		}

		sysOut, err := HandleSystemContractCall(ctx, sm, elp)
		require.NoError(t, err)
		if !enable {
			require.Empty(t, sysOut)
		} else {
			require.Equal(t, uint64(height-1), new(big.Int).SetBytes(sysOut).Uint64())
		}
	}
}

// Toy-lattice helpers for the real Rust-compiled RV64IM module.
const evmToyQ = 257

func evmToyModQ(x int) int {
	r := x % evmToyQ
	if r < 0 {
		r += evmToyQ
	}
	return r
}

func evmToyInvModQ(a int) int {
	a = evmToyModQ(a)
	res, base, exp := 1, a, evmToyQ-2
	for exp > 0 {
		if exp&1 == 1 {
			res = (res * base) % evmToyQ
		}
		base = (base * base) % evmToyQ
		exp >>= 1
	}
	return res
}

func evmToyExpandA(seedA []byte) [16][32]int {
	var A [16][32]int
	for i := 0; i < 16; i++ {
		h0 := sha256.New()
		h0.Write([]byte("TOY-A"))
		h0.Write(seedA)
		h0.Write([]byte{byte(i), 0})
		r0 := h0.Sum(nil)

		h1 := sha256.New()
		h1.Write([]byte("TOY-A"))
		h1.Write(seedA)
		h1.Write([]byte{byte(i), 1})
		r1 := h1.Sum(nil)

		for j := 0; j < 16; j++ {
			A[i][j] = int(binary.LittleEndian.Uint16(r0[2*j:2*j+2])) % evmToyQ
			A[i][16+j] = int(binary.LittleEndian.Uint16(r1[2*j:2*j+2])) % evmToyQ
		}
	}
	return A
}

func evmToyKeygenAndSign(seed []byte, digest [32]byte) (pk []byte, sig []byte) {
	seedDigest := sha256.Sum256(seed)
	seedA := seedDigest[:16]
	A := evmToyExpandA(seedA)

	var s [32]int
	for j := 0; j < 32; j++ {
		s[j] = int(seedDigest[16+(j%16)]%3) - 1
	}
	pk = make([]byte, 48)
	copy(pk[:16], seedA)
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * s[j]
		}
		binary.LittleEndian.PutUint16(pk[16+2*i:], uint16(evmToyModQ(acc)))
	}

	var y [32]int
	ySeed := sha256.Sum256(append(append([]byte(nil), seed...), digest[:]...))
	for j := 0; j < 32; j++ {
		y[j] = int(ySeed[j]%81) - 40
	}
	var wBytes [32]byte
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * y[j]
		}
		binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(evmToyModQ(acc)))
	}
	ch := sha256.New()
	ch.Write([]byte("IoTeX-ToyLattice-v1"))
	ch.Write(pk)
	ch.Write(digest[:])
	ch.Write(wBytes[:])
	c := int(ch.Sum(nil)[0]%15) + 1

	sig = make([]byte, 96)
	copy(sig[:32], wBytes[:])
	for j := 0; j < 32; j++ {
		binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(int16(y[j]+c*s[j])))
	}
	return pk, sig
}

func evmForgeToyLattice(pk []byte, digest [32]byte) []byte {
	A := evmToyExpandA(pk[:16])
	var t [16]int
	for i := 0; i < 16; i++ {
		t[i] = int(binary.LittleEndian.Uint16(pk[16+2*i:]))
	}
	for attempt := 0; attempt < 4096; attempt++ {
		var wBytes [32]byte
		var w [16]int
		for i := 0; i < 16; i++ {
			w[i] = (attempt*17 + i*31) % evmToyQ
			binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(w[i]))
		}
		ch := sha256.New()
		ch.Write([]byte("IoTeX-ToyLattice-v1"))
		ch.Write(pk)
		ch.Write(digest[:])
		ch.Write(wBytes[:])
		c := int(ch.Sum(nil)[0]%15) + 1

		var mat [16][17]int
		for i := 0; i < 16; i++ {
			for j := 0; j < 16; j++ {
				mat[i][j] = A[i][j]
			}
			mat[i][16] = evmToyModQ(w[i] + c*t[i])
		}
		rank := 0
		for col := 0; col < 16 && rank < 16; col++ {
			piv := -1
			for r := rank; r < 16; r++ {
				if mat[r][col] != 0 {
					piv = r
					break
				}
			}
			if piv == -1 {
				continue
			}
			mat[rank], mat[piv] = mat[piv], mat[rank]
			inv := evmToyInvModQ(mat[rank][col])
			for j := col; j <= 16; j++ {
				mat[rank][j] = (mat[rank][j] * inv) % evmToyQ
			}
			for r := 0; r < 16; r++ {
				if r == rank || mat[r][col] == 0 {
					continue
				}
				f := mat[r][col]
				for j := col; j <= 16; j++ {
					mat[r][j] = evmToyModQ(mat[r][j] - f*mat[rank][j])
				}
			}
			rank++
		}
		if rank < 16 {
			continue
		}
		ok := true
		var z [32]int16
		for i := 0; i < 16; i++ {
			v := mat[i][16]
			if v > evmToyQ/2 {
				v -= evmToyQ
			}
			if v < -96 || v > 96 {
				ok = false
				break
			}
			z[i] = int16(v)
		}
		if !ok {
			continue
		}
		sig := make([]byte, 96)
		copy(sig[:32], wBytes[:])
		for j := 0; j < 32; j++ {
			binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(z[j]))
		}
		return sig
	}
	return nil
}

func TestForklessCipherLifecycleAndRollingJackpotAutoQuarantine(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)

	g := bunkerNetTestGenesis(5)
	height := uint64(10)

	creator := common.HexToAddress("0x1111111111111111111111111111111111111111")
	shieldBacker := common.HexToAddress("0x2222222222222222222222222222222222222222")
	swordBacker := common.HexToAddress("0x3333333333333333333333333333333333333333")
	attacker := common.HexToAddress("0x4444444444444444444444444444444444444444")

	// Set up 24 Roll-DPoS delegates for canary registration and quarantine testing.
	var delegates [24]bunkernet.DelegateKeyInfo
	for i := 0; i < 24; i++ {
		dAddr := common.BigToAddress(big.NewInt(int64(0x9000 + i)))
		fundEVMAddress(t, sm, dAddr, unit.ConvertIotxToRau(1000))
		delegates[i] = bunkernet.DelegateKeyInfo{
			OperatorAddr: dAddr,
			AuthAlgID:    0,
			AuthPubKey:   make([]byte, 65),
		}
	}
	const epoch = uint64(1)
	setHash := bunkernet.DelegateSetHash(epoch, delegates)
	snapshotFn := func() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
		return epoch, setHash, delegates, true
	}

	fundEVMAddress(t, sm, creator, unit.ConvertIotxToRau(200_000))
	fundEVMAddress(t, sm, shieldBacker, unit.ConvertIotxToRau(10_000))
	fundEVMAddress(t, sm, swordBacker, unit.ConvertIotxToRau(10_000))
	fundEVMAddress(t, sm, attacker, unit.ConvertIotxToRau(50_000))

	latticeCode := loadRustRV64IMFixture(t, "toy_lattice")
	canaryCode := loadRustRV64IMFixture(t, "canary_hash")

	// 1. Deploy brand-new Rust-compiled RV64IM cipher modules on-chain with zero hardfork/restart.
	regLatCall, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Signature), latticeCode, uint32(48), uint32(48), uint32(96), uint64(5_000_000), "sha256:toy-lattice")
	require.NoError(t, err)
	out, receipt := execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrCipherRegistry, nil, regLatCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	latticeID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8000), latticeID)

	regHashCall, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Hash), canaryCode, uint32(0), uint32(0), uint32(0), uint64(5_000_000), "sha256:canary-hash")
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrCipherRegistry, nil, regHashCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	hashID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8001), hashID)

	// 2. Verify signatures through 0x64000B -> 0x670001 -> 0x67000C AND native 0x0012 (SLH-DSA-SHA2-192s).
	msgDigest := sha256.Sum256([]byte("IoTeX-PQ-Tx-v1-live-verification"))
	latPK, latSig := evmToyKeygenAndSign([]byte("evm-live-lattice-key"), msgDigest)
	pqLatIn, err := bunkernet.PackPQInput(latticeID, latPK, msgDigest[:], latSig)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrPQVerifier, nil, pqLatIn, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, byte(1), out[31])

	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{7}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	slhMsg := []byte("IoTeX-SLH-DSA-Anchor-Check")
	slhSig, err := slhKey.SignDeterministic(nil, slhMsg)
	require.NoError(t, err)
	pqSLHIn, err := bunkernet.PackPQInput(bunkernet.SchemeSLHDSA192s, slhKey.PublicKey().Bytes(), slhMsg, slhSig)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrPQVerifier, nil, pqSLHIn, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, byte(1), out[31])

	// 3. Open a BountyVault for toy_lattice + Shield/Sword backing + 3 failed AI attack tickets.
	lockUntil := height + 25 + bunkernet.MinLockBlocks + 1000
	cfgHash := bunkernet.ChallengeConfigHash(latticeID, creator, lockUntil, bunkernet.SigEUFCMA, latPK, nil)
	resvCall, err := bunkernet.PackVaultCall("reserveChallenge", cfgHash)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrBountyVault, nil, resvCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	anchorBlock := new(big.Int).SetBytes(out).Uint64()

	height += 25
	blockHashFn := func(h uint64) common.Hash {
		return common.BytesToHash(crypto.Keccak256([]byte("bunkernet-block"), binary.BigEndian.AppendUint64(nil, h)))
	}
	da, db := bunkernet.SelfTestDigests(uint64(genesis.BunkerNetEVMChainID), latticeID, blockHashFn(anchorBlock), latPK)
	_, sigA := evmToyKeygenAndSign([]byte("evm-live-lattice-key"), da)
	_, sigB := evmToyKeygenAndSign([]byte("evm-live-lattice-key"), db)

	createSigCall, err := bunkernet.PackVaultCall("createSignatureVault", latticeID, lockUntil, latPK, [32]byte{}, "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", anchorBlock, sigA, sigB)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(10_000), createSigCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	latVaultID := new(big.Int).SetBytes(out).Uint64()

	backShieldCall, err := bunkernet.PackVaultCall("backShield", latVaultID)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, shieldBacker, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(500), backShieldCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	backSwordCall, err := bunkernet.PackVaultCall("backSword", latVaultID)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, swordBacker, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(300), backSwordCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 3 failed AI red-team attack tickets @ 100 IOTX each (= 300 IOTX total):
	// 40% (+120 IOTX) jackpot, 40% (+120 IOTX) defender yield, 20% (+60 IOTX) burned to 0x...dEaD!
	ticketCall, err := bunkernet.PackVaultCall("submitAttackTicket", latVaultID, make([]byte, 96))
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(100), ticketCall, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
		require.Equal(t, byte(0), out[31])
	}
	require.Equal(t, unit.ConvertIotxToRau(60), readBalance(t, sm, bunkernet.AddrBurnSink))

	getVaultCall, err := bunkernet.PackVaultCall("getVault", latVaultID)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, nil, getVaultCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	unpackedVault, err := bunkernet.VaultABI.Methods["getVault"].Outputs.Unpack(out)
	require.NoError(t, err)
	vaultView := unpackedVault[0].(struct {
		VaultId                 uint64         `json:"vaultId"`
		SchemeId                uint16         `json:"schemeId"`
		Mode                    uint8          `json:"mode"`
		Status                  uint8          `json:"status"`
		Creator                 common.Address `json:"creator"`
		BountyBalance           *big.Int       `json:"bountyBalance"`
		CreatedBlock            uint64         `json:"createdBlock"`
		LockUntilBlock          uint64         `json:"lockUntilBlock"`
		PinnedCodeHash          [32]byte       `json:"pinnedCodeHash"`
		BrokenBlock             uint64         `json:"brokenBlock"`
		Winner                  common.Address `json:"winner"`
		WinnerEscrow            *big.Int       `json:"winnerEscrow"`
		QualificationCommitment [32]byte       `json:"qualificationCommitment"`
		ActiveUnrevealedCommits uint32         `json:"activeUnrevealedCommits"`
		ChallengePubKey         []byte         `json:"challengePubKey"`
		OracleCorpusRoot        [32]byte       `json:"oracleCorpusRoot"`
		TargetHash              [32]byte       `json:"targetHash"`
		SeedInputHash           [32]byte       `json:"seedInputHash"`
		CorpusURI               string         `json:"corpusURI"`
	})
	require.Equal(t, 0, unit.ConvertIotxToRau(10_120).Cmp(vaultView.BountyBalance))

	// 4. Submit REAL mathematical lattice forgery via commitBreak + revealBreak.
	target := bunkernet.TargetDigest(uint64(genesis.BunkerNetEVMChainID), bunkernet.Vault{
		VaultId:  latVaultID,
		SchemeId: latticeID,
		Mode:     bunkernet.SigEUFCMA,
	}, attacker)
	forgedSig := evmForgeToyLattice(latPK, target)
	require.NotNil(t, forgedSig)

	salt := [32]byte{0x42}
	commitHash := bunkernet.CommitHash(uint64(genesis.BunkerNetEVMChainID), bunkernet.Vault{
		VaultId:  latVaultID,
		SchemeId: latticeID,
		Mode:     bunkernet.SigEUFCMA,
	}, attacker, salt, forgedSig)
	commitCall, err := bunkernet.PackVaultCall("commitBreak", latVaultID, commitHash)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, bunkernet.ClaimBond, commitCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	latCommitID := new(big.Int).SetBytes(out).Uint64()

	height += 24
	revealCall, err := bunkernet.PackVaultCall("revealBreak", latVaultID, latCommitID, salt, forgedSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, nil, revealCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 5. Open MODE_HASH_COLLISION vault on canary_hash.bin, fail 1 ticket (+20 IOTX burn), then reveal real collision -> instant same-block zero-vote auto-quarantine!
	hashSeed := []byte("IoTeX-Canary-Input-Block-0000001")
	hashLock := height + 25 + bunkernet.MinLockBlocks + 1000
	hashCfg := bunkernet.ChallengeConfigHash(hashID, creator, hashLock, bunkernet.HashCollision, nil, hashSeed)
	resvHashCall, err := bunkernet.PackVaultCall("reserveChallenge", hashCfg)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrBountyVault, nil, resvHashCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	hashAnchor := new(big.Int).SetBytes(out).Uint64()

	height += 25
	createHashCall, err := bunkernet.PackVaultCall("createHashVault", hashID, uint8(bunkernet.HashCollision), hashLock, hashAnchor, hashSeed, "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, creator, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(10_000), createHashCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	hashVaultID := new(big.Int).SetBytes(out).Uint64()

	badHashTicket, err := bunkernet.PackVaultCall("submitAttackTicket", hashVaultID, []byte("not-a-collision"))
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(100), badHashTicket, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, byte(0), out[31])
	require.Equal(t, unit.ConvertIotxToRau(80), readBalance(t, sm, bunkernet.AddrBurnSink))

	colProof, err := bunkernet.PackCollisionProof(hashSeed, bytes.Repeat(hashSeed, 3))
	require.NoError(t, err)
	colCommitHash := bunkernet.CommitHash(uint64(genesis.BunkerNetEVMChainID), bunkernet.Vault{
		VaultId:  hashVaultID,
		SchemeId: hashID,
		Mode:     bunkernet.HashCollision,
	}, attacker, salt, colProof)
	colCommitCall, err := bunkernet.PackVaultCall("commitBreak", hashVaultID, colCommitHash)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, bunkernet.ClaimBond, colCommitCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	colCommitID := new(big.Int).SetBytes(out).Uint64()

	height += 24
	colRevealCall, err := bunkernet.PackVaultCall("revealBreak", hashVaultID, colCommitID, salt, colProof)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, nil, colRevealCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Verify hashID transitioned to TIER_3_QUARANTINED automatically in that exact tx!
	getSchemeCall, err := bunkernet.PackRegistryCall("getScheme", hashID)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrCipherRegistry, nil, getSchemeCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	hashSchemeVals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(out)
	require.NoError(t, err)
	hashScheme := hashSchemeVals[0].(struct {
		SchemeId         uint16         `json:"schemeId"`
		Kind             uint8          `json:"kind"`
		Tier             uint8          `json:"tier"`
		CodeHash         [32]byte       `json:"codeHash"`
		PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
		PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
		SigMaxBytes      uint32         `json:"sigMaxBytes"`
		MaxVerifyGas     uint64         `json:"maxVerifyGas"`
		Registrant       common.Address `json:"registrant"`
		RegisteredBlock  uint64         `json:"registeredBlock"`
		TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
		MetadataURI      string         `json:"metadataURI"`
	})
	require.Equal(t, uint8(bunkernet.Tier3Quarantined), hashScheme.Tier)

	// 6. Trigger 8/24 delegate canary break on toy_lattice via ExecuteContract -> instant zero-vote TIER_3_QUARANTINED!
	var canaryPKs [8][]byte
	var canarySeeds [8][]byte
	for i := uint64(0); i < 8; i++ {
		canarySeeds[i] = []byte{byte(0xa0 + i), 1, 2, 3}
		pk, _ := evmToyKeygenAndSign(canarySeeds[i], [32]byte{})
		canaryPKs[i] = pk
		reg0, err := bunkernet.PackCanaryRegistration(0, epoch, i, pk, 0, nil, nil)
		require.NoError(t, err)
		call0, err := bunkernet.PackRegistryCall("registerDelegateCanaryKey", latticeID, reg0)
		require.NoError(t, err)
		_, receipt = execPrecompileTx(t, sm, g, height, delegates[i].OperatorAddr, bunkernet.AddrCipherRegistry, nil, call0, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	}
	canaryAnchor := height + 24
	height += 25
	for i := uint64(0); i < 8; i++ {
		cda, cdb := bunkernet.SelfTestDigests(uint64(genesis.BunkerNetEVMChainID), latticeID, blockHashFn(canaryAnchor), canaryPKs[i])
		_, csa := evmToyKeygenAndSign(canarySeeds[i], cda)
		_, csb := evmToyKeygenAndSign(canarySeeds[i], cdb)
		reg1, err := bunkernet.PackCanaryRegistration(1, epoch, i, canaryPKs[i], canaryAnchor, csa, csb)
		require.NoError(t, err)
		call1, err := bunkernet.PackRegistryCall("registerDelegateCanaryKey", latticeID, reg1)
		require.NoError(t, err)
		_, receipt = execPrecompileTx(t, sm, g, height, delegates[i].OperatorAddr, bunkernet.AddrCipherRegistry, nil, call1, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

		ct := bunkernet.CanaryTarget(uint64(genesis.BunkerNetEVMChainID), bunkernet.SchemeRecord{
			SchemeId: latticeID,
			CodeHash: crypto.Keccak256Hash(latticeCode),
		}, epoch, setHash, i, attacker)
		forgedCanary := evmForgeToyLattice(canaryPKs[i], ct)
		require.NotNil(t, forgedCanary)
		cc := bunkernet.CanaryCommit(ct, salt, forgedCanary)
		cbody0, err := bunkernet.PackCanaryProof(0, epoch, i, 0, cc, [32]byte{}, nil)
		require.NoError(t, err)
		ccall0, err := bunkernet.PackRegistryCall("revealCanaryBreak", latticeID, cbody0)
		require.NoError(t, err)
		_, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrCipherRegistry, bunkernet.ClaimBond, ccall0, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

		height += 24
		cbody1, err := bunkernet.PackCanaryProof(1, epoch, i, 1, [32]byte{}, salt, forgedCanary)
		require.NoError(t, err)
		ccall1, err := bunkernet.PackRegistryCall("revealCanaryBreak", latticeID, cbody1)
		require.NoError(t, err)
		_, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrCipherRegistry, nil, ccall1, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
		height++ // keep anchor age fresh or reset per iteration; canary commit uses height
		_ = height
	}

	// Verify toy_lattice is now TIER_3_QUARANTINED in 0x670001.
	getLatCall, err := bunkernet.PackRegistryCall("getScheme", latticeID)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrCipherRegistry, nil, getLatCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	latSchemeVals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(out)
	require.NoError(t, err)
	latScheme := latSchemeVals[0].(struct {
		SchemeId         uint16         `json:"schemeId"`
		Kind             uint8          `json:"kind"`
		Tier             uint8          `json:"tier"`
		CodeHash         [32]byte       `json:"codeHash"`
		PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
		PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
		SigMaxBytes      uint32         `json:"sigMaxBytes"`
		MaxVerifyGas     uint64         `json:"maxVerifyGas"`
		Registrant       common.Address `json:"registrant"`
		RegisteredBlock  uint64         `json:"registeredBlock"`
		TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
		MetadataURI      string         `json:"metadataURI"`
	})
	require.Equal(t, uint8(bunkernet.Tier3Quarantined), latScheme.Tier)

	// 7. Subsequent 0x64000B calls on broken toy_lattice are IMMEDIATELY BLOCKED (reverted),
	// while native 0x0012 (SLH-DSA-SHA2-192s) keeps verifying smoothly!
	_, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrPQVerifier, nil, pqLatIn, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrPQVerifier, nil, pqSLHIn, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, byte(1), out[31])

	// Check exact accounting totals from 0x670002: D == B + E + U + PBond + C + P + ShieldPool + SwordPool + DefenderYield.
	totalsCall, err := bunkernet.PackVaultCall("accountingTotals")
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, attacker, bunkernet.AddrBountyVault, nil, totalsCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	totalsVals, err := bunkernet.VaultABI.Methods["accountingTotals"].Outputs.Unpack(out)
	require.NoError(t, err)
	totalD := totalsVals[0].(*big.Int)
	sumLiab := new(big.Int)
	for i := 1; i < len(totalsVals); i++ {
		sumLiab.Add(sumLiab, totalsVals[i].(*big.Int))
	}
	require.Equal(t, 0, totalD.Cmp(sumLiab), "conservation mismatch: D=%s sum=%s", totalD, sumLiab)
}

type testRolldposProto struct{}

func (testRolldposProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (testRolldposProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (testRolldposProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (testRolldposProto) CreatePreStates(context.Context, protocol.StateManager) error { return nil }
func (testRolldposProto) CreatePostStates(context.Context, protocol.StateManager) error {
	return nil
}
func (testRolldposProto) Name() string                           { return "rolldpos" }
func (testRolldposProto) Register(*protocol.Registry) error      { return nil }
func (testRolldposProto) ForceRegister(*protocol.Registry) error { return nil }
func (testRolldposProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (testRolldposProto) GetEpochNum(h uint64) uint64 { return h/360 + 1 }

type testPollProto struct {
	cands state.CandidateList
}

func (testPollProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (testPollProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (testPollProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (testPollProto) CreatePreStates(context.Context, protocol.StateManager) error  { return nil }
func (testPollProto) CreatePostStates(context.Context, protocol.StateManager) error { return nil }
func (testPollProto) Name() string                                                  { return "poll" }
func (testPollProto) Register(*protocol.Registry) error                             { return nil }
func (testPollProto) ForceRegister(*protocol.Registry) error                        { return nil }
func (testPollProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p testPollProto) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}
func (p testPollProto) NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}

type testStakingProto struct {
	guards map[[20]byte][]byte
}

func (testStakingProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (testStakingProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (testStakingProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (testStakingProto) CreatePreStates(context.Context, protocol.StateManager) error  { return nil }
func (testStakingProto) CreatePostStates(context.Context, protocol.StateManager) error { return nil }
func (testStakingProto) Name() string                                                  { return "staking" }
func (testStakingProto) Register(*protocol.Registry) error                             { return nil }
func (testStakingProto) ForceRegister(*protocol.Registry) error                        { return nil }
func (p testStakingProto) ReadState(_ context.Context, _ protocol.StateReader, method []byte, args ...[]byte) ([]byte, uint64, error) {
	if string(method) == "CandidateGuard" && len(args) == 1 && len(args[0]) == 20 {
		var id [20]byte
		copy(id[:], args[0])
		if data, ok := p.guards[id]; ok {
			return data, 0, nil
		}
	}
	return nil, 0, state.ErrStateNotExist
}

func TestEVMZeroGasLoopRevertPreservationAndGovernance(t *testing.T) {
	const forkHeight = uint64(5)
	g := bunkerNetTestGenesis(forkHeight)
	height := forkHeight + 5

	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)

	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")
	fundEVMAddress(t, sm, caller, unit.ConvertIotxToRau(100_000))

	// 1. Register an infinite-loop RV64IM scheme (jal x0, 0).
	loopCode := []byte{0x6f, 0x00, 0x00, 0x00}
	regLoop, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Signature), loopCode, uint32(32), uint32(32), uint32(64), uint64(25_000_000), "sha256:loop")
	require.NoError(t, err)
	out, receipt := execPrecompileTx(t, sm, g, height, caller, bunkernet.AddrCipherRegistry, nil, regLoop, nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	loopID := uint16(new(big.Int).SetBytes(out).Uint64())

	// Deploy EVM caller contract that invokes target(20B) passed at bytes[0:20], gasLimit passed
	// at bytes[20:28], calldata in bytes[28:], and returns:
	//   [0..32]   = success (0/1)
	//   [32..64]  = gasLeftAfterSubcall
	//   [64..96]  = returndatasize
	//   [96..]    = returndata bytes
	probeAddr := common.HexToAddress("0x7777777777777777777777777777777777777777")
	probeCode := common.FromHex(
		"601c3603601c5f37" + // CALLDATACOPY(mem[0], 28, CALLDATASIZE-28)
			"5f5f" + // retSize=0, retOffset=0
			"601c36035f" + // argSize=CALLDATASIZE-28, argOffset=0
			"5f" + // value=0
			"5f3560601c" + // to = CALLDATALOAD(0) >> 96
			"60143560c01c" + // gas = CALLDATALOAD(20) >> 192
			"f1" + // CALL
			"5a" + // GAS() left in parent frame
			"90" + // SWAP1: success on top, gasLeft below
			"5f52" + // mem[0] = success
			"602052" + // mem[32] = gasLeft
			"3d604052" + // mem[64] = RETURNDATASIZE
			"3d5f60603e" + // RETURNDATACOPY(96, 0, RETURNDATASIZE)
			"3d6060015ff3", // RETURN(0, 96+RETURNDATASIZE)
	)
	adapter, err := NewStateDBAdapter(sm, height, hash.ZeroHash256, EnableCancunEVMOption())
	require.NoError(t, err)
	adapter.CreateAccount(probeAddr)
	adapter.SetCode(probeAddr, probeCode)
	require.NoError(t, adapter.CommitContracts())

	packProbe := func(target common.Address, fwdGas uint64, data []byte) []byte {
		b := make([]byte, 0, 28+len(data))
		b = append(b, target[:]...)
		b = binary.BigEndian.AppendUint64(b, fwdGas)
		return append(b, data...)
	}

	// Zero-gas CALL to 0x64000B on infinite-loop module must fail fast without draining parent gas.
	pqLoopIn, err := bunkernet.PackPQInput(loopID, make([]byte, 32), bytes.Repeat([]byte{1}, 32), make([]byte, 32))
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, caller, probeAddr, nil, packProbe(bunkernet.AddrPQVerifier, 0, pqLoopIn), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Zero(t, new(big.Int).SetBytes(out[:32]).Sign(), "zero-gas CALL to PQVerifier must fail")
	require.Greater(t, new(big.Int).SetBytes(out[32:64]).Uint64(), uint64(24_000_000), "parent gas preserved")

	// Zero-gas CALL to 0x67000C sandbox on infinite-loop module also fails fast cleanly.
	sbIn, err := bunkernet.PackSandboxCall("execute", loopCode, make([]byte, 32), uint64(25_000_000))
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, caller, probeAddr, nil, packProbe(bunkernet.AddrSandbox, 0, sbIn), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Zero(t, new(big.Int).SetBytes(out[:32]).Sign(), "zero-gas CALL to Sandbox must fail")
	require.Less(t, receipt.GasConsumed, uint64(150_000))

	// Finding #12: Reverting CALL to 0x670001 must preserve unused forwarded gas and decode Error(string).
	badGetScheme, err := bunkernet.PackRegistryCall("getScheme", uint16(0x9999))
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, caller, probeAddr, nil, packProbe(bunkernet.AddrCipherRegistry, 2_000_000, badGetScheme), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Zero(t, new(big.Int).SetBytes(out[:32]).Sign())
	gasLeft := new(big.Int).SetBytes(out[32:64]).Uint64()
	require.Greater(t, gasLeft, uint64(23_500_000), "reverting precompile call must refund unused subcall gas")
	retSize := new(big.Int).SetBytes(out[64:96]).Uint64()
	require.Greater(t, retSize, uint64(68))
	reason, err := ExtractRevertMessage(out[96 : 96+retSize])
	require.NoError(t, err)
	require.Contains(t, reason, "invalid input")

	// Top-level revert sets ExecutionRevertMsg on receipt.
	_, revReceipt := execPrecompileTx(t, sm, g, height, caller, bunkernet.AddrCipherRegistry, nil, badGetScheme, nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), revReceipt.Status)
	require.Contains(t, revReceipt.ExecutionRevertMsg(), "invalid input")

	// Finding #5 + #7: Live DelegateSnapshot from protocol registry + SystemAddress governed enactment.
	sm.EXPECT().Height().Return(height, nil).AnyTimes()
	cands := make(state.CandidateList, 24)
	guards := make(map[[20]byte][]byte)
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x5a}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	for i := 0; i < 24; i++ {
		dAddr := evmAddrToIoTeX(t, common.BigToAddress(big.NewInt(int64(0xa000+i))))
		cands[i] = &state.Candidate{
			Address:  dAddr.String(),
			Identity: dAddr.String(),
			Votes:    big.NewInt(100),
		}
		if i == 0 {
			var id20 [20]byte
			copy(id20[:], dAddr.Bytes())
			gRec := candguard.Guard{
				RootAlgID:  pqcrypto.AlgSLHDSA192s,
				RootPubKey: slhKey.PublicKey().Bytes(),
				Generation: 1,
			}
			gb, serErr := gRec.Serialize()
			require.NoError(t, serErr)
			guards[id20] = gb
		}
	}
	reg := protocol.NewRegistry()
	require.NoError(t, reg.Register("rolldpos", testRolldposProto{}))
	require.NoError(t, reg.Register("poll", testPollProto{cands: cands}))
	require.NoError(t, reg.Register("staking", testStakingProto{guards: guards}))

	latticeCode := loadRustRV64IMFixture(t, "toy_lattice")
	// User cannot call enactGovernedScheme directly -> ErrExecutionReverted ("unauthorized").
	enactCall, err := bunkernet.PackRegistryCall("enactGovernedScheme", uint16(0x100), uint8(bunkernet.Signature), uint8(bunkernet.Tier2Anchor), latticeCode, uint32(48), uint32(48), uint32(96), uint64(5_000_000), height, "sha256:gov")
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, caller, bunkernet.AddrCipherRegistry, nil, enactCall, nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
	require.Contains(t, receipt.ExecutionRevertMsg(), "unauthorized")

	// SystemAddress via HandleSystemContractCall enacts scheme 0x100 cleanly.
	sysCaller := evmAddrToIoTeX(t, params.SystemAddress)
	sysCtx := protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, height, sysCaller, nil), reg))
	sysElp := (&action.EnvelopeBuilder{}).
		SetNonce(1).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), enactCall)).
		Build()
	_, err = HandleSystemContractCall(sysCtx, sm, sysElp)
	require.NoError(t, err)

	// Replaying scheme 0x100 fails; weak security floor fails.
	_, err = HandleSystemContractCall(sysCtx, sm, sysElp)
	require.Error(t, err)

	weakEnact, err := bunkernet.PackRegistryCall("enactGovernedScheme", uint16(0x101), uint8(bunkernet.Signature), uint8(bunkernet.Tier2Anchor), latticeCode, uint32(16), uint32(16), uint32(32), uint64(5_000_000), height, "sha256:weak")
	require.NoError(t, err)
	weakElp := (&action.EnvelopeBuilder{}).SetNonce(2).SetGasPrice(big.NewInt(1)).SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), weakEnact)).Build()
	_, err = HandleSystemContractCall(sysCtx, sm, weakElp)
	require.Error(t, err)

	// Production DelegateSnapshot (NO WithDelegateSnapshot override!) allows delegate[0] to register canary key on 0x100.
	del0 := common.BigToAddress(big.NewInt(0xa000))
	fundEVMAddress(t, sm, del0, unit.ConvertIotxToRau(1000))
	epoch := height/360 + 1
	pk, _ := evmToyKeygenAndSign([]byte("prod-canary"), [32]byte{})
	regCan0, err := bunkernet.PackCanaryRegistration(0, epoch, 0, pk, 0, nil, nil)
	require.NoError(t, err)
	canCall, err := bunkernet.PackRegistryCall("registerDelegateCanaryKey", uint16(0x100), regCan0)
	require.NoError(t, err)
	canCtx := protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, del0), nil), reg))
	canElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(1)).SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), canCall)).Build()
	_, canRcpt, err := ExecuteContract(canCtx, sm, canElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), canRcpt.Status)

	// Mid-epoch CandidateGuard rotation must NOT alter DelegateSetHash when frozen EpochCommittee exists.
	origFn := defaultDelegateSnapshotFunc(canCtx, sm)
	require.NotNil(t, origFn)
	origEp, origSet, origDS, origOK := origFn()
	require.True(t, origOK)
	require.Equal(t, epoch, origEp)
	require.Equal(t, uint16(bunkernet.SchemeSLHDSA192s), origDS[0].AuthAlgID)
	require.Equal(t, slhKey.PublicKey().Bytes(), origDS[0].AuthPubKey)

	// Encode canonical EpochCommitteeRecord with original slhKey for delegate[0].
	var ecRaw []byte
	ecRaw = protowire.AppendTag(ecRaw, 1, protowire.VarintType)
	ecRaw = protowire.AppendVarint(ecRaw, epoch)
	ecRaw = protowire.AppendTag(ecRaw, 2, protowire.VarintType)
	ecRaw = protowire.AppendVarint(ecRaw, 1)
	ecRaw = protowire.AppendTag(ecRaw, 3, protowire.VarintType)
	ecRaw = protowire.AppendVarint(ecRaw, 360)
	for i := 0; i < 24; i++ {
		dAddr := common.BigToAddress(big.NewInt(int64(0xa000 + i)))
		var mb []byte
		mb = protowire.AppendTag(mb, 1, protowire.BytesType)
		mb = protowire.AppendBytes(mb, dAddr[:])
		mb = protowire.AppendTag(mb, 2, protowire.BytesType)
		mb = protowire.AppendBytes(mb, dAddr[:])
		mb = protowire.AppendTag(mb, 3, protowire.BytesType)
		mb = protowire.AppendBytes(mb, dAddr[:])
		if i == 0 {
			g0, gErr := (&candguard.Guard{
				RootAlgID:  pqcrypto.AlgSLHDSA192s,
				RootPubKey: slhKey.PublicKey().Bytes(),
				Generation: 1,
			}).Serialize()
			require.NoError(t, gErr)
			mb = protowire.AppendTag(mb, 5, protowire.VarintType)
			mb = protowire.AppendVarint(mb, 1)
			mb = protowire.AppendTag(mb, 6, protowire.BytesType)
			mb = protowire.AppendBytes(mb, g0)
		}
		ecRaw = protowire.AppendTag(ecRaw, 4, protowire.BytesType)
		ecRaw = protowire.AppendBytes(ecRaw, mb)
	}
	var id0 [20]byte
	copy(id0[:], common.BigToAddress(big.NewInt(0xa000)).Bytes())
	rotKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x6b}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	rotBytes, err := (&candguard.Guard{
		RootAlgID:  pqcrypto.AlgSLHDSA192s,
		RootPubKey: rotKey.PublicKey().Bytes(),
		Generation: 2,
	}).Serialize()
	require.NoError(t, err)
	guards[id0] = rotBytes // live CandidateGuard rotated mid-epoch

	frozenReader := &epochCommitteeTestReader{StateReader: sm, key: binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch), raw: ecRaw}
	frozenFn := defaultDelegateSnapshotFunc(canCtx, frozenReader)
	require.NotNil(t, frozenFn)
	gotEp, gotSet, gotDS, gotOK := frozenFn()
	require.True(t, gotOK)
	require.Equal(t, origEp, gotEp)
	require.Equal(t, origSet, gotSet)
	require.Equal(t, slhKey.PublicKey().Bytes(), gotDS[0].AuthPubKey)

	// Erigon-backed state readers decode via systemcontracts.GenericValueContainer.
	erigonReader := &epochCommitteeTestReader{StateReader: sm, key: binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch), raw: ecRaw, erigonOnly: true}
	erigonFn := defaultDelegateSnapshotFunc(canCtx, erigonReader)
	require.NotNil(t, erigonFn)
	erigonEp, erigonSet, erigonDS, erigonOK := erigonFn()
	require.True(t, erigonOK)
	require.Equal(t, origEp, erigonEp)
	require.Equal(t, origSet, erigonSet)
	require.Equal(t, slhKey.PublicKey().Bytes(), erigonDS[0].AuthPubKey)

	// Finding #6 + #7 (EVM integration): Unprotected ECDSA committee (65B zero AuthPubKey placeholder)
	// can both enact governed anchor schemes via enactGovernedSchemeByQuorum and quarantine schemes via
	// ExecuteContract without constructing synthetic SystemAddress calls.
	smProd, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	smProd.EXPECT().Height().Return(height, nil).AnyTimes()
	fundEVMAddress(t, smProd, caller, unit.ConvertIotxToRau(100_000))
	ecdsaKeys := make([]*ecdsa.PrivateKey, 24)
	ecdsaCands := make(state.CandidateList, 24)
	for i := 0; i < 24; i++ {
		k, kErr := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 30)}, 32))
		require.NoError(t, kErr)
		ecdsaKeys[i] = k
		opIo := evmAddrToIoTeX(t, crypto.PubkeyToAddress(k.PublicKey))
		ecdsaCands[i] = &state.Candidate{Address: opIo.String(), Identity: opIo.String(), Votes: big.NewInt(100)}
	}
	prodReg := protocol.NewRegistry()
	require.NoError(t, prodReg.Register("rolldpos", testRolldposProto{}))
	require.NoError(t, prodReg.Register("poll", testPollProto{cands: ecdsaCands}))
	require.NoError(t, prodReg.Register("staking", testStakingProto{guards: map[[20]byte][]byte{}}))
	prodCtx := protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, caller), nil), prodReg))
	snapProd := defaultDelegateSnapshotFunc(prodCtx, smProd)
	require.NotNil(t, snapProd)
	prodEp, prodSet, prodDS, prodOK := snapProd()
	require.True(t, prodOK)
	require.Equal(t, uint16(0), prodDS[0].AuthAlgID)
	require.Len(t, prodDS[0].AuthPubKey, 65)

	govRec := bunkernet.SchemeRecord{
		SchemeId:         0x111,
		Kind:             bunkernet.Signature,
		Tier:             bunkernet.Tier2Anchor,
		CodeHash:         crypto.Keccak256Hash(latticeCode),
		PubKeyMinBytes:   48,
		PubKeyMaxBytes:   48,
		SigMaxBytes:      96,
		MaxVerifyGas:     5_000_000,
		TierUpdatedBlock: height,
		MetadataURI:      "sha256:prod-gov",
	}
	govDeadline := height + 10
	govDig := bunkernet.GovernedEnactDigest(uint64(genesis.BunkerNetEVMChainID), govRec, height, prodEp, prodSet, govDeadline)
	signQuorumECDSA := func(dig [32]byte) [][]byte {
		sigs := make([][]byte, 17)
		ethH := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), dig[:])
		for i := 0; i < 17; i++ {
			s, sErr := crypto.Sign(ethH, ecdsaKeys[i])
			require.NoError(t, sErr)
			s[64] += 27
			sigs[i] = append([]byte{byte(i)}, s...)
		}
		return sigs
	}
	govCall, err := bunkernet.PackRegistryCall("enactGovernedSchemeByQuorum",
		govRec.SchemeId, uint8(govRec.Kind), uint8(govRec.Tier), latticeCode,
		govRec.PubKeyMinBytes, govRec.PubKeyMaxBytes, govRec.SigMaxBytes, govRec.MaxVerifyGas,
		govRec.TierUpdatedBlock, govRec.MetadataURI, prodEp, prodSet, govDeadline, signQuorumECDSA(govDig))
	require.NoError(t, err)
	govElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(1)).SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), govCall)).Build()
	_, govRcpt, err := ExecuteContract(prodCtx, smProd, govElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), govRcpt.Status)

	// Replay is rejected with ErrExecutionReverted.
	govElp2 := (&action.EnvelopeBuilder{}).SetNonce(2).SetGasPrice(big.NewInt(1)).SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), govCall)).Build()
	_, govRcpt2, err := ExecuteContract(prodCtx, smProd, govElp2)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), govRcpt2.Status)

	// Quarantine governed scheme via unguarded ECDSA delegate quorum on EVM.
	qd := bunkernet.QuarantineDigest(uint64(genesis.BunkerNetEVMChainID), govRec, prodEp, prodSet, 0, govDeadline, [32]byte{0xaa})
	qCall, err := bunkernet.PackRegistryCall("quarantineScheme", govRec.SchemeId, prodEp, prodSet, uint64(0), govDeadline, [32]byte{0xaa}, signQuorumECDSA(qd))
	require.NoError(t, err)
	qElp := (&action.EnvelopeBuilder{}).SetNonce(3).SetGasPrice(big.NewInt(1)).SetGasLimit(5_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), qCall)).Build()
	_, qRcpt, err := ExecuteContract(prodCtx, smProd, qElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), qRcpt.Status)
	_ = rv64im.GasBase
}

type epochCommitteeTestReader struct {
	protocol.StateReader
	key        []byte
	raw        []byte
	erigonOnly bool
}

func (r *epochCommitteeTestReader) State(v any, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err == nil && cfg != nil && cfg.Namespace == state.StakingNamespace && bytes.Equal(cfg.Key, r.key) {
		if r.erigonOnly {
			gvc, ok := v.(systemcontracts.GenericValueContainer)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			return 0, gvc.Decode(systemcontracts.GenericValue{PrimaryData: r.raw})
		}
		if ds, ok := v.(state.Deserializer); ok {
			return 0, ds.Deserialize(r.raw)
		}
	}
	return r.StateReader.State(v, opts...)
}

type rawCommitteeStateBlob []byte

func (b rawCommitteeStateBlob) Serialize() ([]byte, error) {
	return b, nil
}

func buildProductionEpochCommitteeBytes(t *testing.T, epoch, startHeight, endHeight, snapshotHeight uint64, members []epochCommitteeMemberSnapshot) []byte {
	t.Helper()
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, epoch)
	if startHeight != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, startHeight)
	}
	if endHeight != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, endHeight)
	}
	for i := range members {
		mb, err := members[i].marshal()
		require.NoError(t, err)
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendBytes(b, mb)
	}
	if snapshotHeight != 0 {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, snapshotHeight)
	}
	return b
}

func TestFrozenEpochCommitteeSnapshotWithField5AndFailClosed(t *testing.T) {
	const forkHeight = uint64(5)
	g := bunkerNetTestGenesis(forkHeight)
	height := forkHeight + 5
	epoch := height/360 + 1
	snapshotHeight := height - 1 // nonzero -> serialized by staking as protobuf field 5

	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	sm.EXPECT().Height().Return(height, nil).AnyTimes()

	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")
	fundEVMAddress(t, sm, caller, unit.ConvertIotxToRau(100_000))

	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x41}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	rotKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x92}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)

	ecdsaKeys := make([]*ecdsa.PrivateKey, 24)
	cands := make(state.CandidateList, 24)
	members := make([]epochCommitteeMemberSnapshot, 24)
	guards := make(map[[20]byte][]byte)
	var id0 [20]byte

	for i := 0; i < 24; i++ {
		k, kErr := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 50)}, 32))
		require.NoError(t, kErr)
		ecdsaKeys[i] = k
		op := crypto.PubkeyToAddress(k.PublicKey)
		opIo := evmAddrToIoTeX(t, op)
		cands[i] = &state.Candidate{Address: opIo.String(), Identity: opIo.String(), Votes: big.NewInt(100)}
		var addr20 [20]byte
		copy(addr20[:], op[:])
		members[i] = epochCommitteeMemberSnapshot{
			candidateID:  addr20,
			operatorAddr: addr20,
			rewardAddr:   addr20,
		}
		if i == 0 {
			id0 = addr20
			members[i].hasGuard = true
			members[i].guard = candguard.Guard{
				RootAlgID:  pqcrypto.AlgSLHDSA192s,
				RootPubKey: slhKey.PublicKey().Bytes(),
				Generation: 1,
			}
		}
	}

	// Write production EpochCommitteeRecord bytes WITH nonzero SnapshotHeight (field 5) into state.
	ecKey := binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch)
	ecWithField5Raw := buildProductionEpochCommitteeBytes(t, epoch, 1, 360, snapshotHeight, members)
	_, err = sm.PutState(rawCommitteeStateBlob(ecWithField5Raw), protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(ecKey))
	require.NoError(t, err)

	// Mutate delegate[0]'s live CandidateGuard RootPubKey in state BEFORE BunkerNet's first ActiveDelegateSnapshot() read.
	rotBytes, err := (&candguard.Guard{
		RootAlgID:  pqcrypto.AlgSLHDSA192s,
		RootPubKey: rotKey.PublicKey().Bytes(),
		Generation: 2,
	}).Serialize()
	require.NoError(t, err)
	guards[id0] = rotBytes

	reg := protocol.NewRegistry()
	require.NoError(t, reg.Register("rolldpos", testRolldposProto{}))
	require.NoError(t, reg.Register("poll", testPollProto{cands: cands}))
	require.NoError(t, reg.Register("staking", testStakingProto{guards: guards}))
	ctx := protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, caller), nil), reg))

	// (a) defaultDelegateSnapshotFunc must decode field 5 and return the FROZEN RootPubKey (not rotKey).
	snapFn := defaultDelegateSnapshotFunc(ctx, sm)
	require.NotNil(t, snapFn)
	gotEp, gotSet, gotDS, gotOK := snapFn()
	require.True(t, gotOK)
	require.Equal(t, epoch, gotEp)
	require.Equal(t, uint16(bunkernet.SchemeSLHDSA192s), gotDS[0].AuthAlgID)
	require.Equal(t, slhKey.PublicKey().Bytes(), gotDS[0].AuthPubKey)
	require.NotEqual(t, rotKey.PublicKey().Bytes(), gotDS[0].AuthPubKey)

	// Erigon GenericValueContainer path must decode the exact same field-5 frozen record.
	erigonReader := &epochCommitteeTestReader{StateReader: sm, key: ecKey, raw: ecWithField5Raw, erigonOnly: true}
	erigonFn := defaultDelegateSnapshotFunc(ctx, erigonReader)
	require.NotNil(t, erigonFn)
	eEp, eSet, eDS, eOK := erigonFn()
	require.True(t, eOK)
	require.Equal(t, gotEp, eEp)
	require.Equal(t, gotSet, eSet)
	require.Equal(t, slhKey.PublicKey().Bytes(), eDS[0].AuthPubKey)

	// End-to-end BunkerNet precompile read: ExecuteContract with rotKey at slot 0 MUST fail while slhKey MUST succeed.
	latticeCode := loadRustRV64IMFixture(t, "toy_lattice")
	govRec := bunkernet.SchemeRecord{
		SchemeId:         0x125,
		Kind:             bunkernet.Signature,
		Tier:             bunkernet.Tier2Anchor,
		CodeHash:         crypto.Keccak256Hash(latticeCode),
		PubKeyMinBytes:   48,
		PubKeyMaxBytes:   48,
		SigMaxBytes:      96,
		MaxVerifyGas:     5_000_000,
		TierUpdatedBlock: height,
		MetadataURI:      "sha256:frozen-field5",
	}
	deadline := height + 10
	govDig := bunkernet.GovernedEnactDigest(uint64(genesis.BunkerNetEVMChainID), govRec, height, gotEp, gotSet, deadline)
	buildQuorumSigs := func(slot0Signer *signer.PrivateKey) [][]byte {
		sigs := make([][]byte, 17)
		s0, sErr := slot0Signer.Sign([]byte("IoTeX-PQ-Quarantine-v1"), govDig[:])
		require.NoError(t, sErr)
		sigs[0] = append([]byte{0}, s0...)
		ethH := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), govDig[:])
		for i := 1; i < 17; i++ {
			s, ecErr := crypto.Sign(ethH, ecdsaKeys[i])
			require.NoError(t, ecErr)
			s[64] += 27
			sigs[i] = append([]byte{byte(i)}, s...)
		}
		return sigs
	}

	rotCall, err := bunkernet.PackRegistryCall("enactGovernedSchemeByQuorum",
		govRec.SchemeId, uint8(govRec.Kind), uint8(govRec.Tier), latticeCode,
		govRec.PubKeyMinBytes, govRec.PubKeyMaxBytes, govRec.SigMaxBytes, govRec.MaxVerifyGas,
		govRec.TierUpdatedBlock, govRec.MetadataURI, gotEp, gotSet, deadline, buildQuorumSigs(rotKey))
	require.NoError(t, err)
	rotElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(1)).SetGasLimit(25_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), rotCall)).Build()
	_, rotRcpt, err := ExecuteContract(ctx, sm, rotElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rotRcpt.Status)

	frozenCall, err := bunkernet.PackRegistryCall("enactGovernedSchemeByQuorum",
		govRec.SchemeId, uint8(govRec.Kind), uint8(govRec.Tier), latticeCode,
		govRec.PubKeyMinBytes, govRec.PubKeyMaxBytes, govRec.SigMaxBytes, govRec.MaxVerifyGas,
		govRec.TierUpdatedBlock, govRec.MetadataURI, gotEp, gotSet, deadline, buildQuorumSigs(slhKey))
	require.NoError(t, err)
	frozenElp := (&action.EnvelopeBuilder{}).SetNonce(2).SetGasPrice(big.NewInt(1)).SetGasLimit(25_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), frozenCall)).Build()
	_, frozenRcpt, err := ExecuteContract(ctx, sm, frozenElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), frozenRcpt.Status)

	// (b) A corrupted, non-canonical, or undersized frozen snapshot record MUST fail closed (ok == false)
	// instead of silently falling back to live CandidateGuard keys.
	explicitZeroField5 := append(buildProductionEpochCommitteeBytes(t, epoch, 1, 360, 0, members), protowire.AppendTag(nil, 5, protowire.VarintType)...)
	explicitZeroField5 = protowire.AppendVarint(explicitZeroField5, 0)
	invalidField6 := append(buildProductionEpochCommitteeBytes(t, epoch, 1, 360, snapshotHeight, members), protowire.AppendTag(nil, 6, protowire.VarintType)...)
	invalidField6 = protowire.AppendVarint(invalidField6, 1)

	badPayloads := []struct {
		name string
		raw  []byte
	}{
		{"corrupt_bytes", []byte{0xff, 0x01, 0x02}},
		{"empty_record", []byte{}},
		{"non_canonical_zero_field5", explicitZeroField5},
		{"unknown_field6", invalidField6},
		{"epoch_mismatch", buildProductionEpochCommitteeBytes(t, epoch+1, 1, 360, snapshotHeight, members)},
		{"too_few_members", buildProductionEpochCommitteeBytes(t, epoch, 1, 360, snapshotHeight, members[:16])},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			badSM, smErr := initMockStateManager(ctrl)
			require.NoError(t, smErr)
			badSM.EXPECT().Height().Return(height, nil).AnyTimes()
			fundEVMAddress(t, badSM, caller, unit.ConvertIotxToRau(10_000))
			_, putErr := badSM.PutState(rawCommitteeStateBlob(tc.raw), protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(ecKey))
			require.NoError(t, putErr)

			fn := defaultDelegateSnapshotFunc(ctx, badSM)
			require.NotNil(t, fn)
			_, _, _, ok := fn()
			require.False(t, ok, "corrupted/invalid frozen snapshot must fail closed rather than using live guards")

			badErigon := &epochCommitteeTestReader{StateReader: sm, key: ecKey, raw: tc.raw, erigonOnly: true}
			eFn := defaultDelegateSnapshotFunc(ctx, badErigon)
			require.NotNil(t, eFn)
			_, _, _, eOk := eFn()
			require.False(t, eOk, "Erigon decode failure on existing frozen snapshot must fail closed")

			// Full ExecuteContract quorum call must fail closed (revert) even if live CandidateGuard matches.
			failCall, pErr := bunkernet.PackRegistryCall("enactGovernedSchemeByQuorum",
				uint16(0x126), uint8(bunkernet.Signature), uint8(bunkernet.Tier2Anchor), latticeCode,
				uint32(48), uint32(48), uint32(96), uint64(5_000_000), height, "sha256:failclosed",
				gotEp, gotSet, deadline, buildQuorumSigs(rotKey))
			require.NoError(t, pErr)
			failElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(1)).SetGasLimit(25_000_000).
				SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), failCall)).Build()
			_, failRcpt, execErr := ExecuteContract(ctx, badSM, failElp)
			require.NoError(t, execErr)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), failRcpt.Status)
		})
	}
}

func TestEVMPQVerifierMalformedRepeatedStaticCalls(t *testing.T) {
	const forkHeight = uint64(5)
	g := bunkerNetTestGenesis(forkHeight)
	height := forkHeight + 5

	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	sm.EXPECT().Height().Return(height, nil).AnyTimes()

	caller := common.HexToAddress("0x2222222222222222222222222222222222222222")
	fundEVMAddress(t, sm, caller, unit.ConvertIotxToRau(100_000))

	// Contract expands zero-filled EVM memory [0..bufSize) once, then runs `count` nested
	// STATICCALLs to PQVerifier (0x64000B) forwarding `subGas`, returning (gasBefore, gasAfter, lastSuccess).
	loopProbeAddr := common.HexToAddress("0x8888888888888888888888888888888888888888")
	loopProbeCode := common.FromHex(
		"60016000350360009053" + // expand mem[0..bufSize) once via MSTORE8(bufSize-1, 0)
			"5a60003552" + // mem[bufSize] = gasBefore
			"604035" + // loop counter = calldata[64:96]
			"5b" + // loopHead (offset 0x12)
			"8015603757" + // if count == 0 jump to 0x37
			"6000600060003560006264000b602035fa" + // STATICCALL(subGas, 0x64000B, 0, bufSize, 0, 0)
			"60406000350152" + // mem[bufSize+64] = success
			"60019003601256" + // count--, jump to 0x12
			"5b" + // loopEnd (offset 0x37)
			"505a60206000350152" + // mem[bufSize+32] = gasAfter
			"6060600035f3", // RETURN(bufSize, 96)
	)
	adapter, err := NewStateDBAdapter(sm, height, hash.ZeroHash256, EnableCancunEVMOption())
	require.NoError(t, err)
	adapter.CreateAccount(loopProbeAddr)
	adapter.SetCode(loopProbeAddr, loopProbeCode)
	require.NoError(t, adapter.CommitContracts())

	packArgs := func(bufSize, subGas, count uint64) []byte {
		b := make([]byte, 96)
		binary.BigEndian.PutUint64(b[24:32], bufSize)
		binary.BigEndian.PutUint64(b[56:64], subGas)
		binary.BigEndian.PutUint64(b[88:96], count)
		return b
	}

	// Compare 1 vs 8 repeated 192 KiB zero-filled malformed STATICCALLs forwarding 50M gas.
	// Linear gas must be charged per call (far above flat 2,500 GasBase), and calls fail cleanly.
	const buf192K = uint64(192 << 10)
	out1, rcpt1 := execPrecompileTx(t, sm, g, height, caller, loopProbeAddr, nil, packArgs(buf192K, 50_000_000, 1), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt1.Status)
	require.Zero(t, new(big.Int).SetBytes(out1[64:96]).Sign())
	delta1 := new(big.Int).SetBytes(out1[:32]).Uint64() - new(big.Int).SetBytes(out1[32:64]).Uint64()

	out8, rcpt8 := execPrecompileTx(t, sm, g, height, caller, loopProbeAddr, nil, packArgs(buf192K, 50_000_000, 8), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt8.Status)
	require.Zero(t, new(big.Int).SetBytes(out8[64:96]).Sign())
	delta8 := new(big.Int).SetBytes(out8[:32]).Uint64() - new(big.Int).SetBytes(out8[32:64]).Uint64()
	perCall192K := (delta8 - delta1) / 7
	require.Greater(t, perCall192K, uint64(70_000), "192 KiB malformed STATICCALL must charge proportional word gas, not 2,500")

	// Repeated 1 MiB oversized malformed STATICCALLs forwarding only 50,000 gas trigger OOG immediately
	// and consume all 50,000 forwarded gas per call without hashing 1 MiB.
	const buf1M = uint64(1 << 20)
	out1M1, rcpt1M1 := execPrecompileTx(t, sm, g, height, caller, loopProbeAddr, nil, packArgs(buf1M, 50_000, 1), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt1M1.Status)
	require.Zero(t, new(big.Int).SetBytes(out1M1[64:96]).Sign())
	delta1M1 := new(big.Int).SetBytes(out1M1[:32]).Uint64() - new(big.Int).SetBytes(out1M1[32:64]).Uint64()

	out1M8, rcpt1M8 := execPrecompileTx(t, sm, g, height, caller, loopProbeAddr, nil, packArgs(buf1M, 50_000, 8), nil)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt1M8.Status)
	require.Zero(t, new(big.Int).SetBytes(out1M8[64:96]).Sign())
	delta1M8 := new(big.Int).SetBytes(out1M8[:32]).Uint64() - new(big.Int).SetBytes(out1M8[32:64]).Uint64()
	perCall1M := (delta1M8 - delta1M1) / 7
	require.GreaterOrEqual(t, perCall1M, uint64(50_000), "undersized oversized STATICCALL must consume all forwarded gas via OOG")
}

func TestEVMDegradedCommitteeSnapshotQuarantineAndVeto(t *testing.T) {
	const forkHeight = uint64(5)
	g := bunkerNetTestGenesis(forkHeight)

	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x77}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)

	makeDelegates := func(t *testing.T, count int) ([]*ecdsa.PrivateKey, state.CandidateList, []epochCommitteeMemberSnapshot, map[[20]byte][]byte) {
		t.Helper()
		keys := make([]*ecdsa.PrivateKey, count)
		cands := make(state.CandidateList, count)
		members := make([]epochCommitteeMemberSnapshot, count)
		guards := make(map[[20]byte][]byte)
		for i := 0; i < count; i++ {
			k, kErr := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 80)}, 32))
			require.NoError(t, kErr)
			keys[i] = k
			op := crypto.PubkeyToAddress(k.PublicKey)
			opIo := evmAddrToIoTeX(t, op)
			cands[i] = &state.Candidate{Address: opIo.String(), Identity: opIo.String(), Votes: big.NewInt(100)}
			var addr20 [20]byte
			copy(addr20[:], op[:])
			members[i] = epochCommitteeMemberSnapshot{
				candidateID:  addr20,
				operatorAddr: addr20,
				rewardAddr:   addr20,
			}
			if i == 0 {
				guard := candguard.Guard{
					RootAlgID:  pqcrypto.AlgSLHDSA192s,
					RootPubKey: slhKey.PublicKey().Bytes(),
					Generation: 1,
				}
				gb, serErr := guard.Serialize()
				require.NoError(t, serErr)
				guards[addr20] = gb
				members[i].hasGuard = true
				members[i].guard = guard
			}
		}
		return keys, cands, members, guards
	}

	buildMixedQuorum := func(t *testing.T, keys []*ecdsa.PrivateKey, dig [32]byte, overrideIdx int, overrideSlot byte) [][]byte {
		t.Helper()
		sigs := make([][]byte, bunkernet.CircuitBreakerQuorum)
		s0, sErr := slhKey.Sign([]byte("IoTeX-PQ-Quarantine-v1"), dig[:])
		require.NoError(t, sErr)
		sigs[0] = append([]byte{0}, s0...)
		ethH := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), dig[:])
		for i := 1; i < bunkernet.CircuitBreakerQuorum; i++ {
			sig, ecErr := crypto.Sign(ethH, keys[i])
			require.NoError(t, ecErr)
			sig[64] += 27
			slot := byte(i)
			if i == overrideIdx {
				slot = overrideSlot
			}
			sigs[i] = append([]byte{slot}, sig...)
		}
		return sigs
	}

	canaryCode := loadRustRV64IMFixture(t, "canary_hash")

	// (a) Test BOTH frozen EpochCommitteeRecord and live poll fallback with degraded 19-of-24 committees
	// (both 19-element short lists and 24-slot arrays with 5 empty/nil slots).
	for _, tc := range []struct {
		name     string
		frozen   bool
		padded24 bool
	}{
		{"poll_fallback_19_of_24", false, false},
		{"poll_fallback_24_with_5_nil_slots", false, true},
		{"frozen_committee_19_of_24", true, false},
		{"frozen_committee_24_with_5_zero_slots", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			sm, smErr := initMockStateManager(ctrl)
			require.NoError(t, smErr)

			height := forkHeight + 5
			sm.EXPECT().Height().Return(height, nil).AnyTimes()

			creator := common.HexToAddress("0x1111111111111111111111111111111111111111")
			attacker := common.HexToAddress("0x4444444444444444444444444444444444444444")
			fundEVMAddress(t, sm, creator, new(big.Int).Add(bunkernet.ExposureCapRau, unit.ConvertIotxToRau(100_000)))
			fundEVMAddress(t, sm, attacker, unit.ConvertIotxToRau(50_000))

			keys, cands, members, guards := makeDelegates(t, 19)
			if tc.padded24 {
				paddedCands := make(state.CandidateList, bunkernet.ActiveDelegateCount)
				copy(paddedCands, cands)
				cands = paddedCands

				paddedMembers := make([]epochCommitteeMemberSnapshot, bunkernet.ActiveDelegateCount)
				copy(paddedMembers, members)
				members = paddedMembers
			}
			reg := protocol.NewRegistry()
			require.NoError(t, reg.Register("rolldpos", testRolldposProto{}))
			require.NoError(t, reg.Register("poll", testPollProto{cands: cands}))
			require.NoError(t, reg.Register("staking", testStakingProto{guards: guards}))

			// Register canary_hash, qualify a HashCollision vault, mature GraduationMinBlocks, and proposePromotion.
			baseCtx := func(caller common.Address, h uint64) context.Context {
				return protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, h, evmAddrToIoTeX(t, caller), nil), reg))
			}
			execWithReg := func(caller common.Address, h uint64, to common.Address, val *big.Int, data []byte) ([]byte, *action.Receipt) {
				callerIo := evmAddrToIoTeX(t, caller)
				acc, accErr := accountutil.LoadAccount(sm, callerIo)
				nonce := uint64(1)
				if accErr == nil {
					nonce = acc.PendingNonceConsideringFreshAccount()
				}
				if val == nil {
					val = big.NewInt(0)
				}
				elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).SetGasPrice(big.NewInt(1)).SetGasLimit(25_000_000).
					SetAction(action.NewExecution(evmAddrToIoTeX(t, to).String(), val, data)).Build()
				out, rcpt, exErr := ExecuteContract(baseCtx(caller, h), sm, elp)
				require.NoError(t, exErr)
				return out, rcpt
			}

			regHashCall, pErr := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Hash), canaryCode, uint32(0), uint32(0), uint32(0), uint64(5_000_000), "sha256:degraded")
			require.NoError(t, pErr)
			out, rcpt := execWithReg(creator, height, bunkernet.AddrCipherRegistry, nil, regHashCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
			hashID := uint16(new(big.Int).SetBytes(out).Uint64())

			lockUntil := height + 25 + bunkernet.GraduationMinBlocks + 2*bunkernet.OptimisticPromotionWindow + 1000
			seed := []byte("IoTeX-Canary-Input-Block-0000001")
			cfgHash := bunkernet.ChallengeConfigHash(hashID, creator, lockUntil, bunkernet.HashCollision, nil, seed)
			resvCall, pErr := bunkernet.PackVaultCall("reserveChallenge", cfgHash)
			require.NoError(t, pErr)
			out, rcpt = execWithReg(creator, height, bunkernet.AddrBountyVault, nil, resvCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
			anchorBlock := new(big.Int).SetBytes(out).Uint64()

			height += 25
			createCall, pErr := bunkernet.PackVaultCall("createHashVault", hashID, uint8(bunkernet.HashCollision), lockUntil, anchorBlock, seed, "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
			require.NoError(t, pErr)
			_, rcpt = execWithReg(creator, height, bunkernet.AddrBountyVault, bunkernet.ExposureCapRau, createCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

			height += bunkernet.GraduationMinBlocks
			propCall, pErr := bunkernet.PackRegistryCall("proposePromotion", hashID, uint8(bunkernet.Tier1Combiner), [32]byte{0x44})
			require.NoError(t, pErr)
			_, rcpt = execWithReg(creator, height, bunkernet.AddrCipherRegistry, bunkernet.PromotionBond, propCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

			epoch := height/360 + 1
			if tc.frozen {
				ecKey := binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch)
				ecRaw := buildProductionEpochCommitteeBytes(t, epoch, (epoch-1)*360+1, epoch*360, height-1, members)
				_, putErr := sm.PutState(rawCommitteeStateBlob(ecRaw), protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(ecKey))
				require.NoError(t, putErr)
			}

			snapFn := defaultDelegateSnapshotFunc(baseCtx(attacker, height), sm)
			require.NotNil(t, snapFn)
			gotEp, gotSet, gotDS, gotOK := snapFn()
			require.True(t, gotOK, "degraded 19-of-24 committee must succeed")
			require.Equal(t, epoch, gotEp)
			for i := 19; i < bunkernet.ActiveDelegateCount; i++ {
				require.Equal(t, common.Address{}, gotDS[i].OperatorAddr)
				require.Zero(t, gotDS[i].AuthAlgID)
				require.Empty(t, gotDS[i].AuthPubKey)
			}

			getSchemeCall, pErr := bunkernet.PackRegistryCall("getScheme", hashID)
			require.NoError(t, pErr)
			schemeOut, rcpt := execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, getSchemeCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
			schemeVals, pErr := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(schemeOut)
			require.NoError(t, pErr)
			codeHash := schemeVals[0].(struct {
				SchemeId         uint16         `json:"schemeId"`
				Kind             uint8          `json:"kind"`
				Tier             uint8          `json:"tier"`
				CodeHash         [32]byte       `json:"codeHash"`
				PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
				PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
				SigMaxBytes      uint32         `json:"sigMaxBytes"`
				MaxVerifyGas     uint64         `json:"maxVerifyGas"`
				Registrant       common.Address `json:"registrant"`
				RegisteredBlock  uint64         `json:"registeredBlock"`
				TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
				MetadataURI      string         `json:"metadataURI"`
			}).CodeHash

			// Reject vetoPromotion referencing empty slot 19; accept 17 active signers.
			deadline := height + 10
			report := [32]byte{0x71}
			promoEnd := height + bunkernet.OptimisticPromotionWindow
			var vetoBuf bytes.Buffer
			vetoBuf.WriteString("IoTeX-IIP67-PromotionVeto-v4")
			vetoBuf.Write(binary.BigEndian.AppendUint64(nil, uint64(genesis.BunkerNetEVMChainID)))
			vetoBuf.Write(bunkernet.AddrCipherRegistry[:])
			vetoBuf.Write(binary.BigEndian.AppendUint16(nil, hashID))
			vetoBuf.Write(codeHash[:])
			vetoBuf.Write(binary.BigEndian.AppendUint64(nil, gotEp))
			vetoBuf.Write(gotSet[:])
			vetoBuf.Write(binary.BigEndian.AppendUint64(nil, 1))
			vetoBuf.WriteByte(uint8(bunkernet.Tier1Combiner))
			buildHash := [32]byte{0x44}
			vetoBuf.Write(buildHash[:])
			vetoBuf.Write(binary.BigEndian.AppendUint64(nil, promoEnd))
			vetoBuf.Write(binary.BigEndian.AppendUint64(nil, deadline))
			vetoBuf.Write(report[:])
			vDig := sha256.Sum256(vetoBuf.Bytes())

			badVetoBody, pErr := bunkernet.PackPromotionVeto(gotEp, gotSet, deadline, report, buildMixedQuorum(t, keys, vDig, 16, 19))
			require.NoError(t, pErr)
			badVetoCall, pErr := bunkernet.PackRegistryCall("vetoPromotion", hashID, badVetoBody)
			require.NoError(t, pErr)
			_, rcpt = execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, badVetoCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status)

			goodVetoBody, pErr := bunkernet.PackPromotionVeto(gotEp, gotSet, deadline, report, buildMixedQuorum(t, keys, vDig, -1, 0))
			require.NoError(t, pErr)
			goodVetoCall, pErr := bunkernet.PackRegistryCall("vetoPromotion", hashID, goodVetoBody)
			require.NoError(t, pErr)
			_, rcpt = execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, goodVetoCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
			require.Equal(t, 0, bunkernet.PromotionBond.Cmp(readBalance(t, sm, bunkernet.AddrBurnSink)))

			// Reject quarantineScheme referencing empty slot 23; accept 17 active signers.
			qRec := bunkernet.SchemeRecord{SchemeId: hashID, CodeHash: codeHash}
			qDig := bunkernet.QuarantineDigest(uint64(genesis.BunkerNetEVMChainID), qRec, gotEp, gotSet, 0, deadline, [32]byte{0x81})

			badQCall, pErr := bunkernet.PackRegistryCall("quarantineScheme", hashID, gotEp, gotSet, uint64(0), deadline, [32]byte{0x81}, buildMixedQuorum(t, keys, qDig, 16, 23))
			require.NoError(t, pErr)
			_, rcpt = execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, badQCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status)

			goodQCall, pErr := bunkernet.PackRegistryCall("quarantineScheme", hashID, gotEp, gotSet, uint64(0), deadline, [32]byte{0x81}, buildMixedQuorum(t, keys, qDig, -1, 0))
			require.NoError(t, pErr)
			_, rcpt = execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, goodQCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

			afterOut, rcpt := execWithReg(attacker, height, bunkernet.AddrCipherRegistry, nil, getSchemeCall)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
			afterVals, pErr := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(afterOut)
			require.NoError(t, pErr)
			afterTier := afterVals[0].(struct {
				SchemeId         uint16         `json:"schemeId"`
				Kind             uint8          `json:"kind"`
				Tier             uint8          `json:"tier"`
				CodeHash         [32]byte       `json:"codeHash"`
				PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
				PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
				SigMaxBytes      uint32         `json:"sigMaxBytes"`
				MaxVerifyGas     uint64         `json:"maxVerifyGas"`
				Registrant       common.Address `json:"registrant"`
				RegisteredBlock  uint64         `json:"registeredBlock"`
				TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
				MetadataURI      string         `json:"metadataURI"`
			}).Tier
			require.Equal(t, uint8(bunkernet.Tier3Quarantined), afterTier)
		})
	}

	// (b) 16-of-24 committees (< CircuitBreakerQuorum) MUST fail closed across both paths (short slice AND 24-slot with 8 empty slots).
	for _, tc := range []struct {
		name     string
		frozen   bool
		padded24 bool
	}{
		{"poll_16_of_24", false, false},
		{"poll_24_with_8_nil_slots", false, true},
		{"frozen_16_of_24", true, false},
		{"frozen_24_with_8_zero_slots", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			sm, smErr := initMockStateManager(ctrl)
			require.NoError(t, smErr)

			height := forkHeight + 5
			epoch := height/360 + 1
			sm.EXPECT().Height().Return(height, nil).AnyTimes()
			attacker := common.HexToAddress("0x4444444444444444444444444444444444444444")
			fundEVMAddress(t, sm, attacker, unit.ConvertIotxToRau(10_000))

			keys, cands, members, guards := makeDelegates(t, 16)
			if tc.padded24 {
				paddedCands := make(state.CandidateList, bunkernet.ActiveDelegateCount)
				copy(paddedCands, cands)
				cands = paddedCands

				paddedMembers := make([]epochCommitteeMemberSnapshot, bunkernet.ActiveDelegateCount)
				copy(paddedMembers, members)
				members = paddedMembers
			}
			if tc.frozen {
				ecKey := binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch)
				ecRaw := buildProductionEpochCommitteeBytes(t, epoch, 1, 360, height-1, members)
				_, putErr := sm.PutState(rawCommitteeStateBlob(ecRaw), protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(ecKey))
				require.NoError(t, putErr)
			}

			reg := protocol.NewRegistry()
			require.NoError(t, reg.Register("rolldpos", testRolldposProto{}))
			require.NoError(t, reg.Register("poll", testPollProto{cands: cands}))
			require.NoError(t, reg.Register("staking", testStakingProto{guards: guards}))
			ctx := protocol.WithFeatureWithHeightCtx(protocol.WithRegistry(makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, attacker), nil), reg))

			snapFn := defaultDelegateSnapshotFunc(ctx, sm)
			require.NotNil(t, snapFn)
			_, _, _, ok := snapFn()
			require.False(t, ok, "committee with < 17 valid delegates must fail closed")

			// Full ExecuteContract quarantine call also fails closed (reverts).
			var synthDS [24]bunkernet.DelegateKeyInfo
			for i := 0; i < 16; i++ {
				synthDS[i] = bunkernet.DelegateKeyInfo{OperatorAddr: crypto.PubkeyToAddress(keys[i].PublicKey), AuthAlgID: 0, AuthPubKey: make([]byte, 65)}
			}
			synthSet := bunkernet.DelegateSetHash(epoch, synthDS)
			qCall, pErr := bunkernet.PackRegistryCall("quarantineScheme", bunkernet.SchemeSLHDSA192s, epoch, synthSet, uint64(0), height+10, [32]byte{1}, make([][]byte, 17))
			require.NoError(t, pErr)
			qElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(1)).SetGasLimit(25_000_000).
				SetAction(action.NewExecution(evmAddrToIoTeX(t, bunkernet.AddrCipherRegistry).String(), big.NewInt(0), qCall)).Build()
			_, qRcpt, execErr := ExecuteContract(ctx, sm, qElp)
			require.NoError(t, execErr)
			require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), qRcpt.Status)
		})
	}
}
