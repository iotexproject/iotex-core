// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"errors"
	"testing"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

func benchSign(b *testing.B, k *signer.PrivateKey, ctx string, msg []byte) []byte {
	b.Helper()
	sig, err := k.Sign([]byte(ctx), msg)
	if err != nil {
		b.Fatal(err)
	}
	return sig
}

func benchOp(b *testing.B, o Op, cur, next *signer.PrivateKey, owner address.Address, f func(*GuardedBucketOp)) (*Guard, *GuardedBucketOp) {
	b.Helper()
	g := &Guard{AlgID: alg, PublicKey: cur.PublicKey().Bytes(), Generation: 1, Nonce: 2, BoundHeight: 1, FirstBoundHeight: 1}
	op := anchored(&GuardedBucketOp{BucketIndex: 1, Generation: 1, Nonce: 2, Deadline: 1010, Op: o}, 1000)
	if f != nil {
		f(op)
	}
	resultingOwner := owner
	if len(op.NewOwner) > 0 {
		resultingOwner, _ = address.FromBytes(op.NewOwner)
	}
	if next != nil {
		pub := next.PublicKey().Bytes()
		op.NewGuard = &NewGuard{AlgID: alg, PublicKey: pub}
		h := CallHash(testDomain, owner, op)
		op.NewGuard.AcceptSig = benchSign(b, next, AcceptContext, EncodeAccept(testDomain, op.BucketIndex, op.Generation+1, resultingOwner, alg, pub, h))
	}
	op.Sig = benchSign(b, cur, CallContext, EncodeCall(testDomain, owner, op))
	if err := op.Validate(ParamsV1()); err != nil {
		b.Fatal(err)
	}
	return g, op
}

func BenchmarkVerifyOp(b *testing.B) {
	owner, newOwner := testAddr(b, 0x11), testAddr(b, 0x22)
	cur, next, co := newTestKey(b, 1), newTestKey(b, 2), newTestKey(b, 3)
	defer cur.Close()
	defer next.Close()
	defer co.Close()

	unstakeG, unstake := benchOp(b, OpUnstake, cur, nil, owner, nil)
	rotateG, rotate := benchOp(b, OpRotate, cur, next, owner, nil)
	transferG, transferOp := benchOp(b, OpTransfer, cur, next, owner, func(op *GuardedBucketOp) { op.NewOwner = newOwner.Bytes() })

	coG := &Guard{
		AlgID: alg, PublicKey: cur.PublicKey().Bytes(), Generation: 1, Nonce: 2, BoundHeight: 1, FirstBoundHeight: 1,
		CoSignerAlgID: alg, CoSignerPubKey: co.PublicKey().Bytes(), CoSignerExpiryHeight: 5000,
	}
	coUnstake := anchored(&GuardedBucketOp{BucketIndex: 1, Generation: 1, Nonce: 2, Deadline: 1010, Op: OpUnstake}, 1000)
	coCall := EncodeCall(testDomain, owner, coUnstake)
	coUnstake.Sig = benchSign(b, cur, CallContext, coCall)
	coUnstake.CoSignerSig = benchSign(b, co, CoSignContext, coCall)

	for _, bc := range []struct {
		name string
		g    *Guard
		op   *GuardedBucketOp
		want error
	}{
		{"unstake/1-verify", unstakeG, unstake, nil},
		{"rotate/2-verify", rotateG, rotate, nil},
		{"cosigned-unstake/2-verify", coG, coUnstake, nil},
		{"transfer-new-guard/2-verify-max-size", transferG, transferOp, nil},
	} {
		b.Run(bc.name, func(b *testing.B) {
			p := ParamsV1()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := VerifyOp(p, testDomain, owner, bc.g, bc.op, 1005); !errors.Is(err, bc.want) {
					b.Fatalf("want %v, got %v", bc.want, err)
				}
			}
		})
	}
}
