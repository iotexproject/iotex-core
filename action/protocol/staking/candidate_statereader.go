// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"cmp"
	"context"
	"math/big"
	"slices"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/eracow"
	"github.com/iotexproject/iotex-core/v2/state"
)

type (
	// NativeBucketGetByIndex related to obtaining bucket by index
	NativeBucketGetByIndex interface {
		NativeBucket(index uint64) (*VoteBucket, error)
	}
	// CandidateByAddressReader reads candidates directly from staking state.
	CandidateByAddressReader interface {
		CandidateByAddress(address.Address) (*Candidate, uint64, error)
	}
	// ReadState related to read bucket and candidate by request
	ReadState interface {
		readStateBuckets(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBuckets) (*iotextypes.VoteBucketList, uint64, error)
		readStateBucketsByVoter(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByVoter) (*iotextypes.VoteBucketList, uint64, error)
		readStateBucketsByCandidate(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate) (*iotextypes.VoteBucketList, uint64, error)
		readStateBucketByIndices(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes) (*iotextypes.VoteBucketList, uint64, error)
		readStateBucketCount(ctx context.Context, _ *iotexapi.ReadStakingDataRequest_BucketsCount) (*iotextypes.BucketsCount, uint64, error)
		readStateCandidates(ctx context.Context, req *iotexapi.ReadStakingDataRequest_Candidates) (*iotextypes.CandidateListV2, uint64, error)
		readStateCandidateByName(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByName) (*iotextypes.CandidateV2, uint64, error)
		readStateCandidateByAddress(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByAddress) (*iotextypes.CandidateV2, uint64, error)
		readStateTotalStakingAmount(ctx context.Context, _ *iotexapi.ReadStakingDataRequest_TotalStakingAmount) (*iotextypes.AccountMeta, uint64, error)
	}
	// CandidateStateReader contains candidate center and bucket pool
	CandidateStateReader interface {
		NativeBucketGetByIndex
		NumOfNativeBucket() (uint64, error)
		NativeBuckets() ([]*VoteBucket, uint64, error)
		NativeBucketsWithIndices(indices BucketIndices) ([]*VoteBucket, error)
		NativeBucketIndices(addr address.Address, prefix byte) (*BucketIndices, uint64, error)
		NativeBucketIndicesByVoter(addr address.Address) (*BucketIndices, uint64, error)
		NativeBucketIndicesByCandidate(addr address.Address) (*BucketIndices, uint64, error)
		FrozenNativeBucket(eracow.Window, uint64) (*VoteBucket, error)
		FrozenNativeBucketIndices(eracow.Window, address.Address) (BucketIndices, error)
		CandidateByAddress(name address.Address) (*Candidate, uint64, error)
		CreateCandidateCenter(ctx protocol.FeatureCtx) (*CandidateCenter, uint64, error)
		ReadState
		Height() uint64
		SR() protocol.StateReader
		BaseView() *viewData
		NewBucketPool(enableSMStorage bool) (*BucketPool, error)
		GetCandidateByName(string) *Candidate
		GetCandidateByOwner(address.Address) *Candidate
		AllCandidates() CandidateList
		TotalStakedAmount() *big.Int
		ActiveBucketsCount() uint64
		ContainsSelfStakingBucket(index uint64) bool
		GetByIdentifier(address.Address) *Candidate
	}

	candSR struct {
		protocol.StateReader
		height uint64
		view   *viewData
	}
)

func newCandidateStateReader(sr protocol.StateReader) CandidateStateReader {
	return &candSR{
		StateReader: sr,
	}
}

// NewCandidateByAddressReader returns the state-backed candidate lookup for sr.
// Its narrow interface is safe for historical and archive readers, which do
// not carry the live staking view required by the full CandidateStateReader.
func NewCandidateByAddressReader(sr protocol.StateReader) CandidateByAddressReader {
	return newCandidateStateReader(sr)
}

// CandidateIdentifiersFor enumerates the identifier of every candidate record sr
// can see. Like NewCandidateByAddressReader it goes straight to state, so it is
// usable by historical and archive readers that carry no live staking view; it is
// also a plain full-namespace read rather than an ordered range scan, which the
// erigon-backed historical store does not serve.
func CandidateIdentifiersFor(sr protocol.StateReader) ([]address.Address, error) {
	if sr == nil {
		return nil, ErrMissingField
	}
	_, iter, err := sr.States(
		protocol.NamespaceOption(_candidateNameSpace),
		protocol.ObjectOption(&Candidate{}),
	)
	switch errors.Cause(err) {
	case nil:
	case state.ErrStateNotExist:
		return nil, nil
	default:
		return nil, err
	}
	ids := make([]address.Address, 0, iter.Size())
	for i := 0; i < iter.Size(); i++ {
		c := &Candidate{}
		if _, err := iter.Next(c); err != nil {
			return nil, errors.Wrap(err, "failed to deserialize candidate")
		}
		ids = append(ids, c.GetIdentifier())
	}
	return ids, nil
}

