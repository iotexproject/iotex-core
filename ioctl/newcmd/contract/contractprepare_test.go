// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_ioctlclient"
)

func TestNewContractPrepareCmd(t *testing.T) {
	skipWithoutSolc(t)
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mock_ioctlclient.NewMockClient(ctrl)
	client.EXPECT().SelectTranslation(gomock.Any()).Return("contract", config.English)

	t.Run("prepare contract", func(t *testing.T) {
		cmd := NewContractPrepareCmd(client)
		result, err := util.ExecuteCmd(cmd)
		require.NoError(err)
		require.Equal("Solidity compiler is ready now.\n", result)
	})
}

func TestContractPrepareRequiresConfirmation(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	t.Run("declined skips execute", func(t *testing.T) {
		client := mock_ioctlclient.NewMockClient(ctrl)
		client.EXPECT().SelectTranslation(gomock.Any()).Return("quit", config.English).Times(3)
		client.EXPECT().AskToConfirm(gomock.Any()).Return(false, nil).Times(1)

		cmd := NewContractPrepareCmd(client)
		result, err := util.ExecuteCmd(cmd)
		require.NoError(t, err)
		require.Contains(t, result, "quit")
	})

	t.Run("confirmed invokes execute", func(t *testing.T) {
		client := mock_ioctlclient.NewMockClient(ctrl)
		client.EXPECT().SelectTranslation(gomock.Any()).Return("prepare", config.English).Times(3)
		client.EXPECT().AskToConfirm(gomock.Any()).Return(true, nil).Times(1)
		client.EXPECT().Execute(gomock.Any()).Return(nil).Times(1)

		cmd := NewContractPrepareCmd(client)
		_, err := util.ExecuteCmd(cmd)
		require.Error(t, err)
		require.Contains(t, err.Error(), "solidity compiler not ready")
	})
}
