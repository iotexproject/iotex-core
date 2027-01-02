// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package ioctl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

func TestStop(t *testing.T) {
	r := require.New(t)
	c := NewClient(config.Config{}, "", EnableCryptoSm2())
	c.SetEndpointWithFlag(func(p *string, _ string, _ string, _ string) {
		*p = "127.0.0.1:14014"
	})
	c.SetInsecureWithFlag(func(p *bool, _ string, _ bool, _ string) {
		*p = true
	})
	_, err := c.APIServiceClient()
	r.NoError(err)
	err = c.Stop(context.Background())
	r.NoError(err)
}

func TestAskToConfirm(t *testing.T) {
	r := require.New(t)
	c := NewClient(config.Config{}, "")
	defer c.Stop(context.Background())
	confirmed, err := c.AskToConfirm("test")
	// no input
	r.Equal("EOF", err.Error())
	r.False(confirmed)
}

func TestAPIServiceClient(t *testing.T) {
	r := require.New(t)
	c := NewClient(config.Config{}, "")
	defer c.Stop(context.Background())

	apiServiceClient, err := c.APIServiceClient()
	r.Contains(err.Error(), `use "ioctl config set endpoint" to config endpoint first`)
	r.Nil(apiServiceClient)

	c.SetEndpointWithFlag(func(p *string, _ string, _ string, _ string) {
		*p = "127.0.0.1:14011"
	})
	c.SetInsecureWithFlag(func(p *bool, _ string, _ bool, _ string) {
		*p = true
	})
	apiServiceClient, err = c.APIServiceClient()
	r.NoError(err)
	r.NotNil(apiServiceClient)

	c.SetEndpointWithFlag(func(p *string, _ string, _ string, _ string) {
		*p = "127.0.0.1:14014"
	})
	c.SetInsecureWithFlag(func(p *bool, _ string, _ bool, _ string) {
		*p = false
	})
	apiServiceClient, err = c.APIServiceClient()
	r.NoError(err)
	r.NotNil(apiServiceClient)
}

func TestGetAddress(t *testing.T) {
	type Data struct {
		cfg    config.Config
		in     string
		out    string
		errMsg string
	}

	tests := []Data{
		{
			config.Config{
				Aliases:        map[string]string{"": ""},
				DefaultAccount: config.Context{AddressOrAlias: "abcdef"},
			}, "abcdef", "", "cannot find address from",
		},

		{
			config.Config{
				Aliases: map[string]string{
					"000io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
				},
				DefaultAccount: config.Context{AddressOrAlias: "000io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7"},
			}, "000io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7", "", "invalid IoTeX address",
		},

		{
			config.Config{
				Aliases: map[string]string{
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
				},
				DefaultAccount: config.Context{AddressOrAlias: ""},
			}, "", "", `use "ioctl config set defaultacc ADDRESS|ALIAS" to config default account first`,
		},

		{
			config.Config{
				Aliases: map[string]string{
					"abcdef": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r",
					"bbb":    "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
				},
				DefaultAccount: config.Context{AddressOrAlias: ""},
			}, "abcdef", "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r", "",
		},

		{
			config.Config{
				Aliases: map[string]string{
					"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hccc",
					"abc": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95aabc",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
				},
				DefaultAccount: config.Context{AddressOrAlias: "abc"},
			}, "abc", "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95aabc", "",
		},
	}

	for _, test := range tests {
		r := require.New(t)
		configFilePath := writeTempConfig(t, &test.cfg)
		cfgload := loadTempConfig(t, configFilePath)
		r.Equal(test.cfg, cfgload)

		c := NewClient(cfgload, configFilePath)
		out, err := c.AddressWithDefaultIfNotExist(test.in)
		if err != nil {
			r.Contains(err.Error(), test.errMsg)
		}
		r.Equal(test.out, out)
	}
}

