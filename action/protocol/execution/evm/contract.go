// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/db/trie"
	"github.com/iotexproject/iotex-core/v2/db/trie/mptrie"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	// CodeKVNameSpace is the bucket name for code
	CodeKVNameSpace = state.CodeKVNameSpace
	// ContractKVNameSpace is the bucket name for contract data storage
	ContractKVNameSpace = state.ContractKVNameSpace
	// PreimageKVNameSpace is the bucket name for preimage data storage
	PreimageKVNameSpace = state.PreimageKVNameSpace
)

type (
	// Contract is a special type of account with code and storage trie.
	Contract interface {
		GetCommittedState(hash.Hash256) ([]byte, error)
		GetState(hash.Hash256) ([]byte, error)
		SetState(hash.Hash256, []byte) error
		GetCode() ([]byte, error)
		SetCode(hash.Hash256, []byte)
		SelfState() *state.Account
		Commit() error
		Dirty() bool
		LoadRoot() error
		Iterator() (trie.Iterator, error)
		Snapshot() Contract
	}

	contract struct {
		// The first async snapshot must initialize even an untouched empty root.
		trieSnapshotInitialized bool
		triePending             bool
		*state.Account
		onChange   func()
		async      bool
		dirtyCode  bool                       // contract's code has been set
		dirtyState bool                       // contract's account state has changed
		code       protocol.SerializableBytes // contract byte-code
		root       hash.Hash256
		committed  map[hash.Hash256][]byte
		// trackAbsent gates the EIP-2200-correct prestate tracking below. When
		// false (pre-fork), the buggy pre-existing behavior is preserved: keys
		// observed absent are never recorded, so a later post-mutation GetState
		// pollutes committed[]. When true (post-fork), absent keys are recorded
		// in missing[] and GetCommittedState short-circuits them.
		trackAbsent bool
		missing     map[hash.Hash256]struct{} // keys observed as absent in the pre-tx trie
		sm          protocol.StateManager
		trie        trie.Trie // storage trie of the contract
	}
)

func (c *contract) Iterator() (trie.Iterator, error) {
	return mptrie.NewLeafIterator(c.trie)
}

// GetCommittedState get the committed value of a key
func (c *contract) GetCommittedState(key hash.Hash256) ([]byte, error) {
	if v, ok := c.committed[key]; ok {
		return v, nil
	}
	// If the key was absent in the pre-tx state, do not read the live trie —
	// it may already hold a post-mutation value written earlier in this tx.
	if _, ok := c.missing[key]; ok {
		return nil, trie.ErrNotExist
	}
	return c.GetState(key)
}

// GetState get the value from contract storage
func (c *contract) GetState(key hash.Hash256) ([]byte, error) {
	v, err := c.trie.Get(key[:])
	if err != nil {
		if c.trackAbsent && errors.Cause(err) == trie.ErrNotExist {
			c.missing[key] = struct{}{}
		}
		return nil, err
	}
	// Only record the pre-state value if the key has never been seen before.
	// If it was previously observed absent (missing), any current trie value is
	// a post-mutation write from this tx and must not overwrite prestate.
	if _, wasMissing := c.missing[key]; !wasMissing {
		if _, ok := c.committed[key]; !ok {
			c.committed[key] = v
		}
	}
	return v, nil
}

// SetState set the value into contract storage
func (c *contract) SetState(key hash.Hash256, value []byte) error {
	if c.onChange != nil {
		c.onChange()
	}
	if _, ok := c.committed[key]; !ok {
		if _, ok := c.missing[key]; !ok {
			_, _ = c.GetState(key)
		}
	}
	c.dirtyState = true
	c.triePending = true
	if err := c.trie.Upsert(key[:], value); err != nil {
		return err
	}
	if !c.async {
		rh, err := c.trie.RootHash()
		if err != nil {
			return err
		}
		// TODO (zhi): confirm whether we should update the root on err
		c.Account.Root = hash.BytesToHash256(rh)
	}

	return nil
}

// GetCode gets the contract's byte-code
func (c *contract) GetCode() ([]byte, error) {
	if c.code != nil {
		return c.code[:], nil
	}
	_, err := c.sm.State(&c.code, protocol.NamespaceOption(CodeKVNameSpace), protocol.KeyOption(c.Account.CodeHash))
	if err != nil {
		return nil, err
	}
	if c.onChange != nil {
		c.onChange()
	}
	return c.code[:], nil

}

