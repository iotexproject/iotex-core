package action

import (
	"bytes"
	"encoding/hex"
	"sync/atomic"
	"unsafe"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

// SealedEnvelope is a signed action envelope.
type SealedEnvelope struct {
	Envelope
	encoding     iotextypes.Encoding
	evmNetworkID uint32
	srcPubkey    crypto.PublicKey
	signature    []byte

	// Cache pointers publish immutable values. Use pointer operations rather than
	// atomic.Pointer fields, whose noCopy marker would prevent envelope copies.
	srcAddress *address.Address
	hash       *hash.Hash256
}

// HasBlob reports blob transactions and envelopes carrying blob data, including
// folded transaction containers and malformed blob transactions without hashes.
func (sealed *SealedEnvelope) HasBlob() bool {
	return sealed.TxType() == BlobTxType || len(sealed.BlobHashes()) > 0 || sealed.BlobTxSidecar() != nil
}

// envelopeHash returns the raw hash of embedded Envelope (this is the hash to be signed)
// an all-0 return value means the transaction is invalid
func (sealed *SealedEnvelope) envelopeHash() (hash.Hash256, error) {
	switch sealed.encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		act, ok := sealed.Envelope.(*txContainer)
		if !ok {
			return hash.ZeroHash256, ErrInvalidAct
		}
		encoding, err := act.typeToEncoding()
		if err != nil {
			return hash.ZeroHash256, err
		}
		signer, err := NewEthSigner(encoding, sealed.evmNetworkID)
		if err != nil {
			return hash.ZeroHash256, err
		}
		return rlpRawHash(act.tx, signer)
	case iotextypes.Encoding_ETHEREUM_EIP155, iotextypes.Encoding_ETHEREUM_UNPROTECTED:
		tx, err := sealed.ToEthTx()
		if err != nil {
			return hash.ZeroHash256, err
		}
		signer, err := NewEthSigner(sealed.encoding, sealed.evmNetworkID)
		if err != nil {
			return hash.ZeroHash256, err
		}
		return rlpRawHash(tx, signer)
	case iotextypes.Encoding_IOTEX_PROTOBUF:
		return hash.Hash256b(byteutil.Must(proto.Marshal(sealed.Envelope.ProtoForHash()))), nil
	default:
		return hash.ZeroHash256, errors.Errorf("unknown encoding type %v", sealed.encoding)
	}
}

// Hash returns the hash value of SealedEnvelope.
// an all-0 return value means the transaction is invalid
func (sealed *SealedEnvelope) Hash() (hash.Hash256, error) {
	if cached := (*hash.Hash256)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)))); cached != nil {
		return *cached, nil
	}
	hashVal, err := sealed.calcHash()
	if err != nil {
		return hash.ZeroHash256, err
	}
	if hashVal != hash.ZeroHash256 {
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)), unsafe.Pointer(&hashVal))
	}
	return hashVal, nil
}

func (sealed *SealedEnvelope) calcHash() (hash.Hash256, error) {
	switch sealed.encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		act, ok := sealed.Envelope.(*txContainer)
		if !ok {
			return hash.ZeroHash256, ErrInvalidAct
		}
		return act.hash(), nil
	case iotextypes.Encoding_ETHEREUM_EIP155, iotextypes.Encoding_ETHEREUM_UNPROTECTED:
		tx, err := sealed.ToEthTx()
		if err != nil {
			return hash.ZeroHash256, err
		}
		signer, err := NewEthSigner(sealed.encoding, sealed.evmNetworkID)
		if err != nil {
			return hash.ZeroHash256, err
		}
		return rlpSignedHash(tx, signer, sealed.Signature())
	case iotextypes.Encoding_IOTEX_PROTOBUF:
		return hash.Hash256b(byteutil.Must(proto.Marshal(sealed.protoForHash()))), nil
	default:
		return hash.ZeroHash256, errors.Errorf("unknown encoding type %v", sealed.encoding)
	}
}

// SrcPubkey returns the source public key
func (sealed *SealedEnvelope) SrcPubkey() crypto.PublicKey { return sealed.srcPubkey }

// SenderAddress returns address of the source public key (or the explicit
// EIP-8141 FrameTx sender when the envelope is a non-ECDSA frame transaction).
func (sealed *SealedEnvelope) SenderAddress() address.Address {
	if cached := (*address.Address)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)))); cached != nil {
		return *cached
	}
	var addr address.Address
	if sealed.srcPubkey != nil {
		addr = sealed.srcPubkey.Address()
	} else if cnt, ok := sealed.Envelope.(*txContainer); ok && cnt.tx != nil && cnt.tx.Type() == types.FrameTxType {
		sender := cnt.tx.FrameSender()
		addr, _ = address.FromBytes(sender.Bytes())
	}
	if addr != nil {
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)), unsafe.Pointer(&addr))
	}
	return addr
}

// Signature returns signature bytes
func (sealed *SealedEnvelope) Signature() []byte {
	sig := make([]byte, len(sealed.signature))
	copy(sig, sealed.signature)
	return sig
}

