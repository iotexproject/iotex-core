// Pure ES module ABI encoder/decoder, Keccak-256, SHA-256, and BunkerNet IIP-67 helpers.
// Matches pkg/bunkernet/abi.go, pkg/bunkernet/types.go, pkg/bunkernet/vault.go, and pkg/rv64im/rv64im.go.

export const BUNKERNET_CHAIN_ID = 4691;
export const BUNKERNET_CHAIN_ID_HEX = "0x1253";
export const BUNKERNET_NATIVE_CHAIN_ID = 3;

export const ADDR = {
  REGISTRY: "0x0000000000000000000000000000000000670001",
  VAULT: "0x0000000000000000000000000000000000670002",
  SANDBOX: "0x000000000000000000000000000000000067000C",
  PQ_VERIFIER: "0x000000000000000000000000000000000064000B",
  BURN_SINK: "0x000000000000000000000000000000000000dEaD",
};

export const CONSTANTS = {
  MIN_BOUNTY_IOTX: 10000n,
  CLAIM_BOND_IOTX: 100n,
  MIN_ATTACK_TICKET_IOTX: 10n,
  MIN_LOCK_BLOCKS: 1036800n,
  MIN_REVEAL_BLOCKS: 24n,
  MAX_REVEAL_BLOCKS: 1440n,
  ANCHOR_DELAY_BLOCKS: 24n,
  GRADUATION_MIN_BLOCKS: 6220800n,
  MAX_VERIFY_GAS_MAINNET: 5000000n,
  MAX_VERIFY_GAS_BUNKERNET: 25000000n,
  SELECTOR_VERIFY: 1n,
  SELECTOR_HASH: 2n,
};

export const TIER_LABELS = {
  0: "UNREGISTERED",
  1: "TIER_0_SANDBOX",
  2: "TIER_1_COMBINER",
  3: "TIER_2_ACTIVE",
  4: "TIER_2_ANCHOR",
  5: "TIER_3_QUARANTINED",
};

export const KIND_LABELS = {
  0: "NONE",
  1: "SIGNATURE",
  2: "HASH",
};

export const MODE_LABELS = {
  0: "NONE",
  1: "SIG_EUF_CMA",
  2: "HASH_COLLISION",
  3: "HASH_SECOND_PREIMAGE",
  4: "CANONICAL_PREIMAGE",
};

export const VAULT_STATUS_LABELS = {
  0: "NONE",
  1: "ACTIVE",
  2: "BROKEN",
  3: "WITHDRAWN",
};

// --- Byte & Hex utilities ---

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

export function strip0x(hex) {
  return String(hex || "").trim().replace(/^0x/i, "");
}

