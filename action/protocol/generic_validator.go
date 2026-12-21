// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package protocol

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/state"
)

type (
	// AccountState defines a function to return the account state of a given address
	AccountState func(context.Context, StateReader, address.Address) (*state.Account, error)
	// GenericValidator is the validator for generic action verification
	GenericValidator struct {
		accountState AccountState
		sr           StateReader
	}
)

var (
	// MinTipCap is the minimum tip cap
	MinTipCap = big.NewInt(1)
)

// NewGenericValidator constructs a new genericValidator
func NewGenericValidator(sr StateReader, accountState AccountState) *GenericValidator {
	return &GenericValidator{
		sr:           sr,
		accountState: accountState,
	}
}

// Validate validates a generic action
func (v *GenericValidator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	intrinsicGas, err := selp.IntrinsicGas()
	if err != nil {
		return err
	}
	if intrinsicGas > selp.Gas() {
		return action.ErrIntrinsicGas
	}
	// Verify action using action sender's public key
	if err := selp.VerifySignature(); err != nil {
		return err
	}
	caller := selp.SenderAddress()
	if caller == nil {
		return errors.New("failed to get address")
	}
	featureCtx := MustGetFeatureCtx(ctx)
	if !action.IsSystemAction(selp) && featureCtx.DisableBlobAndKZG && selp.HasBlob() {
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	if err = selp.Envelope.SanityCheck(); err != nil && !featureCtx.Tolerate(err) {
		return err
	}
	// Reject action if nonce is too low
	if action.IsSystemAction(selp) {
		if selp.Nonce() != 0 {
			return action.ErrSystemActionNonce
		}
	} else {
		var nonce uint64
		if featureCtx.FixGasAndNonceUpdate || selp.Nonce() != 0 {
			confirmedState, err := v.accountState(ctx, v.sr, caller)
			if err != nil {
				return errors.Wrapf(err, "invalid state of account %s", caller.String())
			}
			if featureCtx.UseZeroNonceForFreshAccount {
				nonce = confirmedState.PendingNonceConsideringFreshAccount()
			} else {
				nonce = confirmedState.PendingNonce()
			}
			if nonce > selp.Nonce() {
				return action.ErrNonceTooLow
			}
		}
		if selp.TxType() != action.LegacyTxType && selp.Encoding() == uint32(iotextypes.Encoding_IOTEX_PROTOBUF) {
			return errors.Wrap(action.ErrInvalidAct, "protobuf encoding only supports legacy tx")
		}
		if featureCtx.EnableDynamicFeeTx {
			if selp.GasTipCap().Cmp(MinTipCap) < 0 {
				return errors.Wrapf(action.ErrUnderpriced, "tip cap is too low: %s, min tip cap: %s", selp.GasTipCap().String(), MinTipCap.String())
			}
		}
		if selp.TxType() == action.FrameTxType {
			if !featureCtx.EnableHegotaPQ {
				return errors.Wrapf(action.ErrInvalidAct, "FrameTxType is not allowed before Hegota PQ upgrade")
			}
			if selp.Encoding() != uint32(iotextypes.Encoding_TX_CONTAINER) {
				return errors.Wrapf(action.ErrInvalidAct, "FrameTxType requires TX_CONTAINER encoding")
			}
			if selp.HasBlob() {
				return errors.Wrapf(action.ErrInvalidAct, "blob hashes are not allowed in FrameTxType")
			}
		}
		if selp.TxType() == action.SetCodeTxType {
			if featureCtx.PrePectraEVM {
				return errors.Wrapf(action.ErrInvalidAct, "SetCodeTxType is not allowed before Pectra EVM upgrade")
			}
			if selp.To() == nil {
				return errors.Wrapf(action.ErrSetCodeTxCreate, "sender %v", caller.String())
			}
			if len(selp.SetCodeAuthorizations()) == 0 {
				return errors.Wrapf(action.ErrEmptyAuthList, "sender %v", caller.String())
			}
		}
		if featureCtx.EnableBlobTransaction && len(selp.BlobHashes()) > 0 {
			// validate sidecar
			if !MustGetBlockCtx(ctx).SkipSidecarValidation || selp.BlobTxSidecar() != nil {
				if err := selp.ValidateSidecar(); err != nil {
					return errors.Wrap(err, "failed to validate blob sidecar")
				}
			}
		}
	}
	return nil
}

func (v *GenericValidator) ValidateWithState(ctx context.Context, selp *action.SealedEnvelope) error {
	if action.IsSystemAction(selp) {
		return nil
	}
	var (
		caller     = selp.SenderAddress()
		featureCtx = MustGetFeatureCtx(ctx)
	)
	if featureCtx.DisableBlobAndKZG && selp.HasBlob() {
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	if caller == nil {
		return errors.New("failed to get address")
	}
	if featureCtx.FixGasAndNonceUpdate || selp.Nonce() != 0 {
		confirmedState, err := v.accountState(ctx, v.sr, caller)
		if err != nil {
			return errors.Wrapf(err, "invalid state of account %s", caller.String())
		}
		var nonce uint64
		if featureCtx.UseZeroNonceForFreshAccount {
			nonce = confirmedState.PendingNonceConsideringFreshAccount()
		} else {
			nonce = confirmedState.PendingNonce()
		}
		if nonce > selp.Nonce() {
			return action.ErrNonceTooLow
		}
	}
	if featureCtx.EnableHegotaPQ && selp.TxType() != action.FrameTxType {
		acc, err := v.accountState(ctx, v.sr, caller)
		if err != nil {
			return errors.Wrapf(err, "invalid state of account %s", caller.String())
		}
		locked, err := v.accountHasNon7702Code(acc)
		if err != nil {
			return errors.Wrapf(err, "failed to inspect account code for %s", caller.String())
		}
		if locked {
			return errors.Wrapf(action.ErrInvalidSender, "account %s has non-7702 code; ECDSA transactions are retired", caller.String())
		}
	}
	if featureCtx.SufficentBalanceGuarantee {
		cost, err := selp.Cost()
		if err != nil {
			return errors.Wrap(err, "failed to get cost of action")
		}
		if featureCtx.EnableHegotaPQ && selp.TxType() == action.FrameTxType {
			if err := v.validateFrameTxPayerBalance(ctx, selp, caller, cost); err != nil {
				return err
			}
		} else {
			// check whether the account has enough balance
			acc, err := v.accountState(ctx, v.sr, caller)
			if err != nil {
				return errors.Wrapf(err, "invalid state of account %s", caller.String())
			}
			if acc.Balance.Cmp(cost) < 0 {
				return errors.Wrapf(state.ErrNotEnoughBalance, "sender %s balance %s, cost %s", caller.String(), acc.Balance, cost)
			}
		}
	}
	blkCtx := MustGetBlockCtx(ctx)
	if featureCtx.EnableDynamicFeeTx {
		// check transaction's max fee can cover base fee
		if baseFee := blkCtx.BaseFee; baseFee != nil && selp.GasFeeCap().Cmp(baseFee) < 0 {
			return errors.Errorf("transaction cannot cover base fee, max fee = %s, base fee = %s",
				selp.GasFeeCap().String(), baseFee.String())
		}
	}
	if featureCtx.EnableBlobTransaction && len(selp.BlobHashes()) > 0 {
		// blobFeeCap must be not less than the blob price
		blobfee := CalcBlobFee(blkCtx.ExcessBlobGas)
		if selp.BlobGasFeeCap().Cmp(blobfee) < 0 {
			return errors.Wrapf(action.ErrUnderpriced, "blob fee cap is too low: %s, base fee: %s", selp.BlobGasFeeCap().String(), blobfee.String())
		}
	}
	return nil
}

func (v *GenericValidator) accountHasNon7702Code(acc *state.Account) (bool, error) {
	if !acc.IsContract() {
		return false, nil
	}
	var code SerializableBytes
	if _, err := v.sr.State(&code, NamespaceOption(state.CodeKVNameSpace), KeyOption(acc.CodeHash[:])); err != nil {
		if errors.Is(err, state.ErrStateNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(code) != 0 && !types.IsEIP7702Delegation(code), nil
}

func (v *GenericValidator) validateFrameTxPayerBalance(ctx context.Context, selp *action.SealedEnvelope, caller address.Address, cost *big.Int) error {
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	sender := ethTx.FrameSender()
	frames := ethTx.Frames()
	seen := make(map[common.Address]struct{})
	var candidates []common.Address
	for i := range frames {
		if frames[i].Flags&types.ApprovePayment == 0 {
			continue
		}
		target := frames[i].ResolvedTarget(sender)
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			candidates = append(candidates, target)
		}
	}
	if len(candidates) == 0 {
		return errors.Wrap(action.ErrInvalidAct, "frame tx has no frame permitted to approve payment")
	}
	for _, payer := range candidates {
		payerAddr, err := address.FromBytes(payer.Bytes())
		if err != nil {
			continue
		}
		acc, err := v.accountState(ctx, v.sr, payerAddr)
		if err != nil {
			return errors.Wrapf(err, "invalid state of frame payer %s", payerAddr.String())
		}
		if acc.Balance.Cmp(cost) >= 0 {
			return nil
		}
	}
	return errors.Wrapf(state.ErrNotEnoughBalance, "no frame payer for sender %s covers maxFee %s", caller.String(), cost)
}
