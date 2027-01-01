// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"bytes"
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func buildBenchEIP155BlockProto(b *testing.B, numTxs int, dataBytes int) (*iotextypes.Block, *Block) {
	b.Helper()
	const evmID uint32 = 4689
	signer := types.NewEIP155Signer(big.NewInt(int64(evmID)))
	sk := identityset.PrivateKey(0)
	ecdsaSK, err := ethcrypto.ToECDSA(sk.Bytes())
	if err != nil {
		b.Fatal(err)
	}
	to := common.BytesToAddress(identityset.Address(1).Bytes())
	data := bytes.Repeat([]byte{0xab}, dataBytes)
	gasPrice := big.NewInt(1_000_000_000_000)
	gasLimit := uint64(100000 + dataBytes*120)

	acts := make([]*action.SealedEnvelope, numTxs)
	deser := (&action.Deserializer{}).SetEvmNetworkID(evmID)
	for i := 0; i < numTxs; i++ {
		tx := types.NewTransaction(uint64(i+1), to, big.NewInt(1), gasLimit, gasPrice, data)
		signed, err := types.SignTx(tx, signer, ecdsaSK)
		if err != nil {
			b.Fatal(err)
		}
		elp, err := (&action.EnvelopeBuilder{}).SetChainID(1).BuildTransfer(signed)
		if err != nil {
			b.Fatal(err)
		}
		_, sig, _, err := action.ExtractTypeSigPubkey(signed)
		if err != nil {
			b.Fatal(err)
		}
		pbAct := &iotextypes.Action{
			Core:         elp.Proto(),
			SenderPubKey: sk.PublicKey().Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_ETHEREUM_EIP155,
		}
		selp, err := deser.ActionToSealedEnvelope(pbAct)
		if err != nil {
			b.Fatal(err)
		}
		acts[i] = selp
	}
	ra := NewRunnableActionsBuilder().AddActions(acts...).Build()
	blk, err := NewBuilder(ra).
		SetHeight(100).
		SetTimestamp(time.Now()).
		SignAndBuild(sk)
	if err != nil {
		b.Fatal(err)
	}
	return blk.ConvertToBlockPb(), &blk
}

func BenchmarkBlockHotPath(b *testing.B) {
	const evmID uint32 = 4689
	for _, numTxs := range []int{100, 500, 1000} {
		pbBlk, blk := buildBenchEIP155BlockProto(b, numTxs, 256)
		rawBytes, err := proto.Marshal(pbBlk)
		if err != nil {
			b.Fatal(err)
		}
		bd := NewDeserializer(evmID)
		gv := protocol.NewGenericValidator(nil, func(ctx context.Context, sr protocol.StateReader, addr address.Address) (*state.Account, error) {
			acc, _ := state.NewAccount()
			return acc, nil
		})
		v := NewValidator(nil, gv)
		g := genesis.TestDefault()
		ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
			genesis.WithGenesisContext(context.Background(), g),
			protocol.BlockCtx{BlockHeight: 100},
		))
		b.Logf("numTxs=%d protoBytes=%d", numTxs, len(rawBytes))

		b.Run("Cold_FullDecode+TxRoot+ValidateActions_"+itoa(numTxs), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				action.ResetSigCaches()
				b.StartTimer()
				got, err := bd.FromBlockProto(pbBlk)
				if err != nil {
					b.Fatal(err)
				}
				if err := got.VerifyTxRoot(); err != nil {
					b.Fatal(err)
				}
				if err := v.Validate(ctx, got); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("Warm_FullDecode+TxRoot+ValidateActions_"+itoa(numTxs), func(b *testing.B) {
			// Prime recovery cache as gossip/actpool admission would.
			if _, err := bd.FromBlockProto(pbBlk); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := bd.FromBlockProto(pbBlk)
				if err != nil {
					b.Fatal(err)
				}
				if err := got.VerifyTxRoot(); err != nil {
					b.Fatal(err)
				}
				if err := v.Validate(ctx, got); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("ConvertToBlockPb+Marshal_"+itoa(numTxs), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pb := blk.ConvertToBlockPb()
				if _, err := proto.Marshal(pb); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func itoa(n int) string {
	switch n {
	case 100:
		return "100tx"
	case 500:
		return "500tx"
	case 1000:
		return "1000tx"
	default:
		return "ntx"
	}
}
