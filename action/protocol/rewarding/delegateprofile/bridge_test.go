// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package delegateprofile

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// mainnetContract is the pinned mainnet DelegateProfile deployment. Tests use
// it verbatim so that a rename in production would be caught here too.
const mainnetContract = "io1lfl4ppn2c3wcft04f0rk0jy9lyn4pcjcm7638u"

// fakeStore is a keyed lookup table simulating on-chain field storage. Each
// key is (delegate-eth-address, field-name); the value is the raw bytes that
// getProfileByField(_delegate, _field) would return to a caller ABI-decoded
// as `bytes`. Missing entries return empty bytes, matching contract behaviour
// for unset fields.
type fakeStore struct {
	values map[string][]byte
}

func newFakeStore() *fakeStore { return &fakeStore{values: map[string][]byte{}} }

func (s *fakeStore) set(delegate address.Address, field string, portionBP uint64) {
	// PermyriadVerifier requires exactly two bytes, including 0x0000 for an
	// explicit zero. Match the deployed contract rather than trimming zeros.
	buf := make([]byte, 2)
	binary.BigEndian.PutUint16(buf, uint16(portionBP))
	s.values[storeKey(delegate, field)] = buf
}

func (s *fakeStore) setRaw(delegate address.Address, field string, raw []byte) {
	s.values[storeKey(delegate, field)] = raw
}

func storeKey(delegate address.Address, field string) string {
	return common.BytesToAddress(delegate.Bytes()).Hex() + "|" + field
}

// reader turns the fakeStore into a ContractReader by decoding call data
// against the same ABI the bridge uses, then packing the response the same
// way go-ethereum does.
func (s *fakeStore) reader(t *testing.T) ContractReader {
	t.Helper()
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	require.NoError(t, err)
	return ContractReaderFunc(func(_ context.Context, contract string, callData []byte) ([]byte, error) {
		if contract == "" {
			return nil, errors.New("empty contract")
		}
		if len(callData) < 4 {
			return nil, errors.New("truncated call data")
		}
		method, err := parsed.MethodById(callData[:4])
		if err != nil {
			return nil, err
		}
		args, err := method.Inputs.Unpack(callData[4:])
		if err != nil {
			return nil, err
		}
		require.Equal(t, "getProfileByField", method.Name)
		require.Len(t, args, 2)
		delegateEth := args[0].(common.Address)
		field := args[1].(string)
		addr, err := address.FromBytes(delegateEth.Bytes())
		if err != nil {
			return nil, err
		}
		value := s.values[storeKey(addr, field)]
		return method.Outputs.Pack(value)
	})
}

func TestNew(t *testing.T) {
	r := require.New(t)

	t.Run("empty contract rejected", func(t *testing.T) {
		_, err := New("")
		r.ErrorIs(err, ErrEmptyContractAddress)
	})

	t.Run("garbage address rejected", func(t *testing.T) {
		_, err := New("not-a-bech32-address")
		r.Error(err)
	})

	t.Run("valid address accepted", func(t *testing.T) {
		b, err := New(mainnetContract)
		r.NoError(err)
		r.Equal(mainnetContract, b.Contract())
	})
}

func TestSnapshot_EmmaSiotxProfile(t *testing.T) {
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegate, err := address.FromString("io1mjy60gywe6spqh6sn2vjugyq6r0epddc5sgz6g")
	r.NoError(err)
	store := newFakeStore()
	// emmasiotx's mainnet DelegateProfile values, verified at block 51,281,199.
	store.set(delegate, fieldBlockRewardPortion, 9000)
	store.set(delegate, fieldEpochRewardPortion, 9000)

	out, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
	r.NoError(err)
	r.Len(out, 1)
	rates := out[delegate.String()]
	r.NotNil(rates)
	r.True(rates.Configured)
	r.Equal(uint64(1000), rates.BlockCommissionBasisPoints) // 10000 - 9000
	r.Equal(uint64(1000), rates.EpochCommissionBasisPoints) // 10000 - 9000
}

