package e2etest

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestBlobTx(t *testing.T) {
	r := require.New(t)
	sender := identityset.Address(10).String()
	senderSK := identityset.PrivateKey(10)
	cfg := initCfg(r)
	cfg.API.GRPCPort = testutil.RandomPort()
	cfg.API.HTTPPort = testutil.RandomPort()
	cfg.API.WebSocketPort = 0
	cfg.Plugins[config.GatewayPlugin] = true
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Genesis.VanuatuBlockHeight = 5
	cfg.Chain.BlobStoreRetentionDays = 1
	cfg.Genesis.InitBalanceMap[sender] = unit.ConvertIotxToRau(10000).String()
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	test := newE2ETest(t, cfg)
	defer test.teardown()
	chainID := cfg.Chain.ID
	evmNetworkID := cfg.Chain.EVMNetworkID
	gasPrice := big.NewInt(unit.Qev)
	gasFeeCap := big.NewInt(unit.Qev * 2)
	gasTipCap := big.NewInt(1)
	blobFeeCap := uint256.NewInt(1)
	var (
		testBlob       = kzg4844.Blob{1, 2, 3, 4}
		testBlobCommit = mustNoErr(kzg4844.BlobToCommitment(&testBlob))
		testBlobProof  = mustNoErr(kzg4844.ComputeBlobProof(&testBlob, testBlobCommit))
	)
	sidecar := &types.BlobTxSidecar{
		Blobs:       []kzg4844.Blob{testBlob},
		Commitments: []kzg4844.Commitment{testBlobCommit},
		Proofs:      []kzg4844.Proof{testBlobProof},
	}
	newBlobTx := func(nonce uint64, sidecar *types.BlobTxSidecar, blobHashes []common.Hash) action.TxCommonInternal {
		return action.NewBlobTx(chainID, nonce, gasLimit, gasTipCap, gasFeeCap, nil, action.NewBlobTxData(blobFeeCap, blobHashes, sidecar))
	}
	newLegacyTx := func(nonce uint64) action.TxCommonInternal {
		return action.NewLegacyTx(chainID, nonce, gasLimit, gasPrice)
	}
	newBlobTxWeb3 := func(nonce uint64, addr string, value *big.Int, blobFee *uint256.Int, sidecar *types.BlobTxSidecar, blobHashes []common.Hash) (*action.SealedEnvelope, error) {
		to := mustNoErr(address.FromString(addr))
		txdata := types.BlobTx{
			ChainID:    uint256.NewInt(uint64(evmNetworkID)),
			Nonce:      nonce,
			GasTipCap:  uint256.MustFromBig(gasTipCap),
			GasFeeCap:  uint256.MustFromBig(gasFeeCap),
			Gas:        gasLimit,
			To:         common.BytesToAddress(to.Bytes()),
			Value:      uint256.MustFromBig(value),
			BlobFeeCap: blobFee,
			BlobHashes: blobHashes,
			Sidecar:    sidecar,
		}
		tx := types.MustSignNewTx(senderSK.EcdsaPrivateKey().(*ecdsa.PrivateKey), types.NewCancunSigner(txdata.ChainID.ToBig()), &txdata)
		_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
		if err != nil {
			return nil, err
		}
		req := &iotextypes.Action{
			Core:         mustNoErr(action.EthRawToContainer(chainID, hex.EncodeToString(mustNoErr(tx.MarshalBinary())))),
			SenderPubKey: pubkey.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		}
		return (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(req)
	}
	test.run([]*testcase{
		{
			name: "must have blobs",
			preActs: []*actionWithTime{
				{mustNoErr(action.Sign(action.NewEnvelope(newLegacyTx(test.nonceMgr.pop(sender)), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)), time.Now()},
				{mustNoErr(action.Sign(action.NewEnvelope(newLegacyTx(test.nonceMgr.pop(sender)), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)), time.Now()},
				{mustNoErr(action.Sign(action.NewEnvelope(newLegacyTx(test.nonceMgr.pop(sender)), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)), time.Now()},
				{mustNoErr(action.Sign(action.NewEnvelope(newLegacyTx(test.nonceMgr.pop(sender)), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)), time.Now()},
				{mustNoErr(action.Sign(action.NewEnvelope(newLegacyTx(test.nonceMgr.pop(sender)), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)), time.Now()},
			},
			act: &actionWithTime{
				mustNoErr(action.Sign(action.NewEnvelope(newBlobTx(test.nonceMgr[sender], nil, nil), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)),
				time.Now(),
			},
			expect: []actionExpect{&functionExpect{func(test *e2etest, act *action.SealedEnvelope, receipt *action.Receipt, err error) {
				r.ErrorContains(err, "blobless blob transaction")
			}}},
		},
		{
			name: "fail to verify blobs",
			act: &actionWithTime{
				mustNoErr(newBlobTxWeb3(test.nonceMgr[sender], sender, big.NewInt(1), blobFeeCap, sidecar, []common.Hash{{}})),
				time.Now(),
			},
			expect: []actionExpect{&functionExpect{func(test *e2etest, act *action.SealedEnvelope, receipt *action.Receipt, err error) {
				r.ErrorContains(err, "mismatches transaction")
			}}},
		},
		{
			name: "blobfee too low",
			act: &actionWithTime{
				mustNoErr(newBlobTxWeb3(test.nonceMgr[sender], sender, big.NewInt(1), uint256.NewInt(0), sidecar, sidecar.BlobHashes())),
				time.Now(),
			},
			expect: []actionExpect{&functionExpect{func(test *e2etest, act *action.SealedEnvelope, receipt *action.Receipt, err error) {
				r.ErrorIs(err, errReceiptNotFound)
			}}},
		},
		{
			name: "protobuf does not support blob",
			act: &actionWithTime{
				mustNoErr(action.Sign(action.NewEnvelope(newBlobTx(test.nonceMgr[sender], nil, []common.Hash{{}}), action.NewTransfer(big.NewInt(1), sender, nil)), senderSK)),
				time.Now(),
			},
			expect: []actionExpect{&functionExpect{func(test *e2etest, act *action.SealedEnvelope, receipt *action.Receipt, err error) {
				r.ErrorIs(err, action.ErrInvalidAct)
				r.ErrorContains(err, "protobuf encoding only supports legacy tx")
			}}},
		},
		{
			name: "accept after Vanuatu",
			act: &actionWithTime{
				mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())),
				time.Now(),
			},
			expect: []actionExpect{&functionExpect{func(test *e2etest, act *action.SealedEnvelope, receipt *action.Receipt, err error) {
				r.Nil(err)
				r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
				// prepare data
				resp := mustNoErr(test.api.GetRawBlocks(context.Background(), &iotexapi.GetRawBlocksRequest{StartHeight: receipt.BlockHeight, Count: 1}))
				r.Len(resp.Blocks, 1)
				blk := mustNoErr((&block.Deserializer{}).SetEvmNetworkID(test.cfg.Chain.EVMNetworkID).FromBlockProto(resp.Blocks[0].Block))
				baseFee := blk.BaseFee()
				transfer := blockTransfer(r, blk, act)
				// check transaction logs
				r.Equal([]*action.TransactionLog{
					{
						Type:      iotextypes.TransactionLogType_NATIVE_TRANSFER,
						Amount:    transfer.Amount(),
						Sender:    sender,
						Recipient: transfer.Recipient(),
					},
					{
						Type:      iotextypes.TransactionLogType_GAS_FEE,
						Amount:    new(big.Int).Mul(baseFee, big.NewInt(int64(receipt.GasConsumed))),
						Sender:    sender,
						Recipient: address.RewardingPoolAddr,
					},
					{
						Type:      iotextypes.TransactionLogType_PRIORITY_FEE,
						Amount:    new(big.Int).Mul(act.GasTipCap(), big.NewInt(int64(receipt.GasConsumed))),
						Sender:    sender,
						Recipient: address.RewardingPoolAddr,
					},
					{
						Type:      iotextypes.TransactionLogType_BLOB_FEE,
						Amount:    new(big.Int).Mul(act.BlobGasFeeCap(), big.NewInt(int64(receipt.BlobGasUsed))),
						Sender:    sender,
						Recipient: address.RewardingPoolAddr,
					},
				}, receipt.TransactionLogs())
				// retrieve the blobs via api
				blobs := mustNoErr(test.getBlobs(receipt.BlockHeight))
				r.Len(blobs, 1)
				r.Equal(act.BlobTxSidecar(), blobs[0].BlobSidecar)
			}}},
		},
		{
			name: "6 blobs per block at most",
			acts: []*actionWithTime{
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
				{mustNoErr(newBlobTxWeb3(test.nonceMgr.pop(sender), sender, big.NewInt(1), blobFeeCap, sidecar, sidecar.BlobHashes())), time.Now()},
			},
			blockExpect: func(test *e2etest, blk *block.Block, err error) {
				r.NoError(err)
				confirmedBlobTxCnt := 0
				for _, act := range blk.Actions {
					if act.TxType() == action.BlobTxType {
						confirmedBlobTxCnt++
					}
				}
				r.Equal(6, confirmedBlobTxCnt)
			},
		},
	})
}

func TestBlobTxAndKZGSunset(t *testing.T) {
	r := require.New(t)
	cfg := initCfg(r)
	cfg.API.GRPCPort = testutil.RandomPort()
	cfg.API.HTTPPort = testutil.RandomPort()
	cfg.API.WebSocketPort = 0
	cfg.Plugins[config.GatewayPlugin] = true
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Chain.BlobStoreRetentionDays = 1
	cfg.Genesis.VanuatuBlockHeight = 2
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.ToBeEnabledBlockHeight = 6
	test := newE2ETest(t, cfg)
	defer test.teardown()
	bc, ap := test.cs.Blockchain(), test.cs.ActionPool()
	ctx := context.Background()
	key := identityset.PrivateKey(10)
	sender := key.PublicKey().Address().String()
	nonce := uint64(0)
	timestamp := time.Unix(cfg.Genesis.Timestamp, 0)
	legacy := func(to string, data []byte) *action.SealedEnvelope {
		act, err := action.Sign((&action.EnvelopeBuilder{}).SetChainID(cfg.Chain.ID).SetNonce(nonce).
			SetGasLimit(1000000).SetGasPrice(big.NewInt(unit.Qev*2)).SetAction(action.NewExecution(to, new(big.Int), data)).Build(), key)
		r.NoError(err)
		nonce++
		return act
	}
	mine := func(acts ...*action.SealedEnvelope) (*block.Block, []*action.Receipt) {
		timestamp = timestamp.Add(10 * time.Second)
		txs := make([]*actionWithTime, len(acts))
		for i, act := range acts {
			txs[i] = &actionWithTime{act, timestamp}
		}
		_, receipts, blk, err := runTxs(ctx, ap, bc, txs)
		r.NoError(err)
		for _, receipt := range receipts {
			r.NotNil(receipt)
			r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
		}
		return blk, receipts
	}
	// The runtime calls KZG with calldata, then logs success, return-data size,
	// a transient-storage round trip, and BLOBBASEFEE as four ABI words.
	runtime := common.FromHex("365f5f3760006000365f600a61fffffa5f523d602052602a5f5d5f5c6040524a60605260805fa000")
	init := append([]byte{0x60, byte(len(runtime)), 0x60, 0x0c, 0x60, 0, 0x39, 0x60, byte(len(runtime)), 0x60, 0, 0xf3}, runtime...)
	_, receipts := mine(legacy("", init))
	contract := receipts[0].ContractAddress
	r.NotEmpty(contract)
	mine(legacy(sender, nil)) // height 2 activates Cancun
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	r.NoError(err)
	blobProof, err := kzg4844.ComputeBlobProof(blob, commitment)
	r.NoError(err)
	sidecar := &types.BlobTxSidecar{}
	for i := 0; i < 6; i++ {
		sidecar.Blobs = append(sidecar.Blobs, *blob)
		sidecar.Commitments = append(sidecar.Commitments, commitment)
		sidecar.Proofs = append(sidecar.Proofs, blobProof)
	}
	blobTx := func() *action.SealedEnvelope {
		tx := types.MustSignNewTx(key.EcdsaPrivateKey().(*ecdsa.PrivateKey), types.NewCancunSigner(new(big.Int).SetUint64(uint64(cfg.Chain.EVMNetworkID))), &types.BlobTx{
			ChainID: uint256.NewInt(uint64(cfg.Chain.EVMNetworkID)), Nonce: nonce, Gas: 100000,
			GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(uint64(unit.Qev * 2)), Value: uint256.NewInt(1),
			To: common.BytesToAddress(key.PublicKey().Address().Bytes()), BlobFeeCap: uint256.NewInt(10), BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar,
		})
		_, sig, pub, err := action.ExtractTypeSigPubkey(tx)
		r.NoError(err)
		raw, err := tx.MarshalBinary()
		r.NoError(err)
		core, err := action.EthRawToContainer(cfg.Chain.ID, hex.EncodeToString(raw))
		r.NoError(err)
		act, err := (&action.Deserializer{}).SetEvmNetworkID(cfg.Chain.EVMNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
			Core: core, SenderPubKey: pub.Bytes(), Signature: sig, Encoding: iotextypes.Encoding_TX_CONTAINER,
		})
		r.NoError(err)
		nonce++
		return act
	}
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	r.NoError(err)
	h := sidecar.BlobHashes()[0]
	input := append(append(append(append([]byte{}, h[:]...), point[:]...), claim[:]...), commitment[:]...)
	input = append(input, proof[:]...)
	mine(blobTx()) // height 3: six blobs
	mine(blobTx()) // height 4: six blobs and positive excess
	lastBlob := blobTx()
	before, receipts := mine(lastBlob, legacy(contract, input))
	r.Equal(uint64(5), before.Height())
	r.Positive(before.ExcessBlobGas())
	r.Equal(uint64(6*131072), before.BlobGasUsed())
	foundFee := false
	for _, log := range receipts[0].TransactionLogs() {
		if log.Type == iotextypes.TransactionLogType_BLOB_FEE {
			foundFee = true
		}
	}
	r.True(foundFee)
	checkCall := func(receipt *action.Receipt, success, outputSize int64) {
		r.Len(receipt.Logs(), 1)
		data := receipt.Logs()[0].Data
		r.Len(data, 128)
		r.Equal(success, new(big.Int).SetBytes(data[:32]).Int64())
		r.Equal(outputSize, new(big.Int).SetBytes(data[32:64]).Int64())
		r.Equal(int64(42), new(big.Int).SetBytes(data[64:96]).Int64())
		r.Equal(int64(1), new(big.Int).SetBytes(data[96:]).Int64())
	}
	checkCall(receipts[1], 1, 64)
	// Admission uses the next height, so the sunset is already active at tip 5.
	rejected := blobTx()
	r.ErrorIs(ap.Add(ctx, rejected), action.ErrInvalidAct)
	nonce-- // rejected action did not consume its nonce
	after, receipts := mine(legacy(contract, input))
	r.Equal(uint64(6), after.Height())
	r.Zero(after.ExcessBlobGas())
	r.Zero(after.BlobGasUsed())
	// 0x0a fails closed: the same valid proof is no longer accepted
	checkCall(receipts[0], 0, 0)
	// Historical data stays available after the fork.
	blobs, err := test.getBlobs(before.Height())
	r.NoError(err)
	r.Len(blobs, 1)
	r.Equal(sidecar, blobs[0].BlobSidecar)
	raw, err := test.api.GetRawBlocks(ctx, &iotexapi.GetRawBlocksRequest{StartHeight: 5, Count: 1, WithReceipts: true})
	r.NoError(err)
	r.Len(raw.Blocks, 1)
	r.NotEmpty(raw.Blocks[0].Receipts)
	historical, err := (&block.Deserializer{}).SetEvmNetworkID(cfg.Chain.EVMNetworkID).FromBlockProto(raw.Blocks[0].Block)
	r.NoError(err)
	r.Equal(before.HashBlock(), historical.HashBlock())
}

// blockTransfer returns the transfer that blk carries for act. A TX_CONTAINER
// envelope stays folded in the pool and in the caller's hands; the block
// carries it unfolded.
func blockTransfer(r *require.Assertions, blk *block.Block, act *action.SealedEnvelope) *action.Transfer {
	h, err := act.Hash()
	r.NoError(err)
	for _, a := range blk.Actions {
		ah, err := a.Hash()
		r.NoError(err)
		if ah == h {
			transfer, ok := a.Envelope.Action().(*action.Transfer)
			r.True(ok, "block carries %T for the action", a.Envelope.Action())
			return transfer
		}
	}
	r.Failf("action not in block", "%x", h)
	return nil
}
