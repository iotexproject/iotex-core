// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import "context"

type blockBroadcastKey struct{}

// WithBlockBroadcast marks delivery from the validated gossip path. Network
// messages cannot set context values. Unmarked/direct calls default to unicast.
func WithBlockBroadcast(ctx context.Context) context.Context {
	return withBlockDelivery(ctx, true)
}

func withBlockDelivery(ctx context.Context, broadcast bool) context.Context {
	return context.WithValue(ctx, blockBroadcastKey{}, broadcast)
}

// IsBlockBroadcast reports whether the dispatcher delivered validated gossip.
func IsBlockBroadcast(ctx context.Context) bool {
	broadcast, _ := ctx.Value(blockBroadcastKey{}).(bool)
	return broadcast
}

func boundedBlockError(err error) string {
	s := err.Error()
	if len(s) > 256 {
		s = s[:253] + "..."
	}
	return s
}
