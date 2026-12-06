// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/tools/pqai-loadtest/runner"
)

func main() {
	var (
		endpointsRaw    string
		inprocCluster   int
		blockInterval   time.Duration
		mode            string
		aps             int
		workers         int
		duration        time.Duration
		accounts        int
		insecure        bool
		faucetKeys      string
		loadTokenAmount string
		contractAddr    string
		gasPriceStr     string
		evmNetworkID    uint32
		keepDB          bool
		jsonOut         bool
		verbose         bool
	)

	cmd := &cobra.Command{
		Use:   "pqai-loadtest",
		Short: "Multi-endpoint gRPC PQAI stress & adversarial bug-hunting load runner",
		RunE: func(cmd *cobra.Command, args []string) error {
			var endpoints []string
			for _, ep := range strings.Split(endpointsRaw, ",") {
				ep = strings.TrimSpace(ep)
				if ep != "" {
					endpoints = append(endpoints, ep)
				}
			}
			loadAmt, ok := new(big.Int).SetString(loadTokenAmount, 10)
			if !ok {
				return fmt.Errorf("invalid --load-token-amount %q", loadTokenAmount)
			}
			gasPrice, ok := new(big.Int).SetString(gasPriceStr, 10)
			if !ok {
				return fmt.Errorf("invalid --gas-price %q", gasPriceStr)
			}

			cfg := runner.Config{
				Endpoints:       endpoints,
				InprocCluster:   inprocCluster,
				BlockInterval:   blockInterval,
				Mode:            mode,
				APS:             aps,
				Workers:         workers,
				Duration:        duration,
				Accounts:        accounts,
				Insecure:        insecure,
				CheckReceipt:    true,
				KeyPairsPath:    faucetKeys,
				LoadTokenAmount: loadAmt,
				ContractAddr:    contractAddr,
				GasPrice:        gasPrice,
				EVMNetworkID:    evmNetworkID,
				KeepClusterDB:   keepDB,
				JSONOutput:      jsonOut,
				Verbose:         verbose,
			}

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			report, err := runner.Run(ctx, cfg)
			if err != nil {
				return err
			}
			fmt.Print(runner.FormatReport(report, jsonOut))
			if report.HasFailures() {
				return fmt.Errorf("loadtest detected failures: %s", report.FailureSummary())
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&endpointsRaw, "endpoints", "127.0.0.1:14014", "comma-separated gRPC endpoints (host1:14014,host2:14014,...)")
	f.IntVar(&inprocCluster, "inproc-cluster", 0, "spin up N real in-process itx.Server nodes with strict PQ-TLS and PQAI forks")
	f.DurationVar(&blockInterval, "block-interval", 500*time.Millisecond, "block interval for --inproc-cluster")
	f.StringVar(&mode, "mode", runner.ModePQAIAll, "workload mode: candguard|bucketguard|bunkernet|kzg-adversarial|tps-flood|pqai-all")
	f.IntVar(&aps, "aps", 60, "target actions per second for tps-flood")
	f.IntVar(&workers, "workers", 8, "concurrent worker goroutines")
	f.DurationVar(&duration, "duration", 30*time.Second, "load test duration")
	f.IntVar(&accounts, "accounts", 35, "number of funded accounts")
	f.BoolVar(&insecure, "insecure", true, "use insecure gRPC transport")
	f.StringVar(&faucetKeys, "faucet-keys", "", "optional YAML pkPairs file for remote clusters")
	f.StringVar(&loadTokenAmount, "load-token-amount", "0", "amount in Rau to fund ephemeral accounts")
	f.StringVar(&contractAddr, "contract", "", "optional pre-deployed contract address for tps-flood")
	f.StringVar(&gasPriceStr, "gas-price", "10000000000000", "gas price in Rau")
	f.Uint32Var(&evmNetworkID, "evm-network-id", 0, "optional EVM network ID override")
	f.BoolVar(&keepDB, "keep-db", false, "preserve inproc-cluster DB directories after exit")
	f.BoolVar(&jsonOut, "json", false, "emit telemetry report as JSON")
	f.BoolVar(&verbose, "verbose", false, "enable verbose logging")

	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