func TestNewKeyStore(t *testing.T) {
	r := require.New(t)
	testWallet := t.TempDir()

	c := NewClient(config.Config{
		Wallet: testWallet,
	}, testWallet+"/config.default")
	defer c.Stop(context.Background())

	ks := c.NewKeyStore()
	acc, err := ks.NewAccount("test")
	r.NoError(err)
	_, err = os.Stat(acc.URL.Path)
	r.NoError(err)
	r.True(strings.HasPrefix(acc.URL.Path, testWallet))
	r.True(ks.HasAddress(acc.Address))
}

func TestAliasMap(t *testing.T) {
	r := require.New(t)
	cfg := config.Config{
		Aliases: map[string]string{
			"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
			"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
			"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hccc",
		},
	}

	configFilePath := writeTempConfig(t, &cfg)
	cfgload := loadTempConfig(t, configFilePath)
	r.Equal(cfg, cfgload)

	exprAliases := map[string]string{
		"io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa": "aaa",
		"io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb": "bbb",
		"io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hccc": "ccc",
	}
	c := NewClient(cfgload, configFilePath)
	defer c.Stop(context.Background())
	result := c.AliasMap()
	r.Equal(exprAliases, result)
}

func TestAlias(t *testing.T) {
	r := require.New(t)
	cfg := config.Config{
		Aliases: map[string]string{
			"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r",
			"bbb": "io187evpmjdankjh0g5dfz83w2z3p23ljhn4s9jw7",
		},
	}
	configFilePath := writeTempConfig(t, &cfg)
	cfgload := loadTempConfig(t, configFilePath)
	r.Equal(cfg, cfgload)

	c := NewClient(cfgload, configFilePath)
	defer c.Stop(context.Background())
	for alias, addr := range cfg.Aliases {
		result, err := c.Alias(addr)
		r.NoError(err)
		r.Equal(alias, result)
	}
}

func TestSetAlias(t *testing.T) {
	type Data struct {
		cfg   config.Config
		alias string
		addr  string
	}
	tests := []Data{
		{
			config.Config{
				Endpoint:      "127.1.1.1:1234",
				SecureConnect: true,
				Aliases: map[string]string{
					"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trcccccccccc",
				},
				DefaultAccount: config.Context{AddressOrAlias: "ddd"},
			},
			"ddd",
			"io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
		},
		{
			config.Config{
				Endpoint:      "127.1.1.1:1234",
				SecureConnect: true,
				Aliases: map[string]string{
					"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
					"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hccc",
				},
				DefaultAccount: config.Context{AddressOrAlias: "ddd"},
			},
			"ddd",
			"io1cjh35tq9k8fu0gqcsat4px7yr8trhddddddddd",
		},
		{
			config.Config{
				Aliases: map[string]string{
					"": "",
				},
				DefaultAccount: config.Context{AddressOrAlias: ""},
			},
			"ddd",
			"",
		},
		{
			config.Config{
				Aliases: map[string]string{
					"eee": "",
				},
				DefaultAccount: config.Context{AddressOrAlias: ""},
			},
			"",
			"",
		},
		{
			config.Config{
				Aliases: map[string]string{
					"": "io1cjh35tq9k8fu0gqcsat4px7yr8trhddddddddd",
				},
				DefaultAccount: config.Context{AddressOrAlias: ""},
			},
			"ddd",
			"io1cjh35tq9k8fu0gqcsat4px7yr8trhddddddddd",
		},
	}

	r := require.New(t)
	testPathd := t.TempDir()

	for _, test := range tests {
		configFilePath := testPathd + "/config.default"
		c := NewClient(test.cfg, configFilePath)
		r.NoError(c.SetAliasAndSave(test.alias, test.addr))
		cfgload := loadTempConfig(t, configFilePath)
		count := 0
		for _, v := range cfgload.Aliases {
			if v == test.addr {
				count++
			}
		}
		r.Equal(1, count)
		r.Equal(test.addr, cfgload.Aliases[test.alias])
		r.Equal(test.cfg.Endpoint, cfgload.Endpoint)
		r.Equal(test.cfg.SecureConnect, cfgload.SecureConnect)
		r.Equal(test.cfg.DefaultAccount, cfgload.DefaultAccount)
	}
}

