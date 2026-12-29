// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package bucketguard implements the pure consensus rule set of IIP-65 (Draft 7)
// "Asset Shelter: Quantum-Safe Staking Buckets", kept free of state access so
// every rule, transcript, size and transition can be pinned by deterministic
// vectors and unit tests.
//
// Given the current guard record and a decoded action, it answers whether the
// operation is authorized and what the resulting guard record is:
//
//	Validate / IntrinsicGas           stateless checks and pricing (IIP-65 §8, §9.1)
//	AuthorizeBind                     BindBucketGuard steps 4–7 (IIP-65 §5)
//	CheckOp, CheckCoSignerOp          GuardedBucketOp steps 2–5 guard/anchor/co-signer
//	VerifyOp                          GuardedBucketOp step 6 (IIP-65 §9.2), returning Grant
//	Guard.KeyID                       guardKeyID of the BucketGuard event (IIP-65 §11)
//	Next                              guard record transitions (IIP-65 §9.4)
//	RejectIfGuarded                   legacy staking action guard check (IIP-65 §10)
//	EncodeCall / EncodeAccept /       domain-separated signing transcripts (IIP-65 §7)
//	  EncodeCoAccept / BindCoSignerCommit
package bucketguard
