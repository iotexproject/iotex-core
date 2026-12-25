// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/erigontech/erigon/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/recovery"
	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao/blockdaopb"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/recovery"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
)

type (
	// GRPCServer contains grpc server
	GRPCServer struct {
		port string
		svr  *grpc.Server
		sem  *semaphore.Weighted
	}

	// GRPCHandler contains the pointer to api coreservice
	gRPCHandler struct {
		coreService   CoreService
		activeStreams atomic.Int32
	}
)

// TODO: move this into config
var (
	kaep = keepalive.EnforcementPolicy{
		MinTime:             1 * time.Second, // If a client pings more than once every 1 seconds, terminate the connection
		PermitWithoutStream: true,            // Allow pings even when there are no active streams
	}
	kasp = keepalive.ServerParameters{
		Time:              60 * time.Second, // Ping the client if it is idle for 60 seconds to ensure the connection is still active
		Timeout:           10 * time.Second, // Wait 10 seconds for the ping ack before assuming the connection is dead
		MaxConnectionIdle: 5 * time.Minute,  // If a client is idle for 5 minutes, send a GOAWAY
	}
)

// RecoveryInterceptor handles panic to a custom error
func RecoveryInterceptor() grpc_recovery.Option {
	return grpc_recovery.WithRecoveryHandler(func(p interface{}) (err error) {
		recovery.LogCrash(p)
		return grpc.Errorf(codes.Unknown, "grpc triggered crash: %v", p)
	})
}

// NewGRPCServer creates a new grpc server
func NewGRPCServer(core CoreService, bds *blockDAOService, grpcPort int, limit int) *GRPCServer {
	if grpcPort == 0 {
		return nil
	}

	sem := semaphore.NewWeighted(int64(limit))
	gSvr := grpc.NewServer(
		grpc.MaxSendMsgSize(maxGRPCSendMsgBytes),
		grpc.MaxConcurrentStreams(100),
		grpc.StreamInterceptor(grpc_middleware.ChainStreamServer(
			grpc_prometheus.StreamServerInterceptor,
			otelgrpc.StreamServerInterceptor(),
			grpc_recovery.StreamServerInterceptor(RecoveryInterceptor()),
		)),
		grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(
			grpc_prometheus.UnaryServerInterceptor,
			otelgrpc.UnaryServerInterceptor(),
			grpc.UnaryServerInterceptor(func(
				ctx context.Context,
				req any,
				info *grpc.UnaryServerInfo,
				handler grpc.UnaryHandler,
			) (any, error) {
				acquireCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				if err := sem.Acquire(acquireCtx, 1); err != nil {
					return nil, status.Error(codes.ResourceExhausted, "server busy")
				}
				defer sem.Release(1)
				return handler(ctx, req)
			}),
			grpc_recovery.UnaryServerInterceptor(RecoveryInterceptor()),
		)),
		grpc.KeepaliveEnforcementPolicy(kaep),
		grpc.KeepaliveParams(kasp),
	)

	//serviceName: grpc.health.v1.Health
	grpc_health_v1.RegisterHealthServer(gSvr, health.NewServer())
	iotexapi.RegisterAPIServiceServer(gSvr, newGRPCHandler(core))
	if bds != nil {
		blockdaopb.RegisterBlockDAOServiceServer(gSvr, bds)
	}
	grpc_prometheus.EnableHandlingTimeHistogram()
	grpc_prometheus.Register(gSvr)
	reflection.Register(gSvr)
	return &GRPCServer{
		port: ":" + strconv.Itoa(grpcPort),
		svr:  gSvr,
		sem:  sem,
	}
}

// Start starts the GRPC server
func (svr *GRPCServer) Start(_ context.Context) error {
	lis, err := net.Listen("tcp", svr.port)
	if err != nil {
		log.L().Error("grpc server failed to listen.", zap.Error(err))
		return errors.Wrap(err, "grpc server failed to listen")
	}
	log.L().Info("grpc server is listening.", zap.String("addr", lis.Addr().String()))
	go func() {
		defer recovery.Recover()
		// Serve returns grpc.ErrServerStopped when Stop() has already been
		// called (e.g. a fast start/stop sequence); that is a clean shutdown,
		// not a fatal error — log.Fatal here would exit the whole process.
		if err := svr.svr.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.L().Fatal("grpc failed to serve.", zap.Error(err))
		}
	}()
	return nil
}

// Stop stops the GRPC server
func (svr *GRPCServer) Stop(_ context.Context) error {
	svr.svr.Stop()
	return nil
}

func newGRPCHandler(core CoreService) *gRPCHandler {
	return &gRPCHandler{
		coreService: core,
	}
}

