// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package qsb is the wallet side of IIP-65 quantum-safe staking buckets for
// ioctl: the encrypted shelter guard wallet (a dedicated BIP-39 mnemonic under
// QSB-KDF-v1, IIP-65 §12), request files for offline signing (Scenario 1 and
// Scenario 2 expiring 2-of-2 co-signers), signing, verification and summaries.
package qsb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/tyler-smith/go-bip39"
	"golang.org/x/text/unicode/norm"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// Wallet file envelope.
const (
	WalletType    = "iotex-qsb-guard-wallet"
	WalletVersion = 1
)

// DefaultWords is the default mnemonic length of a new guard wallet (IIP-65 §12.2).
const DefaultWords = 24

var (
	// ErrWrongPassword is returned when the wallet password does not decrypt the wallet.
	ErrWrongPassword = errors.New("wrong guard wallet password")
	// ErrWrongPassphrase is returned when the BIP-39 passphrase does not
	// reproduce the key the wallet was created with.
	ErrWrongPassphrase = errors.New("wrong BIP-39 passphrase")
)

// scrypt parameters of new guard wallets; tests lower them.
var scryptN, scryptP = keystore.StandardScryptN, keystore.StandardScryptP

// walletPayload is the plaintext of a guard wallet. The BIP-39 passphrase is
// never stored; Check, the first 8 bytes of SHA-256 of the vaultIndex-0 key-0
// public key, detects a wrong passphrase.
type walletPayload struct {
	Mnemonic      string `json:"mnemonic"`
	HasPassphrase bool   `json:"hasPassphrase"`
	Check         string `json:"check"`
}

type walletFile struct {
	Type    string              `json:"type"`
	Version int                 `json:"version"`
	Crypto  keystore.CryptoJSON `json:"crypto"`
}

// Wallet is a decrypted guard wallet. Unlock it to derive keys.
type Wallet struct {
	Mnemonic      string
	HasPassphrase bool
	check         []byte
}

// NewMnemonic returns a new random BIP-39 mnemonic of 12, 15, 18, 21 or 24 words.
func NewMnemonic(words int) (string, error) {
	if words < 12 || words > 24 || words%3 != 0 {
		return "", fmt.Errorf("mnemonic must have 12, 15, 18, 21 or 24 words, got %d", words)
	}
	entropy, err := bip39.NewEntropy(words * 32 / 3)
	if err != nil {
		return "", err
	}
	return bip39.NewMnemonic(entropy)
}

// NormalizeMnemonic returns m in NFKD with words separated by single spaces.
func NormalizeMnemonic(m string) string {
	return strings.Join(strings.Fields(norm.NFKD.String(m)), " ")
}

// Seed returns the 64-byte BIP-39 seed of mnemonic and passphrase, both NFKD
// normalized as BIP-39 requires. The mnemonic's checksum is verified.
func Seed(mnemonic, passphrase string) ([]byte, error) {
	m := NormalizeMnemonic(mnemonic)
	seed, err := bip39.NewSeedWithErrorChecking(m, norm.NFKD.String(passphrase))
	if err != nil {
		return nil, fmt.Errorf("invalid mnemonic: %w", err)
	}
	return seed, nil
}

// checkValue identifies the seed without revealing a usable key.
func checkValue(seed []byte) ([]byte, error) {
	k, err := signer.DeriveQSBKey(seed, 0, 0)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	h := sha256.Sum256(k.PublicKey().Bytes())
	return h[:8], nil
}

// EncryptWallet encrypts mnemonic under password (scrypt, keystore v3 cipher
// and MAC). passphrase is the BIP-39 passphrase; it is not stored, only a
// check value derived from the seed it produces.
func EncryptWallet(mnemonic, passphrase, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("guard wallet password must not be empty")
	}
	seed, err := Seed(mnemonic, passphrase)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	check, err := checkValue(seed)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(walletPayload{
		Mnemonic:      NormalizeMnemonic(mnemonic),
		HasPassphrase: passphrase != "",
		Check:         hex.EncodeToString(check),
	})
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	c, err := keystore.EncryptDataV3(plain, []byte(password), scryptN, scryptP)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(walletFile{Type: WalletType, Version: WalletVersion, Crypto: c}, "", "  ")
}

