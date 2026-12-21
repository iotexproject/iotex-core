// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build ignore

// gen_acvp_pqverifier extracts the NIST ACVP external pure-interface sigVer
// groups for all nine active IIP-64 0x64000B PQVerifier algorithms from a
// usnistgov/ACVP-Server checkout. Usage, from this directory:
//
//	go run gen_acvp_pqverifier.go <ACVP-Server>/gen-val/json-files
//
// Every input file is verified against its pinned git blob SHA-1 and SHA-256
// before anything is written.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // matches git blob ID alongside SHA-256
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const (
	nistCommit = "112690e8484dba7077709a05b1f3af58ddefdd5d"
	source     = "usnistgov/ACVP-Server@" + nistCommit + " " +
		"gen-val/json-files/{ML-DSA-sigVer-FIPS204,SLH-DSA-sigVer-FIPS205}/internalProjection.json"
)

type pinnedInput struct {
	dir     string
	gitBlob string
	sha256  string
}

var pinnedInputs = []pinnedInput{
	{
		dir:     "ML-DSA-sigVer-FIPS204",
		gitBlob: "37f40ec1fdc19f52ce9b8f3a04db5925c64e0f8f",
		sha256:  "85827fd9f058d617b956301d342f2792d66ff188987ccce87f014f0bdb282457",
	},
	{
		dir:     "SLH-DSA-sigVer-FIPS205",
		gitBlob: "0805107118f6d2c171f15b005e0b2bb0ec1ddcc1",
		sha256:  "a013fc2104f4ed4799d96d51141f65b965969b2cf10646626a021b6d456ce792",
	},
}

type sigVerCase struct {
	TcID       int    `json:"tcId"`
	Pk         string `json:"pk"`
	Message    string `json:"message"`
	Context    string `json:"context"`
	Signature  string `json:"signature"`
	TestPassed bool   `json:"testPassed"`
	Reason     string `json:"reason"`
}

type sigVerGroup struct {
	ParameterSet       string       `json:"parameterSet"`
	SignatureInterface string       `json:"signatureInterface"`
	PreHash            string       `json:"preHash"`
	ExternalMu         bool         `json:"externalMu"`
	Tests              []sigVerCase `json:"tests"`
}

type algSuite struct {
	AlgID        uint16       `json:"algId"`
	ParameterSet string       `json:"parameterSet"`
	Cases        []sigVerCase `json:"cases"`
}

type bundle struct {
	Source string     `json:"source"`
	Suites []algSuite `json:"suites"`
}

func gitBlobSHA1(data []byte) string {
	h := sha1.New() //nolint:gosec // git object ID check
	h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func readPinnedInputs(dir string) (map[string][]byte, error) {
	inputs := make(map[string][]byte, len(pinnedInputs))
	for _, p := range pinnedInputs {
		path := filepath.Join(dir, p.dir, "internalProjection.json")
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if got := gitBlobSHA1(b); got != p.gitBlob {
			return nil, fmt.Errorf("%s: git blob SHA-1 is %s, want %s", path, got, p.gitBlob)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != p.sha256 {
			return nil, fmt.Errorf("%s: SHA-256 is %x, want %s", path, sum, p.sha256)
		}
		inputs[p.dir] = b
	}
	return inputs, nil
}

func parseGroups(raw []byte) []sigVerGroup {
	var f struct {
		TestGroups []sigVerGroup `json:"testGroups"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		panic(err)
	}
	return f.TestGroups
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run gen_acvp_pqverifier.go <ACVP-Server>/gen-val/json-files")
		os.Exit(2)
	}
	inputs, err := readPinnedInputs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen_acvp_pqverifier:", err)
		os.Exit(1)
	}
	parsed := map[string][]sigVerGroup{
		"ML-DSA":  parseGroups(inputs["ML-DSA-sigVer-FIPS204"]),
		"SLH-DSA": parseGroups(inputs["SLH-DSA-sigVer-FIPS205"]),
	}

	targets := []struct {
		algID    uint16
		family   string
		paramSet string
	}{
		{0x0001, "ML-DSA", "ML-DSA-44"},
		{0x0002, "ML-DSA", "ML-DSA-65"},
		{0x0003, "ML-DSA", "ML-DSA-87"},
		{0x0010, "SLH-DSA", "SLH-DSA-SHA2-128s"},
		{0x0011, "SLH-DSA", "SLH-DSA-SHA2-128f"},
		{0x0012, "SLH-DSA", "SLH-DSA-SHA2-192s"},
		{0x0013, "SLH-DSA", "SLH-DSA-SHA2-192f"},
		{0x0014, "SLH-DSA", "SLH-DSA-SHA2-256s"},
		{0x0015, "SLH-DSA", "SLH-DSA-SHA2-256f"},
	}

	out := bundle{Source: source}
	for _, t := range targets {
		suite := algSuite{AlgID: t.algID, ParameterSet: t.paramSet}
		for _, g := range parsed[t.family] {
			if g.ParameterSet == t.paramSet && g.SignatureInterface == "external" && g.PreHash == "pure" && !g.ExternalMu {
				suite.Cases = append(suite.Cases, g.Tests...)
			}
		}
		if len(suite.Cases) == 0 {
			panic("no external pure sigVer cases found for " + t.paramSet)
		}
		var valid, invalid int
		for _, tc := range suite.Cases {
			if tc.TestPassed {
				valid++
			} else {
				invalid++
			}
		}
		fmt.Printf("0x%04x %-18s: %2d cases (%d valid, %d invalid)\n", t.algID, t.paramSet, len(suite.Cases), valid, invalid)
		out.Suites = append(out.Suites, suite)
	}

	js, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		panic(err)
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		panic(err)
	}
	if _, err := zw.Write(append(js, '\n')); err != nil {
		panic(err)
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	if err := os.WriteFile("acvp-pqverifier.json.gz", buf.Bytes(), 0o600); err != nil {
		panic(err)
	}
	fmt.Printf("wrote acvp-pqverifier.json.gz (%d bytes)\n", buf.Len())
}
