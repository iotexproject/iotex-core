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

// NewPQSealedEnvelope wraps a signed IIP-64 Type 0x05 PQTx in a SealedEnvelope.
// The sender address is resolved against PQKeyRegistry (0x640001) at execution
// time via SetPQSender.
func NewPQSealedEnvelope(chainID, evmNetworkID uint32, tx *PQTx) (*SealedEnvelope, error) {
	elp, err := NewPQTxEnvelope(chainID, tx)
	if err != nil {
		return nil, err
	}
	return &SealedEnvelope{
		Envelope:     elp,
		encoding:     iotextypes.Encoding_TX_CONTAINER,
		evmNetworkID: evmNetworkID,
	}, nil
}

// PQTx returns the underlying Type 0x05 PQTx if this envelope carries one.
func (sealed *SealedEnvelope) PQTx() *PQTx {
	if sealed == nil {
		return nil
	}
	if pqElp, ok := sealed.Envelope.(*PQTxEnvelope); ok {
		return pqElp.PQTx()
	}
	return nil
}

// SetPQSender binds the PQKeyRegistry-resolved sender address onto a Type 0x05
// SealedEnvelope.
func (sealed *SealedEnvelope) SetPQSender(addr address.Address) {
	if sealed == nil || addr == nil {
		return
	}
	a := addr
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)), unsafe.Pointer(&a))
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
		if pqElp, ok := sealed.Envelope.(*PQTxEnvelope); ok {
			return pqElp.tx.Hash()
		}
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

// EvmNetworkID returns the EVM network ID associated with this envelope.
func (sealed *SealedEnvelope) EvmNetworkID() uint32 {
	return sealed.evmNetworkID
}

// ToEthTx converts to Ethereum tx
func (sealed *SealedEnvelope) ToEthTx() (*types.Transaction, error) {
	return sealed.Envelope.ToEthTx()
}

// Proto converts it to it's proto scheme.
func (sealed *SealedEnvelope) Proto() *iotextypes.Action {
	var pubBytes []byte
	if sealed.srcPubkey != nil {
		pubBytes = sealed.srcPubkey.Bytes()
	}
	return &iotextypes.Action{
		Core:         sealed.Envelope.Proto(),
		SenderPubKey: pubBytes,
		Signature:    sealed.Signature(),
		Encoding:     sealed.encoding,
	}
}

func (sealed *SealedEnvelope) protoForHash() *iotextypes.Action {
	return &iotextypes.Action{
		Core:         sealed.Envelope.ProtoForHash(),
		SenderPubKey: sealed.srcPubkey.Bytes(),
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
	// IIP-64 Type 0x05 PQ transactions are carried inside Encoding_TX_CONTAINER
	// with inline PQ public key(s) and signature(s) in Raw, so outer classical
	// SenderPubKey / Signature are empty.
	if pbAct.GetEncoding() == iotextypes.Encoding_TX_CONTAINER {
		if raw := pbAct.GetCore().GetTxContainer().GetRaw(); len(raw) > 0 && raw[0] == PQTxType {
			pqElp := &PQTxEnvelope{}
			if err := pqElp.LoadProto(pbAct.GetCore()); err != nil {
				return err
			}
			sealed.Envelope = pqElp
			sealed.srcPubkey = nil
			sealed.signature = nil
			sealed.encoding = iotextypes.Encoding_TX_CONTAINER
			sealed.evmNetworkID = evmID
			atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)), nil)
			atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.srcAddress)), nil)
			return nil
		}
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
		if _, err = rlpSignedHash(tx, signer, pbAct.GetSignature()); err != nil {
			return err
		}
		// bind the declared sender to the signature: recover the signer from the
		// signature and require it to equal SenderPubKey (recovery id is pinned by
		// the signature's V byte), as txContainer.Unfold already does.
		rawHash := signer.Hash(tx)
		recovered, err := crypto.RecoverPubkey(rawHash[:], pbAct.GetSignature())
		if err != nil {
			return err
		}
		if !bytes.Equal(recovered.Bytes(), srcPub.Bytes()) {
			return errors.Wrap(ErrInvalidSender, "sender public key does not match signature")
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
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&sealed.hash)), nil)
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
	if pqEnv, ok := sealed.Envelope.(*PQTxEnvelope); ok {
		return pqEnv.VerifyPQStateless(uint64(sealed.evmNetworkID))
	}
	if pqTx := sealed.PQTx(); pqTx != nil {
		return pqTx.VerifyStateless(uint64(sealed.evmNetworkID))
	}
	if sealed.SrcPubkey() == nil {
		return errors.New("empty public key")
	}
	h, err := sealed.envelopeHash()
	if err != nil {
		return errors.Wrap(err, "failed to generate envelope hash")
	}
	if !sealed.SrcPubkey().Verify(h[:], sealed.Signature()) {
		log.L().Info("failed to verify action hash",
			zap.String("hash", hex.EncodeToString(h[:])),
			zap.String("signature", hex.EncodeToString(sealed.Signature())))
		return ErrInvalidSender
	}
	return nil
}

// Protected says whether the transaction is replay-protected.
func (sealed *SealedEnvelope) Protected() bool {
	switch sealed.encoding {
	case iotextypes.Encoding_TX_CONTAINER:
		if sealed.PQTx() != nil {
			return true
		}
		return sealed.Envelope.(*txContainer).tx.Protected()
	default:
		return sealed.encoding != iotextypes.Encoding_ETHEREUM_UNPROTECTED
	}
}
