// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package arsenal exposes the compiled Day-1 BunkerNet RV64IM cipher binaries,
// content-addressed corpus manifests, deterministic test-vector signers, and
// reference cryptanalysis solvers for the graduated canary rungs.
package arsenal

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	xmss "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/xmss10"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// CipherID identifies one of the Day-1 BunkerNet RV64IM ciphers.
type CipherID string

const (
	CipherMLDSA44           CipherID = "ml_dsa_44"
	CipherXMSS10192         CipherID = "xmss_10_192"
	CipherLamportOTS256     CipherID = "lamport_ots_256"
	CipherCanaryRung1Trunc  CipherID = "canary_rung1_trunc24"
	CipherCanaryRung2Tiny   CipherID = "canary_rung2_tiny_lwe"
	CipherCanaryRung3Affine CipherID = "canary_rung3_affine_leak"
)

// CipherDescriptor describes a compiled RV64IM cipher verifier ready for
// 0x670001 registration and 0x670002 BountyVault instantiation.
type CipherDescriptor struct {
	ID            CipherID
	Name          string
	Family        string
	IsCanary      bool
	Rung          int
	Kind          bunkernet.SchemeKind
	PubKeySize    uint32
	SigSize       uint32
	MaxVerifyGas  uint64
	Code          []byte
	CodeHash      common.Hash
	CodeSHA256    [32]byte
	ManifestJSON  []byte
	CorpusURI     string
	MetadataURI   string
	PublicKey     func(seed []byte) ([]byte, error)
	Sign          func(seed []byte, digest [32]byte) (pk []byte, sig []byte, err error)
	SignSelfTests func(seed []byte, da, db [32]byte) (pk, sigA, sigB []byte, err error)
}

// DefaultMaxVerifyGas provides safe per-cipher verification ceilings.
var (
	ErrUnknownCipher = errors.New("arsenal: unknown cipher id")
)

func testdataDir() string {
	if _, file, _, ok := runtime.Caller(0); ok {
		cand := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "rv64im", "testdata"))
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand
		}
	}
	for _, p := range []string{
		filepath.Join("pkg", "rv64im", "testdata"),
		filepath.Join("..", "rv64im", "testdata"),
		filepath.Join("..", "..", "rv64im", "testdata"),
	} {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return filepath.Join("pkg", "rv64im", "testdata")
}

//go:embed assets/*.bin assets/*.manifest.json
var embeddedAssets embed.FS

// LoadModule reads and validates a compiled RV64IM verifier binary by ID
// from embedded assets (falling back to testdata when present).
func LoadModule(id CipherID) ([]byte, error) {
	code, err := embeddedAssets.ReadFile("assets/" + string(id) + ".bin")
	if err != nil {
		path := filepath.Join(testdataDir(), string(id)+".bin")
		code, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("arsenal: read %s: %w", path, err)
		}
	}
	if err := rv64im.ValidateCode(code); err != nil {
		return nil, fmt.Errorf("arsenal: invalid module %s: %w", id, err)
	}
	return bytes.Clone(code), nil
}

// LoadCorpusManifest loads the embedded content-addressed qualification manifest
// and returns its canonical sha256:<hex>#bunkernet/<id> URI.
func LoadCorpusManifest(id CipherID) ([]byte, string, error) {
	raw, err := embeddedAssets.ReadFile("assets/" + string(id) + ".manifest.json")
	if err != nil {
		return nil, "", fmt.Errorf("arsenal: read embedded manifest %s: %w", id, err)
	}
	sum := sha256.Sum256(raw)
	uri := "sha256:" + hex.EncodeToString(sum[:]) + "#bunkernet/" + string(id)
	return bytes.Clone(raw), uri, nil
}

func examplesDir() string {
	return filepath.Clean(filepath.Join(testdataDir(), "..", "examples"))
}