// SuggestGasPrice suggests gas price
func (svr *gRPCHandler) SuggestGasPrice(ctx context.Context, in *iotexapi.SuggestGasPriceRequest) (*iotexapi.SuggestGasPriceResponse, error) {
	suggestPrice, err := svr.coreService.SuggestGasPrice()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &iotexapi.SuggestGasPriceResponse{GasPrice: suggestPrice}, nil
}

// GetAccount returns the metadata of an account
func (svr *gRPCHandler) GetAccount(ctx context.Context, in *iotexapi.GetAccountRequest) (*iotexapi.GetAccountResponse, error) {
	span := tracer.SpanFromContext(ctx)
	defer span.End()
	addr, err := address.FromString(in.Address)
	if err != nil {
		return nil, err
	}
	accountMeta, blockIdentifier, err := svr.coreService.Account(addr)
	if err != nil {
		return nil, err
	}
	span.AddEvent("response")
	span.SetAttributes(attribute.String("addr", in.Address))
	return &iotexapi.GetAccountResponse{
		AccountMeta:     accountMeta,
		BlockIdentifier: blockIdentifier,
	}, nil
}

// contextActionReader keeps context propagation optional for CoreService implementations.
type contextActionReader interface {
	actionsWithContext(context.Context, uint64, uint64) ([]*iotexapi.ActionInfo, error)
	actionsByAddressWithContext(context.Context, address.Address, uint64, uint64) ([]*iotexapi.ActionInfo, error)
	unconfirmedActionsByAddressWithContext(context.Context, string, uint64, uint64) ([]*iotexapi.ActionInfo, error)
}

func addActionResponseBytes(responseBytes *int, act *iotexapi.ActionInfo) error {
	// Include the repeated-message framing in GetActionsResponse.
	*responseBytes += proto.Size(&iotexapi.GetActionsResponse{ActionInfo: []*iotexapi.ActionInfo{act}})
	if *responseBytes > maxGRPCSendMsgBytes {
		return status.Error(codes.ResourceExhausted, "action response exceeds byte limit; narrow the action range")
	}
	return nil
}

// GetActions returns actions
func (svr *gRPCHandler) GetActions(ctx context.Context, in *iotexapi.GetActionsRequest) (*iotexapi.GetActionsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	reader, hasContext := svr.coreService.(contextActionReader)
	var (
		ret []*iotexapi.ActionInfo
		err error
	)
	switch {
	case in.GetByIndex() != nil:
		request := in.GetByIndex()
		if hasContext {
			ret, err = reader.actionsWithContext(ctx, request.Start, request.Count)
		} else {
			ret, err = svr.coreService.Actions(request.Start, request.Count)
		}
	case in.GetByHash() != nil:
		var act *iotexapi.ActionInfo
		request := in.GetByHash()
		act, err = svr.coreService.Action(request.ActionHash, request.CheckPending)
		ret = []*iotexapi.ActionInfo{act}
	case in.GetByAddr() != nil:
		request := in.GetByAddr()
		var addr address.Address
		addr, err = address.FromString(request.Address)
		if err != nil {
			return nil, err
		}
		if hasContext {
			ret, err = reader.actionsByAddressWithContext(ctx, addr, request.Start, request.Count)
		} else {
			ret, err = svr.coreService.ActionsByAddress(addr, request.Start, request.Count)
		}
	case in.GetUnconfirmedByAddr() != nil:
		request := in.GetUnconfirmedByAddr()
		if hasContext {
			ret, err = reader.unconfirmedActionsByAddressWithContext(ctx, request.Address, request.Start, request.Count)
		} else {
			ret, err = svr.coreService.UnconfirmedActionsByAddress(request.Address, request.Start, request.Count)
		}
	case in.GetByBlk() != nil:
		var (
			request = in.GetByBlk()
			blk     *apitypes.BlockWithReceipts
		)
		blk, err = svr.coreService.BlockByHash(request.BlkHash)
		if err != nil {
			break
		}
		ret, err = actionsInBlock(ctx, blk.Block, blk.Receipts, request.Start, request.Count)
	default:
		return nil, status.Error(codes.NotFound, "invalid GetActionsRequest type")
	}
	if err != nil {
		switch status.Code(err) {
		case codes.ResourceExhausted, codes.Canceled, codes.DeadlineExceeded:
			return nil, err
		}
		return nil, status.Error(codes.NotFound, err.Error())
	}
	response := &iotexapi.GetActionsResponse{Total: uint64(len(ret)), ActionInfo: ret}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if proto.Size(response) > maxGRPCSendMsgBytes {
		return nil, status.Error(codes.ResourceExhausted, "action response exceeds byte limit; narrow the action range")
	}
	return response, nil
}

