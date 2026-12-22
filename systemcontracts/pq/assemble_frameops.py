#!/usr/bin/env python3
"""Reproducible assembler for EIP8141FrameOps (IoTeX Atlantic / hegota-devnet-0).

Pinned upstream baseline:
  ethereum/go-ethereum#36378 (hegota-devnet-0@189a6185d5265d5ee1d0132b29c7cdd86df3cfe2)

Selectors (1-byte dispatch on calldata[0]):
  0x01                        -> TXPARAM(0x08) -> returns 32-byte sigHash
  0x02 || verifier(32) ||
          key(32) || msg(32)  -> HASCLAIM(verifier, key, msg) -> returns 32-byte 0/1
  0x03 || scope(1)            -> APPROVE(0, 0, scope)
  0x04 || target(20)          -> SETSELFDELEGATE(target)
"""

import json
import sys


def assemble():
    # Symbolic bytecode stream: bytes or ("PUSH1_LABEL", name) or ("LABEL", name)
    ops = [
        # Require calldatasize >= 1
        bytes.fromhex("36"),              # CALLDATASIZE
        bytes.fromhex("15"),              # ISZERO
        ("PUSH1_LABEL", "revert"),
        bytes.fromhex("57"),              # JUMPI
        # selector = byte(0, calldataload(0))
        bytes.fromhex("5f3560f81c"),      # PUSH0 CALLDATALOAD PUSH1 0xf8 SHR
        # if selector == 0x01 -> txparam
        bytes.fromhex("80600114"),        # DUP1 PUSH1 0x01 EQ
        ("PUSH1_LABEL", "txparam"),
        bytes.fromhex("57"),              # JUMPI
        # if selector == 0x02 -> hasclaim
        bytes.fromhex("80600214"),        # DUP1 PUSH1 0x02 EQ
        ("PUSH1_LABEL", "hasclaim"),
        bytes.fromhex("57"),              # JUMPI
        # if selector == 0x03 -> approve
        bytes.fromhex("80600314"),        # DUP1 PUSH1 0x03 EQ
        ("PUSH1_LABEL", "approve"),
        bytes.fromhex("57"),              # JUMPI
        # if selector == 0x04 -> setselfdelegate
        bytes.fromhex("600414"),          # PUSH1 0x04 EQ
        ("PUSH1_LABEL", "setselfdelegate"),
        bytes.fromhex("57"),              # JUMPI
        # revert:
        ("LABEL", "revert"),
        bytes.fromhex("5b5f5ffd"),        # JUMPDEST PUSH0 PUSH0 REVERT
        # txparam: require calldatasize == 1; return TXPARAM(0x08)
        ("LABEL", "txparam"),
        bytes.fromhex("5b"),              # JUMPDEST
        bytes.fromhex("3660011415"),      # CALLDATASIZE PUSH1 1 EQ ISZERO
        ("PUSH1_LABEL", "revert"),
        bytes.fromhex("57"),              # JUMPI
        bytes.fromhex("6008b05f5260205ff3"),  # PUSH1 0x08 TXPARAM PUSH0 MSTORE PUSH1 0x20 PUSH0 RETURN
        # hasclaim: require calldatasize == 97 (1+32+32+32); HASCLAIM(verifier, key, msg)
        ("LABEL", "hasclaim"),
        bytes.fromhex("5b"),              # JUMPDEST
        bytes.fromhex("3660611415"),      # CALLDATASIZE PUSH1 97 EQ ISZERO
        ("PUSH1_LABEL", "revert"),
        bytes.fromhex("57"),              # JUMPI
        bytes.fromhex("604135602135600135b45f5260205ff3"),  # PUSH1 0x41 CALLDATALOAD ... HASCLAIM ... RETURN
        # approve: require calldatasize == 2 (1+1); APPROVE(0, 0, scope)
        ("LABEL", "approve"),
        bytes.fromhex("5b"),              # JUMPDEST
        bytes.fromhex("3660021415"),      # CALLDATASIZE PUSH1 2 EQ ISZERO
        ("PUSH1_LABEL", "revert"),
        bytes.fromhex("57"),              # JUMPI
        bytes.fromhex("60013560f81c5f5faa"),  # PUSH1 1 CALLDATALOAD PUSH1 0xf8 SHR PUSH0 PUSH0 APPROVE
        # setselfdelegate: require calldatasize == 21 (1+20); SETSELFDELEGATE(target)
        ("LABEL", "setselfdelegate"),
        bytes.fromhex("5b"),              # JUMPDEST
        bytes.fromhex("3660151415"),      # CALLDATASIZE PUSH1 21 EQ ISZERO
        ("PUSH1_LABEL", "revert"),
        bytes.fromhex("57"),              # JUMPI
        bytes.fromhex("60013560601ca7"),  # PUSH1 1 CALLDATALOAD PUSH1 96 SHR SETSELFDELEGATE
    ]

    # Pass 1: resolve label offsets
    labels = {}
    pc = 0
    for item in ops:
        if isinstance(item, bytes):
            pc += len(item)
        elif item[0] == "LABEL":
            labels[item[1]] = pc
        elif item[0] == "PUSH1_LABEL":
            pc += 2
        else:
            raise ValueError(item)

    # Pass 2: emit runtime bytecode
    runtime = bytearray()
    for item in ops:
        if isinstance(item, bytes):
            runtime.extend(item)
        elif item[0] == "PUSH1_LABEL":
            target = labels[item[1]]
            assert 0 <= target <= 0xFF, f"label {item[1]} out of PUSH1 range: {target}"
            runtime.extend(bytes([0x60, target]))

    rt_len = len(runtime)
    assert rt_len <= 0xFF
    # Minimal Cancun creation wrapper (9 bytes):
    # PUSH1 rt_len, DUP1, PUSH1 9, PUSH0, CODECOPY, PUSH0, RETURN
    creation = bytes([0x60, rt_len, 0x80, 0x60, 0x09, 0x5F, 0x39, 0x5F, 0xF3]) + bytes(runtime)
    return creation, bytes(runtime)


if __name__ == "__main__":
    creation, runtime = assemble()
    print(json.dumps({
        "creation": creation.hex(),
        "runtime": runtime.hex(),
        "creation_bytes": len(creation),
        "runtime_bytes": len(runtime),
    }, indent=2))
