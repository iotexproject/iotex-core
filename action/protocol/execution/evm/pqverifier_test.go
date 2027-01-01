// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// pqSpec is the IIP-64 §2.2 / §3.4 table, written out independently of the
// implementation so that a typo in either one is caught.
var pqSpec = []struct {
	algID   uint16
	name    string
	pkSize  int
	sigSize int
	baseGas uint64
}{
	{0x0001, "ML-DSA-44", 1312, 2420, 2700},
	{0x0002, "ML-DSA-65", 1952, 3309, 4500},
	{0x0003, "ML-DSA-87", 2592, 4627, 6000},
	{0x0010, "SLH-DSA-SHA2-128s", 32, 7856, 111000},
	{0x0011, "SLH-DSA-SHA2-128f", 32, 17088, 195000},
	{0x0012, "SLH-DSA-SHA2-192s", 48, 16224, 255000},
	{0x0013, "SLH-DSA-SHA2-192f", 48, 35664, 360000},
	{0x0014, "SLH-DSA-SHA2-256s", 64, 29792, 420000},
	{0x0015, "SLH-DSA-SHA2-256f", 64, 49856, 540000},
}

// pqDisallowedAlgIDs are IDs the precompile must reject: those IIP-64 names
// as reserved, consensus-only, FN-DSA or BunkerNet, plus unassigned ones.
var pqDisallowedAlgIDs = func() []uint16 {
	ids := []uint16{0x0000, 0x0004, 0x000F, 0x0080, 0x00FF, 0x0100, 0x7FFF, 0x8000, 0x8001, 0xFFFE, 0xFFFF}
	for id := uint16(0x0016); id <= 0x001B; id++ { // SP 800-230 limited-use SLH-DSA
		ids = append(ids, id)
	}
	for id := uint16(0x0020); id <= 0x0025; id++ { // SLH-DSA-SHAKE family
		ids = append(ids, id)
	}
	for id := uint16(0x0030); id <= 0x003F; id++ { // XMSS, consensus-only
		ids = append(ids, id)
	}
	return ids
}()

var (
	pqTestCtx = []byte("IoTeX-PQ-Test-v1")
	pqTestMsg = func() []byte {
		d := sha256.Sum256([]byte("IIP-64 0x64000B conformance"))
		return d[:]
	}()
)

type pqFixture struct {
	algID uint16
	pk    []byte
	sig   []byte
}

// frame is the canonical frame of the fixture's valid signature.
func (f *pqFixture) frame() []byte {
	return pqFrame(f.algID, pqTestCtx, f.pk, pqTestMsg, f.sig)
}

// pqVectorsFile holds one deterministic key pair and signature over
// pqTestMsg with pqTestCtx for every active scheme, plus SLH-DSA-SHAKE-192s
// (0x0022: implemented by pkg/pqcrypto, reserved in the precompile). They
// are checked in because signing with the small SLH-DSA variants takes tens
// of seconds under the race detector. Every vector is reproducible from
// pqDeterministicSign (FIPS 204 deterministic ML-DSA, FIPS 205
// deterministic SLH-DSA, keys from a fixed SHAKE256 seed), which
// TestPQVerifierVectorsReproducible checks. Regenerate with
//
//	go test ./action/protocol/execution/evm -run TestPQVerifierVectorsReproducible -update-pqverifier-vectors
const pqVectorsFile = "testdata/pqverifier-vectors.json.gz"

var _updatePQVectors = flag.Bool("update-pqverifier-vectors", false, "regenerate "+pqVectorsFile)

type pqVectorFile struct {
	Source  string     `json:"source"`
	Ctx     string     `json:"ctx"`
	Msg     string     `json:"msg"`
	Vectors []pqVector `json:"vectors"`
}

type pqVector struct {
	AlgID uint16 `json:"algID"`
	Name  string `json:"name"`
	Pk    string `json:"pk"`
	Sig   string `json:"sig"`
}

// pqVectorAlgIDs lists the vectors in pqVectorsFile, in file order.
func pqVectorAlgIDs() []uint16 {
	ids := make([]uint16, 0, len(pqSpec)+1)
	for _, s := range pqSpec {
		ids = append(ids, s.algID)
	}
	return append(ids, pqcrypto.AlgSLHDSASHAKE192s)
}

var (
	pqFixturesOnce sync.Once
	pqFixtures     map[uint16]*pqFixture
	pqFixturesErr  error
)

// pqTestFixtures loads pqVectorsFile once per test binary, regenerating it
// first when -update-pqverifier-vectors is set.
func pqTestFixtures(t testing.TB) map[uint16]*pqFixture {
	t.Helper()
	pqFixturesOnce.Do(func() {
		if *_updatePQVectors {
			if pqFixturesErr = writePQVectors(); pqFixturesErr != nil {
				return
			}
		}
		pqFixtures, pqFixturesErr = loadPQVectors()
	})
	require.NoError(t, pqFixturesErr)
	return pqFixtures
}

func loadPQVectors() (map[uint16]*pqFixture, error) {
	raw, err := os.ReadFile(pqVectorsFile)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var file pqVectorFile
	if err := json.NewDecoder(zr).Decode(&file); err != nil {
		return nil, err
	}
	if file.Ctx != hex.EncodeToString(pqTestCtx) || file.Msg != hex.EncodeToString(pqTestMsg) {
		return nil, errors.New("pqverifier vectors were generated for a different ctx or msg")
	}
	out := make(map[uint16]*pqFixture, len(file.Vectors))
	for _, v := range file.Vectors {
		pk, err := hex.DecodeString(v.Pk)
		if err != nil {
			return nil, err
		}
		sig, err := hex.DecodeString(v.Sig)
		if err != nil {
			return nil, err
		}
		out[v.AlgID] = &pqFixture{algID: v.AlgID, pk: pk, sig: sig}
	}
	for _, id := range pqVectorAlgIDs() {
		if out[id] == nil {
			return nil, fmt.Errorf("pqverifier vectors lack 0x%04x", id)
		}
	}
	return out, nil
}

