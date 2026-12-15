package staking

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/iotex-core/v2/action/protocol"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestViewData_Fork(t *testing.T) {
	vd, _ := prepareViewData(t)
	fork, ok := vd.Fork().(*viewData)
	require.True(t, ok)
	require.NotNil(t, fork)

	require.Equal(t, vd.candCenter.size, fork.candCenter.size)
	require.Equal(t, vd.candCenter.base, fork.candCenter.base)
	require.Equal(t, vd.candCenter.change, fork.candCenter.change)
	require.NotSame(t, vd.bucketPool, fork.bucketPool)
	require.Equal(t, vd.snapshots, fork.snapshots)

	sm := mock_chainmanager.NewMockStateManager(gomock.NewController(t))
	sm.EXPECT().Height().Return(uint64(100), nil).Times(1)
	require.NoError(t, vd.Commit(context.Background(), sm))

	fork, ok = vd.Fork().(*viewData)
	require.True(t, ok)
	require.NotNil(t, fork)
	require.Equal(t, vd.candCenter.size, fork.candCenter.size)
	require.Equal(t, vd.candCenter.base, fork.candCenter.base)
	require.Equal(t, vd.candCenter.change, fork.candCenter.change)
	require.Equal(t, vd.bucketPool, fork.bucketPool)
	require.Equal(t, vd.snapshots, fork.snapshots)
}

func prepareViewData(t *testing.T) (*viewData, int) {
	owner := identityset.Address(0)
	cand := &Candidate{
		Owner:              owner,
		Operator:           owner,
		Reward:             owner,
		Identifier:         owner,
		Name:               "name",
		Votes:              big.NewInt(100),
		SelfStakeBucketIdx: 0,
		SelfStake:          big.NewInt(0),
	}
	candCenter, err := NewCandidateCenter([]*Candidate{cand})
	require.NoError(t, err)
	require.NoError(t, candCenter.Upsert(cand))
	bucketPool := &BucketPool{
		enableSMStorage: false,
		dirty:           true,
		total: &totalAmount{
			amount: big.NewInt(100),
			count:  1,
		},
	}
	viewData := &viewData{
		candCenter: candCenter,
		bucketPool: bucketPool,
		snapshots:  []Snapshot{},
	}
	return viewData, viewData.Snapshot()
}

func TestViewData_Commit(t *testing.T) {
	viewData, _ := prepareViewData(t)
	require.True(t, viewData.IsDirty())
	mockStateManager := mock_chainmanager.NewMockStateManager(gomock.NewController(t))
	mockStateManager.EXPECT().Height().Return(uint64(100), nil).Times(1)
	require.NoError(t, viewData.Commit(context.Background(), mockStateManager))
	require.False(t, viewData.IsDirty())
	require.Empty(t, viewData.candCenter.change.dirty)
	require.False(t, viewData.bucketPool.dirty)
	require.Empty(t, viewData.snapshots)
}

func TestViewData_Snapshot_Revert(t *testing.T) {
	viewData, ss := prepareViewData(t)
	require.Equal(t, 1, len(viewData.snapshots))
	require.NoError(t, viewData.Revert(ss))
	require.Equal(t, 0, len(viewData.snapshots))
	// the snapshot is consumed by the revert
	require.ErrorContains(t, viewData.Revert(ss), "already reverted")
}

// snapshotContractView models copy-on-write contract views, including changes
// that do not affect IsDirty (such as pre-state metadata).
type snapshotContractView struct {
	ContractStakeView
	value int
	wraps *int
}

func (v *snapshotContractView) Wrap() ContractStakeView {
	*v.wraps++
	copy := *v
	return &copy
}
func (v *snapshotContractView) Revise(context.Context)                              { v.value++ }
func (v *snapshotContractView) Commit(context.Context, protocol.StateManager) error { return nil }

func TestViewDataSnapshotHotPath(t *testing.T) {
	const count = 20000
	vd, _ := prepareViewData(t)
	wraps := 0
	vd.contractsStake = &contractStakeView{v1: &snapshotContractView{value: 1, wraps: &wraps}}
	allocs := testing.AllocsPerRun(3, func() {
		vd.snapshots = nil
		for i := 0; i < count; i++ {
			vd.Snapshot()
		}
	})
	require.Less(t, allocs, float64(60))
	vd.snapshots = nil
	start := time.Now()
	for i := 0; i < count; i++ {
		vd.Snapshot()
	}
	elapsed := time.Since(start)
	t.Logf("%d snapshots: %s, %.0f allocations", count, elapsed, allocs)
	require.Less(t, elapsed, 100*time.Millisecond)
	require.Equal(t, 1, wraps)
	vd.contractsStake.Revise(context.Background())
	vd.bucketPool.total.AddBalance(big.NewInt(5), true)
	changed := vd.Snapshot()
	require.Equal(t, 2, wraps)
	vd.contractsStake.Revise(context.Background())
	require.NoError(t, vd.Revert(changed))
	require.Equal(t, 2, vd.contractsStake.v1.(*snapshotContractView).value)
	require.Equal(t, int64(105), vd.bucketPool.total.amount.Int64())
	require.NoError(t, vd.Revert(count/2))
	require.Equal(t, 1, vd.contractsStake.v1.(*snapshotContractView).value)
	// A write after reverting a shared base must not change an earlier snapshot.
	vd.contractsStake.Revise(context.Background())
	vd.bucketPool.total.AddBalance(big.NewInt(7), true)
	require.NoError(t, vd.Revert(0))
	require.Equal(t, 1, vd.contractsStake.v1.(*snapshotContractView).value)
	require.Equal(t, int64(100), vd.bucketPool.total.amount.Int64())
	require.Equal(t, uint64(1), vd.bucketPool.total.count)
	sm := mock_chainmanager.NewMockStateManager(gomock.NewController(t))
	sm.EXPECT().Height().Return(uint64(100), nil)
	require.NoError(t, vd.Commit(context.Background(), sm))
	require.Empty(t, vd.snapshots)
}
