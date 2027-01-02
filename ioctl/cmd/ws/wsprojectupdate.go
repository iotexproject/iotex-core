package ws

import (
	"fmt"
	"math/big"

	"github.com/pkg/errors"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/ws/contracts"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

var wsProjectUpdateCmd = &cobra.Command{
	Use: "update",
	Short: config.TranslateInLang(map[config.Language]string{
		config.English: "update w3bstream project",
		config.Chinese: "更新项目",
	}, config.UILanguage),
	RunE: func(cmd *cobra.Command, args []string) error {
		out, err := updateProject(
			big.NewInt(int64(projectID.Value().(uint64))),
			projectFilePath.Value().(string),
			projectFileHash.Value().(string),
		)
		if err != nil {
			return handleCommandError(err)
		}
		output.PrintResult("project updated")
		output.PrintResult(output.JSONString(out))
		return nil
	},
}

func init() {
	projectID.RegisterCommand(wsProjectUpdateCmd)
	projectID.MarkFlagRequired(wsProjectUpdateCmd)
	projectFilePath.RegisterCommand(wsProjectUpdateCmd)
	projectFilePath.MarkFlagRequired(wsProjectUpdateCmd)
	projectFileHash.RegisterCommand(wsProjectUpdateCmd)

	wsProject.AddCommand(wsProjectUpdateCmd)
}

func updateProject(projectID *big.Int, filename, hashstr string) (any, error) {
	endpoint := wsIPFSEndpoint()
	if !AssumeYes {
		confirmed, err := output.Confirm(fmt.Sprintf(
			"Upload project file to IPFS and update project:\n  projectID: %s\n  file: %s\n  ipfsEndpoint: %s\nPlease confirm your action.\n",
			projectID.String(), filename, endpoint,
		))
		if err != nil {
			return nil, output.NewError(output.InputError, "use -y flag to skip confirmation", err)
		}
		if !confirmed {
			return nil, ErrUserCancelled
		}
	}

	uri, hashval, err := uploadToIPFS(endpoint, filename, hashstr)
	if err != nil {
		return nil, errors.Wrap(err, "failed to upload project file to ipfs")
	}

	caller, err := NewContractCaller(projectStoreABI, config.ReadConfig.WsProjectStoreContract)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create contract caller")
	}
	// Already confirmed before uploading to IPFS; avoid prompting a second time.
	caller.SetAssumeYes(true)

	result := NewContractResult(&projectStoreABI, eventProjectConfigUpdated, new(contracts.W3bstreamProjectProjectConfigUpdated))
	_, err = caller.CallAndRetrieveResult(funcUpdateProjectConfig, []any{projectID, uri, hashval}, result)
	if err != nil {
		return nil, handleCallError(err, "failed to update project config")
	}

	_v, err := result.Result()
	if err != nil {
		return nil, err
	}
	v := _v.(*contracts.W3bstreamProjectProjectConfigUpdated)
	return queryProject(v.ProjectId)
}
