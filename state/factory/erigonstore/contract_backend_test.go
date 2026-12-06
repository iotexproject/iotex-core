package erigonstore

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"
	"time"

	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	erigonAcc "github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/stretchr/testify/require"

	iotexevm "github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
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
