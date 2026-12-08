package erigonstore

import (
	"errors"
	"math/big"
	"testing"
	"time"

	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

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
