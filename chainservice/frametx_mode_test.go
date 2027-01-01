// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"encoding/binary"
	"math"
	"math/big"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func newFrameNodeWithMode(t *testing.T, mode string) *frameNode {
	t.Helper()
	r := require.New(t)
	dir := t.TempDir()
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Consensus.Scheme = config.NOOPScheme
	cfg.Chain.ID = 1
	cfg.Chain.EVMNetworkID = 4689
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
	cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
	cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
	cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
	cfg.ActPool.Store = nil
	cfg.ActPool.FrameTxAdmissionMode = mode

	g := genesis.TestDefault()
	g.PacificBlockHeight, g.AleutianBlockHeight, g.BeringBlockHeight, g.CookBlockHeight = 0, 0, 0, 0
	g.DardanellesBlockHeight, g.DaytonaBlockHeight, g.EasterBlockHeight, g.FairbankBlockHeight = 0, 0, 0, 0
	g.FbkMigrationBlockHeight, g.GreenlandBlockHeight, g.HawaiiBlockHeight, g.IcelandBlockHeight = 0, 0, 0, 0
	g.JutlandBlockHeight, g.KamchatkaBlockHeight, g.LordHoweBlockHeight, g.MidwayBlockHeight = 0, 0, 0, 0
	g.NewfoundlandBlockHeight, g.OkhotskBlockHeight, g.PalauBlockHeight, g.QuebecBlockHeight = 0, 0, 0, 0
	g.RedseaBlockHeight, g.SumatraBlockHeight, g.TsunamiBlockHeight, g.UpernavikBlockHeight = 0, 0, 0, 0
	g.VanuatuBlockHeight, g.WakeBlockHeight, g.XinguBlockHeight, g.XinguBetaBlockHeight = 1, 1, 1, 1
	g.YapBlockHeight, g.YapBetaBlockHeight = 1, 1
	g.ZanzibarBlockHeight, g.ZanzibarBetaBlockHeight, g.ZanzibarGammaBlockHeight = math.MaxUint64, math.MaxUint64, math.MaxUint64
	g.AtlanticBlockHeight = 2
	g.InitBalanceMap[identityset.Address(28).String()] = "100000000000000000000000"
	cfg.Genesis = g

	cs, err := NewBuilder(cfg).Build()
	r.NoError(err)
	r.NoError(cs.Start(context.Background()))
	t.Cleanup(func() { _ = cs.Stop(context.Background()) })
	n := &frameNode{t: t, r: r, cs: cs}
	n.mintAt(time.Unix(g.Timestamp, 0).Add(10 * time.Second))
	return n
}

func (n *frameNode) deployContract(initCode []byte, value *big.Int) common.Address {
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(n.fNonce).
		SetGasLimit(10_000_000).
		SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetChainID(1).
		SetAction(action.NewExecution(action.EmptyAddress, value, initCode)).
		Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(28))
	n.r.NoError(err)
	n.r.NoError(n.cs.ActionPool().Add(context.Background(), selp))
	n.fNonce++
	blk := n.mintAfter(2500 * time.Millisecond)
	h, err := selp.Hash()
	n.r.NoError(err)
	for _, rc := range blk.Receipts {
		if rc.ActionHash == h {
			n.r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
			n.r.NotEmpty(rc.ContractAddress)
			a, cerr := address.FromString(rc.ContractAddress)
			n.r.NoError(cerr)
			return common.BytesToAddress(a.Bytes())
		}
	}
	n.t.Fatalf("contract deployment receipt not found")
	return common.Address{}
}

func (n *frameNode) callContract(target common.Address, data []byte, value *big.Int) []byte {
	targetIo, err := address.FromBytes(target.Bytes())
	n.r.NoError(err)
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(n.fNonce).
		SetGasLimit(10_000_000).
		SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetChainID(1).
		SetAction(action.NewExecution(targetIo.String(), value, data)).
		Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(28))
	n.r.NoError(err)
	n.r.NoError(n.cs.ActionPool().Add(context.Background(), selp))
	n.fNonce++
	blk := n.mintAfter(2500 * time.Millisecond)
	h, err := selp.Hash()
	n.r.NoError(err)
	for _, rc := range blk.Receipts {
		if rc.ActionHash == h {
			n.r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
			return rc.Output
		}
	}
	n.t.Fatalf("contract call receipt not found")
	return nil
}

func csPQKeyHash(algID uint16, pk []byte) common.Hash {
	pkHash := crypto.Keccak256Hash(pk)
	buf := make([]byte, 34)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], pkHash.Bytes())
	return crypto.Keccak256Hash(buf)
}

