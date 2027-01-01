// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"context"
	"math/big"
	"sync/atomic"
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
)

var (
	_ TxContainer = (*txContainer)(nil)
	_ Envelope    = (*txContainer)(nil)
)

// MaxFrameDataSize is the standard per-frame data cap (48 KiB) for Type 0x06
// frame transactions (IIP-64 §8.2).
const MaxFrameDataSize = 48 * 1024

func validateFrameDataLimits(frames []types.Frame) error {
	for i := range frames {
		if len(frames[i].Data) > MaxFrameDataSize {
			return errors.Wrapf(ErrOversizedData, "frame %d data size %d exceeds %d", i, len(frames[i].Data), MaxFrameDataSize)
		}
	}
	return nil
}

type txContainer struct {
	chainID uint32
	raw     []byte
	tx      *types.Transaction
}

func (etx *txContainer) hash() hash.Hash256 {
	h := etx.tx.Hash()
	return hash.BytesToHash256(h[:])
}

func (etx *txContainer) typeToEncoding() (iotextypes.Encoding, error) {
	switch etx.tx.Type() {
	case types.LegacyTxType:
		if !etx.tx.Protected() {
			// tx has pre-EIP155 signature
			return iotextypes.Encoding_ETHEREUM_UNPROTECTED, nil
		}
	case types.AccessListTxType, types.DynamicFeeTxType, types.BlobTxType, types.SetCodeTxType, types.FrameTxType:
	default:
		return 0, ErrNotSupported
	}
	return iotextypes.Encoding_ETHEREUM_EIP155, nil
}

func (etx *txContainer) TxType() uint32 {
	txType, _ := convertEthTxType(etx.tx.Type())
	return uint32(txType)
}

func (etx *txContainer) ChainID() uint32 {
	return etx.chainID
}

func (etx *txContainer) Nonce() uint64 {
	return etx.tx.Nonce()
}

func (etx *txContainer) Gas() uint64 {
	return etx.tx.Gas()
}

func (etx *txContainer) GasPrice() *big.Int {
	return etx.tx.GasPrice()
}

func (etx *txContainer) EffectiveGasPrice(baseFee *big.Int) *big.Int {
	tip := etx.tx.GasFeeCap()
	if baseFee == nil {
		return tip
	}
	tip.Sub(tip, baseFee)
	if tipCap := etx.tx.GasTipCap(); tip.Cmp(tipCap) > 0 {
		tip.Set(tipCap)
	}
	return tip.Add(tip, baseFee)
}

func (etx *txContainer) AccessList() types.AccessList {
	return etx.tx.AccessList()
}

func (etx *txContainer) GasTipCap() *big.Int {
	return etx.tx.GasTipCap()
}

func (etx *txContainer) GasFeeCap() *big.Int {
	return etx.tx.GasFeeCap()
}

func (etx *txContainer) BlobGas() uint64 {
	return etx.tx.BlobGas()
}

func (etx *txContainer) BlobGasFeeCap() *big.Int {
	return etx.tx.BlobGasFeeCap()
}

func (etx *txContainer) BlobHashes() []common.Hash {
	return etx.tx.BlobHashes()
}

func (etx *txContainer) BlobTxSidecar() *types.BlobTxSidecar {
	return etx.tx.BlobTxSidecar()
}

func (etx *txContainer) SetCodeAuthorizations() []types.SetCodeAuthorization {
	return etx.tx.SetCodeAuthorizations()
}

func (etx *txContainer) Value() *big.Int {
	return etx.tx.Value()
}

func (etx *txContainer) To() *common.Address {
	return etx.tx.To()
}

func (etx *txContainer) Data() []byte {
	return etx.tx.Data()
}

func (etx *txContainer) Destination() (string, bool) {
	if to := etx.tx.To(); to != nil {
		addr, _ := address.FromBytes(to[:])
		return addr.String(), true
	}
	return "", false
}

func (etx *txContainer) Size() uint32 {
	panic("should not call txContainer's Size()")
}

func (etx *txContainer) Action() Action { return etx }

