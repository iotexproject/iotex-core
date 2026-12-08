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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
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