// Encoding returns the encoding
func (sealed *SealedEnvelope) Encoding() uint32 {
	return uint32(sealed.encoding)
}

// ToEthTx converts to Ethereum tx
func (sealed *SealedEnvelope) ToEthTx() (*types.Transaction, error) {
	return sealed.Envelope.ToEthTx()
}

func (sealed *SealedEnvelope) senderPubKeyBytes() []byte {
	if sealed.srcPubkey == nil {
		return nil
	}
	return sealed.srcPubkey.Bytes()
}

// Proto converts it to it's proto scheme.
func (sealed *SealedEnvelope) Proto() *iotextypes.Action {
	return &iotextypes.Action{
		Core:         sealed.Envelope.Proto(),
		SenderPubKey: sealed.senderPubKeyBytes(),
		Signature:    sealed.Signature(),
		Encoding:     sealed.encoding,
	}
}

func (sealed *SealedEnvelope) protoForHash() *iotextypes.Action {
	return &iotextypes.Action{
		Core:         sealed.Envelope.ProtoForHash(),
		SenderPubKey: sealed.senderPubKeyBytes(),
		Signature:    sealed.Signature(),
		Encoding:     sealed.encoding,
	}
}

// loadProto loads from proto scheme.
func (sealed *SealedEnvelope) loadProto(pbAct *iotextypes.Action, evmID uint32) error {
	if pbAct == nil {
		return ErrNilProto
	}
	if sealed == nil {
		return ErrNilAction
	}

	encoding := pbAct.GetEncoding()
	sigSize := len(pbAct.GetSignature())
	if encoding != iotextypes.Encoding_TX_CONTAINER && sigSize != 65 {
		return errors.Errorf("invalid signature length = %d, expecting 65", sigSize)
	}

	elp, err := protoToEnvelope(pbAct)
	if err != nil {
		return err
	}
	if encoding == iotextypes.Encoding_TX_CONTAINER && elp.TxType() == FrameTxType {
		if sigSize != 0 || len(pbAct.GetSenderPubKey()) != 0 {
			return errors.Wrap(ErrInvalidAct, "frame tx must not carry outer ECDSA signature or public key")
		}
		// Enforce a single canonical outer ActionCore so one FrameTx cannot produce
		// multiple distinct protobuf serializations for gossip deduplication.
		core := pbAct.GetCore()
		if core.GetVersion() != 0 || core.GetNonce() != 0 || core.GetGasLimit() != 0 || core.GetGasPrice() != "" ||
			core.GetGasTipCap() != "" || core.GetGasFeeCap() != "" || core.GetTxType() != 0 ||
			core.GetBlobTxData() != nil || len(core.GetAccessList()) != 0 || len(core.GetSetCodeAuthList()) != 0 {
			return errors.Wrap(ErrInvalidAct, "frame tx outer core fields must be canonical zero/empty")
		}
		if len(core.GetTxContainer().ProtoReflect().GetUnknown()) != 0 ||
			len(core.ProtoReflect().GetUnknown()) != 0 ||
			len(pbAct.ProtoReflect().GetUnknown()) != 0 {
			return errors.Wrap(ErrInvalidAct, "frame tx must not carry unknown protobuf fields")
		}
		if _, ok := elp.(TxContainer); !ok {
			return ErrInvalidAct
		}
		sealed.Envelope = elp
		sealed.srcPubkey = nil
		sealed.signature = nil
		sealed.encoding = encoding
		sealed.evmNetworkID = evmID
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)), nil)
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)), nil)
		return nil
	}

	if sigSize != 65 {
		return errors.Errorf("invalid signature length = %d, expecting 65", sigSize)
	}
	// populate pubkey and signature
	srcPub, err := crypto.BytesToPublicKey(pbAct.GetSenderPubKey())
	if err != nil {
		return err
	}
	if srcPub == nil || len(srcPub.Hash()) == 0 || srcPub.Address() == nil {
		return errors.Wrap(ErrInvalidSender, "invalid sender public key")
	}
	var precomputedHash *hash.Hash256
	switch encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		// verify it is container format
		if _, ok := elp.(TxContainer); !ok {
			return ErrInvalidAct
		}
		sealed.evmNetworkID = evmID
	case iotextypes.Encoding_ETHEREUM_EIP155, iotextypes.Encoding_ETHEREUM_UNPROTECTED:
		// verify action type can support RLP-encoding
		tx, err := elp.ToEthTx()
		if err != nil {
			return err
		}
		signer, err := NewEthSigner(encoding, evmID)
		if err != nil {
			return err
		}
		signedHash, err := rlpSignedHash(tx, signer, pbAct.GetSignature())
		if err != nil {
			return err
		}
		if signedHash != hash.ZeroHash256 {
			h := signedHash
			precomputedHash = &h
		}
		srcPubBytes := srcPub.Bytes()
		pbSig := pbAct.GetSignature()
		rawHash := signer.Hash(tx)
		if !hasVerifiedSecp256k1Recovery(rawHash[:], srcPubBytes, pbSig) {
			// bind the declared sender to the signature: recover the signer from the
			// signature and require it to equal SenderPubKey (recovery id is pinned by
			// the signature's V byte), as txContainer.Unfold already does.
			recovered, err := crypto.RecoverPubkey(rawHash[:], pbSig)
			if err != nil {
				return err
			}
			if !bytes.Equal(recovered.Bytes(), srcPubBytes) {
				return errors.Wrap(ErrInvalidSender, "sender public key does not match signature")
			}
			putVerifiedSecp256k1Recovery(rawHash[:], srcPubBytes, pbSig)
		}
		sealed.evmNetworkID = evmID
	case iotextypes.Encoding_IOTEX_PROTOBUF:
		break
	default:
		return errors.Errorf("unknown encoding type %v", encoding)
	}

	// clear 'sealed' and populate new value
	sealed.Envelope = elp
	sealed.srcPubkey = srcPub
	sealed.signature = make([]byte, sigSize)
	copy(sealed.signature, pbAct.GetSignature())
	sealed.encoding = encoding
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)), unsafe.Pointer(precomputedHash))
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)), nil)
	return nil
}

