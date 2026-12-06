// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package cmd

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-antenna-go/v2/account"
	"github.com/iotexproject/iotex-antenna-go/v2/iotex"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	yaml "gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	pqairunner "github.com/iotexproject/iotex-core/v2/tools/pqai-loadtest/runner"
)

// KeyPairs indicate the keypair of accounts getting transfers from Creator in genesis block
type KeyPairs struct {
	Pairs []KeyPair `yaml:"pkPairs"`
}

// KeyPair contains the public and private key of an address
type KeyPair struct {
	PK string `yaml:"pubKey"`
	SK string `yaml:"priKey"`
}

// AddressKey contains the encoded address and private key of an account
type AddressKey struct {
	EncodedAddr string
	PriKey      crypto.PrivateKey
}

type senderState struct {
	mu      sync.Mutex
	key     *AddressKey
	antAcct account.Account
	nonce   uint64
}

type receiptTask struct {
	hash   hash.Hash256
	sentAt time.Time
}

type injectorStats struct {
	TicksGenerated      atomic.Uint64
	TicksDropped        atomic.Uint64
	ActionsAttempted    atomic.Uint64
	ActionBuildErrors   atomic.Uint64
	SentSucceeded       atomic.Uint64
	SendFailed          atomic.Uint64
	NonceResyncs        atomic.Uint64
	ReceiptsChecked     atomic.Uint64
	ReceiptConfirmed    atomic.Uint64
	ReceiptFailedStatus atomic.Uint64
	ReceiptLookupFailed atomic.Uint64
}

type injectorOptions struct {
	actionType        string
	contract          string
	transferAmount    *big.Int
	transferGasLimit  uint64
	transferGasPrice  *big.Int
	executionAmount   *big.Int
	executionGasLimit uint64
	executionGasPrice *big.Int
	aps               int
	workers           uint64
	retryNum          uint64
	retryInterval     time.Duration
	resetInterval     time.Duration
	checkReceipt      bool
	rpcTimeout        time.Duration
	receiptTimeout    time.Duration
	receiptInitDelay  time.Duration
}

type injectProcessor struct {
	conn         *grpc.ClientConn
	api          iotexapi.APIServiceClient
	chainID      uint32
	opts         injectorOptions
	senders      []*senderState
	accounts     []*AddressKey
	contractAddr address.Address
	parsedABI    abi.ABI
	stats        injectorStats
	rr           atomic.Uint64
	receiptCh    chan receiptTask
}

func defaultOptionsFromInjectCfg() injectorOptions {
	return injectorOptions{
		actionType:        injectCfg.actionType,
		contract:          injectCfg.contract,
		transferAmount:    injectCfg.transferAmount,
		transferGasLimit:  injectCfg.transferGasLimit,
		transferGasPrice:  injectCfg.transferGasPrice,
		executionAmount:   injectCfg.executionAmount,
		executionGasLimit: injectCfg.executionGasLimit,
		executionGasPrice: injectCfg.executionGasPrice,
		aps:               injectCfg.aps,
		workers:           injectCfg.workers,
		retryNum:          injectCfg.retryNum,
		retryInterval:     injectCfg.retryInterval,
		resetInterval:     injectCfg.resetInterval,
		checkReceipt:      injectCfg.checkReceipt,
		rpcTimeout:        10 * time.Second,
		receiptTimeout:    35 * time.Second,
		receiptInitDelay:  0,
	}
}

