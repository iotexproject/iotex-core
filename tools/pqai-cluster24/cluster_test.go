// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

func TestSSHConfigAndArgsNeverDisableVerification(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// 1. Omitted --ssh-known-hosts creates 0600 per-workdir known_hosts with accept-new.
	khAuto, strictAuto, err := resolveSSHConfig(tmp, "")
	r.NoError(err)
	r.False(strictAuto)
	r.Equal(filepath.Join(tmp, "known_hosts"), khAuto)
	info, err := os.Stat(khAuto)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info.Mode().Perm())

	vAuto := &validatorAccount{
		SSHHost:          "192.0.2.10",
		SSHUser:          "ubuntu",
		KnownHostsPath:   khAuto,
		StrictKnownHosts: strictAuto,
	}
	argsAuto := strings.Join(vAuto.sshArgs(), " ")
	r.Contains(argsAuto, "StrictHostKeyChecking=accept-new")
	r.Contains(argsAuto, "UserKnownHostsFile="+khAuto)
	r.NotContains(argsAuto, "StrictHostKeyChecking=no")
	r.NotContains(argsAuto, "/dev/null")

	// 2. Explicit --ssh-known-hosts enforces StrictHostKeyChecking=yes.
	explicitKH := filepath.Join(tmp, "pinned_known_hosts")
	r.NoError(os.WriteFile(explicitKH, []byte("192.0.2.10 ssh-ed25519 AAAA\n"), 0o600))
	khStrict, strictFlag, err := resolveSSHConfig(tmp, explicitKH)
	r.NoError(err)
	r.True(strictFlag)
	r.Equal(explicitKH, khStrict)

	vStrict := &validatorAccount{
		SSHHost:          "192.0.2.10",
		KnownHostsPath:   khStrict,
		StrictKnownHosts: strictFlag,
	}
	argsStrict := strings.Join(vStrict.sshArgs(), " ")
	r.Contains(argsStrict, "StrictHostKeyChecking=yes")
	r.Contains(argsStrict, "UserKnownHostsFile="+explicitKH)
	r.NotContains(argsStrict, "StrictHostKeyChecking=no")
	r.NotContains(argsStrict, "/dev/null")

	// 3. Missing explicit --ssh-known-hosts fails fast.
	_, _, err = resolveSSHConfig(tmp, filepath.Join(tmp, "does-not-exist"))
	r.Error(err)
}

func TestCredentialDirectoryAndFilePermissions(t *testing.T) {
	r := require.New(t)
	workDir := filepath.Join(t.TempDir(), "cluster-work")
	r.NoError(os.MkdirAll(workDir, 0o755))

	c, err := newCluster(".", workDir, "/bin/true", "/bin/true", "", "", 5, 97, 121)
	r.NoError(err)
	r.NoError(c.writeGenesisAndConfigs())

	wInfo, err := os.Stat(workDir)
	r.NoError(err)
	r.Equal(os.FileMode(0o700), wInfo.Mode().Perm())

	genInfo, err := os.Stat(c.genesisPath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), genInfo.Mode().Perm())

	for _, v := range c.validators {
		vInfo, err := os.Stat(v.Dir)
		r.NoError(err)
		r.Equal(os.FileMode(0o700), vInfo.Mode().Perm())

		cgInfo, err := os.Stat(v.CandGuardKeyDir)
		r.NoError(err)
		r.Equal(os.FileMode(0o700), cgInfo.Mode().Perm())

		cfgInfo, err := os.Stat(v.ConfigPath)
		r.NoError(err)
		r.Equal(os.FileMode(0o600), cfgInfo.Mode().Perm())

		pqInfo, err := os.Stat(v.PQTLSKeyPath)
		r.NoError(err)
		r.Equal(os.FileMode(0o600), pqInfo.Mode().Perm())
	}

	// Overwriting an existing world-readable secret file must tighten permissions to 0600.
	target := c.validators[0].ConfigPath
	r.NoError(os.Chmod(target, 0o644))
	r.NoError(writePrivateFile(target, []byte("secret: test\n")))
	tightInfo, err := os.Stat(target)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), tightInfo.Mode().Perm())
}