// DecryptWallet decrypts a guard wallet written by EncryptWallet.
func DecryptWallet(data []byte, password string) (*Wallet, error) {
	var f walletFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("not a guard wallet: %w", err)
	}
	if f.Type != WalletType || f.Version != WalletVersion {
		return nil, fmt.Errorf("not a guard wallet (type %q, version %d)", f.Type, f.Version)
	}
	plain, err := keystore.DecryptDataV3(f.Crypto, password)
	if err != nil {
		if errors.Is(err, keystore.ErrDecrypt) {
			return nil, ErrWrongPassword
		}
		return nil, err
	}
	defer clear(plain)
	var p walletPayload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, fmt.Errorf("corrupt guard wallet: %w", err)
	}
	check, err := hex.DecodeString(p.Check)
	if err != nil || len(check) != 8 {
		return nil, errors.New("corrupt guard wallet: bad check value")
	}
	if !bip39.IsMnemonicValid(p.Mnemonic) {
		return nil, errors.New("corrupt guard wallet: invalid mnemonic")
	}
	return &Wallet{Mnemonic: p.Mnemonic, HasPassphrase: p.HasPassphrase, check: check}, nil
}

// Unlock derives the seed with passphrase, checks it against the wallet, and
// returns a keyring for QSB-KDF-v1 vaultIndex.
func (w *Wallet) Unlock(passphrase string, vaultIndex uint32) (*Keyring, error) {
	if !w.HasPassphrase && passphrase != "" {
		return nil, ErrWrongPassphrase
	}
	seed, err := Seed(w.Mnemonic, passphrase)
	if err != nil {
		return nil, err
	}
	check, err := checkValue(seed)
	if err != nil {
		clear(seed)
		return nil, err
	}
	if !bytes.Equal(check, w.check) {
		clear(seed)
		return nil, ErrWrongPassphrase
	}
	return &Keyring{seed: seed, vaultIndex: vaultIndex}, nil
}

// Keyring derives the guard keys of one QSB-KDF-v1 vaultIndex (IIP-65 §12.1).
type Keyring struct {
	seed       []byte
	vaultIndex uint32
}

// NewKeyring returns a keyring over a BIP-39 seed.
func NewKeyring(seed []byte, vaultIndex uint32) *Keyring {
	return &Keyring{seed: bytes.Clone(seed), vaultIndex: vaultIndex}
}

// VaultIndex returns the QSB-KDF-v1 vaultIndex parameter of k.
func (k *Keyring) VaultIndex() uint32 { return k.vaultIndex }

// Key returns the guard key at keyIndex.
func (k *Keyring) Key(keyIndex uint32) (*signer.PrivateKey, error) {
	if k.seed == nil {
		return nil, errors.New("keyring is closed")
	}
	return signer.DeriveQSBKey(k.seed, k.vaultIndex, keyIndex)
}

// FindWorkers is the number of goroutines Find derives keys with.
var FindWorkers = runtime.NumCPU()

// Find scans key indices first..last for the key whose public key is pub.
// Keys are derived in parallel. It returns false if none matches.
func (k *Keyring) Find(ctx context.Context, pub *signer.PublicKey, first, last uint32) (uint32, bool, error) {
	if pub == nil || first > last {
		return 0, false, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		next    = uint64(first)
		found   atomic.Bool
		index   uint32
		mu      sync.Mutex
		firstEr error
		wg      sync.WaitGroup
	)
	workers := FindWorkers
	if n := uint64(last) - uint64(first) + 1; uint64(workers) > n {
		workers = int(n)
	}
	if workers < 1 {
		workers = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := atomic.AddUint64(&next, 1) - 1
				if i > uint64(last) || i > math.MaxUint32 {
					return
				}
				key, err := k.Key(uint32(i))
				var matched bool
				if err == nil {
					matched = key.PublicKey().Equal(pub)
					key.Close()
				}
				mu.Lock()
				switch {
				case err != nil:
					if firstEr == nil {
						firstEr = err
					}
					cancel()
				case matched:
					if !found.Load() || uint32(i) < index {
						index = uint32(i)
					}
					found.Store(true)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstEr != nil {
		return 0, false, firstEr
	}
	if found.Load() {
		return index, true, nil
	}
	return 0, false, ctx.Err()
}

// Zero overwrites the seed. The keyring cannot be used afterwards.
func (k *Keyring) Zero() {
	clear(k.seed)
	k.seed = nil
}
