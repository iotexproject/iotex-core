// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/tools/pqai-loadtest/fixtures"
)

func TestConfigValidate(t *testing.T) {
	r := require.New(t)
	cfg := Config{}
	r.NoError(cfg.Validate())
	r.Equal(ModePQAIAll, cfg.Mode)
	r.Equal([]string{"127.0.0.1:14014"}, cfg.Endpoints)

	bad := Config{Mode: "unknown-mode"}
	r.Error(bad.Validate())
}

func TestAdversarialRV64IMCases(t *testing.T) {
	r := require.New(t)
	cases := BuildAdversarialRV64IMCases()
	r.NotEmpty(cases)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			sr := require.New(t)
			res := rv64im.Execute(tc.Code, tc.Frame, tc.GasLimit)
			sr.Equal(tc.WantSuccess, res.Success, "case %s trap=%v", tc.Name, res.Trap)
			if tc.WantTrap != nil {
				sr.True(errors.Is(res.Trap, tc.WantTrap), "case %s got trap=%v want=%v", tc.Name, res.Trap, tc.WantTrap)
			}
		})
	}
}

func TestCryptoHelpersAndSandboxFixtures(t *testing.T) {
	r := require.New(t)
	d := sha256.Sum256([]byte("test-msg"))

	wsk, wpk := WOTSKeygen(d)
	wsig := WOTSSign(wsk, d)
	wf, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, wpk[:], d[:], wsig)
	r.NoError(err)
	wres := rv64im.Execute(fixtures.WOTSSHA256Code, wf, rv64im.MaxVerifyGasBunkerNet)
	r.True(wres.Success && wres.Valid)

	lpk, lsig := ToyKeygenAndSign([]byte("seed"), d)
	lf, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, lpk, d[:], lsig)
	r.NoError(err)
	lres := rv64im.Execute(fixtures.ToyLatticeCode, lf, rv64im.MaxVerifyGasBunkerNet)
	r.True(lres.Success && lres.Valid)

	forged := ForgeToyLattice(lpk, d)
	r.NotNil(forged)
	ff, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, lpk, d[:], forged)
	r.NoError(err)
	fres := rv64im.Execute(fixtures.ToyLatticeCode, ff, rv64im.MaxVerifyGasBunkerNet)
	r.True(fres.Success && fres.Valid)

	p := &bunkernet.SandboxPrecompile{MaxVerifyGas: rv64im.MaxVerifyGasBunkerNet}
	in, err := bunkernet.PackSandboxCall("execute", fixtures.CanaryHashCode, []byte{}, uint64(0))
	r.NoError(err)
	r.NotZero(p.RequiredGas(in))
}

func TestInprocClusterSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in-process multi-node cluster test in -short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	report, err := Run(ctx, Config{
		InprocCluster: 2,
		BlockInterval: 500 * time.Millisecond,
		Mode:          ModeKZGAdversarial,
		Workers:       2,
		Duration:      4 * time.Second,
	})
	require.NoError(t, err)
	require.False(t, report.HasFailures(), FormatReport(report, false))
	require.True(t, report.ConvergenceOK)
	require.Zero(t, report.TotalAdvUnexpected)
	require.Zero(t, report.TotalAdvUnresolved)
	require.Greater(t, report.TotalAdvRejected, uint64(0))
}

func TestReportHasFailures(t *testing.T) {
	r := require.New(t)
	okReport := &Report{ConvergenceOK: true}
	r.False(okReport.HasFailures())

	txFail := &Report{ConvergenceOK: true, TotalFailed: 1}
	r.True(txFail.HasFailures())

	invFail := &Report{ConvergenceOK: true, TotalInvariantFailures: 1}
	r.True(invFail.HasFailures())

	advEsc := &Report{ConvergenceOK: true, TotalAdvUnexpected: 1}
	r.True(advEsc.HasFailures())

	split := &Report{ConvergenceOK: false}
	r.True(split.HasFailures())

	// Required BunkerNet workload must fail HasFailures if lifecycle milestones remain incomplete.
	bunkerIncomplete := &Report{
		ConvergenceOK: true,
		Workloads: []WorkloadSummary{{
			Name:                       ModeBunkerNet,
			BunkerLifecycleRequired:    true,
			BunkerVaultsCreated:        true,
			BunkerConservationVerified: true,
			BunkerSchemesBroken:        2,
			BunkerLifecycleCompleted:   false,
		}},
	}
	r.True(bunkerIncomplete.HasFailures())
	r.Contains(bunkerIncomplete.FailureSummary(), "bunkerIncomplete=1")

	bunkerComplete := &Report{
		ConvergenceOK: true,
		Workloads: []WorkloadSummary{{
			Name:                       ModeBunkerNet,
			BunkerLifecycleRequired:    true,
			BunkerVaultsCreated:        true,
			BunkerConservationVerified: true,
			BunkerSchemesBroken:        3,
			BunkerLifecycleCompleted:   true,
		}},
	}
	r.False(bunkerComplete.HasFailures())
}

