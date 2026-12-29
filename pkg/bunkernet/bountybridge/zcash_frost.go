// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"crypto/ecdsa"
	cryptorand "crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/crypto"
)

const (
	frostDomainRho  = "FROST-secp256k1-SHA256-v1-rho"
	frostDomainChal = "FROST-secp256k1-SHA256-v1-chal"

	// FROSTSignatureBytes is the serialized length of (R_33 || z_32).
	FROSTSignatureBytes = 65
)

// FROSTInvalidShareError reports identifiable abort when a signer submits a corrupt share z_i.
type FROSTInvalidShareError struct {
	CulpritID uint16
	Reason    string
}

func (e *FROSTInvalidShareError) Error() string {
	return fmt.Sprintf("frost: invalid signature share from participant %d (%s)", e.CulpritID, e.Reason)
}

// FROSTKeyShare holds one participant's secret & public verification share in a t-of-n FROST group.
type FROSTKeyShare struct {
	ID            uint16
	SecretShare   *big.Int
	PublicShare33 [33]byte
	GroupPubKey33 [33]byte
}

// FROSTKeySet holds a complete t-of-n Shamir secret-shared FROST key configuration
// with Feldman VSS polynomial commitments C_0..C_{t-1}.
type FROSTKeySet struct {
	Threshold      int
	Total          int
	GroupPubKey33  [33]byte
	VSSCommitments [][33]byte
	Shares         []*FROSTKeyShare
}

// FROSTCommitment is the public Round-1 commitment published by participant ID.
type FROSTCommitment struct {
	ID  uint16
	D33 [33]byte // hiding commitment D_i = d_i * G
	E33 [33]byte // binding commitment E_i = e_i * G
}

// FROSTNonceState holds the single-use Round-1 secret nonces (d_i, e_i) for one signing session.
// Consumed atomically in Round2Sign and wiped from memory to prevent nonce-reuse attacks.
type FROSTNonceState struct {
	mu   sync.Mutex
	used bool
	id   uint16
	d    *big.Int
	e    *big.Int
	comm FROSTCommitment
}

// FROSTSignatureShare is participant ID's Round-2 response z_i.
type FROSTSignatureShare struct {
	ID uint16
	Z  *big.Int
}

// FROSTSignature is the final aggregated Schnorr threshold signature (R, z) valid under GroupPubKey33.
type FROSTSignature struct {
	R33 [33]byte
	Z   *big.Int
}

func secpOrder() *big.Int {
	return crypto.S256().Params().N
}

func sampleNonZeroScalar(r io.Reader) (*big.Int, error) {
	if r == nil {
		r = cryptorand.Reader
	}
	q := secpOrder()
	qMinus1 := new(big.Int).Sub(q, big.NewInt(1))
	k, err := cryptorand.Int(r, qMinus1)
	if err != nil {
		return nil, err
	}
	return k.Add(k, big.NewInt(1)), nil
}

func scalarBaseMult33(k *big.Int) ([33]byte, *big.Int, *big.Int) {
	q := secpOrder()
	kn := new(big.Int).Mod(k, q)
	var out [33]byte
	if kn.Sign() == 0 {
		return out, nil, nil
	}
	x, y := crypto.S256().ScalarBaseMult(kn.Bytes())
	comp := crypto.CompressPubkey(&ecdsa.PublicKey{Curve: crypto.S256(), X: x, Y: y})
	copy(out[:], comp)
	return out, x, y
}

func decompressPoint33(p33 [33]byte) (*big.Int, *big.Int, error) {
	if p33[0] != 0x02 && p33[0] != 0x03 {
		return nil, nil, errors.New("frost: invalid compressed point prefix")
	}
	pub, err := crypto.DecompressPubkey(p33[:])
	if err != nil || pub == nil || pub.X == nil || pub.Y == nil {
		return nil, nil, errors.New("frost: point decompression failed")
	}
	return pub.X, pub.Y, nil
}

