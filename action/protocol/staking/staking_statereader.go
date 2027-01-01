// Copyright (c) 2023 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"cmp"
	"context"
	"math/big"
	"reflect"
	"slices"
	"sync"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/state"
)

type (
	// nativeBucketsCache caches the full native bucket slice for the most
	// recently queried (StateReader, height) pair so consecutive paginated reads
	// at the same committed height avoid re-scanning every native bucket from DB.
	nativeBucketsCache struct {
		mu      sync.RWMutex
		sr      protocol.StateReader
		height  uint64
		valid   bool
		buckets []*VoteBucket
	}

	// compositeStakingStateReader is the compositive staking state reader, which combine native and contract staking
	compositeStakingStateReader struct {
		contractIndexers    []ContractStakingIndexer
		nativeIndexer       *CandidatesBucketsIndexer
		nativeSR            CandidateStateReader
		nativeCache         *nativeBucketsCache
		calculateVoteWeight func(v *VoteBucket, selfStake bool) *big.Int
	}
)

func isComparableStateReader(sr protocol.StateReader) bool {
	if sr == nil {
		return false
	}
	return reflect.TypeOf(sr).Comparable()
}

func (c *nativeBucketsCache) get(sr protocol.StateReader, height uint64) ([]*VoteBucket, bool) {
	if height == 0 || !isComparableStateReader(sr) {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.valid || c.height != height || c.sr != sr {
		return nil, false
	}
	return c.buckets, true
}

func (c *nativeBucketsCache) set(sr protocol.StateReader, height uint64, buckets []*VoteBucket) {
	if height == 0 || !isComparableStateReader(sr) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sr = sr
	c.height = height
	c.buckets = buckets[:len(buckets):len(buckets)]
	c.valid = true
}

// newCompositeStakingStateReader creates a new compositive staking state reader
func newCompositeStakingStateReader(nativeIndexer *CandidatesBucketsIndexer, sr protocol.StateReader, calculateVoteWeight func(v *VoteBucket, selfStake bool) *big.Int, contractIndexers ...ContractStakingIndexer) (*compositeStakingStateReader, error) {
	nativeSR, err := ConstructBaseView(sr)
	if err != nil {
		return nil, err
	}
	return &compositeStakingStateReader{
		contractIndexers:    contractIndexers,
		nativeIndexer:       nativeIndexer,
		nativeSR:            nativeSR,
		calculateVoteWeight: calculateVoteWeight,
	}, nil
}

func (c *compositeStakingStateReader) loadNativeBuckets(inputHeight uint64) ([]*VoteBucket, uint64, error) {
	sr := c.nativeSR.SR()
	if c.nativeCache != nil && inputHeight > 0 {
		if cached, ok := c.nativeCache.get(sr, inputHeight); ok {
			return cached, inputHeight, nil
		}
	}
	nativeBuckets, height, err := c.nativeSR.NativeBuckets()
	if err != nil {
		return nil, height, err
	}
	// Only populate the cache when the height observed before reading matches
	// the locked height returned by States() so a concurrent block commit
	// between NumOfNativeBucket() and States() cannot poison height+1.
	if c.nativeCache != nil && height > 0 && height == inputHeight {
		c.nativeCache.set(sr, height, nativeBuckets)
	}
	return nativeBuckets, height, nil
}

func (c *compositeStakingStateReader) readNativeStateBuckets(_ context.Context, req *iotexapi.ReadStakingDataRequest_VoteBuckets) (*iotextypes.VoteBucketList, uint64, error) {
	inputHeight, err := c.nativeSR.SR().Height()
	if err != nil {
		return nil, 0, err
	}
	all, height, err := c.loadNativeBuckets(inputHeight)
	if err != nil {
		return nil, height, err
	}
	offset := int(req.GetPagination().GetOffset())
	limit := int(req.GetPagination().GetLimit())
	buckets := getPageOfBuckets(all, offset, limit)
	pbBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), buckets)
	return pbBuckets, height, err
}

