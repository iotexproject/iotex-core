// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestEthereumAddressConversion(t *testing.T) {
	for _, recipient := range []string{
		address.StakingBucketPoolAddr, address.RewardingPoolAddr,
		address.StakingProtocolAddr, address.RewardingProtocol,
	} {
		for name, act := range map[string]actionPayload{
			"transfer":  NewTransfer(big.NewInt(1), recipient, nil),
			"execution": NewExecution(recipient, big.NewInt(1), nil),
		} {
			t.Run(name+"/"+recipient, func(t *testing.T) {
				elp := (&EnvelopeBuilder{}).SetGasLimit(100000).SetAction(act).Build()
				require.NotPanics(t, func() {
					to, err := act.(EthCompatibleAction).EthTo()
					tx, txErr := elp.ToEthTx()
					if address.IsAddrV1Special(recipient) {
						require.ErrorIs(t, err, ErrAddress)
						require.Nil(t, to)
						require.ErrorIs(t, txErr, ErrAddress)
						require.Nil(t, tx)
					} else {
						require.NoError(t, err)
						require.NoError(t, txErr)
						addr, err := address.FromString(recipient)
						require.NoError(t, err)
						require.Equal(t, common.BytesToAddress(addr.Bytes()), *to)
						require.Equal(t, to, tx.To())
					}
				})
			})
		}
	}
	// The empty execution recipient continues to represent contract creation.
	to, err := NewExecution(EmptyAddress, big.NewInt(0), nil).EthTo()
	require.NoError(t, err)
	require.Nil(t, to)
}

func TestSealedEnvelopeSpecialAddresses(t *testing.T) {
	for _, recipient := range []string{address.StakingBucketPoolAddr, address.RewardingPoolAddr} {
		special, err := address.FromString(recipient)
		require.NoError(t, err)
		normal := identityset.Address(0)
		actions := map[string]actionPayload{
			"transfer":                   NewTransfer(big.NewInt(1), recipient, nil),
			"execution":                  NewExecution(recipient, big.NewInt(1), nil),
			"transferStake":              &TransferStake{voterAddress: special},
			"candidateTransferOwnership": &CandidateTransferOwnership{newOwner: special},
		}
		for _, field := range []string{"operator", "reward", "owner"} {
			for _, variant := range []string{"legacy", "bls", "blsPop"} {
				cr := &CandidateRegister{operatorAddress: normal, rewardAddress: normal, ownerAddress: normal, amount: big.NewInt(1)}
				cu := &CandidateUpdate{operatorAddress: normal, rewardAddress: normal}
				if variant != "legacy" {
					cr.blsPubKey, cu.blsPubKey = []byte{1}, []byte{1}
					cr.value = big.NewInt(1)
				}
				if variant == "blsPop" {
					cr.blsPop, cu.blsPop = []byte{2}, []byte{2}
				}
				switch field {
				case "operator":
					cr.operatorAddress, cu.operatorAddress = special, special
				case "reward":
					cr.rewardAddress, cu.rewardAddress = special, special
				case "owner":
					cr.ownerAddress = special
				}
				actions["candidateRegister/"+field+"/"+variant] = cr
				if field != "owner" {
					actions["candidateUpdate/"+field+"/"+variant] = cu
				}
			}
		}
		for name, act := range actions {
			t.Run(name+"/"+recipient, func(t *testing.T) {
				elp := (&EnvelopeBuilder{}).SetGasLimit(100000).SetAction(act).Build()
				// Native actions retain their addresses and valid signatures through decoding.
				signed, err := Sign(elp, identityset.PrivateKey(0))
				require.NoError(t, err)
				for _, encoding := range []iotextypes.Encoding{
					iotextypes.Encoding_IOTEX_PROTOBUF,
					iotextypes.Encoding_ETHEREUM_EIP155,
					iotextypes.Encoding_ETHEREUM_UNPROTECTED,
				} {
					t.Run(encoding.String(), func(t *testing.T) {
						pb := signed.Proto()
						pb.Encoding = encoding
						if encoding != iotextypes.Encoding_IOTEX_PROTOBUF {
							pb.Signature = make([]byte, 65)
						}
						for _, decode := range []struct {
							name string
							fn   func(*iotextypes.Action) (*SealedEnvelope, error)
						}{
							{"loadProto", func(pb *iotextypes.Action) (*SealedEnvelope, error) {
								var sealed SealedEnvelope
								err := sealed.loadProto(pb, _evmNetworkID)
								return &sealed, err
							}},
							{"ActionToSealedEnvelope", (&Deserializer{}).SetEvmNetworkID(_evmNetworkID).ActionToSealedEnvelope},
						} {
							t.Run(decode.name, func(t *testing.T) {
								require.NotPanics(t, func() {
									decoded, err := decode.fn(pb)
									if encoding == iotextypes.Encoding_IOTEX_PROTOBUF {
										require.NoError(t, err)
										require.Equal(t, pb, decoded.Proto())
										require.NoError(t, decoded.VerifySignature())
									} else {
										require.ErrorIs(t, err, ErrAddress)
										require.Contains(t, err.Error(), "special address has no Ethereum representation")
									}
								})
							})
						}
					})
				}
			})
		}
	}
}