func newInjectionProcessor(ctx context.Context) (*injectProcessor, error) {
	var conn *grpc.ClientConn
	var err error
	grpcctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	log.L().Info("Server Addr", zap.String("endpoint", injectCfg.serverAddr))
	if injectCfg.insecure {
		log.L().Info("insecure connection")
		conn, err = grpc.DialContext(grpcctx, injectCfg.serverAddr, grpc.WithBlock(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		log.L().Info("secure connection")
		conn, err = grpc.DialContext(grpcctx, injectCfg.serverAddr, grpc.WithBlock(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
	}
	if err != nil {
		return nil, err
	}
	api := iotexapi.NewAPIServiceClient(conn)
	metaCtx, metaCancel := context.WithTimeout(ctx, 10*time.Second)
	response, err := api.GetChainMeta(metaCtx, &iotexapi.GetChainMetaRequest{})
	metaCancel()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	opts := defaultOptionsFromInjectCfg()
	p, err := newProcessorWithClient(api, response.ChainMeta.ChainID, opts, injectCfg.randAccounts)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	p.conn = conn
	if injectCfg.loadTokenAmount.BitLen() != 0 {
		if err := p.loadAccounts(ctx, injectCfg.configPath); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if err := p.syncNonces(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("initial nonce sync: %w", err)
	}
	return p, nil
}

func newProcessorWithClient(api iotexapi.APIServiceClient, chainID uint32, opts injectorOptions, numRandAccounts int) (*injectProcessor, error) {
	if opts.rpcTimeout <= 0 {
		opts.rpcTimeout = 10 * time.Second
	}
	if opts.receiptTimeout <= 0 {
		opts.receiptTimeout = 35 * time.Second
	}
	if opts.retryInterval <= 0 {
		opts.retryInterval = time.Second
	}
	parsedABI, err := abi.JSON(strings.NewReader(_abiStr))
	if err != nil {
		return nil, errors.Wrap(err, "parse contract ABI")
	}
	var cAddr address.Address
	if opts.actionType == "execution" || opts.actionType == "mixed" {
		cAddr, err = address.FromString(opts.contract)
		if err != nil {
			return nil, errors.Wrapf(err, "invalid contract address %q", opts.contract)
		}
	}
	p := &injectProcessor{
		api:          api,
		chainID:      chainID,
		opts:         opts,
		contractAddr: cAddr,
		parsedABI:    parsedABI,
	}
	if err := p.randAccounts(numRandAccounts); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *injectProcessor) close() {
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
}

func (p *injectProcessor) randAccounts(num int) error {
	if num <= 0 {
		return fmt.Errorf("rand-accounts must be > 0, got %d", num)
	}
	addrKeys := make([]*AddressKey, 0, num)
	senders := make([]*senderState, 0, num)
	for i := 0; i < num; i++ {
		private, err := crypto.GenerateKey()
		if err != nil {
			return err
		}
		a, err := account.PrivateKeyToAccount(private)
		if err != nil {
			return err
		}
		ak := &AddressKey{PriKey: private, EncodedAddr: a.Address().String()}
		addrKeys = append(addrKeys, ak)
		senders = append(senders, &senderState{
			key:     ak,
			antAcct: a,
			nonce:   1,
		})
	}
	p.accounts = addrKeys
	p.senders = senders
	return nil
}

func (p *injectProcessor) loadAccounts(ctx context.Context, keypairsPath string) error {
	keyPairBytes, err := os.ReadFile(filepath.Clean(keypairsPath))
	if err != nil {
		return errors.Wrap(err, "failed to read key pairs file")
	}
	var keypairs KeyPairs
	if err := yaml.Unmarshal(keyPairBytes, &keypairs); err != nil {
		return errors.Wrap(err, "failed to unmarshal key pairs bytes")
	}
	if len(keypairs.Pairs) == 0 {
		return errors.New("no key pairs in config file")
	}

	// Construct iotex addresses from loaded key pairs
	addrKeys := make([]*AddressKey, 0, len(keypairs.Pairs))
	for _, pair := range keypairs.Pairs {
		pk, err := crypto.HexStringToPublicKey(pair.PK)
		if err != nil {
			return errors.Wrap(err, "failed to decode public key")
		}
		sk, err := crypto.HexStringToPrivateKey(pair.SK)
		if err != nil {
			return errors.Wrap(err, "failed to decode private key")
		}
		addr := pk.Address()
		log.L().Info("loaded account", zap.String("addr", addr.String()))
		if addr == nil {
			return errors.New("failed to get address")
		}
		addrKeys = append(addrKeys, &AddressKey{EncodedAddr: addr.String(), PriKey: sk})
	}

	return p.fundAccounts(ctx, addrKeys, injectCfg.loadTokenAmount, injectCfg.transferGasPrice, injectCfg.transferGasLimit)
}

func (p *injectProcessor) fundAccounts(ctx context.Context, addrKeys []*AddressKey, amount, gasPrice *big.Int, gasLimit uint64) error {
	if len(addrKeys) == 0 {
		return errors.New("no funding key pairs available")
	}
	if amount == nil || amount.Sign() <= 0 || len(p.accounts) == 0 {
		return nil
	}
	rpcTimeout := p.opts.rpcTimeout
	if rpcTimeout <= 0 {
		rpcTimeout = 10 * time.Second
	}
	receiptTimeout := p.opts.receiptTimeout
	if receiptTimeout <= 0 {
		receiptTimeout = 60 * time.Second
	}

	type pendingFunding struct {
		recipient string
		task      receiptTask
	}
	waitBatch := func(batch []pendingFunding) error {
		for _, pf := range batch {
			if _, _, err := pollReceiptSuccess(
				ctx,
				p.api,
				pf.task,
				rpcTimeout,
				receiptTimeout,
				p.opts.retryInterval,
				p.opts.retryNum,
				0,
			); err != nil {
				return errors.Wrapf(err, "confirm funding receipt for %s (tx=%s)", pf.recipient, hex.EncodeToString(pf.task.hash[:]))
			}
		}
		return nil
	}

	batch := make([]pendingFunding, 0, len(addrKeys))
	for i, r := range p.accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		sender := addrKeys[i%len(addrKeys)]
		operatorAccount, err := account.PrivateKeyToAccount(sender.PriKey)
		if err != nil {
			return err
		}
		recipient, err := address.FromString(r.EncodedAddr)
		if err != nil {
			return err
		}
		log.L().Info("funding generated account", zap.String("addr", recipient.String()))
		c := iotex.NewAuthedClient(p.api, p.chainID, operatorAccount)
		caller := c.Transfer(recipient, new(big.Int).Set(amount)).SetGasPrice(gasPrice).SetGasLimit(gasLimit)
		callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
		actionHash, callErr := caller.Call(callCtx)
		cancel()
		if callErr != nil {
			return errors.Wrapf(callErr, "submit funding transfer to %s", recipient.String())
		}
		batch = append(batch, pendingFunding{
			recipient: recipient.String(),
			task:      receiptTask{hash: actionHash, sentAt: time.Now()},
		})
		if len(batch) >= len(addrKeys) || i == len(p.accounts)-1 {
			if err := waitBatch(batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	return nil
}

func (p *injectProcessor) syncNoncesProcess(ctx context.Context) {
	if p.opts.resetInterval <= 0 {
		return
	}
	reset := time.NewTicker(p.opts.resetInterval)
	defer reset.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reset.C:
			if err := p.syncNonces(ctx); err != nil && ctx.Err() == nil {
				log.L().Warn("Periodic nonce sync encountered errors.", zap.Error(err))
			}
		}
	}
}

func (p *injectProcessor) syncNonces(ctx context.Context) error {
	var firstErr error
	for _, s := range p.senders {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.syncSenderNonce(ctx, s); err != nil && firstErr == nil {
			firstErr = err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return firstErr
}

func (p *injectProcessor) syncSenderNonce(ctx context.Context, s *senderState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.syncSenderNonceLocked(ctx, s)
}

func (p *injectProcessor) syncSenderNonceLocked(ctx context.Context, s *senderState) error {
	bo := backoff.WithContext(
		backoff.WithMaxRetries(backoff.NewConstantBackOff(min(p.opts.retryInterval, 500*time.Millisecond)), 3),
		ctx,
	)
	return backoff.Retry(func() error {
		callCtx, cancel := context.WithTimeout(ctx, p.opts.rpcTimeout)
		defer cancel()
		resp, err := p.api.GetAccount(callCtx, &iotexapi.GetAccountRequest{Address: s.key.EncodedAddr})
		if err != nil {
			return err
		}
		if resp == nil || resp.GetAccountMeta() == nil {
			return errors.New("empty GetAccount response")
		}
		s.nonce = resp.GetAccountMeta().GetPendingNonce()
		return nil
	}, bo)
}

func (p *injectProcessor) run(submitCtx, drainCtx context.Context, drainCancel context.CancelFunc) {
	workers := max(int(p.opts.workers), 1)
	aps := max(p.opts.aps, 1)

	ticks := make(chan uint64, max(workers*4, 64))
	var workerWG sync.WaitGroup
	var receiptWG sync.WaitGroup
	var syncWG sync.WaitGroup

	if p.opts.checkReceipt {
		receiptWorkers := min(max(workers, 4), 64)
		p.receiptCh = make(chan receiptTask, max(aps*30, 1024))
		for i := 0; i < receiptWorkers; i++ {
			receiptWG.Add(1)
			go func() {
				defer receiptWG.Done()
				for task := range p.receiptCh {
					_ = p.checkActionTask(drainCtx, p.api, task)
				}
			}()
		}
	}

	for i := 0; i < workers; i++ {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for range ticks {
				if submitCtx.Err() != nil {
					return
				}
				p.submitOne(submitCtx, drainCtx)
			}
		}()
	}

	if p.opts.resetInterval > 0 {
		syncWG.Add(1)
		go func() {
			defer syncWG.Done()
			p.syncNoncesProcess(submitCtx)
		}()
	}

	interval := time.Second / time.Duration(aps)
	if interval < 100*time.Microsecond {
		interval = 100 * time.Microsecond
	}
	began, count := time.Now(), uint64(0)
	var stopPacing bool
	for !stopPacing {
		next := began.Add(time.Duration(count) * interval)
		if delay := time.Until(next); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-submitCtx.Done():
				timer.Stop()
				stopPacing = true
			case <-timer.C:
			}
		} else if submitCtx.Err() != nil {
			stopPacing = true
		}
		if stopPacing {
			break
		}
		select {
		case <-submitCtx.Done():
			stopPacing = true
		case ticks <- count:
			count++
			p.stats.TicksGenerated.Add(1)
		default:
			count++
			p.stats.TicksDropped.Add(1)
		}
	}

	close(ticks)
	workerWG.Wait()
	syncWG.Wait()
	if p.receiptCh != nil {
		close(p.receiptCh)
		var drainTimer *time.Timer
		if p.opts.receiptTimeout > 0 && drainCancel != nil {
			drainTimer = time.AfterFunc(p.opts.receiptTimeout, drainCancel)
		}
		receiptWG.Wait()
		if drainTimer != nil {
			drainTimer.Stop()
		}
	}
}

func (p *injectProcessor) pickSender() *senderState {
	if len(p.senders) == 0 {
		return nil
	}
	idx := (p.rr.Add(1) - 1) % uint64(len(p.senders))
	return p.senders[idx]
}

func (p *injectProcessor) submitOne(submitCtx, rpcBaseCtx context.Context) {
	sender := p.pickSender()
	if sender == nil {
		p.stats.ActionBuildErrors.Add(1)
		return
	}
	if rpcBaseCtx == nil {
		rpcBaseCtx = context.Background()
	}

	sender.mu.Lock()
	if submitCtx.Err() != nil {
		sender.mu.Unlock()
		return
	}
	p.stats.ActionsAttempted.Add(1)
	nonce := sender.nonce
	caller, err := p.buildCaller(sender, nonce)
	if err != nil {
		sender.mu.Unlock()
		log.L().Error("Failed to create an action", zap.Error(err))
		p.stats.ActionBuildErrors.Add(1)
		return
	}

	var actionHash hash.Hash256
	bo := backoff.WithContext(
		backoff.WithMaxRetries(backoff.NewConstantBackOff(p.opts.retryInterval), p.opts.retryNum),
		submitCtx,
	)
	rerr := backoff.Retry(func() error {
		callCtx, cancel := context.WithTimeout(rpcBaseCtx, p.opts.rpcTimeout)
		defer cancel()
		var callErr error
		actionHash, callErr = caller.Call(callCtx)
		return callErr
	}, bo)
	if rerr != nil {
		p.stats.SendFailed.Add(1)
		log.L().Error("Failed to inject.", zap.String("sender", sender.key.EncodedAddr), zap.Uint64("nonce", nonce), zap.Error(rerr))
		if shouldResyncNonce(rerr) && submitCtx.Err() == nil {
			if serr := p.syncSenderNonceLocked(submitCtx, sender); serr == nil {
				p.stats.NonceResyncs.Add(1)
			}
		}
		sender.mu.Unlock()
		return
	}

	sender.nonce = nonce + 1
	sender.mu.Unlock()
	p.stats.SentSucceeded.Add(1)

	if p.opts.checkReceipt && p.receiptCh != nil {
		select {
		case p.receiptCh <- receiptTask{hash: actionHash, sentAt: time.Now()}:
		case <-rpcBaseCtx.Done():
			p.stats.ReceiptsChecked.Add(1)
			p.stats.ReceiptLookupFailed.Add(1)
		}
	}
}

func shouldResyncNonce(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	code := status.Code(err)
	if code == codes.DeadlineExceeded || code == codes.Unavailable {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "nonce")
}

func (p *injectProcessor) checkAction(ctx context.Context, cli iotexapi.APIServiceClient, actionHash hash.Hash256) error {
	return p.checkActionTask(ctx, cli, receiptTask{hash: actionHash, sentAt: time.Now()})
}

func pollReceiptSuccess(
	ctx context.Context,
	cli iotexapi.APIServiceClient,
	task receiptTask,
	rpcTimeout time.Duration,
	receiptTimeout time.Duration,
	retryInterval time.Duration,
	retryNum uint64,
	initDelay time.Duration,
) (lookupFailed bool, statusFailed bool, err error) {
	if initDelay > 0 {
		timer := time.NewTimer(initDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, false, ctx.Err()
		case <-timer.C:
		}
	}

	pollInterval := retryInterval
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}
	pollCtx := ctx
	var bo backoff.BackOff
	if receiptTimeout > 0 {
		sentAt := task.sentAt
		if sentAt.IsZero() {
			sentAt = time.Now()
		}
		deadline := sentAt.Add(receiptTimeout)
		minProbe := rpcTimeout
		if minProbe <= 0 || minProbe > 2*time.Second {
			minProbe = 2 * time.Second
		}
		if time.Until(deadline) < minProbe {
			deadline = time.Now().Add(minProbe)
		}
		var pollCancel context.CancelFunc
		pollCtx, pollCancel = context.WithDeadline(ctx, deadline)
		defer pollCancel()
		bo = backoff.WithContext(backoff.NewConstantBackOff(pollInterval), pollCtx)
	} else {
		bo = backoff.WithContext(
			backoff.WithMaxRetries(backoff.NewConstantBackOff(pollInterval), retryNum),
			pollCtx,
		)
	}

	callTimeout := rpcTimeout
	if callTimeout <= 0 {
		callTimeout = 10 * time.Second
	}

	hashHex := hex.EncodeToString(task.hash[:])
	var response *iotexapi.GetReceiptByActionResponse
	rerr := backoff.Retry(func() error {
		callCtx, cancel := context.WithTimeout(pollCtx, callTimeout)
		defer cancel()
		resp, err := cli.GetReceiptByAction(callCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: hashHex})
		if err != nil {
			if status.Code(err) == codes.InvalidArgument {
				return backoff.Permanent(err)
			}
			return err
		}
		if resp == nil || resp.GetReceiptInfo() == nil || resp.GetReceiptInfo().GetReceipt() == nil {
			return errors.New("empty receipt in GetReceiptByAction response")
		}
		response = resp
		return nil
	}, bo)
	if rerr != nil {
		log.L().Error("Failed to get receipt.", zap.String("actionHash", hashHex), zap.Error(rerr))
		return true, false, rerr
	}
	if response == nil || response.ReceiptInfo == nil || response.ReceiptInfo.Receipt == nil {
		err := errors.New("nil receipt in GetReceiptByAction response")
		log.L().Error("Missing receipt.", zap.String("actionHash", hashHex), zap.Error(err))
		return true, false, err
	}
	if response.ReceiptInfo.Receipt.Status != 1 {
		st := response.ReceiptInfo.Receipt.Status
		log.L().Error("Receipt has failed status.", zap.String("actionHash", hashHex), zap.Uint64("status", st))
		return false, true, fmt.Errorf("receipt %s has failed status %d", hashHex, st)
	}
	return false, false, nil
}

func (p *injectProcessor) checkActionTask(ctx context.Context, cli iotexapi.APIServiceClient, task receiptTask) error {
	p.stats.ReceiptsChecked.Add(1)
	lookupFailed, statusFailed, err := pollReceiptSuccess(
		ctx,
		cli,
		task,
		p.opts.rpcTimeout,
		p.opts.receiptTimeout,
		p.opts.retryInterval,
		p.opts.retryNum,
		p.opts.receiptInitDelay,
	)
	if err != nil {
		if lookupFailed {
			p.stats.ReceiptLookupFailed.Add(1)
		} else if statusFailed {
			p.stats.ReceiptFailedStatus.Add(1)
		}
		return err
	}
	p.stats.ReceiptConfirmed.Add(1)
	return nil
}

func (p *injectProcessor) buildCaller(sender *senderState, nonce uint64) (iotex.Caller, error) {
	switch p.opts.actionType {
	case "transfer":
		return p.transferCaller(sender, nonce)
	case "execution":
		return p.executionCaller(sender, nonce)
	case "mixed":
		if rand.Intn(2) == 0 {
			return p.transferCaller(sender, nonce)
		}
		return p.executionCaller(sender, nonce)
	default:
		return p.transferCaller(sender, nonce)
	}
}

func (p *injectProcessor) executionCaller(sender *senderState, nonce uint64) (iotex.Caller, error) {
	if p.contractAddr == nil {
		cAddr, err := address.FromString(p.opts.contract)
		if err != nil {
			return nil, err
		}
		p.contractAddr = cAddr
	}
	c := iotex.NewAuthedClient(p.api, p.chainID, sender.antAcct)
	contract := c.Contract(p.contractAddr, p.parsedABI)

	data := rand.Int63()
	var dataBuf = make([]byte, 8)
	binary.BigEndian.PutUint64(dataBuf, uint64(data))
	dataHash := sha256.Sum256(dataBuf)

	caller := contract.Execute("addHash", uint64(time.Now().Unix()), hex.EncodeToString(dataHash[:])).
		SetNonce(nonce).
		SetAmount(p.opts.executionAmount).
		SetGasPrice(p.opts.executionGasPrice).
		SetGasLimit(p.opts.executionGasLimit)

	return caller, nil
}

func (p *injectProcessor) transferCaller(sender *senderState, nonce uint64) (iotex.SendActionCaller, error) {
	c := iotex.NewAuthedClient(p.api, p.chainID, sender.antAcct)

	recipient, err := address.FromString(p.senders[rand.Intn(len(p.senders))].key.EncodedAddr)
	if err != nil {
		return nil, err
	}
	data := rand.Int63()
	var dataBuf = make([]byte, 8)
	binary.BigEndian.PutUint64(dataBuf, uint64(data))
	dataHash := sha256.Sum256(dataBuf)
	caller := c.Transfer(recipient, p.opts.transferAmount).
		SetPayload(dataHash[:]).
		SetNonce(nonce).
		SetGasPrice(p.opts.transferGasPrice).
		SetGasLimit(p.opts.transferGasLimit)
	return caller, nil
}

func (p *injectProcessor) summary() string {
	return fmt.Sprintf("ticks=%d dropped=%d sentOK=%d sendFail=%d receiptsChecked=%d confirmed=%d failedStatus=%d lookupFailed=%d",
		p.stats.TicksGenerated.Load(),
		p.stats.TicksDropped.Load(),
		p.stats.SentSucceeded.Load(),
		p.stats.SendFailed.Load(),
		p.stats.ReceiptsChecked.Load(),
		p.stats.ReceiptConfirmed.Load(),
		p.stats.ReceiptFailedStatus.Load(),
		p.stats.ReceiptLookupFailed.Load(),
	)
}

func (p *injectProcessor) resultError() error {
	lookupFailed := p.stats.ReceiptLookupFailed.Load()
	failedStatus := p.stats.ReceiptFailedStatus.Load()
	buildErrs := p.stats.ActionBuildErrors.Load()
	sendFailed := p.stats.SendFailed.Load()
	sentOK := p.stats.SentSucceeded.Load()
	if lookupFailed > 0 || failedStatus > 0 || buildErrs > 0 || (sendFailed > 0 && sentOK == 0) {
		return fmt.Errorf("injector detected failures: %s", p.summary())
	}
	return nil
}

// injectCmd represents the inject command
var injectCmd = &cobra.Command{
	Use:   "inject",
	Short: "inject actions [options : -m] (default:random)",
	Long:  `inject actions [options : -m] (default:random).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		pqaiGasPriceChanged = cmd.Flags().Changed("transfer-gas-price")
		out, err := inject(args)
		if out != "" {
			fmt.Println(out)
		}
		return err
	},
}

var pqaiGasPriceChanged bool

var rawInjectCfg = struct {
	configPath       string
	serverAddr       string
	transferGasLimit uint64
	transferGasPrice int64
	transferAmount   int64

	contract          string
	executionAmount   int64
	executionGasLimit uint64
	executionGasPrice int64

	actionType    string
	retryNum      uint64
	retryInterval time.Duration
	duration      time.Duration
	resetInterval time.Duration
	aps           int
	workers       uint64
	checkReceipt  bool
	insecure      bool

	randAccounts    int
	loadTokenAmount string

	endpoints     string
	inprocCluster int
	blockInterval time.Duration
	evmNetworkID  uint32
	jsonOutput    bool
}{}

var injectCfg = struct {
	configPath       string
	serverAddr       string
	transferGasLimit uint64
	transferGasPrice *big.Int
	transferAmount   *big.Int

	contract          string
	executionAmount   *big.Int
	executionGasLimit uint64
	executionGasPrice *big.Int

	actionType      string
	retryNum        uint64
	retryInterval   time.Duration
	duration        time.Duration
	resetInterval   time.Duration
	aps             int
	workers         uint64
	checkReceipt    bool
	insecure        bool
	randAccounts    int
	loadTokenAmount *big.Int
}{}

func inject(_ []string) (string, error) {
	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	switch strings.ToLower(strings.TrimSpace(rawInjectCfg.actionType)) {
	case pqairunner.ModeCandGuard, pqairunner.ModeBucketGuard, pqairunner.ModeBunkerNet,
		pqairunner.ModeKZGAdversarial, pqairunner.ModeTPSFlood, pqairunner.ModePQAIAll:
		var endpoints []string
		src := rawInjectCfg.endpoints
		if src == "" {
			src = rawInjectCfg.serverAddr
		}
		for _, ep := range strings.Split(src, ",") {
			ep = strings.TrimSpace(ep)
			if ep != "" {
				endpoints = append(endpoints, ep)
			}
		}
		loadAmt, ok := new(big.Int).SetString(rawInjectCfg.loadTokenAmount, 10)
		if !ok {
			return "", fmt.Errorf("failed to load token amount")
		}
		keyPath := rawInjectCfg.configPath
		if rawInjectCfg.inprocCluster > 0 {
			keyPath = ""
		}
		var pqaiGasPrice *big.Int
		if pqaiGasPriceChanged {
			pqaiGasPrice = big.NewInt(rawInjectCfg.transferGasPrice)
		}
		cfg := pqairunner.Config{
			Endpoints:       endpoints,
			InprocCluster:   rawInjectCfg.inprocCluster,
			BlockInterval:   rawInjectCfg.blockInterval,
			Mode:            rawInjectCfg.actionType,
			APS:             rawInjectCfg.aps,
			Workers:         int(rawInjectCfg.workers),
			Duration:        rawInjectCfg.duration,
			Accounts:        rawInjectCfg.randAccounts,
			Insecure:        rawInjectCfg.insecure,
			CheckReceipt:    rawInjectCfg.checkReceipt,
			KeyPairsPath:    keyPath,
			LoadTokenAmount: loadAmt,
			GasPrice:        pqaiGasPrice,
			EVMNetworkID:    rawInjectCfg.evmNetworkID,
			JSONOutput:      rawInjectCfg.jsonOutput,
		}
		report, err := pqairunner.Run(sigCtx, cfg)
		if err != nil {
			return "", fmt.Errorf("pqai workload error: %w", err)
		}
		out := pqairunner.FormatReport(report, cfg.JSONOutput)
		if report.HasFailures() {
			return out, fmt.Errorf("pqai loadtest detected failures: %s", report.FailureSummary())
		}
		return out, nil
	}

	transferAmount := big.NewInt(rawInjectCfg.transferAmount)
	transferGasPrice := big.NewInt(rawInjectCfg.transferGasPrice)
	executionGasPrice := big.NewInt(rawInjectCfg.executionGasPrice)
	executionAmount := big.NewInt(rawInjectCfg.executionAmount)
	loadTokenAmount, ok := new(big.Int).SetString(rawInjectCfg.loadTokenAmount, 10)
	if !ok {
		return "", fmt.Errorf("failed to load token amount")
	}

	injectCfg.configPath = rawInjectCfg.configPath
	injectCfg.serverAddr = rawInjectCfg.serverAddr
	injectCfg.transferGasLimit = rawInjectCfg.transferGasLimit
	injectCfg.transferGasPrice = transferGasPrice
	injectCfg.transferAmount = transferAmount

	injectCfg.contract = rawInjectCfg.contract
	injectCfg.executionAmount = executionAmount
	injectCfg.executionGasLimit = rawInjectCfg.executionGasLimit
	injectCfg.executionGasPrice = executionGasPrice

	injectCfg.actionType = rawInjectCfg.actionType
	injectCfg.retryNum = rawInjectCfg.retryNum
	injectCfg.retryInterval = rawInjectCfg.retryInterval
	injectCfg.duration = rawInjectCfg.duration
	injectCfg.resetInterval = rawInjectCfg.resetInterval
	injectCfg.aps = rawInjectCfg.aps
	injectCfg.workers = rawInjectCfg.workers
	injectCfg.checkReceipt = rawInjectCfg.checkReceipt
	injectCfg.insecure = rawInjectCfg.insecure
	injectCfg.randAccounts = rawInjectCfg.randAccounts
	injectCfg.loadTokenAmount = loadTokenAmount

	p, err := newInjectionProcessor(sigCtx)
	if err != nil {
		return "", fmt.Errorf("failed to create injector processor: %w", err)
	}
	defer p.close()

	submitCtx, cancel := context.WithTimeout(sigCtx, injectCfg.duration)
	defer cancel()
	drainCtx, drainCancel := context.WithCancel(sigCtx)
	defer drainCancel()

	p.run(submitCtx, drainCtx, drainCancel)
	return p.summary(), p.resultError()
}

func init() {
	flag := injectCmd.Flags()
	flag.StringVar(&rawInjectCfg.configPath, "injector-config-path", "./tools/actioninjector.v2/gentsfaddrs.yaml",
		"path of config file of genesis transfer addresses")
	flag.StringVar(&rawInjectCfg.serverAddr, "addr", "127.0.0.1:14014", "target ip:port for grpc connection")
	flag.Int64Var(&rawInjectCfg.transferAmount, "transfer-amount", 0, "execution amount")
	flag.Uint64Var(&rawInjectCfg.transferGasLimit, "transfer-gas-limit", 20000, "transfer gas limit")
	flag.Int64Var(&rawInjectCfg.transferGasPrice, "transfer-gas-price", 1000000000000, "transfer gas price")
	flag.StringVar(&rawInjectCfg.contract, "contract", "io1pmjhyksxmz2xpxn2qmz4gx9qq2kn2gdr8un4xq", "smart contract address")
	flag.Int64Var(&rawInjectCfg.executionAmount, "execution-amount", 0, "execution amount")
	flag.Uint64Var(&rawInjectCfg.executionGasLimit, "execution-gas-limit", 100000, "execution gas limit")
	flag.Int64Var(&rawInjectCfg.executionGasPrice, "execution-gas-price", 1000000000000, "execution gas price")
	flag.StringVar(&rawInjectCfg.actionType, "action-type", "transfer", "action type to inject (transfer|execution|mixed|candguard|bucketguard|bunkernet|kzg-adversarial|tps-flood|pqai-all)")
	flag.StringVar(&rawInjectCfg.endpoints, "endpoints", "", "comma-separated gRPC endpoints for PQAI modes")
	flag.IntVar(&rawInjectCfg.inprocCluster, "inproc-cluster", 0, "spin up N real in-process itx.Server nodes with strict PQ-TLS and PQAI forks")
	flag.DurationVar(&rawInjectCfg.blockInterval, "block-interval", 500*time.Millisecond, "block interval for --inproc-cluster")
	flag.Uint32Var(&rawInjectCfg.evmNetworkID, "evm-network-id", 0, "optional EVM network ID override")
	flag.BoolVar(&rawInjectCfg.jsonOutput, "json", false, "emit PQAI telemetry report as JSON")
	flag.Uint64Var(&rawInjectCfg.retryNum, "retry-num", 5, "maximum number of rpc retries")
	flag.DurationVar(&rawInjectCfg.retryInterval, "retry-interval", 1*time.Second, "sleep interval between two consecutive rpc retries")
	flag.DurationVar(&rawInjectCfg.duration, "duration", 60*time.Hour, "duration when the injection will run")
	flag.DurationVar(&rawInjectCfg.resetInterval, "reset-interval", 10*time.Second, "time interval to reset nonce counter")
	flag.IntVar(&rawInjectCfg.aps, "aps", 30, "actions to be injected per second")
	flag.IntVar(&rawInjectCfg.randAccounts, "rand-accounts", 20, "number of accounst to use")
	flag.Uint64Var(&rawInjectCfg.workers, "workers", 10, "number of workers")
	flag.BoolVar(&rawInjectCfg.insecure, "insecure", false, "insecure network")
	flag.BoolVar(&rawInjectCfg.checkReceipt, "check-recipt", false, "check recept")
	flag.StringVar(&rawInjectCfg.loadTokenAmount, "load-token-amount", "0", "init load how much token to inject accounts")
	rootCmd.AddCommand(injectCmd)
}
