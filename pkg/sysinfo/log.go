// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package sysinfo

import "go.uber.org/zap"

// LogStartup writes one structured line about SHA-2 hardware acceleration.
//
// It logs at WARN only when this node has a configured producer key and the host is
// known to lack acceleration; an Unknown verdict is INFO only, never a warning.
// It carries no configuration, key, path or host-identifying data, and a nil
// logger is a no-op, so it can never affect startup.
func LogStartup(l *zap.Logger, h HostInfo, configuredProducerKey bool) {
	if l == nil {
		return
	}
	fields := []zap.Field{
		zap.String("os", h.OS),
		zap.String("arch", h.Arch),
		zap.Int("numCPU", h.NumCPU),
		zap.String("sha2Accel", string(h.SHA2Accel)),
		zap.String("shaNI", string(h.SHANI)),
		zap.String("avx2", string(h.AVX2)),
		zap.String("armSHA2", string(h.ARMSHA2)),
		zap.String("armSHA3", string(h.ARMSHA3)),
		zap.Bool("configuredProducerKey", configuredProducerKey),
	}
	if h.SHA2AccelNote != "" {
		fields = append(fields, zap.String("sha2AccelNote", h.SHA2AccelNote))
	}
	if h.SHA2AccelCause != CauseNone {
		fields = append(fields, zap.String("sha2AccelCause", string(h.SHA2AccelCause)))
	}
	if configuredProducerKey && h.SHA2Accel == No {
		if h.SHA2AccelCause == CauseSoftware {
			l.Warn("Go is running SHA-256 in software on this host although the CPU may support SHA-2 instructions; "+
				"post-quantum hash-based signing will be slow. Recommendation: "+SoftwareAdvice, fields...)
			return
		}
		l.Warn("Host CPU has no SHA-2 hardware acceleration; post-quantum hash-based signing will be slow. "+
			"Recommendation: "+Advice, fields...)
		return
	}
	l.Info("Host SHA-2 hardware acceleration", fields...)
}