func actionsInBlock(ctx context.Context, blk *block.Block, receipts []*action.Receipt, start, count uint64) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	var responseBytes int
	var res []*iotexapi.ActionInfo
	if len(blk.Actions) == 0 {
		return res, nil
	}
	if count == 0 {
		return nil, status.Error(codes.InvalidArgument, "count must be greater than zero")
	}
	if start >= uint64(len(blk.Actions)) {
		return nil, status.Error(codes.InvalidArgument, "start exceeds the limit")
	}

	h := blk.HashBlock()
	blkHash := hex.EncodeToString(h[:])
	blkHeight := blk.Height()

	count = min(count, uint64(len(blk.Actions))-start)
	lastAction := start + count
	for i := start; i < lastAction; i++ {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}

		if i >= uint64(len(receipts)) {
			// defensive guard: an action without a corresponding receipt is
			// skipped rather than indexing out of bounds. Aligned inputs
			// (len(receipts) == len(actions)) are unaffected.
			log.Logger("api").Debug("Skipping action due to missing receipt", zap.Uint64("index", i))
			continue
		}
		selp, receipt := blk.Actions[i], receipts[i]
		actHash, err := selp.Hash()
		if err != nil {
			log.Logger("api").Debug("Skipping action due to hash error", zap.Error(err))
			continue
		}
		gasPrice := selp.GasPrice()
		if selp.TxType() == action.FrameTxType && receipt.EffectiveGasPrice != nil {
			gasPrice = receipt.EffectiveGasPrice
		}
		gas := new(big.Int).Mul(gasPrice, big.NewInt(int64(receipt.GasConsumed)))
		act := &iotexapi.ActionInfo{
			Action:    selp.Proto(),
			ActHash:   hex.EncodeToString(actHash[:]),
			BlkHash:   blkHash,
			Timestamp: blk.Header.BlockHeaderCoreProto().Timestamp,
			BlkHeight: blkHeight,
			Sender:    senderAddressString(selp),
			GasFee:    gas.String(),
			Index:     uint32(i),
		}
		if err := addActionResponseBytes(&responseBytes, act); err != nil {
			return nil, err
		}
		res = append(res, act)
	}
	return res, nil
}

// GetBlockMetas returns block metadata
func (svr *gRPCHandler) GetBlockMetas(ctx context.Context, in *iotexapi.GetBlockMetasRequest) (*iotexapi.GetBlockMetasResponse, error) {
	var ret []*iotextypes.BlockMeta
	switch {
	case in.GetByIndex() != nil:
		request := in.GetByIndex()
		metas, err := svr.coreService.BlockMetasByIndex(request.Start, request.Count)
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		ret = metas
	case in.GetByHash() != nil:
		blk, err := svr.coreService.BlockByHash(in.GetByHash().BlkHash)
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		ret = []*iotextypes.BlockMeta{generateBlockMeta(blk)}
	default:
		return nil, status.Error(codes.NotFound, "invalid GetBlockMetasRequest type")
	}

	return &iotexapi.GetBlockMetasResponse{
		Total:    uint64(len(ret)),
		BlkMetas: ret,
	}, nil
}

// GetChainMeta returns blockchain metadata
func (svr *gRPCHandler) GetChainMeta(ctx context.Context, in *iotexapi.GetChainMetaRequest) (*iotexapi.GetChainMetaResponse, error) {
	chainMeta, syncStatus, err := svr.coreService.ChainMeta()
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetChainMetaResponse{ChainMeta: chainMeta, SyncStage: syncStatus}, nil
}

// GetServerMeta gets the server metadata
func (svr *gRPCHandler) GetServerMeta(ctx context.Context, in *iotexapi.GetServerMetaRequest) (*iotexapi.GetServerMetaResponse, error) {
	packageVersion, packageCommitID, gitStatus, goVersion, buildTime := svr.coreService.ServerMeta()
	return &iotexapi.GetServerMetaResponse{ServerMeta: &iotextypes.ServerMeta{
		PackageVersion:  packageVersion,
		PackageCommitID: packageCommitID,
		GitStatus:       gitStatus,
		GoVersion:       goVersion,
		BuildTime:       buildTime,
	}}, nil
}

