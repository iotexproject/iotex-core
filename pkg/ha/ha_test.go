// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ha

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/test/mock/mock_consensus"
)

// A failed activation is reported to the operator, not as success.
func TestHandleActivateError(t *testing.T) {
	for _, c := range []struct {
		query  string
		active bool
		err    error
		code   int
	}{
		{"true", true, nil, http.StatusOK},
		{"false", false, nil, http.StatusOK},
		{"true", true, errors.New("failed to persist the abstention"), http.StatusInternalServerError},
	} {
		ctrl := gomock.NewController(t)
		cs := mock_consensus.NewMockConsensus(ctrl)
		cs.EXPECT().Activate(c.active).Return(c.err).Times(1)
		w := httptest.NewRecorder()
		New(cs).Handle(w, httptest.NewRequest(http.MethodGet, "/ha?activate="+c.query, nil))
		require.Equal(t, c.code, w.Code, c.query)
		if c.err != nil {
			require.Contains(t, w.Body.String(), c.err.Error())
		}
		ctrl.Finish()
	}
}

type countingResponseWriter struct {
	*httptest.ResponseRecorder
	headerWrites int
}

func (c *countingResponseWriter) WriteHeader(code int) {
	c.headerWrites++
	c.ResponseRecorder.WriteHeader(code)
}

func TestHandleStatusAndValidation(t *testing.T) {
	t.Run("GET status writes header exactly once", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		cs := mock_consensus.NewMockConsensus(ctrl)
		cs.EXPECT().Active().Return(true).Times(1)

		w := &countingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		New(cs).Handle(w, httptest.NewRequest(http.MethodGet, "/ha", nil))
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, 1, w.headerWrites)
		require.Equal(t, "application/json", w.Header().Get("Content-Type"))
		require.JSONEq(t, `{"active":true}`, w.Body.String())
	})

	t.Run("invalid activate value returns 400", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		cs := mock_consensus.NewMockConsensus(ctrl)

		w := &countingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		New(cs).Handle(w, httptest.NewRequest(http.MethodGet, "/ha?activate=maybe", nil))
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Equal(t, 1, w.headerWrites)
	})
}
