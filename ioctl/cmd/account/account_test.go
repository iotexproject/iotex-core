// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package account

import (
	"crypto/ecdsa"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
)

func TestAccount(t *testing.T) {
	r := require.New(t)

	testWallet := t.TempDir()
	config.ReadConfig.Wallet = testWallet

	ks := keystore.NewKeyStore(config.ReadConfig.Wallet, keystore.StandardScryptN, keystore.StandardScryptP)
	r.NotNil(ks)

	// create accounts
	nonce := strconv.FormatInt(rand.Int63(), 10)
	passwd := "3dj,<>@@SF{}rj0ZF#" + nonce

	account, err := ks.NewAccount(passwd)
	r.NoError(err)
	addr, err := address.FromBytes(account.Address.Bytes())
	r.NoError(err)
	r.True(IsSignerExist(addr.String()))

	CryptoSm2 = true
	account2, err := crypto.GenerateKeySm2()
	r.NoError(err)
	r.NotNil(account2)
	addr2 := account2.PublicKey().Address()
	r.NotNil(addr2)
	r.False(IsSignerExist(addr2.String()))
	_, err = keyStoreAccountToPrivateKey(addr2.String(), passwd)
	r.Contains(err.Error(), "does not match all local keys")
	filePath := sm2KeyPath(addr2)
	addrString, err := storeKey(account2.HexString(), config.ReadConfig.Wallet, passwd)
	r.NoError(err)
	r.Equal(addr2.String(), addrString)
	r.True(IsSignerExist(addr2.String()))
	path, err := findSm2PemFile(addr2)
	r.NoError(err)
	r.Equal(filePath, path)

	accounts, err := listSm2Account()
	r.NoError(err)
	r.Equal(1, len(accounts))
	r.Equal(addr2.String(), accounts[0])

	// test keystore conversion and signing
	CryptoSm2 = false
	prvKey, err := keyStoreAccountToPrivateKey(addr.String(), passwd)
	r.NoError(err)
	msg := hash.Hash256b([]byte(nonce))
	sig, err := prvKey.Sign(msg[:])
	r.NoError(err)
	r.True(prvKey.PublicKey().Verify(msg[:], sig))

	CryptoSm2 = true
	prvKey2, err := keyStoreAccountToPrivateKey(addr2.String(), passwd)
	r.NoError(err)
	msg2 := hash.Hash256b([]byte(nonce))
	sig2, err := prvKey2.Sign(msg2[:])
	r.NoError(err)
	r.True(prvKey2.PublicKey().Verify(msg2[:], sig2))

	// test import existing key
	sk, err := crypto.GenerateKey()
	r.NoError(err)
	p256k1, ok := sk.EcdsaPrivateKey().(*ecdsa.PrivateKey)
	r.Equal(true, ok)
	account, err = ks.ImportECDSA(p256k1, passwd)
	r.NoError(err)
	r.Equal(sk.PublicKey().Hash(), account.Address.Bytes())
}

func TestSignShortMessage(t *testing.T) {
	r := require.New(t)
	origWallet := config.ReadConfig.Wallet
	origSm2 := CryptoSm2
	t.Cleanup(func() {
		config.ReadConfig.Wallet = origWallet
		CryptoSm2 = origSm2
	})

	config.ReadConfig.Wallet = t.TempDir()
	CryptoSm2 = false
	ks := keystore.NewKeyStore(config.ReadConfig.Wallet, keystore.StandardScryptN, keystore.StandardScryptP)
	acc, err := ks.NewAccount("pass123")
	r.NoError(err)
	addr, err := address.FromBytes(acc.Address.Bytes())
	r.NoError(err)

	// Short messages (< 2 bytes) must not panic.
	r.NotPanics(func() {
		sig, err := Sign(addr.String(), "pass123", "")
		r.NoError(err)
		r.NotEmpty(sig)
	})
	r.NotPanics(func() {
		_, err := Sign(addr.String(), "pass123", "a")
		r.Error(err) // odd-length hex returns error cleanly instead of panicking
	})

	sig1, err := Sign(addr.String(), "pass123", "0x1234")
	r.NoError(err)
	sig2, err := Sign(addr.String(), "pass123", "1234")
	r.NoError(err)
	r.Equal(sig1, sig2)
}

func TestUpdateSm2PemPasswordAtomic(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	pemPath := filepath.Join(dir, "sm2.pem")

	sk, err := crypto.GenerateKeySm2()
	r.NoError(err)
	defer sk.Zero()

	r.NoError(crypto.WritePrivateKeyToPem(pemPath, sk.(*crypto.P256sm2PrvKey), "old-pass"))

	// Empty new password must be rejected and leave existing key intact.
	r.Error(updateSm2PemPasswordAtomic(pemPath, "old-pass", ""))
	gotKey, err := crypto.ReadPrivateKeyFromPem(pemPath, "old-pass")
	r.NoError(err)
	r.Equal(sk.Bytes(), gotKey.Bytes())
	gotKey.Zero()

	// Wrong current password must fail without corrupting PEM.
	r.Error(updateSm2PemPasswordAtomic(pemPath, "wrong-pass", "new-pass"))

	// Valid update writes atomically with 0600 permissions.
	r.NoError(updateSm2PemPasswordAtomic(pemPath, "old-pass", "new-pass"))
	fi, err := os.Stat(pemPath)
	r.NoError(err)
	r.Equal(os.FileMode(0600), fi.Mode().Perm())

	updatedKey, err := crypto.ReadPrivateKeyFromPem(pemPath, "new-pass")
	r.NoError(err)
	r.Equal(sk.Bytes(), updatedKey.Bytes())
	updatedKey.Zero()
}
