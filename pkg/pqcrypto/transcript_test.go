// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTranscriptEncoding(t *testing.T) {
	msg := NewTranscript().
		Uint8(0xaa).
		Bool(false).
		Bool(true).
		Uint32(0x01020304).
		Uint64(0x1122334455667788).
		Fixed([]byte{0xde, 0xad}).
		Bytes([]byte{0xbe, 0xef}).
		Bytes(nil).
		Message()
	require.Equal(t,
		"aa0001010203041122334455667788dead00000002beef00000000",
		hex.EncodeToString(msg),
	)
}
