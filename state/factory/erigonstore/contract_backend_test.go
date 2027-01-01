package erigonstore

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethvm "github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	iotexevm "github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// emptyStateReader is a state with no accounts.
type emptyStateReader struct{}

func (emptyStateReader) ReadAccountData(erigonComm.Address) (*accounts.Account, error) {
	return nil, nil
}
func (emptyStateReader) ReadAccountStorage(erigonComm.Address, uint64, *erigonComm.Hash) ([]byte, error) {
	return nil, nil
}
func (emptyStateReader) ReadAccountCode(erigonComm.Address, uint64, erigonComm.Hash) ([]byte, error) {
	return nil, nil
}
func (emptyStateReader) ReadAccountCodeSize(erigonComm.Address, uint64, erigonComm.Hash) (int, error) {
	return 0, nil
}
func (emptyStateReader) ReadAccountIncarnation(erigonComm.Address) (uint64, error) {
	return 0, nil
}

func validKZGPointEvalInput(tb testing.TB) []byte {
	tb.Helper()
	// a valid proof for the zero polynomial evaluated at zero
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	require.NoError(tb, err)
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	require.NoError(tb, err)
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	input := append(append(append(append([]byte{}, versionedHash[:]...), point[:]...), claim[:]...), commitment[:]...)
	return append(input, proof[:]...)
}

func TestContractBackendKZGSunset(t *testing.T) {
	input := validKZGPointEvalInput(t)

	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.AtlanticBlockHeight = 6
	from := identityset.Address(27)
	for _, height := range []uint64{5, 6} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			r := require.New(t)
			var reader emptyStateReader
			backend := NewContractBackend(erigonstate.New(reader), reader, height,
				time.Unix(g.Timestamp, 0).Add(time.Duration(height)*time.Second), from, &g, 4689, true)
			msg := &ethereum.CallMsg{
				From:  kzgPrecompileAddr, // any sender
				To:    &kzgPrecompileAddr,
				Data:  input,
				Gas:   100000,
				Value: big.NewInt(0),
			}
			ret, callErr := backend.Call(msg)
			handleErr := backend.Handle(msg)
			_, deployErr := backend.Deploy(msg)
			if height < 6 {
				// before the sunset the real precompile verifies the proof
				r.NoError(callErr)
				r.Len(ret, 64)
				r.NoError(handleErr)
				r.NotErrorIs(deployErr, iotexevm.ErrKZGPrecompileDisabled)
				return
			}
			r.ErrorIs(callErr, iotexevm.ErrKZGPrecompileDisabled)
			r.Nil(ret)
			r.ErrorIs(handleErr, iotexevm.ErrKZGPrecompileDisabled)
			r.ErrorIs(deployErr, iotexevm.ErrKZGPrecompileDisabled)
			// other targets are unaffected
			to := common.BytesToAddress(identityset.Address(28).Bytes())
			msg.To = &to
			r.NoError(backend.Handle(msg))
		})
	}
}