func sha256FileHex(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

// CorpusABI describes the deterministic RV64IM 0x67000C ABI parameters committed
// inside each cipher's qualification corpus manifest.
type CorpusABI struct {
	Selector     uint64 `json:"selector"`
	PubKeyBytes  uint32 `json:"pubkey_bytes"`
	DigestBytes  uint32 `json:"digest_bytes"`
	SigBytes     uint32 `json:"sig_bytes"`
	MaxVerifyGas uint64 `json:"max_verify_gas"`
}

// CorpusManifest commits the public source, build recipe, compiled binary,
// and 0x67000C ABI specification required for IIP-67 qualification.
type CorpusManifest struct {
	Schema            string    `json:"schema"`
	CipherID          CipherID  `json:"cipher_id"`
	Name              string    `json:"name"`
	Family            string    `json:"family"`
	SourceSHA256      string    `json:"source_sha256"`
	CargoTomlSHA256   string    `json:"cargo_toml_sha256"`
	BuildScriptSHA256 string    `json:"build_script_sha256"`
	LinkerSHA256      string    `json:"linker_sha256"`
	BinarySHA256      string    `json:"binary_sha256"`
	BinaryKeccak256   string    `json:"binary_keccak256"`
	ABI               CorpusABI `json:"abi"`
}

// BuildCorpusManifest serializes the deterministic qualification manifest and
// computes its sha256:<64-hex>#bunkernet/<id> URI.
func BuildCorpusManifest(id CipherID, name, family string, pkSize, sigSize uint32, maxGas uint64, code []byte) ([]byte, string, error) {
	exDir := examplesDir()
	srcHash, err := sha256FileHex(filepath.Join(exDir, string(id), "src", "main.rs"))
	if err != nil {
		return nil, "", fmt.Errorf("arsenal: manifest source %s: %w", id, err)
	}
	cargoHash, err := sha256FileHex(filepath.Join(exDir, string(id), "Cargo.toml"))
	if err != nil {
		return nil, "", fmt.Errorf("arsenal: manifest cargo %s: %w", id, err)
	}
	buildHash, err := sha256FileHex(filepath.Join(exDir, "build.sh"))
	if err != nil {
		return nil, "", fmt.Errorf("arsenal: manifest build.sh: %w", err)
	}
	linkerHash, err := sha256FileHex(filepath.Join(exDir, "linker.ld"))
	if err != nil {
		return nil, "", fmt.Errorf("arsenal: manifest linker.ld: %w", err)
	}
	binSHA := sha256.Sum256(code)
	binKeccak := crypto.Keccak256Hash(code)
	m := CorpusManifest{
		Schema:            "IoTeX-BunkerNet-CorpusManifest-v1",
		CipherID:          id,
		Name:              name,
		Family:            family,
		SourceSHA256:      srcHash,
		CargoTomlSHA256:   cargoHash,
		BuildScriptSHA256: buildHash,
		LinkerSHA256:      linkerHash,
		BinarySHA256:      hex.EncodeToString(binSHA[:]),
		BinaryKeccak256:   binKeccak.Hex(),
		ABI: CorpusABI{
			Selector:     rv64im.SelectorVerify,
			PubKeyBytes:  pkSize,
			DigestBytes:  32,
			SigBytes:     sigSize,
			MaxVerifyGas: maxGas,
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	uri := "sha256:" + hex.EncodeToString(sum[:]) + "#bunkernet/" + string(id)
	return raw, uri, nil
}

// Day1Arsenal returns all 6 Day-1 BunkerNet RV64IM ciphers (3 shield-grade
// post-quantum verifiers + 3 graduated breakable canary targets).
func Day1Arsenal() ([]CipherDescriptor, error) {
	specs := []struct {
		id         CipherID
		name       string
		family     string
		isCanary   bool
		rung       int
		pkSize     uint32
		sigSize    uint32
		maxGas     uint64
		pubKeyFn   func([]byte) ([]byte, error)
		signFn     func([]byte, [32]byte) ([]byte, []byte, error)
		selfTestFn func([]byte, [32]byte, [32]byte) ([]byte, []byte, []byte, error)
	}{
		{
			id:         CipherMLDSA44,
			name:       "ML-DSA-44",
			family:     "Module-Lattice (FIPS 204)",
			pkSize:     mldsa44.PublicKeySize,
			sigSize:    mldsa44.SignatureSize,
			maxGas:     rv64im.MaxVerifyGasMainnet,
			pubKeyFn:   mlDSA44PublicKey,
			signFn:     mlDSA44Sign,
			selfTestFn: signPairFromSingle(mlDSA44Sign),
		},
		{
			id:      CipherXMSS10192,
			name:    "XMSS-SHA2_10_192",
			family:  "Stateful Hash-Based (SP 800-208)",
			pkSize:  xmss.PubKeySize,
			sigSize: xmss.SigSizeH10,
			// Single verification measures ~8.8M gas (< 15M Sandbox cap on BunkerNet).
			// Note: 0x670002 createSignatureVault runs 3 full verifications (~27M RequiredGas),
			// requiring a BunkerNet block gas ceiling >= 30M (e.g., TsunamiBlockGasLimit = 50M).
			maxGas:     15000000,
			pubKeyFn:   xmss10192PublicKey,
			signFn:     xmss10192Sign,
			selfTestFn: xmss10192SignPair,
		},
		{
			id:         CipherLamportOTS256,
			name:       "Lamport-HORS-SHA256",
			family:     "Hash-Based OTS (SHA-256)",
			pkSize:     lamportPKSize,
			sigSize:    lamportSigSize,
			maxGas:     250000,
			pubKeyFn:   lamportPublicKey,
			signFn:     lamportSign,
			selfTestFn: signPairFromSingle(lamportSign),
		},
		{
			id:         CipherCanaryRung1Trunc,
			name:       "Canary-Rung1-Trunc20-WOTS",
			family:     "Canary (Truncated MAC WOTS)",
			isCanary:   true,
			rung:       1,
			pkSize:     32,
			sigSize:    288,
			maxGas:     2000000,
			pubKeyFn:   rung1PublicKey,
			signFn:     rung1Sign,
			selfTestFn: signPairFromSingle(rung1Sign),
		},
		{
			id:         CipherCanaryRung2Tiny,
			name:       "Canary-Rung2-TinyLWE-q97",
			family:     "Canary (Small-Dimension SIS/LWE)",
			isCanary:   true,
			rung:       2,
			pkSize:     22,
			sigSize:    44,
			maxGas:     2000000,
			pubKeyFn:   rung2PublicKey,
			signFn:     rung2Sign,
			selfTestFn: signPairFromSingle(rung2Sign),
		},
		{
			id:         CipherCanaryRung3Affine,
			name:       "Canary-Rung3-AffineLeak",
			family:     "Canary (Affine-LCG Nonce Bias)",
			isCanary:   true,
			rung:       3,
			pkSize:     80,
			sigSize:    96,
			maxGas:     2000000,
			pubKeyFn:   rung3PublicKey,
			signFn:     rung3Sign,
			selfTestFn: rung3SignPair,
		},
	}

	out := make([]CipherDescriptor, 0, len(specs))
	for _, sp := range specs {
		code, err := LoadModule(sp.id)
		if err != nil {
			return nil, err
		}
		codeSHA := sha256.Sum256(code)
		manifestJSON, corpusURI, err := LoadCorpusManifest(sp.id)
		if err != nil {
			return nil, err
		}
		out = append(out, CipherDescriptor{
			ID:            sp.id,
			Name:          sp.name,
			Family:        sp.family,
			IsCanary:      sp.isCanary,
			Rung:          sp.rung,
			Kind:          bunkernet.Signature,
			PubKeySize:    sp.pkSize,
			SigSize:       sp.sigSize,
			MaxVerifyGas:  sp.maxGas,
			Code:          code,
			CodeHash:      crypto.Keccak256Hash(code),
			CodeSHA256:    codeSHA,
			ManifestJSON:  manifestJSON,
			CorpusURI:     corpusURI,
			MetadataURI:   corpusURI,
			PublicKey:     sp.pubKeyFn,
			Sign:          sp.signFn,
			SignSelfTests: sp.selfTestFn,
		})
	}
	return out, nil
}

// GetCipher loads a single cipher descriptor by ID.
func GetCipher(id CipherID) (CipherDescriptor, error) {
	all, err := Day1Arsenal()
	if err != nil {
		return CipherDescriptor{}, err
	}
	for _, c := range all {
		if c.ID == id {
			return c, nil
		}
	}
	return CipherDescriptor{}, ErrUnknownCipher
}

func signPairFromSingle(fn func([]byte, [32]byte) ([]byte, []byte, error)) func([]byte, [32]byte, [32]byte) ([]byte, []byte, []byte, error) {
	return func(seed []byte, da, db [32]byte) ([]byte, []byte, []byte, error) {
		pk, sigA, err := fn(seed, da)
		if err != nil {
			return nil, nil, nil, err
		}
		_, sigB, err := fn(seed, db)
		if err != nil {
			return nil, nil, nil, err
		}
		return pk, sigA, sigB, nil
	}
}

// --- 1. ML-DSA-44 (FIPS 204 via cloudflare/circl) ---

func deriveSeed32(domain string, seed []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(seed)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func mlDSA44PublicKey(seed []byte) ([]byte, error) {
	s := deriveSeed32("ML-DSA-44:", seed)
	pk, _ := mldsa44.NewKeyFromSeed(&s)
	return pk.Bytes(), nil
}

func mlDSA44Sign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	s := deriveSeed32("ML-DSA-44:", seed)
	pk, sk := mldsa44.NewKeyFromSeed(&s)
	sig := make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(sk, digest[:], nil, false, sig); err != nil {
		return nil, nil, err
	}
	return pk.Bytes(), sig, nil
}

// --- 2. XMSS-SHA2_10_192 (pkg/pqcrypto/xmss) ---

func xmssSeeds(seed []byte) (skSeed, skPRF, pubSeed []byte) {
	h1 := deriveSeed32("XMSS-SK:", seed)
	h2 := deriveSeed32("XMSS-PRF:", seed)
	h3 := deriveSeed32("XMSS-PUB:", seed)
	return h1[:xmss.N], h2[:xmss.N], h3[:xmss.N]
}

func xmss10192PublicKey(seed []byte) ([]byte, error) {
	s1, s2, s3 := xmssSeeds(seed)
	signer, err := xmss.GenerateTreeParallel(s1, s2, s3, 10, 0)
	if err != nil {
		return nil, err
	}
	defer signer.Close()
	return signer.PublicKeyBytes(), nil
}

func xmss10192Sign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	s1, s2, s3 := xmssSeeds(seed)
	signer, err := xmss.GenerateTreeParallel(s1, s2, s3, 10, 0)
	if err != nil {
		return nil, nil, err
	}
	defer signer.Close()
	_, sig, err := signer.SignNext(digest[:])
	if err != nil {
		return nil, nil, err
	}
	return signer.PublicKeyBytes(), sig, nil
}

func xmss10192SignPair(seed []byte, da, db [32]byte) ([]byte, []byte, []byte, error) {
	s1, s2, s3 := xmssSeeds(seed)
	signer, err := xmss.GenerateTreeParallel(s1, s2, s3, 10, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	defer signer.Close()
	_, sigA, err := signer.SignNext(da[:])
	if err != nil {
		return nil, nil, nil, err
	}
	_, sigB, err := signer.SignNext(db[:])
	if err != nil {
		return nil, nil, nil, err
	}
	return signer.PublicKeyBytes(), sigA, sigB, nil
}

// --- 3. Lamport-HORS-SHA256 (< 200k gas) ---
//
// Parameters: T = 1024 80-bit (10-byte) leaf commitments, K = 16 reveals.
// Explicit security target: 2^96 classical subset-resilience for single-use
// OTS, and (1024/32)^16 = 2^80 classical subset-resilience even after two
// published BunkerNet self-test signatures (da, db).

const (
	lamportLeaves    = 1024
	lamportReveal    = 16
	lamportLeafBytes = 10
	lamportPKSize    = lamportLeaves * lamportLeafBytes
	lamportSigSize   = lamportReveal * lamportLeafBytes
)

func lamportSecretsAndPK(seed []byte) (sk [lamportLeaves][lamportLeafBytes]byte, pk []byte) {
	master := deriveSeed32("LAMPORT-HORS-v2:", seed)
	pk = make([]byte, lamportPKSize)
	for i := 0; i < lamportLeaves; i++ {
		var buf [4 + 4 + 32]byte
		copy(buf[0:4], "LMSK")
		binary.BigEndian.PutUint32(buf[4:8], uint32(i))
		copy(buf[8:40], master[:])
		s := sha256.Sum256(buf[:])
		copy(sk[i][:], s[:lamportLeafBytes])

		var lbuf [4 + 4 + lamportLeafBytes]byte
		copy(lbuf[0:4], "LMP2")
		binary.BigEndian.PutUint32(lbuf[4:8], uint32(i))
		copy(lbuf[8:8+lamportLeafBytes], sk[i][:])
		c := sha256.Sum256(lbuf[:])
		copy(pk[i*lamportLeafBytes:(i+1)*lamportLeafBytes], c[:lamportLeafBytes])
	}
	return sk, pk
}

func lamportIndices(digest [32]byte, pkPrefix []byte) [lamportReveal]uint16 {
	var in [4 + 32 + 16]byte
	copy(in[0:4], "LMP1")
	copy(in[4:36], digest[:])
	copy(in[36:52], pkPrefix[:16])
	h := sha256.Sum256(in[:])

	var st [8]uint32
	for i := 0; i < 8; i++ {
		st[i] = binary.BigEndian.Uint32(h[i*4 : (i+1)*4])
	}
	var out [lamportReveal]uint16
	bitPos := 0
	for i := 0; i < lamportReveal; i++ {
		wIdx := bitPos >> 5
		bOff := bitPos & 31
		var raw uint32
		if bOff <= 22 {
			raw = (st[wIdx] >> (22 - bOff)) & 0x3ff
		} else {
			hi := (st[wIdx] << (bOff - 22)) & 0x3ff
			lo := st[wIdx+1] >> (54 - bOff)
			raw = (hi | lo) & 0x3ff
		}
		out[i] = uint16(raw)
		bitPos += 10
	}
	return out
}

func lamportPublicKey(seed []byte) ([]byte, error) {
	_, pk := lamportSecretsAndPK(seed)
	return pk, nil
}

func lamportSign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	sk, pk := lamportSecretsAndPK(seed)
	idxs := lamportIndices(digest, pk[:16])
	sig := make([]byte, lamportSigSize)
	for i, idx := range idxs {
		copy(sig[i*lamportLeafBytes:(i+1)*lamportLeafBytes], sk[idx][:])
	}
	return pk, sig, nil
}

// --- 4. Canary Rung 1: Truncated 20-bit MAC WOTS ---

func rung1Chain(seed [32]byte, chainIdx, start, end uint8) [32]byte {
	cur := seed
	for step := start; step < end; step++ {
		h := sha256.New()
		h.Write([]byte{'R', '1', 'C', 'H', chainIdx, step})
		h.Write(cur[:])
		copy(cur[:], h.Sum(nil))
	}
	return cur
}

func rung1Keygen(seed []byte) (sk [8][32]byte, pk []byte) {
	master := deriveSeed32("RUNG1-SEED:", seed)
	pkH := sha256.New()
	pkH.Write([]byte("IoTeX-Rung1-PK-v1"))
	for i := 0; i < 8; i++ {
		h := sha256.New()
		h.Write([]byte{'R', '1', 'S', 'K', byte(i)})
		h.Write(master[:])
		copy(sk[i][:], h.Sum(nil))
		tip := rung1Chain(sk[i], uint8(i), 0, 15)
		pkH.Write(tip[:])
	}
	pk = pkH.Sum(nil)
	return sk, pk
}

func rung1MacDigits(pk []byte, digest [32]byte, salt [32]byte) [8]uint8 {
	h := sha256.New()
	h.Write([]byte("IoTeX-Rung1-MAC-v1"))
	h.Write(pk)
	h.Write(digest[:])
	h.Write(salt[:])
	mac := h.Sum(nil)
	var d [8]uint8
	d[0] = (mac[0] >> 4) & 0x0f
	d[1] = mac[0] & 0x0f
	d[2] = (mac[1] >> 4) & 0x0f
	d[3] = mac[1] & 0x0f
	d[4] = (mac[2] >> 4) & 0x0f
	var csum uint32
	for i := 0; i < 5; i++ {
		csum += uint32(15 - d[i])
	}
	d[5] = uint8((csum >> 8) & 0x0f)
	d[6] = uint8((csum >> 4) & 0x0f)
	d[7] = uint8(csum & 0x0f)
	return d
}

func rung1PublicKey(seed []byte) ([]byte, error) {
	_, pk := rung1Keygen(seed)
	return pk, nil
}

func rung1Sign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	sk, pk := rung1Keygen(seed)
	salt := deriveSeed32("RUNG1-SALT:", append(append([]byte(nil), seed...), digest[:]...))
	digits := rung1MacDigits(pk, digest, salt)
	sig := make([]byte, 32+8*32)
	copy(sig[:32], salt[:])
	for i := 0; i < 8; i++ {
		val := rung1Chain(sk[i], uint8(i), 0, digits[i])
		copy(sig[32+i*32:32+(i+1)*32], val[:])
	}
	return pk, sig, nil
}

// --- 5. Canary Rung 2: Tiny LWE/SIS (6x12, q=97, B=8) ---

const (
	rung2Q     = 97
	rung2Rows  = 6
	rung2Cols  = 12
	rung2Bound = 8
)

func rung2ExpandA(seedA []byte) [rung2Rows][rung2Cols]int {
	h := sha256.New()
	h.Write([]byte("RUNG2-RING-A"))
	h.Write(seedA)
	d := h.Sum(nil)
	var a0, a1 [rung2Rows]int
	for i := 0; i < rung2Rows; i++ {
		a0[i] = int(binary.LittleEndian.Uint16(d[2*i:2*i+2])) % rung2Q
		a1[i] = int(binary.LittleEndian.Uint16(d[12+2*i:12+2*i+2])) % rung2Q
	}
	var A [rung2Rows][rung2Cols]int
	for r := 0; r < rung2Rows; r++ {
		for j := 0; j < rung2Rows; j++ {
			if r >= j {
				A[r][j] = a0[r-j]
				A[r][rung2Rows+j] = a1[r-j]
			} else {
				A[r][j] = modRung2(-a0[rung2Rows+r-j])
				A[r][rung2Rows+j] = modRung2(-a1[rung2Rows+r-j])
			}
		}
	}
	return A
}

func modRung2(x int) int {
	r := x % rung2Q
	if r < 0 {
		r += rung2Q
	}
	return r
}

func rung2Keygen(seed []byte) (seedA []byte, s [rung2Cols]int, pk []byte) {
	sd := sha256.Sum256(append([]byte("RUNG2-KEY:"), seed...))
	seedA = sd[:16]
	A := rung2ExpandA(seedA)
	for j := 0; j < rung2Cols; j++ {
		s[j] = int(sd[16+j]%3) - 1
	}
	pk = make([]byte, 22)
	copy(pk[:16], seedA)
	for i := 0; i < rung2Rows; i++ {
		acc := 0
		for j := 0; j < rung2Cols; j++ {
			acc += A[i][j] * s[j]
		}
		pk[16+i] = byte(modRung2(acc))
	}
	return seedA, s, pk
}

func rung2ChallengeHash(pk []byte, digest [32]byte, w []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("IoTeX-CanaryRung2-v3"))
	h.Write(pk)
	h.Write(digest[:])
	h.Write(w)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func rung2ChallengeFromHash(cHash [32]byte) [rung2Rows]int {
	var c [rung2Rows]int
	anyNZ := false
	for i := 0; i < rung2Rows; i++ {
		c[i] = int(cHash[i]%3) - 1
		if c[i] != 0 {
			anyNZ = true
		}
	}
	if !anyNZ {
		c[0] = 1
	}
	return c
}

func rung2RingMul(a, b [rung2Rows]int) [rung2Rows]int {
	var out [rung2Rows]int
	for i := 0; i < rung2Rows; i++ {
		for j := 0; j < rung2Rows; j++ {
			p := a[i] * b[j]
			if i+j < rung2Rows {
				out[i+j] += p
			} else {
				out[i+j-rung2Rows] -= p
			}
		}
	}
	return out
}

func rung2PublicKey(seed []byte) ([]byte, error) {
	_, _, pk := rung2Keygen(seed)
	return pk, nil
}

func rung2Sign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	seedA, s, pk := rung2Keygen(seed)
	A := rung2ExpandA(seedA)
	ySeed := sha256.Sum256(append(append([]byte("RUNG2-Y:"), seed...), digest[:]...))
	var y [rung2Cols]int
	for j := 0; j < rung2Cols; j++ {
		y[j] = int(ySeed[j]%5) - 2 // [-2, 2]; ||c*s||_inf <= 6 so |z| <= 8
	}
	w := make([]byte, rung2Rows)
	for i := 0; i < rung2Rows; i++ {
		acc := 0
		for j := 0; j < rung2Cols; j++ {
			acc += A[i][j] * y[j]
		}
		w[i] = byte(modRung2(acc))
	}
	cHash := rung2ChallengeHash(pk, digest, w)
	c := rung2ChallengeFromHash(cHash)
	var s0, s1 [rung2Rows]int
	copy(s0[:], s[:rung2Rows])
	copy(s1[:], s[rung2Rows:])
	cs0 := rung2RingMul(c, s0)
	cs1 := rung2RingMul(c, s1)
	sig := make([]byte, 44)
	copy(sig[:32], cHash[:])
	for i := 0; i < rung2Rows; i++ {
		sig[32+i] = byte(int8(y[i] + cs0[i]))
		sig[32+rung2Rows+i] = byte(int8(y[rung2Rows+i] + cs1[i]))
	}
	return pk, sig, nil
}