func (c *candSR) Height() uint64 {
	return c.height
}

func (c *candSR) SR() protocol.StateReader {
	return c.StateReader
}

func (c *candSR) BaseView() *viewData {
	return c.view
}

func (c *candSR) GetCandidateByName(name string) *Candidate {
	return c.view.candCenter.GetByName(name)
}

func (c *candSR) GetCandidateByOwner(owner address.Address) *Candidate {
	return c.view.candCenter.GetByOwner(owner)
}

func (c *candSR) GetByIdentifier(id address.Address) *Candidate {
	return c.view.candCenter.GetByIdentifier(id)
}

func (c *candSR) AllCandidates() CandidateList {
	return c.view.candCenter.All()
}

func (c *candSR) ContainsSelfStakingBucket(index uint64) bool {
	return c.view.candCenter.ContainsSelfStakingBucket(index)
}

func (c *candSR) TotalStakedAmount() *big.Int {
	return c.view.bucketPool.Total()
}

func (c *candSR) ActiveBucketsCount() uint64 {
	return c.view.bucketPool.Count()
}

// ConstructBaseView returns a candidate state reader that reflects the base view
// it will be used read-only
func ConstructBaseView(sr protocol.StateReader) (CandidateStateReader, error) {
	if sr == nil {
		return nil, ErrMissingField
	}

	height, err := sr.Height()
	if err != nil {
		return nil, err
	}
	v, err := sr.ReadView(_protocolID)
	if err != nil {
		return nil, err
	}

	view, ok := v.(*viewData)
	if !ok {
		return nil, errors.Wrap(ErrTypeAssertion, "expecting *ViewData")
	}
	return &candSR{
		StateReader: sr,
		height:      height,
		view: &viewData{
			candCenter:     view.candCenter,
			bucketPool:     view.bucketPool,
			contractsStake: view.contractsStake,
		},
	}, nil
}

// CreateBaseView creates the base view from state reader
func CreateBaseView(ctx protocol.FeatureCtx, sr protocol.StateReader, enableSMStorage bool) (*viewData, uint64, error) {
	if sr == nil {
		return nil, 0, ErrMissingField
	}

	csr := newCandidateStateReader(sr)
	center, height, err := csr.CreateCandidateCenter(ctx)
	if err != nil {
		return nil, height, err
	}

	pool, err := csr.NewBucketPool(enableSMStorage)
	if err != nil {
		return nil, height, err
	}

	return &viewData{
		candCenter: center,
		bucketPool: pool,
	}, height, nil
}

func (c *candSR) NumOfNativeBucket() (uint64, error) {
	var tc totalBucketCount
	_, err := c.State(
		&tc,
		protocol.NamespaceOption(_stakingNameSpace),
		protocol.KeyOption(TotalBucketKey))
	return tc.count, err
}

func (c *candSR) NativeBucket(index uint64) (*VoteBucket, error) {
	var (
		vb  VoteBucket
		err error
	)
	if _, err = c.State(&vb, nativeBucketStateOpts(index)...); err != nil {
		return nil, err
	}
	var tc totalBucketCount
	if _, err := c.State(
		&tc,
		protocol.NamespaceOption(_stakingNameSpace),
		protocol.KeyOption(TotalBucketKey)); err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}
	if errors.Cause(err) == state.ErrStateNotExist && index < tc.Count() {
		return nil, ErrWithdrawnBucket
	}
	return &vb, nil
}

// FrozenNativeBucket reads a native bucket as of the era freeze height.
func (c *candSR) FrozenNativeBucket(window eracow.Window, index uint64) (*VoteBucket, error) {
	if !window.Open() {
		return nil, errors.New("staking: no era window open")
	}
	if !window.NativeBucketExisted(index) {
		return nil, errors.Wrapf(eracow.ErrBucketPostFreeze, "native bucket %d", index)
	}
	vb := &VoteBucket{}
	err := eracow.Resolve(
		c.StateReader, window.FreezeHeight,
		eracow.KindNativeBucket, eracow.NativeBucketSubkey(index),
		vb,
		nativeBucketStateOpts(index)...,
	)
	switch {
	case err == nil:
		vb.Index = index
		return vb, nil
	case errors.Is(err, eracow.ErrNotFrozen):
		return nil, errors.Wrapf(eracow.ErrBucketPostFreeze, "native bucket %d", index)
	default:
		return nil, err
	}
}