func writePQVectors() error {
	ids := pqVectorAlgIDs()
	file := pqVectorFile{
		Source: "pqDeterministicSign in pqverifier_test.go",
		Ctx:    hex.EncodeToString(pqTestCtx),
		Msg:    hex.EncodeToString(pqTestMsg),
		// fixed order: the file is byte-for-byte reproducible
		Vectors: make([]pqVector, len(ids)),
	}
	var (
		wg   sync.WaitGroup
		errs = make([]error, len(ids))
	)
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pk, sig, err := pqDeterministicSign(id, pqTestMsg, pqTestCtx)
			errs[i] = err
			file.Vectors[i] = pqVector{AlgID: id, Name: pqTestSchemeName(id), Pk: hex.EncodeToString(pk), Sig: hex.EncodeToString(sig)}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(zw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(file); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pqVectorsFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(pqVectorsFile, buf.Bytes(), 0o600)
}

func pqTestSchemeName(algID uint16) string {
	if algID == pqcrypto.AlgSLHDSASHAKE192s {
		return "SLH-DSA-SHAKE-192s"
	}
	for _, s := range pqSpec {
		if s.algID == algID {
			return s.name
		}
	}
	return fmt.Sprintf("0x%04x", algID)
}

var pqTestSLHDSAIDs = map[uint16]slhdsa.ID{
	0x0010:                      slhdsa.SHA2_128s,
	0x0011:                      slhdsa.SHA2_128f,
	0x0012:                      slhdsa.SHA2_192s,
	0x0013:                      slhdsa.SHA2_192f,
	0x0014:                      slhdsa.SHA2_256s,
	0x0015:                      slhdsa.SHA2_256f,
	pqcrypto.AlgSLHDSASHAKE192s: slhdsa.SHAKE_192s,
}

// pqSlowToSign reports whether signing under algID takes seconds under the
// race detector (the small SHA2 SLH-DSA variants).
func pqSlowToSign(algID uint16) bool {
	switch algID {
	case 0x0010, 0x0012, 0x0014:
		return true
	default:
		return false
	}
}

// pqDeterministicSign derives a key pair for algID from a fixed SHAKE256
// seed and signs msg with ctx with the deterministic pure-mode signer of
// FIPS 204 (rnd = 0^32) or FIPS 205 (opt_rand = PK.seed), so its output
// depends only on its arguments.
func pqDeterministicSign(algID uint16, msg, ctx []byte) (pk, sig []byte, err error) {
	seed := sha3.NewSHAKE256()
	if _, err := seed.Write(binary.BigEndian.AppendUint16([]byte("IoTeX IIP-64 0x64000B test key "), algID)); err != nil {
		return nil, nil, err
	}
	var mldsaSeed [32]byte
	switch algID {
	case 0x0001, 0x0002, 0x0003:
		if _, err := io.ReadFull(seed, mldsaSeed[:]); err != nil {
			return nil, nil, err
		}
	}
	switch algID {
	case 0x0001:
		pub, priv := mldsa44.NewKeyFromSeed(&mldsaSeed)
		sig = make([]byte, mldsa44.SignatureSize)
		return pub.Bytes(), sig, mldsa44.SignTo(priv, msg, ctx, false, sig)
	case 0x0002:
		pub, priv := mldsa65.NewKeyFromSeed(&mldsaSeed)
		sig = make([]byte, mldsa65.SignatureSize)
		return pub.Bytes(), sig, mldsa65.SignTo(priv, msg, ctx, false, sig)
	case 0x0003:
		pub, priv := mldsa87.NewKeyFromSeed(&mldsaSeed)
		sig = make([]byte, mldsa87.SignatureSize)
		return pub.Bytes(), sig, mldsa87.SignTo(priv, msg, ctx, false, sig)
	}
	id, ok := pqTestSLHDSAIDs[algID]
	if !ok {
		return nil, nil, fmt.Errorf("no test signer for 0x%04x", algID)
	}
	pub, priv, err := slhdsa.GenerateKey(seed, id)
	if err != nil {
		return nil, nil, err
	}
	if pk, err = pub.MarshalBinary(); err != nil {
		return nil, nil, err
	}
	sig, err = slhdsa.SignDeterministic(&priv, slhdsa.NewMessage(msg), ctx)
	return pk, sig, err
}

// TestPQVerifierVectorsReproducible regenerates the checked-in vectors of
// the active schemes and checks they are byte-for-byte identical. With
// -short, the small SHA2 SLH-DSA variants, which take seconds to sign under
// the race detector, are skipped; their vectors are still verified by every
// other test. The 0x0022 vector is only ever an input the precompile must
// reject; signing it takes over 30 s under the race detector, so it is
// checked with pkg/pqcrypto.Verify (TestPQVerifierAlgIDSelectsParameterSet)
// and reproduced only by -update-pqverifier-vectors.
func TestPQVerifierVectorsReproducible(t *testing.T) {
	fixtures := pqTestFixtures(t)
	for _, s := range pqSpec {
		id, f := s.algID, fixtures[s.algID]
		t.Run(s.name, func(t *testing.T) {
			if testing.Short() && pqSlowToSign(id) {
				t.Skip("slow to sign under the race detector; skipped with -short")
			}
			t.Parallel()
			pk, sig, err := pqDeterministicSign(id, pqTestMsg, pqTestCtx)
			require.NoError(t, err)
			require.Equal(t, f.pk, pk)
			require.Equal(t, f.sig, sig)
		})
	}
}

// pqFrame encodes a version 0x02 frame whose length fields match the payload.
func pqFrame(algID uint16, ctx, pk, msg, sig []byte) []byte {
	return pqRawFrame(PQVerifierFrameVersion, algID, uint8(len(ctx)), ctx, uint16(len(pk)), pk,
		uint32(len(msg)), msg, uint32(len(sig)), sig)
}

// pqRawFrame encodes a frame with arbitrary header fields, for vectors whose
// declared lengths disagree with the payload.
func pqRawFrame(version byte, algID uint16, ctxLen uint8, ctx []byte, pkLen uint16, pk []byte,
	msgLen uint32, msg []byte, sigLen uint32, sig []byte) []byte {
	b := make([]byte, 0, pqVerifierFixedSize+len(ctx)+len(pk)+len(msg)+len(sig))
	b = append(b, version)
	b = binary.BigEndian.AppendUint16(b, algID)
	b = append(b, ctxLen)
	b = append(b, ctx...)
	b = binary.BigEndian.AppendUint16(b, pkLen)
	b = append(b, pk...)
	b = binary.BigEndian.AppendUint32(b, msgLen)
	b = append(b, msg...)
	b = binary.BigEndian.AppendUint32(b, sigLen)
	return append(b, sig...)
}

func pqWord(v byte) []byte { return common.LeftPadBytes([]byte{v}, 32) }

func pqMsgGas(baseGas uint64, msgLen int) uint64 {
	return baseGas + 6*((uint64(msgLen)+31)/32)
}

// flipped returns a copy of b with the low bit of b[i] inverted.
func flipped(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x01
	return c
}

// withPQVersion returns a copy of frame with its version byte set to v.
func withPQVersion(frame []byte, v byte) []byte {
	c := bytes.Clone(frame)
	c[0] = v
	return c
}

func TestPQVerifierSchemeTable(t *testing.T) {
	r := require.New(t)
	r.Equal(common.HexToAddress("0x000000000000000000000000000000000064000B"), PQVerifierPrecompileAddr)
	r.Zero(PQVerifierPrecompileAddr.Big().Cmp(big.NewInt(0x64000B)))

	active := map[uint16]bool{}
	for _, want := range pqSpec {
		active[want.algID] = true
		s, err := lookupPQScheme(want.algID)
		r.NoError(err, want.name)
		r.Equal(want.algID, s.algID, want.name)
		r.Equal(want.name, s.name)
		r.Equal(uint64(want.pkSize), s.pkSize, want.name)
		r.Equal(uint64(want.sigSize), s.sigSize, want.name)
		r.Equal(want.baseGas, s.baseGas, want.name)
	}
	// every other ID in the uint16 namespace is disallowed
	for id := 0; id <= 0xFFFF; id++ {
		_, err := lookupPQScheme(uint16(id))
		if active[uint16(id)] {
			r.NoError(err)
		} else {
			r.ErrorIs(err, ErrPQVerifierDisallowedAlg, "0x%04x", id)
		}
	}
	// the sizes are those of the FIPS parameter sets implemented by circl
	// and pkg/pqcrypto
	r.Equal(mldsa44.PublicKeySize, pqSpec[0].pkSize)
	r.Equal(mldsa44.SignatureSize, pqSpec[0].sigSize)
	r.Equal(mldsa65.PublicKeySize, pqSpec[1].pkSize)
	r.Equal(mldsa65.SignatureSize, pqSpec[1].sigSize)
	r.Equal(mldsa87.PublicKeySize, pqSpec[2].pkSize)
	r.Equal(mldsa87.SignatureSize, pqSpec[2].sigSize)
	for _, info := range pqcrypto.Schemes() {
		if s, err := lookupPQScheme(info.AlgID); err == nil {
			r.Equal(uint64(info.PublicKeySize), s.pkSize, info.Name)
			r.Equal(uint64(info.SignatureSize), s.sigSize, info.Name)
		}
	}
	for _, f := range pqTestFixtures(t) {
		if s, err := lookupPQScheme(f.algID); err == nil {
			r.Len(f.pk, int(s.pkSize), s.name)
			r.Len(f.sig, int(s.sigSize), s.name)
		}
	}
}

func TestPQVerifierRequiredGas(t *testing.T) {
	r := require.New(t)
	p := pqVerifierPrecompile{}
	for _, s := range pqSpec {
		pk, sig := make([]byte, s.pkSize), make([]byte, s.sigSize)
		for _, tc := range []struct {
			msgLen int
			words  uint64
		}{{1, 1}, {31, 1}, {32, 1}, {33, 2}, {64, 2}, {65, 3}, {1000, 32}, {65535, 2048}, {65536, 2048}} {
			in := pqFrame(s.algID, pqTestCtx, pk, make([]byte, tc.msgLen), sig)
			r.Equal(s.baseGas+6*tc.words, p.RequiredGas(in), "%s msgLen %d", s.name, tc.msgLen)
		}
		// the ctx length does not affect the price
		r.Equal(s.baseGas+6, p.RequiredGas(pqFrame(s.algID, bytes.Repeat([]byte{'a'}, 255), pk, []byte{1}, sig)))
		r.Equal(s.baseGas+6, p.RequiredGas(pqFrame(s.algID, nil, pk, []byte{1}, sig)))
	}
	// short and arbitrary inputs never panic and pay the malformed price
	for n := 0; n < 64; n++ {
		for _, in := range [][]byte{make([]byte, n), bytes.Repeat([]byte{0xFF}, n), bytes.Repeat([]byte{0x02}, n)} {
			r.NotPanics(func() { r.Equal(uint64(PQVerifierMalformedInputGas), p.RequiredGas(in)) })
		}
	}
	// a header declaring the largest lengths, with no payload behind it
	huge := pqRawFrame(PQVerifierFrameVersion, 0x0015, 0xFF, nil, 0xFFFF, nil, 0xFFFFFFFF, nil, 0xFFFFFFFF, nil)
	r.Equal(uint64(PQVerifierMalformedInputGas), p.RequiredGas(huge))
	// the most expensive valid call
	r.Equal(uint64(540000+6*2048), pqVerifierGas(pqSLHDSASHA2256f, PQVerifierMaxMsgBytes))
}

func TestPQVerifierRun(t *testing.T) {
	fixtures := pqTestFixtures(t)
	p := pqVerifierPrecompile{}
	for _, s := range pqSpec {
		f := fixtures[s.algID]
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			check := func(what string, want byte, ctx, pk, msg, sig []byte) {
				in := pqFrame(s.algID, ctx, pk, msg, sig)
				out, err := p.Run(in)
				r.NoError(err, what)
				r.Equal(pqWord(want), out, what)
				r.Equal(pqMsgGas(s.baseGas, len(msg)), p.RequiredGas(in), what)
			}
			check("valid signature", 1, pqTestCtx, f.pk, pqTestMsg, f.sig)
			// each call returns a fresh slice
			out, err := p.Run(f.frame())
			r.NoError(err)
			out[31] = 0
			check("valid signature after the caller mutated an output", 1, pqTestCtx, f.pk, pqTestMsg, f.sig)

			check("wrong ctx", 0, []byte("IoTeX-PQ-Test-v2"), f.pk, pqTestMsg, f.sig)
			check("empty ctx", 0, nil, f.pk, pqTestMsg, f.sig)
			check("ctx with an extra byte", 0, append(bytes.Clone(pqTestCtx), 0), f.pk, pqTestMsg, f.sig)
			check("ctx moved into msg", 0, nil, f.pk, append(bytes.Clone(pqTestCtx), pqTestMsg...), f.sig)
			check("tampered msg head", 0, pqTestCtx, f.pk, flipped(pqTestMsg, 0), f.sig)
			check("tampered msg tail", 0, pqTestCtx, f.pk, flipped(pqTestMsg, len(pqTestMsg)-1), f.sig)
			check("msg with an extra byte", 0, pqTestCtx, f.pk, append(bytes.Clone(pqTestMsg), 0), f.sig)
			check("truncated msg", 0, pqTestCtx, f.pk, pqTestMsg[:len(pqTestMsg)-1], f.sig)
			check("tampered sig head", 0, pqTestCtx, f.pk, pqTestMsg, flipped(f.sig, 0))
			check("tampered sig middle", 0, pqTestCtx, f.pk, pqTestMsg, flipped(f.sig, len(f.sig)/2))
			check("tampered sig tail", 0, pqTestCtx, f.pk, pqTestMsg, flipped(f.sig, len(f.sig)-1))
			check("tampered pk head", 0, pqTestCtx, flipped(f.pk, 0), pqTestMsg, f.sig)
			check("tampered pk tail", 0, pqTestCtx, flipped(f.pk, len(f.pk)-1), pqTestMsg, f.sig)
			check("all-zero pk and sig", 0, pqTestCtx, make([]byte, s.pkSize), pqTestMsg, make([]byte, s.sigSize))
			check("all-ones pk and sig", 0, pqTestCtx, bytes.Repeat([]byte{0xFF}, s.pkSize), pqTestMsg,
				bytes.Repeat([]byte{0xFF}, s.sigSize))
		})
	}
}