func TestContractBackendPairingSunset(t *testing.T) {
	// BN254 G1 generator (1, 2)
	g1 := append(common.LeftPadBytes([]byte{1}, 32), common.LeftPadBytes([]byte{2}, 32)...)
	vectors := []struct {
		addr  byte
		input []byte
	}{
		{0x06, append(append([]byte{}, g1...), make([]byte, 64)...)},
		{0x07, append(append([]byte{}, g1...), common.LeftPadBytes([]byte{2}, 32)...)},
		{0x08, make([]byte, 192)},
		{0x0b, make([]byte, 256)},
		{0x0c, make([]byte, 160)},
		{0x0d, make([]byte, 512)},
		{0x0e, make([]byte, 288)},
		{0x0f, make([]byte, 384)},
		{0x10, make([]byte, 64)},
		{0x11, make([]byte, 128)},
	}
	// the BN254 precompiles the backend's EVM runs before the sunset
	bn254 := gethvm.ActivePrecompiledContracts(params.Rules{IsByzantium: true, IsIstanbul: true})

	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.AtlanticBlockHeight = 6
	from := identityset.Address(27)
	for _, height := range []uint64{5, 6} {
		for _, v := range vectors {
			t.Run(fmt.Sprintf("%d/%#x", height, v.addr), func(t *testing.T) {
				r := require.New(t)
				to := common.BytesToAddress([]byte{v.addr})
				r.True(iotexevm.IsPairingPrecompile(to))
				var reader emptyStateReader
				backend := NewContractBackend(erigonstate.New(reader), reader, height,
					time.Unix(g.Timestamp, 0).Add(time.Duration(height)*time.Second), from, &g, 4689, true)
				msg := &ethereum.CallMsg{
					From:  to, // any sender
					To:    &to,
					Data:  v.input,
					Gas:   1_000_000,
					Value: big.NewInt(0),
				}
				ret, callErr := backend.Call(msg)
				handleErr := backend.Handle(msg)
				_, deployErr := backend.Deploy(msg)
				if height < 6 {
					r.NoError(callErr)
					r.NoError(handleErr)
					r.NotErrorIs(deployErr, iotexevm.ErrPairingPrecompileDisabled)
					if p, ok := bn254[to]; ok {
						// the real precompile runs
						want, err := p.Run(v.input)
						r.NoError(err)
						r.Equal(want, ret)
					}
					return
				}
				r.ErrorIs(callErr, iotexevm.ErrPairingPrecompileDisabled)
				r.Nil(ret)
				r.ErrorIs(handleErr, iotexevm.ErrPairingPrecompileDisabled)
				r.ErrorIs(deployErr, iotexevm.ErrPairingPrecompileDisabled)
				// the KZG sunset and other targets are unaffected
				msg.To = &kzgPrecompileAddr
				r.ErrorIs(backend.Handle(msg), iotexevm.ErrKZGPrecompileDisabled)
				other := common.BytesToAddress(identityset.Address(28).Bytes())
				msg.To = &other
				r.NoError(backend.Handle(msg))
			})
		}
	}

	// Custom genesis where Atlantic precedes Greenland, Vanuatu, Sumatra, or
	// Yap: the sunset check matches geth's vm.ActivePrecompiles(rules) schedule,
	// while unblocked calls pass through to Erigon's EVM (where BN254 exists
	// from height 0, KZG activates at CancunTime without the Sumatra merge gate,
	// and BLS12-381 is absent and executes as an empty account).
	t.Run("sunset_respects_fork_activation_heights", func(t *testing.T) {
		kzgInput := validKZGPointEvalInput(t)
		gCustom := genesis.TestDefault()
		gCustom.GreenlandBlockHeight = 10
		gCustom.IcelandBlockHeight = 12
		gCustom.OkhotskBlockHeight = 14
		gCustom.RedseaBlockHeight = 16
		gCustom.VanuatuBlockHeight = 18
		gCustom.SumatraBlockHeight = 20
		gCustom.YapBlockHeight = 30
		gCustom.AtlanticBlockHeight = 1

		cases := []struct {
			name          string
			height        uint64
			wantBN254     bool
			wantKZG       bool
			wantBLS       bool
			wantErigonKZG bool
		}{
			{"pre_greenland", 5, false, false, false, false},
			{"greenland_to_pre_vanuatu", 10, true, false, false, false},
			{"vanuatu_before_sumatra", 19, true, false, false, true},
			{"sumatra_and_vanuatu_to_pre_yap", 20, true, true, false, true},
			{"post_yap", 30, true, true, true, true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				var reader emptyStateReader
				backend := NewContractBackend(erigonstate.New(reader), reader, tc.height,
					time.Unix(gCustom.Timestamp, 0).Add(time.Duration(tc.height)*time.Second), from, &gCustom, 4689, true)

				for _, v := range vectors {
					to := common.BytesToAddress([]byte{v.addr})
					msg := &ethereum.CallMsg{From: to, To: &to, Data: v.input, Gas: 1_000_000, Value: big.NewInt(0)}
					ret, callErr := backend.Call(msg)
					handleErr := backend.Handle(msg)
					wantDisabled := (v.addr <= 0x08 && tc.wantBN254) || (v.addr >= 0x0b && tc.wantBLS)
					if wantDisabled {
						r.ErrorIs(callErr, iotexevm.ErrPairingPrecompileDisabled, "height=%d addr=%#x", tc.height, v.addr)
						r.Nil(ret, "height=%d addr=%#x", tc.height, v.addr)
						r.ErrorIs(handleErr, iotexevm.ErrPairingPrecompileDisabled, "height=%d addr=%#x", tc.height, v.addr)
					} else {
						r.NoError(callErr, "height=%d addr=%#x", tc.height, v.addr)
						r.NoError(handleErr, "height=%d addr=%#x", tc.height, v.addr)
						if p, ok := bn254[to]; ok {
							// before Greenland, the sunset guard lets 0x06..0x08
							// through and Erigon's EVM executes BN254
							want, err := p.Run(v.input)
							r.NoError(err)
							r.Equal(want, ret, "height=%d addr=%#x", tc.height, v.addr)
						} else {
							// BLS12-381 is not in Erigon's table, so pass-through
							// executes against an empty account
							r.Empty(ret, "height=%d addr=%#x", tc.height, v.addr)
						}
					}
				}

				kzgMsg := &ethereum.CallMsg{From: kzgPrecompileAddr, To: &kzgPrecompileAddr, Data: kzgInput, Gas: 1_000_000, Value: big.NewInt(0)}
				kzgRet, kzgCallErr := backend.Call(kzgMsg)
				kzgHandleErr := backend.Handle(kzgMsg)
				if tc.wantKZG {
					r.ErrorIs(kzgCallErr, iotexevm.ErrKZGPrecompileDisabled, "height=%d addr=0x0a", tc.height)
					r.Nil(kzgRet, "height=%d addr=0x0a", tc.height)
					r.ErrorIs(kzgHandleErr, iotexevm.ErrKZGPrecompileDisabled, "height=%d addr=0x0a", tc.height)
				} else {
					r.NoError(kzgCallErr, "height=%d addr=0x0a", tc.height)
					r.NoError(kzgHandleErr, "height=%d addr=0x0a", tc.height)
					if tc.wantErigonKZG {
						// Vanuatu is active while Sumatra is not: geth has not
						// enabled Cancun yet so the sunset guard passes through,
						// and Erigon's Cancun table runs KZG point evaluation
						r.Len(kzgRet, 64, "height=%d addr=0x0a", tc.height)
					} else {
						r.Empty(kzgRet, "height=%d addr=0x0a", tc.height)
					}
				}
			})
		}
	})
}

