// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/go-resty/resty/v2"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

// TestTraceBlockFees traces a transaction that reads BASEFEE and BLOBBASEFEE,
// in a block whose excess blob gas puts the blob base fee above its minimum.
// debug_traceTransaction and debug_traceBlockByNumber must return what block
// execution stored, which needs the block's base fee and excess blob gas in
// the trace's block context.
func TestTraceBlockFees(t *testing.T) {
	r := require.New(t)
	cfg, sender, senderSK, _ := traceBlockSetup(t)
	cfg.Genesis.InitBalanceMap[sender] = unit.ConvertIotxToRau(100000000).String()
	test := newE2ETest(t, cfg)
	defer test.teardown()
	var (
		ctx          = context.Background()
		chainID      = cfg.Chain.ID
		evmNetworkID = cfg.Chain.EVMNetworkID
		bc           = test.cs.Blockchain()
		ap           = test.cs.ActionPool()
		feeCap       = big.NewInt(unit.Qev * 10)
		blobFeeCap   = uint256.NewInt(1_000_000)
		ts           = time.Now()
		nonce        = uint64(0)
		blob         = kzg4844.Blob{1, 2, 3, 4}
		commit       = mustNoErr(kzg4844.BlobToCommitment(&blob))
		proof        = mustNoErr(kzg4844.ComputeBlobProof(&blob, commit))
		sidecar      = &types.BlobTxSidecar{}
		// BLOBBASEFEE PUSH1 0 SSTORE BASEFEE PUSH1 1 SSTORE
		// BLOBBASEFEE PUSH1 0 MSTORE BASEFEE PUSH1 32 MSTORE PUSH1 64 PUSH1 0 RETURN
		runtime = []byte{
			byte(vm.BLOBBASEFEE), byte(vm.PUSH1), 0, byte(vm.SSTORE),
			byte(vm.BASEFEE), byte(vm.PUSH1), 1, byte(vm.SSTORE),
			byte(vm.BLOBBASEFEE), byte(vm.PUSH1), 0, byte(vm.MSTORE),
			byte(vm.BASEFEE), byte(vm.PUSH1), 32, byte(vm.MSTORE),
			byte(vm.PUSH1), 64, byte(vm.PUSH1), 0, byte(vm.RETURN),
		}
	)
	// a full block of blobs: six blobs in one transaction
	for i := 0; i < 6; i++ {
		sidecar.Blobs = append(sidecar.Blobs, blob)
		sidecar.Commitments = append(sidecar.Commitments, commit)
		sidecar.Proofs = append(sidecar.Proofs, proof)
	}
	sign := func(txdata types.TxData) *action.SealedEnvelope {
		tx := types.MustSignNewTx(senderSK.EcdsaPrivateKey().(*ecdsa.PrivateKey), types.NewCancunSigner(big.NewInt(int64(evmNetworkID))), txdata)
		_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
		r.NoError(err)
		selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
			Core:         mustNoErr(action.EthRawToContainer(chainID, hex.EncodeToString(mustNoErr(tx.MarshalBinary())))),
			SenderPubKey: pubkey.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		})
		r.NoError(err)
		nonce++
		return selp
	}
	mint := func(selp *action.SealedEnvelope) *action.Receipt {
		ts = ts.Add(time.Second)
		_, receipts, _, err := runTxs(ctx, ap, bc, []*actionWithTime{{selp, ts}})
		r.NoError(err)
		r.NotNil(receipts[0])
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipts[0].Status)
		return receipts[0]
	}

	deploy := mint(sign(&types.DynamicFeeTx{
		ChainID: big.NewInt(int64(evmNetworkID)), Nonce: nonce, GasTipCap: big.NewInt(1), GasFeeCap: feeCap, Gas: 1_000_000,
		Data: append([]byte{byte(vm.PUSH1), byte(len(runtime)), byte(vm.DUP1), byte(vm.PUSH1), 0x0b, byte(vm.PUSH1), 0,
			byte(vm.CODECOPY), byte(vm.PUSH1), 0, byte(vm.RETURN)}, runtime...),
	}))
	contract := common.BytesToAddress(mustNoErr(address.FromString(deploy.ContractAddress)).Bytes())
	// each full block raises the excess blob gas by three blobs' worth; six of
	// them put the blob base fee above its minimum of 1
	self := common.BytesToAddress(mustNoErr(address.FromString(sender)).Bytes())
	for i := 0; i < 6; i++ {
		mint(sign(&types.BlobTx{
			ChainID: uint256.NewInt(uint64(evmNetworkID)), Nonce: nonce, GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.MustFromBig(feeCap), Gas: 100_000, To: self, Value: uint256.NewInt(1),
			BlobFeeCap: blobFeeCap, BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar,
		}))
	}
	call := sign(&types.DynamicFeeTx{
		ChainID: big.NewInt(int64(evmNetworkID)), Nonce: nonce, GasTipCap: big.NewInt(1), GasFeeCap: feeCap, Gas: 200_000, To: &contract,
	})
	callReceipt := mint(call)
	blk, err := bc.BlockHeaderByHeight(bc.TipHeight())
	r.NoError(err)
	blobFee := protocol.CalcBlobFee(blk.ExcessBlobGas())
	r.Equal(1, blobFee.Cmp(big.NewInt(1)), "excess blob gas %d", blk.ExcessBlobGas())
	r.NotNil(blk.BaseFee())
	want := append(common.BigToHash(blobFee).Bytes(), common.BigToHash(blk.BaseFee()).Bytes()...)

	// what block execution saw
	r.Equal(want, callReceipt.Output)

	callHash := mustNoErr(call.Hash())
	type callFrame struct {
		Output hexutil.Bytes `json:"output"`
		Error  string        `json:"error"`
	}
	var frame callFrame
	res, err := rpcCall(cfg.API.HTTPPort, "debug_traceTransaction", fmt.Sprintf(`["0x%x",{"tracer":"callTracer"}]`, callHash[:]))
	r.NoError(err)
	r.NoError(json.Unmarshal(res, &frame), string(res))
	r.Empty(frame.Error)
	r.Equal(want, []byte(frame.Output), "debug_traceTransaction")

	res, err = rpcTraceBlock(t, cfg.API.HTTPPort, bc.TipHeight(), "callTracer")
	r.NoError(err)
	var frames []struct {
		TxHash common.Hash `json:"txHash"`
		Result callFrame   `json:"result"`
	}
	r.NoError(json.Unmarshal(res, &frames), string(res))
	found := false
	for _, f := range frames {
		if f.TxHash == common.Hash(callHash) {
			found = true
			r.Empty(f.Result.Error)
			r.Equal(want, []byte(f.Result.Output), "debug_traceBlockByNumber")
		}
	}
	r.True(found, string(res))
}

func rpcCall(port int, method, params string) (json.RawMessage, error) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"params":%s,"id":1}`, method, params)
	var result struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	resp, err := resty.New().R().SetBody(body).Post(fmt.Sprintf("http://localhost:%d", port))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(resp.Body(), &result); err != nil {
		return nil, err
	}
	if result.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", result.Error.Code, result.Error.Message)
	}
	return result.Result, nil
}
