package erigonstore

import (
	"testing"

	"github.com/erigontech/erigon-lib/common"
	"github.com/erigontech/erigon-lib/crypto"
	"github.com/stretchr/testify/require"
)

func TestSystemContractAddresses(t *testing.T) {
	require.Equal(t, ContractStakingBucketContractIndex+1, SystemContractCount)
	seen := make(map[common.Address]struct{})
	for i, contract := range systemContracts {
		addr := crypto.CreateAddress(common.Address(systemContractCreatorAddr), uint64(i))
		require.Equal(t, addr.Bytes(), contract.Address.Bytes())
		require.True(t, IsSystemContractAddress(addr))
		seen[addr] = struct{}{}
	}
	require.Len(t, seen, SystemContractCount)
	require.False(t, IsSystemContractAddress(common.Address{}))
	require.False(t, IsSystemContractAddress(common.Address(systemContractCreatorAddr)))
	require.False(t, IsSystemContractAddress(crypto.CreateAddress(common.Address(systemContractCreatorAddr), SystemContractCount)))
}
