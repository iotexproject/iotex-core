// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
)

func TestApplyConsumesEachRecordOnce(t *testing.T) {
	hashBytes, err := hex.DecodeString("aa11")
	require.NoError(t, err)

	mkLogs := func() *iotextypes.TransactionLogs {
		return &iotextypes.TransactionLogs{
			Logs: []*iotextypes.TransactionLog{{
				ActionHash: hashBytes,
				Transactions: []*iotextypes.TransactionLog_Transaction{
					{Type: iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER, Sender: "s1", Recipient: "r1", Amount: "100"},
					{Type: iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER, Sender: "s1", Recipient: "r1", Amount: "100"},
				},
			}},
		}
	}

	recs := []patchRec{
		{actHash: "aa11", sender: "s1", recipient: "r1", amountRau: "100", newRau: "50"},
		{actHash: "bb22", sender: "s2", recipient: "r2", amountRau: "200", newRau: "75"},
	}

	t.Run("strip mode matches only once for one matching CSV row", func(t *testing.T) {
		out, matched := apply(mkLogs(), recs, false)
		require.Equal(t, 1, matched)
		require.Equal(t, 1, countTx(out))
	})

	t.Run("correct mode rewrites only once and preserves second duplicate log", func(t *testing.T) {
		in := mkLogs()
		out, matched := apply(in, recs, true)
		require.Equal(t, 1, matched)
		require.Equal(t, 2, countTx(out))
		txs := out.GetLogs()[0].GetTransactions()
		require.Equal(t, "50", txs[0].GetAmount())
		require.Equal(t, "100", txs[1].GetAmount())
		// Input should not be mutated in place.
		require.Equal(t, "100", in.GetLogs()[0].GetTransactions()[0].GetAmount())
	})
}

func TestReadCSVRejectsNegativeAmounts(t *testing.T) {
	tests := []struct {
		name    string
		correct bool
		content string
		wantErr bool
	}{
		{"valid strip", false, "block_height,tx_hash,sender,recipient,amount_IOTX\n10,0xaa,s,r,5\n", false},
		{"negative strip", false, "block_height,tx_hash,sender,recipient,amount_IOTX\n10,0xaa,s,r,-5\n", true},
		{"valid correct", true, "block_height,tx_hash,sender,recipient,wrong,correct\n10,0xaa,s,r,100,50\n", false},
		{"negative wrong amount", true, "block_height,tx_hash,sender,recipient,wrong,correct\n10,0xaa,s,r,-1,50\n", true},
		{"negative correct amount", true, "block_height,tx_hash,sender,recipient,wrong,correct\n10,0xaa,s,r,100,-1\n", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "in.csv")
			require.NoError(t, os.WriteFile(p, []byte(tc.content), 0600))
			recs, err := readCSV(p, tc.correct)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, recs, 1)
		})
	}
}