func (c *compositeStakingStateReader) readStateBuckets(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBuckets) (*iotextypes.VoteBucketList, uint64, error) {
	// get height arg
	inputHeight, err := c.nativeSR.SR().Height()
	if err != nil {
		return nil, 0, err
	}
	epochStartHeight := inputHeight
	if rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx)); rp != nil {
		epochStartHeight = rp.GetEpochHeight(rp.GetEpochNum(inputHeight))
	}

	offset := req.GetPagination().GetOffset()
	limit := req.GetPagination().GetLimit()

	if !c.isContractStakingEnabled() {
		if epochStartHeight != 0 && c.nativeIndexer != nil {
			// read native buckets from indexer (paginated once)
			return c.nativeIndexer.GetBuckets(epochStartHeight, offset, limit)
		}
		// read native buckets from state (paginated once)
		return c.readNativeStateBuckets(ctx, req)
	}

	var (
		indexedNative *iotextypes.VoteBucketList
		nativeBuckets []*VoteBucket
		height        uint64
	)
	// Only reuse the native epoch-boundary snapshot when its height matches
	// inputHeight; otherwise fall back to nativeSR so native and contract
	// buckets come from the same height.
	if epochStartHeight != 0 && epochStartHeight == inputHeight && c.nativeIndexer != nil {
		bkts, ok, err := c.nativeIndexer.getAllBucketsAtExactHeight(inputHeight)
		if err != nil {
			return nil, 0, err
		}
		if ok {
			indexedNative = bkts
			height = inputHeight
		}
	}
	if indexedNative == nil {
		nativeBuckets, height, err = c.loadNativeBuckets(inputHeight)
		if err != nil {
			return nil, 0, err
		}
	}

	nativeLen := len(nativeBuckets)
	if indexedNative != nil {
		nativeLen = len(indexedNative.Buckets)
	}

	// Only query contract indexers when the requested page extends past the
	// native buckets slice.
	var nftBuckets []*VoteBucket
	if limit > 0 && uint64(offset)+uint64(limit) > uint64(nativeLen) {
		for _, indexer := range c.contractIndexers {
			bkts, err := indexer.Buckets(height)
			if err != nil {
				return nil, 0, err
			}
			nftBuckets = appendSortedBuckets(nftBuckets, bkts)
		}
	}
	nStart, nEnd, cStart, cEnd := compositePageBounds(nativeLen, len(nftBuckets), offset, limit)

	res := &iotextypes.VoteBucketList{
		Buckets: make([]*iotextypes.VoteBucket, 0, (nEnd-nStart)+(cEnd-cStart)),
	}
	if nEnd > nStart {
		if indexedNative != nil {
			res.Buckets = append(res.Buckets, indexedNative.Buckets[nStart:nEnd]...)
		} else {
			nativeIoTeXBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), nativeBuckets[nStart:nEnd])
			if err != nil {
				return nil, 0, err
			}
			res.Buckets = append(res.Buckets, nativeIoTeXBuckets.Buckets...)
		}
	}
	if cEnd > cStart {
		lsdIoTeXBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), nftBuckets[cStart:cEnd])
		if err != nil {
			return nil, 0, err
		}
		res.Buckets = append(res.Buckets, lsdIoTeXBuckets.Buckets...)
	}
	return res, height, nil
}

func (c *compositeStakingStateReader) readStateBucketsByVoter(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByVoter) (*iotextypes.VoteBucketList, uint64, error) {
	if !c.isContractStakingEnabled() {
		return c.nativeSR.readStateBucketsByVoter(ctx, req)
	}

	voter, err := address.FromString(req.GetVoterAddress())
	if err != nil {
		return nil, 0, err
	}
	indices, height, err := c.nativeSR.NativeBucketIndicesByVoter(voter)
	var nativeBuckets []*VoteBucket
	switch {
	case errors.Cause(err) == state.ErrStateNotExist:
		if height == 0 {
			height = c.nativeSR.Height()
		}
	case err != nil:
		return nil, height, err
	case indices != nil:
		nativeBuckets, err = c.nativeSR.NativeBucketsWithIndices(*indices)
		if err != nil {
			return nil, height, err
		}
	}

	// read LSD buckets (sorted deterministically per contract before slicing)
	nftBuckets := make([]*VoteBucket, 0)
	for _, indexer := range c.contractIndexers {
		bkts, err := indexer.Buckets(height)
		if err != nil {
			return nil, 0, err
		}
		nftBuckets = appendSortedBuckets(nftBuckets, filterBucketsByVoter(bkts, req.GetVoterAddress()))
	}
	return c.paginateCompositeVoteBuckets(nativeBuckets, nftBuckets, height, req.GetPagination().GetOffset(), req.GetPagination().GetLimit())
}

