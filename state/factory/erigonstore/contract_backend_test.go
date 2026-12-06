package erigonstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"
	"time"

	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	erigonAcc "github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	iotexevm "github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// emptyStateReader is a state with no accounts.
type emptyStateReader struct{}

func (emptyStateReader) ReadAccountData(erigonComm.Address) (*erigonAcc.Account, error) {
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

func TestContractBackendKZGSunset(t *testing.T) {
	// a valid proof for the zero polynomial evaluated at zero
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	require.NoError(t, err)
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	require.NoError(t, err)
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	input := append(append(append(append([]byte{}, versionedHash[:]...), point[:]...), claim[:]...), commitment[:]...)
	input = append(input, proof[:]...)

	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = 6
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

func TestContractBackendBunkerNetKZGSunset(t *testing.T) {
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	require.NoError(t, err)
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	require.NoError(t, err)
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	input := append(append(append(append([]byte{}, versionedHash[:]...), point[:]...), claim[:]...), commitment[:]...)
	input = append(input, proof[:]...)

	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.BunkerNetBlockHeight = 6
	from := identityset.Address(27)
	for _, height := range []uint64{5, 6} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			r := require.New(t)
			var reader emptyStateReader
			backend := NewContractBackend(erigonstate.New(reader), reader, height,
				time.Unix(g.Timestamp, 0).Add(time.Duration(height)*time.Second), from, &g, 4689, true)
			msg := &ethereum.CallMsg{
				From:  kzgPrecompileAddr,
				To:    &kzgPrecompileAddr,
				Data:  input,
				Gas:   100000,
				Value: big.NewInt(0),
			}
			ret, callErr := backend.Call(msg)
			handleErr := backend.Handle(msg)
			_, deployErr := backend.Deploy(msg)
			if height < 6 {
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
		})
	}
}

