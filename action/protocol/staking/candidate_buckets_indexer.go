// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"sync"

	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

const (
	// StakingCandidatesNamespace is a namespace to store candidates with epoch start height
	StakingCandidatesNamespace = "stakingCandidates"
	// StakingBucketsNamespace is a namespace to store vote buckets with epoch start height
	StakingBucketsNamespace = "stakingBuckets"
	// StakingMetaNamespace is a namespace to store metadata
	StakingMetaNamespace = "stakingMeta"
)

var (
	_candHeightKey        = []byte("cht")
	_bucketHeightKey      = []byte("bht")
	_latestCandidatesHash = []byte("lch")
	_latestBucketsHash    = []byte("lbh")
)

// CandidatesBucketsIndexer is an indexer to store candidates by given height
type CandidatesBucketsIndexer struct {
	mu                     sync.RWMutex
	latestCandidatesHeight uint64
	latestBucketsHeight    uint64
	latestCandidatesHash   hash.Hash160
	latestBucketsHash      hash.Hash160
	kvStore                db.KVStoreForRangeIndex
	bucketsGen             uint64
	cachedBucketsHeight    uint64
	cachedBucketsValid     bool
	cachedBuckets          []*iotextypes.VoteBucket
}

// NewStakingCandidatesBucketsIndexer creates a new StakingCandidatesIndexer
func NewStakingCandidatesBucketsIndexer(kv db.KVStoreForRangeIndex) (*CandidatesBucketsIndexer, error) {
	if kv == nil {
		return nil, ErrMissingField
	}
	return &CandidatesBucketsIndexer{
		kvStore: kv,
	}, nil
}

// Start starts the indexer
func (cbi *CandidatesBucketsIndexer) Start(ctx context.Context) error {
	cbi.mu.Lock()
	defer cbi.mu.Unlock()
	if err := cbi.kvStore.Start(ctx); err != nil {
		return err
	}
	ret, err := cbi.kvStore.Get(StakingMetaNamespace, _candHeightKey)
	switch errors.Cause(err) {
	case nil:
		cbi.latestCandidatesHeight = byteutil.BytesToUint64BigEndian(ret)
	case db.ErrNotExist:
		cbi.latestCandidatesHeight = 0
	default:
		return err
	}

	ret, err = cbi.kvStore.Get(StakingMetaNamespace, _latestCandidatesHash)
	switch errors.Cause(err) {
	case nil:
		cbi.latestCandidatesHash = hash.BytesToHash160(ret)
	case db.ErrNotExist:
		cbi.latestCandidatesHash = hash.ZeroHash160
	default:
		return err
	}

	ret, err = cbi.kvStore.Get(StakingMetaNamespace, _bucketHeightKey)
	switch errors.Cause(err) {
	case nil:
		cbi.latestBucketsHeight = byteutil.BytesToUint64BigEndian(ret)
	case db.ErrNotExist:
		cbi.latestBucketsHeight = 0
	default:
		return err
	}

	ret, err = cbi.kvStore.Get(StakingMetaNamespace, _latestBucketsHash)
	switch errors.Cause(err) {
	case nil:
		cbi.latestBucketsHash = hash.BytesToHash160(ret)
	case db.ErrNotExist:
		cbi.latestBucketsHash = hash.ZeroHash160
	default:
		return err
	}
	cbi.invalidateBucketsCacheLocked()
	return nil
}

// Stop stops the indexer
func (cbi *CandidatesBucketsIndexer) Stop(ctx context.Context) error {
	cbi.mu.Lock()
	defer cbi.mu.Unlock()
	cbi.invalidateBucketsCacheLocked()
	return cbi.kvStore.Stop(ctx)
}

// PutCandidates puts candidates into indexer
func (cbi *CandidatesBucketsIndexer) PutCandidates(height uint64, candidates *iotextypes.CandidateListV2) error {
	candidatesBytes, err := proto.Marshal(candidates)
	if err != nil {
		return err
	}

	cbi.mu.Lock()
	defer cbi.mu.Unlock()
	if err := cbi.putToIndexer(StakingCandidatesNamespace, height, candidatesBytes); err != nil {
		return err
	}
	cbi.latestCandidatesHeight = height
	return nil
}

