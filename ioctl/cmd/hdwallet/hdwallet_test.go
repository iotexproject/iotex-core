// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package hdwallet

import (
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	hdwallet "github.com/ethereum-optimism/go-ethereum-hdwallet"
	ecrypt "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/stretchr/testify/require"
	"github.com/tyler-smith/go-bip39"
)

func Test_Hdwallet(t *testing.T) {
	require := require.New(t)

	// simulating 'hdwallet create' here
	password := "123"

	entropy, _ := bip39.NewEntropy(128)
	mnemonic, _ := bip39.NewMnemonic(entropy)

	enctxt := append([]byte(mnemonic), util.HashSHA256([]byte(mnemonic))...)
	enckey := util.HashSHA256([]byte(password))

	out, err := util.Encrypt(enctxt, enckey)
	require.NoError(err)

	// simulating 'hdwallet use' here
	enckey = util.HashSHA256([]byte(password))

	dectxt, err := util.Decrypt(out, enckey)
	require.NoError(err)

	dectxtLen := len(dectxt)
	require.True(dectxtLen > 32)

	mnemonic1, hash := dectxt[:dectxtLen-32], dectxt[dectxtLen-32:]

	require.Equal(hash, util.HashSHA256(mnemonic1))

	wallet, err := hdwallet.NewFromMnemonic(string(mnemonic))
	require.NoError(err)

	derivationPath := fmt.Sprintf("%s/0'/%d/%d", DefaultRootDerivationPath, 1, 2)

	path := hdwallet.MustParseDerivationPath(derivationPath)
	account, err := wallet.Derive(path, false)
	require.NoError(err)

	private1, err := wallet.PrivateKey(account)
	require.NoError(err)

	// simulating 'hdwallet import' here
	enctxt = append([]byte(mnemonic), util.HashSHA256([]byte(mnemonic))...)
	enckey = util.HashSHA256([]byte(password))

	_, err = util.Encrypt(enctxt, enckey)
	require.NoError(err)

	// compare import and create
	wallet, err = hdwallet.NewFromMnemonic(string(mnemonic))
	require.NoError(err)

	derivationPath = fmt.Sprintf("%s/0'/%d/%d", DefaultRootDerivationPath, 1, 2)

	path = hdwallet.MustParseDerivationPath(derivationPath)
	account, err = wallet.Derive(path, false)
	require.NoError(err)

	private2, err := wallet.PrivateKey(account)
	require.NoError(err)
	require.Equal(private1, private2)

	//test DeriveKey
	account1 := 0
	change := 1
	index := 2

	derivationPath = fmt.Sprintf("%s/%d'/%d/%d", DefaultRootDerivationPath, account1, change, index)
	path = hdwallet.MustParseDerivationPath(derivationPath)
	account, err = wallet.Derive(path, false)
	require.NoError(err)

	private3, err := wallet.PrivateKey(account)
	require.NoError(err)

	require.Equal(private2, private3)

	account1 = 123
	derivationPath = fmt.Sprintf("%s/%d'/%d/%d", DefaultRootDerivationPath, account1, change, index)
	path = hdwallet.MustParseDerivationPath(derivationPath)
	account, err = wallet.Derive(path, false)
	require.NoError(err)

	private4, err := wallet.PrivateKey(account)
	require.NoError(err)
	require.NotEqual(private2, private4)
}

func TestEncryptDecryptWithMnemonic(t *testing.T) {
	require := require.New(t)

	mnemonic := "lake stove quarter shove dry matrix hire split wide attract argue core"
	password := "123"

	enckey := util.HashSHA256([]byte(password))

	storedTxt, err := hex.DecodeString("4da6571c2897e88568cbcce59dcf9574355d718da25f2ea6f2e6847b9254fc18eacd852d282f1be7b51024fb05e70ee41bc08c0a8a07c549b0c29f185de0fb35462f98b429ebc4b79bfbcab41b795fe1e59262ae0695a4107dcc57a8bad24eb2323b2c976a9fb3dafc8788a9fccbf5b8c36e3388e458")
	require.NoError(err)

	dectxt, err := util.Decrypt(storedTxt, enckey)
	require.NoError(err)

	dectxtLen := len(dectxt)

	mnemonic1, hash := dectxt[:dectxtLen-32], dectxt[dectxtLen-32:]

	require.Equal(mnemonic, string(mnemonic1))
	require.Equal(util.HashSHA256(mnemonic1), hash)
}