func TestContractBackendPairingSunset(t *testing.T) {
	type precompileCase struct {
		name    string
		addr    common.Address
		input   []byte
		wantLen int
		wantErr error
	}
	cases := []precompileCase{
		{"bn254_add_0x06", common.BytesToAddress([]byte{0x06}), make([]byte, 128), 64, iotexevm.ErrBN254PrecompileDisabled},
		{"bn254_mul_0x07", common.BytesToAddress([]byte{0x07}), make([]byte, 96), 64, iotexevm.ErrBN254PrecompileDisabled},
		{"bn254_pairing_0x08", common.BytesToAddress([]byte{0x08}), make([]byte, 192), 32, iotexevm.ErrBN254PrecompileDisabled},
		{"bls_g1_add_0x0b", common.BytesToAddress([]byte{0x0b}), make([]byte, 256), 128, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_g1_msm_0x0c", common.BytesToAddress([]byte{0x0c}), make([]byte, 160), 128, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_g2_add_0x0d", common.BytesToAddress([]byte{0x0d}), make([]byte, 512), 256, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_g2_msm_0x0e", common.BytesToAddress([]byte{0x0e}), make([]byte, 288), 256, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_pairing_0x0f", common.BytesToAddress([]byte{0x0f}), make([]byte, 384), 32, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_map_g1_0x10", common.BytesToAddress([]byte{0x10}), make([]byte, 64), 128, iotexevm.ErrBLS12381PrecompileDisabled},
		{"bls_map_g2_0x11", common.BytesToAddress([]byte{0x11}), make([]byte, 128), 256, iotexevm.ErrBLS12381PrecompileDisabled},
	}

	const forkHeight = uint64(6)
	from := identityset.Address(27)
	for _, gate := range []struct {
		name  string
		setup func(*genesis.Genesis)
	}{
		{
			name: "BunkerNetBlockHeight",
			setup: func(g *genesis.Genesis) {
				g.BunkerNetBlockHeight = forkHeight
			},
		},
		{
			name: "PairingSunsetBlockHeight",
			setup: func(g *genesis.Genesis) {
				g.PairingSunsetBlockHeight = forkHeight
			},
		},
	} {
		t.Run(gate.name, func(t *testing.T) {
			g := genesis.TestDefault()
			g.VanuatuBlockHeight = 1
			g.YapBlockHeight = 1
			testutil.NormalizeGenesisHeights(&g.Blockchain)
			gate.setup(&g)

			for _, height := range []uint64{forkHeight - 1, forkHeight} {
				t.Run(fmt.Sprintf("height_%d", height), func(t *testing.T) {
					var reader emptyStateReader
					backend := NewContractBackend(erigonstate.New(reader), reader, height,
						time.Unix(g.Timestamp, 0).Add(time.Duration(height)*time.Second), from, &g, 4689, true)
					for _, tc := range cases {
						t.Run(tc.name, func(t *testing.T) {
							r := require.New(t)
							addr := tc.addr
							msg := &ethereum.CallMsg{
								From:  addr,
								To:    &addr,
								Data:  tc.input,
								Gas:   1_000_000,
								Value: big.NewInt(0),
							}
							ret, callErr := backend.Call(msg)
							handleErr := backend.Handle(msg)
							_, deployErr := backend.Deploy(msg)
							if height < forkHeight {
								r.NoError(callErr)
								r.Len(ret, tc.wantLen)
								r.NoError(handleErr)
								r.NotErrorIs(deployErr, tc.wantErr)
							} else {
								r.ErrorIs(callErr, tc.wantErr)
								r.Nil(ret)
								r.ErrorIs(handleErr, tc.wantErr)
								r.ErrorIs(deployErr, tc.wantErr)
							}
						})
					}
					// Non-pairing targets (e.g. ecrecover 0x01 or normal contract) remain unaffected.
					to := common.BytesToAddress(identityset.Address(28).Bytes())
					require.NoError(t, backend.Handle(&ethereum.CallMsg{
						From:  to,
						To:    &to,
						Gas:   100_000,
						Value: big.NewInt(0),
					}))
				})
			}
		})
	}
}

func TestContractBackendNestedAndConstructorSunset(t *testing.T) {
	// Runtime helper calling STATICCALL(100000, target20, 0, CALLDATASIZE, 0, 0) and reverting on fail:
	//   CALLDATASIZE PUSH0 PUSH0 CALLDATACOPY
	//   PUSH0 PUSH0 CALLDATASIZE PUSH0 PUSH20 <target> PUSH3 100000 STATICCALL
	//   PUSH1 0x28 JUMPI REVERT(0,0) JUMPDEST STOP
	buildCallerRuntime := func(target common.Address) []byte {
		hexStr := fmt.Sprintf(
			"365f5f375f5f365f73%x620186a0fa6028575f5ffd5b00",
			target.Bytes(),
		)
		return common.FromHex(hexStr)
	}
	// Constructor wrapping init-time STATICCALL(100000, target20, 0, argSize, 0, 0) that reverts
	// creation if STATICCALL fails, else returns 1-byte STOP runtime:
	buildConstructor := func(target common.Address, argSize uint16) []byte {
		hexStr := fmt.Sprintf(
			"5f5f61%04x5f73%x620186a0fa6026575f5ffd5b5f5f5360015ff3",
			argSize,
			target.Bytes(),
		)
		return common.FromHex(hexStr)
	}

	const forkHeight = uint64(6)
	from := identityset.Address(27)
	targets := []struct {
		name  string
		addr  common.Address
		input []byte
	}{
		{"bn254_add_0x06", common.BytesToAddress([]byte{0x06}), make([]byte, 128)},
		{"bls_g1_add_0x0b", common.BytesToAddress([]byte{0x0b}), make([]byte, 256)},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			g := genesis.TestDefault()
			g.VanuatuBlockHeight = 1
			g.YapBlockHeight = 1
			testutil.NormalizeGenesisHeights(&g.Blockchain)
			g.BunkerNetBlockHeight = forkHeight

			preContract := common.HexToAddress("0x5555555555555555555555555555555555550001")
			runtimeCode := buildCallerRuntime(tc.addr)
			ctorCode := buildConstructor(tc.addr, uint16(len(tc.input)))

			// Pre-fork (height = 5): nested STATICCALL and constructor STATICCALL succeed.
			var reader emptyStateReader
			ibsPre := erigonstate.New(reader)
			ibsPre.CreateAccount(erigonComm.Address(preContract), true)
			ibsPre.SetCode(erigonComm.Address(preContract), runtimeCode)
			backendPre := NewContractBackend(ibsPre, reader, forkHeight-1,
				time.Unix(g.Timestamp, 0).Add(time.Duration(forkHeight-1)*time.Second), from, &g, 4689, true)
			_, err := backendPre.Call(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				To:    &preContract,
				Data:  tc.input,
				Gas:   1_000_000,
				Value: big.NewInt(0),
			})
			require.NoError(t, err)
			_, err = backendPre.Deploy(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				Data:  ctorCode,
				Gas:   1_000_000,
				Value: big.NewInt(0),
			})
			require.NoError(t, err)

			// Post-fork (height = 6): BOTH nested STATICCALL and constructor STATICCALL revert due to sunset!
			ibsPost := erigonstate.New(reader)
			ibsPost.CreateAccount(erigonComm.Address(preContract), true)
			ibsPost.SetCode(erigonComm.Address(preContract), runtimeCode)
			backendPost := NewContractBackend(ibsPost, reader, forkHeight,
				time.Unix(g.Timestamp, 0).Add(time.Duration(forkHeight)*time.Second), from, &g, 4689, true)
			_, err = backendPost.Call(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				To:    &preContract,
				Data:  tc.input,
				Gas:   1_000_000,
				Value: big.NewInt(0),
			})
			require.Error(t, err)
			_, err = backendPost.Deploy(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				Data:  ctorCode,
				Gas:   1_000_000,
				Value: big.NewInt(0),
			})
			require.Error(t, err)

			// Nested BunkerNet 0x670001.finalizedBlock() is reachable post-fork inside Erigon backend.
			finCall, err := bunkernet.PackRegistryCall("finalizedBlock")
			require.NoError(t, err)
			bnCaller := common.HexToAddress("0x5555555555555555555555555555555555550002")
			ibsPost.CreateAccount(erigonComm.Address(bnCaller), true)
			ibsPost.SetCode(erigonComm.Address(bnCaller), buildCallerRuntime(bunkernet.AddrCipherRegistry))
			_, err = backendPost.Call(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				To:    &bnCaller,
				Data:  finCall,
				Gas:   1_000_000,
				Value: big.NewInt(0),
			})
			require.NoError(t, err)

			// GASPRICE (0x3a) inside Call and Deploy must never panic on nil TxContext.GasPrice.
			gasPriceRuntime := common.FromHex("3a5f5260205ff3") // GASPRICE PUSH0 MSTORE PUSH1 32 PUSH0 RETURN
			gpAddr := common.HexToAddress("0x5555555555555555555555555555555555550003")
			ibsPost.CreateAccount(erigonComm.Address(gpAddr), true)
			ibsPost.SetCode(erigonComm.Address(gpAddr), gasPriceRuntime)
			gpOut, err := backendPost.Call(&ethereum.CallMsg{
				From:  common.BytesToAddress(from.Bytes()),
				To:    &gpAddr,
				Gas:   100_000,
				Value: big.NewInt(0),
			})
			require.NoError(t, err)
			require.Len(t, gpOut, 32)
			require.Zero(t, new(big.Int).SetBytes(gpOut).Sign())

			gpCtor := common.FromHex("3a5f525f5ff3") // GASPRICE PUSH0 MSTORE PUSH0 PUSH0 RETURN
			_, err = backendPost.Deploy(&ethereum.CallMsg{
				From:     common.BytesToAddress(from.Bytes()),
				Data:     gpCtor,
				Gas:      100_000,
				GasPrice: big.NewInt(7),
				Value:    big.NewInt(0),
			})
			require.NoError(t, err)

			// Deploying to a prefunded, zero-nonce, empty-code CREATE address must succeed.
			callerAddr := common.BytesToAddress(from.Bytes())
			nextAddr := crypto.CreateAddress(callerAddr, ibsPost.GetNonce(erigonComm.Address(callerAddr)))
			ibsPost.AddBalance(erigonComm.Address(nextAddr), uint256.NewInt(1))
			deployedAddr, err := backendPost.Deploy(&ethereum.CallMsg{
				From:  callerAddr,
				Data:  gpCtor,
				Gas:   100_000,
				Value: big.NewInt(0),
			})
			require.NoError(t, err)
			require.Equal(t, nextAddr.Bytes(), deployedAddr.Bytes())
		})
	}
	_ = evm.ErrBN254PrecompileDisabled
}