func (c *compositeStakingStateReader) readStateBucketsByCandidate(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate) (*iotextypes.VoteBucketList, uint64, error) {
	if !c.isContractStakingEnabled() {
		return c.nativeSR.readStateBucketsByCandidate(ctx, req)
	}

	candidate := c.nativeSR.GetCandidateByName(req.GetCandName())
	if candidate == nil {
		return &iotextypes.VoteBucketList{}, c.nativeSR.Height(), nil
	}
	indices, height, err := c.nativeSR.NativeBucketIndicesByCandidate(candidate.GetIdentifier())
	var nativeBuckets []*VoteBucket
	switch {
	case errors.Cause(err) == state.ErrStateNotExist:
		if height == 0 {
			height = c.nativeSR.Height()
		}
	case err != nil:
		return nil, height, err
	case indices != nil:
		nativeBuckets, err = c.nativeSR.NativeBucketsWithIndices(*indices)
		if err != nil {
			return nil, height, err
		}
	}

	// read nft buckets (sorted deterministically per contract before slicing)
	nftBuckets := make([]*VoteBucket, 0)
	for _, indexer := range c.contractIndexers {
		bkts, err := indexer.BucketsByCandidate(candidate.GetIdentifier(), height)
		if err != nil {
			return nil, 0, err
		}
		nftBuckets = appendSortedBuckets(nftBuckets, bkts)
	}
	return c.paginateCompositeVoteBuckets(nativeBuckets, nftBuckets, height, req.GetPagination().GetOffset(), req.GetPagination().GetLimit())
}

func (c *compositeStakingStateReader) paginateCompositeVoteBuckets(nativeBuckets, nftBuckets []*VoteBucket, height uint64, offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error) {
	nStart, nEnd, cStart, cEnd := compositePageBounds(len(nativeBuckets), len(nftBuckets), offset, limit)
	res := &iotextypes.VoteBucketList{
		Buckets: make([]*iotextypes.VoteBucket, 0, (nEnd-nStart)+(cEnd-cStart)),
	}
	if nEnd > nStart {
		nativeIoTeXBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), nativeBuckets[nStart:nEnd])
		if err != nil {
			return nil, 0, err
		}
		res.Buckets = append(res.Buckets, nativeIoTeXBuckets.Buckets...)
	}
	if cEnd > cStart {
		lsdIoTeXBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), nftBuckets[cStart:cEnd])
		if err != nil {
			return nil, 0, err
		}
		res.Buckets = append(res.Buckets, lsdIoTeXBuckets.Buckets...)
	}
	return res, height, nil
}

// compositePageBounds splits a single (offset, limit) page request over the
// logical concatenation of firstLen items followed by secondLen items without
// uint32 overflow.
func compositePageBounds(firstLen, secondLen int, offset, limit uint32) (firstStart, firstEnd, secondStart, secondEnd int) {
	if limit == 0 {
		return 0, 0, 0, 0
	}
	start := uint64(offset)
	end := start + uint64(limit)
	n1 := uint64(firstLen)
	n2 := uint64(secondLen)

	if start < n1 {
		firstStart = int(start)
		firstEnd = int(min(end, n1))
	}
	if end > n1 {
		var s2 uint64
		if start > n1 {
			s2 = start - n1
		}
		if s2 < n2 {
			secondStart = int(s2)
			secondEnd = int(min(end-n1, n2))
		}
	}
	return firstStart, firstEnd, secondStart, secondEnd
}