export function hexToBytes(hex) {
  const clean = strip0x(hex);
  if (clean.length === 0) return new Uint8Array(0);
  if (clean.length % 2 !== 0) {
    throw new Error(`Invalid hex length (${clean.length})`);
  }
  if (!/^[0-9a-fA-F]*$/.test(clean)) {
    throw new Error("Invalid hex characters");
  }
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

export function bytesToHex(bytes, withPrefix = true) {
  let out = "";
  for (let i = 0; i < bytes.length; i++) {
    out += bytes[i].toString(16).padStart(2, "0");
  }
  return withPrefix ? "0x" + out : out;
}

export function concatBytes(...arrays) {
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

export function u16be(n) {
  const v = Number(n);
  return new Uint8Array([(v >> 8) & 0xff, v & 0xff]);
}

export function u32be(n) {
  const v = Number(n) >>> 0;
  return new Uint8Array([(v >>> 24) & 0xff, (v >>> 16) & 0xff, (v >>> 8) & 0xff, v & 0xff]);
}

export function u64be(n) {
  let v = BigInt(n);
  const out = new Uint8Array(8);
  for (let i = 7; i >= 0; i--) {
    out[i] = Number(v & 0xffn);
    v >>= 8n;
  }
  return out;
}

export function u64le(n) {
  let v = BigInt(n);
  const out = new Uint8Array(8);
  for (let i = 0; i < 8; i++) {
    out[i] = Number(v & 0xffn);
    v >>= 8n;
  }
  return out;
}

export function formatIOTX(rauBigInt, decimals = 2) {
  const v = BigInt(rauBigInt || 0n);
  const sign = v < 0n ? "-" : "";
  const abs = v < 0n ? -v : v;
  const whole = abs / 1000000000000000000n;
  const frac = abs % 1000000000000000000n;
  if (decimals <= 0 || frac === 0n) {
    return sign + whole.toLocaleString("en-US");
  }
  const fracStr = frac.toString().padStart(18, "0").slice(0, decimals).replace(/0+$/, "");
  if (!fracStr) return sign + whole.toLocaleString("en-US");
  return `${sign}${whole.toLocaleString("en-US")}.${fracStr}`;
}

export function parseIOTXToRau(str) {
  const clean = String(str || "0").trim();
  if (!/^\d+(\.\d+)?$/.test(clean)) {
    throw new Error(`Invalid IOTX amount: ${str}`);
  }
  const [whole, frac = ""] = clean.split(".");
  if (frac.length > 18) {
    throw new Error("Too many decimal places (max 18)");
  }
  return BigInt(whole) * 1000000000000000000n + BigInt(frac.padEnd(18, "0"));
}

// --- Pure JS Keccak-256 (Ethereum padding 0x01) ---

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

export function keccak256(input) {
  const msg = typeof input === "string" ? textEncoder.encode(input) : input;
  const rate = 136; // 1088 bits
  const st = new Array(25).fill(0n);

  const paddedLen = Math.ceil((msg.length + 1) / rate) * rate;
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
    let lane = st[i];
    for (let b = 0; b < 8; b++) {
      out[i * 8 + b] = Number((lane >> BigInt(8 * b)) & 0xffn);
    }
  }
  return out;
}

// --- Pure JS SHA-256 (works everywhere without SecureContext requirement) ---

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

export function sha256(input) {
  const msg = typeof input === "string" ? textEncoder.encode(input) : input;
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

// --- Solidity ABI Encoder / Decoder ---

export function selector(signature) {
  return bytesToHex(keccak256(signature).slice(0, 4), true);
}

function isDynamicType(type) {
  if (typeof type === "object" && type !== null) {
    if (type.type === "tuple") {
      return type.components.some((c) => isDynamicType(c.type));
    }
    return isDynamicType(type.type);
  }
  return type === "bytes" || type === "string" || type.endsWith("[]");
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
  if (v < 0n) throw new Error("Negative uint value");
  const word = new Uint8Array(32);
  for (let i = 31; i >= 0; i--) {
    word[i] = Number(v & 0xffn);
    v >>= 8n;
  }
  return word;
}

function encodeArg(type, val) {
  if (type === "bool") {
    return { dynamic: false, data: encodeUintWord(val ? 1n : 0n) };
  }
  if (type.startsWith("uint")) {
    return { dynamic: false, data: encodeUintWord(val) };
  }
  if (type === "address") {
    const raw = hexToBytes(val);
    if (raw.length !== 20) throw new Error(`Invalid address: ${val}`);
    const word = new Uint8Array(32);
    word.set(raw, 12);
    return { dynamic: false, data: word };
  }
  if (type === "bytes32") {
    const raw = typeof val === "string" ? hexToBytes(val) : val;
    if (raw.length !== 32) throw new Error(`Invalid bytes32 length: ${raw.length}`);
    return { dynamic: false, data: raw };
  }
  if (type === "bytes") {
    const raw = typeof val === "string" ? hexToBytes(val) : val;
    return { dynamic: true, data: concatBytes(encodeUintWord(raw.length), pad32(raw)) };
  }
  if (type === "string") {
    const raw = textEncoder.encode(String(val ?? ""));
    return { dynamic: true, data: concatBytes(encodeUintWord(raw.length), pad32(raw)) };
  }
  throw new Error(`Unsupported encode type: ${type}`);
}

export function abiEncode(types, values) {
  const parts = types.map((t, i) => encodeArg(t, values[i]));
  const headSize = parts.length * 32;
  let tailOffset = headSize;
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

export function encodeCall(signature, types, values) {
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
  if (typeof type === "object" && type.type === "tuple") {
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
  if (type === "bool") {
    return readWordBigInt(buf, headOffset) !== 0n;
  }
  if (type === "uint8" || type === "uint16" || type === "uint32") {
    return Number(readWordBigInt(buf, headOffset));
  }
  if (type === "uint64" || type === "uint256") {
    return readWordBigInt(buf, headOffset);
  }
  if (type === "address") {
    return bytesToHex(buf.slice(headOffset + 12, headOffset + 32), true);
  }
  if (type === "bytes32") {
    return bytesToHex(buf.slice(headOffset, headOffset + 32), true);
  }
  if (type === "bytes" || type === "string") {
    const relOff = Number(readWordBigInt(buf, headOffset));
    const ptr = baseOffset + relOff;
    const len = Number(readWordBigInt(buf, ptr));
    const slice = buf.slice(ptr + 32, ptr + 32 + len);
    return type === "string" ? textDecoder.decode(slice) : bytesToHex(slice, true);
  }
  throw new Error(`Unsupported decode type: ${JSON.stringify(type)}`);
}

export function abiDecode(types, hexData) {
  const buf = typeof hexData === "string" ? hexToBytes(hexData) : hexData;
  return types.map((t, i) => decodeTypeAt(buf, 0, i * 32, t));
}

// --- Precompiled Contract Definitions matching pkg/bunkernet/abi.go ---

const SCHEME_TUPLE = {
  type: "tuple",
  components: [
    { name: "schemeId", type: "uint16" },
    { name: "kind", type: "uint8" },
    { name: "tier", type: "uint8" },
    { name: "codeHash", type: "bytes32" },
    { name: "pubKeyMinBytes", type: "uint32" },
    { name: "pubKeyMaxBytes", type: "uint32" },
    { name: "sigMaxBytes", type: "uint32" },
    { name: "maxVerifyGas", type: "uint64" },
    { name: "registrant", type: "address" },
    { name: "registeredBlock", type: "uint64" },
    { name: "tierUpdatedBlock", type: "uint64" },
    { name: "metadataURI", type: "string" },
  ],
};

const VAULT_TUPLE = {
  type: "tuple",
  components: [
    { name: "vaultId", type: "uint64" },
    { name: "schemeId", type: "uint16" },
    { name: "mode", type: "uint8" },
    { name: "status", type: "uint8" },
    { name: "creator", type: "address" },
    { name: "bountyBalance", type: "uint256" },
    { name: "createdBlock", type: "uint64" },
    { name: "lockUntilBlock", type: "uint64" },
    { name: "pinnedCodeHash", type: "bytes32" },
    { name: "brokenBlock", type: "uint64" },
    { name: "winner", type: "address" },
    { name: "winnerEscrow", type: "uint256" },
    { name: "qualificationCommitment", type: "bytes32" },
    { name: "activeUnrevealedCommits", type: "uint32" },
    { name: "challengePubKey", type: "bytes" },
    { name: "oracleCorpusRoot", type: "bytes32" },
    { name: "targetHash", type: "bytes32" },
    { name: "seedInputHash", type: "bytes32" },
    { name: "corpusURI", type: "string" },
  ],
};

export const SELECTORS = {
  // 0x670001 CipherRegistry
  registerArenaScheme: selector("registerArenaScheme(uint8,bytes,uint32,uint32,uint32,uint64,string)"),
  getScheme: selector("getScheme(uint16)"),
  getModuleCode: selector("getModuleCode(uint16)"),
  finalizedBlock: selector("finalizedBlock()"),

  // 0x670002 BountyVaultRegistry
  reserveChallenge: selector("reserveChallenge(bytes32)"),
  createSignatureVault: selector("createSignatureVault(uint16,uint64,bytes,bytes32,string,uint64,bytes,bytes)"),
  createHashVault: selector("createHashVault(uint16,uint8,uint64,uint64,bytes,string)"),
  topUpBounty: selector("topUpBounty(uint64)"),
  backShield: selector("backShield(uint64)"),
  backSword: selector("backSword(uint64)"),
  submitAttackTicket: selector("submitAttackTicket(uint64,bytes)"),
  commitBreak: selector("commitBreak(uint64,bytes32)"),
  revealBreak: selector("revealBreak(uint64,uint64,bytes32,bytes)"),
  getVault: selector("getVault(uint64)"),
  survivedBountyBlocks: selector("survivedBountyBlocks(uint64)"),
  schemeSurvivedBountyBlocks: selector("schemeSurvivedBountyBlocks(uint16)"),
  pendingCredit: selector("pendingCredit(address)"),
  claimCredit: selector("claimCredit()"),
  accountingTotals: selector("accountingTotals()"),

  // 0x67000C Sandbox
  execute: selector("execute(bytes,bytes,uint64)"),
};

export const Registry = {
  encodeFinalizedBlock: () => encodeCall("finalizedBlock()", [], []),
  decodeFinalizedBlock: (hex) => abiDecode(["uint64"], hex)[0],

  encodeGetScheme: (schemeId) => encodeCall("getScheme(uint16)", ["uint16"], [schemeId]),
  decodeGetScheme: (hex) => abiDecode([SCHEME_TUPLE], hex)[0],

  encodeGetModuleCode: (schemeId) => encodeCall("getModuleCode(uint16)", ["uint16"], [schemeId]),
  decodeGetModuleCode: (hex) => abiDecode(["bytes"], hex)[0],

  encodeRegisterArenaScheme: (kind, code, pkMin, pkMax, sigMax, maxGas, metadataURI) =>
    encodeCall(
      "registerArenaScheme(uint8,bytes,uint32,uint32,uint32,uint64,string)",
      ["uint8", "bytes", "uint32", "uint32", "uint32", "uint64", "string"],
      [kind, code, pkMin, pkMax, sigMax, maxGas, metadataURI],
    ),
};

export const Vault = {
  encodeReserveChallenge: (configHash) =>
    encodeCall("reserveChallenge(bytes32)", ["bytes32"], [configHash]),

  encodeCreateSignatureVault: (schemeId, lockUntilBlock, pk, root, uri, anchorBlock, sigA, sigB) =>
    encodeCall(
      "createSignatureVault(uint16,uint64,bytes,bytes32,string,uint64,bytes,bytes)",
      ["uint16", "uint64", "bytes", "bytes32", "string", "uint64", "bytes", "bytes"],
      [schemeId, lockUntilBlock, pk, root, uri, anchorBlock, sigA, sigB],
    ),

  encodeCreateHashVault: (schemeId, mode, lockUntilBlock, anchorBlock, seed, uri) =>
    encodeCall(
      "createHashVault(uint16,uint8,uint64,uint64,bytes,string)",
      ["uint16", "uint8", "uint64", "uint64", "bytes", "string"],
      [schemeId, mode, lockUntilBlock, anchorBlock, seed, uri],
    ),

  encodeBackShield: (vaultId) => encodeCall("backShield(uint64)", ["uint64"], [vaultId]),
  encodeBackSword: (vaultId) => encodeCall("backSword(uint64)", ["uint64"], [vaultId]),
  encodeSubmitAttackTicket: (vaultId, proof) =>
    encodeCall("submitAttackTicket(uint64,bytes)", ["uint64", "bytes"], [vaultId, proof]),
  encodeCommitBreak: (vaultId, commitHashHex) =>
    encodeCall("commitBreak(uint64,bytes32)", ["uint64", "bytes32"], [vaultId, commitHashHex]),
  encodeRevealBreak: (vaultId, commitId, saltHex, proof) =>
    encodeCall(
      "revealBreak(uint64,uint64,bytes32,bytes)",
      ["uint64", "uint64", "bytes32", "bytes"],
      [vaultId, commitId, saltHex, proof],
    ),

  encodeGetVault: (vaultId) => encodeCall("getVault(uint64)", ["uint64"], [vaultId]),
  decodeGetVault: (hex) => abiDecode([VAULT_TUPLE], hex)[0],

  encodeSurvivedBountyBlocks: (vaultId) =>
    encodeCall("survivedBountyBlocks(uint64)", ["uint64"], [vaultId]),
  decodeSurvivedBountyBlocks: (hex) => abiDecode(["uint64"], hex)[0],

  encodeSchemeSurvivedBountyBlocks: (schemeId) =>
    encodeCall("schemeSurvivedBountyBlocks(uint16)", ["uint16"], [schemeId]),
  decodeSchemeSurvivedBountyBlocks: (hex) => abiDecode(["uint64"], hex)[0],

  encodeAccountingTotals: () => encodeCall("accountingTotals()", [], []),
  decodeAccountingTotals: (hex) => {
    const v = abiDecode(new Array(10).fill("uint256"), hex);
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
};

export const Sandbox = {
  encodeExecute: (code, frame, gasLimit = 0n) =>
    encodeCall("execute(bytes,bytes,uint64)", ["bytes", "bytes", "uint64"], [code, frame, gasLimit]),
  decodeExecute: (hex) => {
    const [success, valid, gasUsed, output] = abiDecode(
      ["bool", "bool", "uint64", "bytes32"],
      hex,
    );
    return { success, valid, gasUsed, output };
  },
};

// --- Cryptographic Transcripts & RV64IM Framing ---

export function encodeInputFrame(sel, pubKey = new Uint8Array(0), input = new Uint8Array(0), aux = new Uint8Array(0)) {
  const header = concatBytes(
    u64le(sel),
    u64le(pubKey.length),
    u64le(input.length),
    u64le(aux.length),
  );
  return concatBytes(header, pubKey, input, aux);
}

export function challengeConfigHash(schemeId, creatorAddr, lockUntilBlock, mode, pkBytes = new Uint8Array(0), seedBytes = new Uint8Array(0)) {
  const creator = hexToBytes(creatorAddr);
  if (creator.length !== 20) throw new Error("Invalid creator address");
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

export function targetDigest(chainId, schemeId, mode, vaultId, callerAddr) {
  const caller = hexToBytes(callerAddr);
  const vaultAddr = hexToBytes(ADDR.VAULT);
  return bytesToHex(
    sha256(
      concatBytes(
        textEncoder.encode("IoTeX-BunkerNet-EUFCMA-v3"),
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

export function commitHash(chainId, vaultId, schemeId, mode, callerAddr, saltHex, proofBytes) {
  const caller = hexToBytes(callerAddr);
  const vaultAddr = hexToBytes(ADDR.VAULT);
  const salt = hexToBytes(saltHex);
  if (salt.length !== 32) throw new Error("Salt must be 32 bytes");
  const proofHash = keccak256(proofBytes);
  return bytesToHex(
    keccak256(
      concatBytes(
        textEncoder.encode("IoTeX-BunkerNet-Commit-v3"),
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

export function packCollisionProof(aBytes, bBytes) {
  return bytesToHex(abiEncode(["bytes", "bytes"], [aBytes, bBytes]), true);
}