func TestPQVerifierRunBoundaries(t *testing.T) {
	// the largest ctx and msg a frame allows, on a fast scheme of each family
	ctx := bytes.Repeat([]byte{0xA5}, 255)
	msg := make([]byte, PQVerifierMaxMsgBytes)
	for i := range msg {
		msg[i] = byte(i * 7)
	}
	p := pqVerifierPrecompile{}
	for _, algID := range []uint16{0x0001, 0x0011} {
		t.Run(fmt.Sprintf("0x%04x", algID), func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			s, err := lookupPQScheme(algID)
			r.NoError(err)
			pk, sig, err := pqDeterministicSign(algID, msg, ctx)
			r.NoError(err)
			in := pqFrame(algID, ctx, pk, msg, sig)
			r.Len(in, 14+255+int(s.pkSize)+PQVerifierMaxMsgBytes+int(s.sigSize))
			r.Equal(s.baseGas+6*2048, p.RequiredGas(in))
			out, err := p.Run(in)
			r.NoError(err)
			r.Equal(pqWord(1), out)
			out, err = p.Run(pqFrame(algID, ctx, pk, flipped(msg, len(msg)-1), sig))
			r.NoError(err)
			r.Equal(pqWord(0), out)
			out, err = p.Run(pqFrame(algID, ctx[:254], pk, msg, sig))
			r.NoError(err)
			r.Equal(pqWord(0), out)
		})
	}
}

