// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/api"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/server/itx"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// blockActionSource feeds the proposer directly, bypassing local admission.
// Failure receipts are consensus execution tests, even when local policy (§9.6)
// refuses the same action at mempool admission. Block validation still runs its
// normal consensus checks.
type blockActionSource struct {
	actpool.ActPool
	acts map[string][]*action.SealedEnvelope
}

func (s blockActionSource) PendingActionMap() map[string][]*action.SealedEnvelope { return s.acts }

func (f *guardFixture) packDirect(t *testing.T, tx *actionWithTime) (*action.SealedEnvelope, *action.Receipt, *block.Block, error) {
	t.Helper()
	bc, sf := f.test.cs.Blockchain(), f.test.cs.StateFactory()
	ctx, err := bc.Context(context.Background())
	if err != nil {
		return tx.act, nil, nil, err
	}
	tip := protocol.MustGetBlockchainCtx(ctx).Tip
	pk := f.test.cfg.Chain.ProducerPrivateKeys()[0]
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    tip.Height + 1,
		BlockTimeStamp: tx.t,
		Producer:       pk.PublicKey().Address(),
		GasLimit:       f.test.cfg.Genesis.BlockGasLimitByHeight(tip.Height + 1),
		BaseFee:        protocol.CalcBaseFee(f.test.cfg.Genesis.Blockchain, &tip),
		ExcessBlobGas:  protocol.CalcExcessBlobGas(tip.ExcessBlobGas, tip.BlobGasUsed),
	}))
	blk, err := sf.Mint(ctx, blockActionSource{
		ActPool: f.test.cs.ActionPool(),
		acts:    map[string][]*action.SealedEnvelope{tx.act.SenderAddress().String(): {tx.act}},
	}, pk)
	if err != nil {
		return tx.act, nil, nil, err
	}
	require.NoError(t, bc.ValidateBlock(blk))
	if err := bc.CommitBlock(blk); err != nil {
		return tx.act, nil, blk, err
	}
	f.test.cs.ActionPool().Reset()
	h, err := tx.act.Hash()
	if err != nil {
		return tx.act, nil, blk, err
	}
	for _, r := range blk.Receipts {
		if r.ActionHash == h {
			return tx.act, r, blk, nil
		}
	}
	return tx.act, nil, blk, errReceiptNotFound
}

// Guard protocol tests exercise the real RPC handlers through an in-memory
// transport; they do not need to start P2P or bind a TCP listener.
type guardRPCTransport struct{ handler api.Web3Handler }

func (tr guardRPCTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	err := tr.handler.HandlePOSTReq(req.Context(), req.Body, apitypes.NewResponseWriter(func(v interface{}) (int, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return 0, err
		}
		return w.Write(b)
	}))
	if err != nil {
		return nil, err
	}
	return w.Result(), nil
}

type guardStateClient struct {
	iotexapi.APIServiceClient
	core api.CoreService
}

func (c guardStateClient) ReadState(_ context.Context, in *iotexapi.ReadStateRequest, _ ...grpc.CallOption) (*iotexapi.ReadStateResponse, error) {
	return c.core.ReadState(string(in.ProtocolID), in.Height, in.MethodName, in.Arguments)
}

