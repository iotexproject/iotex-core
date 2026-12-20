// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"math/big"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
)

var _ Envelope = (*PQTxEnvelope)(nil)

// PQTxEnvelope wraps an immutable, canonical IIP-64 §5 Type 0x05 PQTx as an
// IoTeX Envelope carried inside Encoding_TX_CONTAINER without requiring
// protobuf schema changes.
type PQTxEnvelope struct {
	chainID     uint32
	raw         []byte
	tx          *PQTx
	exec        *Execution
	sigVerified *atomic.Bool
}

// NewPQTxEnvelope constructs an immutable PQTxEnvelope from a canonical PQTx.
func NewPQTxEnvelope(chainID uint32, tx *PQTx) (*PQTxEnvelope, error) {
	raw, err := tx.Encode()
	if err != nil {
		return nil, err
	}
	owned, err := DecodePQTx(raw)
	if err != nil {
		return nil, err
	}
	return newPQTxEnvelopeFromRaw(chainID, raw, owned)
}

func newPQTxEnvelopeFromRaw(chainID uint32, raw []byte, tx *PQTx) (*PQTxEnvelope, error) {
	contract := EmptyAddress
	if tx.To != nil {
		ioAddr, err := address.FromBytes(tx.To.Bytes())
		if err != nil {
			return nil, errors.Wrap(ErrInvalidPQTx, err.Error())
		}
		contract = ioAddr.String()
	}
	rawCopy := cloneBytes(raw)
	owned := tx.clone()
	owned.GasTipCap = new(big.Int).Set(bigIntOrZero(owned.GasTipCap))
	owned.GasFeeCap = new(big.Int).Set(bigIntOrZero(owned.GasFeeCap))
	owned.Value = new(big.Int).Set(bigIntOrZero(owned.Value))
	exec := NewExecution(contract, new(big.Int).Set(owned.Value), cloneBytes(owned.Data))
	return &PQTxEnvelope{
		chainID:     chainID,
		raw:         rawCopy,
		tx:          owned,
		exec:        exec,
		sigVerified: new(atomic.Bool),
	}, nil
}

// VerifyPQStateless performs stateless Type 0x05 verification (chain ID check
// plus cryptographic PQ signature verification) and caches the pure
// cryptographic result on this immutable envelope so subsequent validation
// stages (actpool -> Mint -> ValidateBlock -> process) do not re-verify the
// same SLH-DSA/ML-DSA signature multiple times.
func (e *PQTxEnvelope) VerifyPQStateless(evmChainID uint64) error {
	if e == nil || e.tx == nil {
		return ErrInvalidPQTx
	}
	if e.tx.ChainID != evmChainID {
		return errors.Wrapf(ErrInvalidPQTx, "chain id mismatch: tx=%d want=%d", e.tx.ChainID, evmChainID)
	}
	if e.sigVerified != nil && e.sigVerified.Load() {
		return nil
	}
	if err := e.tx.VerifyStateless(evmChainID); err != nil {
		return err
	}
	if e.sigVerified != nil {
		e.sigVerified.Store(true)
	}
	return nil
}

// PQTx returns a defensive copy of the underlying Type 0x05 PQTx.
func (e *PQTxEnvelope) PQTx() *PQTx {
	if e == nil || e.tx == nil {
		return nil
	}
	return e.tx.clone()
}

// Raw returns a copy of the canonical 0x05 || rlp(...) bytes.
func (e *PQTxEnvelope) Raw() []byte {
	if e == nil {
		return nil
	}
	return cloneBytes(e.raw)
}

func (e *PQTxEnvelope) TxType() uint32      { return PQTxType }
func (e *PQTxEnvelope) ChainID() uint32     { return e.chainID }
func (e *PQTxEnvelope) Nonce() uint64       { return e.tx.Nonce }
func (e *PQTxEnvelope) Gas() uint64         { return e.tx.GasLimit }
func (e *PQTxEnvelope) GasPrice() *big.Int  { return new(big.Int).Set(bigIntOrZero(e.tx.GasFeeCap)) }
func (e *PQTxEnvelope) GasTipCap() *big.Int { return new(big.Int).Set(bigIntOrZero(e.tx.GasTipCap)) }
func (e *PQTxEnvelope) GasFeeCap() *big.Int { return new(big.Int).Set(bigIntOrZero(e.tx.GasFeeCap)) }

func (e *PQTxEnvelope) EffectiveGasPrice(baseFee *big.Int) *big.Int {
	feeCap := e.GasFeeCap()
	if baseFee == nil {
		return feeCap
	}
	tip := new(big.Int).Sub(feeCap, baseFee)
	if tipCap := e.GasTipCap(); tip.Cmp(tipCap) > 0 {
		tip.Set(tipCap)
	}
	return tip.Add(tip, baseFee)
}