// TestPQVerifierAlgIDSelectsParameterSet checks that the parameter set comes
// from algID, never from key or signature sizes: an SLH-DSA-SHAKE-192s
// signature, the same size as an SLH-DSA-SHA2-192s one, does not verify as
// 0x0012, and the reserved 0x0022 is rejected although pkg/pqcrypto
// implements it.
func TestPQVerifierAlgIDSelectsParameterSet(t *testing.T) {
	r := require.New(t)
	shake := pqTestFixtures(t)[pqcrypto.AlgSLHDSASHAKE192s]
	r.NoError(pqcrypto.Verify(pqcrypto.AlgSLHDSASHAKE192s, shake.pk, pqTestMsg, pqTestCtx, shake.sig))
	p := pqVerifierPrecompile{}
	out, err := p.Run(pqFrame(pqcrypto.AlgSLHDSASHA2192s, pqTestCtx, shake.pk, pqTestMsg, shake.sig))
	r.NoError(err)
	r.Equal(pqWord(0), out)
	out, err = p.Run(shake.frame())
	r.ErrorIs(err, ErrPQVerifierDisallowedAlg)
	r.Nil(out)
}

// TestPQVerifierRejects covers the IIP-64 §10.2 item 1 REVERT vectors and
// more: every malformed or disallowed frame fails, never returning a word.
func TestPQVerifierRejects(t *testing.T) {
	fixtures := pqTestFixtures(t)
	f := fixtures[0x0001]
	valid := f.frame()
	withAlgID := func(base []byte, id uint16) []byte {
		in := bytes.Clone(base)
		binary.BigEndian.PutUint16(in[1:3], id)
		return in
	}
	type vector struct {
		name  string
		input []byte
		want  error
	}
	ctxLen := uint8(len(pqTestCtx))
	vectors := []vector{
		{"empty", nil, ErrPQVerifierMalformedInput},
		{"13 bytes", valid[:13], ErrPQVerifierMalformedInput},
		{"version 0x00", withPQVersion(valid, 0x00), ErrPQVerifierMalformedInput},
		{"version 0x01", withPQVersion(valid, 0x01), ErrPQVerifierMalformedInput},
		{"version 0x03", withPQVersion(valid, 0x03), ErrPQVerifierMalformedInput},
		{"version 0xff", withPQVersion(valid, 0xFF), ErrPQVerifierMalformedInput},
		{"truncated by one byte", valid[:len(valid)-1], ErrPQVerifierMalformedInput},
		{"trailing byte", append(bytes.Clone(valid), 0x00), ErrPQVerifierMalformedInput},
		{"trailing word", append(bytes.Clone(valid), make([]byte, 32)...), ErrPQVerifierMalformedInput},
		{"msgLen 0", pqFrame(0x0001, pqTestCtx, f.pk, nil, f.sig), ErrPQVerifierMalformedInput},
		{"msgLen 65537", pqFrame(0x0001, pqTestCtx, f.pk, make([]byte, PQVerifierMaxMsgBytes+1), f.sig), ErrPQVerifierMalformedInput},
		{"msgLen 2^32-1 without payload", pqRawFrame(PQVerifierFrameVersion, 0x0001, ctxLen, pqTestCtx,
			uint16(len(f.pk)), f.pk, 0xFFFFFFFF, nil, 0, nil), ErrPQVerifierMalformedInput},
		{"pkLen one short", pqFrame(0x0001, pqTestCtx, f.pk[:len(f.pk)-1], pqTestMsg, f.sig), ErrPQVerifierMalformedInput},
		{"pkLen one long", pqFrame(0x0001, pqTestCtx, append(bytes.Clone(f.pk), 0), pqTestMsg, f.sig), ErrPQVerifierMalformedInput},
		{"pkLen 0", pqFrame(0x0001, pqTestCtx, nil, pqTestMsg, f.sig), ErrPQVerifierMalformedInput},
		{"sigLen one short", pqFrame(0x0001, pqTestCtx, f.pk, pqTestMsg, f.sig[:len(f.sig)-1]), ErrPQVerifierMalformedInput},
		{"sigLen one long", pqFrame(0x0001, pqTestCtx, f.pk, pqTestMsg, append(bytes.Clone(f.sig), 0)), ErrPQVerifierMalformedInput},
		{"sigLen 0", pqFrame(0x0001, pqTestCtx, f.pk, pqTestMsg, nil), ErrPQVerifierMalformedInput},
		{"ML-DSA-65 key and signature under ML-DSA-44", pqFrame(0x0001, pqTestCtx, fixtures[0x0002].pk, pqTestMsg,
			fixtures[0x0002].sig), ErrPQVerifierMalformedInput},
		{"declared pkLen disagrees with payload", pqRawFrame(PQVerifierFrameVersion, 0x0001, ctxLen, pqTestCtx,
			uint16(len(f.pk)+1), f.pk, uint32(len(pqTestMsg)), pqTestMsg, uint32(len(f.sig)), f.sig), ErrPQVerifierMalformedInput},
		{"declared sigLen disagrees with payload", pqRawFrame(PQVerifierFrameVersion, 0x0001, ctxLen, pqTestCtx,
			uint16(len(f.pk)), f.pk, uint32(len(pqTestMsg)), pqTestMsg, uint32(len(f.sig)-1), f.sig), ErrPQVerifierMalformedInput},
		{"ctxLen beyond the input", pqRawFrame(PQVerifierFrameVersion, 0x0001, 0xFF, make([]byte, 9), 0, nil, 0, nil, 0, nil),
			ErrPQVerifierMalformedInput},
		// reserved and consensus-only schemes with their own sizes
		{"0x0022 with a valid SLH-DSA-SHAKE-192s signature", fixtures[pqcrypto.AlgSLHDSASHAKE192s].frame(), ErrPQVerifierDisallowedAlg},
		{"0x0030 XMSS sizes", pqFrame(0x0030, pqTestCtx, make([]byte, 52), pqTestMsg, make([]byte, 1636)), ErrPQVerifierDisallowedAlg},
		{"0x0080 FN-DSA-512 sizes", pqFrame(0x0080, pqTestCtx, make([]byte, 897), pqTestMsg, make([]byte, 666)), ErrPQVerifierDisallowedAlg},
		{"0x8000 empty fields", pqFrame(0x8000, nil, nil, []byte{1}, nil), ErrPQVerifierDisallowedAlg},
		{"0xffff empty fields", pqFrame(0xFFFF, nil, nil, []byte{1}, nil), ErrPQVerifierDisallowedAlg},
	}
	for _, id := range pqDisallowedAlgIDs {
		vectors = append(vectors, vector{fmt.Sprintf("algID 0x%04x", id), withAlgID(valid, id), ErrPQVerifierDisallowedAlg})
	}
	// every strict prefix of a valid frame, for a scheme of each family
	for _, algID := range []uint16{0x0001, 0x0011} {
		frame := fixtures[algID].frame()
		for n := 0; n < len(frame); n++ {
			vectors = append(vectors, vector{fmt.Sprintf("0x%04x prefix of %d bytes", algID, n), frame[:n], ErrPQVerifierMalformedInput})
		}
	}

	p := pqVerifierPrecompile{}
	for _, v := range vectors {
		out, err := p.Run(v.input)
		require.ErrorIs(t, err, v.want, v.name)
		require.Nil(t, out, v.name)
		require.Equal(t, uint64(PQVerifierMalformedInputGas), p.RequiredGas(v.input), v.name)
	}
	// the base frame itself is accepted
	out, err := p.Run(valid)
	require.NoError(t, err)
	require.Equal(t, pqWord(1), out)
}