func TestSnapshot_UnconfiguredDelegate(t *testing.T) {
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegate := identityset.Address(2)
	store := newFakeStore() // both fields empty

	out, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
	r.NoError(err)
	r.Len(out, 1)
	rates := out[delegate.String()]
	r.NotNil(rates)
	r.False(rates.Configured, "unconfigured delegate must use the all-to-owner default")
	r.Zero(rates.BlockCommissionBasisPoints)
	r.Zero(rates.EpochCommissionBasisPoints)
}

func TestSnapshot_PartialProfileIsUnconfigured(t *testing.T) {
	// A partial profile (one field set, other missing) is deliberately treated
	// as unconfigured, so both reward streams use the all-to-owner default.
	b, err := New(mainnetContract)
	require.NoError(t, err)

	for _, configuredField := range []string{fieldBlockRewardPortion, fieldEpochRewardPortion} {
		t.Run(configuredField+" only", func(t *testing.T) {
			r := require.New(t)
			delegate := identityset.Address(3)
			store := newFakeStore()
			store.set(delegate, configuredField, 5000)

			out, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
			r.NoError(err)
			rates := out[delegate.String()]
			r.False(rates.Configured)
			r.Zero(rates.BlockCommissionBasisPoints)
			r.Zero(rates.EpochCommissionBasisPoints)
		})
	}
}

func TestSnapshot_ExplicitZeroVoterTakeIs100PercentCommission(t *testing.T) {
	// A delegate who explicitly sets voter-take-0% keeps 100% for themselves.
	// This must be distinguishable from "field never set" (unconfigured).
	// PermyriadVerifier stores an explicit zero as the non-empty value 0x0000.
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegate := identityset.Address(4)
	store := newFakeStore()
	// Explicit zero — non-empty byte slice representing uint(0).
	store.set(delegate, fieldBlockRewardPortion, 0)
	store.set(delegate, fieldEpochRewardPortion, 0)

	out, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
	r.NoError(err)
	rates := out[delegate.String()]
	r.True(rates.Configured, "explicit zero voter-take is a valid commission configuration")
	r.Equal(uint64(10000), rates.BlockCommissionBasisPoints)
	r.Equal(uint64(10000), rates.EpochCommissionBasisPoints)
}

func TestSnapshot_OutOfRangeDegradesToUnconfigured(t *testing.T) {
	// A malformed on-chain value must NOT halt the block. The bridge degrades
	// the affected delegate to Configured=false; rewarding routes it via the
	// default split. Same on-chain state ⇒ same fallback on every validator ⇒
	// no fork.
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegate := identityset.Address(5)
	store := newFakeStore()
	store.set(delegate, fieldBlockRewardPortion, 10001)
	store.set(delegate, fieldEpochRewardPortion, 5000)

	got, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
	r.NoError(err)
	r.Len(got, 1)
	rates := got[delegate.String()]
	r.NotNil(rates)
	r.False(rates.Configured)
	r.Zero(rates.BlockCommissionBasisPoints)
	r.Zero(rates.EpochCommissionBasisPoints)
}

func TestSnapshot_LargeBigIntDegradesToUnconfigured(t *testing.T) {
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegate := identityset.Address(6)
	store := newFakeStore()
	huge := make([]byte, 33)
	huge[0] = 0x01
	store.setRaw(delegate, fieldBlockRewardPortion, huge)
	store.set(delegate, fieldEpochRewardPortion, 5000)

	got, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{delegate})
	r.NoError(err)
	rates := got[delegate.String()]
	r.NotNil(rates)
	r.False(rates.Configured)
}

func TestSnapshot_ReaderErrorPropagates(t *testing.T) {
	b, err := New(mainnetContract)
	require.NoError(t, err)
	for _, failAt := range []int{1, 2, 3, 4} {
		readErr := errors.New("contract read failed")
		calls := 0
		reader := ContractReaderFunc(func(context.Context, string, []byte) ([]byte, error) {
			calls++
			if calls == failAt {
				return nil, readErr
			}
			return b.abi.Methods["getProfileByField"].Outputs.Pack([]byte{0x13, 0x88})
		})
		got, err := b.Snapshot(context.Background(), reader, []address.Address{identityset.Address(7), identityset.Address(8)})
		require.ErrorIs(t, err, readErr)
		require.Nil(t, got)
		require.Equal(t, failAt, calls)
	}
}

