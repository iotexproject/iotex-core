// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/binary"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// PQVerifier implements the IIP-64 framed verification precompile.
type PQVerifier struct {
	Backend     StateBackend
	IsBunkerNet bool
	Cache       *SandboxCache
	local       SandboxCache
}
type PQVerifierPrecompile = PQVerifier

var _ vm.PrecompiledContract = (*PQVerifier)(nil)

func parsePQ(b []byte) (uint16, []byte, []byte, []byte, error) {
	if len(b) < 9 || b[0] != 1 {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	id := binary.BigEndian.Uint16(b[1:3])
	b = b[3:]
	v := make([][]byte, 3)
	for i := range v {
		if len(b) < 2 {
			return 0, nil, nil, nil, ErrInvalidInput
		}
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if n > len(b) {
			return 0, nil, nil, nil, ErrInvalidInput
		}
		v[i] = b[:n]
		b = b[n:]
	}
	if len(b) != 0 || len(v[1]) == 0 {
		return 0, nil, nil, nil, ErrInvalidInput
	}
	return id, v[0], v[1], v[2], nil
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
	if r.Kind != Signature || len(pk) < int(r.PubKeyMinBytes) || len(pk) > int(r.PubKeyMaxBytes) || len(sig) == 0 || len(sig) > int(r.SigMaxBytes) || len(msg) == 0 {
		return rv64im.Result{Trap: ErrInvalidInput}
	}
	if r.SchemeId == SchemeSLHDSA192s {
		if len(sig) != int(r.SigMaxBytes) {
			return rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: ErrInvalidInput}
		}
		p, e := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, pk)
		if e != nil {
			return rv64im.Result{GasUsed: NativeGasSLHDSA192s, Trap: e}
		}
		return rv64im.Result{Success: true, Valid: p.Verify(nil, msg, sig), GasUsed: NativeGasSLHDSA192s}
	}
	if r.SchemeId < 0x100 {
		return rv64im.Result{Trap: ErrInvalidInput}
	}
	if len(msg) != 32 {
		d := digest(msg)
		msg = d[:]
	}
	frame, e := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, msg, sig)
	if e != nil {
		return rv64im.Result{Trap: e}
	}
	return cache.Execute(code, frame, min(r.MaxVerifyGas, MaxVerifyGasForChain(chain, isBunkerNet)))
}
func (p *PQVerifier) execute(b []byte) rv64im.Result {
	id, pk, msg, sig, e := parsePQ(b)
	if e != nil || p.Backend == nil {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	r, e := readRegistry(p.Backend)
	if e != nil {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: e}
	}
	s := r.find(id)
	if s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	c := p.Cache
	if c == nil {
		c = &p.local
	}
	return verifySignature(s.Record, s.Code, pk, msg, sig, p.Backend.ChainID(), p.IsBunkerNet, c)
}
func (p *PQVerifier) RequiredGas(b []byte) uint64 {
	r := p.execute(b)
	return max(r.GasUsed, uint64(rv64im.GasBase))
}
func (p *PQVerifier) Run(b []byte) ([]byte, error) {
	r := p.execute(b)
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