func FuzzPQVerifierFrame(f *testing.F) {
	valid := pqTestFixtures(f)[0x0001].frame()
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add(append(bytes.Clone(valid), 0))
	f.Add(withPQVersion(valid, 0x01))
	f.Add(pqFrame(0x0015, nil, make([]byte, 64), []byte{1}, make([]byte, 49856)))
	f.Add(pqRawFrame(PQVerifierFrameVersion, 0x0001, 0xFF, nil, 0xFFFF, nil, 0xFFFFFFFF, nil, 0xFFFFFFFF, nil))
	f.Add([]byte{})
	f.Add([]byte{0x02})
	f.Fuzz(func(t *testing.T, in []byte) {
		p := pqVerifierPrecompile{}
		gas := p.RequiredGas(in)
		require.Equal(t, gas, p.RequiredGas(in))
		frame, parseErr := parsePQVerifierFrame(in)
		out, err := p.Run(in)
		if parseErr != nil {
			require.Error(t, err)
			require.Nil(t, out)
			require.Equal(t, uint64(PQVerifierMalformedInputGas), gas)
			return
		}
		require.NoError(t, err)
		require.Contains(t, [][]byte{pqWord(0), pqWord(1)}, out)
		require.Equal(t, pqVerifierGas(frame.scheme, uint64(len(frame.msg))), gas)
		require.Len(t, in, pqVerifierFixedSize+len(frame.ctx)+len(frame.pk)+len(frame.msg)+len(frame.sig))
	})
}