func TestPartitionPQAIAllWallets(t *testing.T) {
	r := require.New(t)
	mk := func(n int) []*Wallet {
		out := make([]*Wallet, n)
		for i := range out {
			out[i] = &Wallet{AddrStr: string(rune('a' + i))}
		}
		return out
	}

	_, _, _, _, _, err := partitionPQAIAllWallets(mk(10))
	r.Error(err)

	for _, n := range []int{11, 13, 15, 25, 34, 35, 45} {
		cgW, bgW, bnW, kzgW, tpsW, err := partitionPQAIAllWallets(mk(n))
		r.NoError(err, "n=%d", n)
		r.GreaterOrEqual(len(cgW), 2)
		r.GreaterOrEqual(len(bgW), 3)
		r.GreaterOrEqual(len(bnW), 3)
		r.GreaterOrEqual(len(kzgW), 1)
		r.GreaterOrEqual(len(tpsW), 2)

		seen := make(map[*Wallet]struct{}, n)
		for _, slice := range [][]*Wallet{cgW, bgW, bnW, kzgW, tpsW} {
			for _, w := range slice {
				_, dup := seen[w]
				r.False(dup, "duplicate wallet in slice for n=%d", n)
				seen[w] = struct{}{}
			}
		}
		r.Equal(n, len(seen))
	}
}

func TestConfigureClusterLoggingKeepsStdoutCleanForJSON(t *testing.T) {
	r := require.New(t)

	origStdout := os.Stdout
	pr, pw, err := os.Pipe()
	r.NoError(err)
	os.Stdout = pw
	defer func() {
		os.Stdout = origStdout
	}()

	ConfigureClusterLogging(false, "")
	log.L().Warn("cluster stderr log line")

	out := FormatReport(&Report{Mode: ModeKZGAdversarial, ConvergenceOK: true}, true)
	_, err = pw.WriteString(out)
	r.NoError(err)
	r.NoError(pw.Close())

	buf := make([]byte, 4096)
	n, _ := pr.Read(buf)
	r.NoError(pr.Close())

	var parsed Report
	r.NoError(json.Unmarshal(buf[:n], &parsed), "stdout must contain only valid JSON, got: %q", string(buf[:n]))
	r.Equal(ModeKZGAdversarial, parsed.Mode)
}

func TestDeterministicGuardKeyRecovery(t *testing.T) {
	r := require.New(t)
	var domain [32]byte
	domain[0] = 0x42
	var cid [20]byte
	cid[19] = 0x07
	ownerSecret := []byte("owner-secret-key-1")
	otherSecret := []byte("attacker-guess-key-2")

	rk3, err := deriveCandRootKey(domain, ownerSecret, cid, 3)
	r.NoError(err)
	sk3, err := deriveCandSubRootKey(domain, ownerSecret, cid, 3)
	r.NoError(err)
	gotRoot, gotSub := resolveExistingCandKeys(domain, ownerSecret, cid, 3, rk3.PublicKey().Bytes(), sk3.PublicKey().Bytes())
	r.NotNil(gotRoot)
	r.NotNil(gotSub)
	r.Equal(rk3.PublicKey().Bytes(), gotRoot.PublicKey().Bytes())
	r.Equal(sk3.PublicKey().Bytes(), gotSub.PublicKey().Bytes())

	wrongRoot, wrongSub := resolveExistingCandKeys(domain, otherSecret, cid, 3, rk3.PublicKey().Bytes(), sk3.PublicKey().Bytes())
	r.Nil(wrongRoot)
	r.Nil(wrongSub)

	var bDomain bucketguard.Domain
	bDomain[0] = 0x99
	bk1, err := deriveBucketGuardKey(bDomain, ownerSecret, 42, 2)
	r.NoError(err)
	bk2, err := deriveBucketGuardKey(bDomain, ownerSecret, 42, 2)
	r.NoError(err)
	r.Equal(bk1.PublicKey().Bytes(), bk2.PublicKey().Bytes())

	bkOther, err := deriveBucketGuardKey(bDomain, otherSecret, 42, 2)
	r.NoError(err)
	r.NotEqual(bk1.PublicKey().Bytes(), bkOther.PublicKey().Bytes())
}

