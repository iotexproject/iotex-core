// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
)

// decimalActionFixture builds an action core whose amount field is s.
type decimalActionFixture struct {
	name string
	core func(string) *iotextypes.ActionCore
}

func decimalActionFixtures() []decimalActionFixture {
	addr := identityset.Address(0).String()
	return []decimalActionFixture{
		{"transfer", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_Transfer{Transfer: &iotextypes.Transfer{Amount: s, Recipient: addr}}}
		}},
		{"execution", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_Execution{Execution: &iotextypes.Execution{Amount: s, Contract: addr}}}
		}},
		{"stake create", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_StakeCreate{StakeCreate: &iotextypes.StakeCreate{StakedAmount: s}}}
		}},
		{"stake deposit", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_StakeAddDeposit{StakeAddDeposit: &iotextypes.StakeAddDeposit{Amount: s}}}
		}},
		{"candidate register", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_CandidateRegister{CandidateRegister: &iotextypes.CandidateRegister{StakedAmount: s, Candidate: &iotextypes.CandidateBasicInfo{OperatorAddress: addr, RewardAddress: addr}}}}
		}},
		{"claim reward", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_ClaimFromRewardingFund{ClaimFromRewardingFund: &iotextypes.ClaimFromRewardingFund{Amount: s}}}
		}},
		{"deposit reward", func(s string) *iotextypes.ActionCore {
			return &iotextypes.ActionCore{Action: &iotextypes.ActionCore_DepositToRewardingFund{DepositToRewardingFund: &iotextypes.DepositToRewardingFund{Amount: s}}}
		}},
	}
}

var decimalTxTypes = []uint32{LegacyTxType, AccessListTxType, DynamicFeeTxType, BlobTxType, SetCodeTxType}

// decimalTxFields lists the decimal fields an action of the tx type decodes.
func decimalTxFields(txType uint32) []string {
	fields := []string{"amount"}
	if txType == LegacyTxType || txType == AccessListTxType {
		fields = append(fields, "gasPrice")
	} else {
		fields = append(fields, "gasFeeCap", "gasTipCap")
	}
	if txType == BlobTxType {
		fields = append(fields, "blobFeeCap")
	}
	return fields
}

// newDecimalActionPb builds an action of the given tx type with field set to
// value and every other decimal field set to "1".
func newDecimalActionPb(act decimalActionFixture, txType uint32, field, value string) *iotextypes.Action {
	core := act.core("1")
	core.TxType = txType
	core.GasPrice, core.GasFeeCap, core.GasTipCap = "1", "1", "1"
	core.BlobTxData = &iotextypes.BlobTxData{BlobFeeCap: "1"}
	switch field {
	case "amount":
		core.Action = act.core(value).Action
	case "blobFeeCap":
		core.BlobTxData.BlobFeeCap = value
	case "gasPrice":
		core.GasPrice = value
	case "gasFeeCap":
		core.GasFeeCap = value
	case "gasTipCap":
		core.GasTipCap = value
	}
	return &iotextypes.Action{Core: core, Signature: make([]byte, 65), SenderPubKey: identityset.PrivateKey(0).PublicKey().Bytes()}
}

func TestSignificantDecimalLen(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		expected    int
	}{
		{"empty", "", 0},
		{"zero", "0", 0},
		{"digits", "123", 3},
		{"embedded zeros", "1000", 4},
		{"leading zeros", strings.Repeat("0", 300) + "42", 2},
		{"100k zeros", strings.Repeat("0", 100000), 0},
		{"positive sign", "+" + strings.Repeat("0", 300) + "42", 2},
		{"negative sign", "-" + strings.Repeat("0", 300) + "42", 2},
		{"sign only", "-", 0},
		{"double sign", "--42", 3},
		{"non digits after zeros", strings.Repeat("0", 300) + "xyz", 3},
		{"257 digits", strings.Repeat("9", 257), 257},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, significantDecimalLen(tc.input))
		})
	}
}

