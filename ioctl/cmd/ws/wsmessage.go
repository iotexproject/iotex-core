package ws

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

const (
	_wsHTTPTimeout      = 15 * time.Second
	_wsMaxResponseBytes = 1 << 20 // 1 MiB
	_wsMaxRedirects     = 10
)

func buildWsMessageURL(endpoint, escapedPathSuffix string, hasToken bool) (string, error) {
	label := "w3bstream"
	if hasToken {
		label = "w3bstream (with --did-vc-token)"
	}
	u, err := util.ValidateHTTPEndpoint(endpoint, label, true)
	if err != nil {
		return "", err
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/") + escapedPathSuffix, nil
}

func wsHTTPClient(hasToken bool) *http.Client {
	label := "w3bstream"
	if hasToken {
		label = "w3bstream (with --did-vc-token)"
	}
	return util.NewHardenedHTTPClient(_wsHTTPTimeout, _wsMaxRedirects, func(raw string) error {
		_, err := util.ValidateHTTPEndpoint(raw, label, false)
		return err
	})
}

func readBoundedWsBody(r io.Reader) ([]byte, error) {
	return util.ReadBoundedBody(r, _wsMaxResponseBytes)
}

var (
	// wsMessage represents the w3bstream message command
	wsMessage = &cobra.Command{
		Use:   "message",
		Short: config.TranslateInLang(wsMessageShorts, config.UILanguage),
	}

	// wsMessageShorts w3bstream message shorts multi-lang support
	wsMessageShorts = map[config.Language]string{
		config.English: "w3bstream message operations",
		config.Chinese: "w3bstream消息操作",
	}

	_flagDIDVCTokenUsages = map[config.Language]string{
		config.English: "DID VC token",
		config.Chinese: "DID VC 令牌",
	}
)

func init() {
	wsMessage.AddCommand(wsMessageSend)
	wsMessage.AddCommand(wsMessageQuery)

	WsCmd.AddCommand(wsMessage)
}

type sendMessageReq struct {
	ProjectID      uint64 `json:"projectID"`
	ProjectVersion string `json:"projectVersion"`
	Data           string `json:"data"`
}

type sendMessageRsp struct {
	MessageID string `json:"messageID"`
}

type stateLog struct {
	State   string    `json:"state"`
	Time    time.Time `json:"time"`
	Comment string    `json:"comment"`
	Result  string    `json:"result"`
}

type queryMessageRsp struct {
	MessageID string      `json:"messageID"`
	States    []*stateLog `json:"states"`
}