func TestContractBackendHistoricalPreForkNonce1(t *testing.T) {
	// Pre-fork CreateGenesisStates at height 0 must preserve Spurious Dragon (EIP-158) nonce=1
	// deployment semantics identically to historical Erigon execution.
	g := genesis.TestDefault()
	var reader emptyStateReader
	ibs := erigonstate.New(reader)
	from := identityset.Address(27)
	backend := NewContractBackend(ibs, reader, 0, time.Unix(g.Timestamp, 0), from, &g, 4689, true)
	ctor := common.FromHex("600060005360016000f3") // MSTORE8(0,0); RETURN(0,1)
	deployed, err := backend.Deploy(&ethereum.CallMsg{
		From:  common.BytesToAddress(from.Bytes()),
		Data:  ctor,
		Gas:   100_000,
		Value: big.NewInt(0),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), ibs.GetNonce(erigonComm.BytesToAddress(deployed.Bytes())))
}

func TestErigonFrozenEpochCommitteeSnapshot(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.BunkerNetBlockHeight = 1
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	at := func(h uint64) context.Context {
		return protocol.WithFeatureWithHeightCtx(protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    h,
			BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(h) * time.Second),
		})))
	}

	edb := NewErigonDB(t.TempDir())
	r.NoError(edb.Start(ctx))
	t.Cleanup(func() { edb.Stop(ctx) })

	s0, err := edb.NewErigonStore(at(0), 0)
	r.NoError(err)
	r.NoError(s0.CreateGenesisStates(at(0)))
	r.NoError(s0.FinalizeTx(at(0)))
	r.NoError(s0.Commit(at(0), 0))

	frozenKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x11}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	rotatedKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x22}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)

	members := make([]staking.EpochCommitteeMember, bunkernet.ActiveDelegateCount)
	cands := make(state.CandidateList, bunkernet.ActiveDelegateCount)
	var guards = make(map[[20]byte][]byte)
	for i := 0; i < bunkernet.ActiveDelegateCount; i++ {
		var addr20 [20]byte
		binary.BigEndian.PutUint64(addr20[12:], uint64(0xb000+i))
		ioAddr, aErr := address.FromBytes(addr20[:])
		r.NoError(aErr)
		members[i] = staking.EpochCommitteeMember{
			CandidateID:  addr20,
			OperatorAddr: addr20,
			RewardAddr:   addr20,
		}
		if i == 0 {
			members[i].HasGuard = true
			members[i].Guard = candguard.Guard{
				RootAlgID:  pqcrypto.AlgSLHDSA192s,
				RootPubKey: frozenKey.PublicKey().Bytes(),
				Generation: 1,
			}
			rotBytes, sErr := (&candguard.Guard{
				RootAlgID:  pqcrypto.AlgSLHDSA192s,
				RootPubKey: rotatedKey.PublicKey().Bytes(),
				Generation: 2,
			}).Serialize()
			r.NoError(sErr)
			guards[addr20] = rotBytes
		}
		cands[i] = &state.Candidate{
			Address:  ioAddr.String(),
			Identity: ioAddr.String(),
			Votes:    big.NewInt(100),
		}
	}

	const epoch = uint64(1)
	rec := &staking.EpochCommitteeRecord{
		Epoch:       epoch,
		StartHeight: 1,
		EndHeight:   360,
		Members:     members,
	}
	key := binary.BigEndian.AppendUint64([]byte{18}, epoch)

	s1, err := edb.NewErigonStore(at(1), 1)
	r.NoError(err)
	r.NoError(s1.PutObject(state.StakingNamespace, key, rec))
	r.NoError(s1.FinalizeTx(at(1)))
	r.NoError(s1.Commit(at(1), 0))

	readStore, err := edb.NewErigonStoreDryrun(at(2), 2)
	r.NoError(err)
	defer readStore.Close()

	reg := protocol.NewRegistry()
	r.NoError(reg.Register("rolldpos", erigonTestRolldposProto{}))
	r.NoError(reg.Register("poll", erigonTestPollProto{cands: cands}))
	r.NoError(reg.Register("staking", erigonTestStakingProto{guards: guards}))

	snapCtx := protocol.WithRegistry(at(2), reg)
	snapFn := iotexevm.DefaultDelegateSnapshot(snapCtx, erigonTestStateReader{store: readStore, height: 2})
	r.NotNil(snapFn)
	gotEp, _, gotDS, ok := snapFn()
	r.True(ok)
	r.Equal(epoch, gotEp)
	r.Equal(uint16(bunkernet.SchemeSLHDSA192s), gotDS[0].AuthAlgID)
	r.Equal(frozenKey.PublicKey().Bytes(), gotDS[0].AuthPubKey)
}