func csPQBundleHash(algID uint16, pk []byte) common.Hash {
	h1 := crypto.Keccak256Hash(pk)
	h2 := crypto.Keccak256Hash(nil)
	buf := make([]byte, 68)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], h1.Bytes())
	binary.BigEndian.PutUint16(buf[34:36], 0)
	copy(buf[36:68], h2.Bytes())
	return crypto.Keccak256Hash(buf)
}

func csPQInitDigest(chainID uint64, account common.Address, bHash common.Hash, deadline uint64) common.Hash {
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

func csPQProofData(algID uint16, pk, sig []byte) []byte {
	key := csPQKeyHash(algID, pk)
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

type countingRelayValidator struct {
	calls atomic.Int32
}

func (c *countingRelayValidator) Validate(context.Context, *action.SealedEnvelope) error {
	c.calls.Add(1)
	return nil
}

func (c *countingRelayValidator) ValidateForRelay(context.Context, *action.SealedEnvelope) (uint64, address.Address, *big.Int, error) {
	c.calls.Add(1)
	return 10_000, identityset.Address(1), big.NewInt(1), nil
}

func TestChainServiceFrameTxAdmissionModes(t *testing.T) {
	t.Run("builder rejects invalid FrameTxAdmissionMode", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		cfg := deepcopy.Copy(config.Default).(config.Config)
		cfg.Consensus.Scheme = config.NOOPScheme
		cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
		cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
		cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
		cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
		cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
		cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
		cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
		cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
		cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
		cfg.ActPool.Store = nil
		cfg.ActPool.FrameTxAdmissionMode = "unknown"
		_, err := NewBuilder(cfg).Build()
		r.Error(err)
		r.Contains(err.Error(), "invalid frameTxAdmissionMode")
	})

	t.Run("off mode short-circuits ValidateFrameTxBroadcastAt before evaluator", func(t *testing.T) {
		r := require.New(t)
		n := newFrameNodeWithMode(t, actpool.FrameTxAdmissionModeOff)
		custom := n.deploySenders(1)[0]
		n.mintAfter(2500 * time.Millisecond)

		counter := &countingRelayValidator{}
		origAdmission := n.cs.frameTxAdmission
		n.cs.frameTxAdmission = counter
		defer func() { n.cs.frameTxAdmission = origAdmission }()

		tx := sponsoredFrameTx(t, custom, custom, n.nonce(custom), uint256.NewInt(1_000_000_000_000_000))
		version, err := n.cs.FrameTxBroadcastState()
		r.NoError(err)

		gas, err := n.cs.ValidateFrameTxBroadcastAt(tx, version)
		r.ErrorIs(err, action.ErrFrameTxAdmissionDisabled)
		r.NotErrorIs(err, ErrFrameTxNotAcceptedByPool)
		r.Zero(gas)
		r.Zero(counter.calls.Load())

		r.ErrorIs(n.cs.ActionPool().Add(context.Background(), tx), action.ErrFrameTxAdmissionDisabled)
	})

	t.Run("official mode accepts official IoTeXPQAccount and rejects custom or sponsored without pool-refusal wrapping", func(t *testing.T) {
		r := require.New(t)
		n := newFrameNodeWithMode(t, actpool.FrameTxAdmissionModeOfficial)
		// Mint past Atlantic activation height (2).
		n.mintAfter(2500 * time.Millisecond)

		// Deploy custom VERIFY contracts.
		customSelf := n.deploySenders(1)[0]
		customPayer := n.deployApprovers(1, types.ApprovePayment, big.NewInt(1e18))[0]

		// Deploy official PQProofVerifierAdapter, EIP8141FrameOps, IoTeXPQAccount singleton,
		// and IoTeXPQAccountFactory, then deploy a funded native IoTeXPQAccount via deploySingle.
		adapterAddr := n.deployContract(pq.MustDecodeHex(pq.PQProofVerifierAdapterBin), big.NewInt(0))
		frameOpsAddr := n.deployContract(pq.MustDecodeHex(pq.EIP8141FrameOpsBin), big.NewInt(0))
		accountABI := pq.IoTeXPQAccountABI()
		singletonCtorArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, struct {
			AlgID  uint16 `abi:"algID"`
			PubKey []byte `abi:"pubKey"`
		}{}, struct {
			AlgID  uint16 `abi:"algID"`
			PubKey []byte `abi:"pubKey"`
		}{}, false, uint64(0), []byte{}, []byte{})
		r.NoError(err)
		singletonAddr := n.deployContract(append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), singletonCtorArgs...), big.NewInt(0))
		factoryABI := pq.IoTeXPQAccountFactoryABI()
		factoryArgs, err := factoryABI.Pack("", adapterAddr, frameOpsAddr)
		r.NoError(err)
		factoryAddr := n.deployContract(append(pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin), factoryArgs...), big.NewInt(0))

		mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
		r.NoError(err)
		userSalt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000077")
		factoryInitArgs, err := pq.IoTeXPQAccountABI().Pack("", adapterAddr, frameOpsAddr, struct {
			AlgID  uint16 `abi:"algID"`
			PubKey []byte `abi:"pubKey"`
		}{}, struct {
			AlgID  uint16 `abi:"algID"`
			PubKey []byte `abi:"pubKey"`
		}{}, false, uint64(0), []byte{}, []byte{})
		r.NoError(err)
		initCodeHash := crypto.Keccak256Hash(append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), factoryInitArgs...))
		pkHash := crypto.Keccak256Hash(mlPK)
		saltBuf := make([]byte, 0, len("IoTeX-PQ-Factory-Single-v1")+2+32+32)
		saltBuf = append(saltBuf, []byte("IoTeX-PQ-Factory-Single-v1")...)
		saltBuf = binary.BigEndian.AppendUint16(saltBuf, pqcrypto.AlgMLDSA65)
		saltBuf = append(saltBuf, pkHash.Bytes()...)
		saltBuf = append(saltBuf, userSalt.Bytes()...)
		singleSalt := crypto.Keccak256Hash(saltBuf)
		pqAccountAddr := crypto.CreateAddress2(factoryAddr, singleSalt, initCodeHash.Bytes())

		deadline := n.cs.Blockchain().TipHeight() + 100
		popDigest := csPQInitDigest(4689, pqAccountAddr, csPQBundleHash(pqcrypto.AlgMLDSA65, mlPK), deadline)
		popSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, popDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		deploySingleCD, err := factoryABI.Pack("deploySingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, popSig, userSalt)
		r.NoError(err)
		depOut := n.callContract(factoryAddr, deploySingleCD, big.NewInt(0))
		depVals, err := factoryABI.Unpack("deploySingle", depOut)
		r.NoError(err)
		r.Equal(pqAccountAddr, depVals[0].(common.Address))

		// Fund pqAccountAddr with 10 IOTX via EVM call (IoTeXPQAccount has receive()).
		n.callContract(pqAccountAddr, nil, new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))

		// Build a valid self-paid ML-DSA-65 FrameTx from the official IoTeXPQAccount.
		validateCall, err := pq.IoTeXPQAccountABI().Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
		r.NoError(err)
		mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
		r.NoError(err)
		bob := common.HexToAddress("0x000000000000000000000000000000000000b0b5")
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   n.nonce(pqAccountAddr),
			Sender:  pqAccountAddr,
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
					Data:      csPQProofData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize)),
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
					Target:    &bob,
					GasLimits: types.Limits{Execution: 50_000},
					Value:     uint256.NewInt(1234),
				},
			},
		}
		sig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, ftx.SigHash().Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
		r.NoError(err)
		ftx.Frames[0].Data = csPQProofData(pqcrypto.AlgMLDSA65, mlPK, sig)
		officialSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
		r.NoError(err)

		version, err := n.cs.FrameTxBroadcastState()
		r.NoError(err)

		// Official self-paid FrameTx passes broadcast validation, actpool Add, and mines!
		gas, err := n.cs.ValidateFrameTxBroadcastAt(officialSelp, version)
		r.NoError(err)
		r.Positive(gas)
		r.NoError(n.cs.ActionPool().Add(context.Background(), officialSelp))
		blk := n.mintAfter(2500 * time.Millisecond)
		officialHash, err := officialSelp.Hash()
		r.NoError(err)
		var mined bool
		for _, rc := range blk.Receipts {
			if rc.ActionHash == officialHash {
				r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
				mined = true
			}
		}
		r.True(mined, "official IoTeXPQAccount FrameTx must mine in official mode")

		// Custom VERIFY contract FrameTx is rejected with ErrFrameTxPolicyRejected (zero EVM gas, NOT ErrFrameTxNotAcceptedByPool).
		version, err = n.cs.FrameTxBroadcastState()
		r.NoError(err)
		customSelfTx, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   n.nonce(customSelf),
			Sender:  customSelf,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
			},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeSender, Target: &bob, GasLimits: types.Limits{Execution: 21_000}, Value: new(uint256.Int)},
			},
		}))
		r.NoError(err)
		gas, err = n.cs.ValidateFrameTxBroadcastAt(customSelfTx, version)
		r.ErrorIs(err, action.ErrFrameTxPolicyRejected)
		r.NotErrorIs(err, ErrFrameTxNotAcceptedByPool)
		r.Zero(gas)
		r.ErrorIs(n.cs.ActionPool().Add(context.Background(), customSelfTx), action.ErrFrameTxPolicyRejected)

		// HandleAction must not enqueue policy-rejected FrameTxs into the async retry queue.
		r.NoError(n.cs.HandleAction(context.Background(), customSelfTx.Proto()))
		n.cs.frameRetryMu.Lock()
		r.Empty(n.cs.frameRetryQueue, "policy-rejected FrameTx must not enter HandleAction retry queue")
		n.cs.frameRetryMu.Unlock()

		// Third-party paymaster FrameTx is rejected statically with ErrFrameTxPolicyRejected.
		sponsoredTx := sponsoredFrameTx(t, pqAccountAddr, customPayer, n.nonce(pqAccountAddr), uint256.NewInt(1_000_000_000_000_000_000))
		gas, err = n.cs.ValidateFrameTxBroadcastAt(sponsoredTx, version)
		r.ErrorIs(err, action.ErrFrameTxPolicyRejected)
		r.NotErrorIs(err, ErrFrameTxNotAcceptedByPool)
		r.Zero(gas)
		r.ErrorIs(n.cs.ActionPool().Add(context.Background(), sponsoredTx), action.ErrFrameTxPolicyRejected)

		// Codeless EOA SET_DELEGATE via gossip broadcast validation, actpool, and mining:
		// standalone and non-atomic SET_DELEGATE are rejected with ErrFrameTxPolicyRejected,
		// while atomic SET_DELEGATE + initializeSingle succeeds and mines.
		eoaKey, err := crypto.GenerateKey()
		r.NoError(err)
		eoaEth := crypto.PubkeyToAddress(eoaKey.PublicKey)
		n.callContract(eoaEth, nil, new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))
		version, err = n.cs.FrameTxBroadcastState()
		r.NoError(err)

		eoaDeadline := n.cs.Blockchain().TipHeight() + 100
		eoaDigest := csPQInitDigest(4689, eoaEth, csPQBundleHash(pqcrypto.AlgMLDSA65, mlPK), eoaDeadline)
		eoaPoP, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, eoaDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		eoaInitCD, err := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, eoaDeadline, eoaPoP)
		r.NoError(err)
		setDelData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), singletonAddr.Bytes()...)

		signEOAUpgrade := func(bodyFrames ...types.Frame) *action.SealedEnvelope {
			secpV := params.Secp256k1VerifierAddress
			frames := []types.Frame{
				{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			}
			frames = append(frames, bodyFrames...)
			uTx := &types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   n.nonce(eoaEth),
				Sender:  eoaEth,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(5_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000),
				},
				Frames: frames,
			}
			copy(uTx.Frames[0].Data[:32], types.AddressClaimKey(eoaEth).Bytes())
			sigBytes, serr := crypto.Sign(uTx.SigHash().Bytes(), eoaKey)
			r.NoError(serr)
			uTx.Frames[0].Data[64] = sigBytes[64]
			copy(uTx.Frames[0].Data[65:129], sigBytes[:64])
			selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(uTx))
			r.NoError(serr)
			return selp
		}

		for name, badEOATx := range map[string]*action.SealedEnvelope{
			"standalone_set_delegate": signEOAUpgrade(
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			),
			"non_atomic_set_delegate_init": signEOAUpgrade(
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: eoaInitCD},
			),
			"atomic_set_delegate_non_init_selector": signEOAUpgrade(
				types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: append([]byte{0xde, 0xad, 0xbe, 0xef}, make([]byte, 128)...)},
			),
		} {
			gas, err = n.cs.ValidateFrameTxBroadcastAt(badEOATx, version)
			r.ErrorIs(err, action.ErrFrameTxPolicyRejected, name)
			r.NotErrorIs(err, ErrFrameTxNotAcceptedByPool, name)
			r.Zero(gas, name)
			r.ErrorIs(n.cs.ActionPool().Add(context.Background(), badEOATx), action.ErrFrameTxPolicyRejected, name)
		}

		atomicEOATx := signEOAUpgrade(
			types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: eoaInitCD},
		)
		gas, err = n.cs.ValidateFrameTxBroadcastAt(atomicEOATx, version)
		r.NoError(err)
		r.Positive(gas)
		r.NoError(n.cs.ActionPool().Add(context.Background(), atomicEOATx))
		upgradeBlk := n.mintAfter(2500 * time.Millisecond)
		upgradeHash, err := atomicEOATx.Hash()
		r.NoError(err)
		var upgradeMined bool
		for _, rc := range upgradeBlk.Receipts {
			if rc.ActionHash == upgradeHash {
				r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
				upgradeMined = true
			}
		}
		r.True(upgradeMined, "atomic codeless-EOA SET_DELEGATE + initializeSingle must mine in official mode")
	})
}
