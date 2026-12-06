// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/blockindex/indexpb"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockindex"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestBunkerNetPrecompileWeb3Routing(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const forkHeight = uint64(5)
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = forkHeight
	g.BunkerNetBlockHeight = forkHeight

	t.Run("coreService.checkContract gates on BunkerNet fork height", func(t *testing.T) {
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		core := &coreService{bc: bc}

		precompile := bunkernet.AddrCipherRegistry
		// Fallback context (e.g. bc.Context(ctx) without FeatureCtx) checks TipHeight+1.
		bc.EXPECT().Genesis().Return(g).Times(2)
		bc.EXPECT().TipHeight().Return(forkHeight - 2).Times(1) // next block is forkHeight - 1
		isPre, _, _, _ := core.isBunkerNetActive(context.Background()), false, false, error(nil)
		require.False(isPre, "tip+1 = forkHeight - 1 must not enable BunkerNet")

		bc.EXPECT().TipHeight().Return(forkHeight - 1).Times(1) // next block is forkHeight
		isPost := core.isBunkerNetActive(context.Background())
		require.True(isPost, "tip+1 = forkHeight must enable BunkerNet")

		// Explicit FeatureCtx controls pre/post fork without consulting bc.
		preCtx := protocol.WithFeatureCtx(genesis.WithGenesisContext(
			protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: forkHeight - 1}),
			g,
		))
		require.False(core.isBunkerNetActive(preCtx))

		postCtx := protocol.WithFeatureCtx(genesis.WithGenesisContext(
			protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: forkHeight}),
			g,
		))
		isContract, isStaking, isRewarding, err := core.checkContract(postCtx, &precompile)
		require.NoError(err)
		require.True(isContract)
		require.False(isStaking)
		require.False(isRewarding)
	})

	t.Run("eth_estimateGas routes to execution post-fork and transfer pre-fork", func(t *testing.T) {
		core := NewMockCoreService(ctrl)
		web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
		core.EXPECT().ChainID().Return(genesis.BunkerNetNativeChainID).Times(4)
		core.EXPECT().EVMNetworkID().Return(uint32(genesis.BunkerNetEVMChainID)).Times(4)
		core.EXPECT().Genesis().Return(g).Times(4)

		reqTemplate := func(blkParam string) gjson.Result {
			suffix := ""
			if blkParam != "" {
				suffix = `, "` + blkParam + `"`
			}
			return gjson.Parse(`{"params":[{
				"from":     "0x1111111111111111111111111111111111111111",
				"to":       "` + bunkernet.AddrBountyVault.Hex() + `",
				"gas":      "0x4c4b40",
				"gasPrice": "0xe8d4a51000",
				"value":    "0x0",
				"data":     "0x12345678"
			}` + suffix + `]}`)
		}

		// Explicit tip height 3 -> SimulateExecution runs at block 4 (forkHeight - 1):
		// IsBunkerNet(4) == false -> falls back to Account(IsContract=false) -> non-execution gas.
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10400), nil)
		preIn := reqTemplate("0x3")
		preGas, err := web3svr.estimateGas(context.Background(), &preIn)
		require.NoError(err)
		require.Equal(uint64ToHex(21000), preGas.(string))

		// Explicit tip height 4 -> SimulateExecution runs at block 5 (forkHeight):
		// IsBunkerNet(5) == true -> routes directly to EstimateExecutionGasConsumptionAt.
		core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), uint64(4)).
			Return(uint64(345678), []byte{0x01}, nil)
		postExplicit := reqTemplate("0x4")
		postGas, err := web3svr.estimateGas(context.Background(), &postExplicit)
		require.NoError(err)
		require.Equal(uint64ToHex(345678), postGas.(string))

		// Omitted block / "latest" sentinel (height=0) resolves TipHeight() and gates on TipHeight+1.
		core.EXPECT().TipHeight().Return(forkHeight - 2).Times(1) // Tip=3 -> execHeight=4 (pre-fork)
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10400), nil)
		preLatest := reqTemplate("latest")
		preLatestGas, err := web3svr.estimateGas(context.Background(), &preLatest)
		require.NoError(err)
		require.Equal(uint64ToHex(21000), preLatestGas.(string))

		core.EXPECT().TipHeight().Return(forkHeight - 1).Times(1) // Tip=4 -> execHeight=5 (post-fork)
		core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), uint64(0)).
			Return(uint64(456789), []byte{0x01}, nil)
		postOmitted := reqTemplate("")
		postOmittedGas, err := web3svr.estimateGas(context.Background(), &postOmitted)
		require.NoError(err)
		require.Equal(uint64ToHex(456789), postOmittedGas.(string))

		_ = big.NewInt(0)
		_ = common.Address{}
	})

	t.Run("sunset precompiles route to execution post-fork and eth_call rejects exceptional halts", func(t *testing.T) {
		sg := genesis.TestDefault()
		sg.VanuatuBlockHeight = 1
		sg.YapBlockHeight = 1
		testutil.NormalizeGenesisHeights(&sg.Blockchain)
		sg.ToBeEnabledBlockHeight = forkHeight
		sg.PairingSunsetBlockHeight = forkHeight
		sg.BunkerNetBlockHeight = forkHeight

		// checkContract classifies 0x0a, 0x06, 0x0b as execution targets post-sunset.
		core := NewMockCoreService(ctrl)
		web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
		for _, sunset := range []string{
			"0x000000000000000000000000000000000000000a",
			"0x0000000000000000000000000000000000000006",
			"0x000000000000000000000000000000000000000b",
		} {
			core.EXPECT().ChainID().Return(genesis.BunkerNetNativeChainID)
			core.EXPECT().EVMNetworkID().Return(uint32(genesis.BunkerNetEVMChainID))
			core.EXPECT().TipHeight().Return(forkHeight - 1)
			core.EXPECT().Genesis().Return(sg)
			core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), uint64(0)).
				Return(uint64(50_000), nil, nil)
			req := gjson.Parse(`{"params":[{
				"from": "0x1111111111111111111111111111111111111111",
				"to": "` + sunset + `",
				"gas": "0x100000",
				"gasPrice": "0x1",
				"value": "0x0",
				"data": "0x00"
			}]}`)
			_, err := web3svr.estimateGas(context.Background(), &req)
			require.NoError(err)
		}

		// eth_call returns RPC error for ReceiptStatus_ErrUnknown (disabled precompile) and ErrOutOfGas.
		for _, st := range []uint64{
			uint64(iotextypes.ReceiptStatus_ErrUnknown),
			uint64(iotextypes.ReceiptStatus_ErrOutOfGas),
			uint64(iotextypes.ReceiptStatus_ErrWriteProtection),
		} {
			core.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).Return("", &iotextypes.Receipt{Status: st}, nil)
			callReq := gjson.Parse(`{"params":[{
				"from": "0x1111111111111111111111111111111111111111",
				"to": "0x000000000000000000000000000000000000000a",
				"gas": "0x100000",
				"data": "0x00"
			}]}`)
			_, err := web3svr.call(context.Background(), &callReq)
			require.Error(err, "eth_call must error on non-success status %d", st)
		}
	})
}