func compressPoint33(x, y *big.Int) ([33]byte, error) {
	var out [33]byte
	if x == nil || y == nil || (x.Sign() == 0 && y.Sign() == 0) {
		return out, errors.New("frost: point at infinity")
	}
	comp := crypto.CompressPubkey(&ecdsa.PublicKey{Curve: crypto.S256(), X: x, Y: y})
	copy(out[:], comp)
	return out, nil
}

// secpAdd safely adds any two secp256k1 curve points, handling identity, P == Q (Double), and P == -Q (Infinity).
func secpAdd(x1, y1, x2, y2 *big.Int) (*big.Int, *big.Int) {
	if x1 == nil || y1 == nil || (x1.Sign() == 0 && y1.Sign() == 0) {
		return x2, y2
	}
	if x2 == nil || y2 == nil || (x2.Sign() == 0 && y2.Sign() == 0) {
		return x1, y1
	}
	curve := crypto.S256()
	if x1.Cmp(x2) == 0 {
		if y1.Cmp(y2) == 0 {
			return curve.Double(x1, y1)
		}
		return nil, nil // P + (-P) = O
	}
	return curve.Add(x1, y1, x2, y2)
}

func secpScalarMult(px, py, k *big.Int) (*big.Int, *big.Int) {
	if px == nil || py == nil {
		return nil, nil
	}
	q := secpOrder()
	kn := new(big.Int).Mod(k, q)
	if kn.Sign() == 0 {
		return nil, nil
	}
	return crypto.S256().ScalarMult(px, py, kn.Bytes())
}

func hashToScalar(domain string, parts ...[]byte) *big.Int {
	h := sha512.New()
	_, _ = h.Write([]byte(domain))
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	sum := h.Sum(nil)
	return new(big.Int).Mod(new(big.Int).SetBytes(sum), secpOrder())
}

// GenerateFROSTKeySet generates a t-of-n Shamir secret-shared FROST(secp256k1) group
// key with Feldman verifiable secret-sharing commitments.
func GenerateFROSTKeySet(threshold, total int, r io.Reader) (*FROSTKeySet, error) {
	if threshold < 2 || total < threshold || total > 255 {
		return nil, fmt.Errorf("frost: invalid threshold parameters (%d-of-%d)", threshold, total)
	}
	q := secpOrder()
	coeffs := make([]*big.Int, threshold)
	vss := make([][33]byte, threshold)
	for k := 0; k < threshold; k++ {
		ak, err := sampleNonZeroScalar(r)
		if err != nil {
			return nil, err
		}
		coeffs[k] = ak
		ck, _, _ := scalarBaseMult33(ak)
		vss[k] = ck
	}
	defer func() {
		for _, c := range coeffs {
			if c != nil {
				c.SetInt64(0)
			}
		}
	}()

	groupPK := vss[0]
	shares := make([]*FROSTKeyShare, total)
	for idx := 1; idx <= total; idx++ {
		x := big.NewInt(int64(idx))
		// Evaluate f(x) = sum_{k=0}^{t-1} a_k * x^k mod q via Horner's method.
		fx := new(big.Int).Set(coeffs[threshold-1])
		for k := threshold - 2; k >= 0; k-- {
			fx.Mul(fx, x)
			fx.Add(fx, coeffs[k])
			fx.Mod(fx, q)
		}
		if fx.Sign() == 0 {
			return nil, errors.New("frost: degenerate zero share sampled")
		}
		pub33, _, _ := scalarBaseMult33(fx)
		sh := &FROSTKeyShare{
			ID:            uint16(idx),
			SecretShare:   fx,
			PublicShare33: pub33,
			GroupPubKey33: groupPK,
		}
		if err := VerifyFROSTKeyShareVSS(sh.ID, sh.SecretShare, sh.PublicShare33, vss); err != nil {
			return nil, err
		}
		shares[idx-1] = sh
	}

	return &FROSTKeySet{
		Threshold:      threshold,
		Total:          total,
		GroupPubKey33:  groupPK,
		VSSCommitments: vss,
		Shares:         shares,
	}, nil
}

