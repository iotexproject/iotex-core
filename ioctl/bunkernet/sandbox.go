// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// SandboxTestParams configures a local, RPC, or offline RV64IM sandbox self-test.
type SandboxTestParams struct {
	Code        []byte
	WitnessMode string
	Digest      []byte
	PubKey      []byte
	Sig         []byte
	HashInput   []byte
	MaxGas      uint64
	Local       bool
	Offline     bool
}

// SandboxCheck records the outcome of one sandbox execution check.
type SandboxCheck struct {
	Name          string `json:"name"`
	Success       bool   `json:"success"`
	Valid         bool   `json:"valid"`
	ExpectedValid bool   `json:"expectedValid"`
	Passed        bool   `json:"passed"`
	GasUsed       uint64 `json:"gasUsed"`
	RemainingGas  uint64 `json:"remainingGas"`
	Output        string `json:"output,omitempty"`
	Error         string `json:"error,omitempty"`
}

// SandboxTestReport summarizes the positive and bit-flipped negative self-test checks.
type SandboxTestReport struct {
	Mode         string          `json:"mode"`
	Execution    string          `json:"execution"`
	CodeHash     string          `json:"codeHash"`
	ModuleBytes  int             `json:"moduleBytes"`
	GasLimit     uint64          `json:"gasLimit"`
	GasUsed      uint64          `json:"gasUsed"`
	RemainingGas uint64          `json:"remainingGas"`
	Status       string          `json:"status"`
	Checks       []SandboxCheck  `json:"checks"`
	OfflineCalls []ActionPayload `json:"offlineCalls,omitempty"`
}

type sandboxCase struct {
	name          string
	frame         []byte
	expectedValid bool
	checkDiffFrom string
}

// RunSandboxTest executes positive and 1-bit-flipped negative tests locally, via 0x67000C RPC, or builds offline calldata.
func RunSandboxTest(p SandboxTestParams, client Client) (*SandboxTestReport, error) {
	if err := rv64im.ValidateCode(p.Code); err != nil {
		return nil, fmt.Errorf("invalid RV64IM module (%d bytes): %w", len(p.Code), err)
	}
	gasLimit := p.MaxGas
	if gasLimit == 0 {
		gasLimit = rv64im.MaxVerifyGasMainnet
	}
	kind, _, err := ParseWitnessMode(p.WitnessMode)
	if err != nil {
		return nil, err
	}

	cases, modeLabel, err := buildSandboxCases(kind, p)
	if err != nil {
		return nil, err
	}

	execMode := "rpc"
	if p.Offline {
		execMode = "offline"
	} else if p.Local {
		execMode = "local"
	}

	report := &SandboxTestReport{
		Mode:        modeLabel,
		Execution:   execMode,
		CodeHash:    crypto.Keccak256Hash(p.Code).Hex(),
		ModuleBytes: len(p.Code),
		GasLimit:    gasLimit,
	}

	if p.Offline {
		report.Status = "OFFLINE_CALLDATA"
		for _, tc := range cases {
			calldata, err := bn.PackSandboxCall("execute", p.Code, tc.frame, gasLimit)
			if err != nil {
				return nil, fmt.Errorf("pack sandbox calldata (%s): %w", tc.name, err)
			}
			payload := buildActionPayload(bn.AddrSandbox, "execute:"+tc.name, big.NewInt(0), calldata, true)
			report.OfflineCalls = append(report.OfflineCalls, payload)
		}
		return report, nil
	}

	if !p.Local && client == nil {
		return nil, fmt.Errorf("RPC client is required unless --local or --offline is set")
	}

	outputs := make(map[string][32]byte, len(cases))
	allPassed := true
	for i, tc := range cases {
		res, err := invokeSandboxOnce(p.Local, client, p.Code, tc.frame, gasLimit)
		chk := SandboxCheck{
			Name:          tc.name,
			Success:       res.Success,
			Valid:         res.Valid,
			ExpectedValid: tc.expectedValid,
			GasUsed:       res.GasUsed,
		}
		if res.GasUsed <= gasLimit {
			chk.RemainingGas = gasLimit - res.GasUsed
		}
		if res.Output != ([32]byte{}) {
			chk.Output = EncodeHex(res.Output[:])
		}
		if err != nil {
			chk.Error = err.Error()
		} else if res.Trap != nil {
			chk.Error = res.Trap.Error()
		}
		outputs[tc.name] = res.Output

		if err == nil && res.Success && res.GasUsed <= gasLimit && res.Valid == tc.expectedValid {
			if tc.checkDiffFrom != "" {
				chk.Passed = outputs[tc.checkDiffFrom] != res.Output
				if !chk.Passed {
					chk.Error = fmt.Sprintf("1-bit flipped input produced identical output to %s", tc.checkDiffFrom)
				}
			} else {
				chk.Passed = true
			}
		}
		if !chk.Passed {
			allPassed = false
		}
		if i == 0 {
			report.GasUsed = res.GasUsed
			report.RemainingGas = chk.RemainingGas
		}
		report.Checks = append(report.Checks, chk)
	}

	if allPassed {
		report.Status = "SELF_TEST_READY"
	} else {
		report.Status = "SELF_TEST_FAILED"
	}
	return report, nil
}

