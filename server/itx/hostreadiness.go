// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/sysinfo"
)

// isConsensusParticipant reports whether this node was explicitly configured to
// produce blocks: it runs RollDPoS, is active, and has a producer key other than
// the throwaway one generated into config.Default.
func isConsensusParticipant(cfg config.Config) bool {
	return cfg.Consensus.Scheme == config.RollDPoSScheme &&
		cfg.System.Active &&
		cfg.Chain.ProducerPrivKey != "" &&
		cfg.Chain.ProducerPrivKey != config.Default.Chain.ProducerPrivKey
}

// LogHostReadiness logs the host's SHA-2 hardware acceleration status. It is
// diagnostics only and must never affect startup, so any panic is swallowed.
func LogHostReadiness(cfg config.Config) {
	defer func() {
		if r := recover(); r != nil {
			log.L().Warn("Host readiness check failed.", zap.Any("reason", r))
		}
	}()
	sysinfo.LogStartup(log.L(), sysinfo.Detect(), isConsensusParticipant(cfg))
}
