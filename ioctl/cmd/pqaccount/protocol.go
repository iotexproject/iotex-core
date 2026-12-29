// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

// Domain-separation context strings and factory tags (IIP-64 §§5.1, 5.2, 10.1).
const (
	CtxFrameTx = "IoTeX-PQ-FrameTx-v1"
	CtxInit    = "IoTeX-PQ-Init-v1"
	CtxRotate  = "IoTeX-PQ-Rotate-v1"
	CtxRecover = "IoTeX-PQ-Recover-v1"
	CtxERC1271 = "IoTeX-PQ-ERC1271-v1"

	FactorySingleDomain = "IoTeX-PQ-Factory-Single-v1"
	FactoryHybridDomain = "IoTeX-PQ-Factory-Hybrid-v1"

	// CanonicalSingletonRuntimeCodeHashHex is the pinned runtime codehash of the
	// canonical IoTeXPQAccount singleton at 0x4a2959b92EB2C8e0609c0839E92F655D67Cd08b7 (IIP-64 §10.1).
	CanonicalSingletonRuntimeCodeHashHex = "0xd650355a3f6ad5be539786ba74068f4354931472e33bc8ec375fc58979d1b56d"
)

// Canonical Mainnet / Canary Testnet addresses and hashes (IIP-64 §10.1).
var (
	CanonicalAdapterAddr             = common.HexToAddress(pq.PQProofVerifierAdapterAddr)
	CanonicalFrameOpsAddr            = common.HexToAddress(pq.EIP8141FrameOpsAddr)
	CanonicalSingletonAddr           = common.HexToAddress(pq.IoTeXPQAccountSingletonAddr)
	CanonicalFactoryAddr             = common.HexToAddress(pq.IoTeXPQAccountFactoryAddr)
	CanonicalAccountInitCodeHash     = common.HexToHash(pq.CanonicalAccountInitCodeHash)
	CanonicalSingletonRuntimeCodeHsh = common.HexToHash(CanonicalSingletonRuntimeCodeHashHex)
	FrameTxExpiryVerifierAddr        = params.FrameTxExpiryVerifier
	Secp256k1VerifierAddr            = params.Secp256k1VerifierAddress
	DisabledAlgOracleAddr            = common.HexToAddress("0x000000000000000000000000000000000064000c")

	EmptyBytesHash = crypto.Keccak256Hash(nil)
)

// ABIKeySpec matches IoTeXPQAccount.KeySpec in Solidity ABI encoding.
type ABIKeySpec struct {
	AlgID  uint16 `abi:"algID"`
	PubKey []byte `abi:"pubKey"`
}

// KeyHashFromPubKeyHash computes keccak256(uint16_be(algID) || pkHash) (IIP-64 §4.1).
func KeyHashFromPubKeyHash(algID uint16, pkHash common.Hash) common.Hash {
	var buf [34]byte
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], pkHash.Bytes())
	return crypto.Keccak256Hash(buf[:])
}

// KeyHash computes keccak256(uint16_be(algID) || keccak256(pk)).
func KeyHash(algID uint16, pk []byte) common.Hash {
	return KeyHashFromPubKeyHash(algID, crypto.Keccak256Hash(pk))
}

// SingleBundleHash computes the canonical bundleHash for a single-scheme PQ account:
// keccak256(uint16_be(algID) || pkHash || uint16_be(0) || keccak256("")).
func SingleBundleHash(algID uint16, pkHash common.Hash) common.Hash {
	return BundleHash(algID, pkHash, 0, EmptyBytesHash)
}

// BundleHash computes keccak256(uint16_be(id1) || pkHash1 || uint16_be(id2) || pkHash2).
// When id2 == 0 and pkHash2 == (common.Hash{}), EmptyBytesHash is substituted to match
// IoTeXPQAccount._effectiveSecondaryPubKeyHash.
func BundleHash(id1 uint16, pkHash1 common.Hash, id2 uint16, pkHash2 common.Hash) common.Hash {
	if id2 == 0 && pkHash2 == (common.Hash{}) {
		pkHash2 = EmptyBytesHash
	}
	var buf [68]byte
	binary.BigEndian.PutUint16(buf[0:2], id1)
	copy(buf[2:34], pkHash1.Bytes())
	binary.BigEndian.PutUint16(buf[34:36], id2)
	copy(buf[36:68], pkHash2.Bytes())
	return crypto.Keccak256Hash(buf[:])
}