func TestCheckPrecompileSunsetsFastPathAllocs(t *testing.T) {
	r := require.New(t)
	var reader emptyStateReader
	sysAddr := common.BytesToAddress(identityset.Address(28).Bytes())
	bn254Addr := common.BytesToAddress([]byte{0x06})
	blsAddr := common.BytesToAddress([]byte{0x0b})

	// 1. Pre-sunset (Mainnet default Atlantic = MaxUint64): even calls to
	// 0x06, 0x0a, 0x0b short-circuit on height with 0 allocations.
	gMainnet := genesis.TestDefault()
	preBackend := NewContractBackend(erigonstate.New(reader), reader, 100, time.Unix(100, 0), nil, &gMainnet, 4689, true)
	for _, to := range []*common.Address{nil, &sysAddr, &bn254Addr, &kzgPrecompileAddr, &blsAddr} {
		msg := &ethereum.CallMsg{To: to}
		allocs := testing.AllocsPerRun(100, func() {
			if err := preBackend.checkPrecompileSunsets(msg); err != nil {
				t.Fatal(err)
			}
		})
		r.Zero(allocs)
	}

	// 2. Post-sunset: system-contract calls and Deploy (To == nil) short-circuit
	// on address check before building ChainConfig, with 0 allocations.
	gPost := genesis.TestDefault()
	gPost.YapBlockHeight = 1
	gPost.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&gPost.Blockchain)
	postBackend := NewContractBackend(erigonstate.New(reader), reader, 100, time.Unix(100, 0), nil, &gPost, 4689, true)
	for _, to := range []*common.Address{nil, &sysAddr} {
		msg := &ethereum.CallMsg{To: to}
		allocs := testing.AllocsPerRun(100, func() {
			if err := postBackend.checkPrecompileSunsets(msg); err != nil {
				t.Fatal(err)
			}
		})
		r.Zero(allocs)
	}
}