// FrozenNativeBucketIndices reads a voter's native bucket index list as of the
// era freeze height. An absent list is returned as nil without an error.
func (c *candSR) FrozenNativeBucketIndices(window eracow.Window, voter address.Address) (BucketIndices, error) {
	if !window.Open() {
		return nil, errors.New("staking: no era window open")
	}
	var bis BucketIndices
	err := eracow.Resolve(
		c.StateReader, window.FreezeHeight,
		eracow.KindNativeVoterIndex, eracow.AddrSubkey(voter.Bytes()),
		&bis,
		nativeBucketIndexStateOpts(voter, _voterIndex)...,
	)
	switch {
	case err == nil:
		return bis, nil
	case errors.Is(err, eracow.ErrNotFrozen), errors.Cause(err) == state.ErrStateNotExist:
		return nil, nil
	default:
		return nil, err
	}
}

func (c *candSR) NativeBuckets() ([]*VoteBucket, uint64, error) {
	height, iter, err := c.States(
		protocol.NamespaceOption(_stakingNameSpace),
		protocol.KeysOption(func() ([][]byte, error) {
			// TODO (zhi): fix potential racing issue
			count, err := c.NumOfNativeBucket()
			if err != nil {
				return nil, err
			}
			keys := [][]byte{}
			for i := uint64(0); i < count; i++ {
				keys = append(keys, bucketKey(i))
			}
			return keys, nil
		}),
		protocol.ObjectOption(&VoteBucket{}),
	)
	if err != nil {
		return nil, height, err
	}

	buckets := make([]*VoteBucket, 0, iter.Size())
	for i := 0; i < iter.Size(); i++ {
		vb := &VoteBucket{}
		switch _, err := iter.Next(vb); errors.Cause(err) {
		case nil:
			buckets = append(buckets, vb)
		case state.ErrNilValue:
		default:
			return nil, height, errors.Wrapf(err, "failed to deserialize bucket")
		}
	}
	return buckets, height, nil
}

func (c *candSR) NativeBucketsWithIndices(indices BucketIndices) ([]*VoteBucket, error) {
	buckets := make([]*VoteBucket, 0, len(indices))
	for _, i := range indices {
		b, err := c.NativeBucket(i)
		if err != nil && err != ErrWithdrawnBucket {
			return buckets, err
		}
		buckets = append(buckets, b)
	}
	return buckets, nil
}

// getExistingBucketsWithIndices returns buckets with given indices, if some of bucket
// does not exist, they will be ignored and return the rest of buckets
func (c *candSR) getExistingBucketsWithIndices(indices BucketIndices) ([]*VoteBucket, error) {
	buckets := make([]*VoteBucket, 0, len(indices))
	for _, i := range indices {
		b, err := c.NativeBucket(i)
		if err != nil {
			if errors.Is(err, state.ErrStateNotExist) {
				continue
			}
			return buckets, err
		}
		buckets = append(buckets, b)
	}
	return buckets, nil
}

func (c *candSR) NativeBucketIndices(addr address.Address, prefix byte) (*BucketIndices, uint64, error) {
	var bis BucketIndices
	height, err := c.State(&bis, nativeBucketIndexStateOpts(addr, prefix)...)
	if err != nil {
		return nil, height, err
	}
	return &bis, height, nil
}

func (c *candSR) NativeBucketIndicesByVoter(addr address.Address) (*BucketIndices, uint64, error) {
	return c.NativeBucketIndices(addr, _voterIndex)
}

func (c *candSR) NativeBucketIndicesByCandidate(addr address.Address) (*BucketIndices, uint64, error) {
	return c.NativeBucketIndices(addr, _candIndex)
}

func (c *candSR) CandidateByAddress(name address.Address) (*Candidate, uint64, error) {
	if name == nil {
		return nil, 0, ErrNilParameters
	}
	var d Candidate
	height, err := c.State(&d, protocol.NamespaceOption(_candidateNameSpace), protocol.KeyOption(name.Bytes()))
	return &d, height, err
}