func TestValidateProtoDecimalLengths(t *testing.T) {
	r := require.New(t)
	r.NoError(ValidateProtoDecimalLengths(nil))
	r.NoError(ValidateProtoDecimalLengths(&iotextypes.Action{}))
	r.NoError(ValidateProtoDecimalLengths(&iotextypes.Action{Core: &iotextypes.ActionCore{}}))

	accepted := []struct{ name, value string }{
		{"empty", ""},
		{"one", "1"},
		{"256 digits", strings.Repeat("9", 256)},
		{"256 digits padded", strings.Repeat("0", 300) + strings.Repeat("9", 256)},
		{"signed 256 digits", "-" + strings.Repeat("9", 256)},
		{"signed padded", "+" + strings.Repeat("0", 300) + strings.Repeat("9", 256)},
		{"100k zeros", strings.Repeat("0", 100000)},
		// not this check's job: left for LoadProto to reject
		{"short non decimal", "12x"},
	}
	rejected := []struct{ name, value string }{
		{"257 digits", strings.Repeat("9", 257)},
		{"257 digits padded", strings.Repeat("0", 300) + strings.Repeat("9", 257)},
		{"signed 257 digits", "-" + strings.Repeat("9", 257)},
		{"100k digits", strings.Repeat("9", 100000)},
		{"100k non digits", strings.Repeat("x", 100000)},
	}
	for _, act := range decimalActionFixtures() {
		for _, txType := range decimalTxTypes {
			for _, field := range decimalTxFields(txType) {
				for _, tc := range accepted {
					t.Run(fmt.Sprintf("%s/tx%d/%s/accept %s", act.name, txType, field, tc.name), func(t *testing.T) {
						require.NoError(t, ValidateProtoDecimalLengths(newDecimalActionPb(act, txType, field, tc.value)))
					})
				}
				for _, tc := range rejected {
					t.Run(fmt.Sprintf("%s/tx%d/%s/reject %s", act.name, txType, field, tc.name), func(t *testing.T) {
						err := ValidateProtoDecimalLengths(newDecimalActionPb(act, txType, field, tc.value))
						require.ErrorIs(t, err, ErrDecimalTooLong)
						require.Less(t, len(err.Error()), 512)
					})
				}
			}
		}
	}
}

// TestSealedEnvelopeDecodesOversizedDecimal pins the consensus-relevant half of
// the bound: decoding is NOT limited. An action with an oversized decimal that
// made it into a block has to keep decoding to the same value, so the limit
// lives only in ValidateProtoDecimalLengths at the ingress points.
func TestSealedEnvelopeDecodesOversizedDecimal(t *testing.T) {
	for _, act := range decimalActionFixtures() {
		for _, txType := range decimalTxTypes {
			for _, field := range decimalTxFields(txType) {
				// a blob tx holds its fee fields in a uint256, which never fit 257 digits
				if txType == BlobTxType && field != "amount" {
					continue
				}
				for _, value := range []string{strings.Repeat("9", 257), strings.Repeat("0", 300) + strings.Repeat("9", 257)} {
					t.Run(fmt.Sprintf("%s/tx%d/%s/%d", act.name, txType, field, len(value)), func(t *testing.T) {
						pb := newDecimalActionPb(act, txType, field, value)
						require.ErrorIs(t, ValidateProtoDecimalLengths(pb), ErrDecimalTooLong)
						require.NoError(t, (&SealedEnvelope{}).loadProto(pb, 1))
					})
				}
			}
		}
	}

	t.Run("claim from rewarding fund keeps its amount", func(t *testing.T) {
		amount := strings.Repeat("9", 257)
		pb := &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				GasPrice: "1",
				Action: &iotextypes.ActionCore_ClaimFromRewardingFund{
					ClaimFromRewardingFund: &iotextypes.ClaimFromRewardingFund{Amount: amount},
				},
			},
			Signature:    make([]byte, 65),
			SenderPubKey: identityset.PrivateKey(0).PublicKey().Bytes(),
		}
		selp, err := (&Deserializer{}).SetEvmNetworkID(1).ActionToSealedEnvelope(pb)
		require.NoError(t, err)
		claim, ok := selp.Action().(*ClaimFromRewardingFund)
		require.True(t, ok)
		expected, ok := new(big.Int).SetString(amount, 10)
		require.True(t, ok)
		require.Equal(t, expected, claim.ClaimAmount())
		require.Equal(t, amount, selp.Proto().GetCore().GetClaimFromRewardingFund().GetAmount())
	})
}