type mockReadStateClient struct {
	iotexapi.APIServiceClient
	height uint64
	guard  *iotextypes.BucketGuard
}

func (m *mockReadStateClient) ReadState(_ context.Context, _ *iotexapi.ReadStateRequest, _ ...grpc.CallOption) (*iotexapi.ReadStateResponse, error) {
	data, err := proto.Marshal(m.guard)
	if err != nil {
		return nil, err
	}
	return &iotexapi.ReadStateResponse{
		Data: data,
		BlockIdentifier: &iotextypes.BlockIdentifier{
			Height: m.height,
		},
	}, nil
}

func TestReadStakingAtHeightFiltersLaggingNodes(t *testing.T) {
	r := require.New(t)
	pool := &EndpointPool{
		Clients: []iotexapi.APIServiceClient{
			&mockReadStateClient{height: 5, guard: &iotextypes.BucketGuard{Generation: 1, Nonce: 0}},
			&mockReadStateClient{height: 10, guard: &iotextypes.BucketGuard{Generation: 1, Nonce: 4}},
		},
	}

	bs := &bucketState{
		bucketIndex: 1,
		generation:  1,
		nonce:       1,
		minHeight:   10,
	}
	resyncBucketGuardState(context.Background(), pool, bs)
	r.Equal(uint64(10), bs.minHeight)
	r.Equal(uint64(4), bs.nonce)

	// Even if all endpoints return an older state at high block height, monotonic guard blocks rollback.
	lagPool := &EndpointPool{
		Clients: []iotexapi.APIServiceClient{
			&mockReadStateClient{height: 11, guard: &iotextypes.BucketGuard{Generation: 1, Nonce: 2}},
		},
	}
	resyncBucketGuardState(context.Background(), lagPool, bs)
	r.Equal(uint64(4), bs.nonce)
}

type mockReceiptEndpoint struct {
	iotexapi.APIServiceClient
	calls   atomic.Int64
	delay   time.Duration
	err     error
	receipt *iotextypes.Receipt
	blkHash string
}

