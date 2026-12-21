// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

const (
	// _maxFrameTxAdmissionVerifyGas caps the total PROOF + VERIFY execution gas
	// allowed for mempool admission checks (enough for 2-of-2 SLH-DSA + ML-DSA
	// plus paymaster verification while preventing admission CPU DoS).
	_maxFrameTxAdmissionVerifyGas = uint64(5_000_000)

	// _frameTxAdmissionTimeout bounds wall-clock admission verification time.
	_frameTxAdmissionTimeout = 250 * time.Millisecond
)

// WorkingSetProvider supplies an isolated read-only working set for mempool
// FrameTx admission verification. factory.Factory satisfies this interface.
type WorkingSetProvider interface {
	WorkingSet(context.Context) (protocol.StateManagerWithCloser, error)
}

type frameTxAdmissionValidator struct {
	wsProvider   WorkingSetProvider
	evmNetworkID uint32
}

// NewFrameTxAdmissionValidator returns an admission-only validator that runs
// bounded EIP-8141 PROOF/VERIFY authorization on an isolated read-only working
// set before admitting a FrameTx into actpool. This prevents unauthenticated
// FrameTx envelopes from entering queues or replacing legitimate pending txs.
//
// Must be registered as a private validator (actpool.WithPrivateValidator),
// never via AddActionEnvelopeValidators.
func NewFrameTxAdmissionValidator(wsProvider WorkingSetProvider, evmNetworkID uint32) action.SealedEnvelopeValidator {
	return &frameTxAdmissionValidator{
		wsProvider:   wsProvider,
		evmNetworkID: evmNetworkID,
	}
}

func (v *frameTxAdmissionValidator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	if selp.TxType() != action.FrameTxType {
		return nil
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.EnableHegotaPQ {
		return errors.Wrap(action.ErrInvalidAct, "EIP-8141 frame transaction is not active")
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return errors.Wrap(action.ErrInvalidAct, "envelope does not contain a frame transaction")
	}
	if err := ethTx.FrameTxValidateStatic(); err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	if len(ftx.BlobVersionedHashes) > 0 {
		return errors.Wrap(action.ErrInvalidAct, "blob hashes are not allowed in frame transactions")
	}
	var verifyGas uint64
	for i := range ftx.Frames {
		switch ftx.Frames[i].Mode {
		case types.ModeProof, types.ModeVerify:
			if verifyGas+ftx.Frames[i].GasLimits.Execution < verifyGas {
				return errors.Wrap(action.ErrInvalidAct, "frame verification gas overflow")
			}
			verifyGas += ftx.Frames[i].GasLimits.Execution
		}
	}
	if verifyGas > _maxFrameTxAdmissionVerifyGas {
		return errors.Wrapf(action.ErrInvalidAct, "frame tx PROOF+VERIFY gas %d exceeds admission cap %d", verifyGas, _maxFrameTxAdmissionVerifyGas)
	}

	g := genesis.MustExtractGenesisContext(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if blkCtx.Producer == nil {
		blkCtx.Producer, _ = address.FromString(address.ZeroAddress)
	}
	if blkCtx.BlockTimeStamp.IsZero() {
		blkCtx.BlockTimeStamp = time.Unix(int64(blkCtx.BlockHeight*3+1_700_000_000), 0)
	}
	if blkCtx.GasLimit == 0 {
		blkCtx.GasLimit = g.BlockGasLimitByHeight(blkCtx.BlockHeight)
	}

	selpHash, err := selp.Hash()
	if err != nil {
		return err
	}
	evalCtx := protocol.WithBlockCtx(ctx, blkCtx)
	evalCtx = protocol.WithBlockchainCtx(evalCtx, protocol.BlockchainCtx{
		EvmNetworkID: v.evmNetworkID,
	})
	evalCtx = protocol.WithActionCtx(evalCtx, protocol.ActionCtx{
		Caller:     selp.SenderAddress(),
		ActionHash: selpHash,
		GasPrice:   selp.GasPrice(),
		Nonce:      selp.Nonce(),
		ReadOnly:   true,
	})
	evalCtx = WithHelperCtx(evalCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) {
			return hash.ZeroHash256, nil
		},
	})
	evalCtx = protocol.WithFeatureCtx(evalCtx)

	ws, err := v.wsProvider.WorkingSet(evalCtx)
	if err != nil {
		return errors.Wrap(err, "failed to open read-only working set for frame tx admission")
	}
	defer ws.Close()

	stateDB, err := prepareSimulateStateDB(evalCtx, ws)
	if err != nil {
		return errors.Wrap(err, "failed to prepare simulation stateDB for frame tx admission")
	}
	// Allow queued consecutive nonces above the confirmed account nonce to pass
	// authorization verification against their exact SigHash(nonce) without
	// mutating confirmed state.
	if confirmedNonce := stateDB.GetNonce(ftx.Sender); ftx.Nonce > confirmedNonce {
		stateDB.SetNonce(ftx.Sender, ftx.Nonce, tracing.NonceChangeUnspecified)
	}

	ps, err := newParams(evalCtx, selp.Envelope)
	if err != nil {
		return errors.Wrap(err, "failed to build EVM params for frame tx admission")
	}
	if ps.context.BaseFee == nil {
		ps.context.BaseFee = big.NewInt(0)
	}
	evmInst := vm.NewEVM(ps.context, stateDB, ps.chainConfig, ps.evmConfig)
	evmInst.SetTxContext(ps.txCtx)
	setPrecompiles(evmInst, ps.featureCtx)

	timer := time.AfterFunc(_frameTxAdmissionTimeout, evmInst.Cancel)
	defer timer.Stop()

	rules := ps.chainConfig.Rules(ps.context.BlockNumber, ps.genesis.IsSumatra(ps.blkCtx.BlockHeight), ps.context.Time)
	res, err := vm.ExecuteFrameTx(evmInst, ftx, activePrecompiles(rules, ps.featureCtx), vm.FrameExecConfig{
		SkipCoinbaseFeeCredit: true,
	})
	if err != nil {
		return errors.Wrapf(action.ErrInvalidAct, "frame tx admission verification failed: %v", err)
	}
	if stateDB.Error() != nil {
		return errors.Wrapf(action.ErrInvalidAct, "frame tx admission state error: %v", stateDB.Error())
	}
	if res.Payer == (common.Address{}) {
		return errors.Wrap(action.ErrInvalidAct, "frame tx admission produced empty payer")
	}
	return nil
}
