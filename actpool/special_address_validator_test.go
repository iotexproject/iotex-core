// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

var _specialAddrs = []string{address.StakingBucketPoolAddr, address.RewardingPoolAddr}

func newElp() *action.EnvelopeBuilder {
	return (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(0))
}

func sign(t *testing.T, elp action.Envelope) *action.SealedEnvelope {
	selp, err := action.Sign(elp, identityset.PrivateKey(1))
	require.NoError(t, err)
	return selp
}

var (
	_rewardingEthAddr = common.BytesToAddress(address.RewardingProtocolAddrHash[:])
	_stakingEthAddr   = common.BytesToAddress(address.StakingProtocolAddrHash[:])
)

func claimForData(t *testing.T, addr string) []byte {
	a, err := address.FromString(addr)
	require.NoError(t, err)
	data, err := action.NewClaimFromRewardingFund(big.NewInt(1), a, nil).EthData()
	require.NoError(t, err)
	return data
}

// consignment returns a bucket owner's signed consignment of bucket 1 to recipient.
func consignment(t *testing.T, recipient string) []byte {
	return consignmentBy(t, identityset.PrivateKey(2), recipient)
}

// consignmentBy returns signer's signed consignment of bucket 1 to recipient.
func consignmentBy(t *testing.T, signer crypto.PrivateKey, recipient string) []byte {
	r := require.New(t)
	msg, err := action.NewConsignMsg("Ethereum", recipient, 1, 1)
	r.NoError(err)
	h, err := action.MsgHash("Ethereum", msg)
	r.NoError(err)
	sig, err := signer.Sign(h)
	r.NoError(err)
	payload, err := action.NewConsignJSON("Ethereum", recipient, hex.EncodeToString(sig), 1, 1)
	r.NoError(err)
	return payload
}

func transferStakeData(t *testing.T, recipient string) []byte {
	ts, err := action.NewTransferStake(identityset.Address(3).String(), 1, consignment(t, recipient))
	require.NoError(t, err)
	data, err := ts.EthData()
	require.NoError(t, err)
	return data
}

// container folds a web3 call into a TX_CONTAINER, as eth_sendRawTransaction
// submits it.
func container(t *testing.T, to common.Address, data []byte) *action.SealedEnvelope {
	r := require.New(t)
	const chainID, evmNetworkID = uint32(1), uint32(1)
	tx := types.NewTx(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1000), Gas: 100000, To: &to, Value: big.NewInt(0), Data: data})
	signed, err := types.SignTx(tx, types.NewEIP155Signer(big.NewInt(int64(evmNetworkID))), identityset.PrivateKey(28).EcdsaPrivateKey().(*ecdsa.PrivateKey))
	r.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(signed)
	r.NoError(err)
	raw, err := signed.MarshalBinary()
	r.NoError(err)
	core, err := action.EthRawToContainer(chainID, hex.EncodeToString(raw))
	r.NoError(err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
		Core: core, SenderPubKey: pubkey.Bytes(), Signature: sig, Encoding: iotextypes.Encoding_TX_CONTAINER,
	})
	r.NoError(err)
	_, ok := selp.Action().(action.TxContainer)
	r.True(ok)
	return selp
}

// specialAddressCases builds one action per address field with the given
// address in that field and ordinary addresses elsewhere.
func specialAddressCases(t *testing.T, addr string) map[string]*action.SealedEnvelope {
	r := require.New(t)
	ok := identityset.Address(0).String()
	special, err := address.FromString(addr)
	r.NoError(err)
	ts, err := action.NewTransferStake(addr, 1, nil)
	r.NoError(err)
	consigned, err := action.NewTransferStake(ok, 1, consignment(t, addr))
	r.NoError(err)
	cto, err := action.NewCandidateTransferOwnership(addr, nil)
	r.NoError(err)
	register := func(operator, reward, owner string) *action.SealedEnvelope {
		cr, err := action.NewCandidateRegister("testcand1", operator, reward, owner, "100", 1, false, nil)
		r.NoError(err)
		return sign(t, newElp().SetAction(cr).Build())
	}
	update := func(operator, reward string) *action.SealedEnvelope {
		cu, err := action.NewCandidateUpdate("testcand1", operator, reward)
		r.NoError(err)
		return sign(t, newElp().SetAction(cu).Build())
	}
	return map[string]*action.SealedEnvelope{
		"Transfer.recipient":                  sign(t, newElp().SetAction(action.NewTransfer(big.NewInt(0), addr, nil)).Build()),
		"Execution.contract":                  sign(t, newElp().SetAction(action.NewExecution(addr, big.NewInt(0), nil)).Build()),
		"TransferStake.voterAddress":          sign(t, newElp().SetAction(ts).Build()),
		"TransferStake consignment recipient": sign(t, newElp().SetAction(consigned).Build()),
		"CandidateTransferOwnership.newOwner": sign(t, newElp().SetAction(cto).Build()),
		"CandidateRegister.operatorAddress":   register(addr, ok, ok),
		"CandidateRegister.rewardAddress":     register(ok, addr, ok),
		"CandidateRegister.ownerAddress":      register(ok, ok, addr),
		"CandidateUpdate.operatorAddress":     update(addr, ok),
		"CandidateUpdate.rewardAddress":       update(ok, addr),
		"ClaimFromRewardingFund.address":      sign(t, newElp().SetAction(action.NewClaimFromRewardingFund(big.NewInt(1), special, nil)).Build()),
		"TX_CONTAINER claimFor":               container(t, _rewardingEthAddr, claimForData(t, addr)),
		"TX_CONTAINER transferStake":          container(t, _stakingEthAddr, transferStakeData(t, addr)),
	}
}