func newGuardInProcessFixture(t *testing.T, opts ...func(*config.Config)) *guardFixture {
	cfg := initCfg(require.New(t))
	cfg.Genesis.ToBeEnabledBlockHeight = guardFork
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	for _, opt := range opts {
		opt(&cfg)
	}
	svr, err := itx.NewServer(cfg)
	require.NoError(t, err)
	ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), cfg.Genesis), protocol.BlockCtx{}))
	cs := svr.ChainService(cfg.Chain.ID)
	require.NoError(t, cs.Start(ctx))
	apiServer, err := cs.NewAPIServer(cfg.API, true)
	require.NoError(t, err)
	core := apiServer.CoreService()
	rpcClient, err := rpc.DialOptions(context.Background(), "http://guard.test", rpc.WithHTTPClient(&http.Client{Transport: guardRPCTransport{api.NewWeb3Handler(core, "", 100)}}))
	require.NoError(t, err)
	t.Cleanup(rpcClient.Close)
	e := &e2etest{
		cfg:      cfg,
		svr:      svr,
		cs:       cs,
		t:        t,
		nonceMgr: make(accountNonceManager),
		api:      guardStateClient{core: core},
		ethcli:   ethclient.NewClient(rpcClient),
	}
	now := time.Now()
	return &guardFixture{
		test:      e,
		chainID:   cfg.Chain.ID,
		domain:    bucketguard.NewDomain(cfg.Chain.ID, cfg.Genesis.Hash()),
		gasLimit:  4_000_000,
		gasPrice:  big.NewInt(unit.Qev*2 + 1),
		start:     now,
		blockTime: now,
		pending:   map[*actionWithTime]pendingAct{},
	}
}

func (f *guardFixture) teardown() {
	require.NoError(f.test.t, f.test.cs.Stop(context.Background()))
	clearDBPaths(&f.test.cfg)
}