func TestFixedMnemonicAndDerivationPath(t *testing.T) {
	require := require.New(t)

	mnemonic := "lake stove quarter shove dry matrix hire split wide attract argue core"
	wallet, err := hdwallet.NewFromMnemonic(mnemonic)
	require.NoError(err)

	derivationPath := "m/44'/304'/0'/1/3"

	path := hdwallet.MustParseDerivationPath(derivationPath)
	account, err := wallet.Derive(path, false)
	require.NoError(err)

	private, err := wallet.PrivateKey(account)
	require.NoError(err)
	prvKey, err := crypto.BytesToPrivateKey(ecrypt.FromECDSA(private))
	require.NoError(err)
	addr := prvKey.PublicKey().Address()
	require.NotNil(addr)

	require.Equal(addr.String(), "io13hwqt04le40puf73aa9w9zm9fq04qqn7qcjc6z")

}

func TestDeriveKeyWalletFormats(t *testing.T) {
	mnemonic, password := "lake stove quarter shove dry matrix hire split wide attract argue core", "123"
	previousWallet := config.ReadConfig.Wallet
	config.ReadConfig.Wallet = t.TempDir()
	t.Cleanup(func() { config.ReadConfig.Wallet = previousWallet })
	for _, format := range []string{"v1", "v2"} {
		t.Run(format, func(t *testing.T) {
			var data []byte
			var err error
			if format == "v1" {
				plaintext := append([]byte(mnemonic), util.HashSHA256([]byte(mnemonic))...)
				data, err = util.Encrypt(plaintext, util.HashSHA256([]byte(password)))
			} else {
				data, err = util.EncryptMnemonic(mnemonic, password)
			}
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(config.ReadConfig.Wallet, "hdwallet"), data, 0600))
			address, key, err := DeriveKey(0, 1, 3, password)
			require.NoError(t, err)
			defer key.Zero()
			require.Equal(t, "io13hwqt04le40puf73aa9w9zm9fq04qqn7qcjc6z", address)
			persisted, err := os.ReadFile(filepath.Join(config.ReadConfig.Wallet, "hdwallet"))
			require.NoError(t, err)
			recovered, legacy, err := util.DecryptMnemonic(persisted, password)
			require.NoError(t, err)
			require.False(t, legacy)
			require.Equal(t, mnemonic, recovered)
			addressAgain, keyAgain, err := DeriveKey(0, 1, 3, password)
			require.NoError(t, err)
			defer keyAgain.Zero()
			require.Equal(t, address, addressAgain)
			require.Equal(t, key.Bytes(), keyAgain.Bytes())
			_, _, err = DeriveKey(0, 1, 3, "wrong password")
			require.Error(t, err)
		})
	}
}

func TestHdwalletImportDoesNotEchoMnemonic(t *testing.T) {
	r := require.New(t)
	mnemonic := "lake stove quarter shove dry matrix hire split wide attract argue core"
	password := "s3cretPass!"

	origFile := _hdWalletConfigFile
	origReadSecret := _readSecret
	origStdout := os.Stdout
	t.Cleanup(func() {
		_hdWalletConfigFile = origFile
		_readSecret = origReadSecret
		os.Stdout = origStdout
	})

	_hdWalletConfigFile = filepath.Join(t.TempDir(), "hdwallet")

	inputs := []string{mnemonic, password, password}
	idx := 0
	_readSecret = func() (string, error) {
		if idx >= len(inputs) {
			return "", io.EOF
		}
		v := inputs[idx]
		idx++
		return v, nil
	}

	outR, outW, err := os.Pipe()
	r.NoError(err)
	os.Stdout = outW

	err = hdwalletImport()
	r.NoError(outW.Close())
	outBytes, readErr := io.ReadAll(outR)
	r.NoError(readErr)
	r.NoError(outR.Close())
	r.NoError(err)

	r.Equal(len(inputs), idx)
	r.NotContains(string(outBytes), mnemonic)
	r.Contains(string(outBytes), "HDWallet imported successfully")

	raw, err := os.ReadFile(_hdWalletConfigFile)
	r.NoError(err)
	recovered, _, err := util.DecryptMnemonic(raw, password)
	r.NoError(err)
	r.Equal(mnemonic, recovered)
}