// --- 6. Canary Rung 3: Affine-LCG Nonce-Biased Lattice (16x32, q=8380417, B=4096) ---

const (
	rung3Q     = 8380417
	rung3Rows  = 16
	rung3Cols  = 32
	rung3Bound = 4096
)

func modRung3(x int64) int64 {
	r := x % rung3Q
	if r < 0 {
		r += rung3Q
	}
	return r
}

func rung3ExpandA(seedA []byte) [rung3Rows][rung3Cols]int64 {
	var A [rung3Rows][rung3Cols]int64
	for i := 0; i < rung3Rows; i++ {
		for blk := 0; blk < 4; blk++ {
			h := sha256.New()
			h.Write([]byte("RUNG3-A"))
			h.Write(seedA)
			h.Write([]byte{byte(i), byte(blk)})
			d := h.Sum(nil)
			for k := 0; k < 8; k++ {
				A[i][blk*8+k] = int64(binary.LittleEndian.Uint32(d[4*k:4*k+4])) % rung3Q
			}
		}
	}
	return A
}

func rung3Keygen(seed []byte) (seedA []byte, s [rung3Cols]int64, pk []byte) {
	sd := sha256.Sum256(append([]byte("RUNG3-KEY:"), seed...))
	sk := sha256.Sum256(append([]byte("RUNG3-SK:"), seed...))
	seedA = sd[:16]
	A := rung3ExpandA(seedA)
	for j := 0; j < rung3Cols; j++ {
		s[j] = int64(sk[j]%3) - 1
	}
	pk = make([]byte, 80)
	copy(pk[:16], seedA)
	for i := 0; i < rung3Rows; i++ {
		var acc int64
		for j := 0; j < rung3Cols; j++ {
			acc += A[i][j] * s[j]
		}
		binary.LittleEndian.PutUint32(pk[16+4*i:], uint32(modRung3(acc)))
	}
	return seedA, s, pk
}

