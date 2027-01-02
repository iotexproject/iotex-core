package ioid

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

func parseEVMAddress(raw string) (common.Address, error) {
	return util.ParseEVMAddress(raw)
}

func parseIoAddress(raw string) (address.Address, error) {
	ethAddr, err := parseEVMAddress(raw)
	if err != nil {
		return nil, err
	}
	ioAddr, err := address.FromBytes(ethAddr.Bytes())
	if err != nil {
		return nil, output.NewError(output.AddressError, fmt.Sprintf("failed to convert address %q", raw), err)
	}
	return ioAddr, nil
}

func unpackAddressResult(vals []interface{}) (common.Address, error) {
	if len(vals) == 0 {
		return common.Address{}, fmt.Errorf("empty contract call result")
	}
	switch v := vals[0].(type) {
	case common.Address:
		return v, nil
	case address.Address:
		return common.BytesToAddress(v.Bytes()), nil
	default:
		return common.Address{}, fmt.Errorf("unexpected address result type %T", vals[0])
	}
}

func trimHexPrefix(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return s[2:]
	}
	return s
}

func readContract(
	contract address.Address,
	contractABI abi.ABI,
	method string,
	value string,
	args ...interface{},
) ([]interface{}, error) {
	data, err := contractABI.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	res, err := action.Read(contract, value, data)
	if err != nil {
		return nil, err
	}
	decoded, err := hex.DecodeString(trimHexPrefix(res))
	if err != nil {
		return nil, fmt.Errorf("failed to decode contract response hex: %w", err)
	}
	return contractABI.Unpack(method, decoded)
}