func (etx *txContainer) ToEthTx() (*types.Transaction, error) {
	return etx.tx, nil
}

func (etx *txContainer) ProtoForHash() *iotextypes.ActionCore {
	panic("should not call txContainer's ProtoForHash()")
}

func (etx *txContainer) Proto() *iotextypes.ActionCore {
	return &iotextypes.ActionCore{
		ChainID: etx.chainID,
		Action: &iotextypes.ActionCore_TxContainer{
			TxContainer: &iotextypes.TxContainer{
				Raw: etx.raw,
			},
		},
	}
}

func (etx *txContainer) LoadProto(pbAct *iotextypes.ActionCore) error {
	if pbAct == nil || pbAct.GetTxContainer() == nil {
		return ErrNilProto
	}
	if etx == nil {
		return ErrNilAction
	}
	var (
		raw = pbAct.GetTxContainer().GetRaw()
		tx  = types.Transaction{}
	)
	if len(raw) == 0 {
		return ErrNilProto
	}
	// Reject oversized Type 0x06 FrameTx before RLP decoding / allocation.
	if raw[0] == types.FrameTxType && len(raw) > MaxFrameTxRawSize {
		return errors.Wrapf(ErrOversizedData, "frame tx size %d exceeds %d", len(raw), MaxFrameTxRawSize)
	}
	if err := tx.UnmarshalBinary(raw); err != nil {
		return err
	}
	if tx.Type() == types.FrameTxType {
		if len(raw) > MaxFrameTxRawSize {
			return errors.Wrapf(ErrOversizedData, "frame tx size %d exceeds %d", len(raw), MaxFrameTxRawSize)
		}
		if err := verifyCanonicalFrameTxRaw(raw, &tx); err != nil {
			return err
		}
		if err := tx.FrameTxValidateStatic(); err != nil {
			return errors.Wrap(ErrInvalidAct, err.Error())
		}
		if len(tx.BlobHashes()) > 0 {
			return errors.Wrap(ErrInvalidAct, "blob hashes are not allowed in frame tx")
		}
		if err := validateFrameDataLimits(tx.Frames()); err != nil {
			return err
		}
		etx.chainID = pbAct.GetChainID()
		etx.raw = make([]byte, len(raw))
		copy(etx.raw, raw)
		etx.tx = &tx
		return nil
	}
	if _, r, s := tx.RawSignatureValues(); r == nil || s == nil || r.BitLen() > 256 || s.BitLen() > 256 {
		return errors.Wrap(ErrInvalidAct, "invalid signature R/S length")
	}
	for _, auth := range tx.SetCodeAuthorizations() {
		if auth.ChainID.BitLen() > 32 {
			return errors.Wrap(ErrInvalidAct, "authorization chain ID exceeds 32 bits")
		}
	}
	if err := checkNativeRoundTrip(pbAct.GetChainID(), &tx); err != nil {
		return err
	}
	etx.chainID = pbAct.GetChainID()
	etx.raw = make([]byte, len(raw))
	copy(etx.raw, raw)
	etx.tx = &tx
	return nil
}

func verifyCanonicalFrameTxRaw(raw []byte, tx *types.Transaction) error {
	canonicalRaw, err := tx.MarshalBinary()
	if err != nil || !bytes.Equal(raw, canonicalRaw) {
		return errors.Wrap(ErrInvalidAct, "non-canonical frame tx raw encoding")
	}
	return nil
}

// checkNativeRoundTrip refuses a tx to the staking or rewarding protocol that
// does not re-encode to itself once converted to the native action
func checkNativeRoundTrip(chainID uint32, tx *types.Transaction) (err error) {
	// this runs on peer input before relay, so a decoder panic must not escape
	defer func() {
		if r := recover(); r != nil {
			err = errors.Wrapf(ErrInvalidAct, "failed to build native action: %v", r)
		}
	}()
	elp, err := StakingRewardingTxToEnvelope(chainID, tx)
	if err != nil {
		return errors.Wrapf(ErrInvalidAct, "failed to build native action: %v", err)
	}
	if elp == nil {
		return nil
	}
	// both txs are hashed with the same signer, so the tx's own chain ID will do
	var signer types.Signer = types.HomesteadSigner{}
	if tx.Protected() {
		signer = types.LatestSignerForChainID(tx.ChainId())
	}
	_, err = verifyRebuiltTx(elp, tx, signer)
	return err
}

