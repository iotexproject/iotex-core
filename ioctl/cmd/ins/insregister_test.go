// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ins

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/sha3"
)

func TestGenerateRegisterSecret(t *testing.T) {
	r := require.New(t)
	s1, err := generateRegisterSecret()
	r.NoError(err)
	s2, err := generateRegisterSecret()
	r.NoError(err)
	r.NotEqual([32]byte{}, s1)
	r.NotEqual(s1, s2)

	sha := sha3.NewLegacyKeccak256()
	sha.Write([]byte("secret"))
	var hardcoded [32]byte
	copy(hardcoded[:], sha.Sum(nil))
	r.NotEqual(hardcoded, s1)
}

func TestParseINSAddress(t *testing.T) {
	r := require.New(t)

	ethAddr, ioAddr, err := parseINSAddress("0xc7F43FaB2ca353d29cE0DA04851aB74f45B09593")
	r.NoError(err)
	r.Equal("0xc7F43FaB2ca353d29cE0DA04851aB74f45B09593", ethAddr.Hex())
	r.Equal("io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng", ioAddr.String())

	ethAddr2, ioAddr2, err := parseINSAddress("io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng")
	r.NoError(err)
	r.Equal(ethAddr, ethAddr2)
	r.Equal(ioAddr.String(), ioAddr2.String())

	for _, bad := range []string{"", "not-an-address", "0x1234", "io1invalid"} {
		_, _, err := parseINSAddress(bad)
		r.Error(err, bad)
	}
}

func TestUnpackRentPrice(t *testing.T) {
	r := require.New(t)
	cABI, err := abi.JSON(strings.NewReader(controllerABI))
	r.NoError(err)

	type priceOut struct {
		Base    *big.Int
		Premium *big.Int
	}
	encoded, err := cABI.Methods["rentPrice"].Outputs.Pack(priceOut{
		Base:    big.NewInt(1000),
		Premium: big.NewInt(250),
	})
	r.NoError(err)
	hexEncoded := hex.EncodeToString(encoded)

	got, err := unpackRentPrice(cABI, hexEncoded)
	r.NoError(err)
	r.Equal(0, big.NewInt(1250).Cmp(got))

	got, err = unpackRentPrice(cABI, "0x"+hexEncoded)
	r.NoError(err)
	r.Equal(0, big.NewInt(1250).Cmp(got))

	for _, bad := range []string{"", "abcd", "zzzz", hexEncoded[:30]} {
		r.NotPanics(func() {
			_, err := unpackRentPrice(cABI, bad)
			r.Error(err, bad)
		})
	}
}