func buildSandboxCases(kind bn.SchemeKind, p SandboxTestParams) ([]sandboxCase, string, error) {
	if kind == bn.Hash {
		if len(p.HashInput) < 1 || len(p.HashInput) > 4096 {
			return nil, "", fmt.Errorf("hash input must be 1..4096 bytes (got %d)", len(p.HashInput))
		}
		posFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, p.HashInput, nil)
		if err != nil {
			return nil, "", err
		}
		flipped := bytes.Clone(p.HashInput)
		flipped[0] ^= 1
		negFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, flipped, nil)
		if err != nil {
			return nil, "", err
		}
		return []sandboxCase{
			{name: "positive_hash", frame: posFrame, expectedValid: true},
			{name: "negative_1bit_flipped_input", frame: negFrame, expectedValid: true, checkDiffFrom: "positive_hash"},
		}, "hash", nil
	}

	if len(p.Digest) != 32 {
		return nil, "", fmt.Errorf("signature verify requires a 32-byte --digest (got %d bytes)", len(p.Digest))
	}
	if len(p.PubKey) == 0 {
		return nil, "", fmt.Errorf("--pubkey is required for signature verification")
	}
	if len(p.Sig) == 0 {
		return nil, "", fmt.Errorf("--sig is required for signature verification")
	}

	posFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, p.PubKey, p.Digest, p.Sig)
	if err != nil {
		return nil, "", err
	}
	flippedDigest := bytes.Clone(p.Digest)
	flippedDigest[0] ^= 1
	negDigestFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, p.PubKey, flippedDigest, p.Sig)
	if err != nil {
		return nil, "", err
	}
	flippedSig := bytes.Clone(p.Sig)
	flippedSig[0] ^= 1
	negSigFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, p.PubKey, p.Digest, flippedSig)
	if err != nil {
		return nil, "", err
	}

	return []sandboxCase{
		{name: "positive_verify", frame: posFrame, expectedValid: true},
		{name: "negative_1bit_flipped_digest", frame: negDigestFrame, expectedValid: false},
		{name: "negative_1bit_flipped_sig", frame: negSigFrame, expectedValid: false},
	}, "signature", nil
}

func invokeSandboxOnce(local bool, client Client, code, frame []byte, gasLimit uint64) (rv64im.Result, error) {
	if local {
		return rv64im.Execute(code, frame, gasLimit), nil
	}
	calldata, err := bn.PackSandboxCall("execute", code, frame, gasLimit)
	if err != nil {
		return rv64im.Result{}, err
	}
	raw, err := client.ReadContract(bn.AddrSandbox, calldata)
	if err != nil {
		return rv64im.Result{}, err
	}
	vals, err := bn.SandboxABI.Methods["execute"].Outputs.Unpack(raw)
	if err != nil || len(vals) != 4 {
		return rv64im.Result{}, fmt.Errorf("decode sandbox output: %w", err)
	}
	return rv64im.Result{
		Success: vals[0].(bool),
		Valid:   vals[1].(bool),
		GasUsed: vals[2].(uint64),
		Output:  vals[3].([32]byte),
	}, nil
}

// String renders a concise human-readable report for SandboxTestReport.
func (r *SandboxTestReport) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Sandbox Self-Test (%s / %s)\n", r.Mode, r.Execution)
	fmt.Fprintf(&sb, "  CodeHash    : %s\n", r.CodeHash)
	fmt.Fprintf(&sb, "  ModuleSize  : %d bytes\n", r.ModuleBytes)
	fmt.Fprintf(&sb, "  GasCap      : %d\n", r.GasLimit)
	if r.Execution != "offline" {
		fmt.Fprintf(&sb, "  GasUsed     : %d\n", r.GasUsed)
		fmt.Fprintf(&sb, "  RemainingGas: %d\n", r.RemainingGas)
		for _, c := range r.Checks {
			mark := "PASS"
			if !c.Passed {
				mark = "FAIL"
			}
			fmt.Fprintf(&sb, "  [%s] %-28s success=%v valid=%v expected=%v gas=%d", mark, c.Name, c.Success, c.Valid, c.ExpectedValid, c.GasUsed)
			if c.Error != "" {
				fmt.Fprintf(&sb, " err=%s", c.Error)
			}
			sb.WriteByte('\n')
		}
	} else {
		for _, c := range r.OfflineCalls {
			fmt.Fprintf(&sb, "  [%s] to=%s calldata=%s\n", c.Method, c.ContractEVM, c.CalldataHex)
		}
	}
	fmt.Fprintf(&sb, "  Status      : %s", r.Status)
	return sb.String()
}
