// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package fixtures

import _ "embed"

// WOTSSHA256Code is the compiled RV64IM WOTS+SHA256 verifier fixture.
//
//go:embed wots_sha256.bin
var WOTSSHA256Code []byte

// ToyLatticeCode is the compiled RV64IM ToyLattice verifier fixture.
//
//go:embed toy_lattice.bin
var ToyLatticeCode []byte

// CanaryHashCode is the compiled RV64IM canary hash fixture.
//
//go:embed canary_hash.bin
var CanaryHashCode []byte