// pqVerifierCaller returns contract code that copies its calldata to memory,
// STATICCALLs 0x64000B with it (forwarding all gas if gas is 0, else gas),
// and returns three words: the first 32 bytes of return data (zero if
// none), the call's success flag, and RETURNDATASIZE.
func pqVerifierCaller(gas uint32) []byte {
	// CALLDATACOPY(0, 0, cds); push retSize=32, retOffset=cds, argsSize=cds,
	// argsOffset=0, addr=0x64000B
	code := common.FromHex("365f5f37602036365f6264000b")
	if gas == 0 {
		code = append(code, byte(vm.GAS))
	} else {
		code = append(code, byte(vm.PUSH3), byte(gas>>16), byte(gas>>8), byte(gas))
	}
	// STATICCALL; MSTORE(cds+32, success); MSTORE(cds+64, RETURNDATASIZE);
	// RETURN(cds, 96)
	return append(code, common.FromHex("fa36602001523d3660400152606036f3")...)
}

func TestPQVerifierPrecompileFork(t *testing.T) {
	fixtures := pqTestFixtures(t)
	const fork = 6
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = fork
	var (
		origin   = common.BytesToAddress([]byte{0x80})
		contract = common.BytesToAddress([]byte{0x81})
	)
	type result struct {
		word    []byte
		success bool
		retSize uint64
	}
	for _, height := range []uint64{fork - 1, fork} {
		t.Run(fmt.Sprintf("height %d", height), func(t *testing.T) {
			r := require.New(t)
			ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), g),
				protocol.BlockCtx{BlockHeight: height}))
			fCtx := protocol.MustGetFeatureCtx(ctx)
			active := height >= fork
			r.Equal(active, fCtx.EnablePQVerifierPrecompile)

			db := newAdapter(t, EnableCancunEVMOption())
			cfg := *params.AllDevChainProtocolChanges
			blockCtx := vm.BlockContext{BlockNumber: new(big.Int).SetUint64(height), Time: 1, Random: &common.Hash{},
				BlobBaseFee: big.NewInt(1), CanTransfer: CanTransfer, Transfer: MakeTransfer}
			machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
			setPrecompiles(machine, fCtx)
			rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
			prepare := func() { db.Prepare(rules, origin, common.Address{}, &contract, activePrecompiles(rules, fCtx), nil) }
			prepare()

			// active and warm only after the fork
			r.Equal(active, slices.Contains(activePrecompiles(rules, fCtx), PQVerifierPrecompileAddr))
			r.Equal(active, db.AddressInAccessList(PQVerifierPrecompileAddr))
			// geth's shared tables are never modified
			r.NotContains(vm.ActivePrecompiles(rules), PQVerifierPrecompileAddr)
			_, inGeth := vm.ActivePrecompiledContracts(rules)[PQVerifierPrecompileAddr]
			r.False(inGeth)

			// a transaction calling 0x64000B directly
			const supplied = 1_000_000
			call := func(in []byte, gas uint64) ([]byte, uint64, error) {
				out, left, err := machine.Call(origin, PQVerifierPrecompileAddr, in, vm.GasBudget{ExecutionGas: gas}, new(uint256.Int))
				return out, gas - left.ExecutionGas, err
			}
			for _, s := range pqSpec {
				fx := fixtures[s.algID]
				price := pqMsgGas(s.baseGas, len(pqTestMsg))
				valid := fx.frame()
				invalid := pqFrame(s.algID, pqTestCtx, fx.pk, pqTestMsg, flipped(fx.sig, 0))
				malformed := append(bytes.Clone(valid), 0)
				if !active {
					// an empty account: success, no output, no gas
					for _, in := range [][]byte{valid, invalid, malformed} {
						out, used, err := call(in, supplied)
						r.NoError(err, s.name)
						r.Empty(out, s.name)
						r.Zero(used, s.name)
					}
					continue
				}
				out, used, err := call(valid, supplied)
				r.NoError(err, s.name)
				r.Equal(pqWord(1), out, s.name)
				r.Equal(price, used, s.name)

				out, used, err = call(invalid, supplied)
				r.NoError(err, s.name)
				r.Equal(pqWord(0), out, s.name)
				r.Equal(price, used, s.name)

				// fails closed and burns all supplied gas, like any failing precompile
				out, used, err = call(malformed, supplied)
				r.ErrorIs(err, ErrPQVerifierMalformedInput, s.name)
				r.Empty(out, s.name)
				r.Equal(uint64(supplied), used, s.name)

				// exactly enough gas, and one short
				out, used, err = call(valid, price)
				r.NoError(err, s.name)
				r.Equal(pqWord(1), out, s.name)
				r.Equal(price, used, s.name)
				out, used, err = call(valid, price-1)
				r.ErrorIs(err, vm.ErrOutOfGas, s.name)
				r.Empty(out, s.name)
				r.Equal(price-1, used, s.name)
			}

			// a contract calling 0x64000B with STATICCALL
			fx := fixtures[0x0001]
			price := pqMsgGas(pqMLDSA44.baseGas, len(pqTestMsg))
			db.CreateAccount(contract)
			run := func(code, in []byte) result {
				db.SetCode(contract, code, tracing.CodeChangeUnspecified)
				prepare()
				out, _, err := machine.Call(origin, contract, in, vm.GasBudget{ExecutionGas: supplied}, new(uint256.Int))
				r.NoError(err)
				r.Len(out, 96)
				return result{out[:32], new(big.Int).SetBytes(out[32:64]).Sign() != 0, new(big.Int).SetBytes(out[64:]).Uint64()}
			}
			valid := fx.frame()
			invalid := pqFrame(0x0001, pqTestCtx, fx.pk, pqTestMsg, flipped(fx.sig, 0))
			malformed := withPQVersion(valid, 0x01)
			disallowed := fixtures[pqcrypto.AlgSLHDSASHAKE192s].frame()
			all := pqVerifierCaller(0)
			if !active {
				// before the fork every call succeeds with no return data,
				// so a caller must check the returned word, not the flag
				for _, in := range [][]byte{valid, invalid, malformed, disallowed} {
					r.Equal(result{pqWord(0), true, 0}, run(all, in))
				}
				return
			}
			r.Equal(result{pqWord(1), true, 32}, run(all, valid))
			r.Equal(result{pqWord(0), true, 32}, run(all, invalid))
			r.Equal(result{pqWord(0), false, 0}, run(all, malformed))
			r.Equal(result{pqWord(0), false, 0}, run(all, disallowed))
			r.Equal(result{pqWord(1), true, 32}, run(pqVerifierCaller(uint32(price)), valid))
			r.Equal(result{pqWord(0), false, 0}, run(pqVerifierCaller(uint32(price-1)), valid))
		})
	}
}

