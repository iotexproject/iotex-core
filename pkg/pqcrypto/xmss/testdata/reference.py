# Copyright (c) 2026 IoTeX Foundation
# This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
# or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
# This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

"""Independent, deliberately slow NIST SP 800-208 / RFC 8391 test vector.

Uses only the Python standard library. Outputs a public key and signature hash;
never use these public test seeds for real signatures.
"""

import hashlib
import struct

N = 24
SK = bytes(range(24))
PRF = bytes(range(24, 48))
SEED = bytes(range(48, 72))


def digest(domain, *parts):
    return hashlib.sha256(struct.pack('>I', domain) + b''.join(parts)).digest()[:N]


def address(kind, leaf, height, index, mask):
    return struct.pack('>8I', 0, 0, 0, kind, leaf, height, index, mask)


def xor(a, b):
    return bytes(x ^ y for x, y in zip(a, b))


def chain(value, leaf, c, start, end):
    for step in range(start, end):
        key = digest(3, SEED, address(0, leaf, c, step, 0))
        mask = digest(3, SEED, address(0, leaf, c, step, 1))
        value = digest(0, key, xor(value, mask))
    return value


def secret(leaf, c):
    return digest(4, SK, SEED, address(0, leaf, c, 0, 0))


def pair(left, right, kind, leaf, height, index):
    key, mask0, mask1 = [
        digest(3, SEED, address(kind, leaf, height, index, m)) for m in range(3)
    ]
    return digest(1, key, xor(left, mask0), xor(right, mask1))


def leaf_node(leaf):
    nodes = [chain(secret(leaf, c), leaf, c, 0, 15) for c in range(51)]
    height = 0
    while len(nodes) > 1:
        parents = [pair(nodes[i], nodes[i+1], 1, leaf, height, i//2)
                   for i in range(0, len(nodes)-1, 2)]
        if len(nodes) % 2:
            parents.append(nodes[-1])
        nodes = parents
        height += 1
    return nodes[0]


def main():
    layers = [[leaf_node(i) for i in range(1024)]]
    for height in range(10):
        nodes = layers[-1]
        layers.append([pair(nodes[i], nodes[i+1], 2, 0, height, i//2)
                       for i in range(0, len(nodes), 2)])
    root = layers[-1][0]
    idx = 37
    msg = b'XMSS independent vector'
    r = digest(3, PRF, idx.to_bytes(32, 'big'))
    hashed_msg = digest(2, r, root, idx.to_bytes(24, 'big'), msg)
    digits = [int(c, 16) for c in hashed_msg.hex()]
    checksum = sum(15-d for d in digits)
    aligned = (checksum << 4).to_bytes(2, 'big')
    digits += [int(c, 16) for c in aligned.hex()[:3]]
    ots = b''.join(chain(secret(idx, c), idx, c, 0, d)
                   for c, d in enumerate(digits))
    auth = b''.join(layers[h][(idx >> h) ^ 1] for h in range(10))
    sig = idx.to_bytes(4, 'big') + r + ots + auth
    print('public key:', (bytes.fromhex('0000000d') + root + SEED).hex())
    print('signature SHA-256:', hashlib.sha256(sig).hexdigest())


if __name__ == '__main__':
    main()