// GetCandidates gets candidates from indexer given epoch start height
func (cbi *CandidatesBucketsIndexer) GetCandidates(height uint64, offset, limit uint32) (*iotextypes.CandidateListV2, uint64, error) {
	cbi.mu.RLock()
	if height > cbi.latestCandidatesHeight {
		height = cbi.latestCandidatesHeight
	}
	ret, err := getFromIndexer(cbi.kvStore, StakingCandidatesNamespace, height)
	cbi.mu.RUnlock()
	candidateList := &iotextypes.CandidateListV2{}
	cause := errors.Cause(err)
	if cause == db.ErrNotExist || cause == db.ErrBucketNotExist {
		return candidateList, height, nil
	}
	if err != nil {
		return nil, height, err
	}
	if err := proto.Unmarshal(ret, candidateList); err != nil {
		return nil, height, err
	}
	// fill id if it's empty for backward compatibility before sorting
	for i := range candidateList.Candidates {
		if candidateList.Candidates[i].Id == "" {
			candidateList.Candidates[i].Id = candidateList.Candidates[i].OwnerAddress
		}
	}
	sortCandidateV2s(candidateList.Candidates)
	start, end, ok := pageBounds(len(candidateList.Candidates), offset, limit)
	if !ok {
		return &iotextypes.CandidateListV2{}, height, nil
	}
	candidateList.Candidates = candidateList.Candidates[start:end]
	return candidateList, height, nil
}

// PutBuckets puts vote buckets into indexer
func (cbi *CandidatesBucketsIndexer) PutBuckets(height uint64, buckets *iotextypes.VoteBucketList) error {
	bucketsBytes, err := proto.Marshal(buckets)
	if err != nil {
		return err
	}

	cbi.mu.Lock()
	defer cbi.mu.Unlock()
	if err := cbi.putToIndexer(StakingBucketsNamespace, height, bucketsBytes); err != nil {
		return err
	}
	cbi.latestBucketsHeight = height
	cbi.invalidateBucketsCacheLocked()
	return nil
}

// GetBuckets gets vote buckets from indexer given epoch start height
func (cbi *CandidatesBucketsIndexer) GetBuckets(height uint64, offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error) {
	all, resolvedHeight, _, err := cbi.loadAllBuckets(height, false)
	if err != nil {
		return nil, resolvedHeight, err
	}
	start, end, ok := pageBounds(len(all), offset, limit)
	if !ok {
		return &iotextypes.VoteBucketList{}, resolvedHeight, nil
	}
	page := make([]*iotextypes.VoteBucket, end-start)
	copy(page, all[start:end])
	return &iotextypes.VoteBucketList{Buckets: page}, resolvedHeight, nil
}

// getAllBucketsAtExactHeight returns all native buckets from the indexer if
// and only if the indexer has a snapshot covering height (i.e., height is at
// most latestBucketsHeight and at or after the earliest indexed snapshot).
// Otherwise ok is false so callers can fall back to the state reader at height
// without mixing snapshots from different heights.
func (cbi *CandidatesBucketsIndexer) getAllBucketsAtExactHeight(height uint64) (*iotextypes.VoteBucketList, bool, error) {
	all, _, ok, err := cbi.loadAllBuckets(height, true)
	if err != nil || !ok {
		return nil, false, err
	}
	return &iotextypes.VoteBucketList{Buckets: all}, true, nil
}

