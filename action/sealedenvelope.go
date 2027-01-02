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

// SenderAddress returns address of the source public key
func (sealed *SealedEnvelope) SenderAddress() address.Address {
	if cached := (*address.Address)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)))); cached != nil {
		return *cached
	}
	if sealed.srcPubkey == nil {
		return nil
	}
	addr := sealed.srcPubkey.Address()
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
	sigSize := len(pbAct.GetSignature())
	if sigSize != 65 {
		return errors.Errorf("invalid signature length = %d, expecting 65", sigSize)
	}

	elp, err := protoToEnvelope(pbAct)
	if err != nil {
		return err
	}
	// populate pubkey and signature
	srcPub, err := crypto.BytesToPublicKey(pbAct.GetSenderPubKey())
	if err != nil {
		return err
	}
	if srcPub == nil || len(srcPub.Hash()) == 0 || srcPub.Address() == nil {
		return errors.Wrap(ErrInvalidSender, "invalid sender public key")
	}
	encoding := pbAct.GetEncoding()
	var precomputedHash *hash.Hash256
	switch encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		// verify it is container format
		etx, ok := elp.(*txContainer)
		if !ok {
			return ErrInvalidAct
		}
		if err := validateContainerBinding(etx, evmID, srcPub, pbAct.GetSignature()); err != nil {
			return err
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

// validateContainerBinding verifies that an Encoding_TX_CONTAINER envelope's
// inner Ethereum transaction chain ID (for protected txs), canonical legacy V,
// signature (including recovery ID), and recovered sender public key strictly
// match the outer envelope fields and evmID.
func validateContainerBinding(etx *txContainer, evmID uint32, srcPub crypto.PublicKey, sig []byte) error {
	if etx == nil || etx.tx == nil || srcPub == nil {
		return ErrInvalidAct
	}
	if etx.tx.Protected() {
		cid := etx.tx.ChainId()
		if cid == nil || !cid.IsUint64() || cid.Uint64() != uint64(evmID) {
			return errors.Wrapf(ErrChainID, "tx container chain ID %v does not match EVM network ID %d", cid, evmID)
		}
	} else if !etx.canonicalLegacyV() {
		return errors.Wrap(ErrInvalidAct, "non-canonical V value in unprotected legacy tx container")
	}
	_, innerSig, rawHash, err := extractTxSigAndHash(etx.tx)
	if err != nil {
		return errors.Wrap(err, "failed to extract signature and hash from tx container")
	}
	if !bytes.Equal(innerSig, sig) {
		return errors.Wrap(ErrInvalidSender, "signature does not match tx container")
	}
	srcPubBytes := srcPub.Bytes()
	if !hasVerifiedSecp256k1Recovery(rawHash[:], srcPubBytes, sig) {
		recovered, err := crypto.RecoverPubkey(rawHash[:], sig)
		if err != nil {
			return err
		}
		if !bytes.Equal(recovered.Bytes(), srcPubBytes) {
			return errors.Wrap(ErrInvalidSender, "sender public key does not match tx container")
		}
		putVerifiedSecp256k1Recovery(rawHash[:], srcPubBytes, sig)
	}
	return nil
}

// VerifySignature verifies the action using sender's public key
func (sealed *SealedEnvelope) VerifySignature() error {
	if sealed.SrcPubkey() == nil {
		return errors.New("empty public key")
	}
	if sealed.encoding == iotextypes.Encoding_TX_CONTAINER {
		etx, ok := sealed.Envelope.(*txContainer)
		if !ok {
			return ErrInvalidAct
		}
		if err := validateContainerBinding(etx, sealed.evmNetworkID, sealed.srcPubkey, sealed.signature); err != nil {
			return err
		}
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