func TestContractBackendSunsetErrorPropagation(t *testing.T) {
	var reader emptyStateReader
	gPost := genesis.TestDefault()
	gPost.YapBlockHeight = 1
	gPost.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&gPost.Blockchain)
	backend := NewContractBackend(erigonstate.New(reader), reader, 10, time.Unix(gPost.Timestamp+10, 0), identityset.Address(27), &gPost, 4689, true)

	t.Run("checkKZGSunset_propagates_error", func(t *testing.T) {
		r := require.New(t)
		orig := isKZGPrecompileAtHeight
		t.Cleanup(func() { isKZGPrecompileAtHeight = orig })
		wantErr := errors.New("kzg schedule lookup failed")
		isKZGPrecompileAtHeight = func(common.Address, genesis.Blockchain, uint64) (bool, error) {
			return false, wantErr
		}
		msg := &ethereum.CallMsg{From: kzgPrecompileAddr, To: &kzgPrecompileAddr, Gas: 100_000, Value: big.NewInt(0)}
		ret, callErr := backend.Call(msg)
		r.ErrorIs(callErr, wantErr)
		r.Nil(ret)
		r.ErrorIs(backend.Handle(msg), wantErr)
		_, deployErr := backend.Deploy(msg)
		r.ErrorIs(deployErr, wantErr)
	})

	t.Run("checkPairingSunset_propagates_error", func(t *testing.T) {
		r := require.New(t)
		orig := isPairingPrecompileAtHeight
		t.Cleanup(func() { isPairingPrecompileAtHeight = orig })
		wantErr := errors.New("pairing schedule lookup failed")
		isPairingPrecompileAtHeight = func(common.Address, genesis.Blockchain, uint64) (bool, error) {
			return false, wantErr
		}
		bn254Addr := common.BytesToAddress([]byte{0x06})
		msg := &ethereum.CallMsg{From: bn254Addr, To: &bn254Addr, Gas: 100_000, Value: big.NewInt(0)}
		ret, callErr := backend.Call(msg)
		r.ErrorIs(callErr, wantErr)
		r.Nil(ret)
		r.ErrorIs(backend.Handle(msg), wantErr)
		_, deployErr := backend.Deploy(msg)
		r.ErrorIs(deployErr, wantErr)
	})
}

func BenchmarkCheckPrecompileSunsets(b *testing.B) {
	var reader emptyStateReader
	sysAddr := common.BytesToAddress(identityset.Address(28).Bytes())
	bn254Addr := common.BytesToAddress([]byte{0x06})

	gPre := genesis.TestDefault()
	preBackend := NewContractBackend(erigonstate.New(reader), reader, 100, time.Unix(100, 0), nil, &gPre, 4689, true)

	gPost := genesis.TestDefault()
	gPost.YapBlockHeight = 1
	gPost.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&gPost.Blockchain)
	postBackend := NewContractBackend(erigonstate.New(reader), reader, 100, time.Unix(100, 0), nil, &gPost, 4689, true)

	b.Run("pre_sunset_pairing_addr", func(b *testing.B) {
		msg := &ethereum.CallMsg{To: &bn254Addr}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = preBackend.checkPrecompileSunsets(msg)
		}
	})
	b.Run("pre_sunset_kzg_addr", func(b *testing.B) {
		msg := &ethereum.CallMsg{To: &kzgPrecompileAddr}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = preBackend.checkPrecompileSunsets(msg)
		}
	})
	b.Run("post_sunset_system_contract", func(b *testing.B) {
		msg := &ethereum.CallMsg{To: &sysAddr}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = postBackend.checkPrecompileSunsets(msg)
		}
	})
	b.Run("post_sunset_nil_to", func(b *testing.B) {
		msg := &ethereum.CallMsg{}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = postBackend.checkPrecompileSunsets(msg)
		}
	})
}

type testStateReader struct {
	erigonstate.StateReader
	accounts       map[erigonComm.Address]*accounts.Account
	accountErr     error
	storageErr     error
	codeErr        error
	incarnationErr error
}

func (r *testStateReader) ReadAccountData(addr erigonComm.Address) (*accounts.Account, error) {
	return r.accounts[addr], r.accountErr
}