type budgetTraceStateManager struct {
	*mock_chainmanager.MockStateManager
	budget *bunkernet.SandboxBudget
}

func (b *budgetTraceStateManager) Close() {}
func (b *budgetTraceStateManager) SandboxBudget() *bunkernet.SandboxBudget {
	return b.budget
}

func TestBunkerNetTraceTransactionPreservesBlockSandboxBudget(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const blkHeight = uint64(5)
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = 2
	g.BunkerNetBlockHeight = 2

	sandboxIo, err := address.FromBytes(bunkernet.AddrSandbox[:])
	require.NoError(err)
	loopCode := []byte{0x6f, 0x00, 0x00, 0x00}
	sbIn, err := bunkernet.PackSandboxCall("execute", loopCode, make([]byte, 32), uint64(5_000_000))
	require.NoError(err)
	targetAct, err := action.SignedExecution(sandboxIo.String(), identityset.PrivateKey(28), 1, big.NewInt(0), 1_000_000, big.NewInt(1), sbIn)
	require.NoError(err)
	actHash, err := targetAct.Hash()
	require.NoError(err)

	blkTime := time.Unix(g.Timestamp, 0).Add(time.Duration(blkHeight) * time.Second)
	blk, err := block.NewTestingBuilder().
		SetHeight(blkHeight).
		SetTimeStamp(blkTime).
		AddActions(targetAct).
		SignAndBuild(identityset.PrivateKey(27))
	require.NoError(err)

	aiRaw, err := proto.Marshal(&indexpb.ActionIndex{BlkHeight: blkHeight, TxNumber: 1})
	require.NoError(err)
	ai := &blockindex.ActionIndex{}
	require.NoError(ai.Deserialize(aiRaw))

	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	indexer := mock_blockindex.NewMockIndexer(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	sm := mock_chainmanager.NewMockStateManager(ctrl)

	// Fund caller account in mocked state manager and attach exhausted block sandbox budget.
	senderAcc := state.Account{Balance: unit.ConvertIotxToRau(1000)}
	senderBytes, err := senderAcc.Serialize()
	require.NoError(err)
	senderCfg, err := protocol.CreateStateConfig(protocol.LegacyKeyOption(hash.BytesToHash160(identityset.Address(28).Bytes())))
	require.NoError(err)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		cfg, cfgErr := protocol.CreateStateConfig(opts...)
		if cfgErr == nil && cfg != nil && string(cfg.Key) == string(senderCfg.Key) {
			if ds, ok := s.(state.Deserializer); ok {
				return blkHeight - 1, ds.Deserialize(senderBytes)
			}
		}
		return blkHeight - 1, state.ErrStateNotExist
	}).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().DelState(gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()

	exhausted := bunkernet.NewSandboxBudget(rv64im.MaxSandboxGasPerBlockBunkerNet)
	exhausted.Restore(rv64im.MaxSandboxGasPerBlockBunkerNet)
	ws := &budgetTraceStateManager{MockStateManager: sm, budget: exhausted}

	indexer.EXPECT().GetActionIndex(actHash[:]).Return(ai, nil)
	dao.EXPECT().GetBlockByHeight(blkHeight).Return(&blk, nil).Times(2)
	dao.EXPECT().Header(blk.HashBlock()).Return(&blk.Header, nil)
	dao.EXPECT().GetReceipts(blkHeight).Return([]*action.Receipt{{ActionHash: actHash, Status: uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), GasConsumed: 100_000}}, nil)
	bc.EXPECT().ChainID().Return(genesis.BunkerNetNativeChainID).AnyTimes()
	bc.EXPECT().EvmNetworkID().Return(uint32(genesis.BunkerNetEVMChainID)).AnyTimes()
	bc.EXPECT().Genesis().Return(g).AnyTimes()
	bc.EXPECT().ContextAtHeight(gomock.Any(), blkHeight).DoAndReturn(func(ctx context.Context, h uint64) (context.Context, error) {
		ctx = genesis.WithGenesisContext(ctx, g)
		return protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
			ChainID:      genesis.BunkerNetNativeChainID,
			EvmNetworkID: genesis.BunkerNetEVMChainID,
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return blkTime, nil },
		}), nil
	})
	sf.EXPECT().WorkingSetAtTransaction(gomock.Any(), blkHeight).Return(ws, nil)

	core := &coreService{
		bc:       bc,
		dao:      dao,
		indexer:  indexer,
		sf:       sf,
		registry: protocol.NewRegistry(),
	}
	_, rcpt, _, err := core.TraceTransaction(context.Background(), hex.EncodeToString(actHash[:]), &tracers.TraceConfig{})
	require.NoError(err)
	require.NotNil(rcpt)
	require.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status)
	require.Contains(rcpt.ExecutionRevertMsg(), "budget exceeded")
}

