// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package endorsement

import (
	"errors"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

type (
	// Document defines a signable docuement
	Document interface {
		Hash() ([]byte, error)
	}

	// Endorsement defines an endorsement with timestamp
	Endorsement struct {
		ts        time.Time
		endorser  crypto.PublicKey
		signature []byte
	}

	// EndorsedDocument is an signed document
	EndorsedDocument interface {
		Document() Document
		Endorsement() *Endorsement
	}
)

func hashDocWithTime(doc Document, ts time.Time) ([]byte, error) {
	h, err := doc.Hash()
	if err != nil {
		return nil, err
	}
	h = append(h, byteutil.Uint64ToBytes(uint64(ts.Unix()))...)
	h256 := hash.Hash256b(append(h, byteutil.Uint32ToBytes(uint32(ts.Nanosecond()))...))

	return h256[:], nil
}

// NewEndorsement creates a new Endorsement
func NewEndorsement(
	ts time.Time,
	endorserPubKey crypto.PublicKey,
	sig []byte,
) *Endorsement {
	cs := make([]byte, len(sig))
	copy(cs, sig)
	return &Endorsement{
		ts:        ts.UTC(),
		endorser:  endorserPubKey,
		signature: cs,
	}
}

// Endorse endorses a document
func Endorse(
	doc Document,
	ts time.Time,
	signers ...crypto.PrivateKey,
) ([]*Endorsement, error) {
	hash, err := hashDocWithTime(doc, ts)
	if err != nil {
		return nil, err
	}
	endorsements := make([]*Endorsement, 0, len(signers))
	for _, signer := range signers {
		sig, err := signer.Sign(hash)
		if err != nil {
			return nil, err
		}
		endorsements = append(endorsements, NewEndorsement(ts, signer.PublicKey(), sig))
	}
	return endorsements, nil
}

// VerifyEndorsedDocument checks an endorsed document
func VerifyEndorsedDocument(endorsedDoc EndorsedDocument) bool {
	return VerifyEndorsement(endorsedDoc.Document(), endorsedDoc.Endorsement())
}

// VerifyEndorsement checks the signature in an endorsement against a document
func VerifyEndorsement(doc Document, en *Endorsement) bool {
	if doc == nil || en == nil || en.endorser == nil {
		return false
	}
	hash, err := hashDocWithTime(doc, en.Timestamp())
	if err != nil {
		return false
	}

	return en.Endorser().Verify(hash, en.Signature())
}

// Timestamp returns the signature time
func (en *Endorsement) Timestamp() time.Time {
	return en.ts
}

// Endorser returns the endorser's public key
func (en *Endorsement) Endorser() crypto.PublicKey {
	return en.endorser
}

// Signature returns the signature of this endorsement
func (en *Endorsement) Signature() []byte {
	signature := make([]byte, len(en.signature))
	copy(signature, en.signature)

	return signature
}

// Proto converts an endorsement to protobuf message
func (en *Endorsement) Proto() *iotextypes.Endorsement {
	ts := timestamppb.New(en.ts)
	return &iotextypes.Endorsement{
		Timestamp: ts,
		Endorser:  en.endorser.Bytes(),
		Signature: en.Signature(),
	}
}

// LoadProto converts a protobuf message to endorsement
func (en *Endorsement) LoadProto(ePb *iotextypes.Endorsement) (err error) {
	if ePb == nil {
		return errors.New("nil endorsement")
	}
	if err = ePb.Timestamp.CheckValid(); err != nil {
		return err
	}
	en.ts = ePb.Timestamp.AsTime()
	eb := make([]byte, len(ePb.Endorser))
	copy(eb, ePb.Endorser)
	endorser, err := crypto.BytesToPublicKey(eb)
	if err != nil {
		return err
	}
	if endorser == nil || len(endorser.Hash()) == 0 || endorser.Address() == nil {
		return errors.New("invalid endorser public key")
	}
	en.endorser = endorser
	en.signature = make([]byte, len(ePb.Signature))
	copy(en.signature, ePb.Signature)

	return nil
}