func rung3ChallengeHash(pk []byte, digest [32]byte, wBytes []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("IoTeX-CanaryRung3-v2"))
	h.Write(pk)
	h.Write(digest[:])
	h.Write(wBytes)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func rung3ChallengeFromHash(cHash []byte) int64 {
	return int64(binary.LittleEndian.Uint16(cHash[:2])%1023) + 1
}

func rung3SignWithY(A [rung3Rows][rung3Cols]int64, s [rung3Cols]int64, pk []byte, digest [32]byte, y [rung3Cols]int64) ([]byte, int64) {
	var wBytes [64]byte
	for i := 0; i < rung3Rows; i++ {
		var acc int64
		for j := 0; j < rung3Cols; j++ {
			acc += A[i][j] * y[j]
		}
		binary.LittleEndian.PutUint32(wBytes[4*i:], uint32(modRung3(acc)))
	}
	cHash := rung3ChallengeHash(pk, digest, wBytes[:])
	c := rung3ChallengeFromHash(cHash[:])
	sig := make([]byte, 96)
	copy(sig[:32], cHash[:])
	for j := 0; j < rung3Cols; j++ {
		binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(int16(y[j]+c*s[j])))
	}
	return sig, c
}

func rung3BaseY(seed []byte) [rung3Cols]int64 {
	ySeed := sha256.Sum256(append([]byte("RUNG3-AFFINE-Y0:"), seed...))
	var y [rung3Cols]int64
	for j := 0; j < rung3Cols; j++ {
		v := int64(binary.LittleEndian.Uint16([]byte{ySeed[j%32], ySeed[(j+7)%32]}))
		y[j] = (v % 1025) - 512 // [-512, 512] -> 2*y + 1 in [-1023, 1025], |z| <= 2048 < 4096
	}
	return y
}

