// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/sysinfo"
)

// hasConfiguredProducerKey reports whether the configuration names at least one
// producer key that will be handed to consensus: node runs RollDPoS, is active,
// and the configured key list, after producerPrivKeyRange filtering, is non-empty
// and is not just the throwaway key generated into config.Default (all a plain
// full node has). It only counts comma-separated entries and parses the range;
// it never decodes keys, so no key material can reach a log or an error, and it
// does not consult the delegate set, so it cannot block startup. It does not say
// the key belongs to an elected delegate.
func hasConfiguredProducerKey(cfg config.Config) bool {
	if cfg.Consensus.Scheme != config.RollDPoSScheme || !cfg.System.Active ||
		cfg.Chain.ProducerPrivKey == "" || cfg.Chain.ProducerPrivKey == config.Default.Chain.ProducerPrivKey {
		return false
	}
	n := len(strings.Split(cfg.Chain.ProducerPrivKey, ","))
	start, end := 0, n
	if r := cfg.Chain.ProducerPrivKeyRange; r != "" {
		// same "[start:end]" format and slice semantics as blockchain.Config.ProducerPrivateKeys
		parts := strings.Split(strings.Trim(r, "[]"), ":")
		if len(parts) != 2 {
			return false
		}
		var err error
		if parts[0] != "" {
			if start, err = strconv.Atoi(parts[0]); err != nil {
				return false
			}
		}
		if parts[1] != "" {
			if end, err = strconv.Atoi(parts[1]); err != nil {
				return false
			}
		}
		if start < 0 || end > n || start > end {
			return false
		}
	}
	return end-start > 0
}

// LogHostReadiness logs the host's SHA-2 hardware acceleration status
// synchronously, like the other startup logs (so it shares their dependence on
// the log destination being writable). It is diagnostics only and must never
// affect startup: any panic is swallowed silently, because logging again, or
// logging the panic value, could fail the same way or expose unrelated data.
func LogHostReadiness(cfg config.Config) {
	logHostReadiness(log.L(), cfg)
}

func logHostReadiness(l *zap.Logger, cfg config.Config) {
	defer func() { _ = recover() }()
	sysinfo.LogStartup(l, sysinfo.Detect(), hasConfiguredProducerKey(cfg))
}