// SingleFactorySalt computes IoTeXPQAccountFactory.singleSalt(algID, pkHash, userSalt).
func SingleFactorySalt(algID uint16, pkHash, userSalt common.Hash) common.Hash {
	buf := make([]byte, 0, len(FactorySingleDomain)+2+32+32)
	buf = append(buf, []byte(FactorySingleDomain)...)
	buf = binary.BigEndian.AppendUint16(buf, algID)
	buf = append(buf, pkHash.Bytes()...)
	buf = append(buf, userSalt.Bytes()...)
	return crypto.Keccak256Hash(buf)
}

// HybridFactorySalt computes IoTeXPQAccountFactory.hybridSalt(...).
func HybridFactorySalt(
	primaryAlgID uint16,
	primaryPkHash common.Hash,
	secondaryAlgID uint16,
	secondaryPkHash common.Hash,
	lockHybridPolicy bool,
	userSalt common.Hash,
) common.Hash {
	var lockByte byte
	if lockHybridPolicy {
		lockByte = 1
	}
	buf := make([]byte, 0, len(FactoryHybridDomain)+2+32+2+32+1+32)
	buf = append(buf, []byte(FactoryHybridDomain)...)
	buf = binary.BigEndian.AppendUint16(buf, primaryAlgID)
	buf = append(buf, primaryPkHash.Bytes()...)
	buf = binary.BigEndian.AppendUint16(buf, secondaryAlgID)
	buf = append(buf, secondaryPkHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = append(buf, userSalt.Bytes()...)
	return crypto.Keccak256Hash(buf)
}

// PredictCreate2Address computes keccak256(0xff || factory || factorySalt || accountInitCodeHash)[12:32].
func PredictCreate2Address(factory common.Address, factorySalt, accountInitCodeHash common.Hash) common.Address {
	return crypto.CreateAddress2(factory, factorySalt, accountInitCodeHash.Bytes())
}

// ParseUserSalt parses a 32-byte salt from either a 0x-prefixed hex string (up to
// 32 bytes, left-padded) or a non-negative base-10 integer string.
func ParseUserSalt(s string) (common.Hash, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return common.Hash{}, nil
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		hexPart := trimmed[2:]
		if len(hexPart) == 0 {
			return common.Hash{}, errors.New("empty hex salt")
		}
		if len(hexPart)%2 == 1 {
			hexPart = "0" + hexPart
		}
		raw, err := decodeHexBytes(hexPart)
		if err != nil {
			return common.Hash{}, fmt.Errorf("invalid hex salt %q: %w", s, err)
		}
		if len(raw) > common.HashLength {
			return common.Hash{}, fmt.Errorf("salt %q exceeds 32 bytes (%d bytes)", s, len(raw))
		}
		return common.BytesToHash(raw), nil
	}
	n, ok := new(big.Int).SetString(trimmed, 10)
	if !ok || n.Sign() < 0 || n.BitLen() > 256 {
		return common.Hash{}, fmt.Errorf("invalid salt %q (expected 0x-prefixed bytes32 hex or uint256 decimal)", s)
	}
	return common.BigToHash(n), nil
}

