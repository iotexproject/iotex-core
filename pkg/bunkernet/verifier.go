// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// PQVerifier implements the IIP-64 framed verification precompile.
type PQVerifier struct {
	Backend     StateBackend
	IsBunkerNet bool
	Cache       *SandboxCache
	Budget      *SandboxBudget
	HasGasLimit bool
	GasLimit    uint64
	CallGuard   *SandboxCallGuard
	local       SandboxCache
	localGuard  SandboxCallGuard
}
type PQVerifierPrecompile = PQVerifier

var _ vm.PrecompiledContract = (*PQVerifier)(nil)

const maxPQVerifierInputBytes = 9 + 3*65535

func parsePQ(b []byte) (id uint16, pk, msg, sig []byte, err error) {
	if len(b) < 9 || len(b) > maxPQVerifierInputBytes || b[0] != 1 {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	id = binary.BigEndian.Uint16(b[1:3])
	pos := 3
	n0 := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	if n0 > len(b)-pos {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	pk = b[pos : pos+n0]
	pos += n0

	if len(b)-pos < 2 {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	n1 := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	if n1 == 0 || n1 > len(b)-pos {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	msg = b[pos : pos+n1]
	pos += n1

	if len(b)-pos < 2 {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	n2 := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	if n2 != len(b)-pos {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	sig = b[pos:]
	return id, pk, msg, sig, nil
}

func pqAdmissionGas(inputLen int) uint64 {
	if inputLen < 0 {
		return ^uint64(0)
	}
	words := (uint64(inputLen) + 31) / 32
	maxWords := (^uint64(0) - uint64(rv64im.GasBase)) / 12
	if words > maxWords {
		return ^uint64(0)
	}
	return uint64(rv64im.GasBase) + words*12
}

func pqInputFloor(inputLen int) uint64 {
	if inputLen > maxPQVerifierInputBytes {
		return basePrecompileGas(true, inputLen)
	}
	return pqAdmissionGas(inputLen)
}

func PackPQInput(id uint16, pk, msg, sig []byte) ([]byte, error) {
	b := append([]byte{1}, u16(id)...)
	for _, v := range [][]byte{pk, msg, sig} {
		if len(v) > 65535 {
			return nil, ErrInvalidInput
		}
		b = append(b, u16(uint16(len(v)))...)
		b = append(b, v...)
	}
	if len(msg) == 0 {
		return nil, ErrInvalidInput
	}
	return b, nil
}

func verifySignature(r SchemeRecord, code, pk, msg, sig []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) rv64im.Result {
	return verifySignatureMetered(nil, r, code, pk, msg, sig, chain, isBunkerNet, cache)
}

func slhTranscriptKey(sigMax uint32, pk, msg, sig []byte) common.Hash {
	return SlotKey([]byte("slh:"), u32(sigMax), u32(uint32(len(pk))), pk, u32(uint32(len(msg))), msg, u32(uint32(len(sig))), sig)
}

func verifySignatureMetered(lim *execLimiter, r SchemeRecord, code, pk, msg, sig []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) rv64im.Result {
	if r.Kind != Signature || len(pk) < int(r.PubKeyMinBytes) || len(pk) > int(r.PubKeyMaxBytes) || len(sig) == 0 || len(sig) > int(r.SigMaxBytes) || len(msg) == 0 {
		return rv64im.Result{Trap: ErrInvalidInput}
	}
	if r.SchemeId == SchemeSLHDSA192s {
		var tKey common.Hash
		if lim != nil && (lim.recording || lim.replaying) {
			tKey = slhTranscriptKey(r.SigMaxBytes, pk, msg, sig)
			if res, ok := lim.replay(transcriptSLHDSA, tKey); ok {
				return res
			}
		}
		if !lim.canAffordFixed(NativeGasSLHDSA192s) {
			res := rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: rv64im.ErrOutOfGas}
			lim.record(transcriptSLHDSA, tKey, res)
			return res
		}
		if len(sig) != int(r.SigMaxBytes) {
			res := rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: ErrInvalidInput}
			lim.record(transcriptSLHDSA, tKey, res)
			return res
		}
		if err := lim.consumeFixed(NativeGasSLHDSA192s); err != nil {
			res := rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: err}
			lim.record(transcriptSLHDSA, tKey, res)
			return res
		}
		p, e := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, pk)
		if e != nil {
			res := rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: e}
			lim.record(transcriptSLHDSA, tKey, res)
			return res
		}
		res := rv64im.Result{Success: true, Valid: p.Verify(nil, msg, sig), GasUsed: NativeGasSLHDSA192s}
		lim.record(transcriptSLHDSA, tKey, res)
		return res
	}
	if r.SchemeId < 0x100 {
		return rv64im.Result{Trap: ErrInvalidInput}
	}
	var msg32 [32]byte
	msgLen := len(msg)
	if msgLen != 32 {
		msgLen = 32
	}
	frameLen := 32 + len(pk) + msgLen + len(sig)
	minSetup := rv64im.SetupGas(len(code), frameLen)
	if lim != nil && lim.hasLimit && lim.remainingCall < max(minSetup, uint64(rv64im.GasBase)) {
		lim.callExhausted = true
		return rv64im.Result{GasUsed: max(minSetup, uint64(rv64im.GasBase)), Trap: rv64im.ErrOutOfGas}
	}
	if len(msg) != 32 {
		msg32 = digest(msg)
		msg = msg32[:]
	}
	frame, e := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, msg, sig)
	if e != nil {
		return rv64im.Result{Trap: e}
	}
	return runSandboxMetered(lim, code, frame, min(r.MaxVerifyGas, MaxVerifyGasForChain(chain, isBunkerNet)), cache)
}

