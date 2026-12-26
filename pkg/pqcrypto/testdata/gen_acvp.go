// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build ignore

// gen_acvp extracts the NIST ACVP test groups that pkg/pqcrypto (and, with
// -pqverifier, action/protocol/execution/evm's 0x64000B PQVerifier) check from
// a usnistgov/ACVP-Server checkout. See README.md. Usage, from this directory:
//
//	go run gen_acvp.go <ACVP-Server>/gen-val/json-files
//	go run gen_acvp.go -pqverifier ../../../action/protocol/execution/evm/testdata/acvp-pqverifier.json.gz <ACVP-Server>/gen-val/json-files
//
// Before anything is written, every input file is checked against the git
// blob SHA-1 and the SHA-256 pinned below (and recorded in README.md), so the
// source commit stamped into the outputs is only claimed for the exact NIST
// inputs it names.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // git blob IDs are SHA-1; SHA-256 is checked as well
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const (
	nistCommit = "112690e8484dba7077709a05b1f3af58ddefdd5d"
	source     = "usnistgov/ACVP-Server@" + nistCommit + " " +
		"gen-val/json-files/{ML-DSA,SLH-DSA}-{keyGen,sigVer}-FIPS{204,205}/internalProjection.json"
)

// pinnedInput is one NIST input file at nistCommit. Keep in sync with the
// Provenance table in README.md.
type pinnedInput struct {
	dir     string // directory under gen-val/json-files
	gitBlob string // git blob SHA-1, as listed by `git ls-tree`
	sha256  string // SHA-256 of the file contents
}

var pinnedInputs = []pinnedInput{
	{"ML-DSA-keyGen-FIPS204",
		"62cf76872b5332f87652cc5859644fd598b2f750",
		"6027a0ad263de2fa4a96a6bc086b17daa494dcadeb4a51e31b1258225c1d382f"},
	{"ML-DSA-sigVer-FIPS204",
		"37f40ec1fdc19f52ce9b8f3a04db5925c64e0f8f",
		"85827fd9f058d617b956301d342f2792d66ff188987ccce87f014f0bdb282457"},
	{"SLH-DSA-keyGen-FIPS205",
		"bd99c97086a6f4fc4f5dfb88df70de62befb7dae",
		"d7c53a1b6450087047b57aae83a5a51a0ac89ecdb23ebe071e83fbb69ae9d920"},
	{"SLH-DSA-sigVer-FIPS205",
		"0805107118f6d2c171f15b005e0b2bb0ec1ddcc1",
		"a013fc2104f4ed4799d96d51141f65b965969b2cf10646626a021b6d456ce792"},
}

