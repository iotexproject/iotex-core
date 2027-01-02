// Copyright (c) 2023 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contractstaking

import (
	"context"
	"maps"
	"math/big"
	"slices"
	"sync"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

type (
	wrappedCache struct {
		totalBucketCount      uint64
		updatedBucketInfos    map[uint64]*bucketInfo
		updatedBucketTypes    map[uint64]*BucketType
		updatedCandidates     map[string]map[uint64]bool
		propertyBucketTypeMap map[string]map[uint64]uint64

		mu              sync.RWMutex
		base            stakingCache
		commitWithClone bool
	}
)

func newWrappedCacheWithCloneInCommit(base stakingCache) *wrappedCache {
	cache := newWrappedCache(base)
	cache.commitWithClone = true
	return cache
}

func newWrappedCache(base stakingCache) *wrappedCache {
	if base == nil {
		panic("base staking cache cannot be nil")
	}
	totalBucketCount := base.TotalBucketCount()

	return &wrappedCache{
		totalBucketCount:      totalBucketCount,
		updatedBucketInfos:    make(map[uint64]*bucketInfo),
		updatedBucketTypes:    make(map[uint64]*BucketType),
		updatedCandidates:     make(map[string]map[uint64]bool),
		propertyBucketTypeMap: make(map[string]map[uint64]uint64),
		mu:                    sync.RWMutex{},
		base:                  base,
	}
}

func (wc *wrappedCache) BucketInfo(id uint64) (*bucketInfo, bool) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	info, ok := wc.updatedBucketInfos[id]
	if !ok {
		return wc.base.BucketInfo(id)
	}
	if info == nil {
		return nil, false
	}
	return info.Clone(), true
}

func (wc *wrappedCache) MustGetBucketInfo(id uint64) *bucketInfo {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	info, ok := wc.updatedBucketInfos[id]
	if !ok {
		return wc.base.MustGetBucketInfo(id)
	}
	if info == nil {
		panic("must get bucket info from wrapped cache")
	}

	return info
}

func (wc *wrappedCache) MustGetBucketType(id uint64) *BucketType {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.mustGetBucketType(id)
}

func (wc *wrappedCache) mustGetBucketType(id uint64) *BucketType {
	bt, ok := wc.updatedBucketTypes[id]
	if !ok {
		return wc.base.MustGetBucketType(id)
	}
	if bt == nil {
		panic("must get bucket type from wrapped cache")
	}

	return bt
}

func (wc *wrappedCache) BucketType(id uint64) (*BucketType, bool) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.bucketType(id)
}

func (wc *wrappedCache) BucketTypes() map[uint64]*BucketType {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	types := wc.base.BucketTypes()
	for id, bt := range wc.updatedBucketTypes {
		if bt != nil {
			types[id] = bt.Clone()
		} else {
			delete(types, id)
		}
	}
	return types
}

func (wc *wrappedCache) bucketType(id uint64) (*BucketType, bool) {
	bt, ok := wc.updatedBucketTypes[id]
	if !ok {
		return wc.base.BucketType(id)
	}
	if bt == nil {
		return nil, false
	}
	return bt.Clone(), true
}

func (wc *wrappedCache) Buckets() ([]uint64, []*BucketType, []*bucketInfo) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	baseIDs, _, baseInfos := wc.base.Buckets()
	infoMap := make(map[uint64]*bucketInfo, len(baseIDs)+len(wc.updatedBucketInfos))
	for i, id := range baseIDs {
		infoMap[id] = baseInfos[i]
	}
	for id, info := range wc.updatedBucketInfos {
		if info == nil {
			delete(infoMap, id)
		} else {
			infoMap[id] = info.Clone()
		}
	}
	ids := make([]uint64, 0, len(infoMap))
	types := make([]*BucketType, 0, len(infoMap))
	infos := make([]*bucketInfo, 0, len(infoMap))
	for id, info := range infoMap {
		ids = append(ids, id)
		types = append(types, wc.mustGetBucketType(info.TypeIndex))
		infos = append(infos, info)
	}
	return sortByIds(ids, types, infos)
}

