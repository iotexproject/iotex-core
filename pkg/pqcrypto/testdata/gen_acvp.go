// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build ignore

// gen_acvp extracts the NIST ACVP test groups that pkg/pqcrypto checks from
// a usnistgov/ACVP-Server checkout. See README.md. Usage, from this directory:
//
//	go run gen_acvp.go <ACVP-Server>/gen-val/json-files
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const source = "usnistgov/ACVP-Server@112690e8484dba7077709a05b1f3af58ddefdd5d " +
	"gen-val/json-files/{ML-DSA,SLH-DSA}-{keyGen,sigVer}-FIPS{204,205}/internalProjection.json"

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

func load[T any](dir, name string) []group[T] {
	b, err := os.ReadFile(filepath.Join(dir, name, "internalProjection.json"))
	if err != nil {
		panic(err)
	}
	var f struct {
		TestGroups []group[T] `json:"testGroups"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		panic(err)
	}
	return f.TestGroups
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run gen_acvp.go <ACVP-Server>/gen-val/json-files")
		os.Exit(2)
	}
	dir := os.Args[1]
	for _, t := range []struct{ family, fips, paramSet, out string }{
		{"ML-DSA", "FIPS204", "ML-DSA-65", "acvp-mldsa65.json.gz"},
		{"SLH-DSA", "FIPS205", "SLH-DSA-SHA2-192s", "acvp-slhdsa-sha2-192s.json.gz"},
		{"SLH-DSA", "FIPS205", "SLH-DSA-SHAKE-192s", "acvp-slhdsa-shake-192s.json.gz"},
	} {
		res := output{Source: source, ParameterSet: t.paramSet}
		for _, g := range load[keyGenCase](dir, t.family+"-keyGen-"+t.fips) {
			if g.ParameterSet == t.paramSet {
				res.KeyGen = append(res.KeyGen, g.Tests...)
			}
		}
		// Only the external, pure interface is used by IoTeX (IIP-64 §3.2).
		for _, g := range load[sigVerCase](dir, t.family+"-sigVer-"+t.fips) {
			if g.ParameterSet == t.paramSet && g.SignatureInterface == "external" && g.PreHash == "pure" && !g.ExternalMu {
				res.SigVer = append(res.SigVer, g.Tests...)
			}
		}
		js, err := json.MarshalIndent(res, "", " ")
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
		if err := os.WriteFile(t.out, buf.Bytes(), 0o600); err != nil {
			panic(err)
		}
		fmt.Printf("%s: %d keyGen, %d sigVer cases\n", t.out, len(res.KeyGen), len(res.SigVer))
	}
}
