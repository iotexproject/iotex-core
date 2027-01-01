package actpool

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestFrameTxRelayCheckMatchesAddPolicy(t *testing.T) {
	sender := identityset.Address(1)
	sponsor := identityset.Address(2)
	for _, tc := range []struct {
		name       string
		payer      address.Address
		minPrice   string
		blacklist  []string
		priorSpend bool
		want       error
	}{
		{name: "minimum fee rate", payer: sender, minPrice: "1000000000000000000", want: action.ErrUnderpriced},
		{name: "sender blacklist", payer: sender, blacklist: []string{sender.String()}, want: action.ErrAddress},
		{name: "payer blacklist", payer: sponsor, blacklist: []string{sponsor.String()}, want: action.ErrAddress},
		{name: "preceding sender spend", payer: sender, priorSpend: true, want: action.ErrInsufficientFunds},
		{name: "sponsored after sender spend", payer: sponsor, priorSpend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			balance := big.NewInt(1_000_000_000_000_000_000)
			ctrl := gomock.NewController(t)
			sf := mock_chainmanager.NewMockStateReader(ctrl)
			sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
			sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, _ ...protocol.StateOption) (uint64, error) {
				a, ok := s.(*state.Account)
				if !ok {
					return 0, state.ErrStateNotExist
				}
				return 10, a.AddBalance(balance)
			}).AnyTimes()
			g := genesis.TestDefault()
			g.AtlanticBlockHeight = 5
			cfg := getActPoolCfg()
			cfg.MinGasPriceStr = tc.minPrice
			if cfg.MinGasPriceStr == "" {
				cfg.MinGasPriceStr = "0"
			}
			cfg.BlackList = tc.blacklist
			maxCost := big.NewInt(1_000_000_000_000_000)
			eval := &stubFrameEvaluator{payer: tc.payer, maxCost: maxCost}
			pool, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
			r.NoError(err)
			defer func() { r.NoError(pool.Stop(ctx)) }()
			ap := pool.(*actPool)
			nonce, err := ap.GetPendingNonce(sender.String())
			r.NoError(err)
			if tc.priorSpend {
				transfer := action.NewTransfer(new(big.Int).Sub(balance, big.NewInt(20_000)), identityset.Address(3).String(), nil)
				elp := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(nonce).SetGasLimit(10_000).SetGasPrice(big.NewInt(1)).SetAction(transfer).Build()
				prior, err := action.Sign(elp, identityset.PrivateKey(1))
				r.NoError(err)
				r.NoError(ap.Add(ctx, prior))
				nonce++
			}
			var target *common.Address
			if !address.Equal(sender, tc.payer) {
				eth := common.BytesToAddress(tc.payer.Bytes())
				target = &eth
			}
			tx := buildTestFrameTx(t, common.BytesToAddress(sender.Bytes()), nonce, target)
			before := ap.GetSize()
			err = ap.CheckFrameTxAcceptable(ctx, tx, tc.payer, maxCost)
			if tc.want == nil {
				r.NoError(err)
			} else {
				r.ErrorIs(err, tc.want)
			}
			r.Zero(eval.calls, "the relay rule check does not run the prefix")
			r.Equal(before, ap.GetSize())
			err = ap.Add(ctx, tx)
			if tc.want == nil {
				r.NoError(err)
			} else {
				r.ErrorIs(err, tc.want)
			}
		})
	}
}
