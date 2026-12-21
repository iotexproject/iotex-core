// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/sysinfo"
)

// isConsensusParticipant reports whether this node hands at least one producer
// key to consensus: it runs RollDPoS, is active, and its resolved producer key
// set (after producerPrivKeyRange filtering, exactly what consensus receives) is
// non-empty and is not just the throwaway key generated into config.Default,
// which is all a plain full node has. It does not consult the on-chain delegate
// set, so it never blocks startup; an unusable key configuration counts as
// "not a participant" (the node's own startup reports that error).
func isConsensusParticipant(cfg config.Config) (participant bool) {
	defer func() {
		if recover() != nil {
			participant = false
		}
	}()
	if cfg.Consensus.Scheme != config.RollDPoSScheme || !cfg.System.Active ||
		cfg.Chain.ProducerPrivKey == "" || cfg.Chain.ProducerPrivKey == config.Default.Chain.ProducerPrivKey {
		return false
	}
	return len(cfg.Chain.ProducerPrivateKeys()) > 0
}

// LogHostReadiness logs the host's SHA-2 hardware acceleration status
// synchronously, like the other startup logs (so it shares their dependence on
// the log destination being writable). It is diagnostics only and must never
// affect startup: any panic is swallowed silently, because logging again, or
// logging the panic value, could fail the same way or expose unrelated data.
func LogHostReadiness(cfg config.Config) {
	defer func() { _ = recover() }()
	sysinfo.LogStartup(log.L(), sysinfo.Detect(), isConsensusParticipant(cfg))
}
