// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxTelemetrySamples = 16384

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
	BunkerLifecycleRequired    atomic.Bool   `json:"bunkerLifecycleRequired,omitempty"`
	BunkerVaultsCreated        atomic.Bool   `json:"bunkerVaultsCreated,omitempty"`
	BunkerLifecycleCompleted   atomic.Bool   `json:"bunkerLifecycleCompleted,omitempty"`

	latencies   boundedSampleReservoir
	queueDelays boundedSampleReservoir
	errMu       sync.Mutex
	errors      []string
}

// boundedSampleReservoir maintains exact count/sum/max alongside an O(1)-memory
// Algorithm R reservoir sample for bounded percentile estimation.
type boundedSampleReservoir struct {
	mu      sync.Mutex
	count   uint64
	sumMs   float64
	max     time.Duration
	samples []time.Duration
	rng     *rand.Rand
}

func (r *boundedSampleReservoir) record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rng == nil {
		r.rng = rand.New(rand.NewSource(0x50514149))
	}
	r.count++
	r.sumMs += float64(d.Microseconds()) / 1000.0
	if d > r.max {
		r.max = d
	}
	if len(r.samples) < maxTelemetrySamples {
		r.samples = append(r.samples, d)
		return
	}
	if r.count <= math.MaxInt64 {
		if j := uint64(r.rng.Int63n(int64(r.count))); j < maxTelemetrySamples {
			r.samples[j] = d
		}
	}
}

func (r *boundedSampleReservoir) stats() (count uint64, avgMs, maxMs, p50, p95, p99 float64) {
	r.mu.Lock()
	count = r.count
	if count > 0 {
		avgMs = r.sumMs / float64(count)
		maxMs = float64(r.max.Microseconds()) / 1000.0
	}
	copied := append([]time.Duration(nil), r.samples...)
	r.mu.Unlock()

	if len(copied) == 0 {
		return count, avgMs, maxMs, 0, 0, 0
	}
	sort.Slice(copied, func(i, j int) bool { return copied[i] < copied[j] })
	pct := func(q float64) float64 {
		idx := int(float64(len(copied)-1) * q)
		return float64(copied[idx].Microseconds()) / 1000.0
	}
	return count, avgMs, maxMs, pct(0.50), pct(0.95), pct(0.99)
}

// RecordLatency records a confirmation latency sample using bounded reservoir sampling.
func (s *WorkloadStats) RecordLatency(d time.Duration) {
	s.latencies.record(d)
}

// RecordQueueDelay records a receipt tracker queue delay sample using bounded reservoir sampling.
func (s *WorkloadStats) RecordQueueDelay(d time.Duration) {
	s.queueDelays.record(d)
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

// Snapshot returns a JSON-friendly snapshot with percentiles and exact aggregates.
func (s *WorkloadStats) Snapshot() WorkloadSummary {
	latCount, avgLat, maxLat, p50Lat, p95Lat, p99Lat := s.latencies.stats()
	qCount, _, maxQ, p50Q, p95Q, _ := s.queueDelays.stats()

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
		BunkerLifecycleRequired:    s.BunkerLifecycleRequired.Load(),
		BunkerVaultsCreated:        s.BunkerVaultsCreated.Load(),
		BunkerLifecycleCompleted:   s.BunkerLifecycleCompleted.Load(),
		LatencySampleCount:         latCount,
		AvgLatencyMs:               avgLat,
		MaxLatencyMs:               maxLat,
		P50LatencyMs:               p50Lat,
		P95LatencyMs:               p95Lat,
		P99LatencyMs:               p99Lat,
		QueueDelaySampleCount:      qCount,
		MaxQueueDelayMs:            maxQ,
		P50QueueDelayMs:            p50Q,
		P95QueueDelayMs:            p95Q,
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
	BunkerLifecycleRequired    bool     `json:"bunkerLifecycleRequired,omitempty"`
	BunkerVaultsCreated        bool     `json:"bunkerVaultsCreated,omitempty"`
	BunkerLifecycleCompleted   bool     `json:"bunkerLifecycleCompleted,omitempty"`
	LatencySampleCount         uint64   `json:"latencySampleCount,omitempty"`
	AvgLatencyMs               float64  `json:"avgLatencyMs,omitempty"`
	MaxLatencyMs               float64  `json:"maxLatencyMs,omitempty"`
	P50LatencyMs               float64  `json:"p50LatencyMs"`
	P95LatencyMs               float64  `json:"p95LatencyMs"`
	P99LatencyMs               float64  `json:"p99LatencyMs"`
	QueueDelaySampleCount      uint64   `json:"queueDelaySampleCount,omitempty"`
	MaxQueueDelayMs            float64  `json:"maxQueueDelayMs,omitempty"`
	P50QueueDelayMs            float64  `json:"p50QueueDelayMs,omitempty"`
	P95QueueDelayMs            float64  `json:"p95QueueDelayMs,omitempty"`
	Errors                     []string `json:"errors,omitempty"`
}

// MissingBunkerMilestones reports whether a required BunkerNet workload failed to complete its full lifecycle.
func (w WorkloadSummary) MissingBunkerMilestones() bool {
	return w.BunkerLifecycleRequired && (!w.BunkerVaultsCreated || !w.BunkerConservationVerified || !w.BunkerLifecycleCompleted || w.BunkerSchemesBroken < 3)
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
// invariant mismatch, missing mandatory BunkerNet milestone, convergence split, or fatal error was detected.
func (r *Report) HasFailures() bool {
	for _, w := range r.Workloads {
		if w.MissingBunkerMilestones() {
			return true
		}
	}
	return r.TotalFailed > 0 ||
		r.TotalAdvUnexpected > 0 ||
		r.TotalAdvMismatched > 0 ||
		r.TotalInvariantFailures > 0 ||
		!r.ConvergenceOK ||
		len(r.FatalErrors) > 0
}

// FailureSummary returns a concise description of detected failure counts and fatal errors.
func (r *Report) FailureSummary() string {
	bunkerIncomplete := 0
	for _, w := range r.Workloads {
		if w.MissingBunkerMilestones() {
			bunkerIncomplete++
		}
	}
	base := fmt.Sprintf("failed=%d advUnexpected=%d advMismatched=%d invariantFailures=%d advUnresolved=%d bunkerIncomplete=%d convergence=%v fatal=%d",
		r.TotalFailed, r.TotalAdvUnexpected, r.TotalAdvMismatched, r.TotalInvariantFailures, r.TotalAdvUnresolved, bunkerIncomplete, r.ConvergenceOK, len(r.FatalErrors))
	if len(r.FatalErrors) > 0 {
		return fmt.Sprintf("%s fatalErrors=[%s]", base, strings.Join(r.FatalErrors, "; "))
	}
	return base
}
