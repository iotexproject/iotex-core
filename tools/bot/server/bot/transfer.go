// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bot

import (
	"context"
	"encoding/hex"
	"math/big"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-antenna-go/v2/account"
	"github.com/iotexproject/iotex-antenna-go/v2/iotex"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/tools/bot/config"
	"github.com/iotexproject/iotex-core/v2/tools/bot/pkg/util/grpcutil"
)

// Transfer defines transfer struct
type Transfer struct {
	cfg    config.Config
	ctx    context.Context
	cancel context.CancelFunc
	name   string
}

// NewTransfer make new transfer
func NewTransfer(cfg config.Config, name string) (Service, error) {
	return newTransfer(cfg, name)
}

func newTransfer(cfg config.Config, name string) (Service, error) {
	svr := Transfer{
		cfg:  cfg,
		name: name,
	}
	return &svr, nil
}

// Start starts the server
func (s *Transfer) Start(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)
	return s.startTransfer()
}

// Stop stops the server
func (s *Transfer) Stop() {
	s.cancel()
}

// Name returns name
func (s *Transfer) Name() string {
	return s.name
}

func (s *Transfer) startTransfer() error {
	sk, err := crypto.HexStringToPrivateKey(s.cfg.Transfer.Signer)
	if err != nil {
		return err
	}
	defer sk.Zero()
	hs, err := s.transfer(sk)
	if err != nil {
		return err
	}
	// check if timeout
	s.checkAndAlert(hs)
	return nil
}
func (s *Transfer) checkAndAlert(hs string) {
	d := time.Duration(s.cfg.AlertThreshold) * time.Second
	t := time.NewTicker(d)
	defer t.Stop()

	select {
	case <-t.C:
		err := grpcutil.GetReceiptByActionHash(s.cfg.API.URL, s.cfg.API.Insecure, hs)
		if err != nil {
			log.L().Fatal("transfer timeout:", zap.String("transfer hash", hs), zap.Error(err))
			return
		}
		log.L().Info("transfer success:", zap.String("transfer hash", hs))
	case <-s.ctx.Done():
		return
	}
}
func (s *Transfer) transfer(pri crypto.PrivateKey) (txhash string, err error) {
	addr := pri.PublicKey().Address()
	if addr == nil {
		err = errors.New("failed to get address")
		return
	}
	amount, ok := new(big.Int).SetString(s.cfg.Transfer.AmountInRau, 10)
	if !ok || amount.Sign() < 0 {
		err = errors.New("amount convert error")
		return
	}
	gasprice := big.NewInt(0).SetUint64(s.cfg.GasPrice)
	nonce, err := grpcutil.GetNonce(s.cfg.API.URL, s.cfg.API.Insecure, addr.String())
	if err != nil {
		return
	}
	conn, err := grpcutil.ConnectToEndpoint(s.cfg.API.URL, s.cfg.API.Insecure)
	if err != nil {
		return
	}
	defer conn.Close()
	acc, err := account.PrivateKeyToAccount(pri)
	if err != nil {
		return
	}
	api := iotexapi.NewAPIServiceClient(conn)
	response, err := api.GetChainMeta(context.Background(), &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return
	}
	cli := iotex.NewAuthedClient(api, response.ChainMeta.ChainID, acc)

	shash, err := cli.Transfer(addr, amount).SetNonce(nonce).SetGasLimit(s.cfg.GasLimit).SetGasPrice(gasprice).Call(context.Background())
	if err != nil {
		return
	}
	txhash = hex.EncodeToString(shash[:])
	log.L().Info("transfer:", zap.String("transfer hash", txhash), zap.Uint64("nonce", nonce), zap.String("from", addr.String()), zap.String("to", addr.String()))
	return
}
