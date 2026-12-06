// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Supported workload modes.
const (
	ModeCandGuard      = "candguard"
	ModeBucketGuard    = "bucketguard"
	ModeBunkerNet      = "bunkernet"
	ModeKZGAdversarial = "kzg-adversarial"
	ModeTPSFlood       = "tps-flood"
	ModePQAIAll        = "pqai-all"
)

// Config controls multi-endpoint PQAI load & adversarial stress runs.
type Config struct {
	Endpoints       []string
	InprocCluster   int
	BlockInterval   time.Duration
	Mode            string
	APS             int
	Workers         int
	Duration        time.Duration
	Accounts        int
	Insecure        bool
	CheckReceipt    bool
	KeyPairsPath    string
	LoadTokenAmount *big.Int
	ContractAddr    string
	GasPrice        *big.Int
	EVMNetworkID    uint32
	KeepClusterDB   bool
	JSONOutput      bool
	Verbose         bool
}

// Validate normalizes and checks Config fields.
func (c *Config) Validate() error {
	if c.Mode == "" {
		c.Mode = ModePQAIAll
	}
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	switch c.Mode {
	case ModeCandGuard, ModeBucketGuard, ModeBunkerNet, ModeKZGAdversarial, ModeTPSFlood, ModePQAIAll:
	default:
		return fmt.Errorf("unsupported mode %q (want candguard|bucketguard|bunkernet|kzg-adversarial|tps-flood|pqai-all)", c.Mode)
	}
	if c.InprocCluster <= 0 && len(c.Endpoints) == 0 {
		c.Endpoints = []string{"127.0.0.1:14014"}
	}
	if c.BlockInterval <= 0 {
		c.BlockInterval = 500 * time.Millisecond
	}
	if c.APS <= 0 {
		c.APS = 50
	}
	if c.Workers <= 0 {
		c.Workers = 8
	}
	if c.Duration <= 0 {
		c.Duration = 30 * time.Second
	}
	if c.Accounts <= 0 {
		c.Accounts = 16
	}
	if c.GasPrice == nil || c.GasPrice.Sign() <= 0 {
		// Use 10 Qev headroom so sustained >50%-gas bursts don't drop actions under EIP-1559 base-fee spikes.
		c.GasPrice = big.NewInt(10_000_000_000_000)
	}
	if c.LoadTokenAmount == nil {
		c.LoadTokenAmount = big.NewInt(0)
	}
	return nil
}

// WorkloadStats tracks per-workload counters and latencies safely across goroutines.
type WorkloadStats struct {
	Name                       string        `json:"name"`
	TxCreated                  atomic.Uint64 `json:"txCreated"`
	TxAccepted                 atomic.Uint64 `json:"txAccepted"`
	TxConfirmed                atomic.Uint64 `json:"txConfirmed"`
	TxFailed                   atomic.Uint64 `json:"txFailed"`
	AdversarialSent            atomic.Uint64 `json:"adversarialSent"`
	AdversarialRejected        atomic.Uint64 `json:"adversarialRejected"`
	AdversarialFailedOnChain   atomic.Uint64 `json:"adversarialFailedOnChain"`
	AdversarialUnresolved      atomic.Uint64 `json:"adversarialUnresolved"`
	AdversarialMismatched      atomic.Uint64 `json:"adversarialMismatched"`
	AdversarialUnexpectedPass  atomic.Uint64 `json:"adversarialUnexpectedPass"`
	InvariantFailures          atomic.Uint64 `json:"invariantFailures"`
	TotalGasConsumed           atomic.Uint64 `json:"totalGasConsumed"`
	CheckpointsSubmitted       atomic.Uint64 `json:"checkpointsSubmitted"`
	SubtreeCertsPublished      atomic.Uint64 `json:"subtreeCertsPublished"`
	BunkerSchemesBroken        atomic.Uint64 `json:"bunkerSchemesBroken"`
	BunkerConservationVerified atomic.Bool   `json:"bunkerConservationVerified"`

	latMu       sync.Mutex
	latencies   []time.Duration
	queueMu     sync.Mutex
	queueDelays []time.Duration
	errMu       sync.Mutex
	errors      []string
}

