// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMinterEffectiveTimeout(t *testing.T) {
	r := require.New(t)

	// Zero static timeout disables mint deadline even if timeoutFunc is set.
	m := NewMinter(nil, nil,
		WithTimeoutOption(0),
		WithTimeoutFuncOption(func(uint64) time.Duration { return 176 * time.Millisecond }),
	)
	r.Equal(time.Duration(0), m.effectiveTimeout(100))

	// Static timeout caps larger dynamic values (e.g. 5s Dardanelles AcceptBlockTTL).
	m = NewMinter(nil, nil,
		WithTimeoutOption(700*time.Millisecond),
		WithTimeoutFuncOption(func(h uint64) time.Duration {
			if h < 100 {
				return 1100 * time.Millisecond
			}
			if h < 200 {
				return 440 * time.Millisecond
			}
			return 176 * time.Millisecond
		}),
	)
	r.Equal(700*time.Millisecond, m.effectiveTimeout(50))
	r.Equal(440*time.Millisecond, m.effectiveTimeout(150))
	r.Equal(176*time.Millisecond, m.effectiveTimeout(250))

	// Non-positive dynamic return falls back to static timeout.
	m = NewMinter(nil, nil,
		WithTimeoutOption(700*time.Millisecond),
		WithTimeoutFuncOption(func(uint64) time.Duration { return 0 }),
	)
	r.Equal(700*time.Millisecond, m.effectiveTimeout(10))
}
