// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package v4

import (
	"encoding/hex"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/abiutil"
	stakingComm "github.com/iotexproject/iotex-core/v2/action/protocol/staking/ethabi/common"
)

// bucketGuard (0xaf7df262) and bucketGuardCoSigner (0xee2a6c59) are the focused
// API-layer eth_call views for the quantum-safe guard record and optional
// Scenario 2 expiring co-signer of a native bucket (IIP-65 §11).
const _bucketGuardInterfaceABI = `[
	{
		"inputs": [
			{"internalType": "uint64", "name": "index", "type": "uint64"}
		],
		"name": "bucketGuard",
		"outputs": [
			{"internalType": "bool", "name": "guarded", "type": "bool"},
			{"internalType": "uint32", "name": "algID", "type": "uint32"},
			{"internalType": "bytes", "name": "publicKey", "type": "bytes"},
			{"internalType": "uint64", "name": "generation", "type": "uint64"},
			{"internalType": "uint64", "name": "nonce", "type": "uint64"},
			{"internalType": "uint64", "name": "boundHeight", "type": "uint64"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"internalType": "uint64", "name": "index", "type": "uint64"}
		],
		"name": "bucketGuardCoSigner",
		"outputs": [
			{"internalType": "bool", "name": "active", "type": "bool"},
			{"internalType": "uint32", "name": "coSignerAlgID", "type": "uint32"},
			{"internalType": "bytes", "name": "coSignerPubKey", "type": "bytes"},
			{"internalType": "uint64", "name": "coSignerExpiryHeight", "type": "uint64"}
		],
		"stateMutability": "view",
		"type": "function"
	}
]`

var (
	_bucketGuardMethod         abi.Method
	_bucketGuardCoSignerMethod abi.Method
)

func init() {
	_bucketGuardMethod = abiutil.MustLoadMethod(_bucketGuardInterfaceABI, "bucketGuard")
	_bucketGuardCoSignerMethod = abiutil.MustLoadMethod(_bucketGuardInterfaceABI, "bucketGuardCoSigner")
}

type bucketGuardStateContext struct {
	*protocol.BaseStateContext
}

type bucketGuardCoSignerStateContext struct {
	*protocol.BaseStateContext
}

func buildBucketGuardBaseStateContext(data []byte, method *abi.Method) (*protocol.BaseStateContext, error) {
	paramsMap := map[string]interface{}{}
	if err := method.Inputs.UnpackIntoMap(paramsMap, data); err != nil {
		return nil, err
	}
	index, ok := paramsMap["index"].(uint64)
	if !ok {
		return nil, stakingComm.ErrDecodeFailure
	}
	methodBytes, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{
		Method: iotexapi.ReadStakingDataMethod_BUCKET_GUARD,
	})
	if err != nil {
		return nil, err
	}
	argumentsBytes, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
			BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: index},
		},
	})
	if err != nil {
		return nil, err
	}
	return &protocol.BaseStateContext{
		Parameter: &protocol.Parameters{
			MethodName: methodBytes,
			Arguments:  [][]byte{argumentsBytes},
		},
		Method: method,
	}, nil
}

func newBucketGuardStateContext(data []byte) (*bucketGuardStateContext, error) {
	base, err := buildBucketGuardBaseStateContext(data, &_bucketGuardMethod)
	if err != nil {
		return nil, err
	}
	return &bucketGuardStateContext{BaseStateContext: base}, nil
}

func newBucketGuardCoSignerStateContext(data []byte) (*bucketGuardCoSignerStateContext, error) {
	base, err := buildBucketGuardBaseStateContext(data, &_bucketGuardCoSignerMethod)
	if err != nil {
		return nil, err
	}
	return &bucketGuardCoSignerStateContext{BaseStateContext: base}, nil
}

// EncodeToEth packs the BucketGuard record; guarded is true iff publicKey is
// non-empty (IIP-65 §11).
func (r *bucketGuardStateContext) EncodeToEth(resp *iotexapi.ReadStateResponse) (string, error) {
	var g iotextypes.BucketGuard
	if err := proto.Unmarshal(resp.Data, &g); err != nil {
		return "", err
	}
	publicKey := g.GetPublicKey()
	if publicKey == nil {
		publicKey = []byte{}
	}
	data, err := r.Method.Outputs.Pack(len(publicKey) > 0, g.GetAlgID(), publicKey, g.GetGeneration(), g.GetNonce(), g.GetBoundHeight())
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}

// EncodeToEth packs the Scenario 2 co-signer view of BucketGuard; active is
// true iff publicKey and coSignerPubKey are non-empty and queryHeight <
// coSignerExpiryHeight (IIP-65 §11).
func (r *bucketGuardCoSignerStateContext) EncodeToEth(resp *iotexapi.ReadStateResponse) (string, error) {
	var g iotextypes.BucketGuard
	if err := proto.Unmarshal(resp.Data, &g); err != nil {
		return "", err
	}
	coPubKey := g.GetCoSignerPubKey()
	if coPubKey == nil {
		coPubKey = []byte{}
	}
	queryHeight := resp.GetBlockIdentifier().GetHeight()
	active := len(g.GetPublicKey()) > 0 && len(coPubKey) > 0 && queryHeight < g.GetCoSignerExpiryHeight()
	data, err := r.Method.Outputs.Pack(active, g.GetCoSignerAlgID(), coPubKey, g.GetCoSignerExpiryHeight())
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}
