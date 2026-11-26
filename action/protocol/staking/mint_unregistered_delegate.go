// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
)

// ErrMintUnregisteredDelegate is returned, only while a block producer builds
// a block, for a contract bucket event that would delegate a bucket to an
// address that is not a registered candidate.
var ErrMintUnregisteredDelegate = errors.New("contract bucket delegated to an unregistered candidate")

var _zeroAddressBytes = make([]byte, 20)

type mintUnregisteredDelegateCheckKey struct{}

// WithMintUnregisteredDelegateCheck marks ctx as running an action for a
// draft block the node is producing. With the mark, a contract bucket event
// that creates a bucket delegated to an unregistered, non-zero address, or
// moves a bucket to one, fails with ErrMintUnregisteredDelegate, so the mint
// leaves the action out of the block.
//
// A producer holds such an event back from the blocks it builds; validation
// is unchanged, so blocks from other producers are still accepted.
func WithMintUnregisteredDelegateCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, mintUnregisteredDelegateCheckKey{}, struct{}{})
}

// MintUnregisteredDelegateCheck reports whether ctx carries the mark of
// WithMintUnregisteredDelegateCheck.
func MintUnregisteredDelegateCheck(ctx context.Context) bool {
	_, ok := ctx.Value(mintUnregisteredDelegateCheckKey{}).(struct{})
	return ok
}

// checkMintDelegate returns ErrMintUnregisteredDelegate if putting bkt as
// bucket id of contractAddr creates a bucket delegated to an unregistered,
// non-zero address, or changes the bucket's delegate to one. A bucket that
// keeps its delegate is not checked, so buckets delegated before this check
// can still be unlocked, unstaked, withdrawn, transferred or merged.
func (handler *nftEventHandler) checkMintDelegate(contractAddr address.Address, id uint64, bkt *contractstaking.Bucket) error {
	// compare bytes: the string form of an address depends on the network
	// prefix (IOTEX_NETWORK_TYPE), address.ZeroAddress does not
	if bkt.Candidate == nil || bytes.Equal(bkt.Candidate.Bytes(), _zeroAddressBytes) {
		return nil
	}
	if handler.csm.GetByIdentifier(bkt.Candidate) != nil {
		return nil
	}
	prev, err := handler.cssm.Bucket(contractAddr, id)
	switch {
	case errors.Cause(err) == contractstaking.ErrBucketNotExist:
		// a new bucket
	case err != nil:
		return errors.Wrap(err, "failed to get bucket")
	case prev.Candidate != nil && bytes.Equal(prev.Candidate.Bytes(), bkt.Candidate.Bytes()):
		return nil
	}
	return errors.Wrapf(ErrMintUnregisteredDelegate, "bucket %d of contract %s, delegate %s", id, contractAddr.String(), bkt.Candidate.String())
}