// TestPQVerifierScryptGuardTable checks that the precompile table the scrypt
// guard installs (API simulations, trace replays, block production) also
// carries 0x64000B, alongside the 0x0a sunset.
func TestPQVerifierScryptGuardTable(t *testing.T) {
	fx := pqTestFixtures(t)[0x0001]
	origin := common.BytesToAddress([]byte{0x80})
	for _, enabled := range []bool{false, true} {
		r := require.New(t)
		db := newAdapter(t, EnableCancunEVMOption())
		cfg := *params.AllDevChainProtocolChanges
		machine := vm.NewEVM(vm.BlockContext{BlockNumber: big.NewInt(6), Time: 1, Random: &common.Hash{}, BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer, Transfer: MakeTransfer}, db, &cfg, vm.Config{})
		guard := installScryptGuard(machine, "simulate", protocol.FeatureCtx{DisableBlobAndKZG: true, EnablePQVerifierPrecompile: enabled})
		r.NotNil(guard)
		out, _, err := machine.Call(origin, PQVerifierPrecompileAddr, fx.frame(), vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		r.NoError(err)
		if enabled {
			r.Equal(pqWord(1), out)
		} else {
			r.Empty(out)
		}
		_, _, err = machine.Call(origin, kzgPrecompileAddr, nil, vm.GasBudget{ExecutionGas: 100000}, new(uint256.Int))
		r.ErrorIs(err, ErrKZGPrecompileDisabled)
	}
}

// TestPQVerifierTraceEVM checks the EVM TraceStart builds for tracers.
func TestPQVerifierTraceEVM(t *testing.T) {
	fx := pqTestFixtures(t)[0x0001]
	ctrl := gomock.NewController(t)
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()
	const fork = 6
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.AtlanticBlockHeight = fork
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).SetGasLimit(testutil.TestGasLimit).
		SetAction(action.NewExecution(identityset.Address(28).String(), big.NewInt(0), nil)).Build()
	for _, height := range []uint64{fork - 1, fork} {
		ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{Caller: identityset.Address(27)})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(height) * time.Second),
			Producer:       identityset.Address(27),
			GasLimit:       testutil.TestGasLimit,
			BaseFee:        big.NewInt(1),
		})
		ctx = genesis.WithGenesisContext(ctx, g)
		ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		})
		machine, err := newEVM(ctx, sm, elp)
		require.NoError(t, err)
		out, _, err := machine.Call(common.BytesToAddress(identityset.Address(27).Bytes()), PQVerifierPrecompileAddr,
			fx.frame(), vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		require.NoError(t, err)
		if height < fork {
			require.Empty(t, out)
		} else {
			require.Equal(t, pqWord(1), out)
		}
	}
}