// TestSealedEnvelopeInvalidDecimalError checks that a decimal the decoder does
// reject is not echoed back at full length.
func TestSealedEnvelopeInvalidDecimalError(t *testing.T) {
	for _, act := range decimalActionFixtures() {
		for _, txType := range decimalTxTypes {
			for _, field := range decimalTxFields(txType) {
				for _, size := range []int{257, 100000} {
					t.Run(fmt.Sprintf("%s/tx%d/%s/%d", act.name, txType, field, size), func(t *testing.T) {
						// Ensure the fixture reaches the decimal parser, rather than failing earlier.
						require.NoError(t, (&SealedEnvelope{}).loadProto(newDecimalActionPb(act, txType, field, "1"), 1))
						err := (&SealedEnvelope{}).loadProto(newDecimalActionPb(act, txType, field, strings.Repeat("x", size)), 1)
						require.Error(t, err)
						require.Less(t, len(err.Error()), 512)
					})
				}
			}
		}
	}
}

func TestReceiptDecimalParsing(t *testing.T) {
	for _, input := range []string{"123", "invalid", strings.Repeat("9", 257), strings.Repeat("9", 100000)} {
		receipt := &Receipt{}
		require.NotPanics(t, func() {
			require.NoError(t, receipt.ConvertFromReceiptPb(&iotextypes.Receipt{BlobGasPrice: input, EffectiveGasPrice: input}))
		})
		// receipts are read back from the node's own store, so decoding is not
		// length-limited; an unparsable value falls back to zero
		expected, ok := new(big.Int).SetString(input, 10)
		if !ok {
			expected = big.NewInt(0)
		}
		require.Equal(t, expected, receipt.BlobGasPrice)
		require.Equal(t, expected, receipt.EffectiveGasPrice)
		require.NotPanics(t, func() { receipt.ConvertToReceiptPb() })
	}
}

func TestFormatDecimalForErr(t *testing.T) {
	for _, size := range []int{0, 1, 64, 65, 100000} {
		s := strings.Repeat("9", size)
		expected := s
		if size > 64 {
			expected = fmt.Sprintf("<len=%d>", size)
		}
		require.Equal(t, expected, formatDecimalForErr(s))
	}
}

func TestDecimalConstructorErrors(t *testing.T) {
	addr := identityset.Address(0).String()
	for _, size := range []int{257, 100000} {
		s := strings.Repeat("x", size)
		checks := map[string]func() error{
			"create stake":  func() error { _, err := NewCreateStake("candidate", s, 1, false, nil); return err },
			"deposit stake": func() error { _, err := NewDepositToStake(1, s, nil); return err },
			"candidate register": func() error {
				_, err := NewCandidateRegister("candidate", addr, addr, addr, s, 1, false, nil)
				return err
			},
			"abstract gas price": func() error { return (&AbstractAction{}).fromProto(&iotextypes.ActionCore{GasPrice: s}) },
			"abstract fee cap":   func() error { return (&AbstractAction{}).fromProto(&iotextypes.ActionCore{GasFeeCap: s}) },
			"abstract tip cap":   func() error { return (&AbstractAction{}).fromProto(&iotextypes.ActionCore{GasTipCap: s}) },
		}
		for name, check := range checks {
			t.Run(fmt.Sprintf("%s/%d", name, size), func(t *testing.T) {
				err := check()
				require.Error(t, err)
				require.Contains(t, err.Error(), fmt.Sprintf("<len=%d>", size))
				require.Less(t, len(err.Error()), 512)
			})
		}
	}
}