func TestDeleteAlias(t *testing.T) {
	type Data struct {
		cfg   config.Config
		alias string
	}
	tests := []Data{
		{
			config.Config{
				Endpoint:      "127.1.1.1:1234",
				SecureConnect: true,
				Aliases: map[string]string{
					"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trcccccccccc",
				},
				DefaultAccount: config.Context{AddressOrAlias: "ddd"},
			},
			"aaa",
		},
		{
			config.Config{
				Endpoint:      "127.1.1.1:1234",
				SecureConnect: true,
				Aliases: map[string]string{
					"aaa": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95haaa",
					"bbb": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hbbb",
					"ccc": "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hccc",
				},
				DefaultAccount: config.Context{AddressOrAlias: "ddd"},
			},
			"ddd",
		},
		{
			config.Config{
				Aliases: map[string]string{
					"": "",
				},
			},
			"ddd",
		},
	}

	r := require.New(t)
	testPathd := t.TempDir()

	for _, test := range tests {
		configFilePath := testPathd + "/config.default"
		c := NewClient(test.cfg, configFilePath)
		r.NoError(c.DeleteAlias(test.alias))
		cfgload := loadTempConfig(t, configFilePath)
		r.NotContains(cfgload.Aliases, test.alias)
		r.Equal(test.cfg.Endpoint, cfgload.Endpoint)
		r.Equal(test.cfg.SecureConnect, cfgload.SecureConnect)
		r.Equal(test.cfg.DefaultAccount, cfgload.DefaultAccount)
	}
}

func TestHdwalletMnemonic(t *testing.T) {
	r := require.New(t)
	testPathWallet := t.TempDir()
	c := NewClient(config.Config{
		Wallet: testPathWallet,
	}, testPathWallet+"/config.default")
	mnemonic := "lake stove quarter shove dry matrix hire split wide attract argue core"
	password := "123"
	r.NoError(c.WriteHdWalletConfigFile(mnemonic, password))
	result, err := c.HdwalletMnemonic(password)
	r.NoError(err)
	r.Equal(mnemonic, result)
	data, err := os.ReadFile(testPathWallet + "/hdwallet")
	r.NoError(err)
	var envelope struct {
		Version int `json:"version"`
	}
	r.NoError(json.Unmarshal(data, &envelope))
	r.Equal(2, envelope.Version)
	_, err = c.HdwalletMnemonic("wrong password")
	r.Error(err)

	// Existing v1 files still unlock through the same client API.
	plaintext := append([]byte(mnemonic), util.HashSHA256([]byte(mnemonic))...)
	data, err = util.Encrypt(plaintext, util.HashSHA256([]byte(password)))
	r.NoError(err)
	r.NoError(os.WriteFile(testPathWallet+"/hdwallet", data, 0600))
	result, err = c.HdwalletMnemonic(password)
	r.NoError(err)
	r.Equal(mnemonic, result)
	data, err = os.ReadFile(testPathWallet + "/hdwallet")
	r.NoError(err)
	r.NoError(json.Unmarshal(data, &envelope))
	r.Equal(2, envelope.Version)
	result, err = c.HdwalletMnemonic(password)
	r.NoError(err)
	r.Equal(mnemonic, result)
	_, err = c.HdwalletMnemonic("wrong password")
	r.Error(err)
}

func TestWriteHdWalletConfigFile(t *testing.T) {
	r := require.New(t)
	testPathWallet := t.TempDir()

	c := NewClient(config.Config{
		Wallet: testPathWallet,
	}, testPathWallet+"/config.default")
	mnemonic := "lake stove quarter shove dry matrix hire split wide attract argue core"
	password := "123"
	r.NoError(c.WriteHdWalletConfigFile(mnemonic, password))
}

func TestClient_ConfigFilePath(t *testing.T) {
	r := require.New(t)
	testConfigPath := fmt.Sprintf("%s/%s", t.TempDir(), "/config.test")

	c := NewClient(config.Config{}, testConfigPath)

	r.Equal(testConfigPath, c.ConfigFilePath())
}