func (c *candSR) CreateCandidateCenter(ctx protocol.FeatureCtx) (*CandidateCenter, uint64, error) {
	height, iter, err := c.States(protocol.NamespaceOption(_candidateNameSpace), protocol.ObjectOption(&Candidate{}))
	var cands CandidateList
	switch errors.Cause(err) {
	case nil:
		cands = make(CandidateList, 0, iter.Size())
		for i := 0; i < iter.Size(); i++ {
			c := &Candidate{}
			if _, err := iter.Next(c); err != nil {
				return nil, height, errors.Wrapf(err, "failed to deserialize candidate")
			}
			cands = append(cands, c)
		}
	case state.ErrStateNotExist:
	default:
		return nil, height, err
	}
	if ctx.CandidateBLSPublicKeyNotCopied {
		for i := range cands {
			cands[i].BLSPubKey = nil
		}
	}
	center, err := NewCandidateCenter(cands)
	if err != nil {
		return nil, height, err
	}

	return center, height, nil
}

func (c *candSR) NewBucketPool(enableSMStorage bool) (*BucketPool, error) {
	bp := BucketPool{
		enableSMStorage: enableSMStorage,
		total: &totalAmount{
			amount: big.NewInt(0),
		},
	}

	if bp.enableSMStorage {
		switch _, err := c.State(bp.total, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(_bucketPoolAddrKey)); errors.Cause(err) {
		case nil:
			return &bp, nil
		case state.ErrStateNotExist:
			// fall back to load all buckets
		default:
			return nil, err
		}
	}

	// sum up all existing buckets
	all, _, err := c.NativeBuckets()
	if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}

	for _, v := range all {
		if v.StakedAmount.Cmp(big.NewInt(0)) <= 0 {
			return nil, state.ErrNotEnoughBalance
		}
		bp.total.amount.Add(bp.total.amount, v.StakedAmount)
	}
	bp.total.count = uint64(len(all))
	return &bp, nil
}

func (c *candSR) readStateBuckets(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBuckets) (*iotextypes.VoteBucketList, uint64, error) {
	all, height, err := c.NativeBuckets()
	if err != nil {
		return nil, height, err
	}

	offset := int(req.GetPagination().GetOffset())
	limit := int(req.GetPagination().GetLimit())
	buckets := getPageOfBuckets(all, offset, limit)
	pbBuckets, err := toIoTeXTypesVoteBucketList(c.SR(), buckets)
	return pbBuckets, height, err
}

func (c *candSR) readStateBucketsByVoter(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByVoter) (*iotextypes.VoteBucketList, uint64, error) {
	voter, err := address.FromString(req.GetVoterAddress())
	if err != nil {
		return nil, 0, err
	}

	indices, height, err := c.NativeBucketIndicesByVoter(voter)
	if errors.Cause(err) == state.ErrStateNotExist {
		return &iotextypes.VoteBucketList{}, height, nil
	}
	if indices == nil || err != nil {
		return nil, height, err
	}
	buckets, err := c.NativeBucketsWithIndices(*indices)
	if err != nil {
		return nil, height, err
	}

	offset := int(req.GetPagination().GetOffset())
	limit := int(req.GetPagination().GetLimit())
	buckets = getPageOfBuckets(buckets, offset, limit)
	pbBuckets, err := toIoTeXTypesVoteBucketList(c.SR(), buckets)
	return pbBuckets, height, err
}

func (c *candSR) readStateBucketsByCandidate(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate) (*iotextypes.VoteBucketList, uint64, error) {
	cand := c.GetCandidateByName(req.GetCandName())
	if cand == nil {
		return &iotextypes.VoteBucketList{}, c.Height(), nil
	}

	indices, height, err := c.NativeBucketIndicesByCandidate(cand.GetIdentifier())
	if errors.Cause(err) == state.ErrStateNotExist {
		return &iotextypes.VoteBucketList{}, height, nil
	}
	if indices == nil || err != nil {
		return nil, height, err
	}
	buckets, err := c.NativeBucketsWithIndices(*indices)
	if err != nil {
		return nil, height, err
	}

	offset := int(req.GetPagination().GetOffset())
	limit := int(req.GetPagination().GetLimit())
	buckets = getPageOfBuckets(buckets, offset, limit)
	pbBuckets, err := toIoTeXTypesVoteBucketList(c.SR(), buckets)
	return pbBuckets, height, err
}

