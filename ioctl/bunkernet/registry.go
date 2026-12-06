// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// PublishCipherParams configures registering a new scheme in CipherRegistry (0x670001).
type PublishCipherParams struct {
	Code           []byte
	WitnessMode    string
	PubKeyMinBytes uint32
	PubKeyMaxBytes uint32
	SigMaxBytes    uint32
	MaxVerifyGas   uint64
	CorpusURI      string
	DepositRau     *big.Int
	PubKey         []byte
	SigA           []byte
	SigB           []byte
	Digest         []byte
	Offline        bool
}

// PublishCipherResult summarizes the registration call and assigned schemeId.
type PublishCipherResult struct {
	SchemeID              uint16        `json:"schemeId,omitempty"`
	Kind                  string        `json:"kind"`
	CodeHash              string        `json:"codeHash"`
	ModuleBytes           int           `json:"moduleBytes"`
	PubKeyMinBytes        uint32        `json:"pubKeyMinBytes"`
	PubKeyMaxBytes        uint32        `json:"pubKeyMaxBytes"`
	SigMaxBytes           uint32        `json:"sigMaxBytes"`
	MaxVerifyGas          uint64        `json:"maxVerifyGas"`
	CorpusURI             string        `json:"corpusUri,omitempty"`
	SelfTestStatus        string        `json:"selfTestStatus,omitempty"`
	TxHash                string        `json:"txHash,omitempty"`
	Action                ActionPayload `json:"action"`
	SchemeRegisteredEvent bool          `json:"schemeRegisteredEvent,omitempty"`
}

// PublishCipher validates module parameters, runs optional local pre-flight checks, and calls registerArenaScheme on 0x670001.
func PublishCipher(p PublishCipherParams, client Client) (*PublishCipherResult, error) {
	if err := rv64im.ValidateCode(p.Code); err != nil {
		return nil, fmt.Errorf("invalid RV64IM module: %w", err)
	}
	if p.DepositRau != nil && p.DepositRau.Sign() != 0 {
		return nil, fmt.Errorf("CipherRegistry.registerArenaScheme (0x670001) is nonpayable (deposit must be 0 IOTX); stake bounty principal in 'ioctl bunkernet create-vault' (0x670002)")
	}
	kind, _, err := ParseWitnessMode(p.WitnessMode)
	if err != nil {
		return nil, err
	}
	if len(p.CorpusURI) > 4096 {
		return nil, fmt.Errorf("corpus URI exceeds 4096 bytes")
	}

	maxGas := p.MaxVerifyGas
	if maxGas == 0 {
		maxGas = rv64im.MaxVerifyGasMainnet
	}
	setupGas := rv64im.SetupGas(len(p.Code), rv64im.MaxSandboxInputBytes)
	if maxGas < setupGas {
		return nil, fmt.Errorf("--max-gas %d is below minimum module setup gas %d", maxGas, setupGas)
	}

	pkMin, pkMax, sigMax := p.PubKeyMinBytes, p.PubKeyMaxBytes, p.SigMaxBytes
	if kind == bn.Signature {
		if pkMin == 0 || pkMin > pkMax || sigMax == 0 || uint64(pkMax)+uint64(sigMax)+64 > rv64im.MaxSandboxInputBytes {
			return nil, fmt.Errorf("invalid signature bounds (pkMin=%d, pkMax=%d, sigMax=%d; max pkMax+sigMax+64=%d)",
				pkMin, pkMax, sigMax, rv64im.MaxSandboxInputBytes)
		}
	} else if pkMin != 0 || pkMax != 0 || sigMax != 0 {
		return nil, fmt.Errorf("hash schemes must use pubKeyMinBytes=0, pubKeyMaxBytes=0, sigMaxBytes=0")
	}

	res := &PublishCipherResult{
		Kind:           SchemeKindName(kind),
		CodeHash:       crypto.Keccak256Hash(p.Code).Hex(),
		ModuleBytes:    len(p.Code),
		PubKeyMinBytes: pkMin,
		PubKeyMaxBytes: pkMax,
		SigMaxBytes:    sigMax,
		MaxVerifyGas:   maxGas,
		CorpusURI:      p.CorpusURI,
	}

	if kind == bn.Signature && len(p.PubKey) > 0 && len(p.SigA) > 0 && len(p.Digest) == 32 {
		if len(p.PubKey) < int(pkMin) || len(p.PubKey) > int(pkMax) || len(p.SigA) > int(sigMax) {
			return nil, fmt.Errorf("pre-flight pubkey/sig size does not match declared bounds")
		}
		st, err := RunSandboxTest(SandboxTestParams{
			Code:        p.Code,
			WitnessMode: p.WitnessMode,
			Digest:      p.Digest,
			PubKey:      p.PubKey,
			Sig:         p.SigA,
			MaxGas:      maxGas,
			Local:       true,
		}, nil)
		if err != nil {
			return nil, err
		}
		res.SelfTestStatus = st.Status
		if st.Status != "SELF_TEST_READY" {
			return nil, fmt.Errorf("pre-flight sandbox self-test failed; aborting publish-cipher")
		}
	}

	calldata, err := bn.PackRegistryCall("registerArenaScheme", uint8(kind), p.Code, pkMin, pkMax, sigMax, maxGas, p.CorpusURI)
	if err != nil {
		return nil, fmt.Errorf("encode registerArenaScheme: %w", err)
	}
	res.Action = buildActionPayload(bn.AddrCipherRegistry, "registerArenaScheme", big.NewInt(0), calldata, p.Offline)
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}

	txRes, err := client.SendExecution(bn.AddrCipherRegistry, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		res.SchemeID, res.SchemeRegisteredEvent = decodeRegisteredSchemeID(txRes)
	}
	return res, nil
}

