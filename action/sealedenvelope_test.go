package action

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

const (
	_publicKey = "04403d3c0dbd3270ddfc248c3df1f9aafd60f1d8e7456961c9ef262" +
		"92262cc68f0ea9690263bef9e197a38f06026814fc70912c2b98d2e90a68f8ddc5328180a01"
	_evmNetworkID uint32 = 4689
)

var (
	_signByte    = []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
	_validSig, _ = hex.DecodeString("15e73ad521ec9e06600c59e49b127c9dee114ad64fb2fcbe5e0d9f4c8d2b766e73d708cca1dc050dd27b20f2ee607f30428bf035f45d4da8ec2fb04a90c2c30901")
)

func TestSealedEnvelope_Basic(t *testing.T) {
	req := require.New(t)
	for _, v := range []struct {
		id   uint32
		hash string
	}{
		{0, "322884fb04663019be6fb461d9453827487eafdd57b4de3bd89a7d77c9bf8395"},
		{1, "80af7840d73772d3022d8bdc46278fb755352e5e9d5f2a1f12ee7ec4f1ea98e9"},
	} {
		se, err := createSealedEnvelope(v.id)
		req.NoError(err)
		rHash, err := se.Hash()
		req.NoError(err)
		req.Equal(v.id, se.ChainID())
		req.Equal(v.hash, hex.EncodeToString(rHash[:]))
		req.Equal(_publicKey, se.SrcPubkey().HexString())
		req.Equal(_signByte, se.Signature())
		req.Zero(se.Encoding())

		var se1 SealedEnvelope
		se.signature = _validSig
		req.NoError(se1.loadProto(se.Proto(), _evmNetworkID))
		req.Equal(se.Envelope, se1.Envelope)
	}
}

func TestSealedEnvelope_InvalidType(t *testing.T) {
	require := require.New(t)
	candidates := state.CandidateList{}
	r := NewPutPollResult(10001, candidates)

	elp := (&EnvelopeBuilder{}).SetNonce(1).SetAction(r).
		SetGasLimit(100000).Build()
	selp := FakeSeal(elp, identityset.PrivateKey(27).PublicKey())
	selp.encoding = iotextypes.Encoding_ETHEREUM_EIP155
	hash1, err := selp.envelopeHash()
	require.Equal(hash1, hash.ZeroHash256)
	require.Contains(err.Error(), "invalid action type")
}

func TestSealedEnvelope_Actions(t *testing.T) {
	require := require.New(t)

	createStake, err := NewCreateStake(_addr2, "100", uint32(10000), true, _payload)
	require.NoError(err)

	depositToStake, err := NewDepositToStake(2, big.NewInt(10).String(), _payload)
	require.NoError(err)

	changeCandidate := NewChangeCandidate(_candidate1Name, 2, _payload)
	unstake := NewUnstake(2, _payload)
	withdrawStake := NewWithdrawStake(2, _payload)
	restake := NewRestake(_index, _duration, _autoStake, _payload)

	transferStake, err := NewTransferStake(_cand1Addr, 2, _payload)
	require.NoError(err)

	candidateRegister, err := NewCandidateRegister(_candidate1Name, _cand1Addr, _cand1Addr, _cand1Addr, big.NewInt(10).String(), 91, true, _payload)
	require.NoError(err)

	candidateUpdate, err := NewCandidateUpdate(_candidate1Name, _cand1Addr, _cand1Addr)
	require.NoError(err)

	tests := []actionPayload{
		createStake,
		depositToStake,
		changeCandidate,
		unstake,
		withdrawStake,
		restake,
		transferStake,
		candidateRegister,
		candidateUpdate,
	}

	for _, test := range tests {
		bd := &EnvelopeBuilder{}
		elp := bd.SetNonce(1).
			SetAction(test).
			SetGasLimit(100000).Build()
		selp := FakeSeal(elp, identityset.PrivateKey(27).PublicKey())
		rlp, err := selp.ToEthTx()
		require.NoError(err)

		require.Equal(elp.Nonce(), rlp.Nonce())
		require.Equal(elp.GasPrice(), rlp.GasPrice())
		require.Equal(elp.Gas(), rlp.Gas())
	}
}

