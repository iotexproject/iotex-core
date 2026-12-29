// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"errors"
	"fmt"
)

// Errors returned by this package. Except for ErrMalformed, each maps to one
// IIP-65 receipt status (§9.5): the six guard statuses 216–221, and
// ErrSponsorMismatch to the existing ErrUnauthorizedOperator (203).
// ErrMalformed marks a stateless failure: the action is invalid and must not
// be included in a block. A counter overflow reports ErrGuardMismatch.
var (
	ErrMalformed         = errors.New("malformed bucket guard action")
	ErrBucketGuarded     = errors.New("bucket is guarded")
	ErrBucketNotGuarded  = errors.New("bucket is not guarded")
	ErrGuardMismatch     = errors.New("guard generation, nonce, anchor, deadline or expiry mismatch")
	ErrGuardSignature    = errors.New("invalid guard signature")
	ErrGuardScope        = errors.New("bucket or operation outside guard scope")
	ErrCandidateMismatch = errors.New("candidate does not match expected identifier")
	ErrSponsorMismatch   = errors.New("sender is not the sponsor of the guarded op")
)

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrMalformed}, args...)...)
}

func unexpected(op Op, field string, required bool) error {
	if required {
		return malformed("%s requires %s", op, field)
	}
	return malformed("%s must not set %s", op, field)
}