// SetCode sets the contract's byte-code
func (c *contract) SetCode(hash hash.Hash256, code []byte) {
	if c.onChange != nil {
		c.onChange()
	}
	c.Account.CodeHash = hash[:]
	c.code = code
	c.dirtyCode = true
}

// account returns this contract's account
func (c *contract) SelfState() *state.Account {
	return c.Account
}

// Dirty returns whether the contract has been modified
func (c *contract) Dirty() bool {
	return c.dirtyCode || c.dirtyState
}

// Commit writes the changes into underlying trie
func (c *contract) Commit() error {
	if c.Dirty() && c.onChange != nil {
		c.onChange()
	}
	if c.dirtyState {
		rh, err := c.trie.RootHash()
		if err != nil {
			return err
		}
		// record the new root hash, global account trie will Commit all pending writes to DB
		c.Account.Root = hash.BytesToHash256(rh)
		c.trieSnapshotInitialized = true
		c.triePending = false
		c.dirtyState = false
		// purge the committed value cache
		c.committed = nil
		c.committed = make(map[hash.Hash256][]byte)
		c.missing = nil
		c.missing = make(map[hash.Hash256]struct{})
	}
	if c.dirtyCode {
		if _, err := c.sm.PutState(c.code, protocol.NamespaceOption(CodeKVNameSpace), protocol.KeyOption(c.Account.CodeHash)); err != nil {
			return errors.Wrapf(err, "Failed to store code for new contract, codeHash %x", c.Account.CodeHash[:])
		}
		c.dirtyCode = false
	}
	return nil
}

// LoadRoot loads storage trie's root
func (c *contract) LoadRoot() error {
	return c.trie.SetRootHash(c.Account.Root[:])
}

// Snapshot takes a snapshot of the contract object
func (c *contract) Snapshot() Contract {
	if c.async && (!c.trieSnapshotInitialized || c.triePending) {
		rh, err := c.trie.RootHash()
		if err != nil {
			log.L().Fatal("failed to calculate root hash")
		}
		c.Account.Root = hash.BytesToHash256(rh)
	}
	c.trieSnapshotInitialized = true
	c.triePending = false
	return &contract{
		trieSnapshotInitialized: c.trieSnapshotInitialized,
		triePending:             c.triePending,
		Account:                 c.Account.Clone(),
		async:                   c.async,
		dirtyCode:               c.dirtyCode,
		dirtyState:              c.dirtyState,
		code:                    c.code,
		root:                    c.Account.Root,
		committed:               c.committed,
		trackAbsent:             c.trackAbsent,
		missing:                 c.missing,
		sm:                      c.sm,
		// note we simply save the trie (which is an interface/pointer)
		// later Revert() call needs to reset the saved trie root
		trie: c.trie,
	}
}

// newContract returns a Contract instance.
//
// trackAbsent enables the EIP-2200-correct prestate tracking (recording of
// storage slots absent in the pre-tx trie). It should be plumbed from a
// featureCtx-gated adapter option so pre-fork execution keeps the historical
// (buggy) behavior and post-fork execution gets the fix.
func newContract(addr hash.Hash160, account *state.Account, sm protocol.StateManager, enableAsync, trackAbsent bool) (Contract, error) {
	c := &contract{
		Account:     account,
		root:        account.Root,
		committed:   make(map[hash.Hash256][]byte),
		trackAbsent: trackAbsent,
		missing:     make(map[hash.Hash256]struct{}),
		sm:          sm,
		async:       enableAsync,
	}
	options := []mptrie.Option{
		mptrie.KVStoreOption(protocol.NewKVStoreForTrieWithStateManager(ContractKVNameSpace, sm)),
		mptrie.KeyLengthOption(len(hash.Hash256{})),
		mptrie.HashFuncOption(func(data []byte) []byte {
			h := hash.Hash256b(append(addr[:], data...))
			return h[:]
		}),
	}
	if account.Root != hash.ZeroHash256 {
		options = append(options, mptrie.RootHashOption(account.Root[:]))
	}
	if enableAsync {
		options = append(options, mptrie.AsyncOption())
	}

	tr, err := mptrie.New(options...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create storage trie for new contract")
	}
	if err := tr.Start(context.Background()); err != nil {
		return nil, err
	}
	c.trie = tr
	return c, nil
}