func TestDecryptPrivateKey(t *testing.T) {
	r := require.New(t)
	testWallet := t.TempDir()
	c := NewClient(config.Config{
		Wallet: testWallet,
	}, testWallet+"/config.default")

	ks := c.NewKeyStore()
	acc, err := ks.NewAccount("secret-pass")
	r.NoError(err)

	key, err := c.DecryptPrivateKey("secret-pass", acc.URL.Path)
	r.NoError(err)
	r.NotNil(key)
	r.NotNil(key.D)
	r.NotZero(key.D.Sign(), "decrypted private key scalar D must not be zeroed before returning")
	r.Equal(acc.Address, crypto.PubkeyToAddress(key.PublicKey))
}

func TestQueryAnalyser(t *testing.T) {
	t.Run("rejects non-https and invalid endpoints", func(t *testing.T) {
		for _, ep := range []string{"", "http://example.com", "ftp://example.com", "https://", "://bad"} {
			c := NewClient(config.Config{AnalyserEndpoint: ep}, "")
			_, err := c.QueryAnalyser(map[string]string{"address": "io1"})
			require.Error(t, err, ep)
		}
	})

	t.Run("https success, non-2xx rejection, and size limit", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			status  int
			body    string
			wantErr bool
		}{
			{"ok", http.StatusOK, `{"Count":"0"}`, false},
			{"server error", http.StatusBadGateway, "bad gateway", true},
			{"oversized body", http.StatusOK, strings.Repeat("a", _maxAnalyserResponseBytes+1), true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer ts.Close()

				c := NewClient(config.Config{AnalyserEndpoint: ts.URL}, "").(*client)
				c.httpClient = ts.Client()
				resp, err := c.QueryAnalyser(map[string]string{"address": "io1"})
				if tc.wantErr {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, tc.body, string(got))
			})
		}
	})

	t.Run("rejects https to http redirect downgrade", func(t *testing.T) {
		hitHTTP := false
		httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitHTTP = true
			w.WriteHeader(http.StatusOK)
		}))
		defer httpTarget.Close()

		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpTarget.URL+"/downgraded", http.StatusTemporaryRedirect)
		}))
		defer ts.Close()

		c := NewClient(config.Config{AnalyserEndpoint: ts.URL}, "").(*client)
		c.httpClient = ts.Client()
		_, err := c.QueryAnalyser(map[string]string{"address": "io1"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "non-https")
		require.False(t, hitHTTP, "must not follow redirect downgrade to http")
	})

	t.Run("allows https redirect and enforces redirect cap", func(t *testing.T) {
		var ts *httptest.Server
		ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/loop" {
				http.Redirect(w, r, ts.URL+"/loop", http.StatusTemporaryRedirect)
				return
			}
			if r.URL.Path == "/api.ActionsService.GetActionsByAddress" {
				http.Redirect(w, r, ts.URL+"/final", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer ts.Close()

		c := NewClient(config.Config{AnalyserEndpoint: ts.URL}, "").(*client)
		c.httpClient = ts.Client()
		resp, err := c.QueryAnalyser(map[string]string{"address": "io1"})
		require.NoError(t, err)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, `{"ok":true}`, string(got))

		// Exceeding 10 redirects is rejected.
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/loop", nil)
		require.NoError(t, err)
		via := make([]*http.Request, 10)
		require.ErrorContains(t, checkHTTPSRedirect(req, via), "10 redirects")
	})
}

func writeTempConfig(t *testing.T, cfg *config.Config) string {
	r := require.New(t)
	configFilePath := t.TempDir() + "/config.default"
	out, err := yaml.Marshal(cfg)
	r.NoError(err)
	r.NoError(os.WriteFile(configFilePath, out, 0600))
	return configFilePath
}

func loadTempConfig(t *testing.T, configFilePath string) config.Config {
	r := require.New(t)
	cfg := config.Config{
		Aliases: make(map[string]string),
	}
	in, err := os.ReadFile(configFilePath)
	r.NoError(err)
	r.NoError(yaml.Unmarshal(in, &cfg))
	return cfg
}