func rung3PublicKey(seed []byte) ([]byte, error) {
	_, _, pk := rung3Keygen(seed)
	return pk, nil
}

func rung3Sign(seed []byte, digest [32]byte) ([]byte, []byte, error) {
	seedA, s, pk := rung3Keygen(seed)
	A := rung3ExpandA(seedA)
	y := rung3BaseY(seed)
	sig, _ := rung3SignWithY(A, s, pk, digest, y)
	return pk, sig, nil
}

func rung3SignPair(seed []byte, da, db [32]byte) ([]byte, []byte, []byte, error) {
	seedA, s, pk := rung3Keygen(seed)
	A := rung3ExpandA(seedA)
	yA := rung3BaseY(seed)
	return rung3SignPairWithInitialY(A, s, pk, da, db, yA)
}

func rung3SignPairWithInitialY(A [rung3Rows][rung3Cols]int64, s [rung3Cols]int64, pk []byte, da, db [32]byte, yA [rung3Cols]int64) ([]byte, []byte, []byte, error) {
	for retry := 0; retry < 16; retry++ {
		var yB [rung3Cols]int64
		for j := 0; j < rung3Cols; j++ {
			yB[j] = 2*yA[j] + 1
		}
		sigA, cA := rung3SignWithY(A, s, pk, da, yA)
		sigB, cB := rung3SignWithY(A, s, pk, db, yB)
		if modRung3(cB-2*cA) != 0 {
			return pk, sigA, sigB, nil
		}
		// Preserve the exact y_B = 2*y_A + 1 affine relation while perturbing y_A
		// within [-512, 512] so c_B != 2*c_A (mod Q).
		if yA[0] >= 512 {
			yA[0] -= 1
		} else {
			yA[0] += 1
		}
	}
	return nil, nil, nil, ErrSolveFailed
}
