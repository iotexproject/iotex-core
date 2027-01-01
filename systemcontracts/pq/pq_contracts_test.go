// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pq_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

func TestPQContractsArtifactsAndCanonicalAddresses(t *testing.T) {
	r := require.New(t)

	frameOpsInit := pq.MustDecodeHex(pq.EIP8141FrameOpsBin)
	frameOpsRun := pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin)
	adapterInit := pq.MustDecodeHex(pq.PQProofVerifierAdapterBin)
	adapterRun := pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin)
	accountInit := pq.MustDecodeHex(pq.IoTeXPQAccountBin)
	accountRun := pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin)
	factoryInit := pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin)
	factoryRun := pq.MustDecodeHex(pq.IoTeXPQAccountFactoryRuntimeBin)

	r.Len(frameOpsInit, 127)
	r.Len(frameOpsRun, 118)
	r.Len(adapterInit, 472)
	r.Len(adapterRun, 446)
	r.NotEmpty(accountInit)
	r.Less(len(accountRun), 24576, "IoTeXPQAccount runtime must fit EIP-170 MaxCodeSize")
	r.Less(len(factoryRun), 24576, "IoTeXPQAccountFactory runtime must fit EIP-170 MaxCodeSize")
	r.Less(len(factoryInit)+64+32, 49152, "IoTeXPQAccountFactory EIP-2470 deployment payload must fit 48 KiB limit")

	// Pinned codehashes enforced in IoTeXPQAccount and IoTeXPQAccountFactory constructors.
	r.Equal(
		common.HexToHash("0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71"),
		crypto.Keccak256Hash(frameOpsRun),
	)
	r.Equal(
		common.HexToHash("0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1"),
		crypto.Keccak256Hash(adapterRun),
	)

	accountABI := pq.IoTeXPQAccountABI()
	factoryABI := pq.IoTeXPQAccountFactoryABI()

	deployer := common.HexToAddress(pq.CanonicalCreate2Deployer)
	salt := common.HexToHash(pq.CanonicalCreate2Salt)

	wantAdapterAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(adapterInit))
	wantFrameOpsAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(frameOpsInit))
	r.Equal(wantAdapterAddr.Hex(), pq.PQProofVerifierAdapterAddr)
	r.Equal(wantFrameOpsAddr.Hex(), pq.EIP8141FrameOpsAddr)

	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	acctCtorArgs, err := accountABI.Pack(
		"",
		wantAdapterAddr,
		wantFrameOpsAddr,
		keySpec{},
		keySpec{},
		false,
		uint64(0),
		[]byte{},
		[]byte{},
	)
	r.NoError(err)
	singletonFullInit := append(append([]byte(nil), accountInit...), acctCtorArgs...)
	wantInitCodeHash := crypto.Keccak256Hash(singletonFullInit)
	r.Equal(wantInitCodeHash.Hex(), pq.CanonicalAccountInitCodeHash)

	wantSingletonAddr := crypto.CreateAddress2(deployer, salt, wantInitCodeHash.Bytes())
	r.Equal(wantSingletonAddr.Hex(), pq.IoTeXPQAccountSingletonAddr)

	factoryCtorArgs, err := factoryABI.Pack("", wantAdapterAddr, wantFrameOpsAddr)
	r.NoError(err)
	factoryFullInit := append(append([]byte(nil), factoryInit...), factoryCtorArgs...)
	wantFactoryAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(factoryFullInit))
	r.Equal(wantFactoryAddr.Hex(), pq.IoTeXPQAccountFactoryAddr)
}