func (cbi *CandidatesBucketsIndexer) loadAllBuckets(height uint64, exactOnly bool) ([]*iotextypes.VoteBucket, uint64, bool, error) {
	cbi.mu.RLock()
	if exactOnly {
		if height > cbi.latestBucketsHeight {
			cbi.mu.RUnlock()
			return nil, 0, false, nil
		}
	} else if height > cbi.latestBucketsHeight {
		height = cbi.latestBucketsHeight
	}
	if cbi.cachedBucketsValid && cbi.cachedBucketsHeight == height {
		cached := cbi.cachedBuckets
		cbi.mu.RUnlock()
		return cached, height, true, nil
	}
	gen := cbi.bucketsGen
	ret, err := getFromIndexer(cbi.kvStore, StakingBucketsNamespace, height)
	cbi.mu.RUnlock()

	cause := errors.Cause(err)
	if cause == db.ErrNotExist || cause == db.ErrBucketNotExist {
		if exactOnly {
			return nil, 0, false, nil
		}
		return nil, height, true, nil
	}
	if err != nil {
		return nil, height, false, err
	}
	buckets := &iotextypes.VoteBucketList{}
	if err := proto.Unmarshal(ret, buckets); err != nil {
		return nil, height, false, err
	}
	all := buckets.Buckets[:len(buckets.Buckets):len(buckets.Buckets)]
	cbi.mu.Lock()
	if cbi.bucketsGen == gen {
		cbi.cachedBucketsHeight = height
		cbi.cachedBuckets = all
		cbi.cachedBucketsValid = true
	}
	cbi.mu.Unlock()
	return all, height, true, nil
}

func (cbi *CandidatesBucketsIndexer) invalidateBucketsCacheLocked() {
	cbi.bucketsGen++
	cbi.cachedBucketsValid = false
	cbi.cachedBuckets = nil
}

// pageBounds returns the [start, end) slice bounds of the page described by
// offset and limit within a list of the given length. ok is false when offset
// is at or beyond the end of the list. The bounds are computed in uint64. A
// zero limit yields an empty page (start == end).
func pageBounds(length int, offset, limit uint32) (start, end uint64, ok bool) {
	total := uint64(length)
	start = uint64(offset)
	if start >= total {
		return 0, 0, false
	}
	return start, min(start+uint64(limit), total), true
}

func (cbi *CandidatesBucketsIndexer) putToIndexer(ns string, height uint64, data []byte) error {
	var (
		h          = hash.Hash160b(data)
		dataExist  bool
		heightKey  []byte
		latestHash []byte
	)
	switch ns {
	case StakingCandidatesNamespace:
		dataExist = (h == cbi.latestCandidatesHash)
		heightKey = _candHeightKey
		latestHash = _latestCandidatesHash
	case StakingBucketsNamespace:
		dataExist = (h == cbi.latestBucketsHash)
		heightKey = _bucketHeightKey
		latestHash = _latestBucketsHash
	default:
		return ErrTypeAssertion
	}

	heightBytes := byteutil.Uint64ToBytesBigEndian(height)
	if dataExist {
		// same bytes already exist, do nothing
		return cbi.kvStore.Put(StakingMetaNamespace, heightKey, heightBytes)
	}

	// update latest height
	b := batch.NewBatch()
	b.Put(ns, heightBytes, data, "failed to write data bytes")
	b.Put(StakingMetaNamespace, heightKey, heightBytes, "failed to update indexer height")
	b.Put(StakingMetaNamespace, latestHash, h[:], "failed to update latest hash")
	if err := cbi.kvStore.WriteBatch(b); err != nil {
		return err
	}
	// update latest hash
	if ns == StakingCandidatesNamespace {
		cbi.latestCandidatesHash = h
	} else {
		cbi.latestBucketsHash = h
	}
	return nil
}

func getFromIndexer(kv db.KVStoreForRangeIndex, ns string, height uint64) ([]byte, error) {
	b, err := kv.Get(ns, byteutil.Uint64ToBytesBigEndian(height))
	switch errors.Cause(err) {
	case nil:
		return b, nil
	case db.ErrNotExist:
		// height does not exist, fallback to previous height
		return kv.SeekPrev([]byte(ns), height)
	default:
		return nil, err
	}
}