// SendAction is the API to send an action to blockchain.
func (svr *gRPCHandler) SendAction(ctx context.Context, in *iotexapi.SendActionRequest) (*iotexapi.SendActionResponse, error) {
	span := tracer.SpanFromContext(ctx)
	// tags output
	span.SetAttributes(attribute.String("actType", fmt.Sprintf("%T", in.GetAction().GetCore())))
	defer span.End()
	actHash, err := svr.coreService.SendAction(ctx, in.GetAction())
	if err != nil {
		return nil, err
	}
	return &iotexapi.SendActionResponse{ActionHash: actHash}, nil
}

// GetReceiptByAction gets receipt with corresponding action hash
func (svr *gRPCHandler) GetReceiptByAction(ctx context.Context, in *iotexapi.GetReceiptByActionRequest) (*iotexapi.GetReceiptByActionResponse, error) {
	actHash, err := hash.HexStringToHash256(in.ActionHash)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	receipt, err := svr.coreService.ReceiptByActionHash(actHash)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	blkHash, err := svr.coreService.BlockHashByBlockHeight(receipt.BlockHeight)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}

	return &iotexapi.GetReceiptByActionResponse{
		ReceiptInfo: &iotexapi.ReceiptInfo{
			Receipt: receipt.ConvertToReceiptPb(),
			BlkHash: hex.EncodeToString(blkHash[:]),
		},
	}, nil
}