// VerifyFROSTKeyShareVSS checks Feldman VSS: secretShare * G == PublicShare33 == sum_{k=0}^{t-1} (id^k * C_k).
func VerifyFROSTKeyShareVSS(id uint16, secretShare *big.Int, pubShare33 [33]byte, vss [][33]byte) error {
	if id == 0 || len(vss) < 2 {
		return errors.New("frost: invalid VSS parameters")
	}
	if secretShare != nil {
		gotPub, _, _ := scalarBaseMult33(secretShare)
		if gotPub != pubShare33 {
			return errors.New("frost: secretShare * G != PublicShare33")
		}
	}
	q := secpOrder()
	idBig := big.NewInt(int64(id))
	xPow := big.NewInt(1)
	var accX, accY *big.Int
	for k := 0; k < len(vss); k++ {
		cx, cy, err := decompressPoint33(vss[k])
		if err != nil {
			return err
		}
		tx, ty := secpScalarMult(cx, cy, xPow)
		accX, accY = secpAdd(accX, accY, tx, ty)
		xPow.Mul(xPow, idBig)
		xPow.Mod(xPow, q)
	}
	exp33, err := compressPoint33(accX, accY)
	if err != nil {
		return err
	}
	if exp33 != pubShare33 {
		return errors.New("frost: Feldman VSS verification failed")
	}
	return nil
}

// Round1Commit generates single-use hiding & binding nonces (d_i, e_i) and commitments (D_i, E_i).
func (s *FROSTKeyShare) Round1Commit(r io.Reader) (FROSTCommitment, *FROSTNonceState, error) {
	if s == nil || s.ID == 0 || s.SecretShare == nil || s.SecretShare.Sign() <= 0 {
		return FROSTCommitment{}, nil, errors.New("frost: invalid participant key share")
	}
	di, err := sampleNonZeroScalar(r)
	if err != nil {
		return FROSTCommitment{}, nil, err
	}
	ei, err := sampleNonZeroScalar(r)
	if err != nil {
		return FROSTCommitment{}, nil, err
	}
	d33, _, _ := scalarBaseMult33(di)
	e33, _, _ := scalarBaseMult33(ei)
	comm := FROSTCommitment{
		ID:  s.ID,
		D33: d33,
		E33: e33,
	}
	st := &FROSTNonceState{
		id:   s.ID,
		d:    di,
		e:    ei,
		comm: comm,
	}
	return comm, st, nil
}

type frostSessionParams struct {
	sortedCommits []FROSTCommitment
	encCommitList []byte
	rho           map[uint16]*big.Int
	Ri            map[uint16][2]*big.Int
	R33           [33]byte
	RX, RY        *big.Int
	challenge     *big.Int
	lambdas       map[uint16]*big.Int
}

