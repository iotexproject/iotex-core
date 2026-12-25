// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"maps"
	"sort"

	"github.com/ethereum/go-ethereum/common"
)

// Journal branches are retained because a reverted-to snapshot remains live:
// mutations to its objects must be visible on a subsequent revert to that ID.
// A revision costs one pointer, independent of the size of the live maps.
// Separate journals preserve the adapter's restoration stages: a failed
// LoadRoot must leave preimages at their previous state.
type journalRevision struct{ head *mutation }
type mutationJournal struct {
	head *mutation
	live *journalRevision
}
type mutationKind uint8

const (
	accessMutation mutationKind = iota
	selfDestructMutation
	createdAccountMutation
	preimageMutation
	contractMutation
	pendingDelegationMutation
)

type mutation struct {
	kind                                                   mutationKind
	beforeContract, afterContract                          Contract
	preimage                                               []byte
	parent                                                 *mutation
	depth                                                  int
	addr                                                   common.Address
	key, before, after                                     common.Hash
	transient, addressAdded, slotAdded, hadAddress, hadKey bool
}

func pendingDelegationChange(addr, before, after common.Address) mutation {
	return mutation{
		kind:   pendingDelegationMutation,
		addr:   addr,
		before: common.BytesToHash(before.Bytes()),
		after:  common.BytesToHash(after.Bytes()),
	}
}
func storageChange(addr common.Address, key, before, after common.Hash) mutation {
	return mutation{addr: addr, key: key, before: before, after: after, transient: true}
}
func accessChange(addr common.Address, key common.Hash, address, slot bool) mutation {
	return mutation{addr: addr, key: key, addressAdded: address, slotAdded: slot}
}
func (j *mutationJournal) append(s *StateDBAdapter, m mutation) {
	if m.transient {
		slots, ok := s.transientStorage[m.addr]
		m.hadAddress = ok
		_, m.hadKey = slots[m.key]
	}
	m.parent = j.head
	m.depth = 1
	if j.head != nil {
		m.depth += j.head.depth
	}
	j.head = &m
	if j.live != nil {
		j.live.head = j.head
	}
}
func (j *mutationJournal) snapshot() *journalRevision { return &journalRevision{head: j.head} }
func (m *mutation) apply(s *StateDBAdapter, undo bool) {
	switch m.kind {
	case contractMutation:
		c := m.afterContract
		if undo {
			c = m.beforeContract
		}
		if c == nil {
			delete(s.lastContractSnapshot, m.addr)
		} else {
			s.lastContractSnapshot[m.addr] = c
		}
		return
	case preimageMutation:
		if undo {
			delete(s.preimages, m.key)
		} else {
			s.preimages[m.key] = m.preimage
		}
		return
	case pendingDelegationMutation:
		target := common.BytesToAddress(m.after.Bytes())
		if undo {
			target = common.BytesToAddress(m.before.Bytes())
		}
		s.setPendingDelegationRaw(m.addr, target)
		return
	case selfDestructMutation, createdAccountMutation:
		accounts := s.selfDestructed
		if m.kind == createdAccountMutation {
			accounts = deleteAccount(s.createdAccount)
		}
		if undo {
			delete(accounts, m.addr)
		} else {
			accounts[m.addr] = struct{}{}
		}
		return
	}

	if m.transient {
		if !undo {
			s.transientStorage.Set(m.addr, m.key, m.after)
		} else if !m.hadAddress {
			delete(s.transientStorage, m.addr)
		} else if !m.hadKey {
			delete(s.transientStorage[m.addr], m.key)
		} else {
			s.transientStorage.Set(m.addr, m.key, m.before)
		}
		return
	}
	if undo {
		if m.slotAdded {
			s.accessList.DeleteSlot(m.addr, m.key)
		}
		if m.addressAdded {
			s.accessList.DeleteAddress(m.addr)
		}
	} else if m.slotAdded {
		s.accessList.AddSlot(m.addr, m.key)
	} else {
		s.accessList.AddAddress(m.addr)
	}
}
func (j *mutationJournal) revert(s *StateDBAdapter, revision *journalRevision) map[common.Address]struct{} {
	changed := make(map[common.Address]struct{})
	if revision == nil {
		return changed
	}
	a, b := j.head, revision.head
	var redo []*mutation
	depth := func(m *mutation) int {
		if m == nil {
			return 0
		}
		return m.depth
	}
	for a != b {
		if depth(a) >= depth(b) {
			if a.kind == contractMutation {
				changed[a.addr] = struct{}{}
			}
			a.apply(s, true)
			a = a.parent
		} else {
			redo = append(redo, b)
			b = b.parent
		}
	}
	for i := len(redo) - 1; i >= 0; i-- {
		if redo[i].kind == contractMutation {
			changed[redo[i].addr] = struct{}{}
		}
		redo[i].apply(s, false)
	}
	j.head = revision.head
	j.live = revision
	return changed
}

