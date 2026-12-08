// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"

	"github.com/pkg/errors"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

// ServerV2 provides api for user to interact with blockchain data
type ServerV2 struct {
	core         CoreService
	grpcServer   *GRPCServer
	httpSvr      *HTTPServer
	websocketSvr *HTTPServer
	tracer       *tracesdk.TracerProvider
}

// NewServerV2 creates a new server with coreService and GRPC Server
func NewServerV2(
	cfg Config,
	chain blockchain.Blockchain,
	bs blocksync.BlockSync,
	sf factory.Factory,
	dao blockdao.BlockDAO,
	indexer blockindex.Indexer,
	bfIndexer blockindex.BloomFilterIndexer,
	actPool actpool.ActPool,
	registry *protocol.Registry,
	_ evm.GetBlockTime, // TODO: remove unused getBlockTime
	opts ...Option,
) (*ServerV2, error) {
	coreAPI, err := newCoreService(cfg, chain, bs, sf, dao, indexer, bfIndexer, actPool, registry, opts...)
	if err != nil {
		return nil, err
	}
	web3Handler := NewWeb3Handler(coreAPI, cfg.RedisCacheURL, cfg.BatchRequestLimit)

	tp, err := tracer.NewProvider(
		tracer.WithServiceName(cfg.Tracer.ServiceName),
		tracer.WithEndpoint(cfg.Tracer.EndPoint),
		tracer.WithInstanceID(cfg.Tracer.InstanceID),
		tracer.WithSamplingRatio(cfg.Tracer.SamplingRatio),
	)
	if err != nil {
		return nil, errors.Wrapf(err, "cannot config tracer provider")
	}

	httpHandler, websocketHandler := newServerV2BodyHandlers(coreAPI, web3Handler, cfg)
	wrappedWeb3Handler := otelhttp.NewHandler(httpHandler, "web3.jsonrpc")
	wrappedWebsocketHandler := otelhttp.NewHandler(websocketHandler, "web3.websocket")

	return &ServerV2{
		core:         coreAPI,
		grpcServer:   NewGRPCServer(coreAPI, newBlockDAOService(dao), cfg.GRPCPort, cfg.ConcurrentRequestLimit),
		httpSvr:      NewHTTPServer("", cfg.HTTPPort, wrappedWeb3Handler),
		websocketSvr: NewHTTPServer("", cfg.WebSocketPort, wrappedWebsocketHandler),
		tracer:       tp,
	}, nil
}

// Start starts the CoreService and the GRPC server
func (svr *ServerV2) Start(ctx context.Context) error {
	if err := svr.core.Start(ctx); err != nil {
		return err
	}
	if svr.grpcServer != nil {
		if err := svr.grpcServer.Start(ctx); err != nil {
			return err
		}
	}
	if svr.httpSvr != nil {
		if err := svr.httpSvr.Start(ctx); err != nil {
			return err
		}
	}
	if svr.websocketSvr != nil {
		if err := svr.websocketSvr.Start(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Stop stops the GRPC server and the CoreService
func (svr *ServerV2) Stop(ctx context.Context) error {
	if svr.tracer != nil {
		if err := svr.tracer.Shutdown(ctx); err != nil {
			return errors.Wrap(err, "failed to shutdown api tracer")
		}
	}
	if svr.websocketSvr != nil {
		if err := svr.websocketSvr.Stop(ctx); err != nil {
			return err
		}
	}
	if svr.httpSvr != nil {
		if err := svr.httpSvr.Stop(ctx); err != nil {
			return err
		}
	}
	if svr.grpcServer != nil {
		if err := svr.grpcServer.Stop(ctx); err != nil {
			return err
		}
	}
	if err := svr.core.Stop(ctx); err != nil {
		return err
	}
	return nil
}

// ReceiveBlock receives the new block
func (svr *ServerV2) ReceiveBlock(blk *block.Block) error {
	return svr.core.ReceiveBlock(blk)
}

// CoreService returns the coreservice of the api
func (svr *ServerV2) CoreService() CoreService {
	return svr.core
}

// newServerV2BodyHandlers shares the buffered request limit across transports.
func newServerV2BodyHandlers(core CoreService, web3 Web3Handler, cfg Config) (*hTTPHandler, *WebsocketHandler) {
	bodyBudget := semaphore.NewWeighted(maxBufferedRequestBytes)
	h := newHTTPHandler(web3, cfg.ConcurrentRequestLimit)
	limiter := rate.NewLimiter(rate.Limit(cfg.WebsocketRateLimit), 1)
	ws := NewWebsocketHandler(core, web3, limiter, cfg.ConcurrentRequestLimit)
	h.bodyBudget = bodyBudget
	ws.bodyBudget = bodyBudget
	// one response budget for both transports, like the request budget
	responseBudget := apitypes.NewPartitionedResponseBudget(maxBufferedResponseBytes, int64(apitypes.MaxResponseSize), 1<<20)
	h.responseBudget = responseBudget
	ws.responseBudget = responseBudget
	return h, ws
}