func (r *testStateReader) ReadAccountStorage(erigonComm.Address, uint64, *erigonComm.Hash) ([]byte, error) {
	return nil, r.storageErr
}

func (r *testStateReader) ReadAccountCode(erigonComm.Address, uint64, erigonComm.Hash) ([]byte, error) {
	return nil, r.codeErr
}

func (r *testStateReader) ReadAccountCodeSize(erigonComm.Address, uint64, erigonComm.Hash) (int, error) {
	return 0, r.codeErr
}

func (r *testStateReader) ReadAccountIncarnation(erigonComm.Address) (uint64, error) {
	return 0, r.incarnationErr
}

func TestContractBackendReadErrors(t *testing.T) {
	readErr := errors.New("state read error")
	addr := common.Address{19: 0x80}
	for _, source := range []string{"account", "storage", "code"} {
		for _, operation := range []string{"StorageAt", "Call", "Handle"} {
			if source == "code" && operation == "StorageAt" {
				continue
			}
			t.Run(source+"/"+operation, func(t *testing.T) {
				reader := &testStateReader{accounts: map[erigonComm.Address]*accounts.Account{
					erigonComm.Address(addr): {Initialised: true, CodeHash: erigonComm.Hash(crypto.Keccak256Hash([]byte{1}))},
				}}
				switch source {
				case "account":
					reader.accountErr = readErr
				case "storage":
					reader.storageErr = readErr
				case "code":
					reader.codeErr = readErr
				}
				intra := erigonstate.New(reader)
				if source == "storage" {
					intra.SetCode(erigonComm.Address(addr), []byte{0x60, 0x00, 0x54, 0x00})
				}
				g := genesis.TestDefault()
				backend := NewContractBackend(intra, reader, 1, time.Unix(1, 0), nil, &g, 0, false)
				msg := &ethereum.CallMsg{To: &addr, Gas: 100000, Value: big.NewInt(0)}
				var err error
				switch operation {
				case "StorageAt":
					_, err = backend.StorageAt(addr, common.Hash{})
				case "Call":
					_, err = backend.Call(msg)
				case "Handle":
					err = backend.Handle(msg)
				}
				require.ErrorIs(t, err, readErr)
			})
		}
	}
}

func TestContractBackendDeployReadError(t *testing.T) {
	readErr := errors.New("state read error")
	reader := &testStateReader{accountErr: readErr}
	intra := erigonstate.New(reader)
	g := genesis.TestDefault()
	backend := NewContractBackend(intra, reader, 1, time.Unix(1, 0), nil, &g, 0, false)
	addr, err := backend.Deploy(&ethereum.CallMsg{Gas: 100000, Value: big.NewInt(0)})
	require.ErrorIs(t, err, readErr)
	require.Nil(t, addr)
}

func TestIntraStateReaderErrors(t *testing.T) {
	readErr := errors.New("state read error")
	addr := erigonComm.Address{19: 1}
	codeHash := erigonComm.Hash(crypto.Keccak256Hash([]byte{1}))
	for _, operation := range []string{"account", "storage", "code", "code size"} {
		t.Run(operation, func(t *testing.T) {
			org := &testStateReader{accounts: map[erigonComm.Address]*accounts.Account{
				addr: {Initialised: true, CodeHash: codeHash, Balance: *uint256.NewInt(1)},
			}}
			intra := erigonstate.New(org)
			sr := &intraStateReader{intra: intra, org: org}
			var err error
			switch operation {
			case "account":
				intra.GetBalance(addr)
				org.accountErr = readErr
				intra.GetBalance(erigonComm.Address{19: 2})
				org.accountErr = nil
				_, err = sr.ReadAccountData(addr)
			case "storage":
				org.storageErr = readErr
				_, err = sr.ReadAccountStorage(addr, 0, &erigonComm.Hash{})
			case "code":
				org.codeErr = readErr
				_, err = sr.ReadAccountCode(addr, 0, codeHash)
			case "code size":
				org.codeErr = readErr
				_, err = sr.ReadAccountCodeSize(addr, 0, codeHash)
			}
			require.ErrorIs(t, err, readErr)
		})
	}
}