// RecordLatency records a confirmation latency sample.
func (s *WorkloadStats) RecordLatency(d time.Duration) {
	s.latMu.Lock()
	s.latencies = append(s.latencies, d)
	s.latMu.Unlock()
}

// RecordQueueDelay records a receipt tracker queue delay sample.
func (s *WorkloadStats) RecordQueueDelay(d time.Duration) {
	s.queueMu.Lock()
	s.queueDelays = append(s.queueDelays, d)
	s.queueMu.Unlock()
}

// RecordError records up to 50 diagnostic errors.
func (s *WorkloadStats) RecordError(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	if len(s.errors) < 50 {
		s.errors = append(s.errors, err.Error())
	}
	s.errMu.Unlock()
}

// Snapshot returns a JSON-friendly snapshot with percentiles.
func (s *WorkloadStats) Snapshot() WorkloadSummary {
	s.latMu.Lock()
	lats := append([]time.Duration(nil), s.latencies...)
	s.latMu.Unlock()
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	p := func(pct float64) float64 {
		if len(lats) == 0 {
			return 0
		}
		idx := int(float64(len(lats)-1) * pct)
		return float64(lats[idx].Microseconds()) / 1000.0
	}
	s.queueMu.Lock()
	qDelays := append([]time.Duration(nil), s.queueDelays...)
	s.queueMu.Unlock()
	sort.Slice(qDelays, func(i, j int) bool { return qDelays[i] < qDelays[j] })
	pq := func(pct float64) float64 {
		if len(qDelays) == 0 {
			return 0
		}
		idx := int(float64(len(qDelays)-1) * pct)
		return float64(qDelays[idx].Microseconds()) / 1000.0
	}
	s.errMu.Lock()
	errs := append([]string(nil), s.errors...)
	s.errMu.Unlock()
	return WorkloadSummary{
		Name:                       s.Name,
		TxCreated:                  s.TxCreated.Load(),
		TxAccepted:                 s.TxAccepted.Load(),
		TxConfirmed:                s.TxConfirmed.Load(),
		TxFailed:                   s.TxFailed.Load(),
		AdversarialSent:            s.AdversarialSent.Load(),
		AdversarialRejected:        s.AdversarialRejected.Load(),
		AdversarialFailedOnChain:   s.AdversarialFailedOnChain.Load(),
		AdversarialUnresolved:      s.AdversarialUnresolved.Load(),
		AdversarialMismatched:      s.AdversarialMismatched.Load(),
		AdversarialUnexpectedPass:  s.AdversarialUnexpectedPass.Load(),
		InvariantFailures:          s.InvariantFailures.Load(),
		TotalGasConsumed:           s.TotalGasConsumed.Load(),
		CheckpointsSubmitted:       s.CheckpointsSubmitted.Load(),
		SubtreeCertsPublished:      s.SubtreeCertsPublished.Load(),
		BunkerSchemesBroken:        s.BunkerSchemesBroken.Load(),
		BunkerConservationVerified: s.BunkerConservationVerified.Load(),
		P50LatencyMs:               p(0.50),
		P95LatencyMs:               p(0.95),
		P99LatencyMs:               p(0.99),
		P50QueueDelayMs:            pq(0.50),
		P95QueueDelayMs:            pq(0.95),
		Errors:                     errs,
	}
}