func (c *candSR) readStateBucketByIndices(ctx context.Context, req *iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes) (*iotextypes.VoteBucketList, uint64, error) {
	indices, err := normalizeReadStateBucketIndices(req.GetIndex())
	if err != nil {
		return nil, 0, err
	}
	height, err := c.SR().Height()
	if err != nil {
		return &iotextypes.VoteBucketList{}, height, err
	}
	buckets, err := c.getExistingBucketsWithIndices(BucketIndices(indices))
	if err != nil {
		return nil, height, err
	}
	pbBuckets, err := toIoTeXTypesVoteBucketList(c.SR(), buckets)
	return pbBuckets, height, err
}

func (c *candSR) readStateBucketCount(ctx context.Context, _ *iotexapi.ReadStakingDataRequest_BucketsCount) (*iotextypes.BucketsCount, uint64, error) {
	total, err := c.NumOfNativeBucket()
	if errors.Cause(err) == state.ErrStateNotExist {
		return &iotextypes.BucketsCount{}, c.Height(), nil
	}
	if err != nil {
		return nil, 0, err
	}
	active, h, err := getActiveBucketsCount(ctx, c)
	if err != nil {
		return nil, h, err
	}
	return &iotextypes.BucketsCount{
		Total:  total,
		Active: active,
	}, h, nil
}

func (c *candSR) readStateCandidates(ctx context.Context, req *iotexapi.ReadStakingDataRequest_Candidates) (*iotextypes.CandidateListV2, uint64, error) {
	offset := int(req.GetPagination().GetOffset())
	limit := int(req.GetPagination().GetLimit())
	all := c.AllCandidates()
	sorted := make(CandidateList, len(all))
	copy(sorted, all)
	sortCandidatesByIdentifier(sorted)
	candidates := getPageOfCandidates(sorted, offset, limit)

	list, err := toIoTeXTypesCandidateListV2(c, candidates, protocol.MustGetFeatureCtx(ctx))
	return list, c.Height(), err
}

func sortCandidatesByIdentifier(cands CandidateList) {
	slices.SortFunc(cands, func(a, b *Candidate) int {
		idA, idB := "", ""
		if id := a.GetIdentifier(); id != nil {
			idA = id.String()
		}
		if id := b.GetIdentifier(); id != nil {
			idB = id.String()
		}
		if c := cmp.Compare(idA, idB); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

func sortCandidateV2s(cands []*iotextypes.CandidateV2) {
	slices.SortFunc(cands, func(a, b *iotextypes.CandidateV2) int {
		if c := cmp.Compare(a.Id, b.Id); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

func (c *candSR) readStateCandidateByName(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByName) (*iotextypes.CandidateV2, uint64, error) {
	cand := c.GetCandidateByName(req.GetCandName())
	if cand == nil {
		return &iotextypes.CandidateV2{}, c.Height(), nil
	}
	list, err := toIoTeXTypesCandidateV2(c, cand, protocol.MustGetFeatureCtx(ctx))
	return list, c.Height(), err
}

func (c *candSR) readStateCandidateByAddress(ctx context.Context, req *iotexapi.ReadStakingDataRequest_CandidateByAddress) (*iotextypes.CandidateV2, uint64, error) {
	var cand, candByOwner, candByID *Candidate
	if len(req.GetOwnerAddr()) > 0 {
		owner, err := address.FromString(req.GetOwnerAddr())
		if err != nil {
			return nil, 0, err
		}
		candByOwner = c.GetCandidateByOwner(owner)
	}
	if len(req.GetId()) > 0 {
		id, err := address.FromString(req.GetId())
		if err != nil {
			return nil, 0, err
		}
		candByID = c.GetByIdentifier(id)
	}
	if candByOwner != nil && candByID != nil && address.Equal(candByID.GetIdentifier(), candByOwner.GetIdentifier()) {
		cand = candByID
	} else if candByID != nil {
		cand = candByID
	} else if candByOwner != nil {
		cand = candByOwner
	}
	if cand == nil {
		return &iotextypes.CandidateV2{}, c.Height(), nil
	}
	candV2, err := toIoTeXTypesCandidateV2(c, cand, protocol.MustGetFeatureCtx(ctx))
	return candV2, c.Height(), err
}

func (c *candSR) readStateTotalStakingAmount(ctx context.Context, _ *iotexapi.ReadStakingDataRequest_TotalStakingAmount) (*iotextypes.AccountMeta, uint64, error) {
	meta := iotextypes.AccountMeta{}
	meta.Address = address.StakingBucketPoolAddr
	total, h, err := getTotalStakedAmount(ctx, c)
	if err != nil {
		return nil, h, err
	}
	meta.Balance = total.String()
	return &meta, h, nil
}