func TestValidateStressResultsThresholds(t *testing.T) {
	r := require.New(t)
	healthy := stressStatsSnapshot{
		TransfersSent:             100,
		TransfersAccepted:         100,
		TransfersConfirmed:        100,
		BucketOpsSent:             10,
		BucketOpsAccepted:         10,
		BucketOpsConfirmed:        10,
		CandOpsSent:               10,
		CandOpsAccepted:           10,
		CandOpsConfirmed:          10,
		BunkerNetSent:             30,
		BunkerNetAccepted:         30,
		BunkerNetConfirmed:        30,
		BunkerSandboxConfirmed:    10,
		BunkerVaultConfirmed:      10,
		BunkerPQVerifierConfirmed: 10,
		AdversarialSent:           5,
		AdversarialRejected:       5,
		SendErrors:                0,
	}
	r.NoError(validateStressResults(healthy, true))
	r.NoError(validateStressResults(healthy, false))

	// Reverted transactions must fail.
	rev := healthy
	rev.TransfersReverted = 1
	rev.TransfersConfirmed = 99
	r.Error(validateStressResults(rev, false))

	// Missing reserveChallenge or PQVerifier confirmation must fail even if Sandbox confirmed.
	missingVault := healthy
	missingVault.BunkerVaultConfirmed = 0
	r.Error(validateStressResults(missingVault, false))

	missingPQV := healthy
	missingPQV.BunkerPQVerifierConfirmed = 0
	r.Error(validateStressResults(missingPQV, false))

	// Unresolved transactions above cap must fail.
	unres := healthy
	unres.TransfersUnresolved = 20
	unres.TransfersConfirmed = 80
	r.Error(validateStressResults(unres, false))

	// Excessive send errors must fail.
	sendErrs := healthy
	sendErrs.SendErrors = 20
	r.Error(validateStressResults(sendErrs, false))

	// Adversarial mismatch must fail.
	advFail := healthy
	advFail.AdversarialRejected = 4
	r.Error(validateStressResults(advFail, false))
}

type mockClusterAPIServer struct {
	iotexapi.UnimplementedAPIServiceServer
	mu             sync.Mutex
	seq            atomic.Uint64
	receipts       map[string]*iotextypes.Receipt
	failHash       string
	onReceiptPoll  func(hash string)
	releaseReceipt chan struct{}
	receiptDelay   time.Duration
	blockHashHex   string
	candGuardData  []byte
}

func (m *mockClusterAPIServer) GetChainMeta(_ context.Context, _ *iotexapi.GetChainMetaRequest) (*iotexapi.GetChainMetaResponse, error) {
	return &iotexapi.GetChainMetaResponse{
		ChainMeta: &iotextypes.ChainMeta{Height: 10},
	}, nil
}

func (m *mockClusterAPIServer) GetBlockMetas(_ context.Context, _ *iotexapi.GetBlockMetasRequest) (*iotexapi.GetBlockMetasResponse, error) {
	h := m.blockHashHex
	if h == "" {
		h = strings.Repeat("aa", 32)
	}
	return &iotexapi.GetBlockMetasResponse{
		BlkMetas: []*iotextypes.BlockMeta{{Hash: h, Height: 9}},
	}, nil
}

func (m *mockClusterAPIServer) ReadState(_ context.Context, _ *iotexapi.ReadStateRequest) (*iotexapi.ReadStateResponse, error) {
	return &iotexapi.ReadStateResponse{Data: m.candGuardData}, nil
}

func (m *mockClusterAPIServer) GetAccount(_ context.Context, _ *iotexapi.GetAccountRequest) (*iotexapi.GetAccountResponse, error) {
	return &iotexapi.GetAccountResponse{
		AccountMeta: &iotextypes.AccountMeta{PendingNonce: 1},
	}, nil
}

func (m *mockClusterAPIServer) SendAction(_ context.Context, _ *iotexapi.SendActionRequest) (*iotexapi.SendActionResponse, error) {
	id := m.seq.Add(1)
	h := fmt.Sprintf("%064x", id)
	rcpt := &iotextypes.Receipt{
		Status:    uint64(iotextypes.ReceiptStatus_Success),
		BlkHeight: 1,
	}
	m.mu.Lock()
	if m.receipts == nil {
		m.receipts = make(map[string]*iotextypes.Receipt)
	}
	if m.failHash == "" && id == 2 {
		rcpt.Status = uint64(iotextypes.ReceiptStatus_Failure)
		m.failHash = h
	}
	m.receipts[h] = rcpt
	m.mu.Unlock()
	return &iotexapi.SendActionResponse{ActionHash: h}, nil
}