func (wc *wrappedCache) BucketsByCandidate(candidate address.Address) ([]uint64, []*BucketType, []*bucketInfo) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	ids, _, infos := wc.base.BucketsByCandidate(candidate)
	reverseMap := make(map[uint64]int, len(ids))
	for i, id := range ids {
		reverseMap[id] = i
	}
	for id := range wc.updatedCandidates[candidate.String()] {
		info, ok := wc.updatedBucketInfos[id]
		if !ok {
			// TODO: should not be false, double check
			panic("bucket should exist in updated bucket info")
		}
		if info == nil || info.Delegate.String() != candidate.String() {
			delete(reverseMap, id)
		} else {
			if _, ok := reverseMap[id]; !ok {
				reverseMap[id] = len(infos)
				infos = append(infos, info.Clone())
			} else {
				infos[reverseMap[id]] = info.Clone()
			}
		}
	}
	retIDs := make([]uint64, 0, len(reverseMap))
	for id := range reverseMap {
		retIDs = append(retIDs, id)
	}
	retInfos := make([]*bucketInfo, 0, len(retIDs))
	retTypes := make([]*BucketType, 0, len(retIDs))
	slices.Sort(retIDs)
	for _, id := range retIDs {
		info, ok := wc.updatedBucketInfos[id]
		if !ok {
			info = infos[reverseMap[id]]
			retInfos = append(retInfos, info)
			retTypes = append(retTypes, wc.mustGetBucketType(info.TypeIndex))
		} else if info != nil {
			retInfos = append(retInfos, info.Clone())
			retTypes = append(retTypes, wc.mustGetBucketType(info.TypeIndex))
		} else {
			panic("bucket info should not be nil in updated bucket infos")
		}
	}
	return retIDs, retTypes, retInfos
}

func (wc *wrappedCache) TotalBucketCount() uint64 {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.totalBucketCount
}

func (wc *wrappedCache) PutBucketType(id uint64, bt *BucketType) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if bt == nil {
		panic("bucket type cannot be nil")
	}
	oldBt, existed := wc.bucketType(id)
	if existed {
		if oldBt.Amount.Cmp(bt.Amount) != 0 || oldBt.Duration != bt.Duration {
			panic("bucket type amount or duration cannot be changed")
		}
	}
	oldId, oldBucketType := wc.matchBucketType(bt.Amount, bt.Duration)
	if oldBucketType != nil && oldId != id {
		panic("bucket type with same amount and duration already exists")
	}
	amount := bt.Amount.String()
	if _, ok := wc.propertyBucketTypeMap[amount]; !ok {
		wc.propertyBucketTypeMap[amount] = make(map[uint64]uint64)
	} else {
		oldID, ok := wc.propertyBucketTypeMap[amount][bt.Duration]
		if ok && oldID != id {
			panic("bucket type with same amount and duration already exists")
		}
	}
	wc.updatedBucketTypes[id] = bt
	wc.propertyBucketTypeMap[amount][bt.Duration] = id
}

func (wc *wrappedCache) PutBucketInfo(id uint64, bi *bucketInfo) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if id > wc.totalBucketCount {
		wc.totalBucketCount = id
	}
	if _, ok := wc.updatedBucketInfos[id]; !ok {
		if oldInfo, ok := wc.base.BucketInfo(id); ok {
			if _, ok := wc.updatedCandidates[oldInfo.Delegate.String()]; !ok {
				wc.updatedCandidates[oldInfo.Delegate.String()] = make(map[uint64]bool)
			}
			wc.updatedCandidates[oldInfo.Delegate.String()][id] = true
		}
	}
	wc.updatedBucketInfos[id] = bi
	if _, ok := wc.updatedCandidates[bi.Delegate.String()]; !ok {
		wc.updatedCandidates[bi.Delegate.String()] = make(map[uint64]bool)
	}
	wc.updatedCandidates[bi.Delegate.String()][id] = true
}