type simRolldposProto struct{}

func (simRolldposProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (simRolldposProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (simRolldposProto) CreateGenesisStates(context.Context, protocol.StateManager) error { return nil }
func (simRolldposProto) CreatePreStates(context.Context, protocol.StateManager) error     { return nil }
func (simRolldposProto) CreatePostStates(context.Context, protocol.StateManager) error    { return nil }
func (simRolldposProto) Name() string                                                     { return "rolldpos" }
func (simRolldposProto) Register(*protocol.Registry) error                                { return nil }
func (simRolldposProto) ForceRegister(*protocol.Registry) error                           { return nil }
func (simRolldposProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (simRolldposProto) GetEpochNum(h uint64) uint64 { return h/360 + 1 }

type simPollProto struct{ cands state.CandidateList }

func (simPollProto) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (simPollProto) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (simPollProto) CreateGenesisStates(context.Context, protocol.StateManager) error { return nil }
func (simPollProto) CreatePreStates(context.Context, protocol.StateManager) error     { return nil }
func (simPollProto) CreatePostStates(context.Context, protocol.StateManager) error    { return nil }
func (simPollProto) Name() string                                                     { return "poll" }
func (simPollProto) Register(*protocol.Registry) error                                { return nil }
func (simPollProto) ForceRegister(*protocol.Registry) error                           { return nil }
func (simPollProto) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p simPollProto) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}
func (p simPollProto) NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.cands, nil
}

