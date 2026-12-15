// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package lifecycle

import (
	"context"
	"fmt"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/test/mock/mock_lifecycle"
)

func TestLifecycle(t *testing.T) {
	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	ctx := context.Background()
	m := mock_lifecycle.NewMockStartStopper(mctrl)
	m.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	m.EXPECT().Stop(gomock.Any()).Return(nil).Times(1)

	var lc Lifecycle
	lc.Add(m)
	assert.Nil(t, lc.OnStart(ctx))
	assert.Nil(t, lc.OnStop(ctx))
}

func TestLifecycleWithError(t *testing.T) {
	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	ctx := context.Background()
	m1 := mock_lifecycle.NewMockStartStopper(mctrl)
	m1.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	m1.EXPECT().Stop(gomock.Any()).Return(nil).Times(1)

	err := errors.New("error")
	m2 := mock_lifecycle.NewMockStartStopper(mctrl)
	m2.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	m2.EXPECT().Stop(gomock.Any()).Return(err).Times(1)

	var lc Lifecycle
	lc.AddModels(m1, m2)
	assert.Nil(t, lc.OnStart(ctx))
	assert.EqualError(t, lc.OnStop(ctx), err.Error())
}

func TestStartContextLifetime(t *testing.T) {
	ctrl := gomock.NewController(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var serviceCtx context.Context
	model := mock_lifecycle.NewMockStartStopper(ctrl)
	model.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) error {
		serviceCtx = ctx
		return nil
	})
	var lc Lifecycle
	lc.Add(model)
	assert.NoError(t, lc.OnStart(ctx))
	assert.NoError(t, serviceCtx.Err())
	cancel()
	assert.ErrorIs(t, serviceCtx.Err(), context.Canceled)
}

func TestStopErrors(t *testing.T) {
	for _, sequential := range []bool{false, true} {
		t.Run(fmt.Sprint(sequential), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			firstErr, secondErr := errors.New("first"), errors.New("second")
			first := mock_lifecycle.NewMockStartStopper(ctrl)
			second := mock_lifecycle.NewMockStartStopper(ctrl)
			call1 := first.EXPECT().Stop(gomock.Any()).DoAndReturn(func(ctx context.Context) error {
				assert.NoError(t, ctx.Err())
				return firstErr
			})
			call2 := second.EXPECT().Stop(gomock.Any()).Return(secondErr)
			if sequential {
				call1.After(call2)
			}
			var lc Lifecycle
			lc.AddModels(first, second)
			var err error
			if sequential {
				err = lc.OnStopSequentially(context.Background())
			} else {
				err = lc.OnStop(context.Background())
			}
			assert.ErrorIs(t, err, firstErr)
			assert.ErrorIs(t, err, secondErr)
		})
	}
}