func TestSpecialAddressRejectValidator(t *testing.T) {
	v := NewSpecialAddressRejectValidator()
	// Like checkContract, containers are read as protocol calls only when the
	// destination renders as the protocol address, which needs the io prefix.
	dst, err := address.FromBytes(_rewardingEthAddr.Bytes())
	require.NoError(t, err)
	protocolCalls := dst.String() == address.RewardingProtocol
	for _, sp := range _specialAddrs {
		for name, selp := range specialAddressCases(t, sp) {
			err := v.Validate(context.Background(), selp)
			if _, isContainer := selp.Action().(action.TxContainer); isContainer && !protocolCalls {
				require.NoError(t, err, "%s = %s", name, sp)
				continue
			}
			require.ErrorIs(t, err, action.ErrInvalidAct, "%s = %s", name, sp)
			require.ErrorContains(t, err, sp, name)
		}
	}
	for name, selp := range specialAddressCases(t, identityset.Address(3).String()) {
		require.NoError(t, v.Validate(context.Background(), selp), name)
	}
	// fields left empty are not addresses
	require.NoError(t, v.Validate(context.Background(), sign(t, newElp().SetAction(action.NewClaimFromRewardingFund(big.NewInt(1), nil, nil)).Build())))
	// the consignment used above is well signed
	con, err := action.NewConsignment(consignment(t, address.RewardingPoolAddr))
	require.NoError(t, err)
	require.Equal(t, address.RewardingPoolAddr, con.Transferee().String())
	// calldata is read as a protocol call only when sent to that protocol;
	// sent elsewhere, the container unfolds to a transfer or an execution
	other := identityset.Address(4).Bytes()
	for _, data := range [][]byte{claimForData(t, address.RewardingPoolAddr), transferStakeData(t, address.RewardingPoolAddr)} {
		require.NoError(t, v.Validate(context.Background(), container(t, common.BytesToAddress(other), data)))
	}
}

// The validator runs on Add only. actPool.Validate also serves block
// validation, which must keep accepting what it accepted before.
func TestSpecialAddressRejectValidator_AdmissionOnly(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg(), WithAdmissionValidator(NewSpecialAddressRejectValidator()))
	r.NoError(err)
	ap := Ap.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1})

	selp := sign(t, newElp().SetAction(action.NewTransfer(big.NewInt(0), address.RewardingPoolAddr, nil)).Build())
	r.Equal(action.ErrInvalidAct, errors.Cause(ap.checkSelpWithoutState(ctx, selp)))
	r.NoError(ap.Validate(ctx, selp))

	ordinary := sign(t, newElp().SetAction(action.NewTransfer(big.NewInt(0), identityset.Address(3).String(), nil)).Build())
	r.NoError(ap.checkSelpWithoutState(ctx, ordinary))
}

// The staking handler never compares the transferee of a consignment signed
// by the sender, so an owner's transfer carrying one is not refused.
func TestSpecialAddressRejectValidator_OwnConsignment(t *testing.T) {
	v := NewSpecialAddressRejectValidator()
	for _, sp := range _specialAddrs {
		own, err := action.NewTransferStake(identityset.Address(3).String(), 1, consignmentBy(t, identityset.PrivateKey(1), sp))
		require.NoError(t, err)
		require.NoError(t, v.Validate(context.Background(), sign(t, newElp().SetAction(own).Build())), sp)
		// signed by someone else, the transferee is compared and refused
		other, err := action.NewTransferStake(identityset.Address(3).String(), 1, consignmentBy(t, identityset.PrivateKey(2), sp))
		require.NoError(t, err)
		require.ErrorIs(t, v.Validate(context.Background(), sign(t, newElp().SetAction(other).Build())), action.ErrInvalidAct, sp)
	}
}

// Bundle pool ingress runs the admission validator on every bundled action;
// actPool.Validate still does not.
func TestSpecialAddressRejectValidator_BundleIngress(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	bp := NewBundlePool(genesis.TestDefault())
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg(), WithBundlePool(bp), WithAdmissionValidator(NewSpecialAddressRejectValidator()))
	r.NoError(err)
	ap := Ap.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	bundle := func(to string) *action.Bundle {
		b := action.NewBundle()
		r.NoError(b.Add(sign(t, newElp().SetAction(action.NewTransfer(big.NewInt(0), to, nil)).Build())))
		b.SetTargetBlockHeight(1)
		return b
	}
	for i, sp := range _specialAddrs {
		err := bp.AddBundle(context.Background(), identityset.Address(5), "special-"+sp, bundle(sp))
		r.ErrorIs(err, action.ErrInvalidAct, sp)
		r.ErrorContains(err, "special address", sp)
		r.Zero(bp.Size(), i)
	}
	r.NoError(bp.AddBundle(context.Background(), identityset.Address(5), "ordinary", bundle(identityset.Address(3).String())))
	r.Equal(1, bp.Size())
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1})
	r.NoError(ap.Validate(ctx, sign(t, newElp().SetAction(action.NewTransfer(big.NewInt(0), address.RewardingPoolAddr, nil)).Build())))
}