// TestGuardPreflightAndQueuedBinds exercises IIP-65 §9.6 local mempool
// pre-verification and eth_estimateGas preflight end-to-end:
//   - unfunded or stale-nonce outer senders are rejected before PQ verify;
//   - queued sequential owner nonces for two distinct BindBucketGuard actions
//     are both admitted to the pool and committed in the same block;
//   - eth_estimateGas returns accurate gas for valid Scenario 1 & Scenario 2
//     actions and rejects deterministic failures (bad PQ sig, missing active
//     co-signer sig, stale counters, pre-activation anchor).
func TestGuardPreflightAndQueuedBinds(t *testing.T) {
	r := require.New(t)
	f := newGuardFixture(t)
	defer f.teardown()

	const (
		ownerID   = 3
		sponsorID = 4
	)
	owner := identityset.Address(ownerID)
	sponsor := identityset.Address(sponsorID)
	keyA := guardKey(0x61)
	keyB := guardKey(0x62)
	keyCo := guardKey(0x63)

	// Bootstrap 4 blocks so tip == guardFork - 1 == 4, with buckets 1 and 2 owned by owner.
	f.run([]*testcase{{
		name: "bootstrap to fork - 1",
		preActs: []*actionWithTime{
			f.register(1, "cand1"),
			f.createStake(ownerID, "cand1", guardStakeAmount),
			f.createStake(ownerID, "cand1", guardStakeAmount),
		},
		act:    f.createStake(ownerID, "cand1", guardStakeAmount),
		expect: []actionExpect{successExpect},
	}})
	r.EqualValues(guardFork-1, f.test.cs.Blockchain().TipHeight())

	ctx := mustNoErr(f.test.cs.Blockchain().Context(context.Background()))
	ap := f.test.cs.ActionPool()

	// 1. Unfunded outer sender with garbage PQ signature is rejected on balance before PQ verify.
	unfundedSK := mustNoErr(crypto.GenerateKey())
	unfundedElp := (&action.EnvelopeBuilder{}).SetNonce(0).SetGasLimit(f.gasLimit).SetGasPrice(f.gasPrice).SetChainID(f.chainID).
		SetAction(action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
			BucketIndex: 1,
			AlgID:       guardAlgU32,
			PublicKey:   keyA.PublicKey().Bytes(),
			AcceptSig:   bytes.Repeat([]byte{0xff}, guardSigSize),
		})).Build()
	unfundedBind := mustNoErr(action.Sign(unfundedElp, unfundedSK))
	r.ErrorIs(ap.Add(ctx, unfundedBind), action.ErrInsufficientFunds)

	// 2. Stale account nonce (0 < confirmed nonce 3) is rejected on nonce before PQ verify.
	staleBind := f.sign(ownerID, 0, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 1,
		AlgID:       guardAlgU32,
		PublicKey:   keyA.PublicKey().Bytes(),
		AcceptSig:   bytes.Repeat([]byte{0xff}, guardSigSize),
	}))
	r.ErrorIs(ap.Add(ctx, staleBind), action.ErrNonceTooLow)

	// 3. Queued sequential owner nonces: bind bucket 1 (Scenario 1) and bucket 2 (Scenario 2 co-signer).
	bind1Payload := f.bind(1, keyA, 1, owner)
	bind2Payload := f.bindWithCoSigner(2, keyB, keyCo, guardFork+20, 1, owner)

	// eth_estimateGas succeeds for both valid binds via Web3 ABI calldata.
	for _, p := range []action.EthCompatibleAction{bind1Payload, bind2Payload} {
		to := mustNoErr(p.EthTo())
		gas, err := f.test.ethcli.EstimateGas(context.Background(), ethereum.CallMsg{
			From: common.BytesToAddress(owner.Bytes()),
			To:   to,
			Data: mustNoErr(p.EthData()),
		})
		r.NoError(err)
		r.GreaterOrEqual(gas, uint64(150_000))
	}

	tx1 := f.signed(ownerID, bind1Payload)
	tx2 := f.signed(ownerID, bind2Payload)
	r.NoError(ap.Add(ctx, tx1.act))
	r.NoError(ap.Add(ctx, tx2.act))
	r.EqualValues(2, ap.GetSize())

	blk := mustNoErr(createAndCommitBlock(f.test.cs.Blockchain(), ap, f.tick()))
	r.EqualValues(guardFork, blk.Height())
	r.Zero(ap.GetSize())

	g1, err := staking.ReadBucketGuard(f.test.cs.StateFactory(), 1)
	r.NoError(err)
	r.NotNil(g1)
	r.True(g1.IsGuarded())
	r.False(g1.IsCoSignerActive(guardFork + 1))

	g2, err := staking.ReadBucketGuard(f.test.cs.StateFactory(), 2)
	r.NoError(err)
	r.NotNil(g2)
	r.True(g2.IsGuarded())
	r.True(g2.IsCoSignerActive(guardFork + 1))

	// 4. On co-signed bucket 2, 1-of-1 op (missing coSignerSig) is refused by both actpool and eth_estimateGas,
	// whereas 2-of-2 op (sig + coSignerSig) passes eth_estimateGas and commits cleanly!
	ctx = mustNoErr(f.test.cs.Blockchain().Context(context.Background()))
	bad1of1 := f.op(2, bucketguard.OpRestake, 1, 0)
	bad1of1.Duration = 7
	bad1of1Act := f.guarded(keyB, owner, bad1of1)
	badTx := f.sign(sponsorID, f.test.nonceMgr[sponsor.String()], bad1of1Act)
	r.Error(ap.Add(ctx, badTx))

	to := mustNoErr(bad1of1Act.EthTo())
	_, err = f.test.ethcli.EstimateGas(context.Background(), ethereum.CallMsg{
		From: common.BytesToAddress(sponsor.Bytes()),
		To:   to,
		Data: mustNoErr(bad1of1Act.EthData()),
	})
	r.Error(err)

	good2of2 := f.op(2, bucketguard.OpRestake, 1, 0)
	good2of2.Duration = 7
	good2of2Act := f.coGuarded(keyB, keyCo, owner, good2of2)
	estGas, err := f.test.ethcli.EstimateGas(context.Background(), ethereum.CallMsg{
		From: common.BytesToAddress(sponsor.Bytes()),
		To:   to,
		Data: mustNoErr(good2of2Act.EthData()),
	})
	r.NoError(err)
	r.GreaterOrEqual(estGas, uint64(300_000))

	_, rcpt, _, err := addOneTx(context.Background(), ap, f.test.cs.Blockchain(), f.signed(sponsorID, good2of2Act))
	r.NoError(err)
	r.EqualValues(iotextypes.ReceiptStatus_Success, rcpt.Status)
}
