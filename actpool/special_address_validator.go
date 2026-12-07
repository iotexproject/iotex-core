// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
)

// specialAddressRejectValidator refuses actions that name one of the two
// special address constants (the staking bucket pool and the rewarding pool)
// in an address field. address.FromString accepts them, but they have no
// 20-byte address representation, so such an action cannot be executed.
//
// It is admission-only and MUST be registered with WithAdmissionValidator,
// which runs it on Add and on bundle ingress but not in actPool.Validate:
// that also serves block validation, and what blocks may contain is
// unchanged. Register it ahead of NewProtocolValidator, whose protocol checks
// can compare these addresses.
type specialAddressRejectValidator struct{}

// NewSpecialAddressRejectValidator returns the admission-only special-address validator.
func NewSpecialAddressRejectValidator() action.SealedEnvelopeValidator {
	return specialAddressRejectValidator{}
}

func (specialAddressRejectValidator) Validate(_ context.Context, selp *action.SealedEnvelope) error {
	for _, f := range addressFields(selp, selp.SenderAddress()) {
		if f.addr != "" && address.IsAddrV1Special(f.addr) {
			return errors.Wrapf(action.ErrInvalidAct, "%s cannot be the special address %s", f.name, f.addr)
		}
	}
	return nil
}

type addressField struct{ name, addr string }

// sameAddress compares two addresses by their string form, which, unlike
// address.Equal, does not panic for a special address.
func sameAddress(a, b address.Address) bool {
	return a != nil && b != nil && a.String() == b.String()
}

func addrString(a address.Address) string {
	if a == nil {
		return ""
	}
	return a.String()
}

// addressFields lists the address fields of an action that execution loads
// as accounts or compares as 20-byte addresses.
func addressFields(selp *action.SealedEnvelope, sender address.Address) []addressField {
	if _, ok := selp.Action().(action.TxContainer); !ok {
		return actionAddressFields(selp.Action(), sender)
	}
	// Unfolding turns a container into a staking or rewarding action by its
	// destination, as checkContract decides. Of those calls, claimFor takes
	// its address as a string and transferStake carries a consignment; the
	// other addresses are 20 bytes and cannot be special.
	to := selp.To()
	if to == nil {
		return nil
	}
	dst, err := address.FromBytes(to.Bytes())
	if err != nil {
		return nil
	}
	switch dst.String() {
	case address.RewardingProtocol:
		if claim, err := action.NewClaimFromRewardingFundFromABIBinary(selp.Data()); err == nil {
			return actionAddressFields(claim, sender)
		}
	case address.StakingProtocolAddr:
		if ts, err := action.NewTransferStakeFromABIBinary(selp.Data()); err == nil {
			return actionAddressFields(ts, sender)
		}
	}
	return nil
}

func actionAddressFields(act action.Action, sender address.Address) []addressField {
	switch act := act.(type) {
	case *action.Transfer:
		return []addressField{{"recipient", act.Recipient()}}
	case *action.Execution:
		return []addressField{{"contract", act.Contract()}}
	case *action.TransferStake:
		fields := []addressField{{"voter address", addrString(act.VoterAddress())}}
		// The staking handler reads a consignment payload only when the
		// caller does not own the bucket, and compares its transferee with
		// the caller only when its signer owns the bucket. A consignment
		// signed by the sender is therefore never compared: either the
		// sender owns the bucket, or the signer does not.
		if len(act.Payload()) > 0 {
			if con, err := action.NewConsignment(act.Payload()); err == nil && !sameAddress(con.Transferor(), sender) {
				fields = append(fields, addressField{"consignment recipient", addrString(con.Transferee())})
			}
		}
		return fields
	case *action.CandidateTransferOwnership:
		return []addressField{{"new owner", addrString(act.NewOwner())}}
	case *action.CandidateRegister:
		return []addressField{
			{"operator address", addrString(act.OperatorAddress())},
			{"reward address", addrString(act.RewardAddress())},
			{"owner address", addrString(act.OwnerAddress())},
		}
	case *action.CandidateUpdate:
		return []addressField{
			{"operator address", addrString(act.OperatorAddress())},
			{"reward address", addrString(act.RewardAddress())},
		}
	case *action.ClaimFromRewardingFund:
		return []addressField{{"claim address", addrString(act.Address())}}
	}
	return nil
}
