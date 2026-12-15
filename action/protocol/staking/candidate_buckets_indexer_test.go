package staking

import (
	"context"
	"math"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestPageBounds(t *testing.T) {
	const maxU32 = math.MaxUint32
	tests := []struct {
		length        int
		offset, limit uint32
		start, end    uint64
		ok            bool
	}{
		{0, 0, 0, 0, 0, false},
		{0, 0, maxU32, 0, 0, false},
		{3, 0, 0, 0, 0, true},
		{3, 0, 2, 0, 2, true},
		{3, 0, 3, 0, 3, true},
		{3, 0, maxU32, 0, 3, true},
		{3, 1, 0, 1, 1, true},
		{3, 1, 1, 1, 2, true},
		{3, 1, maxU32, 1, 3, true}, // offset+limit wraps to 0 in uint32
		{3, 2, maxU32, 2, 3, true}, // wraps to 1
		{3, 2, maxU32 - 1, 2, 3, true},
		{3, 3, 1, 0, 0, false},
		{3, 3, maxU32, 0, 0, false},
		{3, maxU32, 1, 0, 0, false},
		{3, maxU32, maxU32, 0, 0, false},
	}
	for _, v := range tests {
		start, end, ok := pageBounds(v.length, v.offset, v.limit)
		require.Equal(t, v.ok, ok, "len=%d offset=%d limit=%d", v.length, v.offset, v.limit)
		require.Equal(t, v.start, start, "len=%d offset=%d limit=%d", v.length, v.offset, v.limit)
		require.Equal(t, v.end, end, "len=%d offset=%d limit=%d", v.length, v.offset, v.limit)
	}
}

// TestCandidatesBucketsIndexer_PaginationOverflow verifies that an offset+limit
// sum exceeding uint32 neither panics nor returns a wrong page.
func TestCandidatesBucketsIndexer_PaginationOverflow(t *testing.T) {
	require := require.New(t)

	testPath, err := testutil.PathOfTempFile("test-pagination-overflow")
	require.NoError(err)
	defer testutil.CleanupPath(testPath)

	cfg := db.DefaultConfig
	cfg.DbPath = testPath
	cbi, err := NewStakingCandidatesBucketsIndexer(db.NewBoltDB(cfg))
	require.NoError(err)
	ctx := context.Background()
	require.NoError(cbi.Start(ctx))
	defer func() {
		require.NoError(cbi.Stop(ctx))
	}()

	const (
		height = uint64(1)
		total  = 3
		maxU32 = math.MaxUint32
	)
	cands := &iotextypes.CandidateListV2{}
	bkts := &iotextypes.VoteBucketList{}
	for i := 0; i < total; i++ {
		cands.Candidates = append(cands.Candidates, &iotextypes.CandidateV2{
			OwnerAddress: string(rune('a' + i)),
			Id:           string(rune('a' + i)),
		})
		bkts.Buckets = append(bkts.Buckets, &iotextypes.VoteBucket{Index: uint64(i)})
	}
	require.NoError(cbi.PutCandidates(height, cands))
	require.NoError(cbi.PutBuckets(height, bkts))

	tests := []struct {
		offset, limit uint32
		first, count  int // index of the first returned element, and how many
	}{
		{0, 0, 0, 0},
		{0, maxU32, 0, 3},
		{1, 0, 0, 0},
		{1, 1, 1, 1},
		{1, maxU32, 1, 2}, // offset+limit wraps to 0 in uint32
		{2, maxU32, 2, 1}, // wraps to 1
		{1, maxU32 - 1, 1, 2},
		{2, maxU32 - 1, 2, 1},
		{3, maxU32, 0, 0},
		{maxU32, 1, 0, 0},
		{maxU32, maxU32, 0, 0},
	}
	for _, v := range tests {
		var (
			c *iotextypes.CandidateListV2
			b *iotextypes.VoteBucketList
			h uint64
		)
		require.NotPanics(func() {
			c, h, err = cbi.GetCandidates(height, v.offset, v.limit)
		}, "offset=%d limit=%d", v.offset, v.limit)
		require.NoError(err)
		require.Equal(height, h)
		require.Len(c.Candidates, v.count, "offset=%d limit=%d", v.offset, v.limit)
		for i, cand := range c.Candidates {
			require.Equal(cands.Candidates[v.first+i].Id, cand.Id)
		}

		require.NotPanics(func() {
			b, h, err = cbi.GetBuckets(height, v.offset, v.limit)
		}, "offset=%d limit=%d", v.offset, v.limit)
		require.NoError(err)
		require.Equal(height, h)
		require.Len(b.Buckets, v.count, "offset=%d limit=%d", v.offset, v.limit)
		for i, bkt := range b.Buckets {
			require.Equal(uint64(v.first+i), bkt.Index)
		}
	}
}

func TestCandidatesBucketsIndexer_PutGetCandidates(t *testing.T) {
	require := require.New(t)

	testPath, err := testutil.PathOfTempFile("test-candidate")
	require.NoError(err)
	defer func() {
		testutil.CleanupPath(testPath)
	}()

	cfg := db.DefaultConfig
	cfg.DbPath = testPath
	store := db.NewBoltDB(cfg)
	cbi, err := NewStakingCandidatesBucketsIndexer(store)
	require.NoError(err)
	ctx := context.Background()
	require.NoError(cbi.Start(ctx))
	defer func() {
		require.NoError(cbi.Stop(ctx))
	}()

	// nothing in db, return empty list
	r, height, err := cbi.GetCandidates(1, 0, 1)
	require.NoError(err)
	require.EqualValues(0, height)
	require.Zero(len(r.Candidates))

	cand := []*iotextypes.CandidateV2{
		{
			OwnerAddress:       "owner1",
			Name:               "abc",
			SelfStakeBucketIdx: 123,
			Id:                 "owner1",
		},
	}
	cand2 := &iotextypes.CandidateListV2{
		Candidates: cand,
	}
	cand3 := &iotextypes.CandidateListV2{
		Candidates: append(cand, &iotextypes.CandidateV2{
			OwnerAddress:       "owner2",
			Name:               "xyz",
			SelfStakeBucketIdx: 456,
			Id:                 "owner2",
		}),
	}

	tests := []struct {
		height     uint64
		candidates *iotextypes.CandidateListV2
	}{
		{0, nil},
		{1, &iotextypes.CandidateListV2{}},
		{2, cand2},
		{3, cand3},
		{4, cand3}, // same as block 3
		{5, cand3}, // same as block 3
		{6, cand2}, // same as block 2
	}
	tests2 := []struct {
		offset, limit uint32
	}{
		{0, 1},
		{0, 2},
		{1, 5},
		{1234, 5},
	}

	for _, v := range tests {
		require.NoError(cbi.PutCandidates(v.height, v.candidates))

		for _, v2 := range tests2 {
			r, b, err := cbi.GetCandidates(v.height, v2.offset, v2.limit)
			require.NoError(err)
			require.Equal(b, v.height)
			if tests[v.height].candidates == nil {
				continue
			}
			expectLen := uint32(len(tests[v.height].candidates.Candidates))
			if expectLen == 0 || v2.offset >= expectLen {
				require.Zero(len(r.Candidates))
				continue
			}
			end := min(v2.offset+v2.limit, expectLen)
			// check the returned list
			expect := tests[v.height].candidates.Candidates[v2.offset:end]
			for i, v := range expect {
				actual := r.Candidates[i]
				require.Equal(v.OwnerAddress, actual.OwnerAddress)
				require.Equal(v.Name, actual.Name)
				require.Equal(v.SelfStakeBucketIdx, actual.SelfStakeBucketIdx)
			}
		}
	}

	// test height > latest height
	require.EqualValues(6, cbi.latestCandidatesHeight)
	r, height, err = cbi.GetCandidates(7, 0, 1)
	require.NoError(err)
	require.EqualValues(6, height)
	require.Equal(1, len(r.Candidates))
	expect := tests[6].candidates.Candidates[0]
	actual := r.Candidates[0]
	require.Equal(expect.OwnerAddress, actual.OwnerAddress)
	require.Equal(expect.Name, actual.Name)
	require.Equal(expect.SelfStakeBucketIdx, actual.SelfStakeBucketIdx)

	// test with a key larger than any existing key
	height = 8810200527999860736
	candMax := &iotextypes.CandidateListV2{
		Candidates: append(cand, &iotextypes.CandidateV2{
			OwnerAddress:       "ownermax",
			Name:               "alphabeta",
			SelfStakeBucketIdx: 789,
			Id:                 "ownermax",
		}),
	}
	require.NoError(cbi.PutCandidates(height, candMax))
	lcHash := cbi.latestCandidatesHash
	r, _, err = cbi.GetCandidates(height, 0, 4)
	require.NoError(err)
	c, err := getFromIndexer(store, StakingCandidatesNamespace, height+1)
	require.NoError(err)
	a, err := proto.Marshal(r)
	require.NoError(err)
	require.Equal(a, c)
	require.NoError(cbi.Stop(ctx))

	// reopen db to read latest height and hash
	require.NoError(cbi.Start(ctx))
	require.Equal(height, cbi.latestCandidatesHeight)
	require.Equal(lcHash, cbi.latestCandidatesHash)
}

func TestCandidatesBucketsIndexer_PutGetBuckets(t *testing.T) {
	require := require.New(t)

	testPath, err := testutil.PathOfTempFile("test-bucket")
	require.NoError(err)
	defer testutil.CleanupPath(testPath)

	cfg := db.DefaultConfig
	cfg.DbPath = testPath
	store := db.NewBoltDB(cfg)
	cbi, err := NewStakingCandidatesBucketsIndexer(store)
	require.NoError(err)
	ctx := context.Background()
	require.NoError(cbi.Start(ctx))
	defer func() {
		require.NoError(cbi.Stop(ctx))
	}()

	// nothing in db, return empty list
	r, height, err := cbi.GetBuckets(1, 0, 1)
	require.NoError(err)
	require.EqualValues(0, height)
	require.Zero(len(r.Buckets))

	bucket := []*iotextypes.VoteBucket{
		{
			Index:     uint64(1234),
			AutoStake: true,
			Owner:     "abc",
		},
	}
	vote2 := &iotextypes.VoteBucketList{
		Buckets: bucket,
	}
	vote4 := &iotextypes.VoteBucketList{
		Buckets: append(bucket, &iotextypes.VoteBucket{
			Index:     uint64(5678),
			AutoStake: false,
			Owner:     "xyz",
		}),
	}

	tests := []struct {
		height  uint64
		buckets *iotextypes.VoteBucketList
	}{
		{0, nil},
		{1, &iotextypes.VoteBucketList{}},
		{2, vote2},
		{3, vote2}, // same as block 2
		{4, vote4},
		{5, vote4}, // same as block 4
		{6, vote2}, // same as block 2
	}
	tests2 := []struct {
		offset, limit uint32
	}{
		{0, 1},
		{0, 2},
		{1, 5},
		{1234, 5},
	}

	for _, v := range tests {
		require.NoError(cbi.PutBuckets(v.height, v.buckets))

		for _, v2 := range tests2 {
			r, b, err := cbi.GetBuckets(v.height, v2.offset, v2.limit)
			require.NoError(err)
			require.Equal(b, v.height)
			if tests[v.height].buckets == nil {
				continue
			}
			expectLen := uint32(len(tests[v.height].buckets.Buckets))
			if expectLen == 0 || v2.offset >= expectLen {
				require.Zero(len(r.Buckets))
				continue
			}
			end := min(v2.offset+v2.limit, expectLen)
			// check the returned list
			expect := tests[v.height].buckets.Buckets[v2.offset:end]
			for i, v := range expect {
				actual := r.Buckets[i]
				require.Equal(v.Index, actual.Index)
				require.Equal(v.AutoStake, actual.AutoStake)
				require.Equal(v.Owner, actual.Owner)
			}
		}
	}

	// test height > latest height
	require.EqualValues(6, cbi.latestBucketsHeight)
	r, b, err := cbi.GetBuckets(7, 0, 1)
	require.NoError(err)
	require.EqualValues(6, b)
	require.Equal(1, len(r.Buckets))
	expect := tests[6].buckets.Buckets[0]
	actual := r.Buckets[0]
	require.Equal(expect.Index, actual.Index)
	require.Equal(expect.AutoStake, actual.AutoStake)
	require.Equal(expect.Owner, actual.Owner)

	// test with a key larger than any existing key
	height = 8810200527999860736
	voteMax := &iotextypes.VoteBucketList{
		Buckets: append(bucket, &iotextypes.VoteBucket{
			Index:     uint64(1357),
			AutoStake: false,
			Owner:     "ownermax",
		}),
	}
	require.NoError(cbi.PutBuckets(height, voteMax))
	lbHash := cbi.latestBucketsHash
	r, _, err = cbi.GetBuckets(height, 0, 4)
	require.NoError(err)
	c, err := getFromIndexer(store, StakingBucketsNamespace, height+1)
	require.NoError(err)
	a, err := proto.Marshal(r)
	require.NoError(err)
	require.Equal(a, c)
	require.NoError(cbi.Stop(ctx))

	// reopen db to read latest height and hash
	require.NoError(cbi.Start(ctx))
	require.Equal(height, cbi.latestBucketsHeight)
	require.Equal(lbHash, cbi.latestBucketsHash)
}
