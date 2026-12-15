// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"math/big"
	"time"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

// Header defines the struct of block header
// make sure the variable type and order of this struct is same as "BlockHeaderPb" in blockchain.pb.go
type Header struct {
	version          uint32            // version
	height           uint64            // block height
	gasUsed          uint64            // used gas
	timestamp        time.Time         // propose timestamp
	prevBlockHash    hash.Hash256      // hash of previous block
	txRoot           hash.Hash256      // merkle root of all transactions
	deltaStateDigest hash.Hash256      // digest of state change by this block
	receiptRoot      hash.Hash256      // root of receipt trie
	logsBloom        bloom.BloomFilter // bloom filter for all contract events in this block
	blockSig         []byte            // block signature
	pubkey           crypto.PublicKey  // block producer's public key
	baseFee          *big.Int          // added by EIP-1559 and is ignored in legacy headers

	// added by EIP-4844 and is ignored in legacy headers.
	blobGasUsed   uint64
	excessBlobGas uint64
}

// Errors
var (
	ErrTxRootMismatch      = errors.New("transaction merkle root does not match")
	ErrDuplicateAction     = errors.New("block contains duplicate action")
	ErrDeltaStateMismatch  = errors.New("delta state digest doesn't match")
	ErrReceiptRootMismatch = errors.New("receipt root hash does not match")
	ErrGasUsedMismatch     = errors.New("gas used does not match")
	ErrBlobGasUsedMismatch = errors.New("blob gas used does not match")
)

// Version returns the version of this block.
func (h *Header) Version() uint32 { return h.version }

// Height returns the height of this block.
func (h *Header) Height() uint64 { return h.height }

// GasUsed returns the gas used in this block.
func (h *Header) GasUsed() uint64 { return h.gasUsed }

// Timestamp returns the Timestamp of this block.
func (h *Header) Timestamp() time.Time { return h.timestamp }

// PrevHash returns the hash of prev block.
func (h *Header) PrevHash() hash.Hash256 { return h.prevBlockHash }

// TxRoot returns the hash of all actions in this block.
func (h *Header) TxRoot() hash.Hash256 { return h.txRoot }

// DeltaStateDigest returns the delta sate digest after applying this block.
func (h *Header) DeltaStateDigest() hash.Hash256 { return h.deltaStateDigest }

// PublicKey returns the public key of this header.
func (h *Header) PublicKey() crypto.PublicKey { return h.pubkey }

// ReceiptRoot returns the receipt root after apply this block
func (h *Header) ReceiptRoot() hash.Hash256 { return h.receiptRoot }

// HashBlock return the hash of this block (actually hash of block header)
func (h *Header) HashBlock() hash.Hash256 { return h.HashHeader() }

// LogsBloomfilter return the bloom filter for all contract log events
func (h *Header) LogsBloomfilter() bloom.BloomFilter {
	if h.logsBloom == nil {
		return nil
	}
	filter, err := bloom.NewBloomFilterLegacy(uint(h.logsBloom.Size()), uint(h.logsBloom.NumHash()))
	if err != nil {
		panic(err)
	}
	if err := filter.FromBytes(h.logsBloom.Bytes()); err != nil {
		panic(err)
	}
	return filter
}

// BaseFee returns the baseFee of the block
func (h *Header) BaseFee() *big.Int {
	if h.baseFee == nil {
		return nil
	}
	return new(big.Int).Set(h.baseFee)
}

// BlobGasUsed returns the blob gas used in this block
func (h *Header) BlobGasUsed() uint64 {
	return h.blobGasUsed
}

// ExcessBlobGas returns the excess blob gas in this block
func (h *Header) ExcessBlobGas() uint64 {
	return h.excessBlobGas
}

// Proto returns BlockHeader proto.
func (h *Header) Proto() *iotextypes.BlockHeader {
	header := iotextypes.BlockHeader{
		Core: h.BlockHeaderCoreProto(),
	}

	if h.height > 0 {
		header.ProducerPubkey = h.pubkey.Bytes()
		header.Signature = append([]byte(nil), h.blockSig...)
	}
	return &header
}

// BlockHeaderCoreProto returns BlockHeaderCore proto.
func (h *Header) BlockHeaderCoreProto() *iotextypes.BlockHeaderCore {
	ts := timestamppb.New(h.timestamp)
	header := iotextypes.BlockHeaderCore{
		Version:          h.version,
		Height:           h.height,
		GasUsed:          h.gasUsed,
		Timestamp:        ts,
		PrevBlockHash:    append([]byte(nil), h.prevBlockHash[:]...),
		TxRoot:           append([]byte(nil), h.txRoot[:]...),
		DeltaStateDigest: append([]byte(nil), h.deltaStateDigest[:]...),
		ReceiptRoot:      append([]byte(nil), h.receiptRoot[:]...),
		BlobGasUsed:      h.blobGasUsed,
		ExcessBlobGas:    h.excessBlobGas,
	}
	if h.logsBloom != nil {
		header.LogsBloom = append([]byte(nil), h.logsBloom.Bytes()...)
	}
	if h.baseFee != nil {
		header.BaseFee = h.baseFee.Bytes()
	}
	return &header
}

