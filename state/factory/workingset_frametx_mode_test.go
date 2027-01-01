// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func newModeStateDB(t *testing.T, cfg Config, mode evm.FrameTxAdmissionMode) Factory {
	t.Helper()
	r := require.New(t)
	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(execution.NewProtocol(
		func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		rewarding.DepositGas,
		func(uint64) (time.Time, error) { return time.Time{}, nil },
		nil,
	).Register(registry))
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))
	f, err := NewStateDB(
		cfg,
		db.NewMemKVStore(),
		RegistryStateDBOption(registry),
		FrameTxAdmissionModeStateDBOption(mode),
	)
	r.NoError(err)
	startCtx := protocol.WithFeatureCtx(protocol.WithFeatureWithHeightCtx(protocol.WithBlockchainCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), cfg.Genesis),
		protocol.BlockCtx{},
	), protocol.BlockchainCtx{ChainID: 1})))
	r.NoError(f.Start(startCtx))
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		r.NoError(f.Stop(startCtx))
	})
	return f
}

func factPQKeyHash(algID uint16, pk []byte) common.Hash {
	pkHash := crypto.Keccak256Hash(pk)
	buf := make([]byte, 34)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], pkHash.Bytes())
	return crypto.Keccak256Hash(buf)
}

func factPQBundleHash(algID uint16, pk []byte) common.Hash {
	h1 := crypto.Keccak256Hash(pk)
	h2 := crypto.Keccak256Hash(nil)
	buf := make([]byte, 68)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], h1.Bytes())
	binary.BigEndian.PutUint16(buf[34:36], 0)
	copy(buf[36:68], h2.Bytes())
	return crypto.Keccak256Hash(buf)
}

func factPQInitDigest(chainID uint64, account common.Address, bHash common.Hash, deadline uint64) common.Hash {
	buf := make([]byte, 0, len("IoTeX-PQ-Init-v1")+8+20+32+1+8+8)
	buf = append(buf, []byte("IoTeX-PQ-Init-v1")...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, bHash.Bytes()...)
	buf = append(buf, 0)
	buf = binary.BigEndian.AppendUint64(buf, 0)
	buf = binary.BigEndian.AppendUint64(buf, deadline)
	return crypto.Keccak256Hash(buf)
}

func factPQProofData(algID uint16, pk, sig []byte) []byte {
	key := factPQKeyHash(algID, pk)
	out := make([]byte, 0, 72+len(pk)+len(sig))
	out = append(out, key.Bytes()...)
	out = append(out, make([]byte, 32)...)
	out = binary.BigEndian.AppendUint16(out, algID)
	out = binary.BigEndian.AppendUint16(out, uint16(len(pk)))
	out = append(out, pk...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(sig)))
	out = append(out, sig...)
	return out
}

