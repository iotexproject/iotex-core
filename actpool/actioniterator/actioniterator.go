// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actioniterator

import (
	"bytes"
	"container/heap"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
)

type actionItem struct {
	accountKey string
	act        *action.SealedEnvelope
}

// actionByPrice implements both the sort and the heap interface, making it useful
// for all at once sorting as well as individually adding and removing elements.
// It's essentially a big root heap of actions.
type actionByPrice []actionItem

func (s actionByPrice) Len() int { return len(s) }
func (s actionByPrice) Less(i, j int) bool {
	switch s[i].act.GasPrice().Cmp(s[j].act.GasPrice()) {
	case 1:
		return true
	case 0:
		hi, _ := s[i].act.Hash()
		hj, _ := s[j].act.Hash()
		return bytes.Compare(hi[:], hj[:]) > 0
	default:
		return false
	}
}

func (s actionByPrice) Swap(i, j int) { s[i], s[j] = s[j], s[i] }

// Push defines the push function of heap.
func (s *actionByPrice) Push(x interface{}) {
	*s = append(*s, x.(actionItem))
}

// Pop defines the pop function of heap.
func (s *actionByPrice) Pop() interface{} {
	old := *s
	n := len(old)
	x := old[n-1]
	*s = old[0 : n-1]
	return x
}

// ActionIterator defines the interface of action iterator.
type ActionIterator interface {
	Next() (*action.SealedEnvelope, bool)
	SkipAccount(sender address.Address)
}

type actionIterator struct {
	accountActs map[string][]*action.SealedEnvelope
	heads       actionByPrice
}

// NewActionIterator returns a new action iterator.
func NewActionIterator(accountActs map[string][]*action.SealedEnvelope) ActionIterator {
	heads := make(actionByPrice, 0, len(accountActs))
	for sender, accActs := range accountActs {
		if len(accActs) == 0 {
			continue
		}

		heads = append(heads, actionItem{accountKey: sender, act: accActs[0]})
		if len(accActs) > 1 {
			accountActs[sender] = accActs[1:]
		} else {
			accountActs[sender] = []*action.SealedEnvelope{}
		}
	}
	heap.Init(&heads)
	return &actionIterator{
		accountActs: accountActs,
		heads:       heads,
	}
}

// loadNextActionForTopAccount loads the next action of the top account using
// its map key, so unresolved PQ envelopes still advance their account queue.
func (ai *actionIterator) loadNextActionForTopAccount() {
	callerAddrStr := ai.heads[0].accountKey
	if actions, ok := ai.accountActs[callerAddrStr]; ok && len(actions) > 0 {
		ai.heads[0] = actionItem{accountKey: callerAddrStr, act: actions[0]}
		ai.accountActs[callerAddrStr] = actions[1:]
		heap.Fix(&ai.heads, 0)
	} else {
		heap.Pop(&ai.heads)
	}
}

// Next loads the next action of the top account.
func (ai *actionIterator) Next() (*action.SealedEnvelope, bool) {
	if len(ai.heads) == 0 {
		return nil, false
	}

	headAction := ai.heads[0].act
	ai.loadNextActionForTopAccount()
	return headAction, true
}

// SkipAccount removes the remaining actions of sender. Next may already have
// put sender's next action in the heap, where it need not be on top, so it
// is looked up rather than popped.
func (ai *actionIterator) SkipAccount(sender address.Address) {
	if sender == nil {
		return
	}
	senderStr := sender.String()
	delete(ai.accountActs, senderStr)
	for i := range ai.heads {
		if ai.heads[i].accountKey == senderStr || address.Equal(ai.heads[i].act.SenderAddress(), sender) {
			heap.Remove(&ai.heads, i)
			return
		}
	}
}
