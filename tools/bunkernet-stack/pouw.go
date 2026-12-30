// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

const (
	// 10-Year Classical ECC Sunset Schedule (2026 -> 2036, aligned with NIST IR 8547 ECDSA deprecation/disallowance).
	// Total hard-capped Hub supply = 21,000,000 BPQ (zero-value R&D test fuel):
	//   - Genesis System Seed: 180,000 BPQ (0.857% — funds Day-1 protocol vaults, connected-chain escrows, relayer)
	//   - PoUW Curve Reserve:  20,820,000 BPQ (99.143% — emitted over 2-year halving eras: 2,082,000 shares/era * (5 + 2.5 + 1.25 + ...))
	//
	// Time-Anchored Leaky-Bucket Governor prevents flash GPU farms from draining multi-year eras early:
	//   - Target rate: 2,082,000 shares / 730 days (63,072,000s) = 33,010 ShareUnits/sec (~2,852 shares/day = 14,260 BPQ/day in Era 0).
	//   - Max burst backlog: 24 hours (2,852 shares), split 90% open miner bucket + 10% reserved developer browser-drip floor.
	PoUWMaxSupplyBPQ         uint64 = 21_000_000
	PoUWBootstrapBPQ         uint64 = 180_000
	PoUWMiningReserveBPQ     uint64 = 20_820_000
	PoUWShareUnitScale       uint64 = 1_000_000
	PoUWSharesPerEra         uint64 = 2_082_000
	PoUWUnitsPerEra          uint64 = PoUWSharesPerEra * PoUWShareUnitScale // 2,082,000,000,000
	PoUWHalvingPeriodSec     uint64 = 2 * 365 * 86400                       // 63,072,000s (2.0 years per halving; 5 eras = 10 years: 2026-2036)
	PoUWRefillUnitsPerSec    uint64 = 33_010                                // PoUWUnitsPerEra / PoUWHalvingPeriodSec (~2,852.06 shares/day)
	PoUWMaxDailyBucketUnits  uint64 = 2_852 * PoUWShareUnitScale            // 24h rolling burst cap (prevents multi-month idle dump)
	PoUWDevFloorCapUnits     uint64 = 285 * PoUWShareUnitScale              // 10% reserved floor for 1s browser/CLI dev gas drips
	PoUWEra0UnitRewardWei    uint64 = 5_000_000_000_000                     // 5e12 wei * 1e6 = 5e18 wei (5.00 BPQ / Standard Share in Era 0)
	PoUWLightShareUnits      uint64 = 100_000                               // 0.10 Standard Share => 0.50 BPQ in Era 0, 0.25 in Era 1...
	PoUWLightDpBits          int    = 15                                    // ~32,768 EC steps (~0.6-1.2s in Browser WebWorker)
	PoUWDirectReplayMaxSteps uint64 = 131_072
	PoUWCheckpointStride     uint64 = 8_192
	PoUWMaxWalkSteps           uint64        = 1 << 36 // 68.7B steps max per single segment
	PoUWMaxBatchBonusBits      int           = 3       // up to 8x Standard Shares for a single +3 bit deep DP
	PoUWDefaultSoloRevealDelay time.Duration = 10 * time.Second
	PoUWSoloCommitTTL          time.Duration = 24 * time.Hour
)

