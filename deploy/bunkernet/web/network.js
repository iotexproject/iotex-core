'use strict';
(() => {
  const {
    ADDR,
    CONSTANTS,
    ZERO_BYTES32,
    KIND_LABELS,
    MODE_LABELS,
    UI_TIER_LABELS,
    VAULT_STATUS_LABELS,
    Registry,
    Vault,
    Sandbox: SandboxABI,
    encodeInputFrame,
    commitHash,
    formatTestGas,
    hexToBytes,
    bytesToHex,
    keccak256,
    sha256,
  } = globalThis.BPQAbi;

  const STORAGE_KEY = 'bunkerpq.sandbox.v2';
  const EPOCH_BASE_MS = Date.UTC(2026, 11, 7, 12, 0, 0);
  const BASE_HEIGHT = 12480;
  const BLOCK_SEC = BPQ.blockIntervalSec || 2.5;
  const ADDRESS_RE = /^0x[0-9a-fA-F]{40}$/;

  const FALLBACK_SUITE_BY_CODEHASH = new Map(
    BPQ.suites.map((s) => [s.codeHash.toLowerCase(), s]),
  );

  const FALLBACK_SUBNET_BY_ID = new Map(
    BPQ.subnets.map((s) => [s.id.toLowerCase(), s]),
  );

  function hashString(str) {
    return bytesToHex(keccak256(String(str)), true);
  }

  function currentHeight() {
    const elapsed = Math.max(0, Math.floor((Date.now() - EPOCH_BASE_MS) / (BLOCK_SEC * 1000)));
    return BASE_HEIGHT + elapsed;
  }

  function parseAmount(str) {
    const clean = String(str ?? '').trim();
    if (!/^\d+(\.\d{1,18})?$/.test(clean)) {
      throw new Error('Enter a positive amount with up to 18 decimals.');
    }
    const [whole, frac = ''] = clean.split('.');
    const val = BigInt(whole) * 10n ** 18n + BigInt(frac.padEnd(18, '0'));
    if (val <= 0n) {
      throw new Error('Amount must be greater than zero.');
    }
    return val;
  }

  function formatAmount(rau, decimals = 4) {
    const v = BigInt(rau || 0n);
    const whole = v / 10n ** 18n;
    const frac = (v % 10n ** 18n).toString().padStart(18, '0').slice(0, decimals);
    return `${whole.toLocaleString('en-US')}.${frac}`;
  }

  function formatEscrowValue(val) {
    if (val === null || val === undefined || val === '') return '—';
    if (typeof val === 'string') {
      const trimmed = val.trim();
      if (/^\d+$/.test(trimmed) && trimmed.length >= 16) {
        return `${formatAmount(BigInt(trimmed), 2)} BPQ`;
      }
      if (/^\d+(\.\d+)?$/.test(trimmed)) {
        return `${Number(trimmed).toLocaleString('en-US')} BPQ`;
      }
      return trimmed.replace(/test-IOTX/gi, 'BPQ').replace(/\bIOTX\b/g, 'BPQ');
    }
    if (typeof val === 'number' && Number.isFinite(val)) {
      return `${val.toLocaleString('en-US')} BPQ`;
    }
    return String(val);
  }

  function toHexSubnetId(rawId, rawNum) {
    if (typeof rawId === 'string' && /^0x[0-9a-fA-F]+$/i.test(rawId.trim())) {
      const n = Number(BigInt(rawId.trim()));
      return { id: '0x' + n.toString(16).padStart(4, '0'), subnetId: n };
    }
    const n = Number(rawNum ?? rawId ?? 0);
    if (Number.isFinite(n) && n > 0) {
      return { id: '0x' + n.toString(16).padStart(4, '0'), subnetId: n };
    }
    const s = String(rawId || '0x0000');
    return { id: s, subnetId: 0 };
  }

  function normalizeSubnetStatus(rawStatus, quarantinedFlag) {
    if (quarantinedFlag === true) return 'Quarantined';
    const s = String(rawStatus || 'Active').trim().toLowerCase();
    if (s === 'quarantined' || s === 'halted' || s === 'slashed' || s === 'paused' || s === 'inactive') {
      return 'Quarantined';
    }
    return 'Active';
  }

  function seedInitialTransactions(suites) {
    const h = currentHeight();
    const t0 = Date.now();
    const samples = [
      { kind: 'checkpoint', scheme: '0x9001', cipherName: 'CompactMQ-GF256', to: ADDR.REGISTRY, value: '0', offset: 0, summary: 'Chain 0x9001 checkpoint anchored on Hub (5.36M gas)' },
      { kind: 'pqicm', scheme: '0x9002', cipherName: 'PQ-ICM Escrow', to: ADDR.VAULT, value: '25.00', offset: 1, summary: 'Cross-chain transfer 0x9001 -> 0x9002 via Hub Escrow Firewall' },
      { kind: 'crossCipher', scheme: '0x8000', cipherName: 'ABC-WOTS-w16', to: '0x000000000000000000000000000000000000bEEF', value: '12.50', offset: 2, summary: 'Cross-cipher account transfer verified in RV64IM sandbox' },
      { kind: 'bountyVault', scheme: '0x8004', cipherName: 'Canary-Rung1-Trunc20', to: ADDR.VAULT, value: '0', offset: 3, summary: 'Red-team challenge vault armed for Trophy BPQ-16' },
      { kind: 'verify', scheme: '0x0012', cipherName: 'SLH-DSA-SHA2-192s', to: ADDR.PQ_VERIFIER, value: '0', offset: 4, summary: 'Anchor hash-based signature verification' },
      { kind: 'registerScheme', scheme: '0x8001', cipherName: 'ML-DSA-44', to: ADDR.REGISTRY, value: '0', offset: 5, summary: 'Registered lattice account verifier in CipherRegistry' },
    ];
    return samples.map((s, idx) => {
      const suite = suites.find((x) => x.id === s.scheme);
      return {
        hash: hashString(`genesis-tx:${idx}:${s.kind}:${s.scheme}`),
        from: hashString(`actor:${idx}`).slice(0, 42),
        to: s.to,
        kind: s.kind,
        scheme: s.scheme,
        cipherName: s.cipherName || (suite ? suite.name : s.scheme),
        summary: s.summary,
        value: s.value,
        blockNumber: Math.max(1, h - s.offset),
        timestamp: t0 - s.offset * BLOCK_SEC * 1000,
        status: 'Finalized',
        gasUsed: suite ? suite.gas : 215000,
        source: 'OFFLINE SANDBOX',
      };
    });
  }

  function loadSandboxState() {
    try {
      const raw = globalThis.localStorage?.getItem(STORAGE_KEY);
      if (raw) {
        const parsed = JSON.parse(raw);
        if (parsed && Array.isArray(parsed.suites) && Array.isArray(parsed.txs) && parsed.balances) {
          parsed.tokens ||= {};
          parsed.commits ||= [];
          parsed.nonces ||= {};
          // Upgrade stored suites cleanly with any newly added BPQ trophy/metadata defaults
          parsed.suites = parsed.suites.map((s) => {
            const fb = FALLBACK_SUITE_BY_CODEHASH.get(String(s.codeHash || '').toLowerCase())
              || BPQ.suites.find((x) => x.id.toLowerCase() === String(s.id || '').toLowerCase());
            return fb ? { ...fb, ...s, trophyToken: s.trophyToken || fb.trophyToken, sponsor: s.sponsor || fb.sponsor, offchainGrant: s.offchainGrant || fb.offchainGrant, rung: s.rung || fb.rung, isRedTeamTarget: s.isRedTeamTarget ?? fb.isRedTeamTarget, measuredGas: s.measuredGas || s.gas || fb.measuredGas, verifierBinBytes: s.verifierBinBytes ?? fb.verifierBinBytes, witnessSpec: s.witnessSpec || fb.witnessSpec } : s;
          });
          return parsed;
        }
      }
    } catch {
      // Fall through to clean initial state.
    }
    const suites = BPQ.suites.map((s) => ({ ...s }));
    return {
      suites,
      balances: {},
      tokens: {},
      nonces: {},
      txs: seedInitialTransactions(suites),
      commits: [],
      txSeq: 0,
    };
  }

  let state = loadSandboxState();

  function persist() {
    try {
      globalThis.localStorage?.setItem(STORAGE_KEY, JSON.stringify(state));
    } catch {
      // Ignore storage quota or private-mode restriction.
    }
  }

  function getBalance(addr) {
    if (!addr) return 0n;
    return BigInt(state.balances[addr.toLowerCase()] || '0');
  }

  function getTokenBalance(addr) {
    if (!addr) return 0n;
    return BigInt(state.tokens[addr.toLowerCase()] || '0');
  }

  function getNonce(addr) {
    if (!addr) return 0n;
    return BigInt(state.nonces[addr.toLowerCase()] || 0);
  }

  function recordTx(from, kind, schemeIdHex, to, value = '0', extra = {}) {
    const suite = state.suites.find((s) => s.id.toLowerCase() === String(schemeIdHex).toLowerCase());
    const blockNumber = currentHeight();
    const tx = {
      hash: hashString(`${++state.txSeq}:${from}:${kind}:${schemeIdHex}:${Date.now()}`),
      from,
      to: to || ADDR.REGISTRY,
      kind,
      scheme: suite ? suite.id : schemeIdHex,
      cipherName: suite ? suite.name : schemeIdHex,
      value: String(value || '0'),
      blockNumber,
      timestamp: Date.now(),
      status: 'Finalized',
      gasUsed: suite ? (suite.measuredGas || suite.gas) : 320000,
      source: 'OFFLINE SANDBOX',
      ...extra,
    };
    state.txs.unshift(tx);
    state.txs = state.txs.slice(0, 200);
    persist();
    return tx;
  }

  const sandboxEngine = {
    get state() {
      return state;
    },
    height: currentHeight,
    hash: hashString,
    amount: parseAmount,
    format: formatAmount,
    balance: getBalance,
    tokenBalance: getTokenBalance,
    nonce: getNonce,

    suiteById(id) {
      const target = String(id || '').toLowerCase();
      return state.suites.find(
        (s) => s.id.toLowerCase() === target || String(s.schemeId) === target,
      ) || null;
    },

    block(n) {
      const num = Number(n);
      const tip = currentHeight();
      if (!Number.isSafeInteger(num) || num < 0 || num > tip) {
        throw new Error('Block not found.');
      }
      const xmssEpoch = Math.floor(num / 256);
      return {
        number: num,
        hash: hashString('block:' + num),
        parentHash: hashString('block:' + Math.max(0, num - 1)),
        timestamp: EPOCH_BASE_MS + (num - BASE_HEIGHT) * BLOCK_SEC * 1000,
        xmssEpoch,
        xmssLeaf: num,
        consensus: 'Pure-Hash XMSS',
        committee: '24 / 24',
        transactions: state.txs.filter((t) => Number(t.blockNumber) === num),
        source: 'OFFLINE SANDBOX',
      };
    },

    recentBlocks(count = 6) {
      const tip = currentHeight();
      const out = [];
      for (let i = 0; i < count && tip - i >= 0; i++) {
        out.push(this.block(tip - i));
      }
      return out;
    },

    execute(account, kind, data = {}) {
      if (!account || !ADDRESS_RE.test(account.address)) {
        throw new Error('Invalid smart account address.');
      }
      const schemeHex = data.scheme || account.scheme;
      const suite = this.suiteById(schemeHex);
      if (!suite || suite.status !== 'Active') {
        throw new Error('Selected cipher suite is not active.');
      }
      const addr = account.address.toLowerCase();

      if (kind === 'faucet') {
        state.balances[addr] = (getBalance(addr) + 50n * 10n ** 18n).toString();
      } else if (kind === 'mint') {
        state.tokens[addr] = (getTokenBalance(addr) + 100n * 10n ** 18n).toString();
      } else if (kind === 'transfer' || kind === 'token-transfer') {
        if (!ADDRESS_RE.test(data.to || '')) {
          throw new Error('Enter a valid 0x recipient address.');
        }
        const amt = parseAmount(data.amount);
        const to = data.to.toLowerCase();
        const ledger = kind === 'transfer' ? state.balances : state.tokens;
        const have = BigInt(ledger[addr] || '0');
        if (have < amt) {
          throw new Error('Insufficient balance. Click "Request 50 BPQ" first.');
        }
        ledger[addr] = (have - amt).toString();
        ledger[to] = (BigInt(ledger[to] || '0') + amt).toString();
      }

      if (kind !== 'faucet' && kind !== 'deploy') {
        state.nonces[addr] = Number(getNonce(addr) + 1n);
      }

      return recordTx(account.address, kind, suite.id, data.to, data.amount || '0', {
        intentDigest: data.intentDigest || null,
        signatureBytes: data.sigBytesLen || 0,
      });
    },

    register({ name, family, kind = 1, codeHash, pkMin = 32, pkMax = 64, sigMax = 2144, maxGas = 350000, measuredGas = null, verifierBinBytes = 4096, metadataURI = '' }) {
      const cleanName = String(name || '').trim();
      if (!/^[\w .-]{3,40}$/.test(cleanName)) {
        throw new Error('Use a 3-40 character cipher name (alphanumeric, space, dot, dash).');
      }
      if (state.suites.some((s) => s.name.toLowerCase() === cleanName.toLowerCase())) {
        throw new Error('Cipher name is already registered.');
      }
      const maxSchemeId = state.suites.reduce((m, s) => Math.max(m, Number(s.schemeId || 0)), 0x8007);
      const schemeId = maxSchemeId + 1;
      const id = '0x' + schemeId.toString(16).padStart(4, '0');
      const nextVaultId = state.suites.reduce((m, s) => Math.max(m, Number(s.vaultId || 0)), 9) + 1;
      const trophyNum = 20 + state.suites.length;

      const entry = {
        id,
        schemeId,
        name: cleanName,
        family: family || (Number(kind) === 2 ? 'Custom Hash Verifier' : 'Custom RV64IM Signature'),
        kind: Number(kind),
        kindLabel: Number(kind) === 2 ? 'Hash' : 'Signature',
        tierCode: 1,
        tier: 'Canary',
        gas: Number(maxGas) || 350000,
        measuredGas: Number(measuredGas || maxGas) || 350000,
        maxVerifyGas: Number(maxGas) || 5000000,
        verifierBinBytes: Number(verifierBinBytes) || 4096,
        bounty: 10000,
        bountyBpq: 10000,
        trophyToken: `BPQ-${trophyNum}`,
        sponsor: 'Community Challenger',
        offchainGrant: `BPQ-${trophyNum} · Proof-of-Kill Trophy`,
        redeemUrl: 'https://github.com/iotexproject/iotex-core/tree/pqai',
        isRedTeamTarget: true,
        rung: 'Custom · Sandbox',
        status: 'Active',
        pubKeyMinBytes: Number(pkMin) || 0,
        pubKeyMaxBytes: Number(pkMax) || 0,
        sigMaxBytes: Number(sigMax) || 0,
        codeHash: codeHash || hashString(`code:${cleanName}`),
        metadataURI: metadataURI || `name=${cleanName}`,
        vaultId: nextVaultId,
        shieldPool: 100,
        swordPool: 100,
        survivedBlocks: 0,
        witnessSpec: Number(kind) === 2
          ? 'Collision witness: uint32(lenA) || inputA || uint32(lenB) || inputB where H(A)==H(B), A!=B.'
          : 'EUF-CMA witness: uint32(msgLen) || msgBytes || uint32(sigLen) || sigBytes.',
      };
      state.suites.push(entry);
      recordTx(ADDR.REGISTRY, 'registerArenaScheme', id, ADDR.REGISTRY, '0', { codeHash: entry.codeHash });
      return entry;
    },

    commit(schemeIdHex, proofBytes, saltHex, callerAddr = '0x0000000000000000000000000000000000001001') {
      const suite = this.suiteById(schemeIdHex);
      if (!suite) throw new Error('Cipher suite not found.');
      const salt = hexToBytes(saltHex);
      if (salt.length !== 32) throw new Error('Secret salt must be 32 bytes.');
      const mode = suite.kind === 2 ? 2 : 1;
      const vaultId = BigInt(suite.vaultId || 1);
      const digest = commitHash(
        BPQ.chainId,
        vaultId,
        suite.schemeId,
        mode,
        callerAddr,
        saltHex,
        proofBytes,
      );
      const entry = {
        id: digest,
        scheme: suite.id,
        schemeId: suite.schemeId,
        vaultId: Number(vaultId),
        mode,
        caller: callerAddr,
        height: currentHeight(),
        revealed: false,
        timestamp: Date.now(),
      };
      state.commits.unshift(entry);
      state.commits = state.commits.slice(0, 50);
      recordTx(callerAddr, 'commitBreak', suite.id, ADDR.VAULT, '100.00', { commitment: digest });
      return entry;
    },

    reveal(commitId, proofBytes, saltHex) {
      const c = state.commits.find((item) => item.id.toLowerCase() === String(commitId || '').toLowerCase());
      if (!c || c.revealed) {
        throw new Error('Commitment not found or already revealed.');
      }
      const expected = commitHash(
        BPQ.chainId,
        BigInt(c.vaultId),
        c.schemeId,
        c.mode,
        c.caller,
        saltHex,
        proofBytes,
      );
      if (expected.toLowerCase() !== c.id.toLowerCase()) {
        throw new Error('Proof and salt do not match the committed digest.');
      }
      if (currentHeight() <= c.height) {
        throw new Error(`Wait at least one sandbox block (${BLOCK_SEC}s) before revealing.`);
      }
      c.revealed = true;
      const suite = this.suiteById(c.scheme);
      if (suite && (suite.tier === 'Canary' || suite.tier === 'Custom')) {
        suite.status = 'Quarantined';
        suite.tier = 'Quarantined';
        suite.tierCode = 5;
        suite.bounty = 0;
        suite.claimedBy = c.caller;
      }
      recordTx(c.caller, 'revealBreak', c.scheme, ADDR.VAULT, '0', { commitment: c.id });
      return c;
    },
  };

  // --- Live Network Controller ---

  const TIMEOUT_RPC_MS = 6500;
  const TIMEOUT_META_MS = 5000;
  const TIMEOUT_FAUCET_MS = 30000;
  const TIMEOUT_RELAY_MS = 90000;

  let mode = 'sandbox';
  let reason = 'Local deterministic simulation';
  let endpoints = { ...BPQ.endpoints };
  let requestSeq = 0;
  let networkMeta = null;
  let liveSnapshot = null;
  let liveBenchmarks = null;
  let livePoUW = null;
  let pouwWorker = null;
  let pouwJobSeq = 0;
  let rpcOnline = false;
  let syncInFlight = null;

  function deriveEndpoints(customInput) {
    const raw = String(customInput || BPQ.endpoints.rpc).trim();
    const u = new URL(raw);
    const sameOrigin = Boolean(globalThis.location && u.origin === globalThis.location.origin);
    const isLocalHttp = u.protocol === 'http:' && (u.hostname === 'localhost' || u.hostname === '127.0.0.1');
    if (u.protocol !== 'https:' && !isLocalHttp && !sameOrigin) {
      throw new Error('Remote endpoints must use HTTPS (http:// allowed for same-origin or localhost).');
    }
    const cleanPath = u.pathname.replace(/\/+$/, '');
    const base = u.origin;
    const rpcUrl = cleanPath === '' ? `${base}/rpc` : u.href;
    return {
      api: base,
      rpc: rpcUrl,
      subnet9001Rpc: `${base}/rpc/subnet-9001`,
      subnet9002Rpc: `${base}/rpc/subnet-9002`,
      subnet9003Rpc: `${base}/rpc/subnet-9003`,
      network: `${base}/api/network`,
      targets: `${base}/api/targets`,
      benchmarks: `${base}/api/benchmarks`,
      pouwStatus: `${base}/api/pouw/status`,
      pouwLeaderboard: `${base}/api/pouw/leaderboard`,
      pouwSubmit: `${base}/api/pouw/submit`,
      pouwMinerPy: `${base}/api/pouw/miner.py`,
      pouwMinerCu: `${base}/api/pouw/miner.cu`,
      faucet: `${base}/api/faucet`,
      relay: `${base}/api/relay-cipher-tx`,
    };
  }

  async function fetchJson(url, init = {}, timeoutMs = TIMEOUT_RPC_MS) {
    const ctrl = new AbortController();
    const timer = setTimeout(() => ctrl.abort(new Error(`Timeout after ${timeoutMs}ms`)), timeoutMs);
    try {
      const res = await fetch(url, { cache: 'no-store', ...init, signal: ctrl.signal });
      const text = await res.text().catch(() => '');
      let data = null;
      if (text) {
        try {
          data = JSON.parse(text);
        } catch {
          data = null;
        }
      }
      if (!res.ok) {
        const msg = data?.error || data?.message || text || `HTTP ${res.status}`;
        const err = new Error(msg);
        err.httpStatus = res.status;
        err.isTransport = res.status >= 502;
        throw err;
      }
      return data;
    } catch (err) {
      if (err && err.httpStatus && !err.isTransport) {
        throw err;
      }
      const netErr = new Error(err?.message || 'Network request failed');
      netErr.isTransport = true;
      throw netErr;
    } finally {
      clearTimeout(timer);
    }
  }

  async function rpcPost(method, params = [], targetUrl = endpoints.rpc, timeoutMs = TIMEOUT_RPC_MS) {
    const payload = await fetchJson(
      targetUrl,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          jsonrpc: '2.0',
          id: ++requestSeq,
          method,
          params,
        }),
      },
      timeoutMs,
    );
    if (!payload || typeof payload !== 'object') {
      const err = new Error('Invalid JSON-RPC payload');
      err.isTransport = true;
      throw err;
    }
    if (payload.error) {
      const err = new Error(payload.error.message || `RPC error ${payload.error.code}`);
      err.isRpcError = true;
      err.rpcCode = payload.error.code;
      throw err;
    }
    return payload.result;
  }

  function fallbackToSandbox(errMsg) {
    const changed = mode !== 'sandbox' || reason !== errMsg;
    mode = 'sandbox';
    rpcOnline = false;
    reason = errMsg || 'Live node unreachable · running local simulation';
    liveSnapshot = null;
    liveBenchmarks = null;
    if (changed && typeof globalThis.dispatchEvent === 'function' && typeof Event === 'function') {
      globalThis.dispatchEvent(new Event('networkchange'));
    }
  }

  function currentPrecompiles() {
    return {
      ...BPQ.precompiles,
      ...(networkMeta?.precompiles || {}),
    };
  }

  function normalizeHubHeightFromMeta(meta) {
    if (!meta || typeof meta !== 'object') return null;
    const candidates = [
      meta.hub?.height,
      meta.hub?.blockNumber,
      meta.hub?.blockHeight,
      meta.hubHeight,
      meta.blockHeight,
      meta.blockNumber,
      meta.height,
    ];
    for (const c of candidates) {
      if (c === undefined || c === null || c === '') continue;
      const n = typeof c === 'string' && c.startsWith('0x') ? Number(BigInt(c)) : Number(c);
      if (Number.isSafeInteger(n) && n >= 0) return n;
    }
    return null;
  }

  function normalizeSubnetsFromMeta(meta) {
    const rawList = Array.isArray(meta?.subnets)
      ? meta.subnets
      : (meta?.subnets && typeof meta.subnets === 'object' ? Object.values(meta.subnets) : []);

    if (!rawList.length) {
      return BPQ.subnets.map((s) => ({ ...s }));
    }

    return rawList.map((item) => {
      const { id, subnetId } = toHexSubnetId(item.id ?? item.subnetIdHex ?? item.subnetId, item.subnetId);
      const isCanaryLike = Boolean(
        item.isRedTeamTarget
        || /canary|redteam/i.test(String(item.name || item.track || ''))
        || (meta?.activeCanaryId && String(meta.activeCanaryId).toLowerCase() === id.toLowerCase())
        || subnetId >= 0x9004,
      );
      const fb = FALLBACK_SUBNET_BY_ID.get(id.toLowerCase())
        || (isCanaryLike ? FALLBACK_SUBNET_BY_ID.get('0x9004') : null)
        || null;
      const status = normalizeSubnetStatus(item.status, item.quarantined);
      const finalizedHeight = Number(
        item.finalizedHeight ?? item.hubFinalizedHeight ?? item.height ?? item.blockHeight ?? item.latestHeight ?? fb?.finalizedHeight ?? 0,
      );
      const hexSuffix = id.replace(/^0x/i, '').toLowerCase();
      const dynamicHeightKey = `subnet${hexSuffix}Height`;
      const topLiveHeight = meta?.[dynamicHeightKey]
        ?? meta?.[`subnet${hexSuffix.toUpperCase()}Height`]
        ?? (id.toLowerCase() === '0x9001' ? meta?.subnet9001Height : undefined)
        ?? (id.toLowerCase() === '0x9002' ? meta?.subnet9002Height : undefined)
        ?? (id.toLowerCase() === '0x9003' ? meta?.subnet9003Height : undefined);
      const liveHeight = Number(
        item.liveHeight ?? topLiveHeight ?? item.blockHeight ?? item.nodeHeight ?? item.height ?? finalizedHeight,
      );
      const checkpoints = Number(
        item.checkpoints ?? item.checkpointCount ?? item.totalCheckpoints ?? item.submittedCheckpoints ?? fb?.checkpoints ?? 0,
      );
      const measuredGas = Number(
        item.measuredGas ?? item.verifyGas ?? item.lastVerifyGas ?? item.verifyQCGas ?? item.gas ?? fb?.measuredGas ?? fb?.verifyGas ?? 0,
      );
      const qcBytes = Number(
        item.qcBytes ?? item.sigOrQcBytes ?? item.proofBytes ?? item.qcSize ?? fb?.qcBytes ?? 0,
      );
      const verifierBinBytes = Number(
        item.verifierBinBytes ?? item.verifyQCBinBytes ?? item.binBytes ?? fb?.verifierBinBytes ?? fb?.verifyQCBinBytes ?? 0,
      );
      const rawEscrow = item.escrowBalanceBpq ?? item.escrowBalanceIotx ?? item.escrowBalance ?? item.escrow ?? item.escrowAmount;
      const escrowBalance = rawEscrow !== undefined && rawEscrow !== null && rawEscrow !== ''
        ? formatEscrowValue(rawEscrow)
        : (fb?.escrowBalance || '—');
      const escrowStatus = item.escrowStatus
        || (status === 'Quarantined'
          ? 'Blocked · Quarantined via Fraud Proof'
          : (rawEscrow !== undefined && rawEscrow !== null ? `Escrow: ${escrowBalance}` : (fb?.escrowStatus || 'Active · Escrow Firewall')));
      const txHash = item.latestCheckpointTxHash
        || item.txHash
        || item.lastTxHash
        || item.checkpointTxHash
        || item.latestCheckpointTx
        || item.registerTxHash
        || null;
      const lowerId = id.toLowerCase();
      const defaultRpc = lowerId === '0x9001'
        ? '/rpc/subnet-9001'
        : (lowerId === '0x9002'
          ? '/rpc/subnet-9002'
          : (lowerId === '0x9003' ? '/rpc/subnet-9003' : (FALLBACK_SUBNET_BY_ID.get(lowerId)?.rpcPath || '')));

      const isRedTeamTarget = item.isRedTeamTarget !== undefined
        ? Boolean(item.isRedTeamTarget)
        : Boolean(fb?.isRedTeamTarget || isCanaryLike);

      const bountyBpq = Number(item.bountyBpq ?? item.bounty ?? fb?.bountyBpq ?? fb?.bounty ?? 0);
      const trophyToken = item.trophyToken || (FALLBACK_SUBNET_BY_ID.has(lowerId) ? fb?.trophyToken : null) || `BPQ-${Math.max(0, subnetId - 0x9001)}`;

      return {
        id,
        subnetId,
        name: item.name || (FALLBACK_SUBNET_BY_ID.has(lowerId) ? fb?.name : null) || (isCanaryLike ? `Canary-Trunc16-${id}` : `Chain ${id}`),
        algFamily: item.algFamily || item.algorithm || item.consensus || item.scheme || fb?.algFamily || 'Post-Quantum Consensus',
        status,
        track: item.track || fb?.track || (isRedTeamTarget ? 'Red-Team Canary' : 'Track A · Live'),
        trophyToken,
        sponsor: item.sponsor || fb?.sponsor || 'BunkerNet Research Foundation',
        offchainGrant: item.offchainGrant || (FALLBACK_SUBNET_BY_ID.has(lowerId) ? fb?.offchainGrant : null) || `${trophyToken} · Proof-of-Kill Trophy`,
        redeemUrl: item.redeemUrl || fb?.redeemUrl || 'https://github.com/iotexproject/iotex-core/tree/pqai',
        isRedTeamTarget,
        rung: item.rung || fb?.rung || (isRedTeamTarget ? 'Rung 0 · CPU (~1s)' : 'Flagship'),
        verifyQCBinBytes: verifierBinBytes,
        verifierBinBytes,
        pubKeyBytes: Number(item.pubKeyBytes ?? fb?.pubKeyBytes ?? 32),
        qcBytes,
        verifyGas: measuredGas,
        measuredGas,
        finalizedHeight,
        liveHeight,
        checkpoints,
        quorum: item.quorum || fb?.quorum || '4 / 4',
        bounty: bountyBpq,
        bountyBpq,
        escrowBalance,
        escrowBalanceBpq: Number(item.escrowBalanceBpq ?? fb?.escrowBalanceBpq ?? 0),
        escrowStatus,
        txHash,
        claimedBy: item.claimedBy || item.winner || null,
        claimedTxHash: item.claimedTxHash || item.fraudProofTxHash || null,
        survivedBlocks: Number(item.survivedBlocks ?? fb?.survivedBlocks ?? checkpoints * 100),
        rpcPath: item.rpcPath || item.rpc || defaultRpc,
        description: String(item.description || fb?.description || 'Live consensus chain anchored to the BunkerNet Hub.')
          .replace(/test-IOTX/gi, 'BPQ')
          .replace(/\bIOTX\b/g, 'BPQ')
          .replace(/\bsubnets\b/gi, 'chains')
          .replace(/\bsubnet\b/gi, 'chain'),
      };
    });
  }

  function normalizeSuitesFromMeta(meta) {
    const raw = meta?.suites || meta?.schemes || meta?.seeded?.schemes || [];
    if (!Array.isArray(raw) || !raw.length) return [];

    return raw.map((m) => {
      const sid = typeof m.schemeId === 'string' && m.schemeId.startsWith('0x')
        ? Number(BigInt(m.schemeId))
        : Number(m.schemeId ?? (m.id && String(m.id).startsWith('0x') ? BigInt(m.id) : 0));
      const id = m.id && String(m.id).startsWith('0x')
        ? String(m.id)
        : '0x' + sid.toString(16).padStart(4, '0');
      const fallback = FALLBACK_SUITE_BY_CODEHASH.get(String(m.codeHash || '').toLowerCase())
        || BPQ.suites.find((s) => s.schemeId === sid);
      const tierCode = Number(m.tierCode ?? (typeof m.tier === 'number' ? m.tier : (fallback?.tierCode ?? 3)));
      const tier = typeof m.tier === 'string' && m.tier
        ? m.tier
        : (UI_TIER_LABELS[tierCode] || fallback?.tier || 'Active');
      const status = m.status
        ? String(m.status)
        : (tierCode === 5 || tier.toLowerCase() === 'quarantined' ? 'Quarantined' : 'Active');

      const maxVerifyGas = Number(m.maxVerifyGas ?? m.gas ?? fallback?.maxVerifyGas ?? fallback?.gas ?? 1000000);
      const measuredGas = Number(m.measuredGas ?? m.verifyGas ?? m.gas ?? fallback?.measuredGas ?? maxVerifyGas);
      const bountyBpq = Number(m.bountyBpq ?? m.bounty ?? fallback?.bountyBpq ?? fallback?.bounty ?? 0);
      const isRedTeamTarget = m.isRedTeamTarget !== undefined
        ? Boolean(m.isRedTeamTarget)
        : Boolean(fallback?.isRedTeamTarget || (tier.toLowerCase() === 'canary' && status === 'Active'));
      const trophyToken = m.trophyToken || fallback?.trophyToken || `BPQ-${10 + Math.max(0, sid - 0x8000)}`;

      return {
        id,
        schemeId: sid,
        name: m.name || fallback?.name || `Scheme-${id}`,
        family: m.family || m.algFamily || fallback?.family || 'RV64IM Verifier',
        kind: Number(m.kind ?? fallback?.kind ?? 1),
        kindLabel: m.kindLabel || KIND_LABELS[Number(m.kind ?? fallback?.kind ?? 1)] || 'Signature',
        tierCode,
        tier,
        gas: measuredGas,
        measuredGas,
        maxVerifyGas,
        verifierBinBytes: Number(m.verifierBinBytes ?? m.binBytes ?? fallback?.verifierBinBytes ?? 0),
        bounty: bountyBpq,
        bountyBpq,
        bountyRau: 0n,
        trophyToken,
        sponsor: m.sponsor || fallback?.sponsor || 'BunkerNet Research Foundation',
        offchainGrant: m.offchainGrant || fallback?.offchainGrant || `${trophyToken} · Proof-of-Kill Trophy`,
        redeemUrl: m.redeemUrl || fallback?.redeemUrl || 'https://github.com/iotexproject/iotex-core/tree/pqai',
        isRedTeamTarget,
        rung: m.rung || fallback?.rung || (isRedTeamTarget ? 'Canary · Red-Team' : tier),
        status,
        pubKeyMinBytes: Number(m.pubKeyMinBytes ?? fallback?.pubKeyMinBytes ?? 32),
        pubKeyMaxBytes: Number(m.pubKeyMaxBytes ?? fallback?.pubKeyMaxBytes ?? 64),
        sigMaxBytes: Number(m.sigMaxBytes ?? m.sigOrQcBytes ?? fallback?.sigMaxBytes ?? 2144),
        codeHash: m.codeHash || fallback?.codeHash || ZERO_BYTES32,
        metadataURI: m.metadataURI || fallback?.metadataURI || '',
        survivedBlocks: Number(m.survivedBlocks ?? fallback?.survivedBlocks ?? 0),
        vaultId: m.vaultId ?? fallback?.vaultId ?? null,
        shieldPool: Number(m.shieldPool ?? fallback?.shieldPool ?? 0),
        swordPool: Number(m.swordPool ?? fallback?.swordPool ?? 0),
        witnessSpec: m.witnessSpec || fallback?.witnessSpec || 'EUF-CMA witness: uint32(msgLen) || msgBytes || uint32(sigLen) || sigBytes.',
        claimedBy: m.claimedBy || m.winner || null,
        claimedTxHash: m.claimedTxHash || null,
        txHash: m.txHash || null,
      };
    });
  }

  function normalizeActivityFromMeta(meta) {
    const raw = meta?.activity || meta?.recentActivity || meta?.events || meta?.recentTxs || meta?.transactions || [];
    if (!Array.isArray(raw)) return [];

    return raw.map((item) => {
      const hash = item.txHash || item.hash || item.transactionHash || '';
      const kind = item.kind || item.type || item.action || 'tx';
      const rawTs = item.timestamp ?? item.time ?? item.ts;
      let tsMs = Date.now();
      if (typeof rawTs === 'number') {
        tsMs = rawTs < 1e12 ? rawTs * 1000 : rawTs;
      } else if (typeof rawTs === 'string' && rawTs) {
        const parsed = Date.parse(rawTs);
        if (!Number.isNaN(parsed)) tsMs = parsed;
      }
      return {
        hash,
        kind,
        label: item.label || item.title || (BPQ.opLabels && BPQ.opLabels[kind]) || kind,
        summary: String(item.summary || item.description || item.detail || `${kind} ${item.subnetId || ''}`.trim())
          .replace(/test-IOTX/gi, 'BPQ')
          .replace(/\bIOTX\b/g, 'BPQ')
          .replace(/\bsubnet blk\b/gi, 'chain blk')
          .replace(/\bsubnets\b/gi, 'chains')
          .replace(/\bsubnet\b/gi, 'chain'),
        subnetId: item.subnetId || item.subnet || '',
        cipherName: item.cipherName || item.cipher || item.scheme || item.subnetId || 'Hub',
        scheme: item.scheme || item.subnetId || kind,
        from: item.from || '',
        to: item.to || '',
        value: item.amount ?? item.value ?? '0',
        blockNumber: Number(item.blockNumber ?? item.block ?? item.height ?? 0),
        gasUsed: Number(item.gasUsed ?? item.gas ?? 0),
        timestamp: tsMs,
        status: item.status || 'Finalized',
        chain: item.chain || item.network || 'Hub',
        source: 'LIVE TESTNET',
      };
    });
  }

  function normalizeSchemeNameAndFamily(scheme, metaSchemes = []) {
    const sid = Number(scheme.schemeId);
    const fromMeta = metaSchemes.find((m) => Number(m.schemeId) === sid);
    const byCode = FALLBACK_SUITE_BY_CODEHASH.get(String(scheme.codeHash || '').toLowerCase());
    const uri = String(scheme.metadataURI || '');
    const uriNameMatch = uri.match(/name=([^\s;#]+)/i);
    let name = fromMeta?.name || byCode?.name || (uriNameMatch ? uriNameMatch[1] : '');
    if (!name && sid === 0x0012) name = 'SLH-DSA-SHA2-192s';
    if (!name) name = `Scheme-0x${sid.toString(16).padStart(4, '0')}`;

    const family = fromMeta?.family
      || byCode?.family
      || (Number(scheme.kind) === 2 ? 'RV64IM Hash Verifier' : 'RV64IM Signature Verifier');
    return { name, family };
  }

  function identifyTxCipher(tx, suites, factoryAddr) {
    const to = String(tx.to || '').toLowerCase();
    const pre = currentPrecompiles();
    const input = String(tx.input || '0x').toLowerCase();

    if (to === pre.cipherRegistry.toLowerCase()) {
      return { kind: 'registerScheme', scheme: '0x670001', cipherName: 'CipherRegistry' };
    }
    if (to === pre.bountyVault.toLowerCase()) {
      if (input.length >= 74) {
        const arg0 = Number(BigInt('0x' + input.slice(10, 74)));
        const matched = suites.find((s) => Number(s.vaultId) === arg0);
        if (matched) return { kind: 'bountyVault', scheme: matched.id, cipherName: matched.name };
      }
      return { kind: 'bountyVault', scheme: '0x670002', cipherName: 'BountyVault' };
    }
    if (to === pre.sandbox.toLowerCase()) {
      return { kind: 'rv64imSandbox', scheme: '0x67000C', cipherName: 'RV64IM Sandbox' };
    }
    if (factoryAddr && to === factoryAddr.toLowerCase()) {
      return { kind: 'createAccount', scheme: 'AccountFactory', cipherName: 'CipherAccountFactory' };
    }
    if (input.startsWith(globalThis.BPQAbi.SELECTORS.executeWithCipher.toLowerCase())) {
      return { kind: 'executeWithCipher', scheme: 'PQ-Account', cipherName: 'PluggableCipherAccount' };
    }
    return { kind: tx.input && tx.input !== '0x' ? 'contractCall' : 'transfer', scheme: 'EVM', cipherName: 'Native EVM' };
  }

  async function ethCallLive(to, data) {
    return rpcPost('eth_call', [{ to, data, gas: '0x4c4b400' }, 'latest'], endpoints.rpc, TIMEOUT_RPC_MS);
  }

  async function discoverLiveSchemes(metaSchemes) {
    const pre = currentPrecompiles();
    const found = [];
    const seenIds = new Set();
    const explicitIds = [0x0012, ...metaSchemes.map((m) => Number(m.schemeId)).filter((id) => Number.isInteger(id) && id > 0)];

    async function fetchOne(id) {
      const hex = await ethCallLive(pre.cipherRegistry, Registry.encodeGetScheme(id));
      const rec = Registry.decodeGetScheme(hex);
      let survivedBlocks = 0;
      try {
        const sHex = await ethCallLive(pre.bountyVault, Vault.encodeSchemeSurvivedBountyBlocks(id));
        survivedBlocks = Number(Vault.decodeSchemeSurvivedBountyBlocks(sHex));
      } catch {
        // Best-effort metric.
      }
      const { name, family } = normalizeSchemeNameAndFamily(rec, metaSchemes);
      const tierCode = Number(rec.tier);
      const fb = FALLBACK_SUITE_BY_CODEHASH.get(String(rec.codeHash || '').toLowerCase())
        || BPQ.suites.find((s) => s.schemeId === Number(rec.schemeId));
      const tier = UI_TIER_LABELS[tierCode] || 'Active';
      const status = tierCode === 5 ? 'Quarantined' : 'Active';
      const maxVerifyGas = Number(rec.maxVerifyGas);
      const trophyToken = fb?.trophyToken || `BPQ-${10 + Math.max(0, Number(rec.schemeId) - 0x8000)}`;
      const isRedTeamTarget = Boolean(fb?.isRedTeamTarget || (tier === 'Canary' && status === 'Active'));
      return {
        id: '0x' + Number(rec.schemeId).toString(16).padStart(4, '0'),
        schemeId: Number(rec.schemeId),
        name,
        family,
        kind: Number(rec.kind),
        kindLabel: KIND_LABELS[rec.kind] || 'Signature',
        tierCode,
        tier,
        gas: fb?.measuredGas || maxVerifyGas,
        measuredGas: fb?.measuredGas || maxVerifyGas,
        maxVerifyGas,
        verifierBinBytes: fb?.verifierBinBytes ?? 0,
        bounty: 0,
        bountyBpq: 0,
        bountyRau: 0n,
        trophyToken,
        sponsor: fb?.sponsor || 'BunkerNet Research Foundation',
        offchainGrant: fb?.offchainGrant || `${trophyToken} · Proof-of-Kill Trophy`,
        redeemUrl: fb?.redeemUrl || 'https://github.com/iotexproject/iotex-core/tree/pqai',
        isRedTeamTarget,
        rung: fb?.rung || (isRedTeamTarget ? 'Canary · Red-Team' : tier),
        status,
        pubKeyMinBytes: Number(rec.pubKeyMinBytes),
        pubKeyMaxBytes: Number(rec.pubKeyMaxBytes),
        sigMaxBytes: Number(rec.sigMaxBytes),
        codeHash: rec.codeHash,
        registrant: rec.registrant,
        registeredBlock: Number(rec.registeredBlock),
        tierUpdatedBlock: Number(rec.tierUpdatedBlock),
        metadataURI: rec.metadataURI,
        survivedBlocks,
        vaultId: null,
        shieldPool: 0,
        swordPool: 0,
        witnessSpec: fb?.witnessSpec || 'EUF-CMA witness: uint32(msgLen) || msgBytes || uint32(sigLen) || sigBytes.',
      };
    }

    for (const id of explicitIds) {
      if (seenIds.has(id)) continue;
      seenIds.add(id);
      try {
        found.push(await fetchOne(id));
      } catch (err) {
        if (err.isTransport) throw err;
      }
    }

    for (let id = 0x8000; id <= 0x8050; id++) {
      if (seenIds.has(id)) continue;
      seenIds.add(id);
      try {
        found.push(await fetchOne(id));
      } catch (err) {
        if (err.isTransport) throw err;
        break;
      }
    }
    return found;
  }

  async function discoverLiveVaults(metaVaults = []) {
    const pre = currentPrecompiles();
    const vaults = [];
    const seen = new Set();
    for (const mv of metaVaults) {
      const vid = BigInt(mv.vaultId || 0);
      if (vid <= 0n || seen.has(vid)) continue;
      seen.add(vid);
      try {
        const hex = await ethCallLive(pre.bountyVault, Vault.encodeGetVault(vid));
        vaults.push(Vault.decodeGetVault(hex));
      } catch (err) {
        if (err.isTransport) throw err;
      }
    }
    for (let vid = 1n; vid <= 64n; vid++) {
      if (seen.has(vid)) continue;
      seen.add(vid);
      try {
        const hex = await ethCallLive(pre.bountyVault, Vault.encodeGetVault(vid));
        vaults.push(Vault.decodeGetVault(hex));
      } catch (err) {
        if (err.isTransport) throw err;
        break;
      }
    }
    return vaults;
  }

  async function syncLiveData() {
    if (mode !== 'live') return null;
    if (syncInFlight) return syncInFlight;

    syncInFlight = (async () => {
      try {
        const [metaRes, heightRes, benchRes, pouwRes] = await Promise.allSettled([
          fetchJson(endpoints.network, { method: 'GET' }, TIMEOUT_META_MS),
          rpcPost('eth_blockNumber', [], endpoints.rpc, TIMEOUT_RPC_MS),
          fetchJson(endpoints.benchmarks, { method: 'GET' }, TIMEOUT_META_MS),
          fetchJson(endpoints.pouwStatus, { method: 'GET' }, TIMEOUT_META_MS),
        ]);

        const freshMeta = metaRes.status === 'fulfilled' && metaRes.value ? metaRes.value : null;
        if (freshMeta) {
          networkMeta = freshMeta;
        }
        if (benchRes.status === 'fulfilled' && benchRes.value && Array.isArray(benchRes.value.items)) {
          liveBenchmarks = benchRes.value;
        }
        if (pouwRes.status === 'fulfilled' && pouwRes.value && pouwRes.value.ok) {
          livePoUW = pouwRes.value;
        }

        let height = null;
        if (heightRes.status === 'fulfilled' && heightRes.value) {
          rpcOnline = true;
          height = Number(BigInt(heightRes.value || '0x0'));
        } else {
          rpcOnline = false;
          height = normalizeHubHeightFromMeta(networkMeta);
        }

        if (!freshMeta && height === null) {
          throw Object.assign(new Error('Both /api/network and /rpc are unreachable'), { isTransport: true });
        }

        if (height === null) {
          height = liveSnapshot?.height ?? 0;
        }

        const metaSuites = normalizeSuitesFromMeta(networkMeta);
        const metaSubnets = normalizeSubnetsFromMeta(networkMeta);
        const metaActivity = normalizeActivityFromMeta(networkMeta);
        const metaSchemes = networkMeta?.suites || networkMeta?.schemes || networkMeta?.seeded?.schemes || [];
        const metaVaults = networkMeta?.vaults || networkMeta?.seeded?.vaults || [];
        const pre = currentPrecompiles();

        let schemes = metaSuites;
        let vaults = [];
        let totals = null;
        let finalizedBlock = height;

        if (rpcOnline) {
          const [schemesRes, vaultsRes, finRes, totalsRes] = await Promise.allSettled([
            discoverLiveSchemes(metaSchemes),
            discoverLiveVaults(metaVaults),
            ethCallLive(pre.cipherRegistry, Registry.encodeFinalizedBlock()),
            ethCallLive(pre.bountyVault, Vault.encodeAccountingTotals()),
          ]);

          const onChainSchemes = schemesRes.status === 'fulfilled' ? schemesRes.value : [];
          if (onChainSchemes.length > 0) {
            const byId = new Map(metaSuites.map((s) => [s.schemeId, s]));
            schemes = onChainSchemes.map((oc) => {
              const m = byId.get(oc.schemeId);
              if (!m) return oc;
              return {
                ...oc,
                ...m,
                // Keep authoritative on-chain codeHash, bounds, survivedBlocks, status
                codeHash: oc.codeHash || m.codeHash,
                pubKeyMinBytes: oc.pubKeyMinBytes ?? m.pubKeyMinBytes,
                pubKeyMaxBytes: oc.pubKeyMaxBytes ?? m.pubKeyMaxBytes,
                sigMaxBytes: oc.sigMaxBytes || m.sigMaxBytes,
                maxVerifyGas: oc.maxVerifyGas || m.maxVerifyGas,
                measuredGas: m.measuredGas || oc.measuredGas,
                gas: m.measuredGas || oc.measuredGas || oc.gas,
                survivedBlocks: Math.max(Number(oc.survivedBlocks || 0), Number(m.survivedBlocks || 0)),
                status: oc.status === 'Quarantined' ? 'Quarantined' : (m.status || oc.status),
                tier: oc.tier === 'Quarantined' ? 'Quarantined' : (m.tier || oc.tier),
                bounty: oc.bounty || m.bounty,
                bountyBpq: oc.bountyBpq || m.bountyBpq || m.bounty,
              };
            });
            for (const m of metaSuites) {
              if (!schemes.some((s) => s.schemeId === m.schemeId)) {
                schemes.push(m);
              }
            }
          }

          vaults = vaultsRes.status === 'fulfilled' ? vaultsRes.value : [];
          for (const v of vaults) {
            const suite = schemes.find((s) => Number(s.schemeId) === Number(v.schemeId));
            if (!suite) continue;
            const bRau = BigInt(v.bountyBalance || 0n);
            suite.bountyRau = (suite.bountyRau || 0n) + bRau;
            suite.bounty = Math.round(Number(suite.bountyRau / 10n ** 18n));
            suite.bountyBpq = suite.bounty;
            if (suite.vaultId === null) suite.vaultId = Number(v.vaultId);
            suite.vault = {
              vaultId: Number(v.vaultId),
              mode: MODE_LABELS[v.mode] || String(v.mode),
              status: VAULT_STATUS_LABELS[v.status] || String(v.status),
              lockUntilBlock: Number(v.lockUntilBlock),
              winner: v.winner,
              activeUnrevealedCommits: Number(v.activeUnrevealedCommits),
              corpusURI: v.corpusURI,
            };
            if (v.winner && v.winner !== '0x0000000000000000000000000000000000000000') {
              suite.claimedBy = v.winner;
            }
            if (Number(v.status) === 2 && suite.status !== 'Quarantined') {
              suite.status = 'Broken';
            }
          }

          for (const mv of metaVaults) {
            const suite = schemes.find((s) => Number(s.schemeId) === Number(mv.schemeId));
            if (suite && suite.vaultId === null) {
              suite.vaultId = Number(mv.vaultId);
            }
          }

          if (totalsRes.status === 'fulfilled') {
            try {
              totals = Vault.decodeAccountingTotals(totalsRes.value);
            } catch {
              totals = null;
            }
          }
          if (finRes.status === 'fulfilled') {
            try {
              finalizedBlock = Number(Registry.decodeFinalizedBlock(finRes.value));
            } catch {
              finalizedBlock = height;
            }
          }
        }

        if (!schemes.length) {
          schemes = BPQ.suites.map((s) => ({ ...s }));
        }

        const blocks = [];
        const rpcTxs = [];
        if (rpcOnline && height >= 0) {
          const blockNums = [];
          for (let i = 0; i < 6 && height - i >= 0; i++) {
            blockNums.push(height - i);
          }
          const rawBlocks = await Promise.all(
            blockNums.map((num) => rpcPost('eth_getBlockByNumber', ['0x' + num.toString(16), true]).catch(() => null)),
          );
          const factoryAddr = networkMeta?.cipherAccountFactory || networkMeta?.seeded?.cipherAccountFactory || '';
          for (const b of rawBlocks) {
            if (!b) continue;
            const bNum = Number(BigInt(b.number || '0x0'));
            const tsMs = Number(BigInt(b.timestamp || '0x0')) * 1000;
            const bTxs = Array.isArray(b.transactions) ? b.transactions : [];
            const normalizedTxs = bTxs.map((t) => {
              const info = identifyTxCipher(t, schemes, factoryAddr);
              return {
                hash: t.hash,
                from: t.from,
                to: t.to || ADDR.REGISTRY,
                kind: info.kind,
                scheme: info.scheme,
                cipherName: info.cipherName,
                value: formatTestGas(BigInt(t.value || '0x0'), 4),
                blockNumber: bNum,
                timestamp: tsMs || Date.now(),
                status: 'Finalized',
                gasUsed: Number(BigInt(t.gas || '0x0')),
                source: 'LIVE TESTNET',
              };
            });
            rpcTxs.push(...normalizedTxs);
            blocks.push({
              number: bNum,
              hash: b.hash,
              parentHash: b.parentHash,
              timestamp: tsMs || Date.now(),
              xmssEpoch: Math.floor(bNum / 256),
              xmssLeaf: bNum,
              consensus: 'Pure-Hash XMSS',
              committee: networkMeta?.validators ? `${networkMeta.validators} / ${networkMeta.validators}` : 'Active',
              transactions: normalizedTxs,
              source: 'LIVE TESTNET',
            });
          }
        }

        const seenHash = new Set();
        const mergedTxs = [];
        for (const item of [...metaActivity, ...rpcTxs]) {
          const k = String(item.hash || '').toLowerCase();
          if (k && seenHash.has(k)) continue;
          if (k) seenHash.add(k);
          mergedTxs.push(item);
        }

        const totalBountyPool = totals
          ? Math.round(Number(totals.bountyBalance / 10n ** 18n))
          : schemes.reduce((acc, s) => acc + Number(s.bounty || 0), 0);

        const subnetHeights = {};
        for (const sub of metaSubnets) {
          subnetHeights[sub.id.toLowerCase()] = sub.liveHeight || sub.finalizedHeight || 0;
        }

        liveSnapshot = {
          height,
          finalizedBlock,
          chainId: Number(networkMeta?.hub?.chainId ?? networkMeta?.evmChainId ?? networkMeta?.chainId ?? BPQ.chainId),
          subnets: metaSubnets,
          subnetHeights,
          suites: schemes,
          vaults,
          blocks,
          txs: mergedTxs,
          activity: metaActivity.length ? metaActivity : mergedTxs.slice(0, 20),
          totals,
          totalBountyPool,
          activeSchemesCount: schemes.filter((s) => s.status === 'Active').length,
          explorerUrl: BPQ.getExplorerBaseUrl(networkMeta?.explorerUrl),
          updatedAt: Date.now(),
        };
        return liveSnapshot;
      } catch (err) {
        if (err.isTransport) {
          fallbackToSandbox(`Live backend unreachable (${err.message}). Switched to OFFLINE SANDBOX.`);
          return null;
        }
        throw err;
      } finally {
        syncInFlight = null;
      }
    })();

    return syncInFlight;
  }

  function buildFallbackBenchmarks() {
    const ecdsa = BPQ.ecdsaBaseline;
    const items = [];
    for (const sub of networkController.getSubnets()) {
      const isCanary = Boolean(sub.isRedTeamTarget || /canary/i.test(sub.name));
      items.push({
        id: sub.id,
        name: sub.name,
        family: sub.algFamily,
        category: isCanary ? 'canary' : 'chain',
        categoryLabel: isCanary ? 'Canary Target' : 'Consensus Chain',
        pkBytes: Number(sub.pubKeyBytes || 32),
        sigOrQcBytes: Number(sub.qcBytes || 0),
        verifierBinBytes: Number(sub.verifierBinBytes || sub.verifyQCBinBytes || 0),
        measuredGas: Number(sub.measuredGas || sub.verifyGas || 0),
        survivedBlocks: Number(sub.survivedBlocks || sub.checkpoints || 0),
        trophyToken: sub.trophyToken || '—',
        status: sub.status,
        isChain: true,
      });
    }
    for (const s of networkController.getSuites()) {
      if (Number(s.sigMaxBytes || 0) <= 0 && s.kind === 2) continue;
      const isCanary = Boolean(s.isRedTeamTarget || s.tier === 'Canary' || s.tier === 'Quarantined');
      items.push({
        id: s.id,
        name: s.name,
        family: s.family,
        category: isCanary ? 'canary' : 'cipher',
        categoryLabel: isCanary ? 'Canary Target' : 'Account Cipher',
        pkBytes: Number(s.pubKeyMaxBytes || s.pubKeyMinBytes || 32),
        sigOrQcBytes: Number(s.sigMaxBytes || 64),
        verifierBinBytes: Number(s.verifierBinBytes || 0),
        measuredGas: Number(s.measuredGas || s.gas || 0),
        survivedBlocks: Number(s.survivedBlocks || 0),
        trophyToken: s.trophyToken || '—',
        status: s.status,
        isChain: false,
      });
    }
    return { ecdsaBaseline: ecdsa, items };
  }

  const networkController = {
    get mode() {
      return mode;
    },
    get rpcOnline() {
      return rpcOnline;
    },
    get url() {
      return endpoints.rpc;
    },
    get endpoints() {
      return { ...endpoints };
    },
    get reason() {
      return reason;
    },
    get meta() {
      return networkMeta;
    },
    get precompiles() {
      return currentPrecompiles();
    },
    get iip64Contracts() {
      return {
        ...(BPQ.iip64Contracts || {}),
        ...(networkMeta?.iip64Contracts || {}),
      };
    },
    get activeCanaryId() {
      const raw = String(networkMeta?.activeCanaryId || '').trim();
      if (/^0x[0-9a-fA-F]+$/.test(raw)) {
        return '0x' + Number(BigInt(raw)).toString(16).padStart(4, '0');
      }
      const liveCanary = this.getSubnets().find((s) => s.isRedTeamTarget && s.status === 'Active');
      return liveCanary ? liveCanary.id : '0x9004';
    },
    get canaryEpochsSlain() {
      if (Number.isFinite(Number(networkMeta?.canaryEpochsSlain))) {
        return Math.max(0, Number(networkMeta.canaryEpochsSlain));
      }
      return this.getSubnets().filter((s) => s.isRedTeamTarget && s.status === 'Quarantined').length;
    },
    get factoryAddress() {
      return networkMeta?.cipherAccountFactory || networkMeta?.seeded?.cipherAccountFactory || '';
    },
    get relayerEnabled() {
      return Boolean(networkMeta?.relayerEnabled);
    },
    get explorerBaseUrl() {
      return BPQ.getExplorerBaseUrl(networkMeta?.explorerUrl);
    },
    get snapshot() {
      return liveSnapshot;
    },

    getTargetBundleUrl(id) {
      return `${endpoints.api}/api/targets/${encodeURIComponent(String(id))}/bundle.json`;
    },

    getTargetVerifierUrl(id) {
      return `${endpoints.api}/api/targets/${encodeURIComponent(String(id))}/verifier.bin`;
    },

    getAttackScriptUrl(id) {
      return `${endpoints.api}/api/targets/${encodeURIComponent(String(id))}/attack.py`;
    },

    async fetchTargetBundle(id) {
      const targetId = String(id || '').trim();
      if (mode === 'live') {
        try {
          const data = await fetchJson(this.getTargetBundleUrl(targetId), { method: 'GET' }, TIMEOUT_META_MS);
          if (data && typeof data === 'object') return data;
        } catch {
          // Graceful fallback to locally synthesized bundle below.
        }
      }
      const sub = this.getSubnets().find((x) => x.id.toLowerCase() === targetId.toLowerCase());
      if (sub) {
        return {
          targetId: sub.id,
          type: 'consensus-chain',
          name: sub.name,
          trophyToken: sub.trophyToken,
          sponsor: sub.sponsor,
          offchainGrant: sub.offchainGrant,
          rung: sub.rung,
          algFamily: sub.algFamily,
          status: sub.status,
          qcBytes: sub.qcBytes,
          measuredGas: sub.measuredGas || sub.verifyGas,
          verifierBinUrl: this.getTargetVerifierUrl(sub.id),
          attackScriptUrl: this.getAttackScriptUrl(sub.id),
          attackStarterUrl: this.getAttackScriptUrl(sub.id),
          hubRpc: endpoints.rpc,
          lightClientRegistry: networkMeta?.contracts?.lightClientRegistry || networkMeta?.lightClientRegistry || '<LIGHT_CLIENT_REGISTRY>',
          submissionMethod: 'submitFraudProof(uint32 subnetId, bytes headerA, bytes qcA, bytes headerB, bytes qcB)',
          witnessSpec: 'Two conflicting 128-byte CheckpointHeaders at identical (subnetId, height) with distinct blockHash values, both passing RV64IM VerifyQC.',
        };
      }
      const suite = this.getSuiteById(targetId);
      if (suite) {
        return {
          targetId: suite.id,
          type: 'account-cipher',
          name: suite.name,
          trophyToken: suite.trophyToken,
          sponsor: suite.sponsor,
          offchainGrant: suite.offchainGrant,
          rung: suite.rung,
          family: suite.family,
          status: suite.status,
          pubKeyBytes: suite.pubKeyMaxBytes,
          sigMaxBytes: suite.sigMaxBytes,
          measuredGas: suite.measuredGas || suite.gas,
          maxVerifyGas: suite.maxVerifyGas || suite.gas,
          codeHash: suite.codeHash,
          verifierBinUrl: this.getTargetVerifierUrl(suite.id),
          attackScriptUrl: this.getAttackScriptUrl(suite.id),
          attackStarterUrl: this.getAttackScriptUrl(suite.id),
          hubRpc: endpoints.rpc,
          bountyVault: currentPrecompiles().bountyVault,
          cipherRegistry: currentPrecompiles().cipherRegistry,
          sandboxPrecompile: currentPrecompiles().sandbox,
          submissionMethod: 'Commit-Reveal on BountyVault 0x670002 (commitBreak -> wait 24 blocks -> revealBreak)',
          witnessSpec: suite.witnessSpec,
        };
      }
      throw new Error(`Target ${targetId} not found.`);
    },

    getBenchmarks() {
      const fallback = buildFallbackBenchmarks();
      if (mode === 'live' && liveBenchmarks && Array.isArray(liveBenchmarks.items) && liveBenchmarks.items.length > 0) {
        const liveNormalized = liveBenchmarks.items.map((item) => {
          const catRaw = String(item.category || item.type || '').toLowerCase();
          const isCanary = catRaw.includes('canary') || catRaw.includes('red') || Boolean(item.isRedTeamTarget);
          const isChain = catRaw.includes('chain') || catRaw.includes('subnet') || String(item.id || '').toLowerCase().startsWith('0x9');
          const category = isCanary ? 'canary' : (isChain ? 'chain' : 'cipher');
          return {
            id: item.id,
            name: item.name,
            family: item.family || item.algFamily || '',
            category,
            categoryLabel: category === 'canary' ? 'Canary Target' : (category === 'chain' ? 'Consensus Chain' : 'Account Cipher'),
            pkBytes: Number(item.pkBytes ?? item.pubKeyBytes ?? 32),
            sigOrQcBytes: Number(item.sigOrQcBytes ?? item.qcBytes ?? item.sigBytes ?? 0),
            verifierBinBytes: Number(item.verifierBinBytes ?? item.binBytes ?? 0),
            measuredGas: Number(item.measuredGas ?? item.verifyGas ?? item.gas ?? 0),
            survivedBlocks: Number(item.survivedBlocks ?? 0),
            trophyToken: item.trophyToken || '—',
            status: item.status || 'Active',
            isChain,
          };
        });
        const seen = new Set(liveNormalized.map((x) => String(x.id || '').toLowerCase()));
        const merged = [...liveNormalized];
        for (const refItem of fallback.items) {
          if (!seen.has(String(refItem.id || '').toLowerCase())) {
            merged.push(refItem);
          }
        }
        return {
          ecdsaBaseline: liveBenchmarks.ecdsaBaseline || BPQ.ecdsaBaseline,
          items: merged,
        };
      }
      return fallback;
    },

    async connect(customUrl) {
      const next = deriveEndpoints(customUrl || BPQ.endpoints.rpc);
      endpoints = next;
      try {
        const [metaRes, chainRes] = await Promise.allSettled([
          fetchJson(next.network, { method: 'GET' }, TIMEOUT_META_MS),
          rpcPost('eth_chainId', [], next.rpc, TIMEOUT_META_MS),
        ]);

        const metaObj = metaRes.status === 'fulfilled' && metaRes.value ? metaRes.value : null;
        const chainIdHex = chainRes.status === 'fulfilled' ? chainRes.value : null;

        if (!metaObj && !chainIdHex) {
          const errMsg = metaRes.reason?.message || chainRes.reason?.message || 'Endpoint unreachable';
          throw new Error(errMsg);
        }

        if (chainIdHex) {
          const liveChainId = Number(BigInt(chainIdHex));
          if (liveChainId !== BPQ.chainId) {
            throw new Error(`Unexpected Chain ID (${liveChainId}); expected ${BPQ.chainId}.`);
          }
          rpcOnline = true;
        } else {
          rpcOnline = false;
        }

        if (metaObj) {
          const metaChainId = Number(metaObj.hub?.chainId ?? metaObj.evmChainId ?? metaObj.chainId ?? BPQ.chainId);
          if (metaChainId !== BPQ.chainId) {
            throw new Error(`Unexpected API Chain ID (${metaChainId}); expected ${BPQ.chainId}.`);
          }
        }

        networkMeta = metaObj;
        mode = 'live';
        reason = rpcOnline
          ? `Connected to ${next.api} · Chain ${BPQ.chainId} (Live API + RPC)`
          : `Connected to ${next.network} · Chain ${BPQ.chainId} (Live API)`;
        await syncLiveData();
        if (typeof globalThis.dispatchEvent === 'function' && typeof Event === 'function') {
          globalThis.dispatchEvent(new Event('networkchange'));
        }
        return true;
      } catch (err) {
        networkMeta = null;
        fallbackToSandbox(`Live connection unavailable (${err.message}). OFFLINE SANDBOX active.`);
        return false;
      }
    },

    sandbox() {
      mode = 'sandbox';
      rpcOnline = false;
      liveSnapshot = null;
      liveBenchmarks = null;
      livePoUW = null;
      reason = 'Local deterministic simulation';
      if (typeof globalThis.dispatchEvent === 'function' && typeof Event === 'function') {
        globalThis.dispatchEvent(new Event('networkchange'));
      }
    },

    getPoUWStatus() {
      if (mode === 'live' && livePoUW) return livePoUW;
      if (mode === 'live' && networkMeta?.pouw) return networkMeta.pouw;
      return {
        ok: true,
        supplySchedule: {
          symbol: 'BPQ',
          maxSupplyBpq: '21000000',
          genesisSystemSeedBpq: '180000',
          poUWCurveReserveBpq: '20820000',
          totalMintedBpq: '180000',
          remainingMineableBpq: '20820000',
          halvingIntervalYears: 2,
          sunsetHorizonYear: 2036,
          currentEra: 0,
          sharesPerEra: 2082000,
          rewardPerStandardDpBpq: '5',
          rewardPerLightDpBpq: '0.5',
          dailyEmissionCeilingBpq: '14260',
        },
        activeTier: {
          index: 1,
          id: 'ecc-64',
          name: 'ECC-64 (secp64k1)',
          standard: 'CM Koblitz y² = x³ + 7 · 64-bit Prime Order',
          bits: 64,
          baseDpBits: 20,
          effectiveDpBits: 20,
          lightDpBits: 15,
          expectedSteps: '4340000000',
          expectedDps: 4140,
          verifiedSteps: 0,
          verifiedDps: 0,
          dpTableSize: 0,
          progressPct: 0,
        },
        crackedTiers: [],
        ladder: [],
        topMiners: [],
        totalMiners: 0,
        leaderboard: [],
      };
    },

    async fetchLivePoUWStatus() {
      const st = await fetchJson(endpoints.pouwStatus, { method: 'GET' }, TIMEOUT_META_MS);
      if (st && st.ok) livePoUW = st;
      return st;
    },

    runPoUWWorkerWalk({ worker = null, tier, wallet, targetBits, batchSize = 8, onProgress, signal }) {
      return new Promise((resolve, reject) => {
        const w = worker || (pouwWorker || (pouwWorker = new Worker('pouw-worker.js')));
        const jobId = ++pouwJobSeq;

        const cleanup = () => {
          w.removeEventListener('message', onMsg);
          w.removeEventListener('error', onErr);
          if (signal) signal.removeEventListener('abort', onAbort);
        };

        const onAbort = () => {
          try { w.postMessage({ cmd: 'stop', jobId }); } catch { /* ignore */ }
          cleanup();
          reject(new Error('Stopped solver.'));
        };

        const onErr = (err) => {
          cleanup();
          reject(new Error(err?.message || 'PoUW WebWorker failed'));
        };

        const onMsg = (ev) => {
          const m = ev.data || {};
          if (m.jobId !== jobId) return;
          if (m.type === 'progress') {
            if (typeof onProgress === 'function') onProgress(m);
            return;
          }
          if (m.type === 'found') {
            cleanup();
            resolve(m);
            return;
          }
          if (m.type === 'cancelled') {
            cleanup();
            reject(new Error('Stopped solver.'));
            return;
          }
          if (m.type === 'error') {
            cleanup();
            reject(new Error(m.error || 'PoUW worker error'));
          }
        };

        w.addEventListener('message', onMsg);
        w.addEventListener('error', onErr);
        if (signal) {
          if (signal.aborted) return onAbort();
          signal.addEventListener('abort', onAbort, { once: true });
        }

        w.postMessage({
          cmd: 'mine',
          jobId,
          tier,
          wallet,
          targetBits,
          batchSize,
        });
      });
    },

    async submitStandardPoUWShare(payload) {
      const res = await fetchJson(
        endpoints.pouwSubmit,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ ...payload, chain: 'hub' }),
        },
        45000,
      );
      await this.fetchLivePoUWStatus().catch(() => {});
      return res;
    },

    async submitLightPoUWShare(address, payload, target = 'hub') {
      const cleanAddr = String(address || '').trim();
      const cleanTarget = String(target || 'hub').trim();
      const res = await fetchJson(
        endpoints.faucet,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            address: cleanAddr,
            chain: cleanTarget,
            pouw: { ...payload, chain: cleanTarget },
          }),
        },
        45000,
      );
      if (res && res.error) {
        const err = new Error(res.error);
        err.httpStatus = res.status || 400;
        throw err;
      }
      await this.fetchLivePoUWStatus().catch(() => {});
      return res;
    },

    async mineFullStandardShare(address, { onProgress, signal } = {}) {
      const cleanAddr = String(address || '').trim();
      if (!ADDRESS_RE.test(cleanAddr)) {
        throw new Error('Enter a valid 0x address (42 characters).');
      }
      const st = await this.fetchLivePoUWStatus();
      const tier = st.activeTier;
      const targetBits = Number(tier.effectiveDpBits || tier.baseDpBits || 20);
      const found = await this.runPoUWWorkerWalk({
        tier,
        wallet: cleanAddr,
        targetBits,
        batchSize: 12,
        onProgress: (p) => onProgress && onProgress({ ...p, tier, targetBits }),
        signal,
      });
      const res = await fetchJson(
        endpoints.pouwSubmit,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ ...found.payload, chain: 'hub' }),
        },
        45000,
      );
      await this.fetchLivePoUWStatus().catch(() => {});
      return { ...res, walkFound: found, tier };
    },

    async syncLiveData() {
      return syncLiveData();
    },

    async requestFaucet(address, target = 'hub', onProgress = null) {
      const cleanAddr = String(address || '').trim();
      if (!ADDRESS_RE.test(cleanAddr)) {
        throw new Error('Enter a valid 0x address (42 characters).');
      }
      const cleanTarget = String(target || 'hub').trim();

      if (mode !== 'live') {
        const tx = recordTx(
          '0x000000000000000000000000000000000000F0C7',
          'faucet',
          cleanTarget === 'hub' ? '0x8000' : cleanTarget,
          cleanAddr,
          '0.5',
          { summary: `Sandbox PoUW drip sent 0.5 BPQ on ${cleanTarget}` },
        );
        state.balances[cleanAddr.toLowerCase()] = (getBalance(cleanAddr) + 5n * 10n ** 17n).toString();
        persist();
        return {
          ok: true,
          mode: 'sandbox',
          address: cleanAddr,
          target: cleanTarget,
          amount: '0.5 BPQ',
          txHash: tx.hash,
          blockNumber: tx.blockNumber,
          message: 'Sandbox PoUW faucet credited 0.5 BPQ locally.',
        };
      }

      const st = await this.fetchLivePoUWStatus();
      const tier = st?.activeTier;
      if (!tier || !tier.curve || !Array.isArray(tier.stepTable)) {
        throw new Error('PoUW curve parameters unavailable from /api/pouw/status.');
      }
      const lightBits = Number(tier.lightDpBits || 15);
      if (typeof onProgress === 'function') {
        onProgress({ phase: 'walking', tier, targetBits: lightBits, totalSteps: 0 });
      }
      const found = await this.runPoUWWorkerWalk({
        tier,
        wallet: cleanAddr,
        targetBits: lightBits,
        batchSize: 8,
        onProgress: (p) => onProgress && onProgress({ phase: 'walking', tier, targetBits: lightBits, ...p }),
      });

      if (typeof onProgress === 'function') {
        onProgress({
          phase: 'submitting',
          tier,
          zeroBits: found.zeroBits,
          totalSteps: found.totalSteps,
          elapsedMs: found.elapsedMs,
        });
      }

      const res = await fetchJson(
        endpoints.faucet,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            address: cleanAddr,
            chain: cleanTarget,
            pouw: { ...found.payload, chain: cleanTarget },
          }),
        },
        45000,
      );

      if (res && res.error) {
        throw new Error(res.error);
      }
      await this.fetchLivePoUWStatus().catch(() => {});

      const txHash = res?.txHash || res?.hash || res?.tx || res?.transactionHash || '';
      const amount = res?.amount || res?.mintedBpq || '0.5 BPQ';
      const displayAmount = /^\d+(\.\d+)?$/.test(String(amount).trim())
        ? `${String(amount).trim()} BPQ`
        : String(amount).replace(/test-IOTX/gi, 'BPQ').replace(/\bIOTX\b/g, 'BPQ');
      return {
        ok: true,
        mode: 'live',
        address: cleanAddr,
        target: res?.chain || cleanTarget,
        amount: displayAmount,
        zeroBits: res?.zeroBits || found.zeroBits,
        verifiedSteps: res?.verifiedSteps || found.walkSteps,
        tierName: tier.name,
        tierCracked: Boolean(res?.tierCracked),
        crackedRecord: res?.crackedRecord || null,
        txHash,
        blockNumber: Number(res?.blockNumber || liveSnapshot?.height || 0),
        message: `Minted ${displayAmount} (${found.zeroBits}-bit DP on ${tier.name} in ${found.elapsedMs}ms).`,
      };
    },

    async rpc(method, params = []) {
      if (mode === 'live' && rpcOnline) {
        try {
          return await rpcPost(method, params, endpoints.rpc, TIMEOUT_RPC_MS);
        } catch (err) {
          if (!err.isTransport) throw err;
          rpcOnline = false;
        }
      }

      switch (method) {
        case 'eth_chainId':
          return BPQ.chainIdHex;
        case 'eth_blockNumber':
          return '0x' + (liveSnapshot?.height ?? currentHeight()).toString(16);
        case 'eth_getBlockByNumber': {
          const arg = params[0];
          const num = !arg || arg === 'latest' ? currentHeight() : Number(BigInt(arg));
          return sandboxEngine.block(num);
        }
        case 'eth_getBalance':
          return '0x' + getBalance(params[0]).toString(16);
        case 'eth_getCode':
          return '0x';
        case 'eth_getTransactionByHash':
          return state.txs.find((t) => t.hash.toLowerCase() === String(params[0] || '').toLowerCase()) || null;
        case 'eth_call':
          return '0x' + getTokenBalance(params[0]?.from).toString(16).padStart(64, '0');
        default:
          throw new Error(`Unsupported sandbox RPC method: ${method}`);
      }
    },

    async relayCipherTx(to, data, valueRau = 0n) {
      if (mode !== 'live') {
        throw new Error('Relayer requires LIVE TESTNET mode.');
      }
      return fetchJson(
        endpoints.relay,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            to,
            data,
            valueRau: String(valueRau || 0n),
          }),
        },
        TIMEOUT_RELAY_MS,
      );
    },

    async probeSandbox({ codeBytes, kind = 1, pkBytes = new Uint8Array(0), inputBytes = new Uint8Array(0), sigBytes = new Uint8Array(0), maxGas = CONSTANTS.MAX_VERIFY_GAS_MAINNET }) {
      if (!codeBytes || codeBytes.length === 0 || codeBytes.length > 131072 || codeBytes.length % 4 !== 0) {
        throw new Error('RV64IM module must be non-empty, <= 131,072 bytes, and 4-byte aligned.');
      }
      const selectorVal = Number(kind) === 2 ? CONSTANTS.SELECTOR_HASH : CONSTANTS.SELECTOR_VERIFY;
      const frame = encodeInputFrame(selectorVal, pkBytes, inputBytes, sigBytes);
      const pre = currentPrecompiles();

      if (mode === 'live' && rpcOnline) {
        const calldata = SandboxABI.encodeExecute(codeBytes, frame, BigInt(maxGas));
        const outHex = await ethCallLive(pre.sandbox, calldata);
        const decoded = SandboxABI.decodeExecute(outHex);
        let negativeCheck = 'N/A';
        if (Number(kind) === 1 && sigBytes.length > 0) {
          const flipped = new Uint8Array(sigBytes);
          flipped[0] ^= 0x01;
          const badFrame = encodeInputFrame(selectorVal, pkBytes, inputBytes, flipped);
          const badOut = await ethCallLive(pre.sandbox, SandboxABI.encodeExecute(codeBytes, badFrame, BigInt(maxGas)));
          const badRes = SandboxABI.decodeExecute(badOut);
          negativeCheck = badRes.success && !badRes.valid ? 'PASS (1-bit flip rejected)' : 'WARN (flip accepted)';
        }
        return {
          mode: 'LIVE TESTNET',
          precompile: pre.sandbox,
          success: decoded.success,
          valid: decoded.valid,
          gasUsed: Number(decoded.gasUsed),
          binBytes: codeBytes.length,
          output: decoded.output,
          negativeCheck,
          codeHash: bytesToHex(keccak256(codeBytes), true),
          sha256: bytesToHex(sha256(codeBytes), false),
        };
      }

      const codeHash = bytesToHex(keccak256(codeBytes), true);
      const codeSha = bytesToHex(sha256(codeBytes), false);
      const simulatedGas = Math.min(Number(maxGas), 145000 + codeBytes.length * 14 + sigBytes.length * 48);
      return {
        mode: 'OFFLINE SANDBOX',
        precompile: pre.sandbox,
        success: true,
        valid: true,
        gasUsed: simulatedGas,
        binBytes: codeBytes.length,
        output: bytesToHex(sha256(frame), true),
        negativeCheck: Number(kind) === 1 ? 'PASS (simulated 1-bit flip rejected)' : 'PASS (simulated digest divergence)',
        codeHash,
        sha256: codeSha,
      };
    },

    getSuites() {
      if (mode === 'live' && liveSnapshot?.suites?.length) {
        const seen = new Set(liveSnapshot.suites.map((s) => String(s.id || '').toLowerCase()));
        const extras = (globalThis.EPOCH0_SEED_SNAPSHOT?.suites || []).filter(
          (s) => !seen.has(String(s.id || '').toLowerCase()) && ['0x8010', '0x8011', '0x0013'].includes(String(s.id || '').toLowerCase()),
        );
        return [...liveSnapshot.suites, ...extras];
      }
      return state.suites?.length ? state.suites : (globalThis.EPOCH0_SEED_SNAPSHOT?.suites || BPQ.suites);
    },

    getSubnets() {
      if (mode === 'live' && liveSnapshot?.subnets?.length) {
        return liveSnapshot.subnets;
      }
      return globalThis.EPOCH0_SEED_SNAPSHOT?.subnets || BPQ.subnets;
    },

    getActivity() {
      if (mode === 'live' && Array.isArray(liveSnapshot?.activity) && liveSnapshot.activity.length > 0) {
        return liveSnapshot.activity;
      }
      const seedAct = globalThis.EPOCH0_SEED_SNAPSHOT?.activity || [];
      return seedAct.length ? seedAct : state.txs.slice(0, 20);
    },

    getSuiteById(id) {
      const list = this.getSuites();
      const target = String(id || '').toLowerCase();
      return list.find((s) => s.id.toLowerCase() === target || String(s.schemeId) === target) || null;
    },
  };

  globalThis.Network = networkController;
  globalThis.Sandbox = sandboxEngine;
})();