func TestSealedEnvelope_Proto(t *testing.T) {
	req := require.New(t)
	se, err := createSealedEnvelope(0)
	req.NoError(err)
	tsf, ok := se.Envelope.Action().(*Transfer)
	req.True(ok)
	proto := se.Proto()
	ac := &iotextypes.Action{
		Core:         se.Envelope.Proto(),
		SenderPubKey: se.srcPubkey.Bytes(),
		Signature:    se.signature,
	}
	req.Equal(ac, proto)

	se2 := &SealedEnvelope{}
	for _, v := range []struct {
		encoding iotextypes.Encoding
		sig      []byte
		err      string
	}{
		{0, _signByte, "invalid signature length ="},
		{iotextypes.Encoding_ETHEREUM_UNPROTECTED + 1, _validSig, "unknown encoding type"},
	} {
		se.encoding = v.encoding
		se.signature = v.sig
		req.Contains(se2.loadProto(se.Proto(), _evmNetworkID).Error(), v.err)
	}

	// IOTEX_PROTOBUF encoding does not bind the sender to the signature at
	// deserialization, so a fixed pubkey/signature pair still round-trips.
	se, err = createSealedEnvelope(0)
	req.NoError(err)
	se.signature = _validSig
	se.encoding = iotextypes.Encoding_IOTEX_PROTOBUF
	req.NoError(se2.loadProto(se.Proto(), _evmNetworkID))
	h, _ := se.Hash()
	req.Equal("0562e100b057804ee3cb4fa906a897852aa8075013a02ef1e229360f1e5ee339", hex.EncodeToString(h[:]))
	se.SenderAddress()
	_, _ = se2.Hash()
	se2.SenderAddress()
	req.Equal(se, se2)
	tsf2, ok := se2.Envelope.Action().(*Transfer)
	req.True(ok)
	req.Equal(tsf, tsf2)

	// ETHEREUM_EIP155 encoding binds the sender to the signature: SenderPubKey
	// must be recoverable from the signature, so sign with a real key.
	sk := identityset.PrivateKey(0)
	se, err = createSealedEnvelope(0)
	req.NoError(err)
	se.srcPubkey = sk.PublicKey()
	se.encoding = iotextypes.Encoding_ETHEREUM_EIP155
	se.evmNetworkID = _evmNetworkID
	ethTx, err := se.Envelope.ToEthTx()
	req.NoError(err)
	ethSigner, err := NewEthSigner(iotextypes.Encoding_ETHEREUM_EIP155, _evmNetworkID)
	req.NoError(err)
	ethSig, err := sk.Sign(ethSigner.Hash(ethTx).Bytes())
	req.NoError(err)
	se.signature = ethSig
	req.NoError(se2.loadProto(se.Proto(), _evmNetworkID))
	h, _ = se.Hash()
	h2, _ := se2.Hash()
	req.Equal(h, h2)
	se.SenderAddress()
	se2.SenderAddress()
	req.Equal(se, se2)
	tsf2, ok = se2.Envelope.Action().(*Transfer)
	req.True(ok)
	req.Equal(tsf, tsf2)
}

func TestSealedEnvelope_EthereumSenderConsistency(t *testing.T) {
	for _, encoding := range []iotextypes.Encoding{
		iotextypes.Encoding_ETHEREUM_EIP155,
		iotextypes.Encoding_ETHEREUM_UNPROTECTED,
	} {
		t.Run(encoding.String(), func(t *testing.T) {
			req := require.New(t)
			sk := identityset.PrivateKey(0)
			se, err := createSealedEnvelope(0)
			req.NoError(err)
			se.srcPubkey = sk.PublicKey()
			se.encoding = encoding
			se.evmNetworkID = _evmNetworkID

			ethTx, err := se.Envelope.ToEthTx()
			req.NoError(err)
			signer, err := NewEthSigner(encoding, _evmNetworkID)
			req.NoError(err)
			se.signature, err = sk.Sign(signer.Hash(ethTx).Bytes())
			req.NoError(err)

			req.NoError((&SealedEnvelope{}).loadProto(se.Proto(), _evmNetworkID))

			mismatched := se.Proto()
			mismatched.SenderPubKey = identityset.PrivateKey(1).PublicKey().Bytes()
			req.ErrorIs((&SealedEnvelope{}).loadProto(mismatched, _evmNetworkID), ErrInvalidSender)
		})
	}
}

func createSealedEnvelope(chainID uint32) (*SealedEnvelope, error) {
	evlp, _ := createEnvelope(chainID)
	cPubKey, err := crypto.HexStringToPublicKey(_publicKey)
	se := &SealedEnvelope{}
	se.Envelope = evlp
	se.srcPubkey = cPubKey
	se.signature = _signByte
	return se, err
}

// Copies may share immutable cached values, but reloading one must not change
// the other's caches. Both cold and populated caches must support value copies.
func TestSealedEnvelopeCopyCaches(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%t", warm), func(t *testing.T) {
			req := require.New(t)
			original, err := createSealedEnvelope(0)
			req.NoError(err)
			wantHash, err := original.calcHash()
			req.NoError(err)
			wantAddress := original.SrcPubkey().Address()
			if warm {
				_, err = original.Hash()
				req.NoError(err)
				original.SenderAddress()
			}
			copied := *original
			gotHash, err := copied.Hash()
			req.NoError(err)
			req.Equal(wantHash, gotHash)
			req.Equal(wantAddress, copied.SenderAddress())

			replacement, err := createSealedEnvelope(1)
			req.NoError(err)
			replacement.srcPubkey = identityset.PrivateKey(1).PublicKey()
			replacement.signature = _validSig
			req.NoError(copied.loadProto(replacement.Proto(), _evmNetworkID))
			replacementHash, err := replacement.Hash()
			req.NoError(err)
			gotHash, err = copied.Hash()
			req.NoError(err)
			req.Equal(replacementHash, gotHash)
			req.NotEqual(wantHash, gotHash)
			req.Equal(replacement.SenderAddress(), copied.SenderAddress())
			req.NotEqual(wantAddress, copied.SenderAddress())
			gotHash, err = original.Hash()
			req.NoError(err)
			req.Equal(wantHash, gotHash)
			req.Equal(wantAddress, original.SenderAddress())
		})
	}
}

func TestSealedEnvelopeSenderAddressNilPubkey(t *testing.T) {
	req := require.New(t)
	selp := &SealedEnvelope{}
	req.Nil(selp.SrcPubkey())
	req.Nil(selp.SenderAddress())
}