func TestSimulateExecutionAttachesRegistryForDelegateSnapshot(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const tipHeight = uint64(4)
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = 2
	g.BunkerNetBlockHeight = 2
	tipTime := time.Unix(g.Timestamp, 0).Add(time.Duration(tipHeight) * time.Second)

	keys := make([]*ecdsa.PrivateKey, 24)
	cands := make(state.CandidateList, 24)
	var ds [24]bunkernet.DelegateKeyInfo
	for i := 0; i < 24; i++ {
		k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 50)}, 32))
		require.NoError(err)
		keys[i] = k
		opEVM := crypto.PubkeyToAddress(k.PublicKey)
		opIo, err := address.FromBytes(opEVM[:])
		require.NoError(err)
		cands[i] = &state.Candidate{Address: opIo.String(), Identity: opIo.String(), Votes: big.NewInt(100)}
		ds[i] = bunkernet.DelegateKeyInfo{OperatorAddr: opEVM, AuthAlgID: 0, AuthPubKey: make([]byte, 65)}
	}
	execHeight := tipHeight + 1
	epoch := execHeight/360 + 1
	setHash := bunkernet.DelegateSetHash(epoch, ds)

	// Simulate enactGovernedSchemeByQuorum via coreService.SimulateExecution!
	code := []byte{0x13, 0x05, 0x10, 0x00, 0x73, 0x00, 0x00, 0x00} // addi a0, zero, 1; ecall
	rec := bunkernet.SchemeRecord{
		SchemeId:         0x123,
		Kind:             bunkernet.Signature,
		Tier:             bunkernet.Tier2Anchor,
		CodeHash:         crypto.Keccak256Hash(code),
		PubKeyMinBytes:   32,
		PubKeyMaxBytes:   32,
		SigMaxBytes:      64,
		MaxVerifyGas:     5_000_000,
		TierUpdatedBlock: execHeight,
		MetadataURI:      "sha256:sim",
	}
	deadline := execHeight + 10
	dig := bunkernet.GovernedEnactDigest(uint64(genesis.BunkerNetEVMChainID), rec, execHeight, epoch, setHash, deadline)
	ethH := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), dig[:])
	sigs := make([][]byte, 17)
	for i := 0; i < 17; i++ {
		s, err := crypto.Sign(ethH, keys[i])
		require.NoError(err)
		s[64] += 27
		sigs[i] = append([]byte{byte(i)}, s...)
	}
	calldata, err := bunkernet.PackRegistryCall("enactGovernedSchemeByQuorum",
		rec.SchemeId, uint8(rec.Kind), uint8(rec.Tier), code,
		rec.PubKeyMinBytes, rec.PubKeyMaxBytes, rec.SigMaxBytes, rec.MaxVerifyGas,
		rec.TierUpdatedBlock, rec.MetadataURI, epoch, setHash, deadline, sigs)
	require.NoError(err)

	regIo, err := address.FromBytes(bunkernet.AddrCipherRegistry[:])
	require.NoError(err)
	callerAddr := identityset.Address(28)
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(1).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(5_000_000).
		SetAction(action.NewExecution(regIo.String(), big.NewInt(0), calldata)).
		Build()

	senderAcc := state.Account{Balance: unit.ConvertIotxToRau(1000)}
	senderBytes, err := senderAcc.Serialize()
	require.NoError(err)
	senderCfg, err := protocol.CreateStateConfig(protocol.LegacyKeyOption(hash.BytesToHash160(callerAddr.Bytes())))
	require.NoError(err)

	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().Height().Return(tipHeight, nil).AnyTimes()
	sm.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		cfg, cfgErr := protocol.CreateStateConfig(opts...)
		if cfgErr == nil && cfg != nil && string(cfg.Key) == string(senderCfg.Key) {
			if dsObj, ok := s.(state.Deserializer); ok {
				return tipHeight, dsObj.Deserialize(senderBytes)
			}
		}
		return tipHeight, state.ErrStateNotExist
	}).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().DelState(gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()
	ws := &budgetTraceStateManager{MockStateManager: sm}

	bc.EXPECT().Genesis().Return(g).AnyTimes()
	bc.EXPECT().TipHeight().Return(tipHeight).AnyTimes()
	bc.EXPECT().Context(gomock.Any()).DoAndReturn(func(ctx context.Context) (context.Context, error) {
		ctx = genesis.WithGenesisContext(ctx, g)
		return protocol.WithFeatureWithHeightCtx(protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
			ChainID:      genesis.BunkerNetNativeChainID,
			EvmNetworkID: genesis.BunkerNetEVMChainID,
			Tip:          protocol.TipInfo{Height: tipHeight, Timestamp: tipTime, BaseFee: big.NewInt(0)},
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return tipTime, nil },
		})), nil
	}).AnyTimes()
	sf.EXPECT().WorkingSet(gomock.Any()).Return(ws, nil).AnyTimes()

	coreNoReg := &coreService{bc: bc, sf: sf}
	_, rcptNoReg, err := coreNoReg.SimulateExecution(context.Background(), callerAddr, elp)
	require.NoError(err)
	require.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcptNoReg.Status)

	reg := protocol.NewRegistry()
	require.NoError(reg.Register("rolldpos", simRolldposProto{}))
	require.NoError(reg.Register("poll", simPollProto{cands: cands}))
	coreWithReg := &coreService{bc: bc, sf: sf, registry: reg}
	_, rcptWithReg, err := coreWithReg.SimulateExecution(context.Background(), callerAddr, elp)
	require.NoError(err)
	require.Equal(uint64(iotextypes.ReceiptStatus_Success), rcptWithReg.Status)
}
