// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bot

import (
	"context"
	"encoding/hex"
	"math/big"
	"strings"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/tools/bot/config"
	"github.com/iotexproject/iotex-core/v2/tools/bot/pkg/util/grpcutil"
)

const (
	//000000000000000000000000da7e12ef57c236a06117c5e0d04a228e7181cf36
	paramsLen     = 64
	addressPrefix = "000000000000000000000000"
	transferSha3  = "a9059cbb"
)

// Xrc20 defines xrc20 struct
type Xrc20 struct {
	cfg    config.Config
	ctx    context.Context
	cancel context.CancelFunc
	name   string
}

// NewXrc20 make a new transfer
func NewXrc20(cfg config.Config, name string) (Service, error) {
	return newXrc20(cfg, name)
}

func newXrc20(cfg config.Config, name string) (Service, error) {
	svr := Xrc20{
		cfg:  cfg,
		name: name,
	}
	return &svr, nil
}

// Start starts the server
func (s *Xrc20) Start(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)
	return s.startTransfer()
}

// Stop stops the server
func (s *Xrc20) Stop() {
	s.cancel()
}

// Name returns name
func (s *Xrc20) Name() string {
	return s.name
}

func (s *Xrc20) startTransfer() error {
	sk, err := crypto.HexStringToPrivateKey(s.cfg.Xrc20.Signer)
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
func (s *Xrc20) checkAndAlert(hs string) {
	d := time.Duration(s.cfg.AlertThreshold) * time.Second
	t := time.NewTicker(d)
	defer t.Stop()

	select {
	case <-t.C:
		err := grpcutil.GetReceiptByActionHash(s.cfg.API.URL, s.cfg.API.Insecure, hs)
		if err != nil {
			log.L().Fatal("xrc20 transfer timeout:", zap.String("xrc20 transfer hash", hs), zap.Error(err))
			return
		}
		log.L().Info("xrc20 transfer success:", zap.String("xrc20 transfer hash", hs))
	case <-s.ctx.Done():
		return
	}
}
func (s *Xrc20) transfer(pri crypto.PrivateKey) (txhash string, err error) {
	addr := pri.PublicKey().Address()
	if addr == nil {
		err = errors.New("failed to get address")
		return
	}
	nonce, err := grpcutil.GetNonce(s.cfg.API.URL, s.cfg.API.Insecure, addr.String())
	if err != nil {
		return
	}
	chainID, err := grpcutil.GetChainID(s.cfg.API.URL, s.cfg.API.Insecure)
	if err != nil {
		return
	}
	gasprice := big.NewInt(0).SetUint64(s.cfg.GasPrice)
	amount, ok := new(big.Int).SetString(s.cfg.Xrc20.Amount, 10)
	if !ok || amount.Sign() < 0 || amount.BitLen() > 256 {
		err = errors.New("amount convert error")
		return
	}
	amountHex := amount.Text(16)
	amountParams := strings.Repeat("0", paramsLen-len(amountHex)) + amountHex

	data := transferSha3 + addressPrefix + hex.EncodeToString(addr.Bytes()) + amountParams
	dataBytes, err := hex.DecodeString(data)
	if err != nil {
		return
	}

	tx := action.NewExecution(s.cfg.Xrc20.Contract, big.NewInt(0), dataBytes)
	gas, err := grpcutil.FixGasLimit(s.cfg.API.URL, s.cfg.API.Insecure, addr.String(), tx)
	if err != nil {
		return
	}
	gas = capGasLimit(gas, s.cfg.GasLimit)
	elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).SetGasLimit(gas).
		SetGasPrice(gasprice).SetChainID(chainID).SetAction(tx).Build()
	selp, err := action.Sign(elp, pri)
	if err != nil {
		return
	}
	err = grpcutil.SendAction(s.cfg.API.URL, s.cfg.API.Insecure, selp.Proto())
	if err != nil {
		return
	}
	shash := hash.Hash256b(byteutil.Must(proto.Marshal(selp.Proto())))
	txhash = hex.EncodeToString(shash[:])
	log.L().Info("xrc20 transfer:", zap.String("xrc20 transfer hash", txhash), zap.Uint64("nonce", nonce), zap.String("from", addr.String()), zap.String("to", addr.String()))
	return
}

func capGasLimit(estimated, maxGasLimit uint64) uint64 {
	if maxGasLimit > 0 && estimated > maxGasLimit {
		return maxGasLimit
	}
	return estimated
}