func TestSnapshot_MalformedResponseUsesFallback(t *testing.T) {
	b, err := New(mainnetContract)
	require.NoError(t, err)
	for _, raw := range [][]byte{nil, {1, 2, 3}, make([]byte, 32)} {
		reader := ContractReaderFunc(func(context.Context, string, []byte) ([]byte, error) { return raw, nil })
		delegate := identityset.Address(7)
		got, err := b.Snapshot(context.Background(), reader, []address.Address{delegate})
		require.NoError(t, err)
		require.Equal(t, &CommissionRates{}, got[delegate.String()])
	}
}

func TestSnapshot_PerDelegateErrorIsolated(t *testing.T) {
	// A failing delegate must not poison the successful ones sharing the same
	// batch. Freezing the whole poll list on one bad profile is the failure
	// mode this test defends against.
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	good := identityset.Address(8)
	bad := identityset.Address(9)
	store := newFakeStore()
	store.set(good, fieldBlockRewardPortion, 9000) // → 1000 bp commission
	store.set(good, fieldEpochRewardPortion, 8000) // → 2000 bp commission
	store.set(bad, fieldBlockRewardPortion, 12345) // out of range
	store.set(bad, fieldEpochRewardPortion, 5000)

	got, err := b.Snapshot(context.Background(), store.reader(t), []address.Address{good, bad})
	r.NoError(err)
	r.Len(got, 2)

	gr := got[good.String()]
	r.NotNil(gr)
	r.True(gr.Configured)
	r.Equal(uint64(1000), gr.BlockCommissionBasisPoints)
	r.Equal(uint64(2000), gr.EpochCommissionBasisPoints)

	br := got[bad.String()]
	r.NotNil(br)
	r.False(br.Configured)
}

func TestSnapshot_NilReaderRejected(t *testing.T) {
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	_, err = b.Snapshot(context.Background(), nil, []address.Address{identityset.Address(1)})
	r.Error(err)
}

func TestSnapshot_NilDelegateRejected(t *testing.T) {
	// A nil entry in the delegate slice is a caller bug that must fail loudly
	// — silently skipping would let a delegate slip past PutPollResult
	// without a commission snapshot.
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	store := newFakeStore()
	_, err = b.Snapshot(context.Background(), store.reader(t), []address.Address{nil})
	r.Error(err)
}

func TestSnapshot_PreservesIterationOrder(t *testing.T) {
	// The map's key set must contain every delegate exactly once, and the
	// underlying 2N reads happen in delegate-order. This isn't asserted with
	// a slice — the return type is a map — but exercising a multi-delegate
	// case at least catches accidental early returns.
	r := require.New(t)
	b, err := New(mainnetContract)
	r.NoError(err)

	delegates := []address.Address{
		identityset.Address(1),
		identityset.Address(2),
		identityset.Address(3),
	}
	store := newFakeStore()
	for i, d := range delegates {
		store.set(d, fieldBlockRewardPortion, uint64(1000*(i+1)))
		store.set(d, fieldEpochRewardPortion, uint64(500*(i+1)))
	}

	out, err := b.Snapshot(context.Background(), store.reader(t), delegates)
	r.NoError(err)
	r.Len(out, len(delegates))
	for i, d := range delegates {
		rates := out[d.String()]
		r.NotNil(rates, "delegate %d missing", i)
		r.True(rates.Configured)
		r.Equal(maxBasisPoints-uint64(1000*(i+1)), rates.BlockCommissionBasisPoints)
		r.Equal(maxBasisPoints-uint64(500*(i+1)), rates.EpochCommissionBasisPoints)
	}
}