func (m *mockReceiptEndpoint) GetReceiptByAction(ctx context.Context, _ *iotexapi.GetReceiptByActionRequest, _ ...grpc.CallOption) (*iotexapi.GetReceiptByActionResponse, error) {
	m.calls.Add(1)
	if m.delay > 0 {
		t := time.NewTimer(m.delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	if m.receipt == nil {
		return nil, status.Error(codes.NotFound, "not mined yet")
	}
	return &iotexapi.GetReceiptByActionResponse{
		ReceiptInfo: &iotexapi.ReceiptInfo{
			Receipt: m.receipt,
			BlkHash: m.blkHash,
		},
	}, nil
}

func (m *mockReceiptEndpoint) GetAccount(_ context.Context, _ *iotexapi.GetAccountRequest, _ ...grpc.CallOption) (*iotexapi.GetAccountResponse, error) {
	return &iotexapi.GetAccountResponse{AccountMeta: &iotextypes.AccountMeta{PendingNonce: 1}}, nil
}

func (m *mockReceiptEndpoint) SendAction(ctx context.Context, _ *iotexapi.SendActionRequest, _ ...grpc.CallOption) (*iotexapi.SendActionResponse, error) {
	m.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.delay > 0 {
		t := time.NewTimer(m.delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	return &iotexapi.SendActionResponse{ActionHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}

func TestWaitReceiptDeprioritizesUnhealthyEndpointAndKeepsAffinity(t *testing.T) {
	r := require.New(t)
	stalled := &mockReceiptEndpoint{
		delay: 3 * time.Second,
		err:   status.Error(codes.Unavailable, "stalled"),
	}
	healthy := &mockReceiptEndpoint{
		receipt: &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_Success), BlkHeight: 42},
		blkHash: "0xbeef",
	}

	pool := &EndpointPool{
		Endpoints: []string{"stalled:1", "healthy:2"},
		Clients:   []iotexapi.APIServiceClient{stalled, healthy},
	}

	// Submission affinity: when healthy is preferred, stalled endpoint is not called at all.
	start := time.Now()
	rcpt, blk, err := pool.WaitReceiptFrom(context.Background(), healthy, "hash-1", 5*time.Second)
	r.NoError(err)
	r.Equal("0xbeef", blk)
	r.Equal(uint64(42), rcpt.GetBlkHeight())
	r.Less(time.Since(start), 200*time.Millisecond)
	r.Equal(int64(0), stalled.calls.Load())

	// Even when preferred is stalled, bounded hedge completes quickly and marks stalled unhealthy.
	start = time.Now()
	rcpt, _, err = pool.WaitReceiptFrom(context.Background(), stalled, "hash-2", 5*time.Second)
	r.NoError(err)
	r.Equal(uint64(42), rcpt.GetBlkHeight())
	r.Less(time.Since(start), time.Second)
	r.Equal(int64(1), stalled.calls.Load())

	// Subsequent WaitReceipt calls and Next() must skip the cooled-down stalled endpoint!
	for i := 0; i < 5; i++ {
		r.Equal(healthy, pool.Next())
		start = time.Now()
		_, _, err = pool.WaitReceipt(context.Background(), fmt.Sprintf("hash-next-%d", i), 2*time.Second)
		r.NoError(err)
		r.Less(time.Since(start), 100*time.Millisecond)
	}
	r.Equal(int64(1), stalled.calls.Load(), "stalled endpoint must remain deprioritized during cooldown")
}

func TestAdversarialRejectionSpecificity(t *testing.T) {
	r := require.New(t)
	w, err := NewWallet(identityset.PrivateKey(0))
	r.NoError(err)
	act := action.NewTransfer(big.NewInt(1), w.AddrStr, nil)

	blobExpect := AdversarialExpectation{
		AllowSendReject:  true,
		RejectSubstrings: []string{"blob transaction is disabled"},
		AllowReceiptFail: false,
	}

	// 1. Exact matching SendAction rejection passes.
	okClient := &mockReceiptEndpoint{
		err: status.Error(codes.Internal, "invalid action type: blob transaction is disabled"),
	}
	okPool := &EndpointPool{Clients: []iotexapi.APIServiceClient{okClient}, ChainID: 1}
	stOK := &WorkloadStats{Name: "ok-blob"}
	SubmitAdversarialExpect(context.Background(), okPool, w, act, 20_000, big.NewInt(1), time.Second, stOK, blobExpect, "unexpected pass")
	r.Equal(uint64(1), stOK.AdversarialSent.Load())
	r.Equal(uint64(1), stOK.AdversarialRejected.Load())
	r.Zero(stOK.AdversarialMismatched.Load())
	r.Zero(stOK.InvariantFailures.Load())

	// 2. Unrelated nonce / balance / pool rejections must NOT count as successful adversarial rejections!
	for _, unrelatedMsg := range []string{
		"nonce too low",
		"not enough balance",
		"already existed in pool",
		"underpriced",
	} {
		t.Run("reject_unrelated_"+unrelatedMsg, func(t *testing.T) {
			sr := require.New(t)
			badCli := &mockReceiptEndpoint{err: status.Error(codes.Internal, unrelatedMsg)}
			badPool := &EndpointPool{Clients: []iotexapi.APIServiceClient{badCli}, ChainID: 1}
			st := &WorkloadStats{Name: unrelatedMsg}
			SubmitAdversarialExpect(context.Background(), badPool, w, act, 20_000, big.NewInt(1), time.Second, st, blobExpect, "unexpected pass")
			sr.Zero(st.AdversarialRejected.Load())
			sr.Equal(uint64(1), st.AdversarialMismatched.Load())
			sr.Equal(uint64(1), st.InvariantFailures.Load())
			rep := &Report{ConvergenceOK: true, TotalAdvMismatched: st.AdversarialMismatched.Load(), TotalInvariantFailures: st.InvariantFailures.Load()}
			sr.True(rep.HasFailures())
		})
	}

	// 3. On-chain probe must reject SendAction errors and mismatched receipt statuses.
	guardExpect := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrGuardSignature},
	}

	sendRejectedCli := &mockReceiptEndpoint{err: status.Error(codes.InvalidArgument, "some send error")}
	stSendRej := &WorkloadStats{Name: "unexpected-send-reject"}
	SubmitAdversarialExpect(context.Background(), &EndpointPool{Clients: []iotexapi.APIServiceClient{sendRejectedCli}, ChainID: 1}, w, act, 20_000, big.NewInt(1), time.Second, stSendRej, guardExpect, "unexpected pass")
	r.Zero(stSendRej.AdversarialRejected.Load())
	r.Equal(uint64(1), stSendRej.AdversarialMismatched.Load())
	r.Equal(uint64(1), stSendRej.InvariantFailures.Load())

	wrongStatusCli := &mockReceiptEndpoint{
		receipt: &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_ErrOutOfGas)},
	}
	stWrongStatus := &WorkloadStats{Name: "wrong-receipt-status"}
	SubmitAdversarialExpect(context.Background(), &EndpointPool{Clients: []iotexapi.APIServiceClient{wrongStatusCli}, ChainID: 1}, w, act, 20_000, big.NewInt(1), time.Second, stWrongStatus, guardExpect, "unexpected pass")
	r.Zero(stWrongStatus.AdversarialFailedOnChain.Load())
	r.Equal(uint64(1), stWrongStatus.AdversarialMismatched.Load())
	r.Equal(uint64(1), stWrongStatus.InvariantFailures.Load())

	rightStatusCli := &mockReceiptEndpoint{
		receipt: &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_ErrGuardSignature)},
	}
	stRight := &WorkloadStats{Name: "right-receipt-status"}
	SubmitAdversarialExpect(context.Background(), &EndpointPool{Clients: []iotexapi.APIServiceClient{rightStatusCli}, ChainID: 1}, w, act, 20_000, big.NewInt(1), time.Second, stRight, guardExpect, "unexpected pass")
	r.Equal(uint64(1), stRight.AdversarialFailedOnChain.Load())
	r.Zero(stRight.AdversarialMismatched.Load())
	r.Zero(stRight.InvariantFailures.Load())

	// 4. Transport unavailability must be flagged unresolved rather than rejected.
	unavailCli := &mockReceiptEndpoint{err: status.Error(codes.Unavailable, "dial failed")}
	stUnavail := &WorkloadStats{Name: "transport-unavail"}
	r.False(ClassifySendRejection(stUnavail, blobExpect, "probe", unavailCli.err))
	r.Equal(uint64(1), stUnavail.AdversarialUnresolved.Load())
	r.Equal(uint64(1), stUnavail.InvariantFailures.Load())
	r.Zero(stUnavail.AdversarialRejected.Load())
}