func (s *StateDBAdapter) markContractChanged(addr common.Address) {
	if _, ok := s.cachedContract[addr]; ok {
		s.contractChanges[addr] = struct{}{}
	}
}
func (s *StateDBAdapter) trackContract(addr common.Address, c Contract) {
	switch c := c.(type) {
	case *contract:
		c.onChange = func() { s.contractChanges[addr] = struct{}{} }
		// A retained snapshot may contain a contract loaded or changed after
		// the first revert. Keep its pending async root work across reverts.
		if s.fixRevertSnapshot && c.async && (!c.trieSnapshotInitialized || c.triePending) {
			s.contractChanges[addr] = struct{}{}
		}
	case *contractAdapter:
		s.trackContract(addr, c.Contract)
	}
}

// cloneContract copies account metadata without touching the trie. In particular,
// detaching a retained revision must never flush pending async trie writes.
func cloneContract(c Contract) Contract {
	switch c := c.(type) {
	case *contract:
		cp := *c
		cp.Account = c.Account.Clone()
		cp.onChange = nil
		return &cp
	case *contractAdapter:
		return &contractAdapter{Contract: cloneContract(c.Contract), erigon: cloneContract(c.erigon)}
	case *contractErigon:
		cp := *c
		cp.Account = c.Account.Clone()
		return &cp
	default:
		panic("unsupported contract snapshot type")
	}
}

// journalContracts records only changed contracts. flush is false when detaching
// live objects before a revert: flushing there would change legacy async behavior.
func (s *StateDBAdapter) journalContracts(flush bool) {
	if len(s.contractChanges) == 0 {
		return
	}
	addrs := make([]common.Address, 0, len(s.contractChanges))
	for addr := range s.contractChanges {
		addrs = append(addrs, addr)
	}
	sortContractAddresses(addrs)
	for _, addr := range addrs {
		c := s.cachedContract[addr]
		var next Contract
		if flush {
			next = c.Snapshot()
		} else {
			next = cloneContract(c)
		}
		s.contractJournal.append(s, mutation{kind: contractMutation, addr: addr,
			beforeContract: s.lastContractSnapshot[addr], afterContract: next})
		s.lastContractSnapshot[addr] = next
	}
	// clear would retain (and scan) the capacity of a formerly large dirty
	// set on every later snapshot. Start a set sized by the next changes.
	s.contractChanges = make(map[common.Address]struct{})
}

func (s *StateDBAdapter) snapshotContractJournal() *journalRevision {
	s.journalContracts(true)
	return s.contractJournal.snapshot()
}

func (s *StateDBAdapter) markSelfDestructed(addr common.Address) {
	if _, ok := s.selfDestructed[addr]; !ok {
		s.selfDestructJournal.append(s, mutation{kind: selfDestructMutation, addr: addr})
		s.selfDestructed[addr] = struct{}{}
	}
}

// Preserve the base map construction history for legacy unsorted trie writes.
func cloneContractMap(src contractMap) contractMap {
	dst := make(contractMap, len(src))
	for addr, c := range src {
		dst[addr] = cloneContract(c)
	}
	return dst
}

func (s *StateDBAdapter) snapshotContracts() contractMap {
	if s.lastContractSnapshot != nil && len(s.contractChanges) == 0 {
		return s.lastContractSnapshot
	}
	dst := make(contractMap, len(s.cachedContract))
	maps.Copy(dst, s.lastContractSnapshot)
	addrs := make([]common.Address, 0, len(s.contractChanges))
	// Use the established address ordering for trie flushes.
	if s.disableSortCachedContracts {
		for addr := range s.cachedContract {
			if _, ok := s.contractChanges[addr]; ok {
				addrs = append(addrs, addr)
			}
		}
	} else {
		for addr := range s.contractChanges {
			addrs = append(addrs, addr)
		}
		sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })
	}
	for _, addr := range addrs {
		dst[addr] = s.cachedContract[addr].Snapshot()
	}
	clear(s.contractChanges)
	s.lastContractSnapshot = dst
	return dst
}

// sortContractAddresses uses fixed-width radix sorting to keep restoration
// linear in the number of affected contracts while preserving byte ordering.
func sortContractAddresses(addrs []common.Address) {
	if len(addrs) < 2 {
		return
	}
	tmp := make([]common.Address, len(addrs))
	for digit := common.AddressLength - 1; digit >= 0; digit-- {
		var offsets [256]int
		for _, addr := range addrs {
			offsets[addr[digit]]++
		}
		total := 0
		for i, count := range offsets {
			offsets[i], total = total, total+count
		}
		for _, addr := range addrs {
			tmp[offsets[addr[digit]]] = addr
			offsets[addr[digit]]++
		}
		copy(addrs, tmp)
	}
}