func (m *mockClusterAPIServer) GetReceiptByAction(ctx context.Context, req *iotexapi.GetReceiptByActionRequest) (*iotexapi.GetReceiptByActionResponse, error) {
	m.mu.Lock()
	release := m.releaseReceipt
	onPoll := m.onReceiptPoll
	delay := m.receiptDelay
	m.mu.Unlock()
	if onPoll != nil {
		onPoll(req.GetActionHash())
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	rcpt, ok := m.receipts[req.GetActionHash()]
	m.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &iotexapi.GetReceiptByActionResponse{
		ReceiptInfo: &iotexapi.ReceiptInfo{Receipt: rcpt},
	}, nil
}

func TestStressInjectorBoundedReceiptPoolTracksAllKinds(t *testing.T) {
	r := require.New(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	defer lis.Close()

	srv := grpc.NewServer()
	mockAPI := &mockClusterAPIServer{}
	iotexapi.RegisterAPIServiceServer(srv, mockAPI)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	_, portStr, err := net.SplitHostPort(lis.Addr().String())
	r.NoError(err)
	port, err := strconv.Atoi(portStr)
	r.NoError(err)

	sk, err := crypto.GenerateKey()
	r.NoError(err)
	injAcct := &injectorAccount{Index: 0, PrivKey: sk, Addr: sk.PublicKey().Address()}
	val := &validatorAccount{
		Index:    0,
		Host:     "127.0.0.1",
		GRPCPort: port,
	}
	c := &cluster{
		remoteMode: true, // marks validators running without OS process cmd
		validators: []*validatorAccount{val},
		injectors:  []*injectorAccount{injAcct},
	}

	inj, err := newStressInjector(c, 20)
	r.NoError(err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	drainCtx, drainCancel := context.WithCancel(ctx)
	defer drainCancel()
	inj.drainCtx = drainCtx
	inj.drainCancel = drainCancel
	inj.pendingReceipts = make(chan pendingReceiptTask, 16)
	inj.started = true

	inj.receiptWG.Add(1)
	go inj.runReceiptVerifier(drainCtx, inj.pendingReceipts)

	cli, err := c.grpcClient(val)
	r.NoError(err)
	kinds := []txKind{txTransfer, txBunkerSandbox, txBunkerVault, txBunkerPQVerifier}
	for _, k := range kinds {
		resp, serr := cli.SendAction(ctx, &iotexapi.SendActionRequest{})
		r.NoError(serr)
		if k == txTransfer {
			inj.stats.TransfersAccepted.Add(1)
		} else {
			inj.stats.BunkerNetSucceeded.Add(1)
		}
		inj.enqueueReceipt(k, val, resp.GetActionHash())
	}

	inj.stop()
	snap := inj.stats.snapshot()
	r.Equal(uint64(1), snap.TransfersAccepted)
	r.Equal(uint64(1), snap.TransfersConfirmed)
	r.Equal(uint64(3), snap.BunkerNetAccepted)
	// Mock server marks seq == 2 (txBunkerSandbox) as ReceiptStatus_Failure.
	r.Equal(uint64(2), snap.BunkerNetConfirmed)
	r.Equal(uint64(1), snap.BunkerNetReverted)
	r.Equal(uint64(0), snap.BunkerSandboxConfirmed)
	r.Equal(uint64(1), snap.BunkerVaultConfirmed)
	r.Equal(uint64(1), snap.BunkerPQVerifierConfirmed)
	r.Equal(uint64(0), snap.BunkerNetUnresolved)

	// Verify shutdown on context cancellation stops cleanly without hanging.
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		c.StopAll()
	}()
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("StopAll hung")
	}
}

func TestProtocolOpsDrainAcceptedReceiptAcrossSubmitStop(t *testing.T) {
	r := require.New(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	defer lis.Close()

	seed := make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	seed[0] = 0x42
	slhSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seed)
	r.NoError(err)
	subSeed := make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	subSeed[0] = 0x43
	subSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, subSeed)
	r.NoError(err)

	var rec staking.CandidateGuardRecord
	rec.RootAlgID = pqcrypto.AlgSLHDSA192s
	rec.RootPubKey = slhSK.PublicKey().Bytes()
	rec.SubRootAlgID = pqcrypto.AlgSLHDSA192s
	rec.ConsensusSubRootPK = subSK.PublicKey().Bytes()
	rec.Generation = 1
	rec.Nonce = 1
	rec.MinSubtreeSeqFloor = 1
	recBytes, err := rec.Serialize()
	r.NoError(err)

	releaseCh := make(chan struct{})
	receiptPollCh := make(chan string, 16)
	mockAPI := &mockClusterAPIServer{
		failHash:       "none", // ensure seq 2 also succeeds cleanly
		releaseReceipt: releaseCh,
		blockHashHex:   strings.Repeat("11", 32),
		candGuardData:  recBytes,
		onReceiptPoll: func(hash string) {
			select {
			case receiptPollCh <- hash:
			default:
			}
		},
	}
	srv := grpc.NewServer()
	iotexapi.RegisterAPIServiceServer(srv, mockAPI)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	_, portStr, err := net.SplitHostPort(lis.Addr().String())
	r.NoError(err)
	port, err := strconv.Atoi(portStr)
	r.NoError(err)

	sk, err := crypto.GenerateKey()
	r.NoError(err)

	addr := sk.PublicKey().Address()
	var candID [20]byte
	copy(candID[:], addr.Bytes())
	injAcct := &injectorAccount{Index: 0, PrivKey: sk, Addr: addr}

	vals := make([]*validatorAccount, 12)
	for i := range vals {
		vals[i] = &validatorAccount{
			Index:     i,
			Name:      fmt.Sprintf("val-%02d", i),
			PrivKey:   sk,
			Addr:      addr,
			CandID:    candID,
			RootSK:    slhSK,
			SubRootSK: subSK,
			Host:      "127.0.0.1",
			GRPCPort:  port,
		}
	}
	c := &cluster{
		remoteMode:  true,
		genesisHash: [32]byte(sha256.Sum256([]byte("test-genesis"))),
		validators:  vals,
		injectors:   []*injectorAccount{injAcct},
	}
	defer c.StopAll()

	inj, err := newStressInjector(c, 10)
	r.NoError(err)
	inj.bucketTesters = []*bucketTester{{
		inj:         injAcct,
		guardKey:    slhSK,
		bucketIndex: 1,
		guardNonce:  0,
	}}

	// 1. Accepted BucketOp waiting for receipt must survive submitCtx cancellation and settle via drainCtx.
	submitCtx1, submitCancel1 := context.WithCancel(context.Background())
	drainCtx1, drainCancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel1()

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		inj.runBucketOpIteration(submitCtx1, drainCtx1, vals[0], 1, sha256.Sum256([]byte("bg")))
	}()

	<-receiptPollCh
	submitCancel1()
	time.Sleep(25 * time.Millisecond) // allow cancellation propagation; waitReceiptAcrossHealthy must still wait on drainCtx1
	close(releaseCh)
	<-done1

	// 2. Accepted CandOp waiting for receipt must also survive submitCtx cancellation and settle via drainCtx.
	releaseCh2 := make(chan struct{})
	mockAPI.mu.Lock()
	mockAPI.releaseReceipt = releaseCh2
	for len(receiptPollCh) > 0 {
		<-receiptPollCh
	}
	mockAPI.mu.Unlock()
	submitCtx2, submitCancel2 := context.WithCancel(context.Background())
	drainCtx2, drainCancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel2()

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		inj.runCandOpIteration(submitCtx2, drainCtx2, vals[0], 2)
	}()

	<-receiptPollCh
	submitCancel2()
	time.Sleep(25 * time.Millisecond)
	close(releaseCh2)
	<-done2

	snap := inj.stats.snapshot()
	r.Equal(uint64(1), snap.BucketOpsAccepted)
	r.Equal(uint64(1), snap.BucketOpsConfirmed)
	r.Zero(snap.BucketOpsUnresolved)
	r.Equal(uint64(1), snap.CandOpsAccepted)
	r.Equal(uint64(1), snap.CandOpsConfirmed)
	r.Zero(snap.CandOpsUnresolved)
}