func computeFROSTSessionParams(groupPubKey33 [33]byte, msg []byte, commits []FROSTCommitment) (*frostSessionParams, error) {
	if len(commits) < 2 {
		return nil, errors.New("frost: at least 2 signer commitments required")
	}
	if _, _, err := decompressPoint33(groupPubKey33); err != nil {
		return nil, fmt.Errorf("frost: invalid group pubkey: %w", err)
	}
	sorted := make([]FROSTCommitment, len(commits))
	copy(sorted, commits)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	var encList []byte
	for idx, c := range sorted {
		if c.ID == 0 {
			return nil, errors.New("frost: participant ID 0 is forbidden")
		}
		if idx > 0 && c.ID == sorted[idx-1].ID {
			return nil, fmt.Errorf("frost: duplicate participant ID %d", c.ID)
		}
		var idb [2]byte
		binary.BigEndian.PutUint16(idb[:], c.ID)
		encList = append(encList, idb[:]...)
		encList = append(encList, c.D33[:]...)
		encList = append(encList, c.E33[:]...)
	}

	rho := make(map[uint16]*big.Int, len(sorted))
	riMap := make(map[uint16][2]*big.Int, len(sorted))
	var rx, ry *big.Int

	for _, c := range sorted {
		dx, dy, err := decompressPoint33(c.D33)
		if err != nil {
			return nil, fmt.Errorf("frost: bad D_%d: %w", c.ID, err)
		}
		ex, ey, err := decompressPoint33(c.E33)
		if err != nil {
			return nil, fmt.Errorf("frost: bad E_%d: %w", c.ID, err)
		}
		var idb [2]byte
		binary.BigEndian.PutUint16(idb[:], c.ID)
		rhoI := hashToScalar(frostDomainRho, groupPubKey33[:], msg, encList, idb[:])
		if rhoI.Sign() == 0 {
			rhoI.SetInt64(1)
		}
		rho[c.ID] = rhoI

		rhoEx, rhoEy := secpScalarMult(ex, ey, rhoI)
		rix, riy := secpAdd(dx, dy, rhoEx, rhoEy)
		if rix == nil || riy == nil {
			return nil, fmt.Errorf("frost: degenerate R_%d at infinity", c.ID)
		}
		riMap[c.ID] = [2]*big.Int{rix, riy}
		rx, ry = secpAdd(rx, ry, rix, riy)
	}

	r33, err := compressPoint33(rx, ry)
	if err != nil {
		return nil, fmt.Errorf("frost: group commitment R at infinity: %w", err)
	}
	chal := hashToScalar(frostDomainChal, r33[:], groupPubKey33[:], msg)

	// Lagrange interpolation coefficients at x = 0: lambda_i = prod_{j != i} j / (j - i) mod q.
	q := secpOrder()
	lambdas := make(map[uint16]*big.Int, len(sorted))
	for _, ci := range sorted {
		num := big.NewInt(1)
		den := big.NewInt(1)
		xi := big.NewInt(int64(ci.ID))
		for _, cj := range sorted {
			if cj.ID == ci.ID {
				continue
			}
			xj := big.NewInt(int64(cj.ID))
			num.Mul(num, xj)
			num.Mod(num, q)

			diff := new(big.Int).Sub(xj, xi)
			diff.Mod(diff, q)
			den.Mul(den, diff)
			den.Mod(den, q)
		}
		denInv := new(big.Int).ModInverse(den, q)
		if denInv == nil {
			return nil, errors.New("frost: non-invertible Lagrange denominator")
		}
		lam := new(big.Int).Mul(num, denInv)
		lam.Mod(lam, q)
		lambdas[ci.ID] = lam
	}

	return &frostSessionParams{
		sortedCommits: sorted,
		encCommitList: encList,
		rho:           rho,
		Ri:            riMap,
		R33:           r33,
		RX:            rx,
		RY:            ry,
		challenge:     chal,
		lambdas:       lambdas,
	}, nil
}