func decodeRegisteredSchemeID(tx *TxResult) (uint16, bool) {
	if tx == nil {
		return 0, false
	}
	if len(tx.ReturnData) > 0 {
		if vals, err := bn.RegistryABI.Methods["registerArenaScheme"].Outputs.Unpack(tx.ReturnData); err == nil && len(vals) == 1 {
			if id, ok := vals[0].(uint16); ok {
				return id, true
			}
		}
	}
	sigTopic := crypto.Keccak256Hash([]byte("SchemeRegistered(uint16,uint8,uint8,bytes32,address)"))
	for _, lg := range tx.Logs {
		if lg.Address == bn.AddrCipherRegistry && len(lg.Topics) >= 2 && lg.Topics[0] == sigTopic {
			return uint16(new(big.Int).SetBytes(lg.Topics[1][:]).Uint64()), true
		}
	}
	return 0, false
}

// String renders PublishCipherResult for terminal display.
func (r *PublishCipherResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Publish Cipher (%s)\n", r.Kind)
	fmt.Fprintf(&sb, "  Contract : %s (%s)\n", r.Action.ContractEVM, r.Action.ContractIoTeX)
	fmt.Fprintf(&sb, "  Method   : %s\n", r.Action.Method)
	fmt.Fprintf(&sb, "  CodeHash : %s (%d bytes)\n", r.CodeHash, r.ModuleBytes)
	fmt.Fprintf(&sb, "  Bounds   : pk=[%d..%d] sig<=%d maxGas=%d\n", r.PubKeyMinBytes, r.PubKeyMaxBytes, r.SigMaxBytes, r.MaxVerifyGas)
	if r.SelfTestStatus != "" {
		fmt.Fprintf(&sb, "  PreFlight: %s\n", r.SelfTestStatus)
	}
	if r.SchemeID != 0 {
		fmt.Fprintf(&sb, "  SchemeID : %d (0x%04x)\n", r.SchemeID, r.SchemeID)
	}
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash   : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// ParseSchemeID parses decimal or 0x-prefixed hex scheme IDs.
func ParseSchemeID(raw string) (uint16, error) {
	v, err := parseUintAuto(raw, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid scheme ID %q: %w", raw, err)
	}
	return uint16(v), nil
}

// Unused import guard for common in registry.go when referenced via types.
var _ = common.Address{}
