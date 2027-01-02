package grpcutil

import (
	"context"
	"crypto/tls"

	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-antenna-go/v2/iotex"
	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

// ConnectToEndpoint connects to an IoTeX gRPC API endpoint using TLS by default.
func ConnectToEndpoint(url string, useInsecure bool) (*grpc.ClientConn, error) {
	if url == "" {
		return nil, errors.New(`endpoint is empty`)
	}
	if useInsecure {
		return grpc.Dial(url, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	return grpc.Dial(url, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
}

// GetChainID fetches the chain ID from the endpoint.
func GetChainID(url string, useInsecure bool) (uint32, error) {
	conn, err := ConnectToEndpoint(url, useInsecure)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)
	resp, err := cli.GetChainMeta(context.Background(), &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return 0, err
	}
	return resp.GetChainMeta().GetChainID(), nil
}

// GetReceiptByActionHash get receipt by action hash
func GetReceiptByActionHash(url string, useInsecure bool, hs string) error {
	conn, err := ConnectToEndpoint(url, useInsecure)
	if err != nil {
		return err
	}
	defer conn.Close()
	c := iotexapi.NewAPIServiceClient(conn)
	if c == nil {
		return errors.New("NewAPIServiceClient error")
	}
	cli := iotex.NewReadOnlyClient(c)
	h, err := hash.HexStringToHash256(hs)
	if err != nil {
		return err
	}
	caller := cli.GetReceipt(h)
	response, err := caller.Call(context.Background())
	if err != nil {
		return err
	}
	if response.ReceiptInfo.Receipt.Status != uint64(iotextypes.ReceiptStatus_Success) {
		if response.ReceiptInfo.Receipt.ExecutionRevertMsg != "" {
			return errors.New("action is reverted: " + response.ReceiptInfo.Receipt.ExecutionRevertMsg)
		}
		return errors.New("action failed: " + hs)
	}
	return nil
}

// SendAction send action to endpoint
func SendAction(url string, useInsecure bool, action *iotextypes.Action) error {
	conn, err := ConnectToEndpoint(url, useInsecure)
	if err != nil {
		return err
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)
	req := &iotexapi.SendActionRequest{Action: action}
	if _, err = cli.SendAction(context.Background(), req); err != nil {
		return err
	}
	return nil
}

// GetNonce get nonce of address
func GetNonce(url string, useInsecure bool, address string) (nonce uint64, err error) {
	conn, err := ConnectToEndpoint(url, useInsecure)
	if err != nil {
		return
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)
	request := iotexapi.GetAccountRequest{Address: address}
	response, err := cli.GetAccount(context.Background(), &request)
	if err != nil {
		return
	}
	nonce = response.AccountMeta.PendingNonce
	return
}

// FixGasLimit estimate action gas
func FixGasLimit(url string, useInsecure bool, caller string, execution *action.Execution) (uint64, error) {
	conn, err := ConnectToEndpoint(url, useInsecure)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)
	request := &iotexapi.EstimateActionGasConsumptionRequest{
		Action: &iotexapi.EstimateActionGasConsumptionRequest_Execution{
			Execution: execution.Proto(),
		},
		CallerAddress: caller,
	}
	res, err := cli.EstimateActionGasConsumption(context.Background(), request)
	if err != nil {
		return 0, err
	}
	return res.Gas, nil
}