// Round2Sign computes z_i = d_i + e_i * rho_i + lambda_i * s_i * c (mod q) and immediately
// wipes the single-use nonces (d_i, e_i).
func (s *FROSTKeyShare) Round2Sign(
	nonce *FROSTNonceState,
	msg []byte,
	commits []FROSTCommitment,
) (FROSTSignatureShare, error) {
	if s == nil || nonce == nil {
		return FROSTSignatureShare{}, errors.New("frost: nil key share or nonce state")
	}
	nonce.mu.Lock()
	defer nonce.mu.Unlock()
	if nonce.used || nonce.id != s.ID || nonce.d == nil || nonce.e == nil {
		return FROSTSignatureShare{}, errors.New("frost: nonce state already consumed or mismatched")
	}
	nonce.used = true
	di := new(big.Int).Set(nonce.d)
	ei := new(big.Int).Set(nonce.e)
	nonce.d.SetInt64(0)
	nonce.e.SetInt64(0)
	nonce.d = nil
	nonce.e = nil
	defer func() {
		di.SetInt64(0)
		ei.SetInt64(0)
	}()

	params, err := computeFROSTSessionParams(s.GroupPubKey33, msg, commits)
	if err != nil {
		return FROSTSignatureShare{}, err
	}
	var found bool
	for _, c := range params.sortedCommits {
		if c.ID == s.ID {
			if c.D33 != nonce.comm.D33 || c.E33 != nonce.comm.E33 {
				return FROSTSignatureShare{}, errors.New("frost: commitment list tampered for signer")
			}
			found = true
			break
		}
	}
	if !found {
		return FROSTSignatureShare{}, errors.New("frost: signer absent from commitment list")
	}

	q := secpOrder()
	rhoI := params.rho[s.ID]
	lamI := params.lambdas[s.ID]

	// z_i = d_i + e_i * rho_i + lambda_i * s_i * c (mod q)
	z := new(big.Int).Mul(ei, rhoI)
	z.Add(z, di)
	z.Mod(z, q)

	term := new(big.Int).Mul(lamI, s.SecretShare)
	term.Mod(term, q)
	term.Mul(term, params.challenge)
	term.Mod(term, q)

	z.Add(z, term)
	z.Mod(z, q)
	return FROSTSignatureShare{ID: s.ID, Z: z}, nil
}

// VerifyFROSTSignatureShare verifies z_i * G == R_i + (lambda_i * c mod q) * Y_i.
func VerifyFROSTSignatureShare(
	groupPubKey33 [33]byte,
	signerPubShare33 [33]byte,
	msg []byte,
	commits []FROSTCommitment,
	share FROSTSignatureShare,
) error {
	params, err := computeFROSTSessionParams(groupPubKey33, msg, commits)
	if err != nil {
		return err
	}
	return verifyShareWithParams(params, signerPubShare33, share)
}

func verifyShareWithParams(
	params *frostSessionParams,
	signerPubShare33 [33]byte,
	share FROSTSignatureShare,
) error {
	q := secpOrder()
	if share.Z == nil || share.Z.Sign() < 0 || share.Z.Cmp(q) >= 0 {
		return &FROSTInvalidShareError{CulpritID: share.ID, Reason: "z_i out of scalar field"}
	}
	ri, ok := params.Ri[share.ID]
	if !ok {
		return &FROSTInvalidShareError{CulpritID: share.ID, Reason: "unknown participant ID"}
	}
	yx, yy, err := decompressPoint33(signerPubShare33)
	if err != nil {
		return &FROSTInvalidShareError{CulpritID: share.ID, Reason: "invalid public verification share"}
	}

	_, lhsX, lhsY := scalarBaseMult33(share.Z)
	lamC := new(big.Int).Mul(params.lambdas[share.ID], params.challenge)
	lamC.Mod(lamC, q)
	cyX, cyY := secpScalarMult(yx, yy, lamC)
	rhsX, rhsY := secpAdd(ri[0], ri[1], cyX, cyY)
	if lhsX == nil || rhsX == nil || lhsX.Cmp(rhsX) != 0 || lhsY.Cmp(rhsY) != 0 {
		return &FROSTInvalidShareError{CulpritID: share.ID, Reason: "verification equation z_i*G == R_i + lambda_i*c*Y_i failed"}
	}
	return nil
}