func (c *compositeStakingStateReader) readStateBucketByIndices(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes) (*iotextypes.VoteBucketList, uint64, error) {
	// bound and deduplicate the indices once, so that the native reader and
	// every contract indexer are handed the same normalized list
	indices, err := normalizeReadStateBucketIndices(req.GetIndex())
	if err != nil {
		return nil, 0, err
	}
	// read native buckets
	buckets, height, err := c.nativeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
	if err != nil {
		return nil, 0, err
	}
	if !c.isContractStakingEnabled() {
		return buckets, height, nil
	}

	// read nft buckets
	nftBuckets := make([]*VoteBucket, 0)
	for _, indexer := range c.contractIndexers {
		bkts, err := indexer.BucketsByIndices(indices, height)
		if err != nil {
			return nil, 0, err
		}
		nftBuckets = append(nftBuckets, bkts...)
	}
	lsbIoTeXBuckets, err := toIoTeXTypesVoteBucketList(c.nativeSR.SR(), nftBuckets)
	if err != nil {
		return nil, 0, err
	}
	// merge native and LSD buckets
	buckets.Buckets = append(buckets.Buckets, lsbIoTeXBuckets.Buckets...)
	return buckets, height, nil
}

func (c *compositeStakingStateReader) readStateBucketCount(ctx context.Context, req *iotexapi.ReadStakingDataRequest_BucketsCount) (*iotextypes.BucketsCount, uint64, error) {
	bucketCnt, height, err := c.nativeSR.readStateBucketCount(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	if !c.isContractStakingEnabled() {
		return bucketCnt, height, nil
	}
	for _, indexer := range c.contractIndexers {
		buckets, err := indexer.Buckets(height)
		if err != nil {
			return nil, 0, err
		}
		bucketCnt.Active += uint64(len(buckets))
		tbc, err := indexer.TotalBucketCount(height)
		if err != nil {
			return nil, 0, err
		}
		bucketCnt.Total += tbc
	}
	return bucketCnt, height, nil
}

func (c *compositeStakingStateReader) readStateCandidates(ctx context.Context, req *iotexapi.ReadStakingDataRequest_Candidates) (*iotextypes.CandidateListV2, uint64, error) {
	// get height arg
	inputHeight, err := c.nativeSR.SR().Height()
	if err != nil {
		return nil, 0, err
	}
	epochStartHeight := inputHeight
	if rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx)); rp != nil {
		epochStartHeight = rp.GetEpochHeight(rp.GetEpochNum(inputHeight))
	}

	// read native candidates
	var (
		candidates *iotextypes.CandidateListV2
		height     uint64
	)
	if epochStartHeight != 0 && c.nativeIndexer != nil {
		// read candidates from indexer
		candidates, height, err = c.nativeIndexer.GetCandidates(epochStartHeight, req.GetPagination().GetOffset(), req.GetPagination().GetLimit())
		if err != nil {
			return nil, 0, err
		}
	} else {
		// read candidates from native state
		candidates, height, err = c.nativeSR.readStateCandidates(ctx, req)
		if err != nil {
			return nil, 0, err
		}
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.AddContractStakingVotes || !fCtx.StoreVoteOfNFTBucketIntoView {
		return candidates, height, nil
	}
	if !c.isContractStakingEnabled() {
		return candidates, height, nil
	}
	for _, candidate := range candidates.Candidates {
		for _, indexer := range c.contractIndexers {
			if err = c.addContractStakingVotes(ctx, candidate, indexer, height); err != nil {
				return nil, 0, err
			}
		}
	}
	return candidates, height, nil
}

