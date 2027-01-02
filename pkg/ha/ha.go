// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ha

import (
	"encoding/json"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// Controller controls the node high availability status
type Controller struct {
	c consensus.Consensus
}

// New constructs a HA controller instance
func New(c consensus.Consensus) *Controller {
	return &Controller{
		c: c,
	}
}

// Handle handles admin request
func (ha *Controller) Handle(w http.ResponseWriter, r *http.Request) {
	val := strings.ToLower(r.URL.Query().Get("activate"))
	switch val {
	case "true", "false":
		active := val == "true"
		if active {
			log.S().Info("Set the node to active mode")
		} else {
			log.S().Info("Set the node to stand-by mode")
		}
		if err := ha.c.Activate(active); err != nil {
			// the node stays as it was; the operator can retry
			log.L().Error("failed to change the node's active mode", zap.Bool("active", active), zap.Error(err))
			http.Error(w, "failed to change the node's active mode: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case "":
		type payload struct {
			Active bool `json:"active"`
		}
		body, err := json.Marshal(&payload{Active: ha.c.Active()})
		if err != nil {
			http.Error(w, "failed to encode active status", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(append(body, '\n'))
	default:
		http.Error(w, "invalid activate parameter: expected true or false", http.StatusBadRequest)
	}
}