func (e *PQTxEnvelope) AccessList() types.AccessList                        { return cloneAccessList(e.tx.AccessList) }
func (e *PQTxEnvelope) BlobGas() uint64                                     { return 0 }
func (e *PQTxEnvelope) BlobGasFeeCap() *big.Int                             { return nil }
func (e *PQTxEnvelope) BlobHashes() []common.Hash                           { return nil }
func (e *PQTxEnvelope) BlobTxSidecar() *types.BlobTxSidecar                 { return nil }
func (e *PQTxEnvelope) SetCodeAuthorizations() []types.SetCodeAuthorization { return nil }
func (e *PQTxEnvelope) Value() *big.Int                                     { return new(big.Int).Set(bigIntOrZero(e.tx.Value)) }
func (e *PQTxEnvelope) To() *common.Address {
	if e.tx.To == nil {
		return nil
	}
	addr := *e.tx.To
	return &addr
}
func (e *PQTxEnvelope) Data() []byte           { return cloneBytes(e.tx.Data) }
func (e *PQTxEnvelope) Action() Action         { return e.exec }
func (e *PQTxEnvelope) Size() uint32           { return uint32(len(e.raw)) }
func (e *PQTxEnvelope) ValidateSidecar() error { return nil }

func (e *PQTxEnvelope) Destination() (string, bool) {
	if e.tx.To == nil {
		return EmptyAddress, false
	}
	return e.exec.Contract(), true
}

func (e *PQTxEnvelope) Cost() (*big.Int, error) {
	maxFee := new(big.Int).Mul(e.GasFeeCap(), new(big.Int).SetUint64(e.tx.GasLimit))
	return maxFee.Add(maxFee, e.Value()), nil
}

func (e *PQTxEnvelope) IntrinsicGas() (uint64, error) {
	gas, err := CalculateIntrinsicGas(ExecutionBaseIntrinsicGas, ExecutionDataGas, uint64(len(e.tx.Data)))
	if err != nil {
		return gas, err
	}
	if len(e.tx.AccessList) > 0 {
		gas += uint64(len(e.tx.AccessList)) * TxAccessListAddressGas
		gas += uint64(e.tx.AccessList.StorageKeys()) * TxAccessListStorageKeyGas
	}
	return gas, nil
}

func (e *PQTxEnvelope) ToEthTx() (*types.Transaction, error) {
	return nil, ErrNotSupported
}

func (e *PQTxEnvelope) Proto() *iotextypes.ActionCore {
	return &iotextypes.ActionCore{
		TxType:  PQTxType,
		ChainID: e.chainID,
		Action: &iotextypes.ActionCore_TxContainer{
			TxContainer: &iotextypes.TxContainer{
				Raw: e.Raw(),
			},
		},
	}
}

func (e *PQTxEnvelope) ProtoForHash() *iotextypes.ActionCore {
	return e.Proto()
}

func (e *PQTxEnvelope) LoadProto(pbAct *iotextypes.ActionCore) error {
	if pbAct == nil || pbAct.GetTxContainer() == nil {
		return ErrNilProto
	}
	raw := pbAct.GetTxContainer().GetRaw()
	tx, err := DecodePQTx(raw)
	if err != nil {
		return err
	}
	wrapped, err := newPQTxEnvelopeFromRaw(pbAct.GetChainID(), raw, tx)
	if err != nil {
		return err
	}
	*e = *wrapped
	return nil
}

// Sealed Type 0x05 envelopes are immutable; mutating nonce/gas/chainID would
// diverge from the canonical signed raw bytes and cached hash.
func (e *PQTxEnvelope) SetNonce(uint64)   {}
func (e *PQTxEnvelope) SetGas(uint64)     {}
func (e *PQTxEnvelope) SetChainID(uint32) {}

func (e *PQTxEnvelope) SanityCheck() error {
	if e == nil || e.tx == nil || e.exec == nil {
		return ErrInvalidPQTx
	}
	if len(e.raw) > PQTxMaxEnvelopeBytes {
		return errors.Wrapf(ErrInvalidPQTx, "envelope %d bytes exceeds cap %d", len(e.raw), PQTxMaxEnvelopeBytes)
	}
	if len(e.tx.Data) > PQTxMaxDataBytes {
		return errors.Wrapf(ErrInvalidPQTx, "data length %d exceeds cap %d", len(e.tx.Data), PQTxMaxDataBytes)
	}
	feeCap := bigIntOrZero(e.tx.GasFeeCap)
	tipCap := bigIntOrZero(e.tx.GasTipCap)
	if feeCap.Sign() < 0 || tipCap.Sign() < 0 {
		return errors.Wrap(ErrInvalidPQTx, "negative fee cap or tip cap")
	}
	if feeCap.BitLen() > 256 || tipCap.BitLen() > 256 {
		return errors.Wrap(ErrInvalidPQTx, "fee cap or tip cap exceeds 256 bits")
	}
	if feeCap.Cmp(tipCap) < 0 {
		return errors.Wrap(ErrInvalidPQTx, "max_fee_per_gas < max_priority_fee_per_gas")
	}
	return e.exec.SanityCheck()
}