type erigonTestStateReader struct {
	store  *ErigonWorkingSetStore
	height uint64
}

func (r erigonTestStateReader) Height() (uint64, error) { return r.height, nil }

func (r erigonTestStateReader) State(v any, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	return r.height, r.store.GetObject(cfg.Namespace, cfg.Key, v)
}

func (erigonTestStateReader) States(...protocol.StateOption) (uint64, state.Iterator, error) {
	return 0, nil, nil
}

func (erigonTestStateReader) ReadView(string) (protocol.View, error) {
	return nil, protocol.ErrNoName
}

type erigonTestRolldposProto struct{}

func (erigonTestRolldposProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (erigonTestRolldposProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (erigonTestRolldposProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestRolldposProto) CreatePreStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestRolldposProto) CreatePostStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestRolldposProto) Name() string                      { return "rolldpos" }
func (erigonTestRolldposProto) Register(*protocol.Registry) error { return nil }
func (erigonTestRolldposProto) ForceRegister(*protocol.Registry) error {
	return nil
}
func (erigonTestRolldposProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (erigonTestRolldposProto) GetEpochNum(h uint64) uint64 { return h/360 + 1 }

type erigonTestPollProto struct {
	cands state.CandidateList
}

func (erigonTestPollProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (erigonTestPollProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (erigonTestPollProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestPollProto) CreatePreStates(context.Context, protocol.StateManager) error  { return nil }
func (erigonTestPollProto) CreatePostStates(context.Context, protocol.StateManager) error { return nil }
func (erigonTestPollProto) Name() string                                                  { return "poll" }
func (erigonTestPollProto) Register(*protocol.Registry) error                             { return nil }
func (erigonTestPollProto) ForceRegister(*protocol.Registry) error                        { return nil }
func (erigonTestPollProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p erigonTestPollProto) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}
func (p erigonTestPollProto) NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}

type erigonTestStakingProto struct {
	guards map[[20]byte][]byte
}

func (erigonTestStakingProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (erigonTestStakingProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (erigonTestStakingProto) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestStakingProto) CreatePreStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestStakingProto) CreatePostStates(context.Context, protocol.StateManager) error {
	return nil
}
func (erigonTestStakingProto) Name() string                      { return "staking" }
func (erigonTestStakingProto) Register(*protocol.Registry) error { return nil }
func (erigonTestStakingProto) ForceRegister(*protocol.Registry) error {
	return nil
}
func (p erigonTestStakingProto) ReadState(_ context.Context, _ protocol.StateReader, method []byte, args ...[]byte) ([]byte, uint64, error) {
	if string(method) == "CandidateGuard" && len(args) == 1 && len(args[0]) == 20 {
		var id [20]byte
		copy(id[:], args[0])
		if data, ok := p.guards[id]; ok {
			return data, 0, nil
		}
	}
	return nil, 0, state.ErrStateNotExist
}