// TestPQVerifierExecuteContract sends transactions to 0x64000B through
// ExecuteContract, with a tracer attached, on both sides of the fork.
func TestPQVerifierExecuteContract(t *testing.T) {
	fx := pqTestFixtures(t)[0x0001]
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	to, err := address.FromBytes(PQVerifierPrecompileAddr.Bytes())
	require.NoError(t, err)
	price := pqMsgGas(pqMLDSA44.baseGas, len(pqTestMsg))
	names := []string{"valid", "invalid", "malformed"}
	inputs := map[string][]byte{
		"valid":     fx.frame(),
		"invalid":   pqFrame(0x0001, pqTestCtx, fx.pk, pqTestMsg, flipped(fx.sig, 0)),
		"malformed": append(fx.frame(), 0),
	}
	const gasLimit = 2_000_000
	type traced struct {
		entered bool
		output  []byte
		gasUsed uint64
		failed  bool
	}
	execute := func(t *testing.T, height uint64, in []byte) (*action.Receipt, []byte, traced) {
		r := require.New(t)
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		var tr traced
		hooks := &tracing.Hooks{
			OnEnter: func(depth int, _ byte, _, addr common.Address, _ []byte, _ uint64, _ *big.Int) {
				if depth == 0 && addr == PQVerifierPrecompileAddr {
					tr.entered = true
				}
			},
			OnExit: func(depth int, output []byte, gasUsed uint64, _ error, reverted bool) {
				if depth == 0 {
					tr.output, tr.gasUsed, tr.failed = bytes.Clone(output), gasUsed, reverted
				}
			},
		}
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27)})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(1_800_000_000, 0),
			Producer:       identityset.Address(27),
			GasLimit:       10_000_000,
		})
		ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100})
		ctx = protocol.WithVMConfigCtx(ctx, vm.Config{Tracer: hooks})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
			DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
				return nil, nil
			},
		})
		r.Equal(height >= fork, protocol.MustGetFeatureCtx(ctx).EnablePQVerifierPrecompile)
		elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(0)).SetGasLimit(gasLimit).
			SetAction(action.NewExecution(to.String(), big.NewInt(0), in)).Build()
		retval, receipt, err := ExecuteContract(ctx, sm, elp)
		r.NoError(err)
		return receipt, retval, tr
	}
	for _, name := range names {
		t.Run("fork-1 "+name, func(t *testing.T) {
			r := require.New(t)
			receipt, retval, tr := execute(t, fork-1, inputs[name])
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
			r.Empty(retval)
			r.True(tr.entered)
			r.Empty(tr.output)
			r.Zero(tr.gasUsed)
			r.False(tr.failed)
		})
	}
	for _, name := range names {
		t.Run("fork "+name, func(t *testing.T) {
			r := require.New(t)
			receipt, retval, tr := execute(t, fork, inputs[name])
			r.True(tr.entered)
			if name == "malformed" {
				r.Equal(uint64(iotextypes.ReceiptStatus_ErrUnknown), receipt.Status)
				r.Empty(retval)
				r.True(tr.failed)
				// the failing call burns all gas left after the intrinsic cost
				r.Equal(uint64(gasLimit), receipt.GasConsumed)
				return
			}
			want := pqWord(0)
			if name == "valid" {
				want = pqWord(1)
			}
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
			r.Equal(want, retval)
			r.Equal(want, receipt.Output)
			r.Equal(want, tr.output)
			r.False(tr.failed)
			// the call frame is charged the precompile price; the receipt
			// may be raised further to the EIP-7623 calldata floor
			r.Equal(price, tr.gasUsed)
			r.GreaterOrEqual(receipt.GasConsumed, price)
		})
	}
}
