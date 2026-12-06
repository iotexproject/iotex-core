// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package cmd

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeInjectorAPI struct {
	iotexapi.APIServiceClient
	mu             sync.Mutex
	addrByPubKey   map[string]string
	noncesBySender map[string]uint64
	seenNonces     map[string][]uint64
	sendDelay      time.Duration
	receiptDelay   time.Duration
	sendErr        error
	curInFlight    atomic.Int64
	maxInFlight    atomic.Int64
	sendSeq        atomic.Uint64
	receiptCalls   atomic.Int64
	receiptUntilOK int64
	receiptMode    string // "ok", "err", "nil_info", "nil_receipt", "fail_status"
}

func (f *fakeInjectorAPI) GetAccount(_ context.Context, req *iotexapi.GetAccountRequest, _ ...grpc.CallOption) (*iotexapi.GetAccountResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pn := uint64(1)
	if f.noncesBySender != nil {
		if cur, ok := f.noncesBySender[req.GetAddress()]; ok {
			pn = cur
		}
	}
	return &iotexapi.GetAccountResponse{
		AccountMeta: &iotextypes.AccountMeta{PendingNonce: pn},
	}, nil
}

func (f *fakeInjectorAPI) SendAction(ctx context.Context, req *iotexapi.SendActionRequest, _ ...grpc.CallOption) (*iotexapi.SendActionResponse, error) {
	cur := f.curInFlight.Add(1)
	for {
		prev := f.maxInFlight.Load()
		if cur <= prev || f.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.curInFlight.Add(-1)

	if f.sendDelay > 0 {
		timer := time.NewTimer(f.sendDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if f.sendErr != nil {
		return nil, f.sendErr
	}

	pkHex := hex.EncodeToString(req.GetAction().GetSenderPubKey())
	nonce := req.GetAction().GetCore().GetNonce()

	f.mu.Lock()
	if f.seenNonces == nil {
		f.seenNonces = make(map[string][]uint64)
	}
	if f.noncesBySender == nil {
		f.noncesBySender = make(map[string]uint64)
	}
	acctKey := pkHex
	if addr, ok := f.addrByPubKey[pkHex]; ok {
		acctKey = addr
	}
	f.seenNonces[acctKey] = append(f.seenNonces[acctKey], nonce)
	// Simulate actpool tracking pending nonce = last accepted + 1.
	if nonce >= f.noncesBySender[acctKey] {
		f.noncesBySender[acctKey] = nonce + 1
	}
	f.mu.Unlock()

	id := f.sendSeq.Add(1)
	return &iotexapi.SendActionResponse{ActionHash: fmt.Sprintf("%064x", id)}, nil
}

func (f *fakeInjectorAPI) GetReceiptByAction(ctx context.Context, _ *iotexapi.GetReceiptByActionRequest, _ ...grpc.CallOption) (*iotexapi.GetReceiptByActionResponse, error) {
	callNum := f.receiptCalls.Add(1)
	if f.receiptDelay > 0 {
		timer := time.NewTimer(f.receiptDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if f.receiptUntilOK > 0 && callNum <= f.receiptUntilOK {
		return nil, status.Error(codes.NotFound, "receipt pending")
	}
	switch f.receiptMode {
	case "err":
		return nil, status.Error(codes.NotFound, "receipt not found")
	case "nil_info":
		return &iotexapi.GetReceiptByActionResponse{ReceiptInfo: nil}, nil
	case "nil_receipt":
		return &iotexapi.GetReceiptByActionResponse{ReceiptInfo: &iotexapi.ReceiptInfo{Receipt: nil}}, nil
	case "fail_status":
		return &iotexapi.GetReceiptByActionResponse{
			ReceiptInfo: &iotexapi.ReceiptInfo{
				Receipt: &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_Failure)},
			},
		}, nil
	default:
		return &iotexapi.GetReceiptByActionResponse{
			ReceiptInfo: &iotexapi.ReceiptInfo{
				Receipt: &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_Success)},
			},
		}, nil
	}
}

func TestPerSenderNonceSerializationAndConcurrentSync(t *testing.T) {
	r := require.New(t)
	fake := &fakeInjectorAPI{
		sendDelay:      2 * time.Millisecond,
		addrByPubKey:   make(map[string]string),
		noncesBySender: make(map[string]uint64),
	}
	opts := injectorOptions{
		actionType:        "transfer",
		transferAmount:    big.NewInt(1),
		transferGasLimit:  20000,
		transferGasPrice:  big.NewInt(1),
		executionAmount:   big.NewInt(0),
		executionGasLimit: 100000,
		executionGasPrice: big.NewInt(1),
		aps:               200,
		workers:           12,
		retryNum:          1,
		retryInterval:     5 * time.Millisecond,
		resetInterval:     10 * time.Millisecond,
		checkReceipt:      false,
		rpcTimeout:        time.Second,
	}
	// Use 2 senders across 12 workers + aggressive periodic syncNonces to stress lock ordering.
	p, err := newProcessorWithClient(fake, 1, opts, 2)
	r.NoError(err)
	for _, s := range p.senders {
		pkHex := hex.EncodeToString(s.key.PriKey.PublicKey().Bytes())
		fake.addrByPubKey[pkHex] = s.key.EncodedAddr
		fake.noncesBySender[s.key.EncodedAddr] = 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()

	p.run(ctx, drainCtx, drainCancel)
	r.Greater(p.stats.SentSucceeded.Load(), uint64(10))
	r.Zero(p.stats.SendFailed.Load())

	fake.mu.Lock()
	defer fake.mu.Unlock()
	r.NotEmpty(fake.seenNonces)
	for pk, nonces := range fake.seenNonces {
		for i, n := range nonces {
			r.Equal(uint64(i+1), n, "sender %s produced duplicate or out-of-order nonce at idx %d: %v", pk, i, nonces)
		}
	}
}

func TestBoundedWorkersAndCleanReceiptDrain(t *testing.T) {
	r := require.New(t)
	fake := &fakeInjectorAPI{
		sendDelay:    15 * time.Millisecond,
		receiptDelay: 30 * time.Millisecond,
	}
	const maxWorkers = uint64(3)
	opts := injectorOptions{
		actionType:        "transfer",
		transferAmount:    big.NewInt(1),
		transferGasLimit:  20000,
		transferGasPrice:  big.NewInt(1),
		executionAmount:   big.NewInt(0),
		executionGasLimit: 100000,
		executionGasPrice: big.NewInt(1),
		aps:               1000, // much faster than workers can drain -> must drop ticks, not spawn unbounded goroutines
		workers:           maxWorkers,
		retryNum:          1,
		retryInterval:     5 * time.Millisecond,
		resetInterval:     0,
		checkReceipt:      true,
		rpcTimeout:        time.Second,
		receiptTimeout:    5 * time.Second,
		receiptInitDelay:  20 * time.Millisecond,
	}
	p, err := newProcessorWithClient(fake, 1, opts, 3)
	r.NoError(err)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()

	p.run(ctx, drainCtx, drainCancel)

	r.LessOrEqual(fake.maxInFlight.Load(), int64(maxWorkers))
	r.Greater(p.stats.TicksDropped.Load(), uint64(0), "saturated ticks should be dropped rather than spawning unbounded goroutines")
	r.LessOrEqual(p.stats.TicksDropped.Load(), uint64(300), "dropped ticks must still respect pacing interval instead of busy-spinning")
	sent := p.stats.SentSucceeded.Load()
	r.Greater(sent, uint64(0))
	r.Equal(sent, p.stats.ReceiptsChecked.Load(), "all accepted transactions must finish draining before run returns")
	r.Equal(sent, p.stats.ReceiptConfirmed.Load())
	r.NoError(p.resultError())
}

func TestCheckActionMissingReceiptDoesNotPanicAndPropagatesFailure(t *testing.T) {
	cases := []struct {
		name           string
		mode           string
		wantLookupFail uint64
		wantStatusFail uint64
	}{
		{name: "rpc_error_exhausted", mode: "err", wantLookupFail: 1},
		{name: "nil_receipt_info", mode: "nil_info", wantLookupFail: 1},
		{name: "nil_receipt", mode: "nil_receipt", wantLookupFail: 1},
		{name: "failed_status", mode: "fail_status", wantStatusFail: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			fake := &fakeInjectorAPI{receiptMode: tc.mode}
			opts := injectorOptions{
				actionType:        "transfer",
				transferAmount:    big.NewInt(1),
				transferGasLimit:  20000,
				transferGasPrice:  big.NewInt(1),
				executionAmount:   big.NewInt(0),
				executionGasLimit: 100000,
				executionGasPrice: big.NewInt(1),
				aps:               10,
				workers:           1,
				retryNum:          1,
				retryInterval:     2 * time.Millisecond,
				rpcTimeout:        time.Second,
				receiptTimeout:    20 * time.Millisecond,
			}
			p, err := newProcessorWithClient(fake, 1, opts, 1)
			r.NoError(err)

			h := hash.BytesToHash256([]byte("test-action-hash"))
			r.NotPanics(func() {
				err = p.checkAction(context.Background(), fake, h)
			})
			r.Error(err)
			r.Equal(uint64(1), p.stats.ReceiptsChecked.Load())
			r.Equal(tc.wantLookupFail, p.stats.ReceiptLookupFailed.Load())
			r.Equal(tc.wantStatusFail, p.stats.ReceiptFailedStatus.Load())
			r.Equal(uint64(0), p.stats.ReceiptConfirmed.Load())
			r.Error(p.resultError())
		})
	}
}

func TestCheckActionPollsUntilReceiptTimeout(t *testing.T) {
	r := require.New(t)
	// Return NotFound for more attempts than retryNum (5 > retryNum+1=2) while settling within receiptTimeout.
	fake := &fakeInjectorAPI{
		receiptUntilOK: 5,
	}
	opts := injectorOptions{
		actionType:        "transfer",
		transferAmount:    big.NewInt(1),
		transferGasLimit:  20000,
		transferGasPrice:  big.NewInt(1),
		executionAmount:   big.NewInt(0),
		executionGasLimit: 100000,
		executionGasPrice: big.NewInt(1),
		aps:               10,
		workers:           1,
		retryNum:          1,
		retryInterval:     10 * time.Millisecond,
		rpcTimeout:        time.Second,
		receiptTimeout:    500 * time.Millisecond,
	}
	p, err := newProcessorWithClient(fake, 1, opts, 1)
	r.NoError(err)

	h := hash.BytesToHash256([]byte("slow-settling-tx"))
	err = p.checkActionTask(context.Background(), fake, receiptTask{hash: h, sentAt: time.Now()})
	r.NoError(err)
	r.Equal(uint64(1), p.stats.ReceiptConfirmed.Load())
	r.Equal(uint64(0), p.stats.ReceiptLookupFailed.Load())
	r.GreaterOrEqual(fake.receiptCalls.Load(), int64(6))
}

func TestFundAccountsConfirmsReceiptsAndFailsOnFundingError(t *testing.T) {
	mkOperator := func() *AddressKey {
		sk, err := crypto.GenerateKey()
		require.NoError(t, err)
		return &AddressKey{EncodedAddr: sk.PublicKey().Address().String(), PriKey: sk}
	}
	baseOpts := injectorOptions{
		actionType:        "transfer",
		transferAmount:    big.NewInt(1),
		transferGasLimit:  20000,
		transferGasPrice:  big.NewInt(1),
		executionAmount:   big.NewInt(0),
		executionGasLimit: 100000,
		executionGasPrice: big.NewInt(1),
		aps:               10,
		workers:           1,
		retryNum:          1,
		retryInterval:     5 * time.Millisecond,
		rpcTimeout:        time.Second,
		receiptTimeout:    150 * time.Millisecond,
	}

	// 1. Healthy funding confirms receipts for every generated sender (across multiple operator batches).
	t.Run("success_confirms_all_batches", func(t *testing.T) {
		r := require.New(t)
		fake := &fakeInjectorAPI{receiptUntilOK: 2}
		p, err := newProcessorWithClient(fake, 1, baseOpts, 4)
		r.NoError(err)
		ops := []*AddressKey{mkOperator(), mkOperator()}
		err = p.fundAccounts(context.Background(), ops, big.NewInt(1000), big.NewInt(1), 20000)
		r.NoError(err)
		r.Equal(uint64(4), fake.sendSeq.Load())
		r.GreaterOrEqual(fake.receiptCalls.Load(), int64(4))
	})

	// 2. Submission failure must return an explicit error instead of silently continuing.
	t.Run("send_failure_aborts", func(t *testing.T) {
		r := require.New(t)
		fake := &fakeInjectorAPI{sendErr: status.Error(codes.Unavailable, "operator send failed")}
		p, err := newProcessorWithClient(fake, 1, baseOpts, 2)
		r.NoError(err)
		err = p.fundAccounts(context.Background(), []*AddressKey{mkOperator()}, big.NewInt(1000), big.NewInt(1), 20000)
		r.Error(err)
		r.Contains(err.Error(), "submit funding transfer")
	})

	// 3. Reverted funding receipt must return an explicit error before injection starts.
	t.Run("failed_receipt_aborts", func(t *testing.T) {
		r := require.New(t)
		fake := &fakeInjectorAPI{receiptMode: "fail_status"}
		p, err := newProcessorWithClient(fake, 1, baseOpts, 2)
		r.NoError(err)
		err = p.fundAccounts(context.Background(), []*AddressKey{mkOperator()}, big.NewInt(1000), big.NewInt(1), 20000)
		r.Error(err)
		r.Contains(err.Error(), "confirm funding receipt")
	})

	// 4. Unconfirmed/timed-out funding receipt must return an error.
	t.Run("missing_receipt_timeout_aborts", func(t *testing.T) {
		r := require.New(t)
		opts := baseOpts
		opts.receiptTimeout = 40 * time.Millisecond
		fake := &fakeInjectorAPI{receiptMode: "err"}
		p, err := newProcessorWithClient(fake, 1, opts, 1)
		r.NoError(err)
		err = p.fundAccounts(context.Background(), []*AddressKey{mkOperator()}, big.NewInt(1000), big.NewInt(1), 20000)
		r.Error(err)
		r.Contains(err.Error(), "confirm funding receipt")
	})
}