type keyGenCase struct {
	TcID   int    `json:"tcId"`
	Seed   string `json:"seed,omitempty"`
	SkSeed string `json:"skSeed,omitempty"`
	SkPrf  string `json:"skPrf,omitempty"`
	PkSeed string `json:"pkSeed,omitempty"`
	Pk     string `json:"pk"`
	Sk     string `json:"sk"`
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

type group[T any] struct {
	ParameterSet       string `json:"parameterSet"`
	SignatureInterface string `json:"signatureInterface"`
	PreHash            string `json:"preHash"`
	ExternalMu         bool   `json:"externalMu"`
	Tests              []T    `json:"tests"`
}

type output struct {
	Source       string       `json:"source"`
	ParameterSet string       `json:"parameterSet"`
	KeyGen       []keyGenCase `json:"keyGen"`
	SigVer       []sigVerCase `json:"sigVer"`
}

// gitBlobSHA1 returns the git object ID of data stored as a blob.
func gitBlobSHA1(data []byte) string {
	h := sha1.New() //nolint:gosec // matches git's object ID, see above
	h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// readPinnedInputs reads every pinned input and checks its hashes, failing
// before any output is written if a file is missing or differs.
func readPinnedInputs(dir string) (map[string][]byte, error) {
	inputs := make(map[string][]byte, len(pinnedInputs))
	for _, p := range pinnedInputs {
		path := filepath.Join(dir, p.dir, "internalProjection.json")
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if got := gitBlobSHA1(b); got != p.gitBlob {
			return nil, fmt.Errorf("%s: git blob SHA-1 is %s, want %s: input is not ACVP-Server@%s",
				path, got, p.gitBlob, nistCommit)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != p.sha256 {
			return nil, fmt.Errorf("%s: SHA-256 is %x, want %s: input is not ACVP-Server@%s",
				path, sum, p.sha256, nistCommit)
		}
		inputs[p.dir] = b
	}
	return inputs, nil
}

func parse[T any](inputs map[string][]byte, name string) []group[T] {
	b, ok := inputs[name]
	if !ok {
		panic("unpinned input " + name)
	}
	var f struct {
		TestGroups []group[T] `json:"testGroups"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		panic(fmt.Errorf("%s: %w", name, err))
	}
	return f.TestGroups
}

func writeGzipJSON(path string, v any) {
	js, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		panic(err)
	}
	// gzip with a zero header (no name, no mtime) is reproducible.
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
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		panic(err)
	}
}

func writePQVerifierBundle(outPath string, inputs map[string][]byte) {
	type algSuite struct {
		AlgID        uint16       `json:"algId"`
		ParameterSet string       `json:"parameterSet"`
		Cases        []sigVerCase `json:"cases"`
	}
	out := struct {
		Source string     `json:"source"`
		Suites []algSuite `json:"suites"`
	}{Source: source}
	targets := []struct {
		algID            uint16
		family, fips, ps string
	}{
		{0x0001, "ML-DSA", "FIPS204", "ML-DSA-44"},
		{0x0002, "ML-DSA", "FIPS204", "ML-DSA-65"},
		{0x0003, "ML-DSA", "FIPS204", "ML-DSA-87"},
		{0x0010, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-128s"},
		{0x0011, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-128f"},
		{0x0012, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-192s"},
		{0x0013, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-192f"},
		{0x0014, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-256s"},
		{0x0015, "SLH-DSA", "FIPS205", "SLH-DSA-SHA2-256f"},
	}
	for _, t := range targets {
		suite := algSuite{AlgID: t.algID, ParameterSet: t.ps}
		for _, g := range parse[sigVerCase](inputs, t.family+"-sigVer-"+t.fips) {
			if g.ParameterSet == t.ps && g.SignatureInterface == "external" && g.PreHash == "pure" && !g.ExternalMu {
				suite.Cases = append(suite.Cases, g.Tests...)
			}
		}
		out.Suites = append(out.Suites, suite)
		fmt.Printf("0x%04x %s: %d sigVer cases\n", t.algID, t.ps, len(suite.Cases))
	}
	writeGzipJSON(outPath, out)
}

func main() {
	pqVerifierOut := flag.String("pqverifier", "", "write 9-algorithm 0x64000B PQVerifier sigVer bundle to this path instead of pkg/pqcrypto fixtures")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: go run gen_acvp.go [-pqverifier <out.json.gz>] <ACVP-Server>/gen-val/json-files")
		os.Exit(2)
	}
	inputs, err := readPinnedInputs(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen_acvp: refusing to generate fixtures:", err)
		os.Exit(1)
	}
	if *pqVerifierOut != "" {
		writePQVerifierBundle(*pqVerifierOut, inputs)
		return
	}
	for _, t := range []struct{ family, fips, paramSet, out string }{
		{"ML-DSA", "FIPS204", "ML-DSA-65", "acvp-mldsa65.json.gz"},
		{"SLH-DSA", "FIPS205", "SLH-DSA-SHA2-192s", "acvp-slhdsa-sha2-192s.json.gz"},
		{"SLH-DSA", "FIPS205", "SLH-DSA-SHAKE-192s", "acvp-slhdsa-shake-192s.json.gz"},
	} {
		res := output{Source: source, ParameterSet: t.paramSet}
		for _, g := range parse[keyGenCase](inputs, t.family+"-keyGen-"+t.fips) {
			if g.ParameterSet == t.paramSet {
				res.KeyGen = append(res.KeyGen, g.Tests...)
			}
		}
		// Only the external, pure interface is used by IoTeX (IIP-64 §3.2).
		for _, g := range parse[sigVerCase](inputs, t.family+"-sigVer-"+t.fips) {
			if g.ParameterSet == t.paramSet && g.SignatureInterface == "external" && g.PreHash == "pure" && !g.ExternalMu {
				res.SigVer = append(res.SigVer, g.Tests...)
			}
		}
		writeGzipJSON(t.out, res)
		fmt.Printf("%s: %d keyGen, %d sigVer cases\n", t.out, len(res.KeyGen), len(res.SigVer))
	}
}