func (p *PQVerifier) guard() *SandboxCallGuard {
	if p.CallGuard != nil {
		return p.CallGuard
	}
	return &p.localGuard
}

func (p *PQVerifier) executeParsed(lim *execLimiter, id uint16, pk, msg, sig []byte) rv64im.Result {
	c := p.Cache
	if c == nil {
		c = &p.local
	}
	return executeRegisteredVerify(lim, p.Backend, p.IsBunkerNet, c, id, pk, msg, sig)
}

// executeRegisteredVerify is the shared registry-dispatched signature check used by
// PQVerifier (inline key) and CipherRegistry.verifyByKeyId (cached key).
func executeRegisteredVerify(lim *execLimiter, backend StateBackend, isBunkerNet bool, cache *SandboxCache, id uint16, pk, msg, sig []byte) rv64im.Result {
	s, e := loadScheme(backend, id)
	if e != nil || s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	if len(pk) < int(s.Record.PubKeyMinBytes) || len(pk) > int(s.Record.PubKeyMaxBytes) || len(sig) == 0 || len(sig) > int(s.Record.SigMaxBytes) {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	if s.Record.SchemeId == SchemeSLHDSA192s {
		if !lim.canAffordFixed(NativeGasSLHDSA192s) {
			return rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: rv64im.ErrOutOfGas}
		}
		return verifySignatureMetered(lim, s.Record, nil, pk, msg, sig, backend.ChainID(), isBunkerNet, nil)
	}
	if s.Record.SchemeId < 0x100 {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	// Check call gas limit against input frame overhead BEFORE reading up to 128 KB code from storage.
	msgLen := len(msg)
	if msgLen != 32 {
		msgLen = 32
	}
	baseFrameGas := max(rv64im.SetupGas(4, 32+len(pk)+msgLen+len(sig)), uint64(rv64im.GasBase))
	if lim != nil && lim.hasLimit && lim.remainingCall < baseFrameGas {
		lim.callExhausted = true
		return rv64im.Result{GasUsed: baseFrameGas, Trap: rv64im.ErrOutOfGas}
	}
	code, e := loadModuleCode(backend, id)
	if e != nil || len(code) == 0 {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	return verifySignatureMetered(lim, s.Record, code, pk, msg, sig, backend.ChainID(), isBunkerNet, cache)
}

func (p *PQVerifier) RequiredGas(b []byte) uint64 {
	floor := pqInputFloor(len(b))
	if p.HasGasLimit && p.GasLimit < floor {
		return floor
	}
	id, pk, msg, sig, err := parsePQ(b)
	if err != nil || p.Backend == nil {
		return floor
	}
	g := p.guard()
	lim := g.beginRequiredGas(p.Budget, b, p.HasGasLimit, p.GasLimit, 0)
	r := p.executeParsed(lim, id, pk, msg, sig)
	outGas := max(r.GasUsed, floor)
	if lim.callExhausted {
		outGas = p.GasLimit + 1
	}
	g.endRequiredGas(lim, outGas)
	return outGas
}

func (p *PQVerifier) Run(b []byte) ([]byte, error) {
	floor := pqInputFloor(len(b))
	if p.HasGasLimit && p.GasLimit < floor {
		return nil, rv64im.ErrOutOfGas
	}
	if len(b) > maxPQVerifierInputBytes {
		return nil, ErrInvalidInput
	}
	id, pk, msg, sig, err := parsePQ(b)
	if err != nil || p.Backend == nil {
		return nil, ErrInvalidInput
	}
	lim, preErr := p.guard().beginRun(p.Budget, b, p.HasGasLimit, p.GasLimit)
	if preErr != nil {
		return nil, preErr
	}
	r := p.executeParsed(lim, id, pk, msg, sig)
	if r.Trap != nil || !r.Success {
		if r.Trap != nil {
			return nil, r.Trap
		}
		return nil, ErrInvalidInput
	}
	out := make([]byte, 32)
	if r.Valid {
		out[31] = 1
	}
	return out, nil
}
