package evm

import (
	"math/big"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/db/trie"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type contractErigon struct {
	*state.Account
	intra *erigonstate.IntraBlockState
	sr    protocol.StateReader
	addr  hash.Hash160
}

func newContractErigon(addr hash.Hash160, account *state.Account, intra *erigonstate.IntraBlockState, sr protocol.StateReader) (Contract, error) {
	c := &contractErigon{
		Account: account,
		intra:   intra,
		addr:    addr,
		sr:      sr,
	}
	return c, nil
}

func (c *contractErigon) GetCommittedState(key hash.Hash256) ([]byte, error) {
	k := libcommon.Hash(key)
	v := uint256.NewInt(0)
	c.intra.GetCommittedState(libcommon.Address(c.addr), &k, v)
	h := hash.BytesToHash256(v.Bytes())
	return h[:], nil
}

func (c *contractErigon) GetState(key hash.Hash256) ([]byte, error) {
	k := libcommon.Hash(key)
	v := uint256.NewInt(0)
	c.intra.GetState(libcommon.Address(c.addr), &k, v)
	h := hash.BytesToHash256(v.Bytes())
	return h[:], nil
}

func (c *contractErigon) SetState(key hash.Hash256, value []byte) error {
	if systemcontracts.IsSystemContractAddress(libcommon.Address(c.addr)) {
		return nil
	}
	k := libcommon.Hash(key)
	c.intra.SetState(libcommon.Address(c.addr), &k, *uint256.MustFromBig(big.NewInt(0).SetBytes(value)))
	return nil
}

func (c *contractErigon) GetCode() ([]byte, error) {
	return c.intra.GetCode(libcommon.Address(c.addr)), nil
}

func (c *contractErigon) SetCode(hash hash.Hash256, code []byte) {
	if systemcontracts.IsSystemContractAddress(libcommon.Address(c.addr)) {
		return
	}
	addr := libcommon.Address(c.addr)
	// Erigon's historical archive reader (PlainState.ReadAccountData) restores
	// CodeHash from kv.PlainContractCode only when Incarnation > 0. An EOA
	// upgraded in-place (e.g. EIP-7702 0xef0100 or EIP-7851 0xef0101) begins
	// with Incarnation == 0; bump it to 1 before writing code so historical
	// archive reads and debug_traceTransaction preserve the delegated code and
	// storage.
	if len(code) > 0 && c.intra.GetIncarnation(addr) == 0 {
		c.intra.SetIncarnation(addr, 1)
	}
	c.intra.SetCode(addr, code)
}

func (c *contractErigon) SelfState() *state.Account {
	acc := &state.Account{}
	_, err := c.sr.State(acc, protocol.LegacyKeyOption(c.addr), protocol.ErigonStoreOnlyOption())
	if err != nil {
		log.S().Panicf("failed to load account %x: %v", c.addr, err)
	}
	return acc
}

// Dirty returns false because contractErigon does not track dirty state itself;
// all mutations go directly into Erigon's IntraBlockState, which is persisted
// separately via IntraBlockState.CommitBlock() at the block level.
// In normal execution mode, contractErigon is wrapped inside contractAdapter
// whose Dirty() is delegated to the embedded mptrie contract.
func (c *contractErigon) Dirty() bool {
	return false
}

func (c *contractErigon) Commit() error {
	return nil
}

func (c *contractErigon) LoadRoot() error {
	return nil
}

// Iterator is only for debug
func (c *contractErigon) Iterator() (trie.Iterator, error) {
	return nil, errors.New("not supported")
}

func (c *contractErigon) Snapshot() Contract {
	return &contractErigon{
		Account: c.Account.Clone(),
		intra:   c.intra,
		addr:    c.addr,
		sr:      c.sr,
	}
}