// AggregateFROSTSignature verifies every individual signature share (returning
// *FROSTInvalidShareError pinpointing any corrupt signer), sums z = sum(z_i) mod q,
// and self-verifies the final Schnorr signature (R_33, z) against groupPubKey33.
func AggregateFROSTSignature(
	groupPubKey33 [33]byte,
	pubShares map[uint16][33]byte,
	msg []byte,
	commits []FROSTCommitment,
	shares []FROSTSignatureShare,
	threshold int,
) (*FROSTSignature, error) {
	if len(commits) < threshold || len(shares) != len(commits) {
		return nil, fmt.Errorf("frost: need at least %d matching commitments and shares (got %d/%d)",
			threshold, len(commits), len(shares))
	}
	params, err := computeFROSTSessionParams(groupPubKey33, msg, commits)
	if err != nil {
		return nil, err
	}

	q := secpOrder()
	seen := make(map[uint16]bool, len(shares))
	zSum := new(big.Int)
	for _, sh := range shares {
		if seen[sh.ID] {
			return nil, fmt.Errorf("frost: duplicate signature share from participant %d", sh.ID)
		}
		seen[sh.ID] = true
		pubShare, ok := pubShares[sh.ID]
		if !ok {
			return nil, fmt.Errorf("frost: missing public verification share for participant %d", sh.ID)
		}
		if err := verifyShareWithParams(params, pubShare, sh); err != nil {
			return nil, err
		}
		zSum.Add(zSum, sh.Z)
		zSum.Mod(zSum, q)
	}

	sig := &FROSTSignature{
		R33: params.R33,
		Z:   zSum,
	}
	if !VerifyFROSTSignature(groupPubKey33, msg, sig) {
		return nil, errors.New("frost: aggregated signature failed final group verification")
	}
	return sig, nil
}

// VerifyFROSTSignature verifies a 65-byte FROST(secp256k1) Schnorr signature:
// z * G == R + H_2(R_33 || Y_33 || msg) * Y.
func VerifyFROSTSignature(groupPubKey33 [33]byte, msg []byte, sig *FROSTSignature) bool {
	if sig == nil || sig.Z == nil {
		return false
	}
	q := secpOrder()
	if sig.Z.Sign() <= 0 || sig.Z.Cmp(q) >= 0 {
		return false
	}
	yx, yy, err := decompressPoint33(groupPubKey33)
	if err != nil {
		return false
	}
	rx, ry, err := decompressPoint33(sig.R33)
	if err != nil {
		return false
	}
	chal := hashToScalar(frostDomainChal, sig.R33[:], groupPubKey33[:], msg)
	_, lhsX, lhsY := scalarBaseMult33(sig.Z)
	cyX, cyY := secpScalarMult(yx, yy, chal)
	rhsX, rhsY := secpAdd(rx, ry, cyX, cyY)
	return lhsX != nil && rhsX != nil && lhsX.Cmp(rhsX) == 0 && lhsY.Cmp(rhsY) == 0
}

// MarshalBinary encodes FROSTSignature into 65 canonical bytes: R_33 (33B) || z_be (32B).
func (s *FROSTSignature) MarshalBinary() []byte {
	var out [FROSTSignatureBytes]byte
	copy(out[0:33], s.R33[:])
	if s.Z != nil {
		s.Z.FillBytes(out[33:65])
	}
	return bytes.Clone(out[:])
}

// UnmarshalFROSTSignature parses a 65-byte serialized FROSTSignature.
func UnmarshalFROSTSignature(b []byte) (*FROSTSignature, error) {
	if len(b) != FROSTSignatureBytes {
		return nil, fmt.Errorf("frost: signature must be %d bytes, got %d", FROSTSignatureBytes, len(b))
	}
	if b[0] != 0x02 && b[0] != 0x03 {
		return nil, errors.New("frost: invalid R prefix")
	}
	z := new(big.Int).SetBytes(b[33:65])
	q := secpOrder()
	if z.Sign() <= 0 || z.Cmp(q) >= 0 {
		return nil, errors.New("frost: scalar z out of range")
	}
	var r33 [33]byte
	copy(r33[:], b[0:33])
	if _, _, err := decompressPoint33(r33); err != nil {
		return nil, err
	}
	return &FROSTSignature{R33: r33, Z: z}, nil
}
