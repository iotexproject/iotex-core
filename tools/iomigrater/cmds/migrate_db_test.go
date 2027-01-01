// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

type fakeMigrationDAO struct {
	startErr   error
	stopErr    error
	getHashErr error
	getBlkErr  error
	putBlkErr  error

	started int
	stopped int
	putCnt  int
}

func (f *fakeMigrationDAO) Start(context.Context) error {
	f.started++
	return f.startErr
}

func (f *fakeMigrationDAO) Stop(context.Context) error {
	f.stopped++
	return f.stopErr
}

func (f *fakeMigrationDAO) GetBlockHash(uint64) (hash.Hash256, error) {
	return hash.ZeroHash256, f.getHashErr
}

func (f *fakeMigrationDAO) GetBlock(hash.Hash256) (*block.Block, error) {
	if f.getBlkErr != nil {
		return nil, f.getBlkErr
	}
	return &block.Block{}, nil
}

func (f *fakeMigrationDAO) PutBlock(context.Context, *block.Block) error {
	f.putCnt++
	return f.putBlkErr
}

func TestMigrateWithDAOs(t *testing.T) {
	ctx := context.Background()

	t.Run("oldDAO start failure does not call stop", func(t *testing.T) {
		r := require.New(t)
		startErr := errors.New("old start boom")
		oldDAO := &fakeMigrationDAO{startErr: startErr}
		newDAO := &fakeMigrationDAO{}

		err := migrateWithDAOs(ctx, oldDAO, newDAO, 2)
		r.ErrorIs(err, startErr)
		r.Equal(1, oldDAO.started)
		r.Equal(0, oldDAO.stopped)
		r.Equal(0, newDAO.started)
		r.Equal(0, newDAO.stopped)
	})

	t.Run("newDAO start failure stops oldDAO and joins stop error", func(t *testing.T) {
		r := require.New(t)
		startErr := errors.New("new start boom")
		oldStopErr := errors.New("old stop boom")
		oldDAO := &fakeMigrationDAO{stopErr: oldStopErr}
		newDAO := &fakeMigrationDAO{startErr: startErr}

		err := migrateWithDAOs(ctx, oldDAO, newDAO, 2)
		r.ErrorIs(err, startErr)
		r.ErrorIs(err, oldStopErr)
		r.Equal(1, oldDAO.stopped)
		r.Equal(0, newDAO.stopped)
	})

	t.Run("migration error is not overwritten when stop returns nil", func(t *testing.T) {
		r := require.New(t)
		putErr := errors.New("put block boom")
		oldDAO := &fakeMigrationDAO{}
		newDAO := &fakeMigrationDAO{putBlkErr: putErr}

		err := migrateWithDAOs(ctx, oldDAO, newDAO, 2)
		r.ErrorIs(err, putErr)
		r.Equal(1, oldDAO.stopped)
		r.Equal(1, newDAO.stopped)
	})

	t.Run("oldDAO stop error is not overwritten when newDAO stop returns nil", func(t *testing.T) {
		r := require.New(t)
		oldStopErr := errors.New("old stop fail")
		oldDAO := &fakeMigrationDAO{stopErr: oldStopErr}
		newDAO := &fakeMigrationDAO{}

		err := migrateWithDAOs(ctx, oldDAO, newDAO, 2)
		r.ErrorIs(err, oldStopErr)
		r.Equal(2, newDAO.putCnt)
		r.Equal(1, oldDAO.stopped)
		r.Equal(1, newDAO.stopped)
	})

	t.Run("migration and stop errors are joined", func(t *testing.T) {
		r := require.New(t)
		getErr := errors.New("get block boom")
		oldStopErr := errors.New("old stop fail")
		newStopErr := errors.New("new stop fail")
		oldDAO := &fakeMigrationDAO{getBlkErr: getErr, stopErr: oldStopErr}
		newDAO := &fakeMigrationDAO{stopErr: newStopErr}

		err := migrateWithDAOs(ctx, oldDAO, newDAO, 1)
		r.ErrorIs(err, getErr)
		r.ErrorIs(err, oldStopErr)
		r.ErrorIs(err, newStopErr)
	})
}
