// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// This is a recovery tool that recovers a corrupted or missing state database.
// To use, run "make recover"
package main

import (
	"context"
	"flag"
	"fmt"
	glog "log"
	"os"
	"strings"

	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/server/itx"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

// recoveryHeight is the blockchain height being recovered to
var recoveryHeight int

/**
 * overwritePath is the path to the config file which overwrite default values
 * secretPath is the path to the  config file store secret values
 */
var (
	genesisPath    string
	_overwritePath string
	_secretPath    string
	_plugins       strs
)

type strs []string

func (ss *strs) String() string {
	return strings.Join(*ss, ",")
}

func (ss *strs) Set(str string) error {
	*ss = append(*ss, str)
	return nil
}

func init() {
	flag.StringVar(&genesisPath, "genesis-path", "", "Genesis path")
	flag.StringVar(&_overwritePath, "config-path", "", "Config path")
	flag.StringVar(&_secretPath, "secret-path", "", "Secret path")
	flag.Var(&_plugins, "plugin", "Plugin of the node")
	flag.IntVar(&recoveryHeight, "recovery-height", 0, "Recovery height")
	flag.Usage = func() {
		_, _ = fmt.Fprintf(os.Stderr,
			"usage: recover -config-path=[string]\n -recovery-height=[int]\n")
		flag.PrintDefaults()
		os.Exit(2)
	}
}

func main() {
	flag.Parse()
	genesisCfg, err := genesis.New(genesisPath)
	if err != nil {
		glog.Fatalln("Failed to new genesis config.", zap.Error(err))
	}

	cfg, err := config.New([]string{_overwritePath, _secretPath}, _plugins)
	if err != nil {
		glog.Fatalln("Failed to new config.", zap.Error(err))
	}

	cfg.Genesis = genesisCfg

	log.S().Infof("Config in use: %+v", redactConfig(cfg))

	// create server
	svr, err := itx.NewServer(cfg)
	if err != nil {
		log.L().Fatal("Failed to create server.", zap.Error(err))
	}

	// recover chain and state
	bc := svr.ChainService(cfg.Chain.ID).Blockchain()
	sf := svr.ChainService(cfg.Chain.ID).StateFactory()
	dao := svr.ChainService(cfg.Chain.ID).BlockDAO()
	if err := bc.Start(context.Background()); err == nil {
		log.L().Info("State DB status is normal.")
	}
	defer func() {
		if err := bc.Stop(context.Background()); err != nil {
			log.L().Fatal("Failed to stop blockchain")
		}
	}()
	if err := recoverChainAndState(dao, sf, cfg, uint64(recoveryHeight)); err != nil {
		log.L().Fatal("Failed to recover chain and state.", zap.Error(err))
	} else {
		log.S().Infof("Success to recover chain and state to target height %d", recoveryHeight)
	}
}

// recoverChainAndState recovers the chain to target height and refresh state db if necessary
func recoverChainAndState(dao blockdao.BlockDAO, sf factory.Factory, cfg config.Config, targetHeight uint64) error {
	// TODO: not all indexers could be reverted, e.g., state factory. Thus, dao.DeleteTipBlockToTarget will always
	// return error. Therefore, it is not hard to tell that this tool is not working. The right way is to revert indexer
	// one by one. Before we implement it in that way, comment out the following code.
	/*
		if err := dao.DeleteBlockToTarget(targetHeight); err != nil {
			return errors.Wrapf(err, "failed to recover blockchain to target height %d", targetHeight)
		}
		stateHeight, err := sf.Height()
		if err != nil {
			return err
		}
		if targetHeight < stateHeight {
			// delete existing state DB (build from scratch)
			if fileutil.FileExists(cfg.Chain.TrieDBPath) && os.Remove(cfg.Chain.TrieDBPath) != nil {
				return errors.New("failed to delete existing state DB")
			}
		}
	*/
	panic("not implemented")
}

func redactConfig(cfg config.Config) config.Config {
	if cfg.Chain.ProducerPrivKey != "" {
		cfg.Chain.ProducerPrivKey = "[REDACTED]"
	}
	if cfg.Chain.ProducerPrivKeyRange != "" {
		cfg.Chain.ProducerPrivKeyRange = "[REDACTED]"
	}
	if cfg.Network.MasterKey != "" {
		cfg.Network.MasterKey = "[REDACTED]"
	}
	return cfg
}