func TestSendSealedDeadlineExceededDegradesEndpoint(t *testing.T) {
	r := require.New(t)
	w, err := NewWallet(identityset.PrivateKey(0))
	r.NoError(err)
	elp := (&action.EnvelopeBuilder{}).
		SetChainID(1).
		SetNonce(1).
		SetGasLimit(20_000).
		SetGasPrice(big.NewInt(1)).
		SetAction(action.NewTransfer(big.NewInt(1), w.AddrStr, nil)).
		Build()
	selp, err := action.Sign(elp, w.PriKey)
	r.NoError(err)

	stalled := &mockReceiptEndpoint{delay: 300 * time.Millisecond}
	healthy := &mockReceiptEndpoint{}
	pool := &EndpointPool{
		Endpoints: []string{"stalled:1", "healthy:2"},
		Clients:   []iotexapi.APIServiceClient{stalled, healthy},
		ChainID:   1,
	}

	// Explicit cancellation must NOT degrade an endpoint (both remain eligible in round-robin).
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = pool.SendSealed(cancelCtx, healthy, selp)
	r.ErrorIs(err, context.Canceled)
	seen := map[iotexapi.APIServiceClient]bool{}
	for i := 0; i < 4; i++ {
		seen[pool.Next()] = true
	}
	r.True(seen[stalled] && seen[healthy], "both endpoints should remain healthy after caller cancellation")
	// Per-RPC deadline exhaustion on a stalled endpoint must cool it down and steer subsequent traffic to healthy.
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, err = pool.SendSealed(rpcCtx, stalled, selp)
	rpcCancel()
	r.ErrorIs(err, context.DeadlineExceeded)
	for i := 0; i < 6; i++ {
		r.Equal(healthy, pool.Next(), "cooled-down endpoint stalled on RPC deadline must be skipped")
	}
}