// ECCTierSpec defines one rung on the Classical ECC Extinction Ladder.
type ECCTierSpec struct {
	Index         int    `json:"index"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Standard      string `json:"standard"`
	Bits          int    `json:"bits"`
	BaseDpBits    int    `json:"baseDpBits"`
	TierBudgetBPQ uint64 `json:"tierBudgetBpq"`
	ExpectedSteps string `json:"expectedSteps"`
	ExpectedDPs   uint64 `json:"expectedDps"`
	PHex          string `json:"p"`
	AHex          string `json:"a"`
	BHex          string `json:"b"`
	NHex          string `json:"n"`
	GxHex         string `json:"gx"`
	GyHex         string `json:"gy"`
	QxHex         string `json:"qx"`
	QyHex         string `json:"qy"`
	QSeed         string `json:"qSeed"`

	p, a, b, n *big.Int
	gx, gy     *big.Int
	qx, qy     *big.Int
	steps      [32]eccStepBranch
}

type eccStepBranch struct {
	Index int    `json:"index"`
	UHex  string `json:"u"`
	VHex  string `json:"v"`
	RxHex string `json:"rx"`
	RyHex string `json:"ry"`

	u, v   *big.Int
	rx, ry *big.Int
}

func mustHexBig(s string) *big.Int {
	clean := strings.TrimPrefix(strings.TrimSpace(s), "0x")
	v, ok := new(big.Int).SetString(clean, 16)
	if !ok {
		panic("invalid hex big.Int: " + s)
	}
	return v
}

func fmtHexBig(v *big.Int) string {
	if v == nil {
		return "0x0"
	}
	return "0x" + v.Text(16)
}

func buildCanonicalLadder() []*ECCTierSpec {
	raw := []*ECCTierSpec{
		{
			Index:         0,
			ID:            "ecc-48",
			Name:          "ECC-48 (secp48k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · Genesis Calibration Rung",
			Bits:          48,
			BaseDpBits:    14,
			TierBudgetBPQ: 6_400,
			ExpectedSteps: "21000000",
			ExpectedDPs:   1280,
			PHex:          "0xe0e87bad0e93",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xe0e87c3734c7",
			GxHex:         "0x4190cf4da3e5",
			GyHex:         "0xbf4539741194",
			QxHex:         "0x8dd3eed0b815",
			QyHex:         "0x9559060d11bc",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-48",
		},
		{
			Index:         1,
			ID:            "ecc-64",
			Name:          "ECC-64 (secp64k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 64-bit Prime Order",
			Bits:          64,
			BaseDpBits:    20,
			TierBudgetBPQ: 20_700,
			ExpectedSteps: "4340000000",
			ExpectedDPs:   4140,
			PHex:          "0xa23edfb245e6793f",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xa23edfb3ace0293f",
			GxHex:         "0x12e986d735f24c67",
			GyHex:         "0x4084eae4eca8bf6c",
			QxHex:         "0x41243041a53078b",
			QyHex:         "0x2f3d13afa08cb28a",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-64",
		},
		{
			Index:         2,
			ID:            "ecc-72",
			Name:          "ECC-72 (secp72k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 72-bit Prime Order",
			Bits:          72,
			BaseDpBits:    23,
			TierBudgetBPQ: 44_400,
			ExpectedSteps: "74500000000",
			ExpectedDPs:   8880,
			PHex:          "0xbcd608ecd359440577",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xbcd608ecc4accddc9b",
			GxHex:         "0x2ccf286da1b4252fd1",
			GyHex:         "0x4edd83c4f8812c3c44",
			QxHex:         "0xb43424169b860e2164",
			QyHex:         "0xaa90bc9e360ed3cb82",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-72",
		},
		{
			Index:         3,
			ID:            "ecc-80",
			Name:          "ECC-80 (secp80k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · Legacy Smartcard Strength",
			Bits:          80,
			BaseDpBits:    25,
			TierBudgetBPQ: 181_500,
			ExpectedSteps: "1218000000000",
			ExpectedDPs:   36300,
			PHex:          "0xc8bea0ea567513723243",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xc8bea0ea5500daee12f5",
			GxHex:         "0xff02e347e23e532d723",
			GyHex:         "0x8a3c2d80cc2a40560594",
			QxHex:         "0x2e63e48cc654912df52f",
			QyHex:         "0xa9ad3999f86ab48b10ee",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-80",
		},
		{
			Index:         4,
			ID:            "ecc-88",
			Name:          "ECC-88 (secp88k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 88-bit Prime Order",
			Bits:          88,
			BaseDpBits:    27,
			TierBudgetBPQ: 588_500,
			ExpectedSteps: "15800000000000",
			ExpectedDPs:   117700,
			PHex:          "0x83bc98db1ce512d20d509b",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0x83bc98db1cfb576802955b",
			GxHex:         "0x1a1f4cac1fb59927b0a37a",
			GyHex:         "0x4e7f10099c813c55e2e686",
			QxHex:         "0x13e0bffa44a2d5098a9d13",
			QyHex:         "0x501a4439db9a0d7298f32",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-88",
		},
		{
			Index:         5,
			ID:            "ecc-96",
			Name:          "ECC-96 (secp96k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 96-bit Prime Order",
			Bits:          96,
			BaseDpBits:    29,
			TierBudgetBPQ: 1_522_500,
			ExpectedSteps: "327000000000000",
			ExpectedDPs:   609000,
			PHex:          "0xdc74039fb6a4f704b0cb3e1f",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xdc74039fb6a3f92ee930efb3",
			GxHex:         "0xab4fde107d6d26dffa3c1387",
			GyHex:         "0x508d781dfad9e336180bbc2e",
			QxHex:         "0x752c3a225d7fb03b8daf4006",
			QyHex:         "0x723f279a2c196dd1c6afaf56",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-96",
		},
		{
			Index:         6,
			ID:            "ecc-104",
			Name:          "ECC-104 (secp104k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 104-bit Prime Order",
			Bits:          104,
			BaseDpBits:    32,
			TierBudgetBPQ: 2_472_500,
			ExpectedSteps: "4250000000000000",
			ExpectedDPs:   989000,
			PHex:          "0x90d7625d6243a1af704b1bb417",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0x90d7625d6243b8243349b78773",
			GxHex:         "0x1de7e06e5e08af9110bb416e23",
			GyHex:         "0x208ce2f17861bb7b974315bd76",
			QxHex:         "0x9a2b366a5a0e6e11cbf12aa7c",
			QyHex:         "0x9082de7fd4275d2007029cd54c",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-104",
		},
		{
			Index:         7,
			ID:            "secp112r1",
			Name:          "secp112r1 (SECG SEC 2)",
			Standard:      "SECG SEC 2 / WTLS Historical 112-bit Standard Curve",
			Bits:          112,
			BaseDpBits:    35,
			TierBudgetBPQ: 4_000_000,
			ExpectedSteps: "83100000000000000",
			ExpectedDPs:   2418000,
			PHex:          "0xdb7c2abf62e35e668076bead208b",
			AHex:          "0xdb7c2abf62e35e668076bead2088",
			BHex:          "0x659ef8ba043916eede8911702b22",
			NHex:          "0xdb7c2abf62e35e7628dfac6561c5",
			GxHex:         "0x09487239995a5ee76b55f9c2f098",
			GyHex:         "0xa89ce5af8724c0a23e0e0ff77500",
			QxHex:         "0x1e1e6dc9dde33a35a7178d3df0ba",
			QyHex:         "0x8659043977232c903a60d8718e04",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-secp112r1",
		},
		{
			Index:         8,
			ID:            "ecc-120",
			Name:          "ECC-120 (secp120k1)",
			Standard:      "CM Koblitz y² = x³ + 7 · 120-bit Prime Order",
			Bits:          120,
			BaseDpBits:    38,
			TierBudgetBPQ: 5_500_000,
			ExpectedSteps: "1406000000000000000",
			ExpectedDPs:   5115000,
			PHex:          "0xf2db3fc5c26293a6246ff9a8e8a023",
			AHex:          "0x0",
			BHex:          "0x7",
			NHex:          "0xf2db3fc5c26293c0089edb4c4e2199",
			GxHex:         "0xceb1b526bd69a034c3d2a0641d9f3b",
			GyHex:         "0x7d533e62c600e3f858b144e9c19952",
			QxHex:         "0x29c4a3374728b14f5e59bfadbafb0",
			QyHex:         "0xec03b3ee0520d3c2377d0d180c04",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-120",
		},
		{
			Index:         9,
			ID:            "secp128r1",
			Name:          "secp128r1 (SECG SEC 2)",
			Standard:      "SECG SEC 2 Historical 128-bit Standard Curve",
			Bits:          128,
			BaseDpBits:    42,
			TierBudgetBPQ: 6_483_500,
			ExpectedSteps: "23100000000000000000",
			ExpectedDPs:   5250000,
			PHex:          "0xfffffffdffffffffffffffffffffffff",
			AHex:          "0xfffffffdfffffffffffffffffffffffc",
			BHex:          "0xe87579c11079f43dd824993c2cee5ed3",
			NHex:          "0xfffffffe0000000075a30d1b9038a115",
			GxHex:         "0x161ff7528b899b2d0c28607ca52c5b86",
			GyHex:         "0xcf5ac8395bafeb13c02da292dded7a83",
			QxHex:         "0x5b96f23b9e7006bbc0f850bb747e0646",
			QyHex:         "0x34c665ae22a6067b99fe6e287e6f7f20",
			QSeed:         "BunkerNet-Classical-Extinction-Target-Q-secp128r1",
		},
	}

	one := big.NewInt(1)
	for _, t := range raw {
		t.p = mustHexBig(t.PHex)
		t.a = mustHexBig(t.AHex)
		t.b = mustHexBig(t.BHex)
		t.n = mustHexBig(t.NHex)
		t.gx = mustHexBig(t.GxHex)
		t.gy = mustHexBig(t.GyHex)
		t.qx = mustHexBig(t.QxHex)
		t.qy = mustHexBig(t.QyHex)

		nMinus1 := new(big.Int).Sub(t.n, one)
		for j := 0; j < 32; j++ {
			hu := sha256.Sum256([]byte(fmt.Sprintf("BunkerNet-PoUW-StepU-v1:%s:%d", t.ID, j)))
			hv := sha256.Sum256([]byte(fmt.Sprintf("BunkerNet-PoUW-StepV-v1:%s:%d", t.ID, j)))
			u := new(big.Int).Mod(new(big.Int).SetBytes(hu[:]), nMinus1)
			u.Add(u, one)
			v := new(big.Int).Mod(new(big.Int).SetBytes(hv[:]), nMinus1)
			v.Add(v, one)

			ugx, ugy := t.scalarMul(u, t.gx, t.gy)
			vqx, vqy := t.scalarMul(v, t.qx, t.qy)
			rx, ry := t.pointAdd(ugx, ugy, vqx, vqy)
			if rx == nil {
				u.Add(u, one)
				ugx, ugy = t.scalarMul(u, t.gx, t.gy)
				rx, ry = t.pointAdd(ugx, ugy, vqx, vqy)
			}
			t.steps[j] = eccStepBranch{
				Index: j,
				UHex:  fmtHexBig(u),
				VHex:  fmtHexBig(v),
				RxHex: fmtHexBig(rx),
				RyHex: fmtHexBig(ry),
				u:     u,
				v:     v,
				rx:    rx,
				ry:    ry,
			}
		}
	}
	return raw
}

func (t *ECCTierSpec) isOnCurve(x, y *big.Int) bool {
	if x == nil || y == nil || x.Sign() < 0 || y.Sign() < 0 || x.Cmp(t.p) >= 0 || y.Cmp(t.p) >= 0 {
		return false
	}
	lhs := new(big.Int).Mul(y, y)
	lhs.Mod(lhs, t.p)

	rhs := new(big.Int).Mul(x, x)
	rhs.Mod(rhs, t.p)
	rhs.Mul(rhs, x)
	rhs.Mod(rhs, t.p)
	if t.a.Sign() != 0 {
		ax := new(big.Int).Mul(t.a, x)
		rhs.Add(rhs, ax)
	}
	rhs.Add(rhs, t.b)
	rhs.Mod(rhs, t.p)
	return lhs.Cmp(rhs) == 0
}

func (t *ECCTierSpec) pointAdd(x1, y1, x2, y2 *big.Int) (*big.Int, *big.Int) {
	if x1 == nil || y1 == nil {
		if x2 == nil || y2 == nil {
			return nil, nil
		}
		return new(big.Int).Set(x2), new(big.Int).Set(y2)
	}
	if x2 == nil || y2 == nil {
		return new(big.Int).Set(x1), new(big.Int).Set(y1)
	}
	var lam, num, den big.Int
	if x1.Cmp(x2) == 0 {
		num.Add(y1, y2)
		num.Mod(&num, t.p)
		if num.Sign() == 0 {
			return nil, nil
		}
		num.Mul(x1, x1)
		num.Mod(&num, t.p)
		num.Mul(&num, big.NewInt(3))
		if t.a.Sign() != 0 {
			num.Add(&num, t.a)
		}
		num.Mod(&num, t.p)

		den.Add(y1, y1)
		den.Mod(&den, t.p)
	} else {
		num.Sub(y2, y1)
		num.Mod(&num, t.p)
		den.Sub(x2, x1)
		den.Mod(&den, t.p)
	}
	if den.ModInverse(&den, t.p) == nil {
		return nil, nil
	}
	lam.Mul(&num, &den)
	lam.Mod(&lam, t.p)

	x3 := new(big.Int).Mul(&lam, &lam)
	x3.Sub(x3, x1)
	x3.Sub(x3, x2)
	x3.Mod(x3, t.p)

	y3 := new(big.Int).Sub(x1, x3)
	y3.Mul(&lam, y3)
	y3.Sub(y3, y1)
	y3.Mod(y3, t.p)
	return x3, y3
}

func (t *ECCTierSpec) scalarMul(k, px, py *big.Int) (*big.Int, *big.Int) {
	if k == nil || k.Sign() == 0 || px == nil || py == nil {
		return nil, nil
	}
	var rx, ry *big.Int
	qx := new(big.Int).Set(px)
	qy := new(big.Int).Set(py)
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			rx, ry = t.pointAdd(rx, ry, qx, qy)
		}
		qx, qy = t.pointAdd(qx, qy, qx, qy)
	}
	return rx, ry
}

func (t *ECCTierSpec) linearPoint(a, b *big.Int) (*big.Int, *big.Int) {
	am := new(big.Int).Mod(a, t.n)
	bm := new(big.Int).Mod(b, t.n)
	ax, ay := t.scalarMul(am, t.gx, t.gy)
	bx, by := t.scalarMul(bm, t.qx, t.qy)
	return t.pointAdd(ax, ay, bx, by)
}

func rhoBranchIndex(x *big.Int) int {
	var w0, w1 uint64
	bits := x.Bits()
	if len(bits) > 0 {
		w0 = uint64(bits[0])
	}
	if len(bits) > 1 {
		w1 = uint64(bits[1])
	}
	var lo64 uint64
	if ^uint(0)>>63 == 1 {
		lo64 = w0
	} else {
		lo64 = w0 | (w1 << 32)
	}
	return int(((lo64 >> 16) ^ (lo64 >> 29) ^ (lo64 >> 41)) & 31)
}

func trailingZeroBitsBig(x *big.Int, maxBits int) int {
	if x == nil || x.Sign() == 0 {
		return maxBits
	}
	tz := int(x.TrailingZeroBits())
	if tz > maxBits {
		return maxBits
	}
	return tz
}

func (t *ECCTierSpec) replayRhoSegment(startA, startB *big.Int, count uint64) (endX, endY, endA, endB *big.Int, err error) {
	a := new(big.Int).Mod(startA, t.n)
	b := new(big.Int).Mod(startB, t.n)
	px, py := t.linearPoint(a, b)
	one := big.NewInt(1)
	if px == nil {
		a.Add(a, one)
		a.Mod(a, t.n)
		px, py = t.linearPoint(a, b)
	}

	var num, den, lam, nx, ny big.Int
	x := new(big.Int).Set(px)
	y := new(big.Int).Set(py)

	for step := uint64(0); step < count; step++ {
		j := rhoBranchIndex(x)
		br := &t.steps[j]

		if x.Cmp(br.rx) == 0 {
			num.Add(y, br.ry)
			num.Mod(&num, t.p)
			if num.Sign() == 0 {
				a.Add(a, one)
				if a.Cmp(t.n) >= 0 {
					a.Sub(a, t.n)
				}
				tx, ty := t.pointAdd(x, y, t.gx, t.gy)
				if tx == nil {
					a.Add(a, one)
					a.Mod(a, t.n)
					tx, ty = new(big.Int).Set(t.gx), new(big.Int).Set(t.gy)
				}
				x.Set(tx)
				y.Set(ty)
				continue
			}
			num.Mul(x, x)
			num.Mod(&num, t.p)
			num.Mul(&num, big.NewInt(3))
			if t.a.Sign() != 0 {
				num.Add(&num, t.a)
			}
			num.Mod(&num, t.p)
			den.Add(y, y)
			den.Mod(&den, t.p)
		} else {
			num.Sub(br.ry, y)
			if num.Sign() < 0 {
				num.Add(&num, t.p)
			}
			den.Sub(br.rx, x)
			if den.Sign() < 0 {
				den.Add(&den, t.p)
			}
		}

		if den.ModInverse(&den, t.p) == nil {
			return nil, nil, nil, nil, fmt.Errorf("non-invertible denominator at step %d", step)
		}
		lam.Mul(&num, &den)
		lam.Mod(&lam, t.p)

		nx.Mul(&lam, &lam)
		nx.Sub(&nx, x)
		nx.Sub(&nx, br.rx)
		nx.Mod(&nx, t.p)

		ny.Sub(x, &nx)
		ny.Mul(&lam, &ny)
		ny.Sub(&ny, y)
		ny.Mod(&ny, t.p)

		x.Set(&nx)
		y.Set(&ny)

		a.Add(a, br.u)
		if a.Cmp(t.n) >= 0 {
			a.Sub(a, t.n)
		}
		b.Add(b, br.v)
		if b.Cmp(t.n) >= 0 {
			b.Sub(b, t.n)
		}
	}

	return x, y, a, b, nil
}

func (t *ECCTierSpec) deriveStartScalars(tierSeed, minerLower, walkNonce string) (*big.Int, *big.Int) {
	one := big.NewInt(1)
	nMinus1 := new(big.Int).Sub(t.n, one)
	ha := sha256.Sum256([]byte(fmt.Sprintf("BunkerNet-WalkA-v1|%s|%s|%s", tierSeed, minerLower, walkNonce)))
	hb := sha256.Sum256([]byte(fmt.Sprintf("BunkerNet-WalkB-v1|%s|%s|%s", tierSeed, minerLower, walkNonce)))
	a0 := new(big.Int).Mod(new(big.Int).SetBytes(ha[:]), nMinus1)
	a0.Add(a0, one)
	b0 := new(big.Int).Mod(new(big.Int).SetBytes(hb[:]), nMinus1)
	b0.Add(b0, one)
	return a0, b0
}

func ckptLeafHash(idx uint64, a, b *big.Int) [32]byte {
	msg := fmt.Sprintf("BN-CKPT-V1:%d:%s:%s", idx, a.Text(16), b.Text(16))
	return sha256.Sum256([]byte(msg))
}

func verifyMerkleProof(leaf [32]byte, leafIdx uint64, totalLeaves uint64, siblingsHex []string, rootHex string) bool {
	treeSize := uint64(1)
	depth := 0
	for treeSize < totalLeaves {
		treeSize <<= 1
		depth++
	}
	if len(siblingsHex) != depth || leafIdx >= totalLeaves {
		return false
	}
	cur := leaf
	idx := leafIdx
	for d := 0; d < depth; d++ {
		sibBytes, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(siblingsHex[d]), "0x"))
		if err != nil || len(sibBytes) != 32 {
			return false
		}
		var buf [64]byte
		if idx&1 == 0 {
			copy(buf[:32], cur[:])
			copy(buf[32:], sibBytes)
		} else {
			copy(buf[:32], sibBytes)
			copy(buf[32:], cur[:])
		}
		cur = sha256.Sum256(buf[:])
		idx >>= 1
	}
	expected := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rootHex), "0x"))
	return hex.EncodeToString(cur[:]) == expected
}

func fiatShamirAuditSegments(ckptRootHex string, endX *big.Int, steps uint64, numSegs uint64) []uint64 {
	req := map[uint64]bool{
		0:           true,
		numSegs - 1: true,
	}
	if numSegs > 2 {
		interior := numSegs - 2
		cleanRoot := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ckptRootHex), "0x"))
		for tag := 1; tag <= 2; tag++ {
			h := sha256.Sum256([]byte(fmt.Sprintf("BN-FS-%d|%s|%s:%d", tag, cleanRoot, endX.Text(16), steps)))
			r := 1 + (binary.BigEndian.Uint64(h[:8]) % interior)
			req[r] = true
		}
	}
	out := make([]uint64, 0, len(req))
	for k := range req {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// PoUWSegmentProof opens one 8,192-step sub-segment inside a long walk's checkpoint Merkle tree.
type PoUWSegmentProof struct {
	SegIdx     uint64   `json:"segIdx"`
	StartA     string   `json:"startA"`
	StartB     string   `json:"startB"`
	EndA       string   `json:"endA"`
	EndB       string   `json:"endB"`
	ProofStart []string `json:"proofStart"`
	ProofEnd   []string `json:"proofEnd"`
}

// PoUWSubmitRequest is the payload accepted by POST /api/pouw/submit (and embedded in POST /api/faucet).
type PoUWSubmitRequest struct {
	Miner         string             `json:"miner"`
	Chain         string             `json:"chain,omitempty"`
	TierID        string             `json:"tierId,omitempty"`
	WalkNonce     string             `json:"walkNonce"`
	Steps         uint64             `json:"steps"`
	EndA          string             `json:"endA"`
	EndB          string             `json:"endB"`
	EndX          string             `json:"endX"`
	EndY          string             `json:"endY"`
	CkptRoot      string             `json:"ckptRoot,omitempty"`
	SegmentProofs []PoUWSegmentProof `json:"segmentProofs,omitempty"`
}

type dpEntry struct {
	EndXHex   string `json:"endX"`
	EndYHex   string `json:"endY"`
	EndAHex   string `json:"endA"`
	EndBHex   string `json:"endB"`
	Miner     string `json:"miner"`
	WalkNonce string `json:"walkNonce"`
	Steps     uint64 `json:"steps"`
	ZeroBits  int    `json:"zeroBits"`
	Timestamp int64  `json:"ts"`
}

// CrackedTierRecord permanently archives every cracked classical curve rung and its recovered private key.
type CrackedTierRecord struct {
	TierIndex        int    `json:"tierIndex"`
	TierID           string `json:"tierId"`
	TierName         string `json:"tierName"`
	Bits             int    `json:"bits"`
	SolveMethod      string `json:"solveMethod,omitempty"`
	SoloSweepBPQ     string `json:"soloSweepBpq,omitempty"`
	PrivateKeyHex    string `json:"privateKeyHex"`
	PublicKeyQx      string `json:"publicKeyQx"`
	PublicKeyQy      string `json:"publicKeyQy"`
	CollisionX       string `json:"collisionX"`
	FinderPlanter    string `json:"finderPlanter"`
	FinderCollider   string `json:"finderCollider"`
	TotalVerifiedDPs uint64 `json:"totalVerifiedDps"`
	TotalSteps       uint64 `json:"totalSteps"`
	CrackedAtUnix    int64  `json:"crackedAtUnix"`
	AttestTxHash     string `json:"attestTxHash,omitempty"`
	AttestBlock      uint64 `json:"attestBlock,omitempty"`
}

// KeyCommitment records a front-running-resistant SHA-256 commitment for algorithm-agnostic Direct Key Recovery.
type KeyCommitment struct {
	TierID        string `json:"tierId"`
	Prover        string `json:"prover"`
	CommitHash    string `json:"commitHash"`
	CommittedUnix int64  `json:"committedUnix"`
	RevealAfter   int64  `json:"revealAfter"`
}

type MinerStats struct {
	Address       string `json:"address"`
	StandardDPs   uint64 `json:"standardDps"`
	LightDPs      uint64 `json:"lightDps"`
	VerifiedSteps uint64 `json:"verifiedSteps"`
	ShareUnits    uint64 `json:"shareUnits"`
	MintedWei     string `json:"mintedWei"`
	TiersCracked  int    `json:"tiersCracked"`
	LastActiveSec int64  `json:"lastActiveSec"`
}

type TierProgress struct {
	TierID        string `json:"tierId"`
	TierSeed      string `json:"tierSeed"`
	VerifiedDPs   uint64 `json:"verifiedDps"`
	LightDPs      uint64 `json:"lightDps"`
	VerifiedSteps uint64 `json:"verifiedSteps"`
	MintedWei     string `json:"mintedWei,omitempty"`
	ActivatedUnix int64  `json:"activatedUnix"`
}

type pouwPersistedState struct {
	GenesisUnix        int64                    `json:"genesisUnix"`
	LastBucketSyncUnix int64                    `json:"lastBucketSyncUnix"`
	OpenBucketUnits    uint64                   `json:"openBucketUnits"`
	DevFloorUnits      uint64                   `json:"devFloorUnits"`
	ActiveTierIndex    int                      `json:"activeTierIndex"`
	EmittedCurveUnits  uint64                   `json:"emittedCurveUnits"` // ShareUnits emitted out of the 20,820,000 BPQ curve
	TotalMintedWei     string                   `json:"totalMintedWei"`    // includes 180,000 BPQ genesis seed
	TierProgressMap    map[string]*TierProgress `json:"tierProgressMap"`
	CrackedTiers       []CrackedTierRecord      `json:"crackedTiers"`
	Miners             map[string]*MinerStats   `json:"miners"`
	UsedSeeds          map[string]int64         `json:"usedSeeds"`
	KeyCommits         map[string]KeyCommitment `json:"keyCommits,omitempty"`
}

// PoUWEngine coordinates the Classical ECC Extinction Ladder, DP collision detection, and 10-year 21M BPQ emission.
type PoUWEngine struct {
	mu              sync.Mutex
	stack           *bunkerStack
	dir             string
	ladder          []*ECCTierSpec
	state           pouwPersistedState
	dpTable         map[string]dpEntry
	soloRevealDelay time.Duration

	lightByAddr map[string]time.Time
	lightByIP   map[string][]time.Time

	nonceMu   sync.Mutex
	nextNonce map[string]uint64
}

func newPoUWEngine(stack *bunkerStack, dataDir string) (*PoUWEngine, error) {
	pouwDir := filepath.Join(dataDir, "pouw")
	if err := os.MkdirAll(pouwDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir pouw: %w", err)
	}
	ladder := buildCanonicalLadder()
	bootstrapWei := unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	nowUnix := time.Now().Unix()

	openCap := PoUWMaxDailyBucketUnits - PoUWDevFloorCapUnits
	eng := &PoUWEngine{
		stack:  stack,
		dir:    pouwDir,
		ladder: ladder,
		state: pouwPersistedState{
			GenesisUnix:        nowUnix,
			LastBucketSyncUnix: nowUnix,
			OpenBucketUnits:    openCap,
			DevFloorUnits:      PoUWDevFloorCapUnits,
			ActiveTierIndex:    0,
			EmittedCurveUnits:  0,
			TotalMintedWei:     bootstrapWei.String(),
			TierProgressMap:    make(map[string]*TierProgress),
			CrackedTiers:       []CrackedTierRecord{},
			Miners:             make(map[string]*MinerStats),
			UsedSeeds:          make(map[string]int64),
			KeyCommits:         make(map[string]KeyCommitment),
		},
		dpTable:         make(map[string]dpEntry),
		soloRevealDelay: PoUWDefaultSoloRevealDelay,
		lightByAddr:     make(map[string]time.Time),
		lightByIP:       make(map[string][]time.Time),
		nextNonce:       make(map[string]uint64),
	}

	statePath := filepath.Join(pouwDir, "pouw-state.json")
	if raw, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(raw, &eng.state); err != nil {
			return nil, fmt.Errorf("parse %s: %w", statePath, err)
		}
		if eng.state.GenesisUnix == 0 {
			eng.state.GenesisUnix = nowUnix
		}
		if eng.state.LastBucketSyncUnix == 0 {
			eng.state.LastBucketSyncUnix = nowUnix
			eng.state.OpenBucketUnits = openCap
			eng.state.DevFloorUnits = PoUWDevFloorCapUnits
		}
		if eng.state.TierProgressMap == nil {
			eng.state.TierProgressMap = make(map[string]*TierProgress)
		}
		if eng.state.Miners == nil {
			eng.state.Miners = make(map[string]*MinerStats)
		}
		if eng.state.UsedSeeds == nil {
			eng.state.UsedSeeds = make(map[string]int64)
		}
		if eng.state.KeyCommits == nil {
			eng.state.KeyCommits = make(map[string]KeyCommitment)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	eng.refillBucketsLocked(nowUnix)
	eng.ensureActiveTierProgressLocked()
	if err := eng.loadActiveDPTableLocked(); err != nil {
		return nil, err
	}
	if err := eng.persistStateLocked(); err != nil {
		return nil, err
	}
	return eng, nil
}

// refillBucketsLocked accrues time-unlocked ShareUnits at 33,010 units/sec (~2,852 shares/day = 2,082,000 shares / 2 years),
// capping unmined burst capacity at 24 hours so multi-year halving eras can never be drained ahead of schedule.
func (e *PoUWEngine) refillBucketsLocked(nowUnix int64) {
	if nowUnix <= e.state.LastBucketSyncUnix {
		return
	}
	elapsed := uint64(nowUnix - e.state.LastBucketSyncUnix)
	e.state.LastBucketSyncUnix = nowUnix

	addTotal := elapsed * PoUWRefillUnitsPerSec
	addDev := addTotal / 10
	addOpen := addTotal - addDev

	openCap := PoUWMaxDailyBucketUnits - PoUWDevFloorCapUnits
	if e.state.DevFloorUnits+addDev > PoUWDevFloorCapUnits {
		overflow := (e.state.DevFloorUnits + addDev) - PoUWDevFloorCapUnits
		e.state.DevFloorUnits = PoUWDevFloorCapUnits
		addOpen += overflow
	} else {
		e.state.DevFloorUnits += addDev
	}
	if e.state.OpenBucketUnits+addOpen > openCap {
		e.state.OpenBucketUnits = openCap
	} else {
		e.state.OpenBucketUnits += addOpen
	}
}

func (e *PoUWEngine) dynamicExtraBitsLocked() int {
	// Smooth feedback controller: as daily 24h bucket drains below 50%, difficulty steps up automatically
	// so large GPU clusters naturally mine deeper Distinguished Points rather than exhausting the daily allowance.
	openCap := PoUWMaxDailyBucketUnits - PoUWDevFloorCapUnits
	if openCap == 0 {
		return 0
	}
	fillPct := (e.state.OpenBucketUnits * 100) / openCap
	switch {
	case fillPct >= 50:
		return 0
	case fillPct >= 35:
		return 1
	case fillPct >= 22:
		return 2
	case fillPct >= 12:
		return 3
	case fillPct >= 6:
		return 4
	case fillPct >= 3:
		return 6
	default:
		return 8
	}
}

func (e *PoUWEngine) activeTierLocked() *ECCTierSpec {
	idx := e.state.ActiveTierIndex
	if idx < 0 {
		idx = 0
	}
	if idx >= len(e.ladder) {
		idx = len(e.ladder) - 1
	}
	return e.ladder[idx]
}

func (e *PoUWEngine) ensureActiveTierProgressLocked() *TierProgress {
	t := e.activeTierLocked()
	tp, ok := e.state.TierProgressMap[t.ID]
	if !ok {
		tp = &TierProgress{
			TierID:        t.ID,
			TierSeed:      fmt.Sprintf("BunkerNet-TierSeed-v1:%s:genesis", t.ID),
			ActivatedUnix: time.Now().Unix(),
		}
		e.state.TierProgressMap[t.ID] = tp
	}
	return tp
}

func (e *PoUWEngine) dpLogPath(tierID string) string {
	return filepath.Join(e.dir, fmt.Sprintf("dps-%s.jsonl", tierID))
}

func (e *PoUWEngine) loadActiveDPTableLocked() error {
	e.dpTable = make(map[string]dpEntry)
	t := e.activeTierLocked()
	f, err := os.Open(e.dpLogPath(t.ID))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec dpEntry
		if err := json.Unmarshal([]byte(line), &rec); err == nil && rec.EndXHex != "" {
			e.dpTable[rec.EndXHex] = rec
		}
	}
	return sc.Err()
}

func (e *PoUWEngine) appendDPEntryLocked(tierID string, rec dpEntry) error {
	f, err := os.OpenFile(e.dpLogPath(tierID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	enc, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = f.Write(append(enc, '\n'))
	return err
}

func (e *PoUWEngine) persistStateLocked() error {
	if len(e.state.UsedSeeds) > 200_000 {
		cutoff := time.Now().Add(-24 * time.Hour).Unix()
		for k, ts := range e.state.UsedSeeds {
			if ts < cutoff {
				delete(e.state.UsedSeeds, k)
			}
		}
	}
	raw, err := json.MarshalIndent(e.state, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(e.dir, "pouw-state.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (e *PoUWEngine) effectiveDpBitsLocked() int {
	t := e.activeTierLocked()
	bits := t.BaseDpBits + e.dynamicExtraBitsLocked()
	if bits >= t.Bits-2 {
		bits = t.Bits - 2
	}
	return bits
}

// computeRewardWei calculates exact wei minted for `addUnits` ShareUnits across 2-year halving eras
// (2,082,000 shares/era * 5.00 BPQ * 2^-era), strictly clamped so TotalMintedWei never exceeds 21,000,000 BPQ.
func computeRewardWei(startUnits, addUnits uint64, currentMintedWei *big.Int) (*big.Int, uint64) {
	maxCapWei := unit.ConvertIotxToRau(int64(PoUWMaxSupplyBPQ))
	if currentMintedWei.Cmp(maxCapWei) >= 0 || addUnits == 0 {
		return big.NewInt(0), startUnits
	}

	totalReward := big.NewInt(0)
	cur := startUnits
	rem := addUnits

	for rem > 0 {
		era := cur / PoUWUnitsPerEra
		if era >= 64 {
			cur += rem
			break
		}
		eraEnd := (era + 1) * PoUWUnitsPerEra
		inThisEra := eraEnd - cur
		take := rem
		if take > inThisEra {
			take = inThisEra
		}

		unitWei := PoUWEra0UnitRewardWei >> era
		if unitWei > 0 {
			chunk := new(big.Int).Mul(new(big.Int).SetUint64(take), new(big.Int).SetUint64(unitWei))
			totalReward.Add(totalReward, chunk)
		}
		cur += take
		rem -= take
	}

	avail := new(big.Int).Sub(maxCapWei, currentMintedWei)
	if totalReward.Cmp(avail) > 0 {
		totalReward.Set(avail)
	}
	return totalReward, cur
}

func formatWeiToBPQ(w *big.Int) string {
	if w == nil || w.Sign() <= 0 {
		return "0"
	}
	oneBPQ := unit.ConvertIotxToRau(1)
	whole := new(big.Int).Quo(w, oneBPQ)
	rem := new(big.Int).Rem(w, oneBPQ)
	if rem.Sign() == 0 {
		return whole.String()
	}
	remStr := fmt.Sprintf("%018s", rem.String())[:6]
	remStr = strings.TrimRight(remStr, "0")
	if remStr == "" {
		return whole.String()
	}
	return whole.String() + "." + remStr
}

func parseHexOrDecBig(s string) (*big.Int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return new(big.Int).SetString(s[2:], 16)
	}
	return new(big.Int).SetString(s, 10)
}

func solveCollisionKey(t *ECCTierSpec, a1, b1, y1, a2, b2, y2 *big.Int) *big.Int {
	if y1.Cmp(y2) == 0 {
		num := new(big.Int).Sub(a1, a2)
		num.Mod(num, t.n)
		den := new(big.Int).Sub(b2, b1)
		den.Mod(den, t.n)
		if den.Sign() != 0 {
			if inv := new(big.Int).ModInverse(den, t.n); inv != nil {
				d := new(big.Int).Mul(num, inv)
				d.Mod(d, t.n)
				gx, gy := t.scalarMul(d, t.gx, t.gy)
				if gx != nil && gx.Cmp(t.qx) == 0 && gy.Cmp(t.qy) == 0 {
					return d
				}
			}
		}
	}
	negY2 := new(big.Int).Sub(t.p, y2)
	negY2.Mod(negY2, t.p)
	if y1.Cmp(negY2) == 0 {
		num := new(big.Int).Add(a1, a2)
		num.Neg(num)
		num.Mod(num, t.n)
		den := new(big.Int).Add(b1, b2)
		den.Mod(den, t.n)
		if den.Sign() != 0 {
			if inv := new(big.Int).ModInverse(den, t.n); inv != nil {
				d := new(big.Int).Mul(num, inv)
				d.Mod(d, t.n)
				gx, gy := t.scalarMul(d, t.gx, t.gy)
				if gx != nil && gx.Cmp(t.qx) == 0 && gy.Cmp(t.qy) == 0 {
					return d
				}
			}
		}
	}
	return nil
}

type PoUWSubmitResult struct {
	OK                 bool               `json:"ok"`
	ShareType          string             `json:"shareType"`
	Chain              string             `json:"chain"`
	Miner              string             `json:"miner"`
	TierID             string             `json:"tierId"`
	ZeroBits           int                `json:"zeroBits"`
	RequiredStdBits    int                `json:"requiredStdBits"`
	VerifiedSteps      uint64             `json:"verifiedSteps"`
	CreditedShares     float64            `json:"creditedShares"`
	MintedBPQ          string             `json:"mintedBpq"`
	MintedWei          string             `json:"mintedWei"`
	Era                uint64             `json:"era"`
	TotalMintedBPQ     string             `json:"totalMintedBpq"`
	RemainingSupplyBPQ string             `json:"remainingSupplyBpq"`
	TxHash             string             `json:"txHash,omitempty"`
	BlockNumber        uint64             `json:"blockNumber,omitempty"`
	StoredInDPTable    bool               `json:"storedInDpTable"`
	TierCracked        bool               `json:"tierCracked"`
	CrackedRecord      *CrackedTierRecord `json:"crackedRecord,omitempty"`
	NextActiveTierID   string             `json:"nextActiveTierId"`
}

func (e *PoUWEngine) VerifyAndSubmit(ctx context.Context, req PoUWSubmitRequest, clientIP string, allowLight bool) (*PoUWSubmitResult, int, error) {
	if !common.IsHexAddress(req.Miner) {
		return nil, 400, fmt.Errorf("invalid 0x miner address")
	}
	minerAddr := common.HexToAddress(req.Miner)
	minerLower := strings.ToLower(minerAddr.Hex())

	walkNonce := strings.TrimSpace(req.WalkNonce)
	if len(walkNonce) == 0 || len(walkNonce) > 64 {
		return nil, 400, fmt.Errorf("walkNonce must be 1..64 ASCII chars")
	}
	for i := 0; i < len(walkNonce); i++ {
		if walkNonce[i] < 0x21 || walkNonce[i] > 0x7e || walkNonce[i] == '|' {
			return nil, 400, fmt.Errorf("walkNonce contains invalid character")
		}
	}
	if req.Steps == 0 || req.Steps > PoUWMaxWalkSteps {
		return nil, 400, fmt.Errorf("steps must be between 1 and %d", PoUWMaxWalkSteps)
	}

	endA, okA := parseHexOrDecBig(req.EndA)
	endB, okB := parseHexOrDecBig(req.EndB)
	endX, okX := parseHexOrDecBig(req.EndX)
	endY, okY := parseHexOrDecBig(req.EndY)
	if !okA || !okB || !okX || !okY {
		return nil, 400, fmt.Errorf("invalid hex/decimal big integer in endA/endB/endX/endY")
	}

	chainKey := strings.ToLower(strings.TrimSpace(req.Chain))
	if chainKey == "" {
		chainKey = "hub"
	}
	switch chainKey {
	case "hub", "4691", "3":
		chainKey = "hub"
	case "9001", "0x9001", "46911", "3001":
		chainKey = "9001"
	case "9002", "0x9002", "46912", "3002":
		chainKey = "9002"
	case "9003", "0x9003", "46913", "3003":
		chainKey = "9003"
	default:
		return nil, 400, fmt.Errorf("unsupported chain (use hub, 9001, 9002, or 9003)")
	}

	now := time.Now()
	e.mu.Lock()
	e.refillBucketsLocked(now.Unix())
	tier := e.activeTierLocked()
	tp := e.ensureActiveTierProgressLocked()
	tierSeed := tp.TierSeed
	effStdBits := e.effectiveDpBitsLocked()
	if req.TierID != "" && !strings.EqualFold(strings.TrimSpace(req.TierID), tier.ID) {
		activeID := tier.ID
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier mismatch: submitted %s, active tier is %s (refresh /api/pouw/status)", req.TierID, activeID)
	}
	seedKey := fmt.Sprintf("%s|%s|%s", tier.ID, minerLower, walkNonce)
	if _, used := e.state.UsedSeeds[seedKey]; used {
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("duplicate walkNonce already claimed for this address and tier")
	}
	e.mu.Unlock()

	if endA.Sign() < 0 || endA.Cmp(tier.n) >= 0 || endB.Sign() < 0 || endB.Cmp(tier.n) >= 0 {
		return nil, 400, fmt.Errorf("endA/endB out of range [0, n)")
	}
	if !tier.isOnCurve(endX, endY) {
		return nil, 400, fmt.Errorf("endpoint (endX, endY) is not on curve %s", tier.Name)
	}
	zeroBits := trailingZeroBitsBig(endX, tier.Bits)
	minAcceptedBits := effStdBits
	if allowLight {
		minAcceptedBits = PoUWLightDpBits
	}
	if zeroBits < minAcceptedBits {
		return nil, 400, fmt.Errorf("insufficient Distinguished Point zero bits: got %d, need >= %d", zeroBits, minAcceptedBits)
	}

	isStandard := zeroBits >= effStdBits
	if !isStandard {
		addrKey := chainKey + ":" + minerLower
		e.mu.Lock()
		if last, ok := e.lightByAddr[addrKey]; ok && now.Sub(last) < 20*time.Second {
			wait := int((20*time.Second - now.Sub(last)).Seconds()) + 1
			e.mu.Unlock()
			return nil, 429, fmt.Errorf("light share cooldown; retry in %ds or mine a %d-bit Standard DP with no cooldown", wait, effStdBits)
		}
		if clientIP != "" {
			recent := e.lightByIP[clientIP][:0]
			for _, ts := range e.lightByIP[clientIP] {
				if now.Sub(ts) < 60*time.Second {
					recent = append(recent, ts)
				}
			}
			if len(recent) >= 6 {
				e.lightByIP[clientIP] = recent
				e.mu.Unlock()
				return nil, 429, fmt.Errorf("IP rate-limited for light drips (max 6/min); Standard %d-bit DPs have no IP cooldown", effStdBits)
			}
			e.lightByIP[clientIP] = recent
		}
		e.mu.Unlock()
	}

	// Cryptographic Walk Verification (outside mutex)
	a0, b0 := tier.deriveStartScalars(tierSeed, minerLower, walkNonce)
	if req.Steps <= PoUWDirectReplayMaxSteps {
		rx, ry, ra, rb, err := tier.replayRhoSegment(a0, b0, req.Steps)
		if err != nil {
			return nil, 400, fmt.Errorf("walk replay error: %w", err)
		}
		if rx.Cmp(endX) != 0 || ry.Cmp(endY) != 0 || ra.Cmp(endA) != 0 || rb.Cmp(endB) != 0 {
			return nil, 400, fmt.Errorf("canonical Pollard's Rho walk mismatch against deterministic seed")
		}
	} else {
		if strings.TrimSpace(req.CkptRoot) == "" {
			return nil, 400, fmt.Errorf("ckptRoot and segmentProofs required when steps > %d", PoUWDirectReplayMaxSteps)
		}
		lx, ly := tier.linearPoint(endA, endB)
		if lx == nil || lx.Cmp(endX) != 0 || ly.Cmp(endY) != 0 {
			return nil, 400, fmt.Errorf("endpoint algebraic relation endA*G + endB*Q != (endX, endY)")
		}

		numSegs := ((req.Steps - 1) / PoUWCheckpointStride) + 1
		totalLeaves := numSegs + 1
		requiredSegs := fiatShamirAuditSegments(req.CkptRoot, endX, req.Steps, numSegs)

		proofByIdx := make(map[uint64]PoUWSegmentProof, len(req.SegmentProofs))
		for _, sp := range req.SegmentProofs {
			proofByIdx[sp.SegIdx] = sp
		}
		for _, reqIdx := range requiredSegs {
			sp, ok := proofByIdx[reqIdx]
			if !ok {
				return nil, 400, fmt.Errorf("missing Fiat-Shamir audited segment proof segIdx=%d", reqIdx)
			}
			sa, ok1 := parseHexOrDecBig(sp.StartA)
			sb, ok2 := parseHexOrDecBig(sp.StartB)
			ea, ok3 := parseHexOrDecBig(sp.EndA)
			eb, ok4 := parseHexOrDecBig(sp.EndB)
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return nil, 400, fmt.Errorf("invalid scalars in segment proof %d", reqIdx)
			}
			if reqIdx == 0 && (sa.Cmp(a0) != 0 || sb.Cmp(b0) != 0) {
				return nil, 400, fmt.Errorf("segment 0 start scalars do not match address-bound walk seed")
			}
			if reqIdx == numSegs-1 && (ea.Cmp(endA) != 0 || eb.Cmp(endB) != 0) {
				return nil, 400, fmt.Errorf("final segment end scalars do not match submitted (endA, endB)")
			}
			if !verifyMerkleProof(ckptLeafHash(reqIdx, sa, sb), reqIdx, totalLeaves, sp.ProofStart, req.CkptRoot) {
				return nil, 400, fmt.Errorf("invalid Merkle proofStart at segment %d", reqIdx)
			}
			if !verifyMerkleProof(ckptLeafHash(reqIdx+1, ea, eb), reqIdx+1, totalLeaves, sp.ProofEnd, req.CkptRoot) {
				return nil, 400, fmt.Errorf("invalid Merkle proofEnd at segment %d", reqIdx)
			}

			segLen := PoUWCheckpointStride
			if reqIdx == numSegs-1 {
				segLen = req.Steps - reqIdx*PoUWCheckpointStride
			}
			rx, ry, ra, rb, err := tier.replayRhoSegment(sa, sb, segLen)
			if err != nil {
				return nil, 400, fmt.Errorf("segment %d replay failed: %w", reqIdx, err)
			}
			if ra.Cmp(ea) != 0 || rb.Cmp(eb) != 0 {
				return nil, 400, fmt.Errorf("segment %d canonical step transition mismatch", reqIdx)
			}
			if reqIdx == numSegs-1 && (rx.Cmp(endX) != 0 || ry.Cmp(endY) != 0) {
				return nil, 400, fmt.Errorf("final segment endpoint mismatch")
			}
		}
	}

	// Commit verified share under engine lock
	e.mu.Lock()
	now = time.Now()
	e.refillBucketsLocked(now.Unix())
	if e.activeTierLocked().ID != tier.ID {
		curID := e.activeTierLocked().ID
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier %s was just cracked! Active tier is now %s", tier.ID, curID)
	}
	if _, used := e.state.UsedSeeds[seedKey]; used {
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("duplicate walkNonce already claimed")
	}
	e.state.UsedSeeds[seedKey] = now.Unix()
	if !isStandard {
		e.lightByAddr[chainKey+":"+minerLower] = now
		if clientIP != "" {
			e.lightByIP[clientIP] = append(e.lightByIP[clientIP], now)
		}
	}

	var requestedUnits uint64
	shareType := "light"
	if isStandard {
		shareType = "standard"
		bonusBits := zeroBits - effStdBits
		if bonusBits < 0 {
			bonusBits = 0
		}
		if bonusBits > PoUWMaxBatchBonusBits {
			bonusBits = PoUWMaxBatchBonusBits
		}
		requestedUnits = (uint64(1) << bonusBits) * PoUWShareUnitScale
	} else {
		requestedUnits = PoUWLightShareUnits
	}

	curMintedWei, _ := new(big.Int).SetString(e.state.TotalMintedWei, 10)
	if curMintedWei == nil {
		curMintedWei = unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	}

	// Enforce 24h time-anchored leaky bucket so multi-year supply can NEVER be drained early!
	var grantedUnits uint64
	var payoutWei *big.Int
	if chainKey == "hub" {
		if isStandard {
			if e.state.OpenBucketUnits >= requestedUnits {
				grantedUnits = requestedUnits
				e.state.OpenBucketUnits -= grantedUnits
			} else if e.state.OpenBucketUnits > 0 {
				// Pro-rata smooth taper when daily 14,260 BPQ allowance is saturated: never drains >100%, never rejects cryptanalysis!
				grantedUnits = e.state.OpenBucketUnits / 2
				if grantedUnits == 0 {
					grantedUnits = e.state.OpenBucketUnits
				}
				e.state.OpenBucketUnits -= grantedUnits
			}
		} else {
			// Light browser developer drip draws from reserved 10% dev floor first, then open bucket.
			if e.state.DevFloorUnits >= requestedUnits {
				grantedUnits = requestedUnits
				e.state.DevFloorUnits -= grantedUnits
			} else if e.state.OpenBucketUnits >= requestedUnits {
				grantedUnits = requestedUnits
				e.state.OpenBucketUnits -= grantedUnits
			} else if e.state.DevFloorUnits > 0 {
				grantedUnits = e.state.DevFloorUnits
				e.state.DevFloorUnits = 0
			}
		}
		var nextUnits uint64
		payoutWei, nextUnits = computeRewardWei(e.state.EmittedCurveUnits, grantedUnits, curMintedWei)
		e.state.EmittedCurveUnits = nextUnits
		curMintedWei.Add(curMintedWei, payoutWei)
		e.state.TotalMintedWei = curMintedWei.String()
	} else {
		// Peer-chain sovereign local test gas (does not touch Hub 21M BPQ cap; still contributes DP to ECC crack)
		grantedUnits = requestedUnits
		if isStandard {
			payoutWei = unit.ConvertIotxToRau(5)
		} else {
			payoutWei = unit.ConvertIotxToRau(1)
		}
	}
	eraAfter := e.state.EmittedCurveUnits / PoUWUnitsPerEra

	tp = e.ensureActiveTierProgressLocked()
	tp.VerifiedSteps += req.Steps
	if isStandard {
		tp.VerifiedDPs++
	} else {
		tp.LightDPs++
	}
	if chainKey == "hub" && payoutWei != nil && payoutWei.Sign() > 0 {
		tm, _ := new(big.Int).SetString(tp.MintedWei, 10)
		if tm == nil {
			tm = big.NewInt(0)
		}
		tm.Add(tm, payoutWei)
		tp.MintedWei = tm.String()
	}

	ms, ok := e.state.Miners[minerLower]
	if !ok {
		ms = &MinerStats{Address: minerAddr.Hex(), MintedWei: "0"}
		e.state.Miners[minerLower] = ms
	}
	ms.Address = minerAddr.Hex()
	ms.VerifiedSteps += req.Steps
	ms.LastActiveSec = now.Unix()
	if isStandard {
		ms.StandardDPs++
	} else {
		ms.LightDPs++
	}
	if chainKey == "hub" {
		ms.ShareUnits += grantedUnits
		prevM, _ := new(big.Int).SetString(ms.MintedWei, 10)
		if prevM == nil {
			prevM = big.NewInt(0)
		}
		prevM.Add(prevM, payoutWei)
		ms.MintedWei = prevM.String()
	}

	// Store in Collision Table if zeroBits >= tier.BaseDpBits
	storedInTable := false
	var crackedRec *CrackedTierRecord
	if zeroBits >= tier.BaseDpBits {
		storedInTable = true
		normX := fmtHexBig(endX)
		curRec := dpEntry{
			EndXHex:   normX,
			EndYHex:   fmtHexBig(endY),
			EndAHex:   fmtHexBig(endA),
			EndBHex:   fmtHexBig(endB),
			Miner:     minerAddr.Hex(),
			WalkNonce: walkNonce,
			Steps:     req.Steps,
			ZeroBits:  zeroBits,
			Timestamp: now.Unix(),
		}

		if prev, exists := e.dpTable[normX]; exists {
			pa, _ := parseHexOrDecBig(prev.EndAHex)
			pb, _ := parseHexOrDecBig(prev.EndBHex)
			py, _ := parseHexOrDecBig(prev.EndYHex)
			if pa != nil && pb != nil && py != nil {
				if privD := solveCollisionKey(tier, pa, pb, py, endA, endB, endY); privD != nil {
					crackedRec = &CrackedTierRecord{
						TierIndex:        tier.Index,
						TierID:           tier.ID,
						TierName:         tier.Name,
						Bits:             tier.Bits,
						SolveMethod:      "pollard_rho",
						PrivateKeyHex:    fmtHexBig(privD),
						PublicKeyQx:      tier.QxHex,
						PublicKeyQy:      tier.QyHex,
						CollisionX:       normX,
						FinderPlanter:    prev.Miner,
						FinderCollider:   minerAddr.Hex(),
						TotalVerifiedDPs: tp.VerifiedDPs,
						TotalSteps:       tp.VerifiedSteps,
						CrackedAtUnix:    now.Unix(),
					}
					e.state.CrackedTiers = append(e.state.CrackedTiers, *crackedRec)
					ms.TiersCracked++
					if planterLower := strings.ToLower(prev.Miner); planterLower != minerLower {
						if pms, ok := e.state.Miners[planterLower]; ok {
							pms.TiersCracked++
						}
					}

					if e.state.ActiveTierIndex < len(e.ladder)-1 {
						e.state.ActiveTierIndex++
					}
					e.dpTable = make(map[string]dpEntry)
					nextTP := e.ensureActiveTierProgressLocked()
					nextTP.TierSeed = fmt.Sprintf("BunkerNet-TierSeed-v1:%s:after-%s-%d", e.activeTierLocked().ID, tier.ID, now.Unix())
				}
			}
		}

		if crackedRec == nil {
			e.dpTable[normX] = curRec
			_ = e.appendDPEntryLocked(tier.ID, curRec)
		}
	}

	nextActiveID := e.activeTierLocked().ID
	remWei := new(big.Int).Sub(unit.ConvertIotxToRau(int64(PoUWMaxSupplyBPQ)), curMintedWei)
	if remWei.Sign() < 0 {
		remWei = big.NewInt(0)
	}
	_ = e.persistStateLocked()
	e.mu.Unlock()

	var txHash string
	var blockNum uint64
	if e.stack != nil && payoutWei != nil && payoutWei.Sign() > 0 {
		targetClient := e.resolveChainClient(chainKey)
		if targetClient == nil {
			return nil, 503, fmt.Errorf("chain %s client unavailable", chainKey)
		}

		txCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		rcpt, txErr := e.sendPipelinedFaucetTx(txCtx, chainKey, targetClient, minerAddr, payoutWei)
		if txErr != nil {
			log.Printf("[pouw] warn: on-chain payout failed for %s (%s wei): %v", minerAddr.Hex(), payoutWei.String(), txErr)
			return nil, 500, fmt.Errorf("PoUW verified but payout tx failed: %w", txErr)
		}
		if rcpt.Status != types.ReceiptStatusSuccessful {
			return nil, 500, fmt.Errorf("PoUW payout tx reverted: %s", rcpt.TxHash.Hex())
		}
		txHash = rcpt.TxHash.Hex()
		blockNum = rcpt.BlockNumber.Uint64()

		e.stack.state.AddActivity(ActivityItem{
			Timestamp:   time.Now().UnixMilli(),
			Chain:       chainKey,
			Kind:        "pouwMine",
			Summary:     fmt.Sprintf("PoUW drip %s BPQ (%s %d-bit DP on %s) -> %s", formatWeiToBPQ(payoutWei), shareType, zeroBits, tier.Name, minerAddr.Hex()),
			TxHash:      txHash,
			BlockNumber: blockNum,
			GasUsed:     rcpt.GasUsed,
		})

		if crackedRec != nil {
			inscribeMsg := []byte(fmt.Sprintf("BUNKERNET_ECC_CRACKED|%s|d=%s|Qx=%s|planter=%s|collider=%s",
				crackedRec.TierID, crackedRec.PrivateKeyHex, crackedRec.PublicKeyQx, crackedRec.FinderPlanter, crackedRec.FinderCollider))
			selfAddr := e.stack.keys.DeployerAddr
			e.stack.deployerMu.Lock()
			aRcpt, aErr := e.stack.hub.client.SendTx(txCtx, e.stack.keys.Deployer, &selfAddr, big.NewInt(0), 120_000, inscribeMsg)
			e.stack.deployerMu.Unlock()
			if aErr == nil && aRcpt.Status == types.ReceiptStatusSuccessful {
				e.mu.Lock()
				crackedRec.AttestTxHash = aRcpt.TxHash.Hex()
				crackedRec.AttestBlock = aRcpt.BlockNumber.Uint64()
				if n := len(e.state.CrackedTiers); n > 0 && e.state.CrackedTiers[n-1].TierID == crackedRec.TierID {
					e.state.CrackedTiers[n-1].AttestTxHash = crackedRec.AttestTxHash
					e.state.CrackedTiers[n-1].AttestBlock = crackedRec.AttestBlock
					_ = e.persistStateLocked()
				}
				e.mu.Unlock()

				e.stack.state.AddActivity(ActivityItem{
					Timestamp:   time.Now().UnixMilli(),
					Chain:       "hub",
					Kind:        "eccCracked",
					Summary:     fmt.Sprintf("Classical curve cracked: %s private key d=%s recovered -> advancing to %s", crackedRec.TierName, crackedRec.PrivateKeyHex, nextActiveID),
					TxHash:      aRcpt.TxHash.Hex(),
					BlockNumber: aRcpt.BlockNumber.Uint64(),
					GasUsed:     aRcpt.GasUsed,
				})
				log.Printf("[pouw] *** CLASSICAL CURVE CRACKED *** %s d=%s tx=%s -> next=%s",
					crackedRec.TierName, crackedRec.PrivateKeyHex, aRcpt.TxHash.Hex(), nextActiveID)
			}
		}
	}

	return &PoUWSubmitResult{
		OK:                 true,
		ShareType:          shareType,
		Chain:              chainKey,
		Miner:              minerAddr.Hex(),
		TierID:             tier.ID,
		ZeroBits:           zeroBits,
		RequiredStdBits:    effStdBits,
		VerifiedSteps:      req.Steps,
		CreditedShares:     float64(grantedUnits) / float64(PoUWShareUnitScale),
		MintedBPQ:          formatWeiToBPQ(payoutWei),
		MintedWei:          payoutWei.String(),
		Era:                eraAfter,
		TotalMintedBPQ:     formatWeiToBPQ(curMintedWei),
		RemainingSupplyBPQ: formatWeiToBPQ(remWei),
		TxHash:             txHash,
		BlockNumber:        blockNum,
		StoredInDPTable:    storedInTable,
		TierCracked:        crackedRec != nil,
		CrackedRecord:      crackedRec,
		NextActiveTierID:   nextActiveID,
	}, 200, nil
}

func (e *PoUWEngine) StatusPayload() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.refillBucketsLocked(time.Now().Unix())
	tier := e.activeTierLocked()
	tp := e.ensureActiveTierProgressLocked()
	effBits := e.effectiveDpBitsLocked()

	curMintedWei, _ := new(big.Int).SetString(e.state.TotalMintedWei, 10)
	if curMintedWei == nil {
		curMintedWei = unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	}
	maxWei := unit.ConvertIotxToRau(int64(PoUWMaxSupplyBPQ))
	remWei := new(big.Int).Sub(maxWei, curMintedWei)
	if remWei.Sign() < 0 {
		remWei = big.NewInt(0)
	}

	era := e.state.EmittedCurveUnits / PoUWUnitsPerEra
	stdRewardWei, _ := computeRewardWei(e.state.EmittedCurveUnits, PoUWShareUnitScale, curMintedWei)
	lightRewardWei, _ := computeRewardWei(e.state.EmittedCurveUnits, PoUWLightShareUnits, curMintedWei)
	dailyCapShares := float64(PoUWRefillUnitsPerSec*86400) / float64(PoUWShareUnitScale)
	dailyCapWei, _ := computeRewardWei(e.state.EmittedCurveUnits, PoUWRefillUnitsPerSec*86400, curMintedWei)

	unitsInEra := e.state.EmittedCurveUnits % PoUWUnitsPerEra
	unitsUntilHalving := PoUWUnitsPerEra - unitsInEra
	availWindowUnits := e.state.OpenBucketUnits + e.state.DevFloorUnits
	availWindowWei, _ := computeRewardWei(e.state.EmittedCurveUnits, availWindowUnits, curMintedWei)

	expectedStepsBig, _ := new(big.Int).SetString(tier.ExpectedSteps, 10)
	progressPct := 0.0
	if expectedStepsBig != nil && expectedStepsBig.Sign() > 0 {
		num := new(big.Float).SetUint64(tp.VerifiedSteps)
		den := new(big.Float).SetInt(expectedStepsBig)
		q, _ := new(big.Float).Quo(num, den).Float64()
		progressPct = q * 100.0
		if progressPct > 99.9 && len(e.dpTable) > 0 {
			progressPct = 99.9
		}
	}

	crackedSet := make(map[string]*CrackedTierRecord, len(e.state.CrackedTiers))
	for i := range e.state.CrackedTiers {
		rec := e.state.CrackedTiers[i]
		crackedSet[rec.TierID] = &rec
	}

	ladderSummary := make([]map[string]any, 0, len(e.ladder))
	for _, item := range e.ladder {
		st := "locked"
		var privHex, attestTx string
		if cr, ok := crackedSet[item.ID]; ok {
			st = "cracked"
			privHex = cr.PrivateKeyHex
			attestTx = cr.AttestTxHash
		} else if item.Index == tier.Index {
			st = "active"
		}
		var itemSteps, itemDPs uint64
		itemMintedWei := big.NewInt(0)
		if itp, ok := e.state.TierProgressMap[item.ID]; ok {
			itemSteps = itp.VerifiedSteps
			itemDPs = itp.VerifiedDPs
			if mw, ok := new(big.Int).SetString(itp.MintedWei, 10); ok && mw != nil {
				itemMintedWei = mw
			}
		}
		itemBudgetWei := unit.ConvertIotxToRau(int64(item.TierBudgetBPQ))
		itemRemWei := new(big.Int).Sub(itemBudgetWei, itemMintedWei)
		if itemRemWei.Sign() < 0 {
			itemRemWei = big.NewInt(0)
		}
		solveMethod := ""
		soloSweepBpq := ""
		if cr, ok := crackedSet[item.ID]; ok {
			solveMethod = cr.SolveMethod
			if solveMethod == "" {
				solveMethod = "pollard_rho"
			}
			soloSweepBpq = cr.SoloSweepBPQ
			itemRemWei = big.NewInt(0)
		}
		ladderSummary = append(ladderSummary, map[string]any{
			"index":            item.Index,
			"id":               item.ID,
			"name":             item.Name,
			"standard":         item.Standard,
			"bits":             item.Bits,
			"baseDpBits":       item.BaseDpBits,
			"tierBudgetBpq":    fmt.Sprintf("%d", item.TierBudgetBPQ),
			"tierMintedBpq":    formatWeiToBPQ(itemMintedWei),
			"tierRemainingBpq": formatWeiToBPQ(itemRemWei),
			"expectedSteps":    item.ExpectedSteps,
			"expectedDps":      item.ExpectedDPs,
			"verifiedSteps":    itemSteps,
			"verifiedDps":      itemDPs,
			"status":           st,
			"solveMethod":      solveMethod,
			"soloSweepBpq":     soloSweepBpq,
			"crackedPrivKey":   privHex,
			"attestTxHash":     attestTx,
			"publicKeyQx":      item.QxHex,
			"publicKeyQy":      item.QyHex,
		})
	}

	top15, totalMiners := e.topMinersLocked(15)
	top25, _ := e.topMinersLocked(25)

	stepTable := make([]eccStepBranch, 32)
	copy(stepTable, tier.steps[:])

	crackedCopy := make([]CrackedTierRecord, len(e.state.CrackedTiers))
	copy(crackedCopy, e.state.CrackedTiers)

	return map[string]any{
		"ok": true,
		"supplySchedule": map[string]any{
			"symbol":                  "BPQ",
			"note":                    "Zero-value R&D test fuel for Hub Chain 4691. Paced across a 10-year 2-year-halving schedule (2026-2036) tracking NIST IR 8547's 2035 classical ECDSA sunset.",
			"scopeBoundary":           "Hub Chain 4691 governs BPQ only. Connected peer chains and external teams manage their own tokens and BPQ-N trophy rules independently.",
			"maxSupplyBpq":            fmt.Sprintf("%d", PoUWMaxSupplyBPQ),
			"genesisSystemSeedBpq":    fmt.Sprintf("%d", PoUWBootstrapBPQ),
			"poUWCurveReserveBpq":     fmt.Sprintf("%d", PoUWMiningReserveBPQ),
			"totalMintedBpq":          formatWeiToBPQ(curMintedWei),
			"remainingMineableBpq":    formatWeiToBPQ(remWei),
			"halvingIntervalYears":    2,
			"sunsetHorizonYear":       2036,
			"currentEra":              era,
			"sharesPerEra":            PoUWSharesPerEra,
			"emittedStandardShares":   float64(e.state.EmittedCurveUnits) / float64(PoUWShareUnitScale),
			"sharesUntilNextHalving":  float64(unitsUntilHalving) / float64(PoUWShareUnitScale),
			"rewardPerStandardDpBpq":  formatWeiToBPQ(stdRewardWei),
			"rewardPerLightDpBpq":     formatWeiToBPQ(lightRewardWei),
			"dailyEmissionCeilingBpq": formatWeiToBPQ(dailyCapWei),
			"dailyTargetShares":       int(dailyCapShares),
			"available24hBucketBpq":   formatWeiToBPQ(availWindowWei),
		},
		"protocol": map[string]any{
			"algorithm":            "van Oorschot-Wiener Parallel Pollard's Rho (32-branch deterministic walk) + Algorithm-Agnostic Direct Key Recovery (Commit-Reveal d*G == Q)",
			"branchRule":           "j = ((x >> 16) ^ (x >> 29) ^ (x >> 41)) & 31",
			"directReplayMaxSteps": PoUWDirectReplayMaxSteps,
			"checkpointStride":     PoUWCheckpointStride,
			"lightDpBits":          PoUWLightDpBits,
			"soloRevealDelaySec":   int64(e.soloRevealDelay.Seconds()),
			"soloCommitFormula":    "sha256(lower(tierId) + \":\" + lower(prover) + \":\" + lower(dHex) + \":\" + salt)",
		},
		"activeTier": map[string]any{
			"index":            tier.Index,
			"id":               tier.ID,
			"name":             tier.Name,
			"standard":         tier.Standard,
			"bits":             tier.Bits,
			"baseDpBits":       tier.BaseDpBits,
			"effectiveDpBits":  effBits,
			"lightDpBits":      PoUWLightDpBits,
			"tierBudgetBpq":    fmt.Sprintf("%d", tier.TierBudgetBPQ),
			"tierMintedBpq":    formatWeiToBPQ(parseBigOrZero(tp.MintedWei)),
			"tierRemainingBpq": formatWeiToBPQ(remainingTierWei(tier, tp)),
			"tierSeed":         tp.TierSeed,
			"expectedSteps":   tier.ExpectedSteps,
			"expectedDps":     tier.ExpectedDPs,
			"verifiedSteps":   tp.VerifiedSteps,
			"verifiedDps":     tp.VerifiedDPs,
			"lightDps":        tp.LightDPs,
			"dpTableSize":     len(e.dpTable),
			"progressPct":     progressPct,
			"curve": map[string]string{
				"p":     tier.PHex,
				"a":     tier.AHex,
				"b":     tier.BHex,
				"n":     tier.NHex,
				"gx":    tier.GxHex,
				"gy":    tier.GyHex,
				"qx":    tier.QxHex,
				"qy":    tier.QyHex,
				"qSeed": tier.QSeed,
			},
			"stepTable": stepTable,
		},
		"ladder":       ladderSummary,
		"crackedTiers": crackedCopy,
		"totalMiners":  totalMiners,
		"topMiners":    top15,
		"leaderboard":  top25,
	}
}

func (e *PoUWEngine) resolveChainClient(chainKey string) *subnet.RPCClient {
	if e.stack == nil {
		return nil
	}
	switch chainKey {
	case "hub":
		if e.stack.hub != nil {
			return e.stack.hub.client
		}
	case "9001":
		if e.stack.subnet9001 != nil {
			return e.stack.subnet9001.client
		}
	case "9002":
		if e.stack.subnet9002 != nil {
			return e.stack.subnet9002.client
		}
	case "9003":
		if e.stack.subnet9003 != nil {
			return e.stack.subnet9003.client
		}
	}
	return nil
}

func (e *PoUWEngine) topMinersLocked(limit int) ([]map[string]any, int) {
	total := len(e.state.Miners)
	miners := make([]MinerStats, 0, total)
	for _, m := range e.state.Miners {
		miners = append(miners, *m)
	}
	sort.Slice(miners, func(i, j int) bool {
		if miners[i].ShareUnits != miners[j].ShareUnits {
			return miners[i].ShareUnits > miners[j].ShareUnits
		}
		if miners[i].VerifiedSteps != miners[j].VerifiedSteps {
			return miners[i].VerifiedSteps > miners[j].VerifiedSteps
		}
		return strings.ToLower(miners[i].Address) < strings.ToLower(miners[j].Address)
	})
	if limit > 0 && len(miners) > limit {
		miners = miners[:limit]
	}
	out := make([]map[string]any, 0, len(miners))
	for idx, m := range miners {
		mintedWeiStr := m.MintedWei
		if mintedWeiStr == "" {
			mintedWeiStr = "0"
		}
		mw, _ := new(big.Int).SetString(mintedWeiStr, 10)
		if mw == nil {
			mw = big.NewInt(0)
			mintedWeiStr = "0"
		}
		out = append(out, map[string]any{
			"rank":          idx + 1,
			"address":       m.Address,
			"standardDps":   m.StandardDPs,
			"lightDps":      m.LightDPs,
			"verifiedSteps": m.VerifiedSteps,
			"shareUnits":    m.ShareUnits,
			"totalShares":   float64(m.ShareUnits) / float64(PoUWShareUnitScale),
			"mintedWei":     mintedWeiStr,
			"mintedBpq":     formatWeiToBPQ(mw),
			"tiersCracked":  m.TiersCracked,
			"lastActiveSec": m.LastActiveSec,
		})
	}
	return out, total
}

// LeaderboardPayload returns the ranked PoUW miner leaderboard sorted descending
// by shareUnits (tie-break verifiedSteps).
func (e *PoUWEngine) LeaderboardPayload(limit int) map[string]any {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refillBucketsLocked(time.Now().Unix())
	tier := e.activeTierLocked()
	rows, total := e.topMinersLocked(limit)
	return map[string]any{
		"ok":           true,
		"totalMiners":  total,
		"activeTierId": tier.ID,
		"topMiners":    rows,
		"miners":       rows,
		"leaderboard":  rows,
	}
}

const PoUWMaxBatchSubmissions = 32

// PoUWBatchSubmitRequest is accepted by POST /api/pouw/submit-batch (up to 32 DPs per batch).
type PoUWBatchSubmitRequest struct {
	Miner       string              `json:"miner"`
	Chain       string              `json:"chain,omitempty"`
	Submissions []PoUWSubmitRequest `json:"submissions"`
}

// PoUWBatchItemResult reports per-DP verification & reward attribution inside a batch submission.
type PoUWBatchItemResult struct {
	Index           int                `json:"index"`
	WalkNonce       string             `json:"walkNonce"`
	OK              bool               `json:"ok"`
	Accepted        bool               `json:"accepted"`
	Error           string             `json:"error,omitempty"`
	ZeroBits        int                `json:"zeroBits,omitempty"`
	VerifiedSteps   uint64             `json:"verifiedSteps,omitempty"`
	ShareUnits      uint64             `json:"shareUnits,omitempty"`
	CreditedShares  float64            `json:"creditedShares,omitempty"`
	MintedWei       string             `json:"mintedWei"`
	MintedBPQ       string             `json:"mintedBpq"`
	StoredInDPTable bool               `json:"storedInDpTable"`
	TierCracked     bool               `json:"tierCracked"`
	CrackedRecord   *CrackedTierRecord `json:"crackedRecord,omitempty"`
}

// PoUWBatchSubmitResult aggregates batch verification and settles a single payout transaction.
type PoUWBatchSubmitResult struct {
	OK                  bool                  `json:"ok"`
	Miner               string                `json:"miner"`
	Chain               string                `json:"chain"`
	AcceptedCount       int                   `json:"acceptedCount"`
	RejectedCount       int                   `json:"rejectedCount"`
	TotalVerifiedSteps  uint64                `json:"totalVerifiedSteps"`
	TotalShareUnits     uint64                `json:"totalShareUnits"`
	TotalCreditedShares float64               `json:"totalCreditedShares"`
	TotalMintedWei      string                `json:"totalMintedWei"`
	TotalMintedBPQ      string                `json:"totalMintedBpq"`
	TxHash              string                `json:"txHash,omitempty"`
	BlockNumber         uint64                `json:"blockNumber,omitempty"`
	ActiveTierID        string                `json:"activeTierId"`
	TierCracked         bool                  `json:"tierCracked"`
	CrackedRecord       *CrackedTierRecord    `json:"crackedRecord,omitempty"`
	Results             []PoUWBatchItemResult `json:"results"`
	Error               string                `json:"error,omitempty"`
}

func validateBatchCandidateWalk(
	tier *ECCTierSpec,
	tierSeed string,
	effStdBits int,
	minerLower string,
	req PoUWSubmitRequest,
) (walkNonce string, endA, endB, endX, endY *big.Int, zeroBits int, err error) {
	walkNonce = strings.TrimSpace(req.WalkNonce)
	if len(walkNonce) == 0 || len(walkNonce) > 64 {
		return "", nil, nil, nil, nil, 0, fmt.Errorf("walkNonce must be 1..64 ASCII chars")
	}
	for i := 0; i < len(walkNonce); i++ {
		if walkNonce[i] < 0x21 || walkNonce[i] > 0x7e || walkNonce[i] == '|' {
			return walkNonce, nil, nil, nil, nil, 0, fmt.Errorf("walkNonce contains invalid character")
		}
	}
	if req.Steps == 0 || req.Steps > PoUWMaxWalkSteps {
		return walkNonce, nil, nil, nil, nil, 0, fmt.Errorf("steps must be between 1 and %d", PoUWMaxWalkSteps)
	}
	var okA, okB, okX, okY bool
	endA, okA = parseHexOrDecBig(req.EndA)
	endB, okB = parseHexOrDecBig(req.EndB)
	endX, okX = parseHexOrDecBig(req.EndX)
	endY, okY = parseHexOrDecBig(req.EndY)
	if !okA || !okB || !okX || !okY {
		return walkNonce, nil, nil, nil, nil, 0, fmt.Errorf("invalid hex/decimal big integer in endA/endB/endX/endY")
	}
	if endA.Sign() < 0 || endA.Cmp(tier.n) >= 0 || endB.Sign() < 0 || endB.Cmp(tier.n) >= 0 {
		return walkNonce, nil, nil, nil, nil, 0, fmt.Errorf("endA/endB out of range [0, n)")
	}
	if !tier.isOnCurve(endX, endY) {
		return walkNonce, nil, nil, nil, nil, 0, fmt.Errorf("endpoint (endX, endY) is not on curve %s", tier.Name)
	}
	zeroBits = trailingZeroBitsBig(endX, tier.Bits)
	if zeroBits < effStdBits {
		return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("insufficient Distinguished Point zero bits: got %d, need >= %d", zeroBits, effStdBits)
	}

	a0, b0 := tier.deriveStartScalars(tierSeed, minerLower, walkNonce)
	if req.Steps <= PoUWDirectReplayMaxSteps {
		rx, ry, ra, rb, rErr := tier.replayRhoSegment(a0, b0, req.Steps)
		if rErr != nil {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("walk replay error: %w", rErr)
		}
		if rx.Cmp(endX) != 0 || ry.Cmp(endY) != 0 || ra.Cmp(endA) != 0 || rb.Cmp(endB) != 0 {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("canonical Pollard's Rho walk mismatch against deterministic seed")
		}
		return walkNonce, endA, endB, endX, endY, zeroBits, nil
	}

	if strings.TrimSpace(req.CkptRoot) == "" {
		return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("ckptRoot and segmentProofs required when steps > %d", PoUWDirectReplayMaxSteps)
	}
	lx, ly := tier.linearPoint(endA, endB)
	if lx == nil || lx.Cmp(endX) != 0 || ly.Cmp(endY) != 0 {
		return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("endpoint algebraic relation endA*G + endB*Q != (endX, endY)")
	}

	numSegs := ((req.Steps - 1) / PoUWCheckpointStride) + 1
	totalLeaves := numSegs + 1
	requiredSegs := fiatShamirAuditSegments(req.CkptRoot, endX, req.Steps, numSegs)

	proofByIdx := make(map[uint64]PoUWSegmentProof, len(req.SegmentProofs))
	for _, sp := range req.SegmentProofs {
		proofByIdx[sp.SegIdx] = sp
	}
	for _, reqIdx := range requiredSegs {
		sp, ok := proofByIdx[reqIdx]
		if !ok {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("missing Fiat-Shamir audited segment proof segIdx=%d", reqIdx)
		}
		sa, ok1 := parseHexOrDecBig(sp.StartA)
		sb, ok2 := parseHexOrDecBig(sp.StartB)
		ea, ok3 := parseHexOrDecBig(sp.EndA)
		eb, ok4 := parseHexOrDecBig(sp.EndB)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("invalid scalars in segment proof %d", reqIdx)
		}
		if reqIdx == 0 && (sa.Cmp(a0) != 0 || sb.Cmp(b0) != 0) {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("segment 0 start scalars do not match address-bound walk seed")
		}
		if reqIdx == numSegs-1 && (ea.Cmp(endA) != 0 || eb.Cmp(endB) != 0) {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("final segment end scalars do not match submitted (endA, endB)")
		}
		if !verifyMerkleProof(ckptLeafHash(reqIdx, sa, sb), reqIdx, totalLeaves, sp.ProofStart, req.CkptRoot) {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("invalid Merkle proofStart at segment %d", reqIdx)
		}
		if !verifyMerkleProof(ckptLeafHash(reqIdx+1, ea, eb), reqIdx+1, totalLeaves, sp.ProofEnd, req.CkptRoot) {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("invalid Merkle proofEnd at segment %d", reqIdx)
		}
		segLen := PoUWCheckpointStride
		if reqIdx == numSegs-1 {
			segLen = req.Steps - reqIdx*PoUWCheckpointStride
		}
		rx, ry, ra, rb, rErr := tier.replayRhoSegment(sa, sb, segLen)
		if rErr != nil {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("segment %d replay failed: %w", reqIdx, rErr)
		}
		if ra.Cmp(ea) != 0 || rb.Cmp(eb) != 0 {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("segment %d canonical step transition mismatch", reqIdx)
		}
		if reqIdx == numSegs-1 && (rx.Cmp(endX) != 0 || ry.Cmp(endY) != 0) {
			return walkNonce, nil, nil, nil, nil, zeroBits, fmt.Errorf("final segment endpoint mismatch")
		}
	}
	return walkNonce, endA, endB, endX, endY, zeroBits, nil
}

// VerifyAndSubmitBatch validates up to 32 Standard Distinguished Points under the exact
// same cryptographic & leaky-bucket rules as VerifyAndSubmit, aggregates total rewardWei,
// and broadcasts a single BPQ payout transaction for the entire batch.
func (e *PoUWEngine) VerifyAndSubmitBatch(ctx context.Context, req PoUWBatchSubmitRequest, _ string) (*PoUWBatchSubmitResult, int, error) {
	if len(req.Submissions) == 0 {
		return nil, 400, fmt.Errorf("submissions must contain 1..%d Distinguished Points", PoUWMaxBatchSubmissions)
	}
	if len(req.Submissions) > PoUWMaxBatchSubmissions {
		return nil, 400, fmt.Errorf("batch size %d exceeds maximum of %d submissions", len(req.Submissions), PoUWMaxBatchSubmissions)
	}

	batchMinerRaw := strings.TrimSpace(req.Miner)
	if batchMinerRaw == "" {
		batchMinerRaw = strings.TrimSpace(req.Submissions[0].Miner)
	}
	if !common.IsHexAddress(batchMinerRaw) {
		return nil, 400, fmt.Errorf("invalid 0x miner address")
	}
	minerAddr := common.HexToAddress(batchMinerRaw)
	minerLower := strings.ToLower(minerAddr.Hex())

	chainKey := strings.ToLower(strings.TrimSpace(req.Chain))
	if chainKey == "" && len(req.Submissions) > 0 {
		chainKey = strings.ToLower(strings.TrimSpace(req.Submissions[0].Chain))
	}
	if chainKey == "" {
		chainKey = "hub"
	}
	switch chainKey {
	case "hub", "4691", "3":
		chainKey = "hub"
	case "9001", "0x9001", "46911", "3001":
		chainKey = "9001"
	case "9002", "0x9002", "46912", "3002":
		chainKey = "9002"
	case "9003", "0x9003", "46913", "3003":
		chainKey = "9003"
	default:
		return nil, 400, fmt.Errorf("unsupported chain (use hub, 9001, 9002, or 9003)")
	}

	now := time.Now()
	e.mu.Lock()
	e.refillBucketsLocked(now.Unix())
	tier := e.activeTierLocked()
	tp := e.ensureActiveTierProgressLocked()
	tierSeed := tp.TierSeed
	effStdBits := e.effectiveDpBitsLocked()
	e.mu.Unlock()

	type preverifiedItem struct {
		valid     bool
		errMsg    string
		walkNonce string
		seedKey   string
		steps     uint64
		zeroBits  int
		endA      *big.Int
		endB      *big.Int
		endX      *big.Int
		endY      *big.Int
	}

	pre := make([]preverifiedItem, len(req.Submissions))
	seenInBatch := make(map[string]bool, len(req.Submissions))

	for idx, sub := range req.Submissions {
		wnRaw := strings.TrimSpace(sub.WalkNonce)
		if sub.Miner != "" {
			if !common.IsHexAddress(sub.Miner) || strings.ToLower(common.HexToAddress(sub.Miner).Hex()) != minerLower {
				pre[idx] = preverifiedItem{walkNonce: wnRaw, errMsg: "submission miner does not match batch miner"}
				continue
			}
		}
		if sub.TierID != "" && !strings.EqualFold(strings.TrimSpace(sub.TierID), tier.ID) {
			pre[idx] = preverifiedItem{
				walkNonce: wnRaw,
				errMsg:    fmt.Sprintf("tier mismatch: submitted %s, active tier is %s", sub.TierID, tier.ID),
			}
			continue
		}
		wn, endA, endB, endX, endY, zBits, vErr := validateBatchCandidateWalk(tier, tierSeed, effStdBits, minerLower, sub)
		if vErr != nil {
			pre[idx] = preverifiedItem{walkNonce: wn, zeroBits: zBits, errMsg: vErr.Error()}
			continue
		}
		seedKey := fmt.Sprintf("%s|%s|%s", tier.ID, minerLower, wn)
		if seenInBatch[seedKey] {
			pre[idx] = preverifiedItem{walkNonce: wn, zeroBits: zBits, errMsg: "duplicate walkNonce within batch"}
			continue
		}
		seenInBatch[seedKey] = true
		pre[idx] = preverifiedItem{
			valid:     true,
			walkNonce: wn,
			seedKey:   seedKey,
			steps:     sub.Steps,
			zeroBits:  zBits,
			endA:      endA,
			endB:      endB,
			endX:      endX,
			endY:      endY,
		}
	}

	// Commit all accepted shares atomically under engine lock
	e.mu.Lock()
	now = time.Now()
	e.refillBucketsLocked(now.Unix())
	if e.activeTierLocked().ID != tier.ID {
		curID := e.activeTierLocked().ID
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier %s was just cracked! Active tier is now %s", tier.ID, curID)
	}

	curMintedWei, _ := new(big.Int).SetString(e.state.TotalMintedWei, 10)
	if curMintedWei == nil {
		curMintedWei = unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	}
	tp = e.ensureActiveTierProgressLocked()

	results := make([]PoUWBatchItemResult, len(req.Submissions))
	totalRewardWei := big.NewInt(0)
	var (
		acceptedCount    int
		rejectedCount    int
		totalSteps       uint64
		totalShareUnits  uint64
		batchCrackedRec  *CrackedTierRecord
		firstRejectError string
	)

	for idx, p := range pre {
		if !p.valid {
			rejectedCount++
			if firstRejectError == "" {
				firstRejectError = p.errMsg
			}
			results[idx] = PoUWBatchItemResult{
				Index:     idx,
				WalkNonce: p.walkNonce,
				OK:        false,
				Accepted:  false,
				Error:     p.errMsg,
				ZeroBits:  p.zeroBits,
				MintedWei: "0",
				MintedBPQ: "0",
			}
			continue
		}
		if batchCrackedRec != nil {
			rejectedCount++
			msg := fmt.Sprintf("tier %s cracked earlier in batch; active tier is now %s", tier.ID, e.activeTierLocked().ID)
			results[idx] = PoUWBatchItemResult{
				Index:     idx,
				WalkNonce: p.walkNonce,
				OK:        false,
				Accepted:  false,
				Error:     msg,
				ZeroBits:  p.zeroBits,
				MintedWei: "0",
				MintedBPQ: "0",
			}
			continue
		}
		if _, used := e.state.UsedSeeds[p.seedKey]; used {
			rejectedCount++
			msg := "duplicate walkNonce already claimed for this address and tier"
			if firstRejectError == "" {
				firstRejectError = msg
			}
			results[idx] = PoUWBatchItemResult{
				Index:     idx,
				WalkNonce: p.walkNonce,
				OK:        false,
				Accepted:  false,
				Error:     msg,
				ZeroBits:  p.zeroBits,
				MintedWei: "0",
				MintedBPQ: "0",
			}
			continue
		}

		e.state.UsedSeeds[p.seedKey] = now.Unix()

		bonusBits := p.zeroBits - effStdBits
		if bonusBits < 0 {
			bonusBits = 0
		}
		if bonusBits > PoUWMaxBatchBonusBits {
			bonusBits = PoUWMaxBatchBonusBits
		}
		requestedUnits := (uint64(1) << bonusBits) * PoUWShareUnitScale

		var grantedUnits uint64
		var itemWei *big.Int
		if chainKey == "hub" {
			if e.state.OpenBucketUnits >= requestedUnits {
				grantedUnits = requestedUnits
				e.state.OpenBucketUnits -= grantedUnits
			} else if e.state.OpenBucketUnits > 0 {
				grantedUnits = e.state.OpenBucketUnits / 2
				if grantedUnits == 0 {
					grantedUnits = e.state.OpenBucketUnits
				}
				e.state.OpenBucketUnits -= grantedUnits
			}
			var nextUnits uint64
			itemWei, nextUnits = computeRewardWei(e.state.EmittedCurveUnits, grantedUnits, curMintedWei)
			e.state.EmittedCurveUnits = nextUnits
			curMintedWei.Add(curMintedWei, itemWei)
			e.state.TotalMintedWei = curMintedWei.String()
		} else {
			grantedUnits = requestedUnits
			itemWei = unit.ConvertIotxToRau(5)
		}

		tp.VerifiedSteps += p.steps
		tp.VerifiedDPs++
		if chainKey == "hub" && itemWei != nil && itemWei.Sign() > 0 {
			tm := parseBigOrZero(tp.MintedWei)
			tm.Add(tm, itemWei)
			tp.MintedWei = tm.String()
		}

		ms, ok := e.state.Miners[minerLower]
		if !ok {
			ms = &MinerStats{Address: minerAddr.Hex(), MintedWei: "0"}
			e.state.Miners[minerLower] = ms
		}
		ms.Address = minerAddr.Hex()
		ms.VerifiedSteps += p.steps
		ms.StandardDPs++
		ms.LastActiveSec = now.Unix()
		if chainKey == "hub" {
			ms.ShareUnits += grantedUnits
			prevM, _ := new(big.Int).SetString(ms.MintedWei, 10)
			if prevM == nil {
				prevM = big.NewInt(0)
			}
			prevM.Add(prevM, itemWei)
			ms.MintedWei = prevM.String()
		}

		storedInTable := false
		var itemCracked *CrackedTierRecord
		if p.zeroBits >= tier.BaseDpBits {
			storedInTable = true
			normX := fmtHexBig(p.endX)
			curRec := dpEntry{
				EndXHex:   normX,
				EndYHex:   fmtHexBig(p.endY),
				EndAHex:   fmtHexBig(p.endA),
				EndBHex:   fmtHexBig(p.endB),
				Miner:     minerAddr.Hex(),
				WalkNonce: p.walkNonce,
				Steps:     p.steps,
				ZeroBits:  p.zeroBits,
				Timestamp: now.Unix(),
			}

			if prev, exists := e.dpTable[normX]; exists {
				pa, _ := parseHexOrDecBig(prev.EndAHex)
				pb, _ := parseHexOrDecBig(prev.EndBHex)
				py, _ := parseHexOrDecBig(prev.EndYHex)
				if pa != nil && pb != nil && py != nil {
					if privD := solveCollisionKey(tier, pa, pb, py, p.endA, p.endB, p.endY); privD != nil {
						itemCracked = &CrackedTierRecord{
							TierIndex:        tier.Index,
							TierID:           tier.ID,
							TierName:         tier.Name,
							Bits:             tier.Bits,
							SolveMethod:      "pollard_rho",
							PrivateKeyHex:    fmtHexBig(privD),
							PublicKeyQx:      tier.QxHex,
							PublicKeyQy:      tier.QyHex,
							CollisionX:       normX,
							FinderPlanter:    prev.Miner,
							FinderCollider:   minerAddr.Hex(),
							TotalVerifiedDPs: tp.VerifiedDPs,
							TotalSteps:       tp.VerifiedSteps,
							CrackedAtUnix:    now.Unix(),
						}
						e.state.CrackedTiers = append(e.state.CrackedTiers, *itemCracked)
						ms.TiersCracked++
						if planterLower := strings.ToLower(prev.Miner); planterLower != minerLower {
							if pms, ok := e.state.Miners[planterLower]; ok {
								pms.TiersCracked++
							}
						}
						if e.state.ActiveTierIndex < len(e.ladder)-1 {
							e.state.ActiveTierIndex++
						}
						e.dpTable = make(map[string]dpEntry)
						nextTP := e.ensureActiveTierProgressLocked()
						nextTP.TierSeed = fmt.Sprintf("BunkerNet-TierSeed-v1:%s:after-%s-%d", e.activeTierLocked().ID, tier.ID, now.Unix())
						batchCrackedRec = itemCracked
					}
				}
			}

			if itemCracked == nil {
				e.dpTable[normX] = curRec
				_ = e.appendDPEntryLocked(tier.ID, curRec)
			}
		}

		acceptedCount++
		totalSteps += p.steps
		totalShareUnits += grantedUnits
		totalRewardWei.Add(totalRewardWei, itemWei)

		results[idx] = PoUWBatchItemResult{
			Index:           idx,
			WalkNonce:       p.walkNonce,
			OK:              true,
			Accepted:        true,
			ZeroBits:        p.zeroBits,
			VerifiedSteps:   p.steps,
			ShareUnits:      grantedUnits,
			CreditedShares:  float64(grantedUnits) / float64(PoUWShareUnitScale),
			MintedWei:       itemWei.String(),
			MintedBPQ:       formatWeiToBPQ(itemWei),
			StoredInDPTable: storedInTable,
			TierCracked:     itemCracked != nil,
			CrackedRecord:   itemCracked,
		}
	}

	activeTierAfter := e.activeTierLocked().ID
	if acceptedCount > 0 {
		_ = e.persistStateLocked()
	}
	e.mu.Unlock()

	if acceptedCount == 0 {
		return &PoUWBatchSubmitResult{
			OK:             false,
			Miner:          minerAddr.Hex(),
			Chain:          chainKey,
			AcceptedCount:  0,
			RejectedCount:  rejectedCount,
			TotalMintedWei: "0",
			TotalMintedBPQ: "0",
			ActiveTierID:   activeTierAfter,
			Results:        results,
			Error:          firstRejectError,
		}, 400, nil
	}

	var txHash string
	var blockNum uint64
	if e.stack != nil && totalRewardWei.Sign() > 0 {
		targetClient := e.resolveChainClient(chainKey)
		if targetClient == nil {
			return nil, 503, fmt.Errorf("chain %s client unavailable", chainKey)
		}
		txCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		rcpt, txErr := e.sendPipelinedFaucetTx(txCtx, chainKey, targetClient, minerAddr, totalRewardWei)
		if txErr != nil {
			log.Printf("[pouw] warn: batch payout failed for %s (%s wei, %d DPs): %v",
				minerAddr.Hex(), totalRewardWei.String(), acceptedCount, txErr)
			return nil, 500, fmt.Errorf("PoUW batch verified (%d DPs) but payout tx failed: %w", acceptedCount, txErr)
		}
		if rcpt.Status != types.ReceiptStatusSuccessful {
			return nil, 500, fmt.Errorf("PoUW batch payout tx reverted: %s", rcpt.TxHash.Hex())
		}
		txHash = rcpt.TxHash.Hex()
		blockNum = rcpt.BlockNumber.Uint64()

		e.stack.state.AddActivity(ActivityItem{
			Timestamp:   time.Now().UnixMilli(),
			Chain:       chainKey,
			Kind:        "pouwMineBatch",
			Summary:     fmt.Sprintf("PoUW batch drip %s BPQ (%d DPs, %d steps on %s) -> %s", formatWeiToBPQ(totalRewardWei), acceptedCount, totalSteps, tier.Name, minerAddr.Hex()),
			TxHash:      txHash,
			BlockNumber: blockNum,
			GasUsed:     rcpt.GasUsed,
		})

		if batchCrackedRec != nil {
			inscribeMsg := []byte(fmt.Sprintf("BUNKERNET_ECC_CRACKED|%s|d=%s|Qx=%s|planter=%s|collider=%s",
				batchCrackedRec.TierID, batchCrackedRec.PrivateKeyHex, batchCrackedRec.PublicKeyQx, batchCrackedRec.FinderPlanter, batchCrackedRec.FinderCollider))
			selfAddr := e.stack.keys.DeployerAddr
			e.stack.deployerMu.Lock()
			aRcpt, aErr := e.stack.hub.client.SendTx(txCtx, e.stack.keys.Deployer, &selfAddr, big.NewInt(0), 120_000, inscribeMsg)
			e.stack.deployerMu.Unlock()
			if aErr == nil && aRcpt.Status == types.ReceiptStatusSuccessful {
				e.mu.Lock()
				batchCrackedRec.AttestTxHash = aRcpt.TxHash.Hex()
				batchCrackedRec.AttestBlock = aRcpt.BlockNumber.Uint64()
				if n := len(e.state.CrackedTiers); n > 0 && e.state.CrackedTiers[n-1].TierID == batchCrackedRec.TierID {
					e.state.CrackedTiers[n-1].AttestTxHash = batchCrackedRec.AttestTxHash
					e.state.CrackedTiers[n-1].AttestBlock = batchCrackedRec.AttestBlock
					_ = e.persistStateLocked()
				}
				e.mu.Unlock()

				e.stack.state.AddActivity(ActivityItem{
					Timestamp:   time.Now().UnixMilli(),
					Chain:       "hub",
					Kind:        "eccCracked",
					Summary:     fmt.Sprintf("Classical curve cracked: %s private key d=%s recovered -> advancing to %s", batchCrackedRec.TierName, batchCrackedRec.PrivateKeyHex, activeTierAfter),
					TxHash:      aRcpt.TxHash.Hex(),
					BlockNumber: aRcpt.BlockNumber.Uint64(),
					GasUsed:     aRcpt.GasUsed,
				})
				log.Printf("[pouw] *** CLASSICAL CURVE CRACKED (batch) *** %s d=%s tx=%s -> next=%s",
					batchCrackedRec.TierName, batchCrackedRec.PrivateKeyHex, aRcpt.TxHash.Hex(), activeTierAfter)
			}
		}
	}

	return &PoUWBatchSubmitResult{
		OK:                  true,
		Miner:               minerAddr.Hex(),
		Chain:               chainKey,
		AcceptedCount:       acceptedCount,
		RejectedCount:       rejectedCount,
		TotalVerifiedSteps:  totalSteps,
		TotalShareUnits:     totalShareUnits,
		TotalCreditedShares: float64(totalShareUnits) / float64(PoUWShareUnitScale),
		TotalMintedWei:      totalRewardWei.String(),
		TotalMintedBPQ:      formatWeiToBPQ(totalRewardWei),
		TxHash:              txHash,
		BlockNumber:         blockNum,
		ActiveTierID:        activeTierAfter,
		TierCracked:         batchCrackedRec != nil,
		CrackedRecord:       batchCrackedRec,
		Results:             results,
	}, 200, nil
}

// sendPipelinedFaucetTx allocates monotonically increasing Faucet nonces and broadcasts immediately
// without holding a lock during the 2.5s block receipt wait, allowing concurrent PoUW shares to settle in 1 block.
func (e *PoUWEngine) sendPipelinedFaucetTx(
	ctx context.Context,
	chainKey string,
	client *subnet.RPCClient,
	toAddr common.Address,
	value *big.Int,
) (*types.Receipt, error) {
	gasPrice := big.NewInt(1_000_000_000_000) // 1 Qev

	e.nonceMu.Lock()
	chainNonce, hasCached := e.nextNonce[chainKey]
	if !hasCached {
		pending, err := client.Eth.PendingNonceAt(ctx, e.stack.keys.FaucetAddr)
		if err != nil {
			e.nonceMu.Unlock()
			return nil, fmt.Errorf("pending nonce: %w", err)
		}
		chainNonce = pending
	}

	tx := types.NewTransaction(chainNonce, toAddr, value, 100_000, gasPrice, nil)
	signed, err := types.SignTx(tx, types.NewEIP155Signer(client.ChainID), e.stack.keys.Faucet)
	if err != nil {
		e.nonceMu.Unlock()
		return nil, fmt.Errorf("sign tx: %w", err)
	}
	if err := client.Eth.SendTransaction(ctx, signed); err != nil {
		// Resync nonce once from mempool on mismatch/eviction
		pending, pErr := client.Eth.PendingNonceAt(ctx, e.stack.keys.FaucetAddr)
		if pErr != nil {
			delete(e.nextNonce, chainKey)
			e.nonceMu.Unlock()
			return nil, fmt.Errorf("send tx: %w", err)
		}
		chainNonce = pending
		tx = types.NewTransaction(chainNonce, toAddr, value, 100_000, gasPrice, nil)
		signed, err = types.SignTx(tx, types.NewEIP155Signer(client.ChainID), e.stack.keys.Faucet)
		if err != nil {
			e.nonceMu.Unlock()
			return nil, fmt.Errorf("sign retry tx: %w", err)
		}
		if err := client.Eth.SendTransaction(ctx, signed); err != nil {
			delete(e.nextNonce, chainKey)
			e.nonceMu.Unlock()
			return nil, fmt.Errorf("send retry tx: %w", err)
		}
	}
	e.nextNonce[chainKey] = chainNonce + 1
	e.nonceMu.Unlock()

	return client.WaitReceipt(ctx, signed.Hash())
}

func parseBigOrZero(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	v, ok := new(big.Int).SetString(strings.TrimSpace(s), 10)
	if !ok || v == nil || v.Sign() < 0 {
		return big.NewInt(0)
	}
	return v
}

func remainingTierWei(tier *ECCTierSpec, tp *TierProgress) *big.Int {
	if tier == nil {
		return big.NewInt(0)
	}
	budgetWei := unit.ConvertIotxToRau(int64(tier.TierBudgetBPQ))
	var mintedWei *big.Int
	if tp != nil {
		mintedWei = parseBigOrZero(tp.MintedWei)
	} else {
		mintedWei = big.NewInt(0)
	}
	rem := new(big.Int).Sub(budgetWei, mintedWei)
	if rem.Sign() < 0 {
		return big.NewInt(0)
	}
	return rem
}

// ComputeKeyCommitHash computes the canonical SHA-256 commitment digest for algorithm-agnostic Direct Key Recovery:
//
//	sha256(lower(tierId) + ":" + lower(prover) + ":" + lower(dHex) + ":" + salt)
func ComputeKeyCommitHash(tierID, prover, dHex, salt string) string {
	preimage := fmt.Sprintf("%s:%s:%s:%s",
		strings.ToLower(strings.TrimSpace(tierID)),
		strings.ToLower(strings.TrimSpace(prover)),
		strings.ToLower(strings.TrimSpace(dHex)),
		salt,
	)
	sum := sha256.Sum256([]byte(preimage))
	return "0x" + hex.EncodeToString(sum[:])
}

func normalizeCommitHash(raw string) (string, bool) {
	clean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "0x"))
	if len(clean) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", false
	}
	return "0x" + clean, true
}

// PoUWCommitKeyRequest is accepted by POST /api/pouw/commit-key.
type PoUWCommitKeyRequest struct {
	TierID     string `json:"tierId"`
	Prover     string `json:"prover"`
	CommitHash string `json:"commitHash"`
}

// PoUWCommitKeyResult is returned by POST /api/pouw/commit-key.
type PoUWCommitKeyResult struct {
	OK                bool   `json:"ok"`
	TierID            string `json:"tierId"`
	Prover            string `json:"prover"`
	CommitHash        string `json:"commitHash"`
	CommittedUnix     int64  `json:"committedUnix"`
	RevealAfter       int64  `json:"revealAfter"`
	MinRevealDelaySec int64  `json:"minRevealDelaySec"`
	Formula           string `json:"formula"`
}

// PoUWRevealKeyRequest is accepted by POST /api/pouw/reveal-key.
type PoUWRevealKeyRequest struct {
	TierID        string `json:"tierId"`
	Prover        string `json:"prover"`
	PrivateKeyHex string `json:"privateKeyHex"`
	Salt          string `json:"salt"`
	Chain         string `json:"chain,omitempty"`
}

// PoUWRevealKeyResult is returned by POST /api/pouw/reveal-key.
type PoUWRevealKeyResult struct {
	OK                 bool               `json:"ok"`
	SolveMethod        string             `json:"solveMethod"`
	TierID             string             `json:"tierId"`
	TierName           string             `json:"tierName"`
	Prover             string             `json:"prover"`
	PrivateKeyHex      string             `json:"privateKeyHex"`
	TierBudgetBPQ      string             `json:"tierBudgetBpq"`
	SweptBPQ           string             `json:"sweptBpq"`
	SweptWei           string             `json:"sweptWei"`
	TotalMintedBPQ     string             `json:"totalMintedBpq"`
	RemainingSupplyBPQ string             `json:"remainingSupplyBpq"`
	TxHash             string             `json:"txHash,omitempty"`
	BlockNumber        uint64             `json:"blockNumber,omitempty"`
	TierCracked        bool               `json:"tierCracked"`
	CrackedRecord      *CrackedTierRecord `json:"crackedRecord,omitempty"`
	NextActiveTierID   string             `json:"nextActiveTierId"`
}

func (e *PoUWEngine) isTierCrackedLocked(tierID string) bool {
	for _, cr := range e.state.CrackedTiers {
		if strings.EqualFold(cr.TierID, tierID) {
			return true
		}
	}
	return false
}

// CommitDirectKey records a front-running-resistant commitment for algorithm-agnostic Direct Key Recovery.
func (e *PoUWEngine) CommitDirectKey(req PoUWCommitKeyRequest) (*PoUWCommitKeyResult, int, error) {
	if !common.IsHexAddress(req.Prover) {
		return nil, 400, fmt.Errorf("invalid 0x prover address")
	}
	proverAddr := common.HexToAddress(req.Prover)
	proverLower := strings.ToLower(proverAddr.Hex())

	normHash, ok := normalizeCommitHash(req.CommitHash)
	if !ok {
		return nil, 400, fmt.Errorf("commitHash must be a 32-byte SHA-256 hex digest (64 hex chars)")
	}

	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()

	tier := e.activeTierLocked()
	if req.TierID != "" && !strings.EqualFold(strings.TrimSpace(req.TierID), tier.ID) {
		return nil, 409, fmt.Errorf("tier mismatch: submitted %s, active tier is %s", req.TierID, tier.ID)
	}
	if e.isTierCrackedLocked(tier.ID) {
		return nil, 409, fmt.Errorf("tier %s is already cracked", tier.ID)
	}

	// Prune expired commitments (>24h old)
	cutoff := now.Add(-PoUWSoloCommitTTL).Unix()
	for k, c := range e.state.KeyCommits {
		if c.CommittedUnix < cutoff {
			delete(e.state.KeyCommits, k)
		}
	}

	commitKey := fmt.Sprintf("%s|%s|%s", strings.ToLower(tier.ID), proverLower, normHash)
	if existing, exists := e.state.KeyCommits[commitKey]; exists {
		return &PoUWCommitKeyResult{
			OK:                true,
			TierID:            existing.TierID,
			Prover:            existing.Prover,
			CommitHash:        existing.CommitHash,
			CommittedUnix:     existing.CommittedUnix,
			RevealAfter:       existing.RevealAfter,
			MinRevealDelaySec: int64(e.soloRevealDelay.Seconds()),
			Formula:           `sha256(lower(tierId) + ":" + lower(prover) + ":" + lower(dHex) + ":" + salt)`,
		}, 200, nil
	}

	rec := KeyCommitment{
		TierID:        tier.ID,
		Prover:        proverAddr.Hex(),
		CommitHash:    normHash,
		CommittedUnix: now.Unix(),
		RevealAfter:   now.Add(e.soloRevealDelay).Unix(),
	}
	e.state.KeyCommits[commitKey] = rec
	_ = e.persistStateLocked()

	return &PoUWCommitKeyResult{
		OK:                true,
		TierID:            rec.TierID,
		Prover:            rec.Prover,
		CommitHash:        rec.CommitHash,
		CommittedUnix:     rec.CommittedUnix,
		RevealAfter:       rec.RevealAfter,
		MinRevealDelaySec: int64(e.soloRevealDelay.Seconds()),
		Formula:           `sha256(lower(tierId) + ":" + lower(prover) + ":" + lower(dHex) + ":" + salt)`,
	}, 200, nil
}

// RevealDirectKey verifies a previously committed private key d such that d * G == Q on the active tier's curve,
// sweeps the remaining unminted BPQ budget of that tier (clamped by the 21M cap), marks the tier SOLVED (Solo Kill),
// records the prover on the leaderboard, and advances to the next tier.
func (e *PoUWEngine) RevealDirectKey(ctx context.Context, req PoUWRevealKeyRequest) (*PoUWRevealKeyResult, int, error) {
	if !common.IsHexAddress(req.Prover) {
		return nil, 400, fmt.Errorf("invalid 0x prover address")
	}
	proverAddr := common.HexToAddress(req.Prover)
	proverLower := strings.ToLower(proverAddr.Hex())

	salt := req.Salt
	if len(salt) == 0 || len(salt) > 128 {
		return nil, 400, fmt.Errorf("salt must be 1..128 characters")
	}

	privD, ok := parseHexOrDecBig(req.PrivateKeyHex)
	if !ok || privD == nil || privD.Sign() <= 0 {
		return nil, 400, fmt.Errorf("invalid privateKeyHex: expected positive hex (0x...) or decimal scalar")
	}

	e.mu.Lock()
	tier := e.activeTierLocked()
	if req.TierID != "" && !strings.EqualFold(strings.TrimSpace(req.TierID), tier.ID) {
		activeID := tier.ID
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier mismatch: submitted %s, active tier is %s", req.TierID, activeID)
	}
	if e.isTierCrackedLocked(tier.ID) {
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier %s is already cracked", tier.ID)
	}
	if privD.Cmp(tier.n) >= 0 {
		e.mu.Unlock()
		return nil, 400, fmt.Errorf("privateKeyHex out of range [1, n)")
	}

	// Look up matching commitment (accept canonical minimal 0x-hex or exact trimmed raw input)
	canonHex := fmtHexBig(privD)
	rawLower := strings.ToLower(strings.TrimSpace(req.PrivateKeyHex))
	hCanon := ComputeKeyCommitHash(tier.ID, proverLower, canonHex, salt)
	hRaw := ComputeKeyCommitHash(tier.ID, proverLower, rawLower, salt)

	keyCanon := fmt.Sprintf("%s|%s|%s", strings.ToLower(tier.ID), proverLower, hCanon)
	keyRaw := fmt.Sprintf("%s|%s|%s", strings.ToLower(tier.ID), proverLower, hRaw)

	commitKey := keyCanon
	commit, found := e.state.KeyCommits[keyCanon]
	if !found && keyRaw != keyCanon {
		commitKey = keyRaw
		commit, found = e.state.KeyCommits[keyRaw]
	}
	if !found {
		e.mu.Unlock()
		return nil, 400, fmt.Errorf("no matching commitment found for (tierId, prover, privateKeyHex, salt); submit POST /api/pouw/commit-key first")
	}

	now := time.Now()
	if now.Unix() < commit.RevealAfter {
		wait := commit.RevealAfter - now.Unix()
		e.mu.Unlock()
		return nil, 425, fmt.Errorf("reveal delay not satisfied; wait %ds to prevent front-running", wait)
	}
	e.mu.Unlock()

	// Algorithm-agnostic cryptographic verification outside lock: d * G == Q
	gx, gy := tier.scalarMul(privD, tier.gx, tier.gy)
	if gx == nil || gy == nil || gx.Cmp(tier.qx) != 0 || gy.Cmp(tier.qy) != 0 {
		return nil, 400, fmt.Errorf("invalid private key: d * G != Q on curve %s", tier.Name)
	}

	// Commit Solo Kill state transition atomically under lock
	e.mu.Lock()
	now = time.Now()
	e.refillBucketsLocked(now.Unix())
	if e.activeTierLocked().ID != tier.ID || e.isTierCrackedLocked(tier.ID) {
		curID := e.activeTierLocked().ID
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("tier %s was already cracked; active tier is now %s", tier.ID, curID)
	}
	if _, stillExists := e.state.KeyCommits[commitKey]; !stillExists {
		e.mu.Unlock()
		return nil, 409, fmt.Errorf("commitment already consumed")
	}
	delete(e.state.KeyCommits, commitKey)

	tp := e.ensureActiveTierProgressLocked()
	curMintedWei := parseBigOrZero(e.state.TotalMintedWei)
	if curMintedWei.Sign() == 0 {
		curMintedWei = unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	}
	maxCapWei := unit.ConvertIotxToRau(int64(PoUWMaxSupplyBPQ))
	availGlobalWei := new(big.Int).Sub(maxCapWei, curMintedWei)
	if availGlobalWei.Sign() < 0 {
		availGlobalWei = big.NewInt(0)
	}

	sweepWei := remainingTierWei(tier, tp)
	if sweepWei.Cmp(availGlobalWei) > 0 {
		sweepWei.Set(availGlobalWei)
	}

	// Credit tier & global supply
	tm := parseBigOrZero(tp.MintedWei)
	tm.Add(tm, sweepWei)
	tp.MintedWei = tm.String()

	curMintedWei.Add(curMintedWei, sweepWei)
	e.state.TotalMintedWei = curMintedWei.String()

	// Credit leaderboard entry for Solo Kill solver
	ms, ok := e.state.Miners[proverLower]
	if !ok {
		ms = &MinerStats{Address: proverAddr.Hex(), MintedWei: "0"}
		e.state.Miners[proverLower] = ms
	}
	ms.Address = proverAddr.Hex()
	ms.TiersCracked++
	ms.LastActiveSec = now.Unix()
	prevM := parseBigOrZero(ms.MintedWei)
	prevM.Add(prevM, sweepWei)
	ms.MintedWei = prevM.String()
	// Convert swept BPQ into equivalent ShareUnits (1 Standard Share = 5 BPQ in Era 0) for leaderboard ranking
	if sweepWei.Sign() > 0 {
		fiveBPQ := unit.ConvertIotxToRau(5)
		scaled := new(big.Int).Mul(sweepWei, new(big.Int).SetUint64(PoUWShareUnitScale))
		scaled.Quo(scaled, fiveBPQ)
		if scaled.IsUint64() {
			ms.ShareUnits += scaled.Uint64()
		}
	}

	crackedRec := &CrackedTierRecord{
		TierIndex:        tier.Index,
		TierID:           tier.ID,
		TierName:         tier.Name,
		Bits:             tier.Bits,
		SolveMethod:      "solo_kill",
		SoloSweepBPQ:     formatWeiToBPQ(sweepWei),
		PrivateKeyHex:    canonHex,
		PublicKeyQx:      tier.QxHex,
		PublicKeyQy:      tier.QyHex,
		CollisionX:       "DIRECT_KEY_RECOVERY",
		FinderPlanter:    proverAddr.Hex(),
		FinderCollider:   proverAddr.Hex(),
		TotalVerifiedDPs: tp.VerifiedDPs,
		TotalSteps:       tp.VerifiedSteps,
		CrackedAtUnix:    now.Unix(),
	}
	e.state.CrackedTiers = append(e.state.CrackedTiers, *crackedRec)

	if e.state.ActiveTierIndex < len(e.ladder)-1 {
		e.state.ActiveTierIndex++
	}
	e.dpTable = make(map[string]dpEntry)
	nextTP := e.ensureActiveTierProgressLocked()
	nextTP.TierSeed = fmt.Sprintf("BunkerNet-TierSeed-v1:%s:after-%s-solo-%d", e.activeTierLocked().ID, tier.ID, now.Unix())

	nextActiveID := e.activeTierLocked().ID
	remSupplyWei := new(big.Int).Sub(maxCapWei, curMintedWei)
	if remSupplyWei.Sign() < 0 {
		remSupplyWei = big.NewInt(0)
	}
	_ = e.persistStateLocked()
	e.mu.Unlock()

	var txHash string
	var blockNum uint64
	if e.stack != nil {
		txCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		if sweepWei.Sign() > 0 {
			if targetClient := e.resolveChainClient("hub"); targetClient != nil {
				rcpt, txErr := e.sendPipelinedFaucetTx(txCtx, "hub", targetClient, proverAddr, sweepWei)
				if txErr != nil {
					log.Printf("[pouw] warn: solo kill payout failed for %s (%s wei): %v", proverAddr.Hex(), sweepWei.String(), txErr)
				} else if rcpt.Status == types.ReceiptStatusSuccessful {
					txHash = rcpt.TxHash.Hex()
					blockNum = rcpt.BlockNumber.Uint64()
					e.stack.state.AddActivity(ActivityItem{
						Timestamp:   time.Now().UnixMilli(),
						Chain:       "hub",
						Kind:        "pouwSoloKill",
						Summary:     fmt.Sprintf("Solo Kill Sweep: %s BPQ on %s (d*G == Q) -> %s", formatWeiToBPQ(sweepWei), tier.Name, proverAddr.Hex()),
						TxHash:      txHash,
						BlockNumber: blockNum,
						GasUsed:     rcpt.GasUsed,
					})
				}
			}
		}

		inscribeMsg := []byte(fmt.Sprintf("BUNKERNET_ECC_CRACKED|%s|method=solo_kill|d=%s|Qx=%s|solver=%s|sweepBpq=%s",
			crackedRec.TierID, crackedRec.PrivateKeyHex, crackedRec.PublicKeyQx, proverAddr.Hex(), crackedRec.SoloSweepBPQ))
		selfAddr := e.stack.keys.DeployerAddr
		e.stack.deployerMu.Lock()
		aRcpt, aErr := e.stack.hub.client.SendTx(txCtx, e.stack.keys.Deployer, &selfAddr, big.NewInt(0), 120_000, inscribeMsg)
		e.stack.deployerMu.Unlock()
		if aErr == nil && aRcpt.Status == types.ReceiptStatusSuccessful {
			e.mu.Lock()
			crackedRec.AttestTxHash = aRcpt.TxHash.Hex()
			crackedRec.AttestBlock = aRcpt.BlockNumber.Uint64()
			if n := len(e.state.CrackedTiers); n > 0 && e.state.CrackedTiers[n-1].TierID == crackedRec.TierID {
				e.state.CrackedTiers[n-1].AttestTxHash = crackedRec.AttestTxHash
				e.state.CrackedTiers[n-1].AttestBlock = crackedRec.AttestBlock
				_ = e.persistStateLocked()
			}
			e.mu.Unlock()

			e.stack.state.AddActivity(ActivityItem{
				Timestamp:   time.Now().UnixMilli(),
				Chain:       "hub",
				Kind:        "eccCracked",
				Summary:     fmt.Sprintf("SOLVED · Solo Kill: %s private key d=%s recovered by %s -> advancing to %s", crackedRec.TierName, crackedRec.PrivateKeyHex, proverAddr.Hex(), nextActiveID),
				TxHash:      aRcpt.TxHash.Hex(),
				BlockNumber: aRcpt.BlockNumber.Uint64(),
				GasUsed:     aRcpt.GasUsed,
			})
			log.Printf("[pouw] *** SOLO KILL DIRECT KEY RECOVERY *** %s d=%s sweep=%s BPQ tx=%s -> next=%s",
				crackedRec.TierName, crackedRec.PrivateKeyHex, crackedRec.SoloSweepBPQ, aRcpt.TxHash.Hex(), nextActiveID)
		}
	}

	return &PoUWRevealKeyResult{
		OK:                 true,
		SolveMethod:        "solo_kill",
		TierID:             tier.ID,
		TierName:           tier.Name,
		Prover:             proverAddr.Hex(),
		PrivateKeyHex:      canonHex,
		TierBudgetBPQ:      fmt.Sprintf("%d", tier.TierBudgetBPQ),
		SweptBPQ:           formatWeiToBPQ(sweepWei),
		SweptWei:           sweepWei.String(),
		TotalMintedBPQ:     formatWeiToBPQ(curMintedWei),
		RemainingSupplyBPQ: formatWeiToBPQ(remSupplyWei),
		TxHash:             txHash,
		BlockNumber:        blockNum,
		TierCracked:        true,
		CrackedRecord:      crackedRec,
		NextActiveTierID:   nextActiveID,
	}, 200, nil
}