func protoToEnvelope(pbAct *iotextypes.Action) (Envelope, error) {
	var (
		elp = &envelope{}
		cnt = &txContainer{}
	)
	if pbAct.GetEncoding() == iotextypes.Encoding_TX_CONTAINER {
		if err := cnt.LoadProto(pbAct.GetCore()); err != nil {
			return nil, err
		}
		return cnt, nil
	}
	if err := elp.LoadProto(pbAct.GetCore()); err != nil {
		return nil, err
	}
	return elp, nil
}

// VerifySignature verifies the action using sender's public key
func (sealed *SealedEnvelope) VerifySignature() error {
	if sealed.encoding == iotextypes.Encoding_TX_CONTAINER && sealed.TxType() == FrameTxType {
		// EIP-8141 FrameTx has no outer ECDSA signature; authorization is verified
		// inside its PROOF and VERIFY frames during execution.
		return nil
	}
	if sealed.SrcPubkey() == nil {
		return errors.New("empty public key")
	}
	h, err := sealed.envelopeHash()
	if err != nil {
		return errors.Wrap(err, "failed to generate envelope hash")
	}
	nativeSecp := isNativeSecp256k1PubKey(sealed.srcPubkey)
	var pubBytes []byte
	if nativeSecp {
		pubBytes = sealed.srcPubkey.Bytes()
		if hasVerifiedSecp256k1Sig(h[:], pubBytes, sealed.signature) {
			return nil
		}
		// For TX_CONTAINER, gossip admission runs VerifySignature before Unfold and
		// FromBlockProto, both of which need RecoverPubkey == srcPubkey. Recovering
		// once for canonical secp256k1 signatures warms the recovery cache for those
		// downstream passes; any non-matching recovery (e.g. flipped V) falls through
		// to Verify to preserve identical validation semantics. Other encodings verify
		// directly so invalid signatures pay a single CGo verification call.
		if sealed.encoding == iotextypes.Encoding_TX_CONTAINER && isCanonicalSecp256k1KeyAndSig(pubBytes, sealed.signature) {
			if recovered, recErr := crypto.RecoverPubkey(h[:], sealed.signature); recErr == nil && bytes.Equal(recovered.Bytes(), pubBytes) {
				putVerifiedSecp256k1Recovery(h[:], pubBytes, sealed.signature)
				return nil
			}
		}
	}
	if !sealed.SrcPubkey().Verify(h[:], sealed.Signature()) {
		log.L().Info("failed to verify action hash",
			zap.String("hash", hex.EncodeToString(h[:])),
			zap.String("signature", hex.EncodeToString(sealed.Signature())))
		return ErrInvalidSender
	}
	if nativeSecp {
		putVerifiedSecp256k1Sig(h[:], pubBytes, sealed.signature)
	}
	return nil
}

// Protected says whether the transaction is replay-protected.
func (sealed *SealedEnvelope) Protected() bool {
	switch sealed.encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		return sealed.Envelope.(*txContainer).tx.Protected()
	default:
		return sealed.encoding != iotextypes.Encoding_ETHEREUM_UNPROTECTED
	}
}

// NewFrameTxSealedEnvelope wraps an EIP-8141 Type 0x06 FrameTx into a canonical
// Encoding_TX_CONTAINER SealedEnvelope without an outer ECDSA signature.
func NewFrameTxSealedEnvelope(chainID, evmID uint32, tx *types.Transaction) (*SealedEnvelope, error) {
	if tx == nil || tx.Type() != types.FrameTxType {
		return nil, errors.Wrap(ErrInvalidAct, "expected EIP-8141 frame transaction")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	pbAct := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			ChainID: chainID,
			Action: &iotextypes.ActionCore_TxContainer{
				TxContainer: &iotextypes.TxContainer{Raw: raw},
			},
		},
		Encoding: iotextypes.Encoding_TX_CONTAINER,
	}
	var selp SealedEnvelope
	if err := selp.loadProto(pbAct, evmID); err != nil {
		return nil, err
	}
	return &selp, nil
}
