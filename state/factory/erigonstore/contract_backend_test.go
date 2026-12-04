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