func (wc *wrappedCache) Clone() stakingCache {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	updatedBucketTypes := make(map[uint64]*BucketType, len(wc.updatedBucketTypes))
	for id, bt := range wc.updatedBucketTypes {
		if bt != nil {
			updatedBucketTypes[id] = bt.Clone()
		} else {
			updatedBucketTypes[id] = nil
		}
	}
	updatedBucketInfos := make(map[uint64]*bucketInfo, len(wc.updatedBucketInfos))
	for id, bi := range wc.updatedBucketInfos {
		if bi != nil {
			updatedBucketInfos[id] = bi.Clone()
		} else {
			updatedBucketInfos[id] = nil
		}
	}
	updatedCandidates := make(map[string]map[uint64]bool, len(wc.updatedCandidates))
	for delegate, buckets := range wc.updatedCandidates {
		updatedBuckets := make(map[uint64]bool, len(buckets))
		maps.Copy(updatedBuckets, buckets)
		updatedCandidates[delegate] = updatedBuckets
	}
	propertyBucketTypeMap := make(map[string]map[uint64]uint64, len(wc.propertyBucketTypeMap))
	for amount, durations := range wc.propertyBucketTypeMap {
		propertyBucketTypeMap[amount] = maps.Clone(durations)
	}
	return &wrappedCache{
		totalBucketCount:      wc.totalBucketCount,
		propertyBucketTypeMap: propertyBucketTypeMap,
		base:                  wc.base.Clone(),
		updatedBucketTypes:    updatedBucketTypes,
		updatedBucketInfos:    updatedBucketInfos,
		updatedCandidates:     updatedCandidates,
		commitWithClone:       wc.commitWithClone,
	}
}

func (wc *wrappedCache) Commit(ctx context.Context, ca address.Address, sm protocol.StateManager) (stakingCache, error) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if wc.commitWithClone {
		wc.base = wc.base.Clone()
	}
	for id, bt := range wc.updatedBucketTypes {
		wc.base.PutBucketType(id, bt)
	}
	for id, bi := range wc.updatedBucketInfos {
		if bi == nil {
			wc.base.DeleteBucketInfo(id)
		} else {
			wc.base.PutBucketInfo(id, bi)
		}
	}
	wc.updatedBucketInfos = make(map[uint64]*bucketInfo)
	wc.updatedBucketTypes = make(map[uint64]*BucketType)
	wc.updatedCandidates = make(map[string]map[uint64]bool)
	wc.propertyBucketTypeMap = make(map[string]map[uint64]uint64)

	return wc.base.Commit(ctx, ca, sm)
}

func (wc *wrappedCache) IsDirty() bool {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return len(wc.updatedBucketInfos) > 0 || len(wc.updatedBucketTypes) > 0 || len(wc.updatedCandidates) > 0 || wc.base.IsDirty()
}

func (wc *wrappedCache) DeleteBucketInfo(id uint64) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if _, ok := wc.updatedBucketInfos[id]; !ok {
		oldInfo, ok := wc.base.BucketInfo(id)
		if ok {
			delegate := oldInfo.Delegate.String()
			if wc.updatedCandidates[delegate] == nil {
				wc.updatedCandidates[delegate] = make(map[uint64]bool)
			}
			wc.updatedCandidates[delegate][id] = true
		}
	}
	wc.updatedBucketInfos[id] = nil
}

func (wc *wrappedCache) MatchBucketType(amount *big.Int, duration uint64) (uint64, *BucketType) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.matchBucketType(amount, duration)
}

func (wc *wrappedCache) matchBucketType(amount *big.Int, duration uint64) (uint64, *BucketType) {
	amountKey := amount.String()
	if amountMap, ok := wc.propertyBucketTypeMap[amountKey]; ok {
		if id, ok := amountMap[duration]; ok {
			if bt, ok := wc.updatedBucketTypes[id]; ok {
				if bt != nil {
					return id, bt
				}
				return 0, nil
			}
		}
	}

	return wc.base.MatchBucketType(amount, duration)
}

func (wc *wrappedCache) BucketTypeCount() int {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	total := wc.base.BucketTypeCount()
	for id := range wc.updatedBucketTypes {
		if _, exists := wc.base.BucketType(id); !exists {
			total += 1
		}
	}
	return total
}