// LoadFromBlockHeaderProto loads from protobuf
func (h *Header) LoadFromBlockHeaderProto(pb *iotextypes.BlockHeader) error {
	var next Header
	if err := next.loadFromBlockHeaderCoreProto(pb.GetCore()); err != nil {
		return err
	}
	sig := pb.GetSignature()
	next.blockSig = make([]byte, len(sig))
	copy(next.blockSig, sig)
	pubKey, err := crypto.BytesToPublicKey(pb.GetProducerPubkey())
	if err != nil {
		return err
	}
	if pubKey == nil || len(pubKey.Hash()) == 0 || pubKey.Address() == nil {
		return errors.New("invalid producer public key")
	}
	next.pubkey = pubKey
	*h = next
	return nil
}

func (h *Header) loadFromBlockHeaderCoreProto(pb *iotextypes.BlockHeaderCore) error {
	h.version = pb.GetVersion()
	h.height = pb.GetHeight()
	h.gasUsed = pb.GetGasUsed()
	if err := pb.GetTimestamp().CheckValid(); err != nil {
		return err
	}
	ts := pb.GetTimestamp().AsTime()
	h.timestamp = ts
	copy(h.prevBlockHash[:], pb.GetPrevBlockHash())
	copy(h.txRoot[:], pb.GetTxRoot())
	copy(h.deltaStateDigest[:], pb.GetDeltaStateDigest())
	copy(h.receiptRoot[:], pb.GetReceiptRoot())
	var err error
	if pb.GetLogsBloom() != nil {
		h.logsBloom, err = bloom.NewBloomFilterLegacy(2048, 3)
		if err != nil {
			return err
		}
		if err = h.logsBloom.FromBytes(pb.GetLogsBloom()); err != nil {
			return err
		}
	}
	if fee := pb.GetBaseFee(); fee != nil {
		h.baseFee = new(big.Int).SetBytes(fee)
	}
	h.blobGasUsed = pb.GetBlobGasUsed()
	h.excessBlobGas = pb.GetExcessBlobGas()
	return err
}

// SerializeCore returns byte stream for header core.
func (h *Header) SerializeCore() []byte {
	return byteutil.Must(proto.Marshal(h.BlockHeaderCoreProto()))
}

// Serialize returns the serialized byte stream of the block header
func (h *Header) Serialize() ([]byte, error) {
	return proto.Marshal(h.Proto())
}

// Deserialize loads from the serialized byte stream
func (h *Header) Deserialize(buf []byte) error {
	pb := &iotextypes.BlockHeader{}
	if err := proto.Unmarshal(buf, pb); err != nil {
		return err
	}
	return h.LoadFromBlockHeaderProto(pb)
}

// HashHeader hashes the header
func (h *Header) HashHeader() hash.Hash256 {
	s, _ := h.Serialize()
	return hash.Hash256b(s)
}

// HashHeaderCore hahes the header core.
func (h *Header) HashHeaderCore() hash.Hash256 {
	return hash.Hash256b(h.SerializeCore())
}

// VerifySignature verifies the signature saved in block header
func (h *Header) VerifySignature() bool {
	hash := h.HashHeaderCore()

	if h.pubkey == nil {
		return false
	}
	return h.pubkey.Verify(hash[:], h.blockSig)
}

// VerifyDeltaStateDigest verifies the delta state digest in header
func (h *Header) VerifyDeltaStateDigest(digest hash.Hash256) bool {
	return h.deltaStateDigest == digest
}

// VerifyReceiptRoot verifies the receipt root in header
func (h *Header) VerifyReceiptRoot(root hash.Hash256) bool {
	return h.receiptRoot == root
}

// VerifyTransactionRoot verifies the delta state digest in header
func (h *Header) VerifyTransactionRoot(root hash.Hash256) bool {
	return h.txRoot == root
}

// VerifyGasUsed verifies the gas used in header
func (h *Header) VerifyGasUsed(gasUsed uint64) bool {
	return h.gasUsed == gasUsed
}

// VerifyBlobGasUsed verifies the blob gas used in header
func (h *Header) VerifyBlobGasUsed(blobGasUsed uint64) bool {
	return h.blobGasUsed == blobGasUsed
}

// ProducerAddress returns the address of producer
func (h *Header) ProducerAddress() string {
	addr := h.pubkey.Address()
	return addr.String()
}

// HeaderLogger returns a new logger with block header fields' value.
func (h *Header) HeaderLogger(l *zap.Logger) *zap.Logger {
	return l.With(zap.Uint32("version", h.version),
		zap.Uint64("height", h.height),
		zap.String("timestamp", h.timestamp.String()),
		log.Hex("prevBlockHash", h.prevBlockHash[:]),
		log.Hex("txRoot", h.txRoot[:]),
		log.Hex("receiptRoot", h.receiptRoot[:]),
		log.Hex("deltaStateDigest", h.deltaStateDigest[:]),
		zap.Uint64("blobGasUsed", h.blobGasUsed),
		zap.Uint64("excessBlobGas", h.excessBlobGas),
	)
}
