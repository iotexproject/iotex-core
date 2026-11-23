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
type journalRevision struct{ head *mutation }
type mutationJournal struct {
	head *mutation
	live *journalRevision
}
type mutation struct {
	parent                                                 *mutation
	depth                                                  int
	addr                                                   common.Address
	key, before, after                                     common.Hash
	transient, addressAdded, slotAdded, hadAddress, hadKey bool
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
func (j *mutationJournal) revert(s *StateDBAdapter, revision *journalRevision) {
	if revision == nil {
		return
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
			a.apply(s, true)
			a = a.parent
		} else {
			redo = append(redo, b)
			b = b.parent
		}
	}
	for i := len(redo) - 1; i >= 0; i-- {
		redo[i].apply(s, false)
	}
	j.head = revision.head
	j.live = revision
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