type stalledStakingClient struct {
	iotexapi.APIServiceClient
	readDelay time.Duration
	metaDelay time.Duration
	acctDelay time.Duration
	height    uint64
	guard     *iotextypes.BucketGuard
	nonce     uint64
	err       error
	calls     atomic.Int64
}

func (s *stalledStakingClient) ReadState(ctx context.Context, _ *iotexapi.ReadStateRequest, _ ...grpc.CallOption) (*iotexapi.ReadStateResponse, error) {
	s.calls.Add(1)
	if s.readDelay > 0 {
		t := time.NewTimer(s.readDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if s.err != nil {
		return nil, s.err
	}
	data, _ := proto.Marshal(s.guard)
	return &iotexapi.ReadStateResponse{
		Data:            data,
		BlockIdentifier: &iotextypes.BlockIdentifier{Height: s.height},
	}, nil
}

func (s *stalledStakingClient) GetChainMeta(ctx context.Context, _ *iotexapi.GetChainMetaRequest, _ ...grpc.CallOption) (*iotexapi.GetChainMetaResponse, error) {
	s.calls.Add(1)
	if s.metaDelay > 0 {
		t := time.NewTimer(s.metaDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if s.err != nil {
		return nil, s.err
	}
	return &iotexapi.GetChainMetaResponse{ChainMeta: &iotextypes.ChainMeta{Height: s.height, ChainID: 3}}, nil
}

func (s *stalledStakingClient) GetAccount(ctx context.Context, _ *iotexapi.GetAccountRequest, _ ...grpc.CallOption) (*iotexapi.GetAccountResponse, error) {
	s.calls.Add(1)
	if s.acctDelay > 0 {
		t := time.NewTimer(s.acctDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if s.err != nil {
		return nil, s.err
	}
	return &iotexapi.GetAccountResponse{AccountMeta: &iotextypes.AccountMeta{PendingNonce: s.nonce}}, nil
}

func TestStakingReadAndSyncBoundStalledEndpoints(t *testing.T) {
	r := require.New(t)
	hung := &stalledStakingClient{
		readDelay: 5 * time.Second,
		metaDelay: 5 * time.Second,
		acctDelay: 5 * time.Second,
	}
	healthy := &stalledStakingClient{
		height: 15,
		guard:  &iotextypes.BucketGuard{Generation: 2, Nonce: 9},
		nonce:  7,
	}
	pool := &EndpointPool{
		Endpoints:            []string{"hung:1", "healthy:2"},
		Clients:              []iotexapi.APIServiceClient{hung, healthy},
		StartupRPCTimeout:    600 * time.Millisecond,
		RPCCallTimeout:       80 * time.Millisecond,
		StakingReadTimeout:   400 * time.Millisecond,
		StakingAttemptBudget: 80 * time.Millisecond,
	}

	// 1. minHeight > 0 rotates away from hung endpoint cleanly within staking attempt budget.
	start := time.Now()
	raw, h, err := pool.ReadStakingRawAtHeight(context.Background(), "get", []byte{0x01}, 10)
	r.NoError(err)
	r.Equal(uint64(15), h)
	r.NotEmpty(raw)
	r.Less(time.Since(start), 300*time.Millisecond)

	// 2. minHeight == 0 also bounds per-attempt calls and rotates rather than hanging.
	hungAll := &stalledStakingClient{readDelay: 5 * time.Second}
	poolMin0 := &EndpointPool{
		Endpoints:            []string{"hung:1", "healthy:2"},
		Clients:              []iotexapi.APIServiceClient{hungAll, healthy},
		RPCCallTimeout:       60 * time.Millisecond,
		StakingReadTimeout:   300 * time.Millisecond,
		StakingAttemptBudget: 60 * time.Millisecond,
	}
	start = time.Now()
	raw, h, err = poolMin0.ReadStakingRawAtHeight(context.Background(), "get", []byte{0x01}, 0)
	r.NoError(err)
	r.Equal(uint64(15), h)
	r.NotEmpty(raw)
	r.Less(time.Since(start), 250*time.Millisecond)

	// 3. Wallet.Sync and GetChainMeta tolerate a stalled endpoint without blocking startup.
	w, err := NewWallet(identityset.PrivateKey(0))
	r.NoError(err)
	start = time.Now()
	meta, err := pool.GetChainMeta(context.Background())
	r.NoError(err)
	r.Equal(uint64(15), meta.GetHeight())
	r.Less(time.Since(start), 250*time.Millisecond)

	start = time.Now()
	r.NoError(w.Sync(context.Background(), pool))
	r.Equal(uint64(7), w.PeekNonce())
	r.Less(time.Since(start), 250*time.Millisecond)

	// 4. Multiple stalled prefix endpoints plus stale-nonce node must still discover highest PendingNonce concurrently.
	hung1 := &stalledStakingClient{acctDelay: 5 * time.Second}
	hung2 := &stalledStakingClient{acctDelay: 5 * time.Second}
	hung3 := &stalledStakingClient{acctDelay: 5 * time.Second}
	staleHealthy := &stalledStakingClient{nonce: 5}
	fresherHealthy := &stalledStakingClient{acctDelay: 5 * time.Millisecond, nonce: 11}
	prefixPool := &EndpointPool{
		Endpoints:         []string{"h1", "h2", "h3", "stale", "fresher"},
		Clients:           []iotexapi.APIServiceClient{hung1, hung2, hung3, staleHealthy, fresherHealthy},
		StartupRPCTimeout: 180 * time.Millisecond,
		RPCCallTimeout:    60 * time.Millisecond,
	}
	start = time.Now()
	r.NoError(w.Sync(context.Background(), prefixPool))
	r.Equal(uint64(11), w.PeekNonce(), "must reach fresher healthy node past 3 stalled prefix nodes")
	r.Less(time.Since(start), 160*time.Millisecond)

	// A recovering (previously cooled-down) endpoint still gets its per-call timeout to contribute its higher nonce.
	recovering := &stalledStakingClient{acctDelay: 35 * time.Millisecond, nonce: 15}
	prefixPool.recordEndpointOutcome(4, false) // put index 4 in cooldown while slower than fast healthy nodes
	prefixPool.Clients[4] = recovering
	start = time.Now()
	r.NoError(w.Sync(context.Background(), prefixPool))
	r.Equal(uint64(15), w.PeekNonce(), "cooling-down recovering endpoint must still contribute higher PendingNonce within RPCCallTimeout")
	r.Less(time.Since(start), 160*time.Millisecond)
}

func TestBoundedReservoirSamplingCapsTelemetryMemory(t *testing.T) {
	r := require.New(t)
	st := &WorkloadStats{Name: "tps-flood"}
	const total = 50000
	for i := 1; i <= total; i++ {
		st.RecordLatency(time.Duration(i) * time.Microsecond)
		st.RecordQueueDelay(time.Duration(i*2) * time.Microsecond)
	}
	r.Len(st.latencies.samples, maxTelemetrySamples)
	r.Len(st.queueDelays.samples, maxTelemetrySamples)

	snap := st.Snapshot()
	r.Equal(uint64(total), snap.LatencySampleCount)
	r.Equal(uint64(total), snap.QueueDelaySampleCount)
	r.InDelta(25.0005, snap.AvgLatencyMs, 0.01)
	r.InDelta(50.0, snap.MaxLatencyMs, 0.01)
	r.InDelta(100.0, snap.MaxQueueDelayMs, 0.01)
	r.InDelta(25.0, snap.P50LatencyMs, 2.0)
	r.InDelta(47.5, snap.P95LatencyMs, 2.0)
	r.InDelta(49.5, snap.P99LatencyMs, 1.0)
}