// WorkloadSummary is an immutable telemetry snapshot for a workload.
type WorkloadSummary struct {
	Name                       string   `json:"name"`
	TxCreated                  uint64   `json:"txCreated"`
	TxAccepted                 uint64   `json:"txAccepted"`
	TxConfirmed                uint64   `json:"txConfirmed"`
	TxFailed                   uint64   `json:"txFailed"`
	AdversarialSent            uint64   `json:"adversarialSent"`
	AdversarialRejected        uint64   `json:"adversarialRejected"`
	AdversarialFailedOnChain   uint64   `json:"adversarialFailedOnChain"`
	AdversarialUnresolved      uint64   `json:"adversarialUnresolved"`
	AdversarialMismatched      uint64   `json:"adversarialMismatched"`
	AdversarialUnexpectedPass  uint64   `json:"adversarialUnexpectedPass"`
	InvariantFailures          uint64   `json:"invariantFailures"`
	TotalGasConsumed           uint64   `json:"totalGasConsumed"`
	CheckpointsSubmitted       uint64   `json:"checkpointsSubmitted"`
	SubtreeCertsPublished      uint64   `json:"subtreeCertsPublished"`
	BunkerSchemesBroken        uint64   `json:"bunkerSchemesBroken"`
	BunkerConservationVerified bool     `json:"bunkerConservationVerified"`
	P50LatencyMs               float64  `json:"p50LatencyMs"`
	P95LatencyMs               float64  `json:"p95LatencyMs"`
	P99LatencyMs               float64  `json:"p99LatencyMs"`
	P50QueueDelayMs            float64  `json:"p50QueueDelayMs,omitempty"`
	P95QueueDelayMs            float64  `json:"p95QueueDelayMs,omitempty"`
	Errors                     []string `json:"errors,omitempty"`
}

// NodeTip captures tip block metadata for convergence checking.
type NodeTip struct {
	Endpoint  string `json:"endpoint"`
	Height    uint64 `json:"height"`
	BlockHash string `json:"blockHash"`
	StateRoot string `json:"stateRoot"`
}

// Report aggregates telemetry and convergence checks across the entire run.
type Report struct {
	Mode                   string            `json:"mode"`
	Endpoints              []string          `json:"endpoints"`
	ElapsedSeconds         float64           `json:"elapsedSeconds"`
	StartHeight            uint64            `json:"startHeight"`
	EndHeight              uint64            `json:"endHeight"`
	EffectiveTPS           float64           `json:"effectiveTps"`
	TotalCreated           uint64            `json:"totalCreated"`
	TotalConfirmed         uint64            `json:"totalConfirmed"`
	TotalFailed            uint64            `json:"totalFailed"`
	TotalAdvRejected       uint64            `json:"totalAdversarialRejected"`
	TotalAdvUnresolved     uint64            `json:"totalAdversarialUnresolved"`
	TotalAdvMismatched     uint64            `json:"totalAdversarialMismatched"`
	TotalAdvUnexpected     uint64            `json:"totalAdversarialUnexpectedPass"`
	TotalInvariantFailures uint64            `json:"totalInvariantFailures"`
	TotalGasConsumed       uint64            `json:"totalGasConsumed"`
	ConvergenceOK          bool              `json:"convergenceOk"`
	ConvergenceHeight      uint64            `json:"convergenceHeight"`
	ConvergenceHash        string            `json:"convergenceHash"`
	NodeTips               []NodeTip         `json:"nodeTips"`
	Workloads              []WorkloadSummary `json:"workloads"`
	FatalErrors            []string          `json:"fatalErrors,omitempty"`
}

// HasFailures reports whether any valid action failure, adversarial escape,
// invariant mismatch, convergence split, or fatal error was detected during the run.
func (r *Report) HasFailures() bool {
	return r.TotalFailed > 0 ||
		r.TotalAdvUnexpected > 0 ||
		r.TotalAdvMismatched > 0 ||
		r.TotalInvariantFailures > 0 ||
		!r.ConvergenceOK ||
		len(r.FatalErrors) > 0
}

// FailureSummary returns a concise description of detected failure counts and fatal errors.
func (r *Report) FailureSummary() string {
	base := fmt.Sprintf("failed=%d advUnexpected=%d advMismatched=%d invariantFailures=%d advUnresolved=%d convergence=%v fatal=%d",
		r.TotalFailed, r.TotalAdvUnexpected, r.TotalAdvMismatched, r.TotalInvariantFailures, r.TotalAdvUnresolved, r.ConvergenceOK, len(r.FatalErrors))
	if len(r.FatalErrors) > 0 {
		return fmt.Sprintf("%s fatalErrors=[%s]", base, strings.Join(r.FatalErrors, "; "))
	}
	return base
}