// verifyRebuiltTx checks that elp re-encodes to the signed tx and returns the rebuilt tx.
func verifyRebuiltTx(elp Envelope, signed *types.Transaction, signer types.Signer) (*types.Transaction, error) {
	rebuilt, err := elp.ToEthTx()
	if err != nil {
		return nil, err
	}
	if signer.Hash(rebuilt) != signer.Hash(signed) {
		return nil, errors.Wrap(ErrInvalidAct, "unfolded action does not match the signed transaction")
	}
	return rebuilt, nil
}

func (etx *txContainer) Unfold(selp *SealedEnvelope, ctx context.Context, checker func(context.Context, *common.Address) (bool, bool, bool, error)) error {
	if etx.tx.Type() == types.FrameTxType {
		return nil
	}
	if etx.chainID != selp.ChainID() {
		return errors.Wrapf(ErrInvalidAct, "Unfold() expect chainID = %d, got chainID = %d", etx.chainID, selp.ChainID())
	}
	if selp.Encoding() != uint32(iotextypes.Encoding_TX_CONTAINER) {
		return errors.Wrapf(ErrInvalidAct, "Unfold() expect encoding = %d, got encoding = %d", iotextypes.Encoding_TX_CONTAINER, selp.Encoding())
	}
	_, sig, pubkey, err := ExtractTypeSigPubkey(etx.tx)
	if err != nil {
		return errors.Wrap(err, "Unfold() failed to extract sig and pubkey")
	}
	if !bytes.Equal(sig, selp.signature) {
		return errors.Wrapf(ErrInvalidAct, "Unfold() expect sig = %x, got sig = %x", sig, selp.signature)
	}
	if !bytes.Equal(pubkey.Hash(), selp.srcPubkey.Hash()) {
		return errors.Wrapf(ErrInvalidAct, "Unfold() expect sender = %x, got sender = %x", pubkey.Hash(), selp.srcPubkey.Hash())
	}
	var (
		elp        Envelope
		elpBuilder = (&EnvelopeBuilder{}).SetChainID(selp.ChainID())
	)
	isContract, isStaking, isRewarding, err := checker(ctx, etx.tx.To())
	if err != nil {
		return err
	}
	if isStaking {
		elp, err = elpBuilder.BuildStakingAction(etx.tx)
	} else if isRewarding {
		elp, err = elpBuilder.BuildRewardingAction(etx.tx)
	} else if isContract || len(etx.SetCodeAuthorizations()) > 0 {
		// consider SetCodeTx as contract execution
		elp, err = elpBuilder.BuildExecution(etx.tx)
	} else {
		elp, err = elpBuilder.BuildTransfer(etx.tx)
	}
	if err != nil {
		return err
	}
	encoding, err := etx.typeToEncoding()
	if err != nil {
		return err
	}
	// validators recover the sender from the eth tx rebuilt from the unfolded action
	signer, err := NewEthSigner(encoding, selp.evmNetworkID)
	if err != nil {
		return err
	}
	rebuilt, err := verifyRebuiltTx(elp, etx.tx, signer)
	if err != nil {
		return err
	}
	var precomputedHash *hash.Hash256
	if signedHash, err := rlpSignedHash(rebuilt, signer, selp.signature); err == nil && signedHash != hash.ZeroHash256 {
		h := signedHash
		precomputedHash = &h
	}
	selp.Envelope = elp
	selp.encoding = encoding
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&selp.hash)), unsafe.Pointer(precomputedHash))
	return nil
}

