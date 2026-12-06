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
	"os"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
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
	require.False(t, report.HasFailures(), report.FailureSummary())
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
