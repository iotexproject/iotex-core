// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"fmt"
	"strings"

	"github.com/cloudflare/circl/sign/slhdsa"
)

const (
	// DefaultSchemeName is the default NIST FIPS 205 SLH-DSA parameter set.
	DefaultSchemeName = "SLH-DSA-SHA2-192s"

	// MaxContextLength is the maximum FIPS 205 context byte length (Section 10.2).
	MaxContextLength = 255
)

// SchemeSpec describes a supported NIST FIPS 205 SLH-DSA parameter set.
type SchemeSpec struct {
	ID               slhdsa.ID
	Name             string
	Alias            string
	HashFamily       string
	SecurityCategory int
	PublicKeySize    int
	PrivateKeySize   int
	SignatureSize    int
}

var _supportedSchemes = []SchemeSpec{
	newSchemeSpec(slhdsa.SHA2_128s, "sha2-128s", "SHA2", 1),
	newSchemeSpec(slhdsa.SHA2_192s, "sha2-192s", "SHA2", 3),
	newSchemeSpec(slhdsa.SHA2_256s, "sha2-256s", "SHA2", 5),
	newSchemeSpec(slhdsa.SHAKE_128s, "shake-128s", "SHAKE", 1),
	newSchemeSpec(slhdsa.SHAKE_192s, "shake-192s", "SHAKE", 3),
	newSchemeSpec(slhdsa.SHAKE_256s, "shake-256s", "SHAKE", 5),
}

func newSchemeSpec(id slhdsa.ID, alias, hashFamily string, category int) SchemeSpec {
	s := id.Scheme()
	return SchemeSpec{
		ID:               id,
		Name:             s.Name(),
		Alias:            alias,
		HashFamily:       hashFamily,
		SecurityCategory: category,
		PublicKeySize:    s.PublicKeySize(),
		PrivateKeySize:   s.PrivateKeySize(),
		SignatureSize:    s.SignatureSize(),
	}
}

// ParseScheme resolves a canonical FIPS 205 SLH-DSA name or short alias
// (case-insensitive) to its SchemeSpec.
func ParseScheme(name string) (SchemeSpec, error) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	for _, spec := range _supportedSchemes {
		if normalized == strings.ToLower(spec.Name) || normalized == spec.Alias {
			return spec, nil
		}
	}
	return SchemeSpec{}, fmt.Errorf(
		"unsupported SLH-DSA scheme %q (supported: %s)",
		name,
		strings.Join(SupportedSchemeNames(), ", "),
	)
}

// SupportedSchemeNames returns the canonical names of all supported SLH-DSA schemes.
func SupportedSchemeNames() []string {
	names := make([]string, len(_supportedSchemes))
	for i, spec := range _supportedSchemes {
		names[i] = spec.Name
	}
	return names
}