func TestFrameTxAdmissionModeStateDBOptionValidation(t *testing.T) {
	cfg := Config{
		Chain:   blockchain.DefaultConfig,
		Genesis: genesis.TestDefault(),
	}
	_, err := NewStateDB(cfg, db.NewMemKVStore(), FrameTxAdmissionModeStateDBOption("invalid-mode"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid frameTxAdmissionMode")
}

// TestMintFrameTxAdmissionModes verifies local block production across "off",
// "official", and "all" modes (including already-pooled items, pre-mint code
// changes, bundles, and consensus ValidateBlock independence).
func TestMintFrameTxAdmissionModes(t *testing.T) {
	r := require.New(t)

	cfg := Config{
		Chain:   blockchain.DefaultConfig,
		Genesis: genesis.TestDefault(),
	}
	cfg.Chain.EVMNetworkID = 4689
	cfg.Genesis.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)

	// Prepare canonical PQ contracts + custom contracts.
	adapterAddr := common.HexToAddress(pq.PQProofVerifierAdapterAddr)
	frameOpsAddr := common.HexToAddress(pq.EIP8141FrameOpsAddr)
	singletonAddr := common.HexToAddress(pq.IoTeXPQAccountSingletonAddr)
	canonicalSingletonCode := pq.IoTeXPQAccountRuntimeCodeWithImmutables(
		singletonAddr,
		common.HexToAddress(pq.CanonicalCreate2Deployer),
		adapterAddr,
		frameOpsAddr,
	)

	approveCode := func(scope uint64) []byte {
		return []byte{byte(vm.PUSH1), byte(scope), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	}
	deleg7702Eth := common.HexToAddress("0x0000000000000000000000000000000000007702")
	deleg7851Eth := common.HexToAddress("0x0000000000000000000000000000000000007851")
	directEth := common.HexToAddress("0x000000000000000000000000000000000000d101")
	mutatingEth := common.HexToAddress("0x000000000000000000000000000000000000c0de")
	customSelfEth := common.HexToAddress("0x000000000000000000000000000000000000c501")
	customExecEth := common.HexToAddress("0x000000000000000000000000000000000000c502")
	customPayerEth := common.HexToAddress("0x000000000000000000000000000000000000c503")
	bobEth := common.HexToAddress("0x000000000000000000000000000000000000b0b8")
	transferSenderIo := identityset.Address(28)
	transferSenderEth := common.BytesToAddress(transferSenderIo.Bytes())
	eoaAtomicKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaAtomicEth := crypto.PubkeyToAddress(eoaAtomicKey.PublicKey)
	eoaStandaloneKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaStandaloneEth := crypto.PubkeyToAddress(eoaStandaloneKey.PublicKey)
	eoaNonAtomicKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaNonAtomicEth := crypto.PubkeyToAddress(eoaNonAtomicKey.PublicKey)
	eoaBadSelKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaBadSelEth := crypto.PubkeyToAddress(eoaBadSelKey.PublicKey)

	directCode := pq.IoTeXPQAccountRuntimeCodeWithImmutables(
		directEth,
		common.HexToAddress(pq.IoTeXPQAccountFactoryAddr),
		adapterAddr,
		frameOpsAddr,
	)

	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	accountABI := pq.IoTeXPQAccountABI()
	validateCall, err := accountABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	r.NoError(err)
	validateExecCall, err := accountABI.Pack("validateFrame", uint8(types.ApproveExecution))
	r.NoError(err)

	// Precompute deterministic initialization calldata once so every StateDB
	// seeded via initSeedBlock arrives at bit-for-bit identical block-1 state.
	type seedSpec struct {
		addr common.Address
		code []byte
		bal  *big.Int
	}
	bal100 := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	seedList := []seedSpec{
		{addr: adapterAddr, code: pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin)},
		{addr: frameOpsAddr, code: pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin)},
		{addr: singletonAddr, code: canonicalSingletonCode},
		{addr: deleg7702Eth, code: types.AddressToDelegation(singletonAddr), bal: bal100},
		{addr: deleg7851Eth, code: types.AddressToEIP7851Delegation(singletonAddr), bal: bal100},
		{addr: directEth, code: directCode, bal: bal100},
		{addr: mutatingEth, code: types.AddressToDelegation(singletonAddr), bal: bal100},
		{addr: customSelfEth, code: approveCode(types.ApproveExecutionAndPayment), bal: bal100},
		{addr: customExecEth, code: approveCode(types.ApproveExecution), bal: bal100},
		{addr: customPayerEth, code: approveCode(types.ApprovePayment), bal: bal100},
		{addr: transferSenderEth, bal: bal100},
		{addr: eoaAtomicEth, bal: bal100},
		{addr: eoaStandaloneEth, bal: bal100},
		{addr: eoaNonAtomicEth, bal: bal100},
		{addr: eoaBadSelEth, bal: bal100},
	}
	initAccounts := []common.Address{deleg7702Eth, deleg7851Eth, directEth, mutatingEth}
	initCalldata := make([][]byte, len(initAccounts))
	for i, acctEth := range initAccounts {
		deadline := uint64(500)
		initDigest := factPQInitDigest(4689, acctEth, factPQBundleHash(pqcrypto.AlgMLDSA65, mlPK), deadline)
		popSig, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(serr)
		cd, serr := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, popSig)
		r.NoError(serr)
		initCalldata[i] = cd
	}

	// Build a shared genesis-plus-block-1 helper that seeds identical initial state
	// across independent StateDB instances (proposer & consensus validators).
	initSeedBlock := func(t *testing.T, sf Factory) (protocol.TipInfo, *block.Block) {
		sdb := sf.(*stateDB)
		ts1 := time.Unix(cfg.Genesis.Timestamp+5, 0)
		ctx1 := protocol.WithRegistry(
			protocol.WithFeatureWithHeightCtx(
				protocol.WithFeatureCtx(
					protocol.WithBlockCtx(
						protocol.WithBlockchainCtx(
							genesis.WithGenesisContext(context.Background(), cfg.Genesis),
							protocol.BlockchainCtx{
								ChainID:      1,
								EvmNetworkID: 4689,
								GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
								GetBlockTime: func(uint64) (time.Time, error) { return ts1, nil },
							},
						),
						protocol.BlockCtx{
							BlockHeight:    1,
							BlockTimeStamp: ts1,
							Producer:       identityset.Address(27),
							GasLimit:       cfg.Genesis.BlockGasLimitByHeight(1),
							BaseFee:        big.NewInt(action.InitialBaseFee),
						},
					),
				),
			),
			sdb.registry,
		)
		ctx1 = protocol.WithActionCtx(ctx1, protocol.ActionCtx{
			Caller:     identityset.Address(27),
			ActionHash: hash.Hash256{0x01},
		})
		ctx1 = evm.WithHelperCtx(ctx1, evm.HelperContext{
			GetBlockHash:   func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime:   func(uint64) (time.Time, error) { return ts1, nil },
			DepositGasFunc: rewarding.DepositGas,
		})

		ws, err := sdb.newWorkingSet(ctx1, 1)
		r.NoError(err)
		for _, p := range sdb.registry.All() {
			if pp, ok := p.(protocol.PreStatesCreator); ok {
				r.NoError(pp.CreatePreStates(ctx1, ws))
			}
		}

		for _, spec := range seedList {
			ioAddr, cerr := address.FromBytes(spec.addr.Bytes())
			r.NoError(cerr)
			acc, cerr := accountutil.LoadOrCreateAccount(ws, ioAddr)
			r.NoError(cerr)
			if spec.bal != nil && spec.bal.Sign() > 0 {
				r.NoError(acc.AddBalance(spec.bal))
			}
			r.NoError(accountutil.StoreAccount(ws, ioAddr, acc))
			if len(spec.code) > 0 {
				r.NoError(evm.DeploySystemContracts(ctx1, ws, []address.Address{ioAddr}, [][]byte{spec.code}))
			}
		}

		// Initialize PQ keys on deleg7702Eth, deleg7851Eth, directEth, and mutatingEth
		// via self-call to initializeSingle so validateFrame accepts real ML-DSA-65 proofs.
		for i, acctEth := range initAccounts {
			acctIo, serr := address.FromBytes(acctEth.Bytes())
			r.NoError(serr)
			acc, serr := accountutil.LoadAccount(ws, acctIo)
			r.NoError(serr)
			elp := (&action.EnvelopeBuilder{}).
				SetNonce(acc.PendingNonceConsideringFreshAccount()).
				SetGasPrice(big.NewInt(action.InitialBaseFee)).
				SetGasLimit(5_000_000).
				SetAction(action.NewExecution(acctIo.String(), big.NewInt(0), initCalldata[i])).
				Build()
			callCtx := protocol.WithActionCtx(ctx1, protocol.ActionCtx{
				Caller:     acctIo,
				ActionHash: hash.Hash256b(acctEth.Bytes()),
			})
			_, rec, serr := evm.ExecuteContract(callCtx, ws, elp)
			r.NoError(serr)
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
		}

		sysActs, err := ws.generateSignedSystemActions(ctx1, func(elp action.Envelope) (*action.SealedEnvelope, error) {
			return action.Sign(elp, identityset.PrivateKey(27))
		})
		r.NoError(err)
		var receipts []*action.Receipt
		for _, selp := range sysActs {
			actCtx, aerr := withActionCtx(ctx1, selp)
			r.NoError(aerr)
			rec, rerr := ws.runAction(actCtx, selp, true)
			r.NoError(rerr)
			receipts = append(receipts, rec)
		}
		updateReceiptIndex(receipts)
		ws.receipts = receipts
		r.NoError(ws.finalize(ctx1))
		digest, err := ws.digest()
		r.NoError(err)
		blk1, err := block.NewBuilder(block.NewRunnableActionsBuilder().AddActions(sysActs...).Build()).
			SetHeight(1).
			SetTimestamp(ts1).
			SetDeltaStateDigest(digest).
			SetReceipts(receipts).
			SetReceiptRoot(calculateReceiptRoot(receipts)).
			SetLogsBloom(calculateLogsBloom(ctx1, receipts)).
			SetGasUsed(calculateGasUsed(receipts)).
			SetBaseFee(big.NewInt(action.InitialBaseFee)).
			SignAndBuild(identityset.PrivateKey(27))
		r.NoError(err)
		r.NoError(ws.Commit(ctx1, sdb.cfg.Chain.HistoryBlockRetention))
		sdb.protocolViews = ws.views
		sdb.currentChainHeight = 1
		ws.Close()

		tip := protocol.TipInfo{
			Height:    1,
			Hash:      blk1.HashBlock(),
			Timestamp: blk1.Timestamp(),
			GasUsed:   blk1.GasUsed(),
			BaseFee:   blk1.BaseFee(),
		}
		return tip, &blk1
	}

	nextBlockCtx := func(sf Factory, tip protocol.TipInfo) context.Context {
		nextHeight := tip.Height + 1
		ts := time.Unix(cfg.Genesis.Timestamp+int64(nextHeight)*5, 0)
		baseFee := protocol.CalcBaseFee(cfg.Genesis.Blockchain, &tip)
		return protocol.WithRegistry(
			protocol.WithFeatureWithHeightCtx(
				protocol.WithFeatureCtx(
					protocol.WithBlockCtx(
						protocol.WithBlockchainCtx(
							genesis.WithGenesisContext(context.Background(), cfg.Genesis),
							protocol.BlockchainCtx{
								ChainID:      1,
								EvmNetworkID: 4689,
								Tip:          tip,
								GetBlockHash: func(uint64) (hash.Hash256, error) { return tip.Hash, nil },
								GetBlockTime: func(uint64) (time.Time, error) { return ts, nil },
							},
						),
						protocol.BlockCtx{
							BlockHeight:    nextHeight,
							BlockTimeStamp: ts,
							Producer:       identityset.Address(27),
							GasLimit:       cfg.Genesis.BlockGasLimitByHeight(nextHeight),
							BaseFee:        baseFee,
						},
					),
				),
			),
			sf.(*stateDB).registry,
		)
	}

	acctNonce := func(sf Factory, ethAddr common.Address) uint64 {
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		r.NoError(err)
		acc, err := accountutil.AccountState(genesis.WithGenesisContext(context.Background(), cfg.Genesis), sf, ioAddr)
		r.NoError(err)
		return acc.PendingNonceConsideringFreshAccount()
	}

	makeOfficialPQTx := func(sender common.Address, nonce uint64) *action.SealedEnvelope {
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  sender,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
			},
			Frames: []types.Frame{
				{
					Mode:      types.ModeProof,
					Target:    &adapterAddr,
					GasLimits: types.Limits{Execution: 300_000},
					Value:     new(uint256.Int),
					Data:      factPQProofData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize)),
				},
				{
					Mode:      types.ModeVerify,
					Flags:     types.ApproveExecutionAndPayment,
					GasLimits: types.Limits{Execution: 100_000},
					Value:     new(uint256.Int),
					Data:      validateCall,
				},
				{
					Mode:      types.ModeSender,
					Target:    &bobEth,
					GasLimits: types.Limits{Execution: 50_000},
					Value:     uint256.NewInt(777),
				},
			},
		}
		sig, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, ftx.SigHash().Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
		r.NoError(serr)
		ftx.Frames[0].Data = factPQProofData(pqcrypto.AlgMLDSA65, mlPK, sig)
		selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
		r.NoError(serr)
		return selp
	}

	makeOfficialSenderSponsoredTx := func(sender, payer common.Address, nonce uint64) *action.SealedEnvelope {
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  sender,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
			},
			Frames: []types.Frame{
				{
					Mode:      types.ModeProof,
					Target:    &adapterAddr,
					GasLimits: types.Limits{Execution: 300_000},
					Value:     new(uint256.Int),
					Data:      factPQProofData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize)),
				},
				{
					Mode:      types.ModeVerify,
					Flags:     types.ApproveExecution,
					GasLimits: types.Limits{Execution: 100_000},
					Value:     new(uint256.Int),
					Data:      validateExecCall,
				},
				{
					Mode:      types.ModeVerify,
					Target:    &payer,
					Flags:     types.ApprovePayment,
					GasLimits: types.Limits{Execution: 50_000},
					Value:     new(uint256.Int),
				},
				{
					Mode:      types.ModeSender,
					Target:    &bobEth,
					GasLimits: types.Limits{Execution: 21_000},
					Value:     uint256.NewInt(1),
				},
			},
		}
		sig, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, ftx.SigHash().Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
		r.NoError(serr)
		ftx.Frames[0].Data = factPQProofData(pqcrypto.AlgMLDSA65, mlPK, sig)
		selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
		r.NoError(serr)
		return selp
	}

	makeCustomTx := func(sender common.Address, nonce uint64, payer *common.Address) *action.SealedEnvelope {
		frames := []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 21_000}, Value: uint256.NewInt(1)},
		}
		if payer != nil {
			frames = []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeVerify, Target: payer, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 21_000}, Value: uint256.NewInt(1)},
			}
		}
		selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  sender,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
			},
			Frames: frames,
		}))
		r.NoError(serr)
		return selp
	}

	makeEOAUpgradeTx := func(key *ecdsa.PrivateKey, nonce uint64, bodyFrames ...types.Frame) *action.SealedEnvelope {
		sender := crypto.PubkeyToAddress(key.PublicKey)
		secpV := params.Secp256k1VerifierAddress
		frames := []types.Frame{
			{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		}
		frames = append(frames, bodyFrames...)
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  sender,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(5_000_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
			},
			Frames: frames,
		}
		copy(ftx.Frames[0].Data[:32], types.AddressClaimKey(sender).Bytes())
		sigBytes, serr := crypto.Sign(ftx.SigHash().Bytes(), key)
		r.NoError(serr)
		ftx.Frames[0].Data[64] = sigBytes[64]
		copy(ftx.Frames[0].Data[65:129], sigBytes[:64])
		selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
		r.NoError(serr)
		return selp
	}

	makeEOAInitCalldata := func(acct common.Address) []byte {
		deadline := uint64(500)
		digest := factPQInitDigest(4689, acct, factPQBundleHash(pqcrypto.AlgMLDSA65, mlPK), deadline)
		pop, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, digest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(serr)
		cd, serr := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, pop)
		r.NoError(serr)
		return cd
	}

	receiptSet := func(blk *block.Block) map[hash.Hash256]*action.Receipt {
		m := make(map[hash.Hash256]*action.Receipt, len(blk.Receipts))
		for _, rc := range blk.Receipts {
			m[rc.ActionHash] = rc
		}
		return m
	}

	t.Run("off mode skips pre-seeded FrameTxs and bundles at Mint while consensus Validate still accepts FrameTx blocks", func(t *testing.T) {
		r := require.New(t)
		offSF := newModeStateDB(t, cfg, evm.FrameTxAdmissionModeOff)
		allSF := newModeStateDB(t, cfg, evm.FrameTxAdmissionModeAll)
		offTip, _ := initSeedBlock(t, offSF)
		allTip, _ := initSeedBlock(t, allSF)

		// Pre-seed a pool (in "all" mode) containing an official FrameTx, a custom FrameTx,
		// a bundle with a FrameTx, and an ordinary transfer.
		apCfg := actpool.DefaultConfig
		apCfg.MinGasPriceStr = "0"
		apCfg.EnableBundlePool = true
		ap, err := actpool.NewActPool(
			cfg.Genesis,
			offSF,
			apCfg,
			actpool.WithBundlePool(actpool.NewBundlePool(cfg.Genesis)),
			actpool.WithPrivateValidator(passThroughFrameEvaluator{}),
		)
		r.NoError(err)
		defer func() { _ = ap.Stop(context.Background()) }()

		officialTx := makeOfficialPQTx(deleg7851Eth, acctNonce(offSF, deleg7851Eth))
		customTx := makeCustomTx(customSelfEth, acctNonce(offSF, customSelfEth), nil)
		tsfElp := (&action.EnvelopeBuilder{}).
			SetNonce(acctNonce(offSF, transferSenderEth)).
			SetGasLimit(20_000).
			SetGasPrice(big.NewInt(1_000_000_000_000)).
			SetChainID(1).
			SetAction(action.NewTransfer(big.NewInt(100), identityset.Address(2).String(), nil)).
			Build()
		tsf, err := action.Sign(tsfElp, identityset.PrivateKey(28))
		r.NoError(err)

		r.NoError(ap.Add(context.Background(), officialTx))
		r.NoError(ap.Add(context.Background(), customTx))
		r.NoError(ap.Add(context.Background(), tsf))

		// Belt-and-suspenders: even if a bundle carrying a FrameTx reaches
		// workingSet directly, bundleFrameTxPolicyRejected skips it in off mode.
		bundleTx := makeOfficialPQTx(deleg7702Eth, acctNonce(offSF, deleg7702Eth))
		bundle := action.NewBundle()
		r.NoError(bundle.Add(bundleTx))
		bundle.SetTargetBlockHeight(offTip.Height + 1)
		wsCheckOff, err := offSF.(*stateDB).newWorkingSet(nextBlockCtx(offSF, offTip), offTip.Height+1)
		r.NoError(err)
		r.True(wsCheckOff.bundleFrameTxPolicyRejected(nextBlockCtx(offSF, offTip), bundle))
		wsCheckOff.Close()

		ctxOff := nextBlockCtx(offSF, offTip)
		blkOff, err := offSF.Mint(ctxOff, ap, identityset.PrivateKey(27))
		r.NoError(err)
		r.NoError(offSF.Validate(ctxOff, blkOff))

		recs := receiptSet(blkOff)
		hOfficial, _ := officialTx.Hash()
		hCustom, _ := customTx.Hash()
		hTsf, _ := tsf.Hash()
		r.NotContains(recs, hOfficial, "off mode must skip pre-seeded official FrameTx")
		r.NotContains(recs, hCustom, "off mode must skip pre-seeded custom FrameTx")
		r.Contains(recs, hTsf, "off mode must still mine ordinary transfers")

		// Now mint a block containing custom + sponsored FrameTxs with an "all"-mode proposer,
		// and confirm the "off"-mode StateDB STILL accepts it in consensus Validate!
		apAll, err := actpool.NewActPool(cfg.Genesis, allSF, apCfg, actpool.WithPrivateValidator(passThroughFrameEvaluator{}))
		r.NoError(err)
		defer func() { _ = apAll.Stop(context.Background()) }()
		sponsoredTx := makeCustomTx(customExecEth, acctNonce(allSF, customExecEth), &customPayerEth)
		r.NoError(apAll.Add(context.Background(), customTx))
		r.NoError(apAll.Add(context.Background(), sponsoredTx))

		ctxAll := nextBlockCtx(allSF, allTip)
		blkAll, err := allSF.Mint(ctxAll, apAll, identityset.PrivateKey(27))
		r.NoError(err)
		allRecs := receiptSet(blkAll)
		hSponsored, _ := sponsoredTx.Hash()
		r.Contains(allRecs, hCustom)
		r.Contains(allRecs, hSponsored)

		// Consensus Validate on off-mode StateDB MUST accept blkAll untouched!
		r.NoError(offSF.Validate(ctxOff, blkAll), "consensus Validate must accept FrameTx blocks in off mode")
	})

	t.Run("official mode mines official accounts, skips pre-seeded custom/sponsored/mutated accounts, and consensus Validate stays untouched", func(t *testing.T) {
		r := require.New(t)
		officialSF := newModeStateDB(t, cfg, evm.FrameTxAdmissionModeOfficial)
		allSF := newModeStateDB(t, cfg, evm.FrameTxAdmissionModeAll)
		officialTip, _ := initSeedBlock(t, officialSF)
		allTip, _ := initSeedBlock(t, allSF)

		// Pre-seed an "all"-mode pool with a mix of:
		//  - EIP-7702 delegated official IoTeXPQAccount (ACCEPTED -> mines)
		//  - EIP-7851 locked official IoTeXPQAccount (ACCEPTED -> mines)
		//  - direct-deployed official IoTeXPQAccount (ACCEPTED -> mines)
		//  - already-pooled official IoTeXPQAccount whose code will be cleared before Mint (SKIPPED!)
		//  - pre-seeded custom VERIFY contract FrameTx (SKIPPED!)
		//  - pre-seeded third-party paymaster FrameTxs (both official-sender & custom-sender) (SKIPPED!)
		//  - bundle with custom VERIFY FrameTx (SKIPPED!)
		apCfg := actpool.DefaultConfig
		apCfg.MinGasPriceStr = "0"
		apCfg.EnableBundlePool = true
		ap, err := actpool.NewActPool(
			cfg.Genesis,
			officialSF,
			apCfg,
			actpool.WithBundlePool(actpool.NewBundlePool(cfg.Genesis)),
			actpool.WithPrivateValidator(passThroughFrameEvaluator{}),
		)
		r.NoError(err)
		defer func() { _ = ap.Stop(context.Background()) }()

		tx7702 := makeOfficialPQTx(deleg7702Eth, acctNonce(officialSF, deleg7702Eth))
		tx7851 := makeOfficialPQTx(deleg7851Eth, acctNonce(officialSF, deleg7851Eth))
		txDirect := makeOfficialPQTx(directEth, acctNonce(officialSF, directEth))
		txMutated := makeOfficialPQTx(mutatingEth, acctNonce(officialSF, mutatingEth))
		txCustom := makeCustomTx(customSelfEth, acctNonce(officialSF, customSelfEth), nil)
		txOfficialSenderSponsored := makeOfficialSenderSponsoredTx(deleg7702Eth, customPayerEth, acctNonce(officialSF, deleg7702Eth)+1)
		txCustomSponsored := makeCustomTx(customExecEth, acctNonce(officialSF, customExecEth), &customPayerEth)

		setDelData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), singletonAddr.Bytes()...)
		txEOAAtomicUpgrade := makeEOAUpgradeTx(eoaAtomicKey, acctNonce(officialSF, eoaAtomicEth),
			types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: makeEOAInitCalldata(eoaAtomicEth)},
		)
		txEOAStandaloneUpgrade := makeEOAUpgradeTx(eoaStandaloneKey, acctNonce(officialSF, eoaStandaloneEth),
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
		)
		txEOANonAtomicUpgrade := makeEOAUpgradeTx(eoaNonAtomicKey, acctNonce(officialSF, eoaNonAtomicEth),
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: makeEOAInitCalldata(eoaNonAtomicEth)},
		)
		txEOABadSelUpgrade := makeEOAUpgradeTx(eoaBadSelKey, acctNonce(officialSF, eoaBadSelEth),
			types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: append([]byte{0xde, 0xad, 0xbe, 0xef}, make([]byte, 128)...)},
		)

		for _, selp := range []*action.SealedEnvelope{
			tx7702, tx7851, txDirect, txMutated, txCustom, txOfficialSenderSponsored, txCustomSponsored,
			txEOAAtomicUpgrade, txEOAStandaloneUpgrade, txEOANonAtomicUpgrade, txEOABadSelUpgrade,
		} {
			r.NoError(ap.Add(context.Background(), selp))
		}

		// Mutate `mutatingEth`'s code AFTER it was already pooled (simulating a
		// code change/clearing between admission and local block production).
		{
			sdb := officialSF.(*stateDB)
			wsMut, werr := sdb.newWorkingSet(nextBlockCtx(officialSF, officialTip), officialTip.Height)
			r.NoError(werr)
			mutIo, merr := address.FromBytes(mutatingEth.Bytes())
			r.NoError(merr)
			acc, merr := accountutil.LoadAccount(wsMut, mutIo)
			r.NoError(merr)
			acc.CodeHash = nil
			r.NoError(accountutil.StoreAccount(wsMut, mutIo, acc))
			r.NoError(wsMut.Commit(nextBlockCtx(officialSF, officialTip), sdb.cfg.Chain.HistoryBlockRetention))
			wsMut.Close()
		}

		// Belt-and-suspenders: bundleFrameTxPolicyRejected rejects bundles carrying
		// non-official FrameTxs and permits bundles carrying official self-paid FrameTxs.
		customBundleTx := makeCustomTx(customSelfEth, acctNonce(officialSF, customSelfEth), nil)
		customBundle := action.NewBundle()
		r.NoError(customBundle.Add(customBundleTx))
		officialBundle := action.NewBundle()
		r.NoError(officialBundle.Add(tx7851))
		standaloneBundle := action.NewBundle()
		r.NoError(standaloneBundle.Add(txEOAStandaloneUpgrade))
		wsCheckOff, err := officialSF.(*stateDB).newWorkingSet(nextBlockCtx(officialSF, officialTip), officialTip.Height+1)
		r.NoError(err)
		r.True(wsCheckOff.bundleFrameTxPolicyRejected(nextBlockCtx(officialSF, officialTip), customBundle))
		r.True(wsCheckOff.bundleFrameTxPolicyRejected(nextBlockCtx(officialSF, officialTip), standaloneBundle))
		r.False(wsCheckOff.bundleFrameTxPolicyRejected(nextBlockCtx(officialSF, officialTip), officialBundle))
		wsCheckOff.Close()

		ctxOfficial := nextBlockCtx(officialSF, officialTip)
		blkOfficial, err := officialSF.Mint(ctxOfficial, ap, identityset.PrivateKey(27))
		r.NoError(err)
		r.NoError(officialSF.Validate(ctxOfficial, blkOfficial))

		recs := receiptSet(blkOfficial)
		h7702, _ := tx7702.Hash()
		h7851, _ := tx7851.Hash()
		hDirect, _ := txDirect.Hash()
		hMutated, _ := txMutated.Hash()
		hCustom, _ := txCustom.Hash()
		hOffSponsored, _ := txOfficialSenderSponsored.Hash()
		hCustomSponsored, _ := txCustomSponsored.Hash()
		hEOAAtomic, _ := txEOAAtomicUpgrade.Hash()
		hEOAStandalone, _ := txEOAStandaloneUpgrade.Hash()
		hEOANonAtomic, _ := txEOANonAtomicUpgrade.Hash()
		hEOABadSel, _ := txEOABadSelUpgrade.Hash()

		for name, h := range map[string]hash.Hash256{
			"eip7702":            h7702,
			"eip7851":            h7851,
			"direct":             hDirect,
			"eoa_atomic_upgrade": hEOAAtomic,
		} {
			rc, ok := recs[h]
			r.True(ok, "official %s FrameTx must be mined in official mode", name)
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status, name)
		}
		r.NotContains(recs, hMutated, "already-pooled FrameTx whose sender code was cleared before Mint must be skipped")
		r.NotContains(recs, hCustom, "pre-seeded custom VERIFY FrameTx must be skipped")
		r.NotContains(recs, hOffSponsored, "third-party paymaster FrameTx with official sender must be skipped")
		r.NotContains(recs, hCustomSponsored, "third-party paymaster FrameTx with custom sender must be skipped")
		r.NotContains(recs, hEOAStandalone, "standalone SET_DELEGATE without initialization must be skipped at local Mint")
		r.NotContains(recs, hEOANonAtomic, "non-atomic SET_DELEGATE + initializeSingle must be skipped at local Mint")
		r.NotContains(recs, hEOABadSel, "atomic SET_DELEGATE + non-init selector must be skipped at local Mint")

		// Consensus Validate on a fresh official-mode StateDB MUST still accept a block
		// containing custom & sponsored FrameTxs produced by an "all"-mode proposer!
		officialValidatorSF := newModeStateDB(t, cfg, evm.FrameTxAdmissionModeOfficial)
		valTip, _ := initSeedBlock(t, officialValidatorSF)
		apAll, err := actpool.NewActPool(cfg.Genesis, allSF, apCfg, actpool.WithPrivateValidator(passThroughFrameEvaluator{}))
		r.NoError(err)
		defer func() { _ = apAll.Stop(context.Background()) }()
		r.NoError(apAll.Add(context.Background(), txCustom))
		r.NoError(apAll.Add(context.Background(), txCustomSponsored))

		ctxAll := nextBlockCtx(allSF, allTip)
		blkAll, err := allSF.Mint(ctxAll, apAll, identityset.PrivateKey(27))
		r.NoError(err)
		r.Contains(receiptSet(blkAll), hCustom)
		r.Contains(receiptSet(blkAll), hCustomSponsored)

		ctxVal := nextBlockCtx(officialValidatorSF, valTip)
		r.NoError(officialValidatorSF.Validate(ctxVal, blkAll), "consensus Validate must accept custom & sponsored FrameTxs in official mode")
	})
}
