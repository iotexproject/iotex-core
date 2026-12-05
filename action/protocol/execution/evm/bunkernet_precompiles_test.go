// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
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

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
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