// InitDigest computes the 32-byte IIP-64 §5.2 "IoTeX-PQ-Init-v1" signing digest.
func InitDigest(chainID uint64, account common.Address, bundleHash common.Hash, lockHybrid bool, keyNonce, deadlineBlock uint64) common.Hash {
	var lockByte byte
	if lockHybrid {
		lockByte = 1
	}
	buf := make([]byte, 0, len(CtxInit)+8+20+32+1+8+8)
	buf = append(buf, []byte(CtxInit)...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, bundleHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = binary.BigEndian.AppendUint64(buf, keyNonce)
	buf = binary.BigEndian.AppendUint64(buf, deadlineBlock)
	return crypto.Keccak256Hash(buf)
}

// RotateDigest computes the 32-byte IIP-64 §5.2 "IoTeX-PQ-Rotate-v1" signing digest.
func RotateDigest(chainID uint64, account common.Address, curBundleHash, newBundleHash common.Hash, lockHybrid bool, keyNonce, deadlineBlock uint64) common.Hash {
	return transitionDigest(CtxRotate, chainID, account, curBundleHash, newBundleHash, lockHybrid, keyNonce, deadlineBlock)
}

// RecoverDigest computes the 32-byte IIP-64 §5.2 "IoTeX-PQ-Recover-v1" signing digest.
func RecoverDigest(chainID uint64, account common.Address, curBundleHash, newBundleHash common.Hash, lockHybrid bool, keyNonce, deadlineBlock uint64) common.Hash {
	return transitionDigest(CtxRecover, chainID, account, curBundleHash, newBundleHash, lockHybrid, keyNonce, deadlineBlock)
}

func transitionDigest(ctxTag string, chainID uint64, account common.Address, curBundleHash, newBundleHash common.Hash, lockHybrid bool, keyNonce, deadlineBlock uint64) common.Hash {
	var lockByte byte
	if lockHybrid {
		lockByte = 1
	}
	buf := make([]byte, 0, len(ctxTag)+8+20+32+32+1+8+8)
	buf = append(buf, []byte(ctxTag)...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, curBundleHash.Bytes()...)
	buf = append(buf, newBundleHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = binary.BigEndian.AppendUint64(buf, keyNonce)
	buf = binary.BigEndian.AppendUint64(buf, deadlineBlock)
	return crypto.Keccak256Hash(buf)
}

// BuildPQProofFrameData encodes a PQProofVerifierAdapter PROOF frame payload:
// key(32) || zeroMsg(32) || uint16_be(algID) || uint16_be(pkLen) || pk || uint32_be(sigLen) || sig.
func BuildPQProofFrameData(algID uint16, pk, sig []byte) []byte {
	key := KeyHash(algID, pk)
	out := make([]byte, 0, 72+len(pk)+len(sig))
	out = append(out, key.Bytes()...)
	out = append(out, make([]byte, 32)...) // resolved to tx.SigHash() by EIP-8141
	out = binary.BigEndian.AppendUint16(out, algID)
	out = binary.BigEndian.AppendUint16(out, uint16(len(pk)))
	out = append(out, pk...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(sig)))
	out = append(out, sig...)
	return out
}

// BuildSecp256k1ProofFramePlaceholder creates a 129-byte 0x81a1 PROOF frame
// payload with claim key populated and 65 zero signature bytes for SigHash calculation.
func BuildSecp256k1ProofFramePlaceholder(signerAddr common.Address) []byte {
	data := make([]byte, 64+65)
	copy(data[:32], types.AddressClaimKey(signerAddr).Bytes())
	return data
}

// FillSecp256k1ProofSignature signs sigHash with ecdsaKey and populates v(1B) || r(32B) || s(32B)
// into an existing 129-byte 0x81a1 PROOF frame payload.
func FillSecp256k1ProofSignature(data []byte, sigHash common.Hash, ecdsaKey *ecdsa.PrivateKey) error {
	if len(data) != 64+65 {
		return fmt.Errorf("invalid 0x81a1 proof frame buffer length %d", len(data))
	}
	sig, err := crypto.Sign(sigHash.Bytes(), ecdsaKey)
	if err != nil {
		return err
	}
	defer clear(sig)
	data[64] = sig[64]
	copy(data[65:129], sig[:64])
	return nil
}

// BuildSetDelegateCalldata builds codeless EIP-7851 SET_DELEGATE calldata: 0xca5eb5e1 || impl(20B).
func BuildSetDelegateCalldata(impl common.Address) []byte {
	out := make([]byte, 0, types.FrameTxSetDelegateDataLength)
	out = append(out, types.FrameTxSetDelegateSelector...)
	out = append(out, impl.Bytes()...)
	return out
}

// SenderCallSpec describes a single ModeSender execution frame in a Type 0x06 FrameTx.
type SenderCallSpec struct {
	Target *common.Address // nil targets tx.Sender itself
	Value  *big.Int
	Data   []byte
	Gas    uint64
}

// FrameAuthSpec specifies how either the sender or an external payer authenticates
// its frames in a Type 0x06 FrameTx.
type FrameAuthSpec struct {
	// Either ECDSAKey != nil (0x81a1 + codeless default VERIFY) OR len(PQKeys) in {1, 2}
	// (PQProofVerifierAdapter + IoTeXPQAccount.validateFrame).
	Addr      common.Address
	ECDSAKey  *ecdsa.PrivateKey
	PQKeys    []*unlockedPQKey
	Adapter   common.Address
	ProofGas  uint64 // optional override per PROOF frame; 0 uses scheme default
	VerifyGas uint64 // optional override for VERIFY frame; 0 uses safe default
}

// FrameTxBuildRequest describes all parameters needed to build and sign a Type 0x06 FrameTx.
type FrameTxBuildRequest struct {
	ChainID              uint64
	Nonce                uint64
	Sender               FrameAuthSpec
	ExternalPayer        *FrameAuthSpec // nil means Sender approves both execution and payment
	ExpiryUnix           uint64         // 0 omits FrameTxExpiryVerifier frame
	Calls                []SenderCallSpec
	AtomicCalls          bool
	MaxFee               *big.Int // optional explicit total MaxFee in wei; if nil, derived from MaxFeePerGas * FrameTxMaxGas
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
	SignFn               pqSignFunc
}

type pendingProofSigner struct {
	frameIdx int
	ecdsaKey *ecdsa.PrivateKey
	pqKey    *unlockedPQKey
}

// BuildAndSignFrameTx constructs, signs, verifies-before-release, and RLP-encodes
// a canonical EIP-8141 Type 0x06 FrameTx (`0x06 || rlp(...)`).
func BuildAndSignFrameTx(req FrameTxBuildRequest) (*types.Transaction, []byte, common.Hash, error) {
	if req.ChainID == 0 {
		return nil, nil, common.Hash{}, errors.New("chain ID must be non-zero")
	}
	if req.Sender.Addr == (common.Address{}) {
		return nil, nil, common.Hash{}, errors.New("sender address must be non-zero")
	}
	if len(req.Calls) == 0 {
		return nil, nil, common.Hash{}, errors.New("at least one SENDER execution frame is required")
	}
	if req.ExternalPayer != nil && req.ExternalPayer.Addr == req.Sender.Addr {
		return nil, nil, common.Hash{}, errors.New("external payer address matches sender; omit external payer flags for self-paying transactions")
	}

	accountABI := pq.IoTeXPQAccountABI()
	var (
		frames        []types.Frame
		proofSigners  []pendingProofSigner
		verifyFrames  []types.Frame
		secpTarget    = Secp256k1VerifierAddr
		expiryTarget  = FrameTxExpiryVerifierAddr
		senderAdapter = req.Sender.Adapter
	)
	if senderAdapter == (common.Address{}) {
		senderAdapter = CanonicalAdapterAddr
	}

	addAuthFrames := func(auth FrameAuthSpec, isSender bool, scope uint64) error {
		adapter := auth.Adapter
		if adapter == (common.Address{}) {
			adapter = CanonicalAdapterAddr
		}
		var targetPtr *common.Address
		if !isSender {
			addrCopy := auth.Addr
			targetPtr = &addrCopy
		}

		if auth.ECDSAKey != nil {
			if len(auth.PQKeys) > 0 {
				return errors.New("ambiguous frame auth: both ECDSA and PQ keys supplied")
			}
			pGas := auth.ProofGas
			if pGas == 0 {
				pGas = 15_000
			}
			vGas := auth.VerifyGas
			if vGas == 0 {
				vGas = 25_000
			}
			idx := len(frames)
			frames = append(frames, types.Frame{
				Mode:      types.ModeProof,
				Target:    &secpTarget,
				GasLimits: types.Limits{Execution: pGas},
				Value:     new(uint256.Int),
				Data:      BuildSecp256k1ProofFramePlaceholder(auth.Addr),
			})
			proofSigners = append(proofSigners, pendingProofSigner{
				frameIdx: idx,
				ecdsaKey: auth.ECDSAKey,
			})
			verifyFrames = append(verifyFrames, types.Frame{
				Mode:      types.ModeVerify,
				Target:    targetPtr,
				Flags:     scope,
				GasLimits: types.Limits{Execution: vGas},
				Value:     new(uint256.Int),
			})
			return nil
		}

		if len(auth.PQKeys) == 0 || len(auth.PQKeys) > 2 {
			return fmt.Errorf("expected 1 or 2 PQ keys for %s, got %d", auth.Addr.Hex(), len(auth.PQKeys))
		}
		adapterCopy := adapter
		for _, k := range auth.PQKeys {
			pGas := auth.ProofGas
			if pGas == 0 {
				pGas = k.Spec.ProofFrameGas
			}
			idx := len(frames)
			frames = append(frames, types.Frame{
				Mode:      types.ModeProof,
				Target:    &adapterCopy,
				GasLimits: types.Limits{Execution: pGas},
				Value:     new(uint256.Int),
				Data:      BuildPQProofFrameData(k.Spec.AlgID, k.PubBytes, make([]byte, k.Spec.SignatureSize)),
			})
			proofSigners = append(proofSigners, pendingProofSigner{
				frameIdx: idx,
				pqKey:    k,
			})
		}
		vGas := auth.VerifyGas
		if vGas == 0 {
			vGas = 150_000
			if len(auth.PQKeys) == 2 {
				vGas = 200_000
			}
		}
		validateData, err := accountABI.Pack("validateFrame", uint8(scope))
		if err != nil {
			return fmt.Errorf("failed to pack validateFrame: %w", err)
		}
		verifyFrames = append(verifyFrames, types.Frame{
			Mode:      types.ModeVerify,
			Target:    targetPtr,
			Flags:     scope,
			GasLimits: types.Limits{Execution: vGas},
			Value:     new(uint256.Int),
			Data:      validateData,
		})
		return nil
	}

	senderScope := types.ApproveExecutionAndPayment
	if req.ExternalPayer != nil {
		senderScope = types.ApproveExecution
	}
	if err := addAuthFrames(req.Sender, true, senderScope); err != nil {
		return nil, nil, common.Hash{}, err
	}
	if req.ExternalPayer != nil {
		if err := addAuthFrames(*req.ExternalPayer, false, types.ApprovePayment); err != nil {
			return nil, nil, common.Hash{}, err
		}
	}

	// Optional EIP-8141 FrameTxExpiryVerifier frame (must sit in VERIFY prefix before SENDER frames).
	if req.ExpiryUnix > 0 {
		var expBuf [8]byte
		binary.BigEndian.PutUint64(expBuf[:], req.ExpiryUnix)
		verifyFrames = append(verifyFrames, types.Frame{
			Mode:      types.ModeVerify,
			Target:    &expiryTarget,
			Flags:     0,
			GasLimits: types.Limits{Execution: 50_000},
			Value:     new(uint256.Int),
			Data:      expBuf[:],
		})
	}

	frames = append(frames, verifyFrames...)

	for i, c := range req.Calls {
		val := new(uint256.Int)
		if c.Value != nil && c.Value.Sign() > 0 {
			var overflow bool
			val, overflow = uint256.FromBig(c.Value)
			if overflow {
				return nil, nil, common.Hash{}, errors.New("call value overflows uint256")
			}
		}
		execGas := c.Gas
		if execGas == 0 {
			execGas = 100_000
			if len(c.Data) > 0 {
				execGas = 500_000
			}
		}
		var flags uint64
		// EIP-8141 rule: AtomicBatchFlag links frame i to frame i+1 and MUST NOT be set on the last frame.
		if req.AtomicCalls && len(req.Calls) > 1 && i < len(req.Calls)-1 {
			flags = types.AtomicBatchFlag
		}
		var targetPtr *common.Address
		if c.Target != nil {
			tCopy := *c.Target
			targetPtr = &tCopy
		}
		frames = append(frames, types.Frame{
			Mode:      types.ModeSender,
			Flags:     flags,
			Target:    targetPtr,
			GasLimits: types.Limits{Execution: execGas},
			Value:     val,
			Data:      common.CopyBytes(c.Data),
		})
	}

	tipPerGas := req.MaxPriorityFeePerGas
	if tipPerGas == nil {
		tipPerGas = big.NewInt(1_000_000_000) // 1 Gwei default tip
	}
	tipU256, overflow := uint256.FromBig(tipPerGas)
	if overflow {
		return nil, nil, common.Hash{}, errors.New("max priority fee overflows uint256")
	}

	var maxFeeBig *big.Int
	if req.MaxFee != nil {
		maxFeeBig = new(big.Int).Set(req.MaxFee)
	} else {
		feePerGas := req.MaxFeePerGas
		if feePerGas == nil {
			feePerGas = big.NewInt(1_000_000_000_000) // 1 Qev (1000 Gwei) IoTeX default
		}
		if feePerGas.Cmp(tipPerGas) < 0 {
			feePerGas = new(big.Int).Set(tipPerGas)
		}
		maxGasStateless, err := types.FrameTxMaxGas(frames, req.Sender.Addr)
		if err != nil {
			return nil, nil, common.Hash{}, fmt.Errorf("failed to compute FrameTx max gas: %w", err)
		}
		maxFeeBig = new(big.Int).Mul(feePerGas, new(big.Int).SetUint64(maxGasStateless))
	}
	maxFeeU256, overflow := uint256.FromBig(maxFeeBig)
	if overflow {
		return nil, nil, common.Hash{}, errors.New("total MaxFee overflows uint256")
	}

	ftx := &types.FrameTx{
		ChainID: uint256.NewInt(req.ChainID),
		Nonce:   req.Nonce,
		Sender:  req.Sender.Addr,
		Frames:  frames,
		Fees: types.Fees{
			MaxFee:               maxFeeU256,
			MaxPriorityFeePerGas: tipU256,
		},
	}

	sigHash := ftx.SigHash()
	for _, ps := range proofSigners {
		if ps.ecdsaKey != nil {
			if err := FillSecp256k1ProofSignature(ftx.Frames[ps.frameIdx].Data, sigHash, ps.ecdsaKey); err != nil {
				return nil, nil, common.Hash{}, fmt.Errorf("failed to sign 0x81a1 PROOF frame %d: %w", ps.frameIdx, err)
			}
			continue
		}
		sig, err := signAndVerify(req.SignFn, ps.pqKey.Spec, ps.pqKey.PrivBytes, ps.pqKey.PubBytes, sigHash.Bytes(), []byte(CtxFrameTx))
		if err != nil {
			return nil, nil, common.Hash{}, fmt.Errorf("failed to sign PQ PROOF frame %d: %w", ps.frameIdx, err)
		}
		ftx.Frames[ps.frameIdx].Data = BuildPQProofFrameData(ps.pqKey.Spec.AlgID, ps.pqKey.PubBytes, sig)
	}

	if got := ftx.SigHash(); got != sigHash {
		return nil, nil, common.Hash{}, errors.New("internal error: FrameTx SigHash mutated after populating proof bytes")
	}
	if err := ftx.ValidateStatic(); err != nil {
		return nil, nil, common.Hash{}, fmt.Errorf("FrameTx static validation failed: %w", err)
	}

	ethTx := types.NewTx(ftx)
	rawBytes, err := ethTx.MarshalBinary()
	if err != nil {
		return nil, nil, common.Hash{}, fmt.Errorf("failed to encode Type 0x06 FrameTx: %w", err)
	}
	return ethTx, rawBytes, sigHash, nil
}

// BuildAndSignEIP1559Tx builds and signs an EIP-1559 Type 0x02 transaction with an ECDSA sponsor key.
func BuildAndSignEIP1559Tx(
	chainID uint64,
	nonce uint64,
	to common.Address,
	value *big.Int,
	gasLimit uint64,
	maxFeePerGas *big.Int,
	maxPriorityFeePerGas *big.Int,
	data []byte,
	signerKey *ecdsa.PrivateKey,
) (*types.Transaction, []byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if maxPriorityFeePerGas == nil {
		maxPriorityFeePerGas = big.NewInt(1_000_000_000)
	}
	if maxFeePerGas == nil {
		maxFeePerGas = big.NewInt(1_000_000_000_000)
	}
	if maxFeePerGas.Cmp(maxPriorityFeePerGas) < 0 {
		maxFeePerGas = new(big.Int).Set(maxPriorityFeePerGas)
	}
	if floorGas, err := action.FloorDataGas(data); err == nil {
		minExec := floorGas + 1_500_000
		if gasLimit < minExec {
			gasLimit = minExec
		}
	}
	cid := new(big.Int).SetUint64(chainID)
	inner := &types.DynamicFeeTx{
		ChainID:   cid,
		Nonce:     nonce,
		GasTipCap: maxPriorityFeePerGas,
		GasFeeCap: maxFeePerGas,
		Gas:       gasLimit,
		To:        &to,
		Value:     value,
		Data:      common.CopyBytes(data),
	}
	signedTx, err := types.SignNewTx(signerKey, types.NewLondonSigner(cid), inner)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to sign EIP-1559 transaction: %w", err)
	}
	raw, err := signedTx.MarshalBinary()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encode EIP-1559 transaction: %w", err)
	}
	return signedTx, raw, nil
}