// validateDecimalLengths bounds the decimal string fields of an untrusted
// request before any of them is parsed. See action.ValidateProtoDecimalLengths.
func validateDecimalLengths(core *iotextypes.ActionCore) error {
	if err := action.ValidateProtoDecimalLengths(&iotextypes.Action{Core: core}); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// ReadContract reads the state in a contract address specified by the slot
func (svr *gRPCHandler) ReadContract(ctx context.Context, in *iotexapi.ReadContractRequest) (*iotexapi.ReadContractResponse, error) {
	from := in.CallerAddress
	if from == action.EmptyAddress {
		from = address.ZeroAddress
	}
	callerAddr, err := address.FromString(from)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := validateDecimalLengths(&iotextypes.ActionCore{
		Action: &iotextypes.ActionCore_Execution{Execution: in.GetExecution()},
	}); err != nil {
		return nil, err
	}
	sc := &action.Execution{}
	if err := sc.LoadProto(in.GetExecution()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	elp := (&action.EnvelopeBuilder{}).SetAction(sc).SetGasLimit(in.GetGasLimit()).Build()
	data, receipt, err := svr.coreService.ReadContract(ctx, callerAddr, elp)
	if err != nil {
		return nil, err
	}
	return &iotexapi.ReadContractResponse{
		Data:    data,
		Receipt: receipt,
	}, nil
}

// ReadState reads state on blockchain
func (svr *gRPCHandler) ReadState(ctx context.Context, in *iotexapi.ReadStateRequest) (*iotexapi.ReadStateResponse, error) {
	return svr.coreService.ReadState(string(in.ProtocolID), in.GetHeight(), in.MethodName, in.Arguments)
}

// EstimateGasForAction estimates gas for action
func (svr *gRPCHandler) EstimateGasForAction(ctx context.Context, in *iotexapi.EstimateGasForActionRequest) (*iotexapi.EstimateGasForActionResponse, error) {
	estimateGas, err := svr.coreService.EstimateGasForAction(ctx, in.Action)
	if err != nil {
		return nil, err
	}
	return &iotexapi.EstimateGasForActionResponse{Gas: estimateGas}, nil
}

// EstimateActionGasConsumption estimates gas consumption for action without signature
func (svr *gRPCHandler) EstimateActionGasConsumption(ctx context.Context, in *iotexapi.EstimateActionGasConsumptionRequest) (*iotexapi.EstimateActionGasConsumptionResponse, error) {
	// The request carries a bare action body rather than an iotextypes.Action;
	// only the bodies with a decimal amount need the bound.
	var core iotextypes.ActionCore
	switch {
	case in.GetExecution() != nil:
		core.Action = &iotextypes.ActionCore_Execution{Execution: in.GetExecution()}
	case in.GetTransfer() != nil:
		core.Action = &iotextypes.ActionCore_Transfer{Transfer: in.GetTransfer()}
	case in.GetStakeCreate() != nil:
		core.Action = &iotextypes.ActionCore_StakeCreate{StakeCreate: in.GetStakeCreate()}
	case in.GetStakeAddDeposit() != nil:
		core.Action = &iotextypes.ActionCore_StakeAddDeposit{StakeAddDeposit: in.GetStakeAddDeposit()}
	case in.GetCandidateRegister() != nil:
		core.Action = &iotextypes.ActionCore_CandidateRegister{CandidateRegister: in.GetCandidateRegister()}
	}
	if err := validateDecimalLengths(&core); err != nil {
		return nil, err
	}
	if in.GetExecution() != nil {
		callerAddr, err := address.FromString(in.GetCallerAddress())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		sc := &action.Execution{}
		if err := sc.LoadProto(in.GetExecution()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		elp := (&action.EnvelopeBuilder{}).SetAction(sc).Build()
		ret, _, err := svr.coreService.EstimateExecutionGasConsumption(ctx, elp, callerAddr)
		if err != nil {
			return nil, err
		}
		return &iotexapi.EstimateActionGasConsumptionResponse{Gas: ret}, nil
	}
	if in.GetStakeMigrate() != nil {
		callerAddr, err := address.FromString(in.GetCallerAddress())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		ms := &action.MigrateStake{}
		if err := ms.LoadProto(in.GetStakeMigrate()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		ret, _, err := svr.coreService.EstimateMigrateStakeGasConsumption(ctx, ms, callerAddr)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return &iotexapi.EstimateActionGasConsumptionResponse{Gas: ret}, nil
	}
	var act action.Action
	switch {
	case in.GetTransfer() != nil:
		tmpAct := &action.Transfer{}
		if err := tmpAct.LoadProto(in.GetTransfer()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeCreate() != nil:
		tmpAct := &action.CreateStake{}
		if err := tmpAct.LoadProto(in.GetStakeCreate()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeUnstake() != nil:
		tmpAct := &action.Unstake{}
		if err := tmpAct.LoadProto(in.GetStakeUnstake()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeWithdraw() != nil:
		tmpAct := &action.WithdrawStake{}
		if err := tmpAct.LoadProto(in.GetStakeWithdraw()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeAddDeposit() != nil:
		tmpAct := &action.DepositToStake{}
		if err := tmpAct.LoadProto(in.GetStakeAddDeposit()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeRestake() != nil:
		tmpAct := &action.Restake{}
		if err := tmpAct.LoadProto(in.GetStakeRestake()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeChangeCandidate() != nil:
		tmpAct := &action.ChangeCandidate{}
		if err := tmpAct.LoadProto(in.GetStakeChangeCandidate()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetStakeTransferOwnership() != nil:
		tmpAct := &action.TransferStake{}
		if err := tmpAct.LoadProto(in.GetStakeTransferOwnership()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetCandidateRegister() != nil:
		tmpAct := &action.CandidateRegister{}
		if err := tmpAct.LoadProto(in.GetCandidateRegister()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	case in.GetCandidateUpdate() != nil:
		tmpAct := &action.CandidateUpdate{}
		if err := tmpAct.LoadProto(in.GetCandidateUpdate()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		act = tmpAct
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid argument")
	}
	estimatedGas, err := svr.coreService.EstimateGasForNonExecution(act)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &iotexapi.EstimateActionGasConsumptionResponse{Gas: estimatedGas}, nil
}

// GetEpochMeta gets epoch metadata
func (svr *gRPCHandler) GetEpochMeta(ctx context.Context, in *iotexapi.GetEpochMetaRequest) (*iotexapi.GetEpochMetaResponse, error) {
	epochData, numBlks, blockProducersInfo, err := svr.coreService.EpochMeta(in.EpochNumber)
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetEpochMetaResponse{
		EpochData:          epochData,
		TotalBlocks:        numBlks,
		BlockProducersInfo: blockProducersInfo,
	}, nil
}

// GetRawBlocks gets raw block data
func (svr *gRPCHandler) GetRawBlocks(ctx context.Context, in *iotexapi.GetRawBlocksRequest) (*iotexapi.GetRawBlocksResponse, error) {
	ret, err := svr.coreService.RawBlocks(in.StartHeight, in.Count, in.WithReceipts, in.WithTransactionLogs)
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetRawBlocksResponse{Blocks: ret}, nil
}

// GetLogs get logs filtered by contract address and topics
func (svr *gRPCHandler) GetLogs(ctx context.Context, in *iotexapi.GetLogsRequest) (*iotexapi.GetLogsResponse, error) {
	if err := validateLogsFilter(in.GetFilter()); err != nil {
		return nil, err
	}
	var (
		ret = make([]*iotextypes.Log, 0)
	)
	switch {
	case in.GetByBlock() != nil:
		blkHash := hash.BytesToHash256(in.GetByBlock().BlockHash)
		logs, err := svr.coreService.LogsInBlockByHash(logfilter.NewLogFilter(in.GetFilter()), blkHash)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		for i := range logs {
			ret = append(ret, toLogPb(logs[i], blkHash))
		}
	case in.GetByRange() != nil:
		req := in.GetByRange()
		logs, hashes, err := logsInRangeWithContext(ctx, svr.coreService, logfilter.NewLogFilter(in.GetFilter()), req.GetFromBlock(), req.GetToBlock(), req.GetPaginationSize())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		for i := range logs {
			ret = append(ret, toLogPb(logs[i], hashes[i]))
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid GetLogsRequest type")
	}
	return &iotexapi.GetLogsResponse{Logs: ret}, nil
}

func toLogPb(lg *action.Log, blkHash hash.Hash256) *iotextypes.Log {
	logPb := lg.ConvertToLogPb()
	logPb.BlkHash = blkHash[:]
	return logPb
}

// maxActiveStreams is shared by block and log RPCs across every connection.
// A slot remains occupied until the writer exits, including after RPC teardown.
const maxActiveStreams = 256

func (svr *gRPCHandler) acquireStream() bool {
	for {
		n := svr.activeStreams.Load()
		if n >= maxActiveStreams {
			return false
		}
		if svr.activeStreams.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (svr *gRPCHandler) releaseStream(sender *streamSender) {
	sender.fail(nil)
	go func() {
		<-sender.done
		svr.activeStreams.Add(-1)
	}()
}

// StreamBlocks streams blocks
func (svr *gRPCHandler) StreamBlocks(_ *iotexapi.StreamBlocksRequest, stream iotexapi.APIService_StreamBlocksServer) error {
	if !svr.acquireStream() {
		return status.Error(codes.ResourceExhausted, "too many active block/log streams")
	}
	// buffered and never closed: the subscription reports its outcome with a
	// non-blocking send, which must not race a close() from this goroutine
	errChan := make(chan error, 1)
	chainListener := svr.coreService.ChainListener()
	responder := NewGRPCBlockListener(
		func(resp interface{}) (int, error) {
			return 0, stream.Send(resp.(*iotexapi.StreamBlocksResponse))
		},
		errChan,
	)
	defer svr.releaseStream(responder.(*gRPCBlockListener).sender)
	id, err := chainListener.AddResponder(responder)
	if err != nil {
		// registration failed: the responder's sender goroutine is already
		// running, so tear it down here or it (and its channels) leak
		responder.Exit()
		return status.Error(codes.Internal, err.Error())
	}
	defer chainListener.RemoveResponder(id)
	// wake on either a stream error/exit or client cancellation; without the
	// context case, a subscription that never produces output (e.g. a filter
	// that never matches) stays registered forever after the client goes away
	select {
	case err = <-errChan:
		if err != nil {
			if errors.Is(err, errSlowStreamConsumer) {
				return status.Error(codes.ResourceExhausted, err.Error())
			}
			return status.Error(codes.Aborted, err.Error())
		}
		return nil
	case <-stream.Context().Done():
		return status.FromContextError(stream.Context().Err()).Err()
	}
}

// StreamLogs streams logs that match the filter condition
func (svr *gRPCHandler) StreamLogs(in *iotexapi.StreamLogsRequest, stream iotexapi.APIService_StreamLogsServer) error {
	if err := validateLogsFilter(in.GetFilter()); err != nil {
		return err
	}
	if !svr.acquireStream() {
		return status.Error(codes.ResourceExhausted, "too many active block/log streams")
	}
	// buffered and never closed: the subscription reports its outcome with a
	// non-blocking send, which must not race a close() from this goroutine
	errChan := make(chan error, 1)
	chainListener := svr.coreService.ChainListener()
	responder := NewGRPCLogListener(
		logfilter.NewLogFilter(in.GetFilter()),
		func(in interface{}) (int, error) {
			return 0, stream.Send(in.(*iotexapi.StreamLogsResponse))
		},
		errChan,
	)
	defer svr.releaseStream(responder.(*gRPCLogListener).sender)
	id, err := chainListener.AddResponder(responder)
	if err != nil {
		// registration failed: tear down the already-running sender goroutine
		responder.Exit()
		return status.Error(codes.Internal, err.Error())
	}
	defer chainListener.RemoveResponder(id)
	// a log filter that never matches produces no output, so also wake on
	// client cancellation instead of staying registered forever
	select {
	case err = <-errChan:
		if err != nil {
			if errors.Is(err, errSlowStreamConsumer) {
				return status.Error(codes.ResourceExhausted, err.Error())
			}
			return status.Error(codes.Aborted, err.Error())
		}
		return nil
	case <-stream.Context().Done():
		return status.FromContextError(stream.Context().Err()).Err()
	}
}

// GetElectionBuckets returns the native election buckets.
func (svr *gRPCHandler) GetElectionBuckets(ctx context.Context, in *iotexapi.GetElectionBucketsRequest) (*iotexapi.GetElectionBucketsResponse, error) {
	ret, err := svr.coreService.ElectionBuckets(in.GetEpochNum())
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetElectionBucketsResponse{Buckets: ret}, nil
}

// GetEvmTransfersByActionHash returns evm transfers by action hash
func (svr *gRPCHandler) GetEvmTransfersByActionHash(ctx context.Context, in *iotexapi.GetEvmTransfersByActionHashRequest) (*iotexapi.GetEvmTransfersByActionHashResponse, error) {
	return nil, status.Error(codes.Unimplemented, "evm transfer index is deprecated, call GetSystemLogByActionHash instead")
}

// GetEvmTransfersByBlockHeight returns evm transfers by block height
func (svr *gRPCHandler) GetEvmTransfersByBlockHeight(ctx context.Context, in *iotexapi.GetEvmTransfersByBlockHeightRequest) (*iotexapi.GetEvmTransfersByBlockHeightResponse, error) {
	return nil, status.Error(codes.Unimplemented, "evm transfer index is deprecated, call GetSystemLogByBlockHeight instead")
}

// GetTransactionLogByActionHash returns transaction log by action hash
func (svr *gRPCHandler) GetTransactionLogByActionHash(ctx context.Context, in *iotexapi.GetTransactionLogByActionHashRequest) (*iotexapi.GetTransactionLogByActionHashResponse, error) {
	ret, err := svr.coreService.TransactionLogByActionHash(in.ActionHash)
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetTransactionLogByActionHashResponse{
		TransactionLog: ret,
	}, nil
}

// GetTransactionLogByBlockHeight returns transaction log by block height
func (svr *gRPCHandler) GetTransactionLogByBlockHeight(ctx context.Context, in *iotexapi.GetTransactionLogByBlockHeightRequest) (*iotexapi.GetTransactionLogByBlockHeightResponse, error) {
	blockIdentifier, transactionLogs, err := svr.coreService.TransactionLogByBlockHeight(in.BlockHeight)
	if err != nil {
		return nil, err
	}
	return &iotexapi.GetTransactionLogByBlockHeightResponse{
		BlockIdentifier: blockIdentifier,
		TransactionLogs: transactionLogs,
	}, nil
}

// GetActPoolActions returns all Transaction Identifiers in the mempool
func (svr *gRPCHandler) GetActPoolActions(ctx context.Context, in *iotexapi.GetActPoolActionsRequest) (*iotexapi.GetActPoolActionsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if len(in.GetActionHashes()) > maxActPoolActions {
		return nil, status.Error(codes.InvalidArgument, "too many action hashes")
	}
	acts, err := svr.coreService.ActionsInActPool(in.GetActionHashes())
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if len(acts) > maxActPoolActions {
		acts = acts[:maxActPoolActions]
	}
	ret := make([]*iotextypes.Action, 0)
	var responseBytes int
	for _, act := range acts {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		pb := act.Proto()
		responseBytes += proto.Size(&iotexapi.GetActPoolActionsResponse{Actions: []*iotextypes.Action{pb}})
		if responseBytes > maxGRPCSendMsgBytes {
			return nil, status.Error(codes.ResourceExhausted, "action response exceeds byte limit; narrow the action range")
		}
		ret = append(ret, pb)
	}
	return &iotexapi.GetActPoolActionsResponse{
		Actions: ret,
	}, nil
}

// ReadContractStorage reads contract's storage
func (svr *gRPCHandler) ReadContractStorage(ctx context.Context, in *iotexapi.ReadContractStorageRequest) (*iotexapi.ReadContractStorageResponse, error) {
	addr, err := address.FromString(in.GetContract())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	b, err := svr.coreService.ReadContractStorage(ctx, addr, in.GetKey())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &iotexapi.ReadContractStorageResponse{Data: b}, nil
}

// TraceTransactionStructLogs get trace transaction struct logs
func (svr *gRPCHandler) TraceTransactionStructLogs(ctx context.Context, in *iotexapi.TraceTransactionStructLogsRequest) (*iotexapi.TraceTransactionStructLogsResponse, error) {
	cfg := &tracers.TraceConfig{
		Config: &logger.Config{
			EnableMemory:     true,
			DisableStack:     false,
			DisableStorage:   false,
			EnableReturnData: true,
		},
	}
	_, _, tracer, err := svr.coreService.TraceTransaction(ctx, in.GetActionHash(), cfg)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	structLogs := make([]*iotextypes.TransactionStructLog, 0)
	//grpc not support javascript tracing, so we only return native traces
	res, err := tracer.(*tracers.Tracer).GetResult()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	debug := &debugTraceTransactionResult{}
	if err := json.Unmarshal(res, debug); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, log := range debug.StructLogs {
		var stack []string
		for _, s := range log.Stack {
			stack = append(stack, s.String())
		}
		structLogs = append(structLogs, &iotextypes.TransactionStructLog{
			Pc:         log.Pc,
			Op:         uint64(log.Op),
			Gas:        uint64(log.Gas),
			GasCost:    uint64(log.GasCost),
			Memory:     fmt.Sprintf("%#x", log.Memory),
			MemSize:    int32(log.MemorySize),
			Stack:      stack,
			ReturnData: fmt.Sprintf("%#x", log.ReturnData),
			Depth:      int32(log.Depth),
			Refund:     log.RefundCounter,
			OpName:     vm.OpCode(log.Op).String(),
			Error:      log.ErrorString,
		})
	}
	return &iotexapi.TraceTransactionStructLogsResponse{
		StructLogs: structLogs,
	}, nil
}

// generateBlockMeta generates BlockMeta from block
func generateBlockMeta(blkStore *apitypes.BlockWithReceipts) *iotextypes.BlockMeta {
	blk := blkStore.Block
	header := blk.Header
	height := header.Height()
	ts := timestamppb.New(header.Timestamp())
	var (
		producerAddress string
		h               hash.Hash256
	)
	if blk.Height() > 0 {
		producerAddress = header.ProducerAddress()
		h = header.HashBlock()
	} else {
		h = block.GenesisHash()
	}
	txRoot := header.TxRoot()
	receiptRoot := header.ReceiptRoot()
	deltaStateDigest := header.DeltaStateDigest()
	prevHash := header.PrevHash()

	blockMeta := iotextypes.BlockMeta{
		Hash:              hex.EncodeToString(h[:]),
		Height:            height,
		Timestamp:         ts,
		ProducerAddress:   producerAddress,
		TxRoot:            hex.EncodeToString(txRoot[:]),
		ReceiptRoot:       hex.EncodeToString(receiptRoot[:]),
		DeltaStateDigest:  hex.EncodeToString(deltaStateDigest[:]),
		PreviousBlockHash: hex.EncodeToString(prevHash[:]),
	}
	if logsBloom := header.LogsBloomfilter(); logsBloom != nil {
		blockMeta.LogsBloom = hex.EncodeToString(logsBloom.Bytes())
	}
	blockMeta.NumActions = int64(len(blk.Actions))
	blockMeta.TransferAmount = blk.CalculateTransferAmount().String()
	blockMeta.GasLimit, blockMeta.GasUsed = gasLimitAndUsed(blk.Actions, blkStore.Receipts)
	return &blockMeta
}

func gasLimitAndUsed(acts []*action.SealedEnvelope, receipts []*action.Receipt) (uint64, uint64) {
	var gasLimit, gasUsed uint64
	for _, tx := range acts {
		gasLimit += tx.Gas()
	}
	for _, r := range receipts {
		gasUsed += r.GasConsumed
	}
	return gasLimit, gasUsed
}

const (
	maxActPoolActions   = 256
	maxGRPCSendMsgBytes = 16 << 20
)

func validateLogsFilter(filter *iotexapi.LogsFilter) error {
	if filter == nil {
		return status.Error(codes.InvalidArgument, "empty filter")
	}
	if len(filter.Address) > _maxFilterAddresses || len(filter.Topics) > _maxFilterTopics {
		return status.Error(codes.InvalidArgument, "log filter exceeds limits")
	}
	for _, addr := range filter.Address {
		if len(addr) > 64 {
			return status.Error(codes.InvalidArgument, "filter address too long")
		}
	}
	for _, topics := range filter.Topics {
		if len(topics.GetTopic()) > _maxFilterSubTopics {
			return status.Error(codes.InvalidArgument, "too many topic alternatives")
		}
		for _, topic := range topics.GetTopic() {
			if len(topic) > 32 {
				return status.Error(codes.InvalidArgument, "filter topic too long")
			}
		}
	}
	return nil
}

func logsInRangeWithContext(ctx context.Context, core CoreService, filter *logfilter.LogFilter, start, end, size uint64) ([]*action.Log, []hash.Hash256, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if service, ok := core.(interface {
		LogsInRangeWithContext(context.Context, *logfilter.LogFilter, uint64, uint64, uint64) ([]*action.Log, []hash.Hash256, error)
	}); ok {
		return service.LogsInRangeWithContext(ctx, filter, start, end, size)
	}
	return core.LogsInRange(filter, start, end, size)
}
