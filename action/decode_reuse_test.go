// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
)

func TestSealedEnvelopeConcurrentCaches(t *testing.T) {
	sealed, err := createSealedEnvelope(0)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, err := sealed.Hash()
				require.NoError(t, err)
				require.Equal(t, sealed.srcPubkey.Address(), sealed.SenderAddress())
			}
		}()
	}
	wg.Wait()
	sig := sealed.Signature()
	pb := sealed.Proto()
	pb.Signature[0] ^= 1
	require.Equal(t, sig, sealed.Signature())
}

func TestAccessListNilEntry(t *testing.T) {
	for _, tx := range []interface {
		TxType() uint32
		fromProto(*iotextypes.ActionCore) error
	}{&AccessListTx{}, &DynamicFeeTx{}, &SetCodeTx{}} {
		pb := &iotextypes.ActionCore{TxType: tx.TxType(), AccessList: []*iotextypes.AccessTuple{nil}}
		require.ErrorIs(t, tx.fromProto(pb), ErrInvalidProto)
	}
	var act AbstractAction
	require.ErrorIs(t, act.fromProto(&iotextypes.ActionCore{AccessList: []*iotextypes.AccessTuple{nil}}), ErrInvalidProto)
}

func TestSetCodeNilAuthorization(t *testing.T) {
	var tx SetCodeTx
	require.ErrorIs(t, tx.fromProto(&iotextypes.ActionCore{TxType: SetCodeTxType, SetCodeAuthList: []*iotextypes.SetCodeAuthorization{nil}}), ErrInvalidProto)
}

func TestCandidateRegisterLoadReuse(t *testing.T) {
	addr := identityset.Address(0).String()
	initial := &iotextypes.CandidateRegister{Candidate: &iotextypes.CandidateBasicInfo{Name: "first", OperatorAddress: addr, RewardAddress: addr, BlsPubKey: []byte{1}, BlsPop: []byte{2}}, OwnerAddress: addr, StakedAmount: "10", Payload: []byte{3}}
	var reused CandidateRegister
	require.NoError(t, reused.LoadProto(initial))
	next := &iotextypes.CandidateRegister{Candidate: &iotextypes.CandidateBasicInfo{Name: "second", OperatorAddress: addr, RewardAddress: addr}, StakedAmount: "20"}
	require.NoError(t, reused.LoadProto(next))
	var fresh CandidateRegister
	require.NoError(t, fresh.LoadProto(next))
	require.Equal(t, fresh, reused)
	next.OwnerAddress = "invalid"
	require.Error(t, reused.LoadProto(next))
	require.Equal(t, fresh, reused)
}

func TestCandidateUpdateLoadReuse(t *testing.T) {
	addr := identityset.Address(0).String()
	var reused CandidateUpdate
	require.NoError(t, reused.LoadProto(&iotextypes.CandidateBasicInfo{Name: "first", OperatorAddress: addr, RewardAddress: addr, BlsPubKey: []byte{1}, BlsPop: []byte{2}}))
	next := &iotextypes.CandidateBasicInfo{Name: "second"}
	require.NoError(t, reused.LoadProto(next))
	var fresh CandidateUpdate
	require.NoError(t, fresh.LoadProto(next))
	require.Equal(t, fresh, reused)
	next.OperatorAddress = "invalid"
	require.Error(t, reused.LoadProto(next))
	require.Equal(t, fresh, reused)
}
