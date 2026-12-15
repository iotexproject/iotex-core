// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
)

type initializationProtocol struct {
	protocol.Protocol
	start  func(protocol.StateReader) error
	create func(protocol.StateManager) error
}

func (p *initializationProtocol) Start(_ context.Context, sr protocol.StateReader) (protocol.View, error) {
	return nil, p.start(sr)
}

func (p *initializationProtocol) CreateGenesisStates(_ context.Context, sm protocol.StateManager) error {
	return p.create(sm)
}

func TestStateDBInitializationRetry(t *testing.T) {
	for _, stage := range []string{"start", "genesis"} {
		t.Run(stage, func(t *testing.T) {
			kv := db.NewMemKVStore()
			registry := protocol.NewRegistry()
			failure := errors.New("initialization error")
			fail := true
			starts, creates := 0, 0
			p := &initializationProtocol{}
			p.start = func(sr protocol.StateReader) error {
				starts++
				h, err := sr.Height()
				require.NoError(t, err)
				require.Zero(t, h)
				_, err = kv.Get(AccountKVNamespace, []byte(CurrentHeightKey))
				require.ErrorIs(t, err, db.ErrNotExist)
				if fail && stage == "start" {
					return failure
				}
				return nil
			}
			p.create = func(sm protocol.StateManager) error {
				creates++
				if fail {
					return failure
				}
				return nil
			}
			require.NoError(t, registry.Register("initialization", p))
			f, err := NewStateDB(DefaultConfig, kv, RegistryStateDBOption(registry))
			require.NoError(t, err)
			ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
			require.ErrorIs(t, f.Start(ctx), failure)
			_, err = kv.Get(AccountKVNamespace, []byte(CurrentHeightKey))
			require.ErrorIs(t, err, db.ErrNotExist)
			fail = false
			require.NoError(t, f.Start(ctx))
			defer func() { require.NoError(t, f.Stop(ctx)) }()
			h, err := f.(*stateDB).dao.getHeight()
			require.NoError(t, err)
			require.Zero(t, h)
			require.Equal(t, 2, starts)
			wantCreates := 1
			if stage == "genesis" {
				wantCreates = 2
			}
			require.Equal(t, wantCreates, creates)
		})
	}
}