func (etx *txContainer) Cost() (*big.Int, error) {
	if etx.tx.Type() == types.FrameTxType {
		if mf := etx.tx.FrameMaxFee(); mf != nil {
			return mf.ToBig(), nil
		}
		return big.NewInt(0), nil
	}
	maxExecFee := big.NewInt(0).Mul(etx.tx.GasPrice(), big.NewInt(0).SetUint64(etx.tx.Gas()))
	cost := maxExecFee.Add(etx.tx.Value(), maxExecFee)
	// account for blob fee, as envelope.Cost does
	if etx.tx.Type() == types.BlobTxType {
		cost.Add(cost, new(big.Int).Mul(etx.tx.BlobGasFeeCap(), new(big.Int).SetUint64(etx.tx.BlobGas())))
	}
	return cost, nil
}

func (etx *txContainer) IntrinsicGas() (uint64, error) {
	if etx.tx.Type() == types.FrameTxType {
		return types.FrameTxIntrinsicGas(etx.tx.Frames(), etx.tx.FrameSender())
	}
	gas, err := CalculateIntrinsicGas(ExecutionBaseIntrinsicGas, ExecutionDataGas, uint64(len(etx.tx.Data())))
	if err != nil {
		return gas, err
	}
	if acl := etx.tx.AccessList(); len(acl) > 0 {
		gas += uint64(len(acl)) * TxAccessListAddressGas
		gas += uint64(acl.StorageKeys()) * TxAccessListStorageKeyGas
	}
	if auths := etx.tx.SetCodeAuthorizations(); len(auths) > 0 {
		gas += uint64(len(auths)) * CallNewAccountGas
	}
	return gas, nil
}

func (etx *txContainer) SetNonce(n uint64) {
	panic("should not call txContainer's SetNonce()")
}

func (etx *txContainer) SetGas(gas uint64) {
	panic("should not call txContainer's SetGas()")
}

func (etx *txContainer) SetChainID(chainID uint32) {
	panic("should not call txContainer's SetChainID()")
}

func (etx *txContainer) SanityCheck() error {
	if etx.tx.Type() == types.FrameTxType {
		if err := etx.tx.FrameTxValidateStatic(); err != nil {
			return errors.Wrap(ErrInvalidAct, err.Error())
		}
		if len(etx.tx.BlobHashes()) > 0 {
			return errors.Wrap(ErrInvalidAct, "blob hashes are not allowed in frame tx")
		}
		return validateFrameDataLimits(etx.tx.Frames())
	}
	var (
		tipCap = etx.tx.GasTipCap()
		feeCap = etx.tx.GasFeeCap()
	)
	if tipCap == nil || feeCap == nil {
		return ErrMissRequiredField
	}
	if etx.tx.Value().Sign() < 0 {
		return errors.Wrap(ErrNegativeValue, "negative value")
	}
	if tipCap.Sign() < 0 {
		return errors.Wrap(ErrNegativeValue, "negative gas tip cap")
	}
	if feeCap.Sign() < 0 {
		// gas price is same as fee cap
		return errors.Wrap(ErrNegativeValue, "negative gas fee cap")
	}
	switch etx.tx.Type() {
	case types.BlobTxType:
		size := len(etx.tx.BlobHashes())
		if size == 0 {
			return errors.New("blobless blob transaction")
		}
		if permitted := MaxBlobGasPerBlock / params.BlobTxBlobGasPerBlob; size > permitted {
			return errors.Errorf("too many blobs in transaction: have %d, permitted %d", size, MaxBlobGasPerBlock/params.BlobTxBlobGasPerBlob)
		}
		fallthrough
	case types.DynamicFeeTxType:
		if feeCap.Cmp(tipCap) < 0 {
			return ErrGasTipOverFeeCap
		}
		if feeCap.BitLen() > 256 {
			return errors.Wrap(ErrValueVeryHigh, "fee cap is too high")
		}
		if tipCap.BitLen() > 256 {
			return errors.Wrap(ErrValueVeryHigh, "tip cap is too high")
		}
	}
	return nil
}

func (etx *txContainer) ValidateSidecar() error {
	if etx.tx.Type() != types.BlobTxType {
		return nil
	}
	sidecar := etx.tx.BlobTxSidecar()
	if sidecar == nil {
		return errors.Wrap(ErrInvalidBlobSidecar, "sidecar is missing")
	}
	return verifySidecar(sidecar, etx.tx.BlobHashes())
}
