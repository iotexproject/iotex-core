// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"strings"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
)

// Admission rejects a gossiped body with an oversized decimal field before it
// is relayed or queued, and the rejection does not use up the header's single
// admission slot.
func TestValidateBlockBroadcastRejectsOversizedDecimals(t *testing.T) {
	r := require.New(t)
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	cs := &ChainService{chain: chain, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)

	withAmount := func(amount string) *iotextypes.Block {
		pb := blk.ConvertToBlockPb()
		pb.Body.Actions = []*iotextypes.Action{{
			Core: &iotextypes.ActionCore{
				Version: 1, Nonce: 1, GasLimit: 10000, GasPrice: "1", ChainID: 1,
				Action: &iotextypes.ActionCore_Transfer{Transfer: &iotextypes.Transfer{
					Amount: amount, Recipient: identityset.Address(1).String(),
				}},
			},
			SenderPubKey: identityset.PrivateKey(1).PublicKey().Bytes(),
			Signature:    make([]byte, 65),
		}}
		return pb
	}

	poisoned := withAmount(strings.Repeat("7", 1_000_000))
	start := time.Now()
	err = cs.ValidateBlockBroadcast(poisoned)
	r.ErrorIs(err, action.ErrDecimalTooLong)
	r.Less(time.Since(start), time.Second, "the check must not parse the number")

	// leading zeros are not significant digits and parse in linear time
	r.NoError(cs.ValidateBlockBroadcast(withAmount(strings.Repeat("0", 100_000) + "1")))
	r.ErrorIs(cs.ValidateBlockBroadcast(withAmount("1")), ErrBlockAlreadySeen,
		"the earlier accepted body took the header's slot; the rejected one did not")
}

func TestValidateBlockBroadcastInvalidDoesNotConsumeSlot(t *testing.T) {
	r := require.New(t)
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	cs := &ChainService{chain: chain, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)
	pb := blk.ConvertToBlockPb()
	pb.Body.Actions = []*iotextypes.Action{{Core: &iotextypes.ActionCore{
		Action: &iotextypes.ActionCore_Execution{Execution: &iotextypes.Execution{Amount: strings.Repeat("9", 300)}},
	}}}
	r.ErrorIs(cs.ValidateBlockBroadcast(pb), action.ErrDecimalTooLong)
	// the genuine body for the same header is still admitted
	r.NoError(cs.ValidateBlockBroadcast(blk.ConvertToBlockPb()))
}