func (c *compositeStakingStateReader) readStateCandidateByName(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByName) (*iotextypes.CandidateV2, uint64, error) {
	candidate, height, err := c.nativeSR.readStateCandidateByName(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	if !c.isContractStakingEnabled() {
		return candidate, height, nil
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.AddContractStakingVotes || !fCtx.StoreVoteOfNFTBucketIntoView {
		return candidate, height, nil
	}
	for _, indexer := range c.contractIndexers {
		if err := c.addContractStakingVotes(ctx, candidate, indexer, height); err != nil {
			return nil, 0, err
		}
	}
	return candidate, height, nil
}

func (c *compositeStakingStateReader) readStateCandidateByAddress(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByAddress) (*iotextypes.CandidateV2, uint64, error) {
	candidate, height, err := c.nativeSR.readStateCandidateByAddress(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	if !c.isContractStakingEnabled() {
		return candidate, height, nil
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.AddContractStakingVotes || !fCtx.StoreVoteOfNFTBucketIntoView {
		return candidate, height, nil
	}
	for _, indexer := range c.contractIndexers {
		if err := c.addContractStakingVotes(ctx, candidate, indexer, height); err != nil {
			return nil, 0, err
		}
	}
	return candidate, height, nil
}

func (c *compositeStakingStateReader) readStateTotalStakingAmount(ctx context.Context, _ *iotexapi.ReadStakingDataRequest_TotalStakingAmount) (*iotextypes.AccountMeta, uint64, error) {
	// read native total staking amount
	accountMeta, height, err := c.nativeSR.readStateTotalStakingAmount(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	amount, ok := big.NewInt(0).SetString(accountMeta.Balance, 10)
	if !ok {
		return nil, 0, errors.Errorf("invalid balance %s", accountMeta.Balance)
	}
	if !c.isContractStakingEnabled() {
		return accountMeta, height, nil
	}
	// add contract staking amount
	for _, indexer := range c.contractIndexers {
		bkts, err := indexer.Buckets(height)
		if err != nil {
			return nil, 0, err
		}
		for _, bucket := range bkts {
			amount.Add(amount, bucket.StakedAmount)
		}
	}

	accountMeta.Balance = amount.String()
	return accountMeta, height, nil
}

func (c *compositeStakingStateReader) readStateContractStakingBucketTypes(ctx context.Context, req *iotexapi.ReadStakingDataRequest_ContractStakingBucketTypes) (*iotextypes.ContractStakingBucketTypeList, uint64, error) {
	if !c.isContractStakingEnabled() {
		return &iotextypes.ContractStakingBucketTypeList{}, c.nativeSR.Height(), nil
	}
	height := c.nativeSR.Height()
	var targetIndexer ContractStakingIndexerWithBucketType
	for _, indexer := range c.contractIndexers {
		if indexer.ContractAddress().String() == req.GetContractAddress() {
			if bt, ok := indexer.(ContractStakingIndexerWithBucketType); ok {
				targetIndexer = bt
			}
			break
		}
	}
	if targetIndexer == nil {
		return &iotextypes.ContractStakingBucketTypeList{}, height, nil
	}
	bts, err := targetIndexer.BucketTypes(height)
	if err != nil {
		return nil, 0, err
	}
	pbBts := make([]*iotextypes.ContractStakingBucketType, 0, len(bts))
	for _, bt := range bts {
		pbBts = append(pbBts, &iotextypes.ContractStakingBucketType{
			StakedAmount:   bt.Amount.String(),
			StakedDuration: uint32(bt.Duration),
		})
	}
	return &iotextypes.ContractStakingBucketTypeList{BucketTypes: pbBts}, height, nil
}

func (c *compositeStakingStateReader) isContractStakingEnabled() bool {
	return len(c.contractIndexers) > 0
}

func (c *compositeStakingStateReader) addContractStakingVotes(ctx context.Context, candidate *iotextypes.CandidateV2, contractStakingSR ContractStakingIndexer, height uint64) error {
	votes, ok := big.NewInt(0).SetString(candidate.TotalWeightedVotes, 10)
	if !ok {
		return errors.Errorf("invalid total weighted votes %s", candidate.TotalWeightedVotes)
	}
	addr, err := address.FromString(candidate.GetId())
	if err != nil {
		return err
	}
	bkts, err := contractStakingSR.BucketsByCandidate(addr, height)
	if err != nil {
		return errors.Wrap(err, "failed to get BucketsByCandidate from contractStakingIndexerV2")
	}
	for _, b := range bkts {
		if b.isUnstaked() {
			continue
		}
		votes.Add(votes, c.calculateVoteWeight(b, false))
	}
	candidate.TotalWeightedVotes = votes.String()
	return nil
}

func filterBucketsByVoter(buckets []*VoteBucket, voterAddress string) []*VoteBucket {
	var filtered []*VoteBucket
	for _, bucket := range buckets {
		if bucket.Owner.String() == voterAddress {
			filtered = append(filtered, bucket)
		}
	}
	return filtered
}

// appendSortedBuckets appends src to dst and sorts the newly appended range by
// bucket Index ascending without mutating src.
func appendSortedBuckets(dst, src []*VoteBucket) []*VoteBucket {
	if len(src) == 0 {
		return dst
	}
	start := len(dst)
	dst = append(dst, src...)
	slices.SortFunc(dst[start:], func(a, b *VoteBucket) int {
		return cmp.Compare(a.Index, b.Index)
	})
	return dst
}
