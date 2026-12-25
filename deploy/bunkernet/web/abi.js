'use strict';
(() => {
  const BUNKERNET_CHAIN_ID = 4691;
  const BUNKERNET_CHAIN_ID_HEX = '0x1253';
  const BUNKERNET_NATIVE_CHAIN_ID = 3;

  const ADDR = Object.freeze({
    REGISTRY: '0x0000000000000000000000000000000000670001',
    VAULT: '0x0000000000000000000000000000000000670002',
    SANDBOX: '0x000000000000000000000000000000000067000C',
    PQ_VERIFIER: '0x000000000000000000000000000000000064000B',
    BURN_SINK: '0x000000000000000000000000000000000000dEaD',
  });

  const CONSTANTS = Object.freeze({
    MIN_BOUNTY_BKPQ: 10000n,
    CLAIM_BOND_BKPQ: 100n,
    MIN_ATTACK_TICKET_BKPQ: 10n,
    MIN_LOCK_BLOCKS: 1036800n,
    MIN_REVEAL_BLOCKS: 24n,
    MAX_REVEAL_BLOCKS: 1440n,
    ANCHOR_DELAY_BLOCKS: 24n,
    GRADUATION_MIN_BLOCKS: 6220800n,
    MAX_VERIFY_GAS_MAINNET: 5000000n,
    MAX_VERIFY_GAS_BUNKERNET: 25000000n,
    MAX_ACTION_GAS: 80000000n,
    DEFAULT_VAULT_CREATE_GAS: 45000000n,
    SELECTOR_VERIFY: 1n,
    SELECTOR_HASH: 2n,
    ABC_TEMPLATE_CODE_HASH: '0x770472593f96d842a9ae65ab5d181d2a2c00e040d7594dba510ba196e85f3475',
    WOTS_SHA256_CODE_HASH: '0x3870b762769f6cecfc492abc7cce691a7bc8d44f5a47aaa299101d2c7fb9ed56',
  });

  const ZERO_BYTES32 = '0x' + '00'.repeat(32);

  const TIER_LABELS = Object.freeze({
    0: 'UNREGISTERED',
    1: 'TIER_0_SANDBOX',
    2: 'TIER_1_COMBINER',
    3: 'TIER_2_ACTIVE',
    4: 'TIER_2_ANCHOR',
    5: 'TIER_3_QUARANTINED',
  });

  const UI_TIER_LABELS = Object.freeze({
    0: 'Unregistered',
    1: 'Canary',
    2: 'Combiner',
    3: 'Active',
    4: 'Anchor',
    5: 'Quarantined',
  });

  const KIND_LABELS = Object.freeze({
    0: 'NONE',
    1: 'SIGNATURE',
    2: 'HASH',
  });

  const MODE_LABELS = Object.freeze({
    0: 'NONE',
    1: 'SIG_EUF_CMA',
    2: 'HASH_COLLISION',
    3: 'HASH_SECOND_PREIMAGE',
    4: 'CANONICAL_PREIMAGE',
  });

  const VAULT_STATUS_LABELS = Object.freeze({
    0: 'NONE',
    1: 'ACTIVE',
    2: 'BROKEN',
    3: 'WITHDRAWN',
  });

  const textEncoder = new TextEncoder();
  const textDecoder = new TextDecoder();

  function strip0x(hex) {
    return String(hex || '').trim().replace(/^0x/i, '');
  }

  function hexToBytes(hex) {
    const clean = strip0x(hex);
    if (clean.length === 0) return new Uint8Array(0);
    if (clean.length % 2 !== 0) {
      throw new Error(`Invalid hex length (${clean.length})`);
    }
    if (!/^[0-9a-fA-F]*$/.test(clean)) {
      throw new Error('Invalid hex characters');
    }
    const out = new Uint8Array(clean.length / 2);
    for (let i = 0; i < out.length; i++) {
      out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
    }
    return out;
  }

  function bytesToHex(bytes, withPrefix = true) {
    let out = '';
    for (let i = 0; i < bytes.length; i++) {
      out += bytes[i].toString(16).padStart(2, '0');
    }
    return withPrefix ? '0x' + out : out;
  }

  function concatBytes(...arrays) {
    let total = 0;
    for (const a of arrays) total += a.length;
    const out = new Uint8Array(total);
    let off = 0;
    for (const a of arrays) {
      out.set(a, off);
      off += a.length;
    }
    return out;
  }

  function u16be(n) {
    const v = Number(n);
    return new Uint8Array([(v >> 8) & 0xff, v & 0xff]);
  }

  function u32be(n) {
    const v = Number(n) >>> 0;
    return new Uint8Array([(v >>> 24) & 0xff, (v >>> 16) & 0xff, (v >>> 8) & 0xff, v & 0xff]);
  }

  function u64be(n) {
    let v = BigInt(n);
    const out = new Uint8Array(8);
    for (let i = 7; i >= 0; i--) {
      out[i] = Number(v & 0xffn);
      v >>= 8n;
    }
    return out;
  }

  function u64le(n) {
    let v = BigInt(n);
    const out = new Uint8Array(8);
    for (let i = 0; i < 8; i++) {
      out[i] = Number(v & 0xffn);
      v >>= 8n;
    }
    return out;
  }

  function formatBKPQ(rauBigInt, decimals = 2) {
    const v = BigInt(rauBigInt || 0n);
    const sign = v < 0n ? '-' : '';
    const abs = v < 0n ? -v : v;
    const whole = abs / 1000000000000000000n;
    const frac = abs % 1000000000000000000n;
    if (decimals <= 0 || frac === 0n) {
      return sign + whole.toLocaleString('en-US');
    }
    const fracStr = frac.toString().padStart(18, '0').slice(0, decimals).replace(/0+$/, '');
    if (!fracStr) return sign + whole.toLocaleString('en-US');
    return `${sign}${whole.toLocaleString('en-US')}.${fracStr}`;
  }

  function parseBKPQToRau(str) {
    const clean = String(str || '0').trim();
    if (!/^\d+(\.\d+)?$/.test(clean)) {
      throw new Error(`Invalid BKPQ amount: ${str}`);
    }
    const [whole, frac = ''] = clean.split('.');
    if (frac.length > 18) {
      throw new Error('Too many decimal places (max 18)');
    }
    return BigInt(whole) * 1000000000000000000n + BigInt(frac.padEnd(18, '0'));
  }

  // --- Pure JS Keccak-256 (0x01 padding) ---

  const KECCAK_ROUNDS = 24;
  const KECCAK_RC = [
    0x0000000000000001n, 0x0000000000008082n, 0x800000000000808an, 0x8000000080008000n,
    0x000000000000808bn, 0x0000000080000001n, 0x8000000080008081n, 0x8000000000008009n,
    0x000000000000008an, 0x0000000000000088n, 0x0000000080008009n, 0x000000008000000an,
    0x000000008000808bn, 0x800000000000008bn, 0x8000000000008089n, 0x8000000000008003n,
    0x8000000000008002n, 0x8000000000000080n, 0x000000000000800an, 0x800000008000000an,
    0x8000000080008081n, 0x8000000000008080n, 0x0000000080000001n, 0x8000000080008008n,
  ];
  const KECCAK_ROTC = [
    1, 3, 6, 10, 15, 21, 28, 36, 45, 55, 2, 14,
    27, 41, 56, 8, 25, 43, 62, 18, 39, 61, 20, 44,
  ];
  const KECCAK_PILN = [
    10, 7, 11, 17, 18, 3, 5, 16, 8, 21, 24, 4,
    15, 23, 19, 13, 12, 2, 20, 14, 22, 9, 6, 1,
  ];
  const MASK64 = 0xffffffffffffffffn;

  function rotl64(x, n) {
    if (n === 0) return x;
    return ((x << BigInt(n)) | (x >> BigInt(64 - n))) & MASK64;
  }

  function keccakF1600(st) {
    const bc = new Array(5);
    for (let r = 0; r < KECCAK_ROUNDS; r++) {
      for (let i = 0; i < 5; i++) {
        bc[i] = st[i] ^ st[i + 5] ^ st[i + 10] ^ st[i + 15] ^ st[i + 20];
      }
      for (let i = 0; i < 5; i++) {
        const t = bc[(i + 4) % 5] ^ rotl64(bc[(i + 1) % 5], 1);
        for (let j = 0; j < 25; j += 5) {
          st[j + i] ^= t;
        }
      }
      let t = st[1];
      for (let i = 0; i < 24; i++) {
        const j = KECCAK_PILN[i];
        bc[0] = st[j];
        st[j] = rotl64(t, KECCAK_ROTC[i]);
        t = bc[0];
      }
      for (let j = 0; j < 25; j += 5) {
        for (let i = 0; i < 5; i++) bc[i] = st[j + i];
        for (let i = 0; i < 5; i++) {
          st[j + i] ^= (~bc[(i + 1) % 5]) & bc[(i + 2) % 5];
        }
      }
      st[0] ^= KECCAK_RC[r];
    }
  }

  function keccak256(input) {
    const msg = typeof input === 'string' ? textEncoder.encode(input) : input;
    const rate = 136;
    const st = new Array(25).fill(0n);

    const paddedLen = Math.max(rate, Math.ceil((msg.length + 1) / rate) * rate);
    const buf = new Uint8Array(paddedLen);
    buf.set(msg);
    buf[msg.length] ^= 0x01;
    buf[paddedLen - 1] ^= 0x80;

    for (let off = 0; off < paddedLen; off += rate) {
      for (let i = 0; i < rate / 8; i++) {
        let lane = 0n;
        for (let b = 0; b < 8; b++) {
          lane |= BigInt(buf[off + i * 8 + b]) << BigInt(8 * b);
        }
        st[i] ^= lane;
      }
      keccakF1600(st);
    }

    const out = new Uint8Array(32);
    for (let i = 0; i < 4; i++) {
      const lane = st[i];
      for (let b = 0; b < 8; b++) {
        out[i * 8 + b] = Number((lane >> BigInt(8 * b)) & 0xffn);
      }
    }
    return out;
  }

  // --- Pure JS SHA-256 ---

  const SHA256_K = new Uint32Array([
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ]);

  function sha256(input) {
    const msg = typeof input === 'string' ? textEncoder.encode(input) : input;
    const bitLen = BigInt(msg.length) * 8n;
    const padLen = ((msg.length + 9 + 63) >> 6) << 6;
    const buf = new Uint8Array(padLen);
    buf.set(msg);
    buf[msg.length] = 0x80;
    const dv = new DataView(buf.buffer);
    dv.setBigUint64(padLen - 8, bitLen, false);

    const H = new Uint32Array([
      0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
      0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
    ]);
    const w = new Uint32Array(64);
    const rotr = (x, n) => (x >>> n) | (x << (32 - n));

    for (let off = 0; off < padLen; off += 64) {
      for (let i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4, false);
      for (let i = 16; i < 64; i++) {
        const s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
        const s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
        w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
      }
      let [a, b, c, d, e, f, g, h] = H;
      for (let i = 0; i < 64; i++) {
        const S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
        const ch = (e & f) ^ (~e & g);
        const temp1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
        const S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
        const maj = (a & b) ^ (a & c) ^ (b & c);
        const temp2 = (S0 + maj) >>> 0;
        h = g; g = f; f = e; e = (d + temp1) >>> 0;
        d = c; c = b; b = a; a = (temp1 + temp2) >>> 0;
      }
      H[0] = (H[0] + a) >>> 0; H[1] = (H[1] + b) >>> 0;
      H[2] = (H[2] + c) >>> 0; H[3] = (H[3] + d) >>> 0;
      H[4] = (H[4] + e) >>> 0; H[5] = (H[5] + f) >>> 0;
      H[6] = (H[6] + g) >>> 0; H[7] = (H[7] + h) >>> 0;
    }

    const out = new Uint8Array(32);
    const odv = new DataView(out.buffer);
    for (let i = 0; i < 8; i++) odv.setUint32(i * 4, H[i], false);
    return out;
  }

  async function sha256WebCrypto(input) {
    const msg = typeof input === 'string' ? textEncoder.encode(input) : input;
    if (typeof globalThis !== 'undefined' && globalThis.crypto && globalThis.crypto.subtle) {
      const digestBuf = await globalThis.crypto.subtle.digest('SHA-256', msg);
      return new Uint8Array(digestBuf);
    }
    return sha256(msg);
  }

  // --- Solidity ABI Encoder / Decoder ---

  function selector(signature) {
    return bytesToHex(keccak256(signature).slice(0, 4), true);
  }

  function isDynamicType(type) {
    if (typeof type === 'object' && type !== null) {
      if (type.type === 'tuple[]') return true;
      if (type.type === 'tuple') return type.components.some((c) => isDynamicType(c.type || c));
      return isDynamicType(type.type);
    }
    return type === 'bytes' || type === 'string' || type.endsWith('[]');
  }

  function pad32(bytes) {
    const paddedLen = Math.ceil(bytes.length / 32) * 32;
    if (paddedLen === 0) return new Uint8Array(0);
    const out = new Uint8Array(paddedLen);
    out.set(bytes);
    return out;
  }

  function encodeUintWord(val) {
    let v = BigInt(val);
    if (v < 0n) throw new Error('Negative uint value');
    const word = new Uint8Array(32);
    for (let i = 31; i >= 0; i--) {
      word[i] = Number(v & 0xffn);
      v >>= 8n;
    }
    return word;
  }

  function u256be(val) {
    return encodeUintWord(val);
  }

  function encodeArg(type, val) {
    if (typeof type === 'object' && type !== null) {
      if (type.type === 'tuple') {
        const comps = type.components;
        const vals = Array.isArray(val) ? val : comps.map((c) => val[c.name]);
        return { dynamic: isDynamicType(type), data: abiEncode(comps, vals) };
      }
      if (type.type === 'tuple[]') {
        const arr = Array.isArray(val) ? val : [];
        const elemType = { type: 'tuple', components: type.components };
        const encodedBody = abiEncode(new Array(arr.length).fill(elemType), arr);
        return { dynamic: true, data: concatBytes(encodeUintWord(arr.length), encodedBody) };
      }
      if (type.type) return encodeArg(type.type, val);
    }
    if (type === 'bool') return { dynamic: false, data: encodeUintWord(val ? 1n : 0n) };
    if (type.startsWith('uint')) return { dynamic: false, data: encodeUintWord(val) };
    if (type === 'address') {
      const raw = hexToBytes(val);
      if (raw.length !== 20) throw new Error(`Invalid address: ${val}`);
      const word = new Uint8Array(32);
      word.set(raw, 12);
      return { dynamic: false, data: word };
    }
    if (type === 'bytes32') {
      const raw = typeof val === 'string' ? hexToBytes(val) : val;
      if (raw.length !== 32) throw new Error(`Invalid bytes32 length: ${raw.length}`);
      return { dynamic: false, data: raw };
    }
    if (type === 'bytes') {
      const raw = typeof val === 'string' ? hexToBytes(val) : val;
      return { dynamic: true, data: concatBytes(encodeUintWord(raw.length), pad32(raw)) };
    }
    if (type === 'string') {
      const raw = textEncoder.encode(String(val ?? ''));
      return { dynamic: true, data: concatBytes(encodeUintWord(raw.length), pad32(raw)) };
    }
    throw new Error(`Unsupported encode type: ${JSON.stringify(type)}`);
  }

  function abiEncode(types, values) {
    const parts = types.map((t, i) => encodeArg(t, values[i]));
    let tailOffset = parts.length * 32;
    const heads = [];
    const tails = [];
    for (const p of parts) {
      if (!p.dynamic) {
        heads.push(p.data);
      } else {
        heads.push(encodeUintWord(tailOffset));
        tails.push(p.data);
        tailOffset += p.data.length;
      }
    }
    return concatBytes(...heads, ...tails);
  }

  function encodeCall(signature, types, values) {
    const sel = keccak256(signature).slice(0, 4);
    const args = abiEncode(types, values);
    return bytesToHex(concatBytes(sel, args), true);
  }

  function readWordBigInt(buf, offset) {
    let v = 0n;
    for (let i = 0; i < 32; i++) {
      v = (v << 8n) | BigInt(buf[offset + i]);
    }
    return v;
  }

  function decodeTypeAt(buf, baseOffset, headOffset, type) {
    if (typeof type === 'object' && type.type === 'tuple') {
      const tupleBase = isDynamicType(type)
        ? baseOffset + Number(readWordBigInt(buf, headOffset))
        : headOffset;
      const out = {};
      for (let i = 0; i < type.components.length; i++) {
        const comp = type.components[i];
        out[comp.name] = decodeTypeAt(buf, tupleBase, tupleBase + i * 32, comp.type);
      }
      return out;
    }
    if (type === 'bool') return readWordBigInt(buf, headOffset) !== 0n;
    if (type === 'uint8' || type === 'uint16' || type === 'uint32') return Number(readWordBigInt(buf, headOffset));
    if (type === 'uint64' || type === 'uint256') return readWordBigInt(buf, headOffset);
    if (type === 'address') return bytesToHex(buf.slice(headOffset + 12, headOffset + 32), true);
    if (type === 'bytes32') return bytesToHex(buf.slice(headOffset, headOffset + 32), true);
    if (type === 'bytes' || type === 'string') {
      const relOff = Number(readWordBigInt(buf, headOffset));
      const ptr = baseOffset + relOff;
      const len = Number(readWordBigInt(buf, ptr));
      const slice = buf.slice(ptr + 32, ptr + 32 + len);
      return type === 'string' ? textDecoder.decode(slice) : bytesToHex(slice, true);
    }
    throw new Error(`Unsupported decode type: ${JSON.stringify(type)}`);
  }

  function abiDecode(types, hexData) {
    const buf = typeof hexData === 'string' ? hexToBytes(hexData) : hexData;
    return types.map((t, i) => decodeTypeAt(buf, 0, i * 32, t));
  }

  // --- Precompile ABI Definitions ---

  const SCHEME_TUPLE = {
    type: 'tuple',
    components: [
      { name: 'schemeId', type: 'uint16' },
      { name: 'kind', type: 'uint8' },
      { name: 'tier', type: 'uint8' },
      { name: 'codeHash', type: 'bytes32' },
      { name: 'pubKeyMinBytes', type: 'uint32' },
      { name: 'pubKeyMaxBytes', type: 'uint32' },
      { name: 'sigMaxBytes', type: 'uint32' },
      { name: 'maxVerifyGas', type: 'uint64' },
      { name: 'registrant', type: 'address' },
      { name: 'registeredBlock', type: 'uint64' },
      { name: 'tierUpdatedBlock', type: 'uint64' },
      { name: 'metadataURI', type: 'string' },
    ],
  };

  const VAULT_TUPLE = {
    type: 'tuple',
    components: [
      { name: 'vaultId', type: 'uint64' },
      { name: 'schemeId', type: 'uint16' },
      { name: 'mode', type: 'uint8' },
      { name: 'status', type: 'uint8' },
      { name: 'creator', type: 'address' },
      { name: 'bountyBalance', type: 'uint256' },
      { name: 'createdBlock', type: 'uint64' },
      { name: 'lockUntilBlock', type: 'uint64' },
      { name: 'pinnedCodeHash', type: 'bytes32' },
      { name: 'brokenBlock', type: 'uint64' },
      { name: 'winner', type: 'address' },
      { name: 'winnerEscrow', type: 'uint256' },
      { name: 'qualificationCommitment', type: 'bytes32' },
      { name: 'activeUnrevealedCommits', type: 'uint32' },
      { name: 'challengePubKey', type: 'bytes' },
      { name: 'oracleCorpusRoot', type: 'bytes32' },
      { name: 'targetHash', type: 'bytes32' },
      { name: 'seedInputHash', type: 'bytes32' },
      { name: 'corpusURI', type: 'string' },
    ],
  };

  const SELECTORS = Object.freeze({
    registerArenaScheme: selector('registerArenaScheme(uint8,bytes,uint32,uint32,uint32,uint64,string)'),
    getScheme: selector('getScheme(uint16)'),
    getModuleCode: selector('getModuleCode(uint16)'),
    finalizedBlock: selector('finalizedBlock()'),
    reserveChallenge: selector('reserveChallenge(bytes32)'),
    createSignatureVault: selector('createSignatureVault(uint16,uint64,bytes,bytes32,string,uint64,bytes,bytes)'),
    createHashVault: selector('createHashVault(uint16,uint8,uint64,uint64,bytes,string)'),
    topUpBounty: selector('topUpBounty(uint64)'),
    backShield: selector('backShield(uint64)'),
    backSword: selector('backSword(uint64)'),
    submitAttackTicket: selector('submitAttackTicket(uint64,bytes)'),
    commitBreak: selector('commitBreak(uint64,bytes32)'),
    revealBreak: selector('revealBreak(uint64,uint64,bytes32,bytes)'),
    slashExpiredCommit: selector('slashExpiredCommit(uint64,uint64)'),
    pruneExpiredCommits: selector('pruneExpiredCommits(uint64)'),
    releaseAward: selector('releaseAward(uint64)'),
    withdrawExpiredVault: selector('withdrawExpiredVault(uint64)'),
    getVault: selector('getVault(uint64)'),
    survivedBountyBlocks: selector('survivedBountyBlocks(uint64)'),
    schemeSurvivedBountyBlocks: selector('schemeSurvivedBountyBlocks(uint16)'),
    pendingCredit: selector('pendingCredit(address)'),
    claimCredit: selector('claimCredit()'),
    accountingTotals: selector('accountingTotals()'),
    execute: selector('execute(bytes,bytes,uint64)'),
    computeAddress: selector('computeAddress(uint16,bytes,uint16,bytes32,bytes32)'),
    createAccount: selector('createAccount(uint16,bytes,uint16,bytes32,bytes32)'),
    accountImplementation: selector('accountImplementation()'),
    implementation: selector('implementation()'),
    accountExecute: selector('execute(address,uint256,bytes)'),
    executeWithCipher: selector('executeWithCipher(address,uint256,bytes,uint64,bytes)'),
    executeBatchWithCipher: selector('executeBatchWithCipher((address,uint256,bytes)[],uint64,bytes)'),
    getIntentDigest: selector('getIntentDigest(address,uint256,bytes,uint64,uint64)'),
    getBatchDigest: selector('getBatchDigest((address,uint256,bytes)[],uint64,uint64)'),
    accountNonce: selector('nonce()'),
    activeSchemeId: selector('activeSchemeId()'),
    activePubKey: selector('activePubKey()'),
  });

  const Registry = Object.freeze({
    encodeFinalizedBlock: () => encodeCall('finalizedBlock()', [], []),
    decodeFinalizedBlock: (hex) => abiDecode(['uint64'], hex)[0],
    encodeGetScheme: (schemeId) => encodeCall('getScheme(uint16)', ['uint16'], [schemeId]),
    decodeGetScheme: (hex) => abiDecode([SCHEME_TUPLE], hex)[0],
    encodeGetModuleCode: (schemeId) => encodeCall('getModuleCode(uint16)', ['uint16'], [schemeId]),
    decodeGetModuleCode: (hex) => abiDecode(['bytes'], hex)[0],
    encodeRegisterArenaScheme: (kind, code, pkMin, pkMax, sigMax, maxGas, metadataURI) =>
      encodeCall(
        'registerArenaScheme(uint8,bytes,uint32,uint32,uint32,uint64,string)',
        ['uint8', 'bytes', 'uint32', 'uint32', 'uint32', 'uint64', 'string'],
        [kind, code, pkMin, pkMax, sigMax, maxGas, metadataURI],
      ),
  });

  const Vault = Object.freeze({
    encodeReserveChallenge: (configHash) =>
      encodeCall('reserveChallenge(bytes32)', ['bytes32'], [configHash]),
    encodeCreateSignatureVault: (schemeId, lockUntilBlock, pk, root, uri, anchorBlock, sigA, sigB) =>
      encodeCall(
        'createSignatureVault(uint16,uint64,bytes,bytes32,string,uint64,bytes,bytes)',
        ['uint16', 'uint64', 'bytes', 'bytes32', 'string', 'uint64', 'bytes', 'bytes'],
        [schemeId, lockUntilBlock, pk, root, uri, anchorBlock, sigA, sigB],
      ),
    encodeCreateHashVault: (schemeId, mode, lockUntilBlock, anchorBlock, seed, uri) =>
      encodeCall(
        'createHashVault(uint16,uint8,uint64,uint64,bytes,string)',
        ['uint16', 'uint8', 'uint64', 'uint64', 'bytes', 'string'],
        [schemeId, mode, lockUntilBlock, anchorBlock, seed, uri],
      ),
    encodeTopUpBounty: (vaultId) => encodeCall('topUpBounty(uint64)', ['uint64'], [vaultId]),
    encodeBackShield: (vaultId) => encodeCall('backShield(uint64)', ['uint64'], [vaultId]),
    encodeBackSword: (vaultId) => encodeCall('backSword(uint64)', ['uint64'], [vaultId]),
    encodeSubmitAttackTicket: (vaultId, proof) =>
      encodeCall('submitAttackTicket(uint64,bytes)', ['uint64', 'bytes'], [vaultId, proof]),
    encodeCommitBreak: (vaultId, commitHashHex) =>
      encodeCall('commitBreak(uint64,bytes32)', ['uint64', 'bytes32'], [vaultId, commitHashHex]),
    encodeRevealBreak: (vaultId, commitId, saltHex, proof) =>
      encodeCall(
        'revealBreak(uint64,uint64,bytes32,bytes)',
        ['uint64', 'uint64', 'bytes32', 'bytes'],
        [vaultId, commitId, saltHex, proof],
      ),
    encodePruneExpiredCommits: (vaultId) => encodeCall('pruneExpiredCommits(uint64)', ['uint64'], [vaultId]),
    encodeReleaseAward: (vaultId) => encodeCall('releaseAward(uint64)', ['uint64'], [vaultId]),
    encodeWithdrawExpiredVault: (vaultId) => encodeCall('withdrawExpiredVault(uint64)', ['uint64'], [vaultId]),
    encodePendingCredit: (userAddr) => encodeCall('pendingCredit(address)', ['address'], [userAddr]),
    decodePendingCredit: (hex) => abiDecode(['uint256'], hex)[0],
    encodeClaimCredit: () => encodeCall('claimCredit()', [], []),
    encodeGetVault: (vaultId) => encodeCall('getVault(uint64)', ['uint64'], [vaultId]),
    decodeGetVault: (hex) => abiDecode([VAULT_TUPLE], hex)[0],
    encodeSurvivedBountyBlocks: (vaultId) => encodeCall('survivedBountyBlocks(uint64)', ['uint64'], [vaultId]),
    decodeSurvivedBountyBlocks: (hex) => abiDecode(['uint64'], hex)[0],
    encodeSchemeSurvivedBountyBlocks: (schemeId) => encodeCall('schemeSurvivedBountyBlocks(uint16)', ['uint16'], [schemeId]),
    decodeSchemeSurvivedBountyBlocks: (hex) => abiDecode(['uint64'], hex)[0],
    encodeAccountingTotals: () => encodeCall('accountingTotals()', [], []),
    decodeAccountingTotals: (hex) => {
      const v = abiDecode(new Array(10).fill('uint256'), hex);
      return {
        totalDeposited: v[0],
        bountyBalance: v[1],
        winnerEscrow: v[2],
        unrevealedBonds: v[3],
        promotionBonds: v[4],
        claimableCredits: v[5],
        paidAndBurned: v[6],
        shieldPool: v[7],
        swordPool: v[8],
        defenderYield: v[9],
      };
    },
  });

  const Sandbox = Object.freeze({
    encodeExecute: (code, frame, gasLimit = 0n) =>
      encodeCall('execute(bytes,bytes,uint64)', ['bytes', 'bytes', 'uint64'], [code, frame, gasLimit]),
    decodeExecute: (hex) => {
      const [success, valid, gasUsed, output] = abiDecode(['bool', 'bool', 'uint64', 'bytes32'], hex);
      return { success, valid, gasUsed, output };
    },
  });

  const CALL_ARRAY_TYPE = {
    type: 'tuple[]',
    components: [
      { name: 'to', type: 'address' },
      { name: 'value', type: 'uint256' },
      { name: 'data', type: 'bytes' },
    ],
  };

  const Factory = Object.freeze({
    encodeAccountImplementation: () => encodeCall('accountImplementation()', [], []),
    encodeImplementation: () => encodeCall('implementation()', [], []),
    decodeAddress: (hex) => abiDecode(['address'], hex)[0],
    encodeComputeAddress: (schemeId, pubKey, recoverySchemeId = 0, recoveryPubKeyHash = ZERO_BYTES32, userSalt = ZERO_BYTES32) =>
      encodeCall(
        'computeAddress(uint16,bytes,uint16,bytes32,bytes32)',
        ['uint16', 'bytes', 'uint16', 'bytes32', 'bytes32'],
        [schemeId, pubKey, recoverySchemeId, recoveryPubKeyHash, userSalt],
      ),
    decodeComputeAddress: (hex) => abiDecode(['address'], hex)[0],
    encodeCreateAccount: (schemeId, pubKey, recoverySchemeId = 0, recoveryPubKeyHash = ZERO_BYTES32, userSalt = ZERO_BYTES32) =>
      encodeCall(
        'createAccount(uint16,bytes,uint16,bytes32,bytes32)',
        ['uint16', 'bytes', 'uint16', 'bytes32', 'bytes32'],
        [schemeId, pubKey, recoverySchemeId, recoveryPubKeyHash, userSalt],
      ),
    decodeCreateAccount: (hex) => abiDecode(['address'], hex)[0],
  });

  const Account = Object.freeze({
    encodeNonce: () => encodeCall('nonce()', [], []),
    decodeNonce: (hex) => abiDecode(['uint64'], hex)[0],
    encodeInitialized: () => encodeCall('initialized()', [], []),
    decodeInitialized: (hex) => abiDecode(['bool'], hex)[0],
    encodeActiveSchemeId: () => encodeCall('activeSchemeId()', [], []),
    decodeActiveSchemeId: (hex) => abiDecode(['uint16'], hex)[0],
    encodeActivePubKey: () => encodeCall('activePubKey()', [], []),
    decodeActivePubKey: (hex) => abiDecode(['bytes'], hex)[0],
    encodeGetIntentDigest: (toAddr, valueRau, data, nonce, deadline) =>
      encodeCall(
        'getIntentDigest(address,uint256,bytes,uint64,uint64)',
        ['address', 'uint256', 'bytes', 'uint64', 'uint64'],
        [toAddr, valueRau, data, nonce, deadline],
      ),
    decodeBytes32: (hex) => abiDecode(['bytes32'], hex)[0],
    encodeExecuteWithCipher: (toAddr, valueRau, data, deadline, sig) =>
      encodeCall(
        'executeWithCipher(address,uint256,bytes,uint64,bytes)',
        ['address', 'uint256', 'bytes', 'uint64', 'bytes'],
        [toAddr, valueRau, data, deadline, sig],
      ),
    encodeExecuteBatchWithCipher: (calls, deadline, sig) =>
      encodeCall(
        'executeBatchWithCipher((address,uint256,bytes)[],uint64,bytes)',
        [CALL_ARRAY_TYPE, 'uint64', 'bytes'],
        [calls, deadline, sig],
      ),
  });

  // Canonical on-chain 5-byte domain prefix tags matching deployed Solidity/Go transcript specifications.
  const DOMAIN_TAG_MIXED = hexToBytes('496f546558');
  const DOMAIN_TAG_UPPER = hexToBytes('494f544558');

  function encodeInputFrame(sel, pubKey = new Uint8Array(0), input = new Uint8Array(0), aux = new Uint8Array(0)) {
    const header = concatBytes(
      u64le(sel),
      u64le(pubKey.length),
      u64le(input.length),
      u64le(aux.length),
    );
    return concatBytes(header, pubKey, input, aux);
  }

  function challengeConfigHash(schemeId, creatorAddr, lockUntilBlock, mode, pkBytes = new Uint8Array(0), seedBytes = new Uint8Array(0)) {
    const creator = hexToBytes(creatorAddr);
    if (creator.length !== 20) throw new Error('Invalid creator address');
    return bytesToHex(
      sha256(
        concatBytes(
          u16be(schemeId),
          creator,
          u64be(lockUntilBlock),
          new Uint8Array([Number(mode) & 0xff]),
          u32be(pkBytes.length),
          pkBytes,
          u32be(seedBytes.length),
          seedBytes,
        ),
      ),
      true,
    );
  }

  function targetDigest(chainId, schemeId, mode, vaultId, callerAddr) {
    const caller = hexToBytes(callerAddr);
    const vaultAddr = hexToBytes(ADDR.VAULT);
    return bytesToHex(
      sha256(
        concatBytes(
          DOMAIN_TAG_MIXED,
          textEncoder.encode('-BunkerNet-EUFCMA-v3'),
          u64be(chainId),
          vaultAddr,
          u16be(schemeId),
          new Uint8Array([Number(mode) & 0xff]),
          u64be(vaultId),
          caller,
        ),
      ),
      true,
    );
  }

  function commitHash(chainId, vaultId, schemeId, mode, callerAddr, saltHex, proofBytes) {
    const caller = hexToBytes(callerAddr);
    const vaultAddr = hexToBytes(ADDR.VAULT);
    const salt = hexToBytes(saltHex);
    if (salt.length !== 32) throw new Error('Salt must be 32 bytes');
    const proofHash = keccak256(proofBytes);
    return bytesToHex(
      keccak256(
        concatBytes(
          DOMAIN_TAG_MIXED,
          textEncoder.encode('-BunkerNet-Commit-v3'),
          u64be(chainId),
          vaultAddr,
          u16be(schemeId),
          new Uint8Array([Number(mode) & 0xff]),
          u64be(vaultId),
          caller,
          salt,
          proofHash,
        ),
      ),
      true,
    );
  }

  function packCollisionProof(aBytes, bBytes) {
    return bytesToHex(abiEncode(['bytes', 'bytes'], [aBytes, bBytes]), true);
  }

  function accountIntentDigest(chainId, accountAddr, toAddr, valueRau, dataBytes = new Uint8Array(0), nonce = 0n, deadline = 0n) {
    const acct = hexToBytes(accountAddr);
    const to = hexToBytes(toAddr);
    if (acct.length !== 20 || to.length !== 20) {
      throw new Error('Invalid account or target address');
    }
    const data = typeof dataBytes === 'string' ? hexToBytes(dataBytes) : dataBytes;
    return bytesToHex(
      sha256(
        concatBytes(
          DOMAIN_TAG_UPPER,
          textEncoder.encode('_BUNKERNET_ACCOUNT_V1'),
          u64be(chainId),
          acct,
          u64be(nonce),
          to,
          u256be(valueRau || 0n),
          keccak256(data),
          u64be(deadline || 0n),
        ),
      ),
      true,
    );
  }

  function accountBatchDigest(chainId, accountAddr, calls, nonce = 0n, deadline = 0n) {
    const acct = hexToBytes(accountAddr);
    if (acct.length !== 20) throw new Error('Invalid account address');
    const itemHashes = calls.map((c) => {
      const to = hexToBytes(c.to);
      if (to.length !== 20) throw new Error(`Invalid call target: ${c.to}`);
      const data = typeof c.data === 'string' ? hexToBytes(c.data) : (c.data || new Uint8Array(0));
      return keccak256(concatBytes(to, u256be(c.value || 0n), keccak256(data)));
    });
    const callsHash = keccak256(concatBytes(...itemHashes));
    return bytesToHex(
      sha256(
        concatBytes(
          DOMAIN_TAG_UPPER,
          textEncoder.encode('_BUNKERNET_BATCH_V1'),
          u64be(chainId),
          acct,
          u64be(nonce),
          u32be(calls.length),
          callsHash,
          u64be(deadline || 0n),
        ),
      ),
      true,
    );
  }

  function eip1167InitCode(implAddr) {
    const impl = hexToBytes(implAddr);
    if (impl.length !== 20) throw new Error('Invalid implementation address');
    return concatBytes(
      hexToBytes('0x3d602d80600a3d3981f3363d3d373d3d3d363d73'),
      impl,
      hexToBytes('0x5af43d82803e903d91602b57fd5bf3'),
    );
  }

  function createAddressNonce1(deployerAddr) {
    const deployer = hexToBytes(deployerAddr);
    if (deployer.length !== 20) throw new Error('Invalid deployer address');
    const rlp = concatBytes(new Uint8Array([0xd6, 0x94]), deployer, new Uint8Array([0x01]));
    return bytesToHex(keccak256(rlp).slice(12), true);
  }

  function computeCreate2AddressWithImpl(
    factoryAddr,
    accountImplAddr,
    schemeId,
    pubKeyBytes,
    recoverySchemeId = 0,
    recoveryPubKeyHash = ZERO_BYTES32,
    userSalt = ZERO_BYTES32,
  ) {
    const factory = hexToBytes(factoryAddr);
    if (factory.length !== 20) throw new Error('Invalid factory address');
    const pk = typeof pubKeyBytes === 'string' ? hexToBytes(pubKeyBytes) : pubKeyBytes;
    const packedSalt = abiEncode(
      ['uint16', 'bytes32', 'uint16', 'bytes32', 'bytes32'],
      [schemeId, keccak256(pk), recoverySchemeId, recoveryPubKeyHash, userSalt],
    );
    const salt = keccak256(packedSalt);
    const initCodeHash = keccak256(eip1167InitCode(accountImplAddr));
    const raw = keccak256(concatBytes(new Uint8Array([0xff]), factory, salt, initCodeHash));
    return bytesToHex(raw.slice(12), true);
  }

  function computeCreate2Address(
    factoryAddr,
    schemeId,
    pubKeyBytes,
    recoverySchemeId = 0,
    recoveryPubKeyHash = ZERO_BYTES32,
    userSalt = ZERO_BYTES32,
  ) {
    const accountImpl = createAddressNonce1(factoryAddr);
    return computeCreate2AddressWithImpl(
      factoryAddr,
      accountImpl,
      schemeId,
      pubKeyBytes,
      recoverySchemeId,
      recoveryPubKeyHash,
      userSalt,
    );
  }

  // --- Browser WOTS-SHA256 / ABC-WOTS Signer ---

  function detectWotsVariant(scheme) {
    if (!scheme) return null;
    const codeHash = String(scheme.codeHash || '').toLowerCase();
    const uri = String(scheme.metadataURI || '').toLowerCase();
    const name = String(scheme.name || '').toLowerCase();
    if (codeHash === CONSTANTS.ABC_TEMPLATE_CODE_HASH.toLowerCase() || uri.includes('name=abc_wots') || name.includes('abc-wots')) {
      return 'abc';
    }
    if (codeHash === CONSTANTS.WOTS_SHA256_CODE_HASH.toLowerCase() || uri.includes('name=wots_sha256')) {
      return 'wots_sha256';
    }
    return null;
  }

  function wotsDigits(digestBytes) {
    if (digestBytes.length !== 32) {
      throw new Error(`Expected 32-byte digest, got ${digestBytes.length}`);
    }
    const d = new Uint8Array(67);
    let csum = 0;
    for (let i = 0; i < 32; i++) {
      const hi = (digestBytes[i] >> 4) & 0x0f;
      const lo = digestBytes[i] & 0x0f;
      d[2 * i] = hi;
      d[2 * i + 1] = lo;
      csum += (15 - hi) + (15 - lo);
    }
    d[64] = (csum >> 8) & 0x0f;
    d[65] = (csum >> 4) & 0x0f;
    d[66] = csum & 0x0f;
    return d;
  }

  const ABC_MASTER_PREFIX = textEncoder.encode('ABC-MASTER-v1');
  const ABC_SK_PREFIX = textEncoder.encode('ABC-WOTS-SK-v1');
  const ABC_CH_PREFIX = textEncoder.encode('ABC-WOTS-CH-v1');
  const ABC_PK_PREFIX = textEncoder.encode('ABC-WOTS-PK-v1');

  const WOTS_MASTER_PREFIX = textEncoder.encode('WOTS-MASTER-v1');
  const WOTS_SK_PREFIX = textEncoder.encode('WOTS-SK');
  const WOTS_CH_PREFIX = textEncoder.encode('WOTS');
  const WOTS_PK_PREFIX = concatBytes(DOMAIN_TAG_MIXED, textEncoder.encode('-WOTS-PK-v1'));

  async function wotsChainAsync(variant, seed, chainIdx, startStep, endStep) {
    let cur = seed;
    const prefix = variant === 'abc' ? ABC_CH_PREFIX : WOTS_CH_PREFIX;
    for (let step = startStep; step < endStep; step++) {
      cur = await sha256WebCrypto(
        concatBytes(prefix, new Uint8Array([chainIdx & 0xff, step & 0xff]), cur),
      );
    }
    return cur;
  }

  function wotsCanonicalVariant(variant = 'wots_sha256') {
    return variant === 'abc' ? 'abc' : 'wots_sha256';
  }

  function normalizeWotsPublicKeyHex(publicKeyInput) {
    const hex = typeof publicKeyInput === 'string'
      ? strip0x(publicKeyInput).toLowerCase()
      : bytesToHex(publicKeyInput, false).toLowerCase();
    if (!/^[0-9a-f]{64}$/.test(hex)) {
      throw new Error(`Expected 32-byte WOTS public key hex, got len=${hex.length}`);
    }
    return `0x${hex}`;
  }

  function wotsCanonicalKey(variant, publicKeyHex) {
    const v = wotsCanonicalVariant(variant);
    const pk = strip0x(normalizeWotsPublicKeyHex(publicKeyHex));
    return `${v}:${pk}`;
  }

  function wotsBurnStorageKey(variant, publicKeyHex) {
    return `bunkerpq_wots_ots_v1:${wotsCanonicalKey(variant, publicKeyHex)}`;
  }

  function wotsLockName(variant, publicKeyHex) {
    const v = wotsCanonicalVariant(variant);
    const pk = strip0x(normalizeWotsPublicKeyHex(publicKeyHex));
    return `bunkerpq_wots_pk_${v}_${pk}`;
  }

  async function wotsMasterKey(secretInput, variant = 'wots_sha256') {
    const secretBytes = typeof secretInput === 'string' ? hexToBytes(secretInput) : secretInput;
    if (!secretBytes || secretBytes.length === 0) {
      throw new Error('WOTS secret seed cannot be empty');
    }
    if (variant === 'abc') {
      return sha256WebCrypto(concatBytes(ABC_MASTER_PREFIX, secretBytes));
    }
    return secretBytes.length === 32
      ? secretBytes
      : sha256WebCrypto(concatBytes(WOTS_MASTER_PREFIX, secretBytes));
  }

  async function wotsDeriveSecretChains(variant, secretInput) {
    const master = await wotsMasterKey(secretInput, variant);
    const skPrefix = variant === 'abc' ? ABC_SK_PREFIX : WOTS_SK_PREFIX;
    const sk = new Array(67);
    for (let i = 0; i < 67; i++) {
      sk[i] = await sha256WebCrypto(concatBytes(skPrefix, new Uint8Array([i & 0xff]), master));
    }
    return sk;
  }

  async function wotsKeypairFromSecret(secretInput, variant = 'wots_sha256') {
    const sk = await wotsDeriveSecretChains(variant, secretInput);
    const pkPrefix = variant === 'abc' ? ABC_PK_PREFIX : WOTS_PK_PREFIX;
    const tips = new Array(67);
    for (let i = 0; i < 67; i++) {
      tips[i] = await wotsChainAsync(variant, sk[i], i, 0, 15);
    }
    const publicKeyBytes = await sha256WebCrypto(concatBytes(pkPrefix, ...tips));
    return {
      publicKeyBytes,
      publicKeyHex: bytesToHex(publicKeyBytes, true),
    };
  }

  async function wotsSignDigest(secretInput, digestInput, variant = 'wots_sha256') {
    const digest = typeof digestInput === 'string' ? hexToBytes(digestInput) : digestInput;
    const digits = wotsDigits(digest);
    const sk = await wotsDeriveSecretChains(variant, secretInput);
    const sigParts = new Array(67);
    for (let i = 0; i < 67; i++) {
      sigParts[i] = await wotsChainAsync(variant, sk[i], i, 0, digits[i]);
    }
    const sigBytes = concatBytes(...sigParts);
    return {
      sigBytes,
      sigHex: bytesToHex(sigBytes, true),
    };
  }

  globalThis.BPQAbi = Object.freeze({
    BUNKERNET_CHAIN_ID,
    BUNKERNET_CHAIN_ID_HEX,
    BUNKERNET_NATIVE_CHAIN_ID,
    ADDR,
    CONSTANTS,
    ZERO_BYTES32,
    TIER_LABELS,
    UI_TIER_LABELS,
    KIND_LABELS,
    MODE_LABELS,
    VAULT_STATUS_LABELS,
    strip0x,
    hexToBytes,
    bytesToHex,
    concatBytes,
    u16be,
    u32be,
    u64be,
    u64le,
    u256be,
    formatBKPQ,
    formatTestGas: formatBKPQ,
    parseBKPQToRau,
    keccak256,
    sha256,
    sha256WebCrypto,
    selector,
    abiEncode,
    encodeCall,
    abiDecode,
    SELECTORS,
    Registry,
    Vault,
    Sandbox,
    Factory,
    Account,
    encodeInputFrame,
    challengeConfigHash,
    targetDigest,
    commitHash,
    packCollisionProof,
    accountIntentDigest,
    accountBatchDigest,
    eip1167InitCode,
    createAddressNonce1,
    computeCreate2AddressWithImpl,
    computeCreate2Address,
    detectWotsVariant,
    wotsCanonicalVariant,
    normalizeWotsPublicKeyHex,
    wotsCanonicalKey,
    wotsBurnStorageKey,
    wotsLockName,
    wotsMasterKey,
    wotsKeypairFromSecret,
    wotsSignDigest,
  });
})();
