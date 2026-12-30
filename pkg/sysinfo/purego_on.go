// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build purego

package sysinfo

// pureGo reports a build with the purego tag, which makes Go's crypto/sha256
// (and circl's SLH-DSA, through it) use the generic software implementation.
const pureGo = true