func TestWaitReceiptAcrossHealthyEnforcesOverallTimeout(t *testing.T) {
	r := require.New(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	defer lis.Close()

	mockAPI := &mockClusterAPIServer{
		receiptDelay: 500 * time.Millisecond,
	}
	srv := grpc.NewServer()
	iotexapi.RegisterAPIServiceServer(srv, mockAPI)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	_, portStr, err := net.SplitHostPort(lis.Addr().String())
	r.NoError(err)
	port, err := strconv.Atoi(portStr)
	r.NoError(err)

	vals := make([]*validatorAccount, 6)
	for i := range vals {
		vals[i] = &validatorAccount{Index: i, Host: "127.0.0.1", GRPCPort: port}
	}
	c := &cluster{
		remoteMode: true,
		validators: vals,
	}
	defer c.StopAll()

	start := time.Now()
	rcpt, err := c.waitReceiptAcrossHealthy(context.Background(), vals[0], strings.Repeat("aa", 32), 120*time.Millisecond)
	elapsed := time.Since(start)
	r.Error(err)
	r.Nil(rcpt)
	// Without overall lookupCtx, 6 validators x 500ms would take ~3s; overall timeout must bound the sweep cleanly.
	r.Less(elapsed, 400*time.Millisecond)
}

func TestExitedValidatorExcludedFromLivenessAndRotation(t *testing.T) {
	r := require.New(t)
	lisDead, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	defer lisDead.Close()
	lisLive, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	defer lisLive.Close()

	deadAPI := &mockClusterAPIServer{receiptDelay: 2 * time.Second}
	liveAPI := &mockClusterAPIServer{
		receipts: map[string]*iotextypes.Receipt{
			strings.Repeat("ab", 32): {Status: uint64(iotextypes.ReceiptStatus_Success), BlkHeight: 5},
		},
	}

	srvDead := grpc.NewServer()
	iotexapi.RegisterAPIServiceServer(srvDead, deadAPI)
	go func() { _ = srvDead.Serve(lisDead) }()
	defer srvDead.Stop()

	srvLive := grpc.NewServer()
	iotexapi.RegisterAPIServiceServer(srvLive, liveAPI)
	go func() { _ = srvLive.Serve(lisLive) }()
	defer srvLive.Stop()

	_, deadPortStr, _ := net.SplitHostPort(lisDead.Addr().String())
	deadPort, _ := strconv.Atoi(deadPortStr)
	_, livePortStr, _ := net.SplitHostPort(lisLive.Addr().String())
	livePort, _ := strconv.Atoi(livePortStr)

	exitedDone := make(chan struct{})
	liveDone := make(chan struct{})
	defer close(liveDone)

	sk, err := crypto.GenerateKey()
	r.NoError(err)
	injAcct := &injectorAccount{Index: 0, PrivKey: sk, Addr: sk.PublicKey().Address()}

	vals := make([]*validatorAccount, numValidators)
	vals[0] = &validatorAccount{
		Index:    0,
		Host:     "127.0.0.1",
		GRPCPort: deadPort,
		cmd:      &exec.Cmd{Process: &os.Process{Pid: 1111}},
		done:     exitedDone,
	}
	for i := 1; i < numValidators; i++ {
		vals[i] = &validatorAccount{
			Index:    i,
			Host:     "127.0.0.1",
			GRPCPort: livePort,
			cmd:      &exec.Cmd{Process: &os.Process{Pid: 2000 + i}},
			done:     liveDone,
		}
	}
	c := &cluster{
		remoteMode: false,
		validators: vals,
		injectors:  []*injectorAccount{injAcct},
	}
	defer func() {
		for _, v := range vals {
			v.mu.Lock()
			if v.conn != nil {
				_ = v.conn.Close()
				v.conn = nil
			}
			v.cmd = nil
			v.done = nil
			v.mu.Unlock()
		}
	}()

	r.True(c.isValidatorRunning(vals[0]), "open done channel should report running")
	// Simulate unexpected process exit without stopValidator having been called.
	close(exitedDone)
	r.False(c.isValidatorRunning(vals[0]), "closed done channel must immediately mark exited validator dead")

	inj, err := newStressInjector(c, 10)
	r.NoError(err)
	picked := inj.pickHealthyValidator(0)
	r.NotEqual(0, picked.Index, "exited validator 0 must not be picked for traffic")

	var deadPolls atomic.Int64
	deadAPI.mu.Lock()
	deadAPI.onReceiptPoll = func(string) { deadPolls.Add(1) }
	deadAPI.mu.Unlock()

	rcpt, err := c.waitReceiptAcrossHealthy(context.Background(), vals[0], strings.Repeat("ab", 32), time.Second)
	r.NoError(err)
	r.Equal(uint64(5), rcpt.GetBlkHeight())
	r.Zero(deadPolls.Load(), "receipt polling must skip exited validator even when passed as preferred")
}
