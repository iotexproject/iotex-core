import {
  ADDR,
  Account,
  BUNKERNET_CHAIN_ID,
  BUNKERNET_CHAIN_ID_HEX,
  CONSTANTS,
  Factory,
  KIND_LABELS,
  MODE_LABELS,
  Registry,
  SELECTORS,
  Sandbox,
  TIER_LABELS,
  VAULT_STATUS_LABELS,
  Vault,
  ZERO_BYTES32,
  accountIntentDigest,
  bytesToHex,
  challengeConfigHash,
  commitHash,
  computeCreate2Address,
  detectWotsVariant,
  encodeInputFrame,
  formatIOTX,
  hexToBytes,
  keccak256,
  packCollisionProof,
  parseIOTXToRau,
  sha256,
  strip0x,
  targetDigest,
  wotsBurnStorageKey,
  wotsCanonicalKey,
  wotsKeypairFromSecret,
  wotsLockName,
  wotsMasterKey,
  wotsSignDigest,
} from "./abi.js";

// --- Constants & Limits ---

const RPC_TIMEOUT_MS = 12000;
const ESTIMATE_GAS_TIMEOUT_MS = 35000;
const RELAY_TIMEOUT_MS = 95000;
const CLUSTER_META_TIMEOUT_MS = 5000;
const DISCOVERY_BATCH_SIZE = 8;
const VAULT_PAGE_SIZE = 25;
const LOG_CHUNK_BLOCKS = 1500n;

const COMMIT_STORAGE_KEY = "bunkernet_arena_pending_commits_v1";
const COMMIT_ATTEMPT_PREFIX = "bunkernet_arena_commit_attempt_v2:";
const POOL_INDEX_PREFIX = "bunkernet_arena_pool_index_v1:";
const WOTS_SIGNED_STORAGE_KEY = "bunkernet_arena_wots_signed_v1";
const WOTS_SIGNED_KEY_PREFIX = "bunkernet_arena_wots_key_v2:";

const BREAK_COMMITTED_TOPIC = bytesToHex(
  keccak256("BreakCommitted(uint64,uint64,address,bytes32)"),
  true,
).toLowerCase();

// --- State ---

const state = {
  rpcUrl: window.location.protocol.startsWith("http") ? "/rpc" : "http://127.0.0.1:15014",
  chainId: null,
  blockNumber: 0n,
  finalizedBlock: 0n,
  lastRenderedBlock: null,
  needsRefresh: true,
  schemes: [],
  schemeCache: new Map(),          // schemeId -> full record
  schemeImmutableCache: new Map(), // schemeId -> immutable fields
  knownMaxSchemeId: 0x7fff,
  vaults: [],
  vaultCache: new Map(),           // vaultId (bigint) -> full vault record
  knownMaxVaultId: 0n,
  vaultPools: new Map(),           // vaultId (bigint) -> { shield: bigint, sword: bigint, tickets: number }
  vaultFilter: "all",
  vaultVisibleLimit: VAULT_PAGE_SIZE,
  lastScannedBlock: 0n,
  instanceBlock1Hash: null,
  instanceId: null,
  poolIndexLoadedHash: null,
  totals: null,
  walletAddress: null,
  pendingCreditRau: 0n,
  studioCode: null,
  studioCodeName: "",
  pendingAnchor: null,
  clusterMeta: null,
  lastClusterFactory: "",
  smartAccount: {
    address: "",
    deployed: false,
    balanceRau: 0n,
    nonce: null,
    nonceKnown: false,
    nonceError: false,
    onChainSchemeId: 0,
    onChainSchemeKnown: false,
  },
  wotsSignedDigests: new Map(), // `${variant}:${secretHex}` -> { digest, inFlight }
  reqCounter: 0,
  refreshGen: 0,
  refreshTimer: null,
  refreshInFlight: null,
  activePollController: null,
  committingVaults: new Set(),
  openRevealModal: null,
};

// --- DOM References ---

const els = {
  rpcPresetSelect: document.getElementById("rpcPresetSelect"),
  rpcUrlInput: document.getElementById("rpcUrlInput"),
  rpcApplyBtn: document.getElementById("rpcApplyBtn"),
  chainBadge: document.getElementById("chainBadge"),
  pqTlsBadge: document.getElementById("pqTlsBadge"),
  walletConnectBtn: document.getElementById("walletConnectBtn"),
  blockHeightVal: document.getElementById("blockHeightVal"),
  finalizedBlockVal: document.getElementById("finalizedBlockVal"),
  burnBalanceVal: document.getElementById("burnBalanceVal"),
  totalBountyVal: document.getElementById("totalBountyVal"),
  accountingSummarySub: document.getElementById("accountingSummarySub"),
  walletAddrVal: document.getElementById("walletAddrVal"),
  walletBalVal: document.getElementById("walletBalVal"),
  pendingCreditVal: document.getElementById("pendingCreditVal"),
  claimCreditBtn: document.getElementById("claimCreditBtn"),
  tabArenaBtn: document.getElementById("tabArenaBtn"),
  tabSmartAccountBtn: document.getElementById("tabSmartAccountBtn"),
  factoryHeaderBadge: document.getElementById("factoryHeaderBadge"),
  arenaStudioSection: document.getElementById("arenaStudioSection"),
  smartAccountSection: document.getElementById("smartAccountSection"),
  refreshArenaBtn: document.getElementById("refreshArenaBtn"),
  cipherTableBody: document.getElementById("cipherTableBody"),
  vaultFilterSelect: document.getElementById("vaultFilterSelect"),
  vaultCountText: document.getElementById("vaultCountText"),
  vaultList: document.getElementById("vaultList"),
  vaultPaginationRow: document.getElementById("vaultPaginationRow"),
  vaultLoadMoreBtn: document.getElementById("vaultLoadMoreBtn"),
  loadSampleBtn: document.getElementById("loadSampleBtn"),
  binFileInput: document.getElementById("binFileInput"),
  binFileMeta: document.getElementById("binFileMeta"),
  studioKind: document.getElementById("studioKind"),
  studioMaxGas: document.getElementById("studioMaxGas"),
  studioPkMin: document.getElementById("studioPkMin"),
  studioPkMax: document.getElementById("studioPkMax"),
  studioSigMax: document.getElementById("studioSigMax"),
  studioDigest: document.getElementById("studioDigest"),
  studioPubKey: document.getElementById("studioPubKey"),
  studioSig: document.getElementById("studioSig"),
  sandboxTestBtn: document.getElementById("sandboxTestBtn"),
  publishCipherBtn: document.getElementById("publishCipherBtn"),
  sandboxStatusText: document.getElementById("sandboxStatusText"),
  sandboxGasText: document.getElementById("sandboxGasText"),
  sandboxGasFill: document.getElementById("sandboxGasFill"),
  sandboxDetailsText: document.getElementById("sandboxDetailsText"),
  vaultSchemeId: document.getElementById("vaultSchemeId"),
  vaultMode: document.getElementById("vaultMode"),
  vaultBountyIOTX: document.getElementById("vaultBountyIOTX"),
  vaultSeedOrPk: document.getElementById("vaultSeedOrPk"),
  sigSelfTestRow: document.getElementById("sigSelfTestRow"),
  vaultSigA: document.getElementById("vaultSigA"),
  vaultSigB: document.getElementById("vaultSigB"),
  vaultCorpusURI: document.getElementById("vaultCorpusURI"),
  reserveChallengeBtn: document.getElementById("reserveChallengeBtn"),
  createVaultBtn: document.getElementById("createVaultBtn"),
  vaultAnchorStatus: document.getElementById("vaultAnchorStatus"),
  activityLog: document.getElementById("activityLog"),
  modalBackdrop: document.getElementById("actionModalBackdrop"),
  modalTitle: document.getElementById("modalTitle"),
  modalBody: document.getElementById("modalBody"),
  modalCloseBtn: document.getElementById("modalCloseBtn"),

  // Smart Account Wallet (0x64000B)
  saLoadDemoBtn: document.getElementById("saLoadDemoBtn"),
  saFactoryInput: document.getElementById("saFactoryInput"),
  saRouteSelect: document.getElementById("saRouteSelect"),
  saSchemeSelect: document.getElementById("saSchemeSelect"),
  saSchemeIdInput: document.getElementById("saSchemeIdInput"),
  saSignerModeSelect: document.getElementById("saSignerModeSelect"),
  saWotsVariantSelect: document.getElementById("saWotsVariantSelect"),
  saWotsControls: document.getElementById("saWotsControls"),
  saSecretHexInput: document.getElementById("saSecretHexInput"),
  saGenKeyBtn: document.getElementById("saGenKeyBtn"),
  saPubKeyInput: document.getElementById("saPubKeyInput"),
  saSaltInput: document.getElementById("saSaltInput"),
  saRandomSaltBtn: document.getElementById("saRandomSaltBtn"),
  saRecoverySchemeInput: document.getElementById("saRecoverySchemeInput"),
  saRecoveryHashInput: document.getElementById("saRecoveryHashInput"),
  saComputeAddrBtn: document.getElementById("saComputeAddrBtn"),
  saRefreshAcctBtn: document.getElementById("saRefreshAcctBtn"),
  saComputedAddrVal: document.getElementById("saComputedAddrVal"),
  saDeployStatusBadge: document.getElementById("saDeployStatusBadge"),
  saAccountBalanceVal: document.getElementById("saAccountBalanceVal"),
  saAccountNonceVal: document.getElementById("saAccountNonceVal"),
  saAccountOnChainSchemeVal: document.getElementById("saAccountOnChainSchemeVal"),
  saCreateFundIOTX: document.getElementById("saCreateFundIOTX"),
  saCreateAccountBtn: document.getElementById("saCreateAccountBtn"),
  saTopUpIOTX: document.getElementById("saTopUpIOTX"),
  saFundWalletBtn: document.getElementById("saFundWalletBtn"),
  saExecToInput: document.getElementById("saExecToInput"),
  saExecValueInput: document.getElementById("saExecValueInput"),
  saExecDeadlineInput: document.getElementById("saExecDeadlineInput"),
  saExecDataInput: document.getElementById("saExecDataInput"),
  saIntentDigestVal: document.getElementById("saIntentDigestVal"),
  saSignIntentBtn: document.getElementById("saSignIntentBtn"),
  saExecuteBtn: document.getElementById("saExecuteBtn"),
  saExecSigInput: document.getElementById("saExecSigInput"),
  saActivityLog: document.getElementById("saActivityLog"),
};

// --- Logging & Local Storage ---

function logActivity(msg) {
  const ts = new Date().toLocaleTimeString();
  const prev = els.activityLog.textContent;
  const lines = prev ? prev.split("\n") : [];
  lines.unshift(`[${ts}] ${msg}`);
  els.activityLog.textContent = lines.slice(0, 40).join("\n");
}

function logSmartAccountActivity(msg) {
  if (!els.saActivityLog) return;
  const ts = new Date().toLocaleTimeString();
  const prev = els.saActivityLog.textContent;
  const lines = prev ? prev.split("\n") : [];
  lines.unshift(`[${ts}] ${msg}`);
  els.saActivityLog.textContent = lines.slice(0, 40).join("\n");
}

function loadPoolIndex(instanceHash, tipBlock) {
  if (!instanceHash) return false;
  try {
    const raw = localStorage.getItem(POOL_INDEX_PREFIX + instanceHash.toLowerCase());
    if (!raw) return false;
    const parsed = JSON.parse(raw);
    const scanned = BigInt(parsed.lastScannedBlock || "0");
    if (scanned > tipBlock) {
      return false;
    }
    state.vaultPools.clear();
    for (const [vidStr, entry] of Object.entries(parsed.pools || {})) {
      state.vaultPools.set(BigInt(vidStr), {
        shield: BigInt(entry.shield || "0"),
        sword: BigInt(entry.sword || "0"),
        tickets: Number(entry.tickets || 0),
      });
    }
    state.lastScannedBlock = scanned;
    state.poolIndexLoadedHash = instanceHash;
    return true;
  } catch {
    return false;
  }
}

function savePoolIndex(instanceHash) {
  if (!instanceHash) return;
  try {
    const pools = {};
    for (const [vid, entry] of state.vaultPools.entries()) {
      pools[String(vid)] = {
        shield: entry.shield.toString(),
        sword: entry.sword.toString(),
        tickets: entry.tickets,
      };
    }
    localStorage.setItem(
      POOL_INDEX_PREFIX + instanceHash.toLowerCase(),
      JSON.stringify({
        lastScannedBlock: state.lastScannedBlock.toString(),
        pools,
      }),
    );
  } catch {
    // Ignore storage quota / privacy-mode errors.
  }
}

function commitStorageKey(vaultId, caller = state.walletAddress) {
  const net = (state.instanceBlock1Hash || state.rpcUrl || "default").toLowerCase();
  const who = (caller || "anon").toLowerCase();
  return `${net}:${who}:${String(vaultId)}`;
}

function commitAttemptStorageKey(vaultKey, attemptId) {
  return `${COMMIT_ATTEMPT_PREFIX}${vaultKey}:${attemptId}`;
}

function loadLegacyCommits() {
  try {
    return JSON.parse(localStorage.getItem(COMMIT_STORAGE_KEY) || "{}");
  } catch {
    return {};
  }
}

function migrateLegacyCommitForVaultKey(vaultKey) {
  try {
    const all = loadLegacyCommits();
    const legacy = all[vaultKey];
    if (!legacy) return;
    const attemptId = legacy.attemptId || "legacy";
    const destKey = commitAttemptStorageKey(vaultKey, attemptId);
    if (!localStorage.getItem(destKey)) {
      localStorage.setItem(destKey, JSON.stringify({ ...legacy, attemptId }));
    }
    delete all[vaultKey];
    if (Object.keys(all).length === 0) {
      localStorage.removeItem(COMMIT_STORAGE_KEY);
    } else {
      localStorage.setItem(COMMIT_STORAGE_KEY, JSON.stringify(all));
    }
  } catch {
    // Preserve best-effort migration without dropping legacy entry on read errors.
  }
}

function listCommitAttemptsForVaultKey(vaultKey) {
  migrateLegacyCommitForVaultKey(vaultKey);
  const prefix = `${COMMIT_ATTEMPT_PREFIX}${vaultKey}:`;
  const attempts = [];
  for (let i = 0; i < localStorage.length; i++) {
    const k = localStorage.key(i);
    if (!k || !k.startsWith(prefix)) continue;
    try {
      const raw = localStorage.getItem(k);
      if (!raw) continue;
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === "object" && parsed.attemptId) {
        attempts.push(parsed);
      }
    } catch {
      // Ignore corrupt unrelated entry cleanly.
    }
  }
  const rank = (s) => (s === "confirmed" ? 0 : s === "submitted" ? 1 : 2);
  attempts.sort((a, b) => rank(a.status) - rank(b.status) || Number(b.createdAt || 0) - Number(a.createdAt || 0));
  return attempts;
}

function getCommitAttempt(vaultKey, attemptId) {
  if (!attemptId) return null;
  try {
    const raw = localStorage.getItem(commitAttemptStorageKey(vaultKey, attemptId));
    if (!raw) return null;
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === "object" && parsed.attemptId === attemptId ? parsed : null;
  } catch {
    return null;
  }
}

function createCommitAttempt(vaultKey, entry) {
  if (!entry?.attemptId) {
    throw new Error("Missing attemptId for commit attempt");
  }
  const key = commitAttemptStorageKey(vaultKey, entry.attemptId);
  localStorage.setItem(key, JSON.stringify(entry));
}

function updateCommitAttemptIfMatch(vaultKey, attemptId, patch) {
  const cur = getCommitAttempt(vaultKey, attemptId);
  if (!cur || cur.attemptId !== attemptId) {
    return null;
  }
  const next = { ...cur, ...patch, attemptId };
  localStorage.setItem(commitAttemptStorageKey(vaultKey, attemptId), JSON.stringify(next));
  return next;
}

function clearCommitAttemptIfMatch(vaultKey, attemptId) {
  const cur = getCommitAttempt(vaultKey, attemptId);
  if (!cur || cur.attemptId !== attemptId) {
    return;
  }
  localStorage.removeItem(commitAttemptStorageKey(vaultKey, attemptId));
}

function clearAllCommitsForVaultKey(vaultKey) {
  for (const att of listCommitAttemptsForVaultKey(vaultKey)) {
    localStorage.removeItem(commitAttemptStorageKey(vaultKey, att.attemptId));
  }
}

function getPendingCommit(vaultId, caller = state.walletAddress) {
  if (!caller) return null;
  const attempts = listCommitAttemptsForVaultKey(commitStorageKey(vaultId, caller));
  return attempts.length > 0 ? attempts[0] : null;
}

const commitLockQueues = new Map();

async function withCrossTabCommitLock(vaultKey, fn) {
  if (typeof globalThis.navigator !== "undefined" && typeof globalThis.navigator?.locks?.request === "function") {
    return globalThis.navigator.locks.request(`bunkernet_commit_${vaultKey}`, fn);
  }
  const prev = commitLockQueues.get(vaultKey) || Promise.resolve();
  let release;
  const gate = new Promise((r) => {
    release = r;
  });
  const chained = prev.then(() => gate);
  commitLockQueues.set(vaultKey, chained);
  await prev;
  try {
    return await fn();
  } finally {
    release();
    if (commitLockQueues.get(vaultKey) === chained) {
      commitLockQueues.delete(vaultKey);
    }
  }
}

// --- Abortable Fetch & JSON-RPC Helpers ---

async function fetchJsonWithDeadline(url, init = {}, timeoutMs = RPC_TIMEOUT_MS, externalSignal = null) {
  const ctrl = new AbortController();
  let timedOut = false;
  const onExternalAbort = () => {
    ctrl.abort(externalSignal?.reason || new Error("Request aborted"));
  };
  if (externalSignal) {
    if (externalSignal.aborted) {
      ctrl.abort(externalSignal.reason || new Error("Request aborted"));
    } else {
      externalSignal.addEventListener("abort", onExternalAbort, { once: true });
    }
  }
  const timer = setTimeout(() => {
    timedOut = true;
    ctrl.abort(new Error(`RPC request timed out after ${timeoutMs}ms`));
  }, timeoutMs);
  try {
    const res = await fetch(url, { ...init, signal: ctrl.signal });
    if (!res.ok) {
      const text = await res.text().catch(() => "");
      return { ok: false, status: res.status, text, data: null };
    }
    const data = await res.json();
    return { ok: true, status: res.status, text: "", data };
  } catch (err) {
    if (timedOut) {
      throw new Error(`RPC request timed out after ${timeoutMs}ms`);
    }
    throw err;
  } finally {
    clearTimeout(timer);
    if (externalSignal) {
      externalSignal.removeEventListener("abort", onExternalAbort);
    }
  }
}

async function rpcCall(method, params = [], rpcEndpoint = state.rpcUrl, options = {}) {
  const { timeoutMs = RPC_TIMEOUT_MS, signal = null } = options;
  const res = await fetchJsonWithDeadline(
    rpcEndpoint,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: ++state.reqCounter,
        method,
        params,
      }),
    },
    timeoutMs,
    signal,
  );
  if (!res.ok) {
    throw new Error(`HTTP ${res.status}: ${res.text}`);
  }
  const payload = res.data;
  if (payload.error) {
    throw new Error(payload.error.message || `RPC error ${payload.error.code}`);
  }
  return payload.result;
}

async function ethCall(to, data, gas = "0x4c4b400", rpcEndpoint = state.rpcUrl, options = {}) {
  return rpcCall("eth_call", [{ to, data, gas }, "latest"], rpcEndpoint, options);
}

async function mapWithConcurrency(items, concurrency, fn, signal = null) {
  if (items.length === 0) return [];
  const results = new Array(items.length);
  let nextIdx = 0;
  const workerCount = Math.min(concurrency, items.length);
  const workers = Array.from({ length: workerCount }, async () => {
    while (true) {
      if (signal?.aborted) return;
      const idx = nextIdx++;
      if (idx >= items.length) return;
      results[idx] = await fn(items[idx], idx);
    }
  });
  await Promise.all(workers);
  return results;
}

function resetChainDiscoveryCaches() {
  state.lastRenderedBlock = null;
  state.needsRefresh = true;
  state.lastScannedBlock = 0n;
  state.poolIndexLoadedHash = null;
  state.totals = null;
  state.schemes = [];
  state.schemeCache.clear();
  state.schemeImmutableCache.clear();
  state.knownMaxSchemeId = 0x7fff;
  state.vaults = [];
  state.vaultCache.clear();
  state.knownMaxVaultId = 0n;
  state.vaultPools.clear();
  state.pendingAnchor = null;
  state.vaultVisibleLimit = VAULT_PAGE_SIZE;
  state.clusterMeta = null;
  if (els.saLoadDemoBtn) {
    els.saLoadDemoBtn.disabled = true;
  }
  state.smartAccount.deployed = false;
  state.smartAccount.nonce = null;
  state.smartAccount.nonceKnown = false;
  state.smartAccount.nonceError = false;
  state.smartAccount.onChainSchemeId = 0;
  state.smartAccount.onChainSchemeKnown = false;
}

// --- Wallet & Transaction Helpers ---

function effectiveWalletRpcUrl(rpcEndpoint = state.rpcUrl) {
  if (rpcEndpoint.startsWith("/")) {
    return `${window.location.origin}${rpcEndpoint}`;
  }
  return rpcEndpoint;
}

function isUserRejectedError(err) {
  if (!err) return false;
  const codes = [err.code, err?.cause?.code, err?.info?.error?.code, err?.data?.code];
  if (codes.some((c) => Number(c) === 4001)) return true;
  const msg = String(err.message || err).toLowerCase();
  return msg.includes("user rejected") || msg.includes("user denied transaction signature");
}

async function assertWalletMatchesDashboardNetwork(expectedBlock1Hash = state.instanceBlock1Hash, rpcEndpoint = state.rpcUrl) {
  if (!window.ethereum) return;
  let targetHash = expectedBlock1Hash;
  if (!targetHash) {
    const targetBlk1 = await rpcCall("eth_getBlockByNumber", ["0x1", false], rpcEndpoint).catch(() => null);
    if (!targetBlk1 || !targetBlk1.hash) {
      throw new Error(
        `Target BunkerNet instance block #1 hash is unavailable at ${effectiveWalletRpcUrl(rpcEndpoint)}; wait for block #1 before submitting transactions.`,
      );
    }
    targetHash = targetBlk1.hash;
  }
  let walletBlk1 = null;
  try {
    walletBlk1 = await window.ethereum.request({
      method: "eth_getBlockByNumber",
      params: ["0x1", false],
    });
  } catch (err) {
    throw new Error(
      `Unable to verify MetaMask BunkerNet instance (block #1 check failed: ${err && err.message ? err.message : String(err)}).`,
    );
  }
  if (!walletBlk1 || !walletBlk1.hash) {
    throw new Error(
      `MetaMask returned no block #1 for ChainID 4691. Verify MetaMask RPC URL points to ${effectiveWalletRpcUrl(rpcEndpoint)}.`,
    );
  }
  if (walletBlk1.hash.toLowerCase() !== targetHash.toLowerCase()) {
    throw new Error(
      `MetaMask ChainID 4691 points to a different BunkerNet instance (block #1 ${shortHex(walletBlk1.hash)} vs target ${shortHex(targetHash)}). Update MetaMask RPC URL to ${effectiveWalletRpcUrl(rpcEndpoint)}.`,
    );
  }
}

async function connectWallet() {
  if (!window.ethereum) {
    logActivity("No Web3 wallet detected (window.ethereum missing). Install MetaMask to sign transactions.");
    alert("MetaMask (window.ethereum) not found in this browser.");
    return;
  }
  try {
    const rpcForWallet = effectiveWalletRpcUrl();
    try {
      await window.ethereum.request({
        method: "wallet_switchEthereumChain",
        params: [{ chainId: BUNKERNET_CHAIN_ID_HEX }],
      });
    } catch {
      await window.ethereum.request({
        method: "wallet_addEthereumChain",
        params: [
          {
            chainId: BUNKERNET_CHAIN_ID_HEX,
            chainName: "IoTeX BunkerNet",
            nativeCurrency: {
              name: "IOTX",
              symbol: "IOTX",
              decimals: 18,
            },
            rpcUrls: [rpcForWallet],
          },
        ],
      });
    }

    const accounts = await window.ethereum.request({ method: "eth_requestAccounts" });
    if (accounts && accounts.length > 0) {
      await assertWalletMatchesDashboardNetwork();
      state.walletAddress = accounts[0];
      els.walletConnectBtn.textContent = shortAddr(state.walletAddress);
      logActivity(`Connected MetaMask wallet ${state.walletAddress} on ChainID ${BUNKERNET_CHAIN_ID}.`);
      renderVaults();
      await refreshWalletBalance();
    }
  } catch (err) {
    logActivity(`Wallet connection error: ${err.message}`);
    alert(err.message);
  }
}

async function refreshWalletBalance(rpcEndpoint = state.rpcUrl, signal = null) {
  if (!state.walletAddress) {
    state.pendingCreditRau = 0n;
    if (els.pendingCreditVal) els.pendingCreditVal.textContent = "Credit: 0 IOTX";
    if (els.claimCreditBtn) els.claimCreditBtn.disabled = true;
    return;
  }
  try {
    const [balHex, creditHex] = await Promise.all([
      rpcCall("eth_getBalance", [state.walletAddress, "latest"], rpcEndpoint, { signal }),
      ethCall(ADDR.VAULT, Vault.encodePendingCredit(state.walletAddress), "0x4c4b400", rpcEndpoint, { signal }).catch(() => null),
    ]);
    if (rpcEndpoint !== state.rpcUrl || signal?.aborted) return;
    const bal = BigInt(balHex || "0x0");
    els.walletAddrVal.textContent = shortAddr(state.walletAddress);
    els.walletBalVal.textContent = `${formatIOTX(bal, 4)} IOTX`;
    const pendingCredit = creditHex ? Vault.decodePendingCredit(creditHex) : 0n;
    state.pendingCreditRau = pendingCredit;
    if (els.pendingCreditVal) {
      els.pendingCreditVal.textContent = `Credit: ${formatIOTX(pendingCredit, 4)} IOTX`;
    }
    if (els.claimCreditBtn) {
      els.claimCreditBtn.disabled = pendingCredit <= 0n;
    }
  } catch {
    if (rpcEndpoint === state.rpcUrl && !signal?.aborted) {
      els.walletBalVal.textContent = "Balance unavailable";
    }
  }
}

async function estimateTxGas({ from, to, data, valueRau = 0n, fallbackGas = 10000000n, rpcEndpoint = state.rpcUrl }) {
  const maxActionGas = CONSTANTS.MAX_ACTION_GAS; // 80,000,000n
  let est = 0n;
  try {
    const estHex = await rpcCall(
      "eth_estimateGas",
      [
        {
          from,
          to,
          data,
          value: "0x" + valueRau.toString(16),
        },
        "latest",
      ],
      rpcEndpoint,
      { timeoutMs: ESTIMATE_GAS_TIMEOUT_MS },
    );
    est = BigInt(estHex || "0x0");
  } catch {
    // Fall back to explicit safe upper bound when pre-flight estimation is unavailable.
    return fallbackGas > maxActionGas ? maxActionGas : fallbackGas;
  }
  if (est > 0n) {
    if (est > maxActionGas) {
      throw new Error(
        `Estimated gas ${est.toLocaleString("en-US")} exceeds BunkerNet ActionGasLimit (${maxActionGas.toLocaleString("en-US")}).`,
      );
    }
    const padded = (est * 12n) / 10n + 25000n;
    return padded > maxActionGas ? maxActionGas : padded;
  }
  return fallbackGas > maxActionGas ? maxActionGas : fallbackGas;
}

async function sendWalletTx({
  to,
  data,
  valueRau = 0n,
  gas = null,
  fallbackGas = 24000000n,
  expectedFrom = null,
  rpcEndpoint = null,
  expectedInstanceHash = null,
  onSubmitted = null,
}) {
  if (!window.ethereum || !state.walletAddress) {
    await connectWallet();
    if (!state.walletAddress) {
      const e = new Error("Wallet not connected");
      e.preBroadcastRejected = true;
      throw e;
    }
  }
  const targetRpc = rpcEndpoint || state.rpcUrl;
  const targetInstanceHash = expectedInstanceHash || state.instanceBlock1Hash;
  const accounts = await window.ethereum.request({ method: "eth_accounts" }).catch(() => null);
  const activeFrom = accounts && accounts.length > 0 ? accounts[0] : state.walletAddress;
  if (!activeFrom) {
    const e = new Error("Wallet not connected");
    e.preBroadcastRejected = true;
    throw e;
  }
  state.walletAddress = activeFrom;
  if (expectedFrom && activeFrom.toLowerCase() !== expectedFrom.toLowerCase()) {
    const e = new Error(`Connected wallet (${shortAddr(activeFrom)}) does not match required owner (${shortAddr(expectedFrom)}).`);
    e.preBroadcastRejected = true;
    throw e;
  }
  const chainIdHex = await window.ethereum.request({ method: "eth_chainId" });
  if (BigInt(chainIdHex) !== BigInt(BUNKERNET_CHAIN_ID)) {
    await window.ethereum.request({
      method: "wallet_switchEthereumChain",
      params: [{ chainId: BUNKERNET_CHAIN_ID_HEX }],
    });
  }
  try {
    await assertWalletMatchesDashboardNetwork(targetInstanceHash, targetRpc);
  } catch (err) {
    err.preBroadcastRejected = true;
    throw err;
  }
  const txGas = gas !== null
    ? gas
    : await estimateTxGas({ from: activeFrom, to, data, valueRau, fallbackGas, rpcEndpoint: targetRpc });
  const gasPriceHex = await rpcCall("eth_gasPrice", [], targetRpc).catch(() => "0xe8d4a51000");
  const txParams = {
    from: activeFrom,
    to,
    data,
    value: "0x" + valueRau.toString(16),
    gas: "0x" + txGas.toString(16),
    gasPrice: gasPriceHex,
  };

  let txHash;
  try {
    txHash = await window.ethereum.request({
      method: "eth_sendTransaction",
      params: [txParams],
    });
  } catch (sendErr) {
    if (isUserRejectedError(sendErr)) {
      sendErr.preBroadcastRejected = true;
    }
    throw sendErr;
  }
  logActivity(`Tx submitted: ${txHash}`);
  if (typeof onSubmitted === "function") {
    onSubmitted(txHash);
  }
  const receipt = await waitForReceipt(txHash, 90000, targetRpc);
  if (BigInt(receipt.status || "0x0") !== 1n) {
    const revErr = new Error(`Transaction reverted: ${txHash}`);
    revErr.txRevertedOnChain = true;
    revErr.txHash = txHash;
    throw revErr;
  }
  logActivity(`Tx confirmed in block #${BigInt(receipt.blockNumber)} (${txHash})`);
  state.needsRefresh = true;
  return receipt;
}

async function waitForReceipt(txHash, timeoutMs = 90000, rpcEndpoint = state.rpcUrl) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const rcpt = await rpcCall("eth_getTransactionReceipt", [txHash], rpcEndpoint).catch(() => null);
    if (rcpt && rcpt.blockNumber) {
      return rcpt;
    }
    await new Promise((r) => setTimeout(r, 400));
  }
  throw new Error(`Timeout waiting for receipt ${txHash}`);
}

// --- Incremental, Cached, Bounded-Concurrency Chain Discovery ---

function isExecutionRevertError(err) {
  const msg = String(err && err.message ? err.message : err);
  return /revert/i.test(msg);
}

function mergeSchemeRecord(rawRec, survived, hadActiveVault = false) {
  let imm = state.schemeImmutableCache.get(rawRec.schemeId);
  if (!imm) {
    imm = {
      schemeId: rawRec.schemeId,
      kind: rawRec.kind,
      codeHash: rawRec.codeHash,
      pubKeyMinBytes: rawRec.pubKeyMinBytes,
      pubKeyMaxBytes: rawRec.pubKeyMaxBytes,
      sigMaxBytes: rawRec.sigMaxBytes,
      maxVerifyGas: rawRec.maxVerifyGas,
      registrant: rawRec.registrant,
      registeredBlock: rawRec.registeredBlock,
      metadataURI: rawRec.metadataURI,
    };
    state.schemeImmutableCache.set(rawRec.schemeId, imm);
  }
  return {
    ...imm,
    tier: rawRec.tier,
    tierUpdatedBlock: rawRec.tierUpdatedBlock,
    survivedBlocks: survived,
    hadActiveVault,
  };
}

async function fetchSchemeRecord(id, activeVaultSchemeSet, rpcEndpoint, signal, gen = state.refreshGen) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || Boolean(signal?.aborted);
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const isActive = activeVaultSchemeSet.has(id);
  const cached = state.schemeCache.get(id);
  // Skip once settled: quarantined schemes without active vaults whose final exposure was already refreshed.
  if (cached && cached.tier === 5 && !isActive && !cached.hadActiveVault) {
    return cached;
  }
  const hex = await ethCall(ADDR.REGISTRY, Registry.encodeGetScheme(id), "0x4c4b400", rpcEndpoint, { signal });
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const rec = Registry.decodeGetScheme(hex);
  let survived = cached ? cached.survivedBlocks : 0n;
  // Refresh on first fetch, while an active vault exists, or on the final poll when tier/active status settles.
  if (!cached || isActive || rec.tier !== cached.tier || Boolean(cached.hadActiveVault)) {
    try {
      const sHex = await ethCall(ADDR.VAULT, Vault.encodeSchemeSurvivedBountyBlocks(id), "0x4c4b400", rpcEndpoint, { signal });
      survived = Vault.decodeSchemeSurvivedBountyBlocks(sHex);
    } catch (err) {
      if (isStale() || err?.name === "AbortError") throw err;
      survived = cached ? cached.survivedBlocks : 0n;
    }
  }
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const merged = mergeSchemeRecord(rec, survived, isActive);
  state.schemeCache.set(id, merged);
  return merged;
}

async function discoverSchemesIncremental(activeVaultSchemeSet, rpcEndpoint = state.rpcUrl, signal = null, gen = state.refreshGen) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || Boolean(signal?.aborted);
  const knownIds = [0x0012];
  for (let id = 0x8000; id <= state.knownMaxSchemeId; id++) {
    knownIds.push(id);
  }

  const fetchedKnown = await mapWithConcurrency(
    knownIds,
    DISCOVERY_BATCH_SIZE,
    async (id) => {
      try {
        return await fetchSchemeRecord(id, activeVaultSchemeSet, rpcEndpoint, signal, gen);
      } catch (err) {
        if (!isStale() && isExecutionRevertError(err)) {
          return null;
        }
        throw err;
      }
    },
    signal,
  );
  if (isStale()) return [];

  const schemes = fetchedKnown.filter(Boolean);

  // Incrementally probe newly registered schemes above knownMaxSchemeId in bounded batches.
  let probeStart = Math.max(0x8000, state.knownMaxSchemeId + 1);
  while (probeStart <= 0xffff && !isStale()) {
    const batchIds = [];
    for (let i = 0; i < DISCOVERY_BATCH_SIZE && probeStart + i <= 0xffff; i++) {
      batchIds.push(probeStart + i);
    }
    const batchRes = await mapWithConcurrency(
      batchIds,
      DISCOVERY_BATCH_SIZE,
      async (id) => {
        try {
          return await fetchSchemeRecord(id, activeVaultSchemeSet, rpcEndpoint, signal, gen);
        } catch (err) {
          if (!isStale() && isExecutionRevertError(err)) {
            return null;
          }
          throw err;
        }
      },
      signal,
    );
    if (isStale()) return schemes;
    let hitEnd = false;
    for (const item of batchRes) {
      if (!item) {
        hitEnd = true;
        break;
      }
      schemes.push(item);
      if (item.schemeId > state.knownMaxSchemeId) {
        state.knownMaxSchemeId = item.schemeId;
      }
    }
    if (hitEnd) break;
    probeStart += batchIds.length;
  }

  return schemes;
}

async function fetchVaultRecord(id, rpcEndpoint, signal, gen = state.refreshGen) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || Boolean(signal?.aborted);
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const cached = state.vaultCache.get(id);
  // Skip deep RPC refresh for settled Withdrawn vaults or Broken vaults whose award is already released.
  if (cached && (cached.status === 3 || (cached.status === 2 && cached.winnerEscrow === 0n))) {
    return cached;
  }
  const hex = await ethCall(ADDR.VAULT, Vault.encodeGetVault(id), "0x4c4b400", rpcEndpoint, { signal });
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const v = Vault.decodeGetVault(hex);
  let survived = cached ? cached.survivedBlocks : 0n;
  // Refresh while active or on status transitions (e.g. Active -> Broken/Withdrawn) so final exposure is never stale.
  if (!cached || v.status === 1 || v.status !== cached.status) {
    try {
      const sHex = await ethCall(ADDR.VAULT, Vault.encodeSurvivedBountyBlocks(id), "0x4c4b400", rpcEndpoint, { signal });
      survived = Vault.decodeSurvivedBountyBlocks(sHex);
    } catch (err) {
      if (isStale() || err?.name === "AbortError") throw err;
      survived = cached ? cached.survivedBlocks : 0n;
    }
  }
  if (isStale()) throw signal?.reason || new Error("Stale refresh aborted");
  const rec = { ...v, survivedBlocks: survived };
  state.vaultCache.set(id, rec);
  return rec;
}

async function discoverVaultsIncremental(rpcEndpoint = state.rpcUrl, signal = null, gen = state.refreshGen) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || Boolean(signal?.aborted);
  const knownIds = [];
  for (let id = 1n; id <= state.knownMaxVaultId; id++) {
    knownIds.push(id);
  }

  const fetchedKnown = await mapWithConcurrency(
    knownIds,
    DISCOVERY_BATCH_SIZE,
    async (id) => {
      try {
        return await fetchVaultRecord(id, rpcEndpoint, signal, gen);
      } catch (err) {
        if (!isStale() && isExecutionRevertError(err)) {
          return null;
        }
        throw err;
      }
    },
    signal,
  );
  if (isStale()) return [];

  const vaults = fetchedKnown.filter(Boolean);

  let nextId = state.knownMaxVaultId + 1n;
  while (!isStale()) {
    const batchIds = [];
    for (let i = 0; i < DISCOVERY_BATCH_SIZE; i++) {
      batchIds.push(nextId + BigInt(i));
    }
    const batchRes = await mapWithConcurrency(
      batchIds,
      DISCOVERY_BATCH_SIZE,
      async (id) => {
        try {
          return await fetchVaultRecord(id, rpcEndpoint, signal, gen);
        } catch (err) {
          if (!isStale() && isExecutionRevertError(err)) {
            return null;
          }
          throw err;
        }
      },
      signal,
    );
    if (isStale()) return vaults;
    let hitEnd = false;
    for (const item of batchRes) {
      if (!item) {
        hitEnd = true;
        break;
      }
      vaults.push(item);
      if (item.vaultId > state.knownMaxVaultId) {
        state.knownMaxVaultId = item.vaultId;
      }
    }
    if (hitEnd) break;
    nextId += BigInt(batchIds.length);
  }

  return vaults;
}

async function scanVaultPools(
  tipBlock,
  vaults = [],
  gen = state.refreshGen,
  rpcEndpoint = state.rpcUrl,
  instanceHash = state.instanceBlock1Hash,
  signal = null,
) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || signal?.aborted;
  if (isStale()) return false;

  if (vaults.length === 0) {
    if (state.totals && state.totals.totalDeposited === 0n) {
      state.lastScannedBlock = tipBlock;
      savePoolIndex(instanceHash);
    }
    return true;
  }
  if (state.lastScannedBlock === 0n) {
    let minCreated = vaults[0].createdBlock;
    for (const v of vaults) {
      if (v.createdBlock < minCreated) minCreated = v.createdBlock;
    }
    if (minCreated > 1n) {
      state.lastScannedBlock = minCreated - 1n;
    }
  }

  // Only skip blocks once every settled vault's maximum deposit window has already been indexed.
  const hasActiveVault = vaults.some((v) => v.status === 1);
  let targetScanEnd = tipBlock;
  if (!hasActiveVault) {
    let maxSettledCutoff = 0n;
    for (const v of vaults) {
      let cutoff = v.status === 2 && v.brokenBlock > 0n ? v.brokenBlock : v.lockUntilBlock;
      if (cutoff < v.createdBlock) cutoff = v.createdBlock;
      if (cutoff > maxSettledCutoff) maxSettledCutoff = cutoff;
    }
    if (maxSettledCutoff < tipBlock) {
      targetScanEnd = maxSettledCutoff;
    }
    if (state.lastScannedBlock >= targetScanEnd) {
      state.lastScannedBlock = tipBlock;
      savePoolIndex(instanceHash);
      return true;
    }
  }

  const maxBlocksPerRefresh = 400n;
  const start = state.lastScannedBlock + 1n;
  if (targetScanEnd < start) {
    state.lastScannedBlock = tipBlock;
    savePoolIndex(instanceHash);
    return true;
  }
  if (isStale()) return false;
  const end = targetScanEnd - start > maxBlocksPerRefresh ? start + maxBlocksPerRefresh : targetScanEnd;

  const vaultTarget = ADDR.VAULT.toLowerCase();
  const heights = [];
  for (let h = start; h <= end; h++) {
    heights.push(h);
  }

  // Fetch blocks in bounded concurrent batches while applying deltas strictly in ascending block order.
  for (let off = 0; off < heights.length; off += DISCOVERY_BATCH_SIZE) {
    if (isStale()) return false;
    const slice = heights.slice(off, off + DISCOVERY_BATCH_SIZE);
    let blocks;
    try {
      blocks = await Promise.all(
        slice.map((h) =>
          rpcCall("eth_getBlockByNumber", ["0x" + h.toString(16), true], rpcEndpoint, { signal }),
        ),
      );
    } catch {
      savePoolIndex(instanceHash);
      return false;
    }
    if (isStale()) return false;

    for (let i = 0; i < slice.length; i++) {
      const h = slice[i];
      const blk = blocks[i];
      if (!blk) {
        savePoolIndex(instanceHash);
        return false;
      }
      const blockDeltas = new Map();
      if (Array.isArray(blk.transactions) && blk.transactions.length > 0) {
        const candidateTxs = blk.transactions.filter((tx) => {
          if (!tx.to || tx.to.toLowerCase() !== vaultTarget || !tx.input || tx.input.length < 74) {
            return false;
          }
          const sel = tx.input.slice(0, 10).toLowerCase();
          return (
            sel === SELECTORS.backShield.toLowerCase() ||
            sel === SELECTORS.backSword.toLowerCase() ||
            sel === SELECTORS.submitAttackTicket.toLowerCase()
          );
        });
        let receipts;
        try {
          receipts = await mapWithConcurrency(
            candidateTxs,
            DISCOVERY_BATCH_SIZE,
            (tx) => rpcCall("eth_getTransactionReceipt", [tx.hash], rpcEndpoint, { signal }),
            signal,
          );
        } catch {
          savePoolIndex(instanceHash);
          return false;
        }
        if (isStale()) return false;

        for (let j = 0; j < candidateTxs.length; j++) {
          const tx = candidateTxs[j];
          const rcpt = receipts[j];
          if (!rcpt || rcpt.blockNumber === undefined || rcpt.blockNumber === null) {
            savePoolIndex(instanceHash);
            return false;
          }
          if (BigInt(rcpt.status || "0x0") !== 1n) {
            continue;
          }
          const sel = tx.input.slice(0, 10).toLowerCase();
          const arg0 = BigInt("0x" + tx.input.slice(10, 74));
          const val = BigInt(tx.value || "0x0");
          const delta = blockDeltas.get(arg0) || { shield: 0n, sword: 0n, tickets: 0 };
          if (sel === SELECTORS.backShield.toLowerCase()) {
            delta.shield += val;
          } else if (sel === SELECTORS.backSword.toLowerCase()) {
            delta.sword += val;
          } else if (sel === SELECTORS.submitAttackTicket.toLowerCase()) {
            delta.tickets += 1;
          }
          blockDeltas.set(arg0, delta);
        }
      }
      for (const [vid, delta] of blockDeltas.entries()) {
        const entry = state.vaultPools.get(vid) || { shield: 0n, sword: 0n, tickets: 0 };
        entry.shield += delta.shield;
        entry.sword += delta.sword;
        entry.tickets += delta.tickets;
        state.vaultPools.set(vid, entry);
      }
      state.lastScannedBlock = h;
    }
  }
  if (!hasActiveVault && state.lastScannedBlock >= targetScanEnd && state.lastScannedBlock < tipBlock) {
    state.lastScannedBlock = tipBlock;
  }
  savePoolIndex(instanceHash);
  return state.lastScannedBlock >= tipBlock;
}

function cleanupSettledLocalCommits(vaults) {
  if (!state.walletAddress || !state.instanceBlock1Hash) return;
  for (const v of vaults) {
    if (v.status !== 1) {
      clearAllCommitsForVaultKey(commitStorageKey(v.vaultId, state.walletAddress));
    }
  }
}

async function refreshArena(options = {}) {
  const { force = false } = options;
  if (force) {
    state.needsRefresh = true;
  }
  if (state.refreshInFlight) {
    return state.refreshInFlight;
  }
  const gen = state.refreshGen;
  const rpcEndpoint = state.rpcUrl;
  let promise;
  promise = (async () => {
    try {
      await doRefreshArena(gen, rpcEndpoint, force);
    } finally {
      if (state.refreshInFlight === promise) {
        state.refreshInFlight = null;
      }
    }
  })();
  state.refreshInFlight = promise;
  return promise;
}

async function doRefreshArena(gen = state.refreshGen, rpcEndpoint = state.rpcUrl, force = false) {
  const pollCtrl = new AbortController();
  if (state.activePollController) {
    state.activePollController.abort(new Error("Superseded by newer poll"));
  }
  state.activePollController = pollCtrl;
  const signal = pollCtrl.signal;
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || signal.aborted;

  try {
    // Poll eth_blockNumber first so unchanged blocks skip full registry/vault discovery.
    const blockHex = await rpcCall("eth_blockNumber", [], rpcEndpoint, { signal });
    if (isStale()) return;
    const newBlock = BigInt(blockHex || "0x0");
    state.blockNumber = newBlock;
    els.blockHeightVal.textContent = `#${newBlock.toLocaleString("en-US")}`;

    if (state.lastRenderedBlock !== null && newBlock < state.lastRenderedBlock) {
      resetChainDiscoveryCaches();
    }

    if (
      state.chainId === BUNKERNET_CHAIN_ID &&
      state.lastRenderedBlock !== null &&
      newBlock === state.lastRenderedBlock &&
      !force &&
      !state.needsRefresh
    ) {
      await refreshClusterMetaIfIncomplete(signal, isStale);
      if (isStale()) return;
      updateAnchorStatus();
      return;
    }

    if (state.chainId === null || state.chainId !== BUNKERNET_CHAIN_ID || force || state.instanceBlock1Hash === null) {
      const chainIdHex = await rpcCall("eth_chainId", [], rpcEndpoint, { signal });
      if (isStale()) return;
      const chainId = Number(BigInt(chainIdHex));
      state.chainId = chainId;
      if (chainId === BUNKERNET_CHAIN_ID) {
        els.chainBadge.className = "badge badge-ok";
        els.chainBadge.textContent = `ChainID = ${chainId} (${chainIdHex})`;
      } else {
        els.chainBadge.className = "badge badge-danger";
        els.chainBadge.textContent = `Wrong ChainID: ${chainId}`;
      }
    }

    if (newBlock >= 1n) {
      const blk1 = await rpcCall("eth_getBlockByNumber", ["0x1", false], rpcEndpoint, { signal }).catch(() => null);
      if (isStale()) return;
      if (blk1 && blk1.hash) {
        if (state.instanceBlock1Hash && blk1.hash.toLowerCase() !== state.instanceBlock1Hash.toLowerCase()) {
          resetChainDiscoveryCaches();
          logActivity(`Detected new chain instance at ${rpcEndpoint} (block #1 ${shortHex(blk1.hash)}); reset pool cache.`);
        }
        state.instanceBlock1Hash = blk1.hash;
        state.instanceId = blk1.hash;
        if (state.poolIndexLoadedHash !== blk1.hash) {
          loadPoolIndex(blk1.hash, newBlock);
          state.poolIndexLoadedHash = blk1.hash;
        }
      }
    }

    const [finRes, burnRes, totalsRes] = await Promise.allSettled([
      ethCall(ADDR.REGISTRY, Registry.encodeFinalizedBlock(), "0x4c4b400", rpcEndpoint, { signal }),
      rpcCall("eth_getBalance", [ADDR.BURN_SINK, "latest"], rpcEndpoint, { signal }),
      ethCall(ADDR.VAULT, Vault.encodeAccountingTotals(), "0x4c4b400", rpcEndpoint, { signal }),
    ]);
    if (isStale()) return;

    if (finRes.status === "fulfilled") {
      state.finalizedBlock = Registry.decodeFinalizedBlock(finRes.value);
      els.finalizedBlockVal.textContent = `Finalized: #${state.finalizedBlock.toLocaleString("en-US")} | Auto-Poll: ON`;
    } else {
      els.finalizedBlockVal.textContent = "Finalized: -- | Auto-Poll: ON";
    }

    if (burnRes.status === "fulfilled") {
      const burnBal = BigInt(burnRes.value || "0x0");
      els.burnBalanceVal.textContent = `${formatIOTX(burnBal, 2)} IOTX`;
    }

    if (totalsRes.status === "fulfilled") {
      const totals = Vault.decodeAccountingTotals(totalsRes.value);
      state.totals = totals;
      els.totalBountyVal.textContent = `${formatIOTX(totals.bountyBalance, 2)} IOTX`;
      els.accountingSummarySub.textContent =
        `Shield: ${formatIOTX(totals.shieldPool, 0)} | Sword: ${formatIOTX(totals.swordPool, 0)} | Deposited: ${formatIOTX(totals.totalDeposited, 0)} IOTX`;
    } else {
      state.totals = null;
      els.totalBountyVal.textContent = "0 IOTX";
    }

    await refreshClusterMetaIfIncomplete(signal, isStale, { force });
    if (isStale()) return;

    const vaults = await discoverVaultsIncremental(rpcEndpoint, signal, gen);
    if (isStale()) return;

    const activeVaultSchemeSet = new Set();
    for (const v of vaults) {
      if (v.status === 1) {
        activeVaultSchemeSet.add(v.schemeId);
      }
    }

    const schemes = await discoverSchemesIncremental(activeVaultSchemeSet, rpcEndpoint, signal, gen);
    if (isStale()) return;

    const scanComplete = await scanVaultPools(newBlock, vaults, gen, rpcEndpoint, state.instanceBlock1Hash, signal);
    if (isStale()) return;

    cleanupSettledLocalCommits(vaults);
    state.schemes = schemes;
    state.vaults = vaults;
    state.lastRenderedBlock = newBlock;
    state.needsRefresh = !scanComplete;

    renderCiphers();
    renderVaults();
    populateSmartAccountSchemes();
    refreshOpenRevealModal();
    updateAnchorStatus();
    await Promise.all([
      refreshWalletBalance(rpcEndpoint, signal),
      state.smartAccount.address ? refreshSmartAccountState(signal) : Promise.resolve(),
    ]);
  } catch (err) {
    if (isStale()) return;
    state.chainId = null;
    els.chainBadge.className = "badge badge-danger";
    els.chainBadge.textContent = "RPC Offline";
    logActivity(`RPC poll error: ${err.message}`);
  } finally {
    if (state.activePollController === pollCtrl) {
      state.activePollController = null;
    }
  }
}

// --- Rendering ---

function tierBadgeClass(tier) {
  switch (tier) {
    case 4:
      return "badge badge-anchor";
    case 3:
    case 2:
      return "badge badge-ok";
    case 5:
      return "badge badge-danger";
    default:
      return "badge badge-warn";
  }
}

function renderCiphers() {
  if (!state.schemes.length) {
    els.cipherTableBody.innerHTML = `<tr><td colspan="7" class="mono" style="color:var(--text-muted)">No ciphers found at 0x670001.</td></tr>`;
    return;
  }
  els.cipherTableBody.innerHTML = state.schemes
    .map((s) => {
      const tierLabel = TIER_LABELS[s.tier] || `TIER_${s.tier}`;
      const kindLabel = KIND_LABELS[s.kind] || `KIND_${s.kind}`;
      const idHex = "0x" + s.schemeId.toString(16).padStart(4, "0");
      return `
        <tr>
          <td class="mono">${idHex} (${s.schemeId})</td>
          <td class="mono">${kindLabel}</td>
          <td><span class="${tierBadgeClass(s.tier)}">${escapeHtml(tierLabel)}</span></td>
          <td class="mono" title="${escapeHtml(s.codeHash)}">${shortHex(s.codeHash)}</td>
          <td class="mono">${Number(s.maxVerifyGas).toLocaleString("en-US")}</td>
          <td class="mono">${s.survivedBlocks.toLocaleString("en-US")}</td>
          <td class="mono" style="max-width:220px;overflow:hidden;text-overflow:ellipsis;" title="${escapeHtml(s.metadataURI)}">
            ${escapeHtml(s.metadataURI || (s.schemeId === 0x12 ? "native SLH-DSA-SHA2-192s" : "--"))}
          </td>
        </tr>`;
    })
    .join("");
}

function renderVaults() {
  if (!state.vaults.length) {
    els.vaultCountText.textContent = "0 vaults";
    els.vaultPaginationRow.classList.add("hidden");
    els.vaultList.innerHTML = `<div class="empty-state">No BountyVaults opened yet at 0x670002. Use Supplier Studio to launch one.</div>`;
    return;
  }
  const schemeMap = new Map(state.schemes.map((s) => [s.schemeId, s]));
  const isSyncing = state.lastScannedBlock < state.blockNumber;
  let activeCount = 0;
  let scannedActiveShield = 0n;
  let scannedActiveSword = 0n;
  for (const v of state.vaults) {
    if (v.status === 1) {
      activeCount++;
      const p = state.vaultPools.get(v.vaultId);
      if (p) {
        scannedActiveShield += p.shield;
        scannedActiveSword += p.sword;
      }
    }
  }
  const totalsReconciled = Boolean(
    !isSyncing &&
    state.totals &&
    scannedActiveShield === state.totals.shieldPool &&
    scannedActiveSword === state.totals.swordPool,
  );
  const singleActiveReconciled = Boolean(activeCount === 1 && state.totals);

  const filteredVaults = state.vaults.filter((v) => {
    if (state.vaultFilter === "all") return true;
    return String(v.status) === state.vaultFilter;
  });
  const visibleVaults = filteredVaults.slice(0, state.vaultVisibleLimit);
  els.vaultCountText.textContent = `Showing ${visibleVaults.length} of ${filteredVaults.length} vault(s)`;
  if (filteredVaults.length > visibleVaults.length) {
    els.vaultPaginationRow.classList.remove("hidden");
  } else {
    els.vaultPaginationRow.classList.add("hidden");
  }

  if (!visibleVaults.length) {
    els.vaultList.innerHTML = `<div class="empty-state">No vaults match filter "${escapeHtml(state.vaultFilter)}".</div>`;
    return;
  }

  els.vaultList.innerHTML = visibleVaults
    .map((v) => {
      const scheme = schemeMap.get(v.schemeId);
      const tier = scheme ? scheme.tier : 0;
      const tierLabel = TIER_LABELS[tier] || `TIER_${tier}`;
      const statusLabel = VAULT_STATUS_LABELS[v.status] || `STATUS_${v.status}`;
      const modeLabel = MODE_LABELS[v.mode] || `MODE_${v.mode}`;
      const pools = state.vaultPools.get(v.vaultId) || { shield: 0n, sword: 0n, tickets: 0 };
      const isBroken = v.status === 2;
      const isWithdrawn = v.status === 3;
      const isSettled = v.status !== 1;
      const isExpiredActive = v.status === 1 && state.blockNumber >= v.lockUntilBlock;
      const depositsClosed = isSettled || isExpiredActive;
      const awardReleased = isBroken && v.winnerEscrow === 0n;
      const releaseAfterBlock = v.lockUntilBlock;
      const canReleaseAward = isBroken && !awardReleased && state.blockNumber >= releaseAfterBlock;
      const isCreator = Boolean(
        state.walletAddress && state.walletAddress.toLowerCase() === String(v.creator || "").toLowerCase(),
      );
      const canWithdrawExpired = isExpiredActive && (!state.walletAddress || isCreator);

      const liveShield = isSettled ? 0n : (singleActiveReconciled ? state.totals.shieldPool : pools.shield);
      const liveSword = isSettled ? 0n : (singleActiveReconciled ? state.totals.swordPool : pools.sword);
      const barShield = isSettled ? pools.shield : liveShield;
      const barSword = isSettled ? pools.sword : liveSword;
      const totalPool = barShield + barSword;
      const shieldPct = totalPool > 0n ? Number((barShield * 10000n) / totalPool) / 100 : 50;
      const swordPct = totalPool > 0n ? 100 - shieldPct : 50;

      let poolModeSuffix = "";
      if (isSettled) {
        poolModeSuffix = " (SETTLED)";
      } else if (isSyncing && !singleActiveReconciled) {
        poolModeSuffix = ` (DIRECT-TX SYNC ${state.lastScannedBlock}/${state.blockNumber})`;
      } else if (!singleActiveReconciled && !totalsReconciled && state.totals) {
        poolModeSuffix = " (DIRECT-TX; INTERNAL CALLS EXCL.)";
      }

      const totalLockSpan = v.lockUntilBlock > v.createdBlock ? v.lockUntilBlock - v.createdBlock : 1n;
      const elapsedBlocks = state.blockNumber > v.createdBlock ? state.blockNumber - v.createdBlock : 0n;
      const expiryPct = Math.min(100, Number((elapsedBlocks * 100n) / totalLockSpan));
      const promoPct = Math.min(100, Number((v.survivedBlocks * 10000n) / CONSTANTS.GRADUATION_MIN_BLOCKS) / 100);
      const pendingCommit = getPendingCommit(v.vaultId);

      let brokenSummary = "";
      if (isBroken) {
        if (awardReleased) {
          brokenSummary = ` • Winner: ${shortAddr(v.winner)} • Award Released to Credit`;
        } else if (canReleaseAward) {
          brokenSummary = ` • Winner: ${shortAddr(v.winner)} (Escrow: ${formatIOTX(v.winnerEscrow, 2)} IOTX — Ready to Release!)`;
        } else {
          const blocksLeft = releaseAfterBlock - state.blockNumber;
          brokenSummary = ` • Winner: ${shortAddr(v.winner)} (Escrow: ${formatIOTX(v.winnerEscrow, 2)} IOTX — Release at #${releaseAfterBlock}, ${blocksLeft} blks left)`;
        }
      }

      const payoutButtonsHtml = [
        isBroken
          ? `<button class="btn btn-shield" data-action="releaseAward" data-vault="${v.vaultId}" ${canReleaseAward ? "" : "disabled"} title="${awardReleased ? "Award already released" : canReleaseAward ? "Release escrowed award to winner pendingCredit" : `Unlocks at block #${releaseAfterBlock}`}">
               ${awardReleased ? "Award Released" : "Release Bounty Award"}
             </button>`
          : "",
        isExpiredActive
          ? `<button class="btn btn-amber" data-action="withdrawExpiredVault" data-vault="${v.vaultId}" ${canWithdrawExpired ? "" : "disabled"} title="${canWithdrawExpired ? "Withdraw expired bounty and settle Shield pool" : `Vault creator only (${shortAddr(v.creator)})`}">
               ${state.walletAddress && !isCreator ? `Withdraw Expired (${shortAddr(v.creator)} only)` : "Withdraw Expired Vault"}
             </button>`
          : "",
      ].join("");

      return `
        <article class="vault-card ${isBroken ? "broken" : ""}" data-vault-id="${v.vaultId}">
          <div class="vault-top">
            <div class="vault-title">
              <span>Vault #${v.vaultId}</span>
              <span class="badge">${escapeHtml(modeLabel)}</span>
              <span class="${tierBadgeClass(tier)}">${escapeHtml(tierLabel)}</span>
              <span class="badge ${isBroken ? "badge-danger" : isWithdrawn ? "badge-warn" : "badge-ok"}">${statusLabel}</span>
            </div>
            <div class="mono" style="font-size:12px;color:var(--accent-cyan);">
              algId: 0x${v.schemeId.toString(16).padStart(4, "0")} (${v.schemeId})
            </div>
          </div>

          <div class="vault-meta-grid">
            <div>
              <div class="meta-item-label">Rolling Jackpot Pool</div>
              <div class="meta-item-val" style="font-size:14px;font-weight:700;color:var(--accent-shield);">
                ${formatIOTX(v.bountyBalance, 2)} IOTX
              </div>
            </div>
            <div>
              <div class="meta-item-label">Pinned CodeHash</div>
              <div class="meta-item-val" title="${escapeHtml(v.pinnedCodeHash)}">${shortHex(v.pinnedCodeHash)}</div>
            </div>
            <div>
              <div class="meta-item-label">Lock Expiry</div>
              <div class="meta-item-val">#${v.createdBlock} → #${v.lockUntilBlock} (${expiryPct}%)</div>
            </div>
            <div>
              <div class="meta-item-label">Promotion Exposure</div>
              <div class="meta-item-val">${v.survivedBlocks.toLocaleString("en-US")} blks (${promoPct.toFixed(2)}%)</div>
              <div class="progress-track"><div class="progress-fill" style="width:${promoPct}%"></div></div>
            </div>
          </div>

          <div class="battle-bar-wrap">
            <div class="battle-bar-labels">
              <span class="shield-txt">SHIELD POOL${escapeHtml(poolModeSuffix)}: ${formatIOTX(liveShield, 2)} IOTX (${isSettled ? `staked ${formatIOTX(pools.shield, 2)} • ` : ""}${shieldPct.toFixed(1)}%)</span>
              <span class="sword-txt">SWORD POOL${escapeHtml(poolModeSuffix)}: ${formatIOTX(liveSword, 2)} IOTX (${isSettled ? `staked ${formatIOTX(pools.sword, 2)} • ` : ""}${swordPct.toFixed(1)}%)</span>
            </div>
            <div class="battle-bar">
              <div class="battle-fill-shield" style="width:${isSettled ? 0 : shieldPct}%"></div>
              <div class="battle-fill-sword" style="width:${isSettled ? 0 : swordPct}%"></div>
            </div>
          </div>

          <div class="vault-economics">
            Ticket Fee: min 10 IOTX (40% Jackpot / 40% Shield Yield / 20% Burn to 0x...dEaD) • Tickets: ${pools.tickets} • Active Commits: ${v.activeUnrevealedCommits}${escapeHtml(brokenSummary)}
          </div>

          <div class="vault-actions">
            <button class="btn btn-shield" data-action="backShield" data-vault="${v.vaultId}" ${depositsClosed ? "disabled" : ""}>
              Back Shield
            </button>
            <button class="btn btn-sword" data-action="backSword" data-vault="${v.vaultId}" ${depositsClosed ? "disabled" : ""}>
              Back Sword
            </button>
            <button class="btn" data-action="attackTicket" data-vault="${v.vaultId}" ${depositsClosed ? "disabled" : ""}>
              Submit Attack Ticket
            </button>
            <button class="btn btn-amber" data-action="breakChallenge" data-vault="${v.vaultId}" ${depositsClosed && !pendingCommit ? "disabled" : ""}>
              ${pendingCommit ? "Recover / Reveal Pending Break" : "Launch Break Challenge (Commit -> Reveal)"}
            </button>
            ${payoutButtonsHtml}
          </div>
        </article>
      `;
    })
    .join("");
}

// --- Pending Commit Recovery (With or Without TxHash) ---

function encodeUint64Topic(val) {
  return "0x" + BigInt(val).toString(16).padStart(64, "0");
}

function encodeAddressTopic(addr) {
  const clean = strip0x(addr).toLowerCase();
  return "0x" + clean.padStart(64, "0");
}

async function recoverSinglePendingCommit(vault, pending, commitKey, rpcEndpoint = state.rpcUrl) {
  if (!pending || !pending.attemptId) return { status: "missing", entry: null };

  // 1. If txHash is known, inspect transaction receipt first.
  if ((!pending.commitBlock || !pending.commitId) && pending.txHash) {
    try {
      const recovered = await rpcCall("eth_getTransactionReceipt", [pending.txHash], rpcEndpoint);
      if (recovered && recovered.blockNumber && recovered.status !== undefined && recovered.status !== null) {
        const minedStatus = BigInt(recovered.status);
        if (minedStatus === 1n) {
          const updated = updateCommitAttemptIfMatch(commitKey, pending.attemptId, {
            commitId: extractCommitIdFromReceipt(recovered).toString(),
            commitBlock: BigInt(recovered.blockNumber).toString(),
            status: "confirmed",
          });
          return { status: "confirmed", entry: updated || pending };
        }
        // Only treat as definitively reverted if on-chain log check below also finds nothing.
      }
    } catch {
      // Transient RPC error: fall through to bounded log check while preserving secret.
    }
  }

  // 2. Recover mined commit via bounded BreakCommitted event log scan (even without txHash!).
  if (!pending.commitBlock || !pending.commitId) {
    const targetCommitment = String(pending.commitment || pending.commitHash || "").toLowerCase();
    const ownerAddr = pending.owner || state.walletAddress;
    if (targetCommitment && ownerAddr) {
      try {
        const tipHex = await rpcCall("eth_blockNumber", [], rpcEndpoint);
        const tipBlock = BigInt(tipHex || "0x0");
        const createdBlk = BigInt(vault.createdBlock || 0);
        const hintBlk = pending.createdBlockHint ? BigInt(pending.createdBlockHint) : createdBlk;
        const lowerHint = hintBlk > 16n ? hintBlk - 16n : 0n;
        const minSearch = createdBlk > lowerHint ? createdBlk : lowerHint;
        const maxWindowStart = tipBlock > LOG_CHUNK_BLOCKS * 4n ? tipBlock - LOG_CHUNK_BLOCKS * 4n : 0n;
        const searchStart = minSearch > maxWindowStart ? minSearch : maxWindowStart;

        const vaultTopic = encodeUint64Topic(vault.vaultId);
        const ownerTopic = encodeAddressTopic(ownerAddr);

        for (let toBlk = tipBlock; toBlk >= searchStart; ) {
          const fromBlk = toBlk >= searchStart + LOG_CHUNK_BLOCKS - 1n ? toBlk - LOG_CHUNK_BLOCKS + 1n : searchStart;
          const logs = await rpcCall(
            "eth_getLogs",
            [
              {
                fromBlock: "0x" + fromBlk.toString(16),
                toBlock: "0x" + toBlk.toString(16),
                address: ADDR.VAULT,
                topics: [BREAK_COMMITTED_TOPIC, vaultTopic, null, ownerTopic],
              },
            ],
            rpcEndpoint,
          );
          if (Array.isArray(logs)) {
            for (const lg of logs) {
              if (lg.data && lg.data.toLowerCase() === targetCommitment && lg.topics && lg.topics.length >= 3) {
                const updated = updateCommitAttemptIfMatch(commitKey, pending.attemptId, {
                  commitId: BigInt(lg.topics[2]).toString(),
                  commitBlock: BigInt(lg.blockNumber || "0x0").toString(),
                  txHash: lg.transactionHash || pending.txHash || null,
                  status: "confirmed",
                });
                return { status: "confirmed", entry: updated || pending };
              }
            }
          }
          if (fromBlk === 0n || fromBlk <= searchStart) break;
          toBlk = fromBlk - 1n;
        }
      } catch {
        // Temporary RPC failure: preserve secret cleanly.
      }
    }
  }

  // 3. If txHash existed and definitely failed on-chain (status present and != 1) with no matching BreakCommitted log, clear safely.
  if (pending.txHash && (!pending.commitBlock || !pending.commitId)) {
    try {
      const rcpt = await rpcCall("eth_getTransactionReceipt", [pending.txHash], rpcEndpoint);
      if (rcpt && rcpt.blockNumber && rcpt.status !== undefined && rcpt.status !== null && BigInt(rcpt.status) !== 1n) {
        clearCommitAttemptIfMatch(commitKey, pending.attemptId);
        return { status: "reverted", entry: null };
      }
    } catch {
      // Preserve on RPC failure.
    }
  }

  return { status: pending.commitBlock && pending.commitId ? "confirmed" : "pending", entry: pending };
}

async function recoverPendingCommits(vault, pendingList, commitKey, rpcEndpoint = state.rpcUrl) {
  let firstUnresolved = null;
  let sawReverted = false;
  for (const att of pendingList) {
    const res = await recoverSinglePendingCommit(vault, att, commitKey, rpcEndpoint);
    if (res.status === "confirmed" && res.entry) {
      return res;
    }
    if (res.status === "reverted") {
      sawReverted = true;
      continue;
    }
    if (!firstUnresolved && res.entry) {
      firstUnresolved = res.entry;
    }
  }
  if (firstUnresolved) {
    return { status: "pending", entry: firstUnresolved };
  }
  return { status: sawReverted ? "reverted" : "missing", entry: null };
}

// --- Modal & Payout Workflows ---

function openModal(title, html) {
  els.modalTitle.textContent = title;
  els.modalBody.innerHTML = html;
  els.modalBackdrop.classList.add("open");
}

function closeModal() {
  state.openRevealModal = null;
  els.modalBackdrop.classList.remove("open");
  els.modalBody.innerHTML = "";
}

function refreshOpenRevealModal() {
  if (!state.openRevealModal || !els.modalBackdrop.classList.contains("open")) {
    return;
  }
  const { commitBlk, hasReceipt } = state.openRevealModal;
  if (!hasReceipt) return;
  const revealAt = commitBlk + CONSTANTS.MIN_REVEAL_BLOCKS;
  const expiresAt = commitBlk + CONSTANTS.MAX_REVEAL_BLOCKS;
  const expired = state.blockNumber > expiresAt;
  const ready = !expired && state.blockNumber >= revealAt;
  const remaining = ready || expired ? 0n : revealAt - state.blockNumber;
  const statusEl = document.getElementById("modalRevealStatusText");
  const revealBtn = document.getElementById("modalRevealBreakBtn");
  if (statusEl) {
    statusEl.innerHTML = `Status: <strong>${expired ? "EXPIRED (window missed)" : ready ? "READY TO REVEAL" : `Wait ${remaining} more block(s)`}</strong>`;
  }
  if (revealBtn) {
    revealBtn.disabled = !ready;
  }
}

async function fetchConsistentVaultSnapshot(vaultId, rpcEndpoint = state.rpcUrl) {
  let lastVault = null;
  let lastTip = state.blockNumber;
  let lastErr = null;
  for (let attempt = 0; attempt < 4; attempt++) {
    try {
      const hBeforeHex = await rpcCall("eth_blockNumber", [], rpcEndpoint);
      const hBefore = BigInt(hBeforeHex || "0x0");
      const vaultHex = await ethCall(ADDR.VAULT, Vault.encodeGetVault(vaultId), "0x4c4b400", rpcEndpoint);
      const hAfterHex = await rpcCall("eth_blockNumber", [], rpcEndpoint);
      const hAfter = BigInt(hAfterHex || "0x0");
      lastVault = Vault.decodeGetVault(vaultHex);
      lastTip = hAfter;
      lastErr = null;
      if (hBefore === hAfter) {
        return { vault: lastVault, blockNumber: hAfter };
      }
    } catch (err) {
      lastErr = err;
    }
    await new Promise((r) => setTimeout(r, 50));
  }
  if (lastErr && !lastVault) {
    throw lastErr;
  }
  return { vault: lastVault, blockNumber: lastTip };
}

async function computePostPruneActiveCommits(vault, rpcEndpoint = state.rpcUrl, snapshotBlock = null) {
  const rawCount = BigInt(vault.activeUnrevealedCommits || 0);
  if (rawCount === 0n) {
    return 0n;
  }
  let tipBlock = snapshotBlock;
  if (tipBlock === null || tipBlock === undefined) {
    try {
      const tipHex = await rpcCall("eth_blockNumber", [], rpcEndpoint);
      tipBlock = BigInt(tipHex || "0x0");
    } catch {
      tipBlock = state.blockNumber;
    }
  }
  const vaultTopic = encodeUint64Topic(vault.vaultId);
  const nextBlock = tipBlock + 1n;
  const windowStart = nextBlock > CONSTANTS.MAX_REVEAL_BLOCKS ? nextBlock - CONSTANTS.MAX_REVEAL_BLOCKS : 0n;
  const createdBlk = BigInt(vault.createdBlock || 0);
  let fromBlk = windowStart > createdBlk ? windowStart : createdBlk;
  if (fromBlk > tipBlock) {
    fromBlk = tipBlock;
  }
  try {
    const logs = await rpcCall(
      "eth_getLogs",
      [
        {
          fromBlock: "0x" + fromBlk.toString(16),
          toBlock: "0x" + tipBlock.toString(16),
          address: ADDR.VAULT,
          topics: [BREAK_COMMITTED_TOPIC, vaultTopic],
        },
      ],
      rpcEndpoint,
      { timeoutMs: ESTIMATE_GAS_TIMEOUT_MS },
    );
    if (Array.isArray(logs)) {
      let activeNonExpired = 0n;
      for (const lg of logs) {
        const blk = BigInt(lg.blockNumber || "0x0");
        const isExpired = nextBlock > blk && nextBlock - blk > CONSTANTS.MAX_REVEAL_BLOCKS;
        if (!isExpired) {
          activeNonExpired += 1n;
        }
      }
      return activeNonExpired < rawCount ? activeNonExpired : rawCount;
    }
  } catch {
    // Fallback to rawCount if log range query fails.
  }
  return rawCount;
}

function assertModalNetworkMatch(capturedRpcUrl, capturedInstanceHash, modalName) {
  if (capturedRpcUrl !== state.rpcUrl) {
    throw new Error(`RPC endpoint changed while ${modalName} modal was open; reopen modal.`);
  }
  if (!capturedInstanceHash) {
    throw new Error(`Chain instance identity unavailable when ${modalName} modal opened; refresh and reopen modal.`);
  }
  if (
    state.instanceBlock1Hash &&
    capturedInstanceHash.toLowerCase() !== state.instanceBlock1Hash.toLowerCase()
  ) {
    throw new Error(`Chain instance changed while ${modalName} modal was open; reopen modal.`);
  }
}

async function claimPendingCredit() {
  try {
    if (!state.walletAddress) {
      await connectWallet();
      if (!state.walletAddress) return;
    }
    const data = Vault.encodeClaimCredit();
    await sendWalletTx({
      to: ADDR.VAULT,
      data,
      valueRau: 0n,
      gas: null,
      fallbackGas: 1000000n,
    });
    logActivity(`Claimed pending credit for ${shortAddr(state.walletAddress)}.`);
    await refreshArena({ force: true });
  } catch (err) {
    logActivity(`claimCredit failed: ${err.message}`);
    alert(err.message);
  }
}

async function handleVaultAction(action, vaultId) {
  const vault = state.vaults.find((v) => v.vaultId === vaultId);
  if (!vault) return;

  if (action === "releaseAward") {
    try {
      if (!state.walletAddress) {
        await connectWallet();
        if (!state.walletAddress) return;
      }
      await sendWalletTx({
        to: ADDR.VAULT,
        data: Vault.encodeReleaseAward(vaultId),
        valueRau: 0n,
        gas: null,
        fallbackGas: 1500000n,
      });
      logActivity(`Released bounty award for Vault #${vaultId} to winner's pending credit.`);
      await refreshArena({ force: true });
    } catch (err) {
      logActivity(`releaseAward failed: ${err.message}`);
      alert(err.message);
    }
    return;
  }

  if (action === "withdrawExpiredVault") {
    try {
      if (!state.walletAddress) {
        await connectWallet();
        if (!state.walletAddress) return;
      }
      await sendWalletTx({
        to: ADDR.VAULT,
        data: Vault.encodeWithdrawExpiredVault(vaultId),
        valueRau: 0n,
        gas: null,
        fallbackGas: 2000000n,
        expectedFrom: vault.creator,
      });
      logActivity(`Withdrew expired Vault #${vaultId} and credited Shield pool payouts.`);
      await refreshArena({ force: true });
    } catch (err) {
      logActivity(`withdrawExpiredVault failed: ${err.message}`);
      alert(err.message);
    }
    return;
  }

  if (action === "backShield" || action === "backSword") {
    const isShield = action === "backShield";
    const capturedRpcUrl = state.rpcUrl;
    const capturedInstanceHash = state.instanceBlock1Hash;
    openModal(
      `${isShield ? "Back Shield" : "Back Sword"} — Vault #${vaultId}`,
      `
        <div class="field-group">
          <label>Stake Amount (IOTX)</label>
          <input id="modalStakeIOTX" type="number" value="100" min="1" />
        </div>
        <div class="mono" style="font-size:11px;color:var(--text-secondary);">
          ${isShield
            ? "Shield backers win the combined Shield+Sword pool + Defender Yield if the cipher survives lock expiry."
            : "Sword backers win the combined Shield+Sword pool (unlocked at original expiry) if a valid break succeeds."}
        </div>
        <button id="modalConfirmStakeBtn" class="btn ${isShield ? "btn-shield" : "btn-sword"}">
          Confirm ${isShield ? "backShield" : "backSword"} Tx
        </button>
      `,
    );
    document.getElementById("modalConfirmStakeBtn").onclick = async () => {
      try {
        assertModalNetworkMatch(capturedRpcUrl, capturedInstanceHash, isShield ? "Back Shield" : "Back Sword");
        const amt = document.getElementById("modalStakeIOTX").value;
        const wei = parseIOTXToRau(amt);
        const data = isShield ? Vault.encodeBackShield(vaultId) : Vault.encodeBackSword(vaultId);
        await sendWalletTx({
          to: ADDR.VAULT,
          data,
          valueRau: wei,
          gas: 2000000n,
          rpcEndpoint: capturedRpcUrl,
          expectedInstanceHash: capturedInstanceHash,
        });
        closeModal();
        await refreshArena({ force: true });
      } catch (err) {
        logActivity(`Stake failed: ${err.message}`);
        alert(err.message);
      }
    };
    return;
  }

  if (action === "attackTicket") {
    const capturedRpcUrl = state.rpcUrl;
    const capturedInstanceHash = state.instanceBlock1Hash;
    openModal(
      `Submit Attack Ticket — Vault #${vaultId}`,
      `
        <div class="field-group">
          <label>Ticket Fee (IOTX, min 10)</label>
          <input id="modalTicketFee" type="number" value="10" min="10" />
        </div>
        <div class="field-group">
          <label>Candidate Proof Bytes (hex)</label>
          <textarea id="modalTicketProof" placeholder="0x..."></textarea>
        </div>
        <div class="mono" style="font-size:11px;color:var(--text-secondary);">
          40% grows Jackpot, 40% accrues to Defender Yield, 20% burns permanently to 0x...dEaD.
        </div>
        <button id="modalSubmitTicketBtn" class="btn btn-primary">Submit Attack Ticket</button>
      `,
    );
    document.getElementById("modalSubmitTicketBtn").onclick = async () => {
      try {
        assertModalNetworkMatch(capturedRpcUrl, capturedInstanceHash, "Attack Ticket");
        const fee = parseIOTXToRau(document.getElementById("modalTicketFee").value);
        const proof = hexToBytes(document.getElementById("modalTicketProof").value || "0x00");
        const data = Vault.encodeSubmitAttackTicket(vaultId, proof);
        await sendWalletTx({
          to: ADDR.VAULT,
          data,
          valueRau: fee,
          gas: null,
          fallbackGas: 24000000n,
          rpcEndpoint: capturedRpcUrl,
          expectedInstanceHash: capturedInstanceHash,
        });
        closeModal();
        await refreshArena({ force: true });
      } catch (err) {
        logActivity(`Attack ticket failed: ${err.message}`);
        alert(err.message);
      }
    };
    return;
  }

  if (action === "breakChallenge") {
    if (!state.walletAddress) {
      await connectWallet();
      if (!state.walletAddress) return;
    }
    const owner = state.walletAddress;
    const targetRpcUrl = state.rpcUrl;
    const targetInstanceHash = state.instanceBlock1Hash;
    const commitKey = commitStorageKey(vaultId, owner);
    let pendingList = listCommitAttemptsForVaultKey(commitKey);
    const { vault: snapVault, blockNumber: snapBlk } = await fetchConsistentVaultSnapshot(vaultId, targetRpcUrl);

    if (snapVault && snapVault.status !== 1) {
      if (pendingList.length > 0) {
        clearAllCommitsForVaultKey(commitKey);
      }
      alert(`Vault #${vaultId} is already settled (${VAULT_STATUS_LABELS[snapVault.status] || snapVault.status}).`);
      await refreshArena({ force: true });
      return;
    }

    if (pendingList.length > 0) {
      const recovery = await recoverPendingCommits(snapVault || vault, pendingList, commitKey, targetRpcUrl);
      if (recovery.status === "reverted") {
        alert("Previous commitBreak transaction reverted on-chain; local pending secret cleared.");
        await refreshArena({ force: true });
        return;
      }
      let pending = recovery.entry;

      const hasReceipt = pending.commitBlock !== null && pending.commitBlock !== undefined && pending.commitId;
      const commitBlk = hasReceipt ? BigInt(pending.commitBlock) : 0n;
      const revealAt = commitBlk + CONSTANTS.MIN_REVEAL_BLOCKS;
      const expiresAt = commitBlk + CONSTANTS.MAX_REVEAL_BLOCKS;
      const expired = hasReceipt && state.blockNumber > expiresAt;
      const ready = hasReceipt && !expired && state.blockNumber >= revealAt;
      const remaining = hasReceipt && !ready && !expired ? revealAt - state.blockNumber : 0n;
      state.openRevealModal = { vaultId, owner, commitBlk, hasReceipt };
      openModal(
        `Step 2: Reveal Break — Vault #${vaultId}`,
        `
          <div class="sandbox-result">
            <div>Commit ID: <strong>${hasReceipt ? pending.commitId : "Pending on-chain recovery"}</strong>${hasReceipt ? ` (block #${commitBlk})` : ""}</div>
            <div>Attempt ID: <code>${escapeHtml(pending.attemptId)}</code></div>
            <div>Commitment: <code>${escapeHtml(pending.commitment || pending.commitHash || "--")}</code></div>
            ${pending.txHash ? `<div>Tx Hash: <code>${escapeHtml(pending.txHash)}</code></div>` : ""}
            ${hasReceipt
              ? `<div>Reveal Window: #${revealAt} .. #${expiresAt}</div>
                 <div id="modalRevealStatusText">Status: <strong>${expired ? "EXPIRED (window missed)" : ready ? "READY TO REVEAL" : `Wait ${remaining} more block(s)`}</strong></div>`
              : `<div>Secret salt &amp; proof are safely persisted in localStorage. Click "Recover Commit On-Chain" to match BreakCommitted logs even if the txHash was lost.</div>`}
          </div>
          <div style="display:flex;gap:8px;flex-wrap:wrap;">
            ${hasReceipt
              ? `<button id="modalRevealBreakBtn" class="btn btn-sword" ${ready ? "" : "disabled"}>
                   Execute revealBreak(${vaultId}, ${pending.commitId})
                 </button>`
              : `<button id="modalRetryRecoverBtn" class="btn btn-amber">Recover Commit On-Chain</button>`}
            <button id="modalDiscardCommitBtn" class="btn">Discard Local Commit</button>
          </div>
        `,
      );
      document.getElementById("modalDiscardCommitBtn").onclick = () => {
        if (!window.confirm("Discard the saved commit salt and proof? If this commit mined on-chain, you will lose the ability to reveal and reclaim your bond.")) {
          return;
        }
        clearCommitAttemptIfMatch(commitKey, pending.attemptId);
        closeModal();
        renderVaults();
      };
      const retryBtn = document.getElementById("modalRetryRecoverBtn");
      if (retryBtn) {
        retryBtn.onclick = () => handleVaultAction("breakChallenge", vaultId);
      }
      const revealBtn = document.getElementById("modalRevealBreakBtn");
      if (revealBtn) {
        revealBtn.onclick = async () => {
          try {
            if (!state.walletAddress || state.walletAddress.toLowerCase() !== owner.toLowerCase()) {
              throw new Error(`Connected wallet changed; reconnect ${shortAddr(owner)} to submit revealBreak.`);
            }
            const proofBytes = hexToBytes(pending.proofHex);
            const data = Vault.encodeRevealBreak(
              vaultId,
              BigInt(pending.commitId),
              pending.saltHex,
              proofBytes,
            );
            await sendWalletTx({
              to: ADDR.VAULT,
              data,
              valueRau: 0n,
              gas: null,
              fallbackGas: 24000000n,
              expectedFrom: owner,
              rpcEndpoint: targetRpcUrl,
              expectedInstanceHash: targetInstanceHash,
            });
            clearCommitAttemptIfMatch(commitKey, pending.attemptId);
            closeModal();
            await refreshArena({ force: true });
          } catch (err) {
            logActivity(`revealBreak failed: ${err.message}`);
            alert(err.message);
          }
        };
      }
      return;
    }

    const k = await computePostPruneActiveCommits(snapVault, targetRpcUrl, snapBlk);
    const bondIOTX = CONSTANTS.CLAIM_BOND_IOTX * (k + 1n) * (k + 1n);
    const modalVault = snapVault || vault;
    const digestHint =
      owner && modalVault.mode === 1
        ? `TargetDigest(${owner}): ${targetDigest(BUNKERNET_CHAIN_ID, modalVault.schemeId, modalVault.mode, modalVault.vaultId, owner)}`
        : "For HASH_COLLISION, enter two distinct inputs below or paste raw abi.encode(bytes,bytes) proof hex.";

    const collisionHelperHtml =
      modalVault.mode === 2
        ? `
          <div class="field-row">
            <div class="field-group">
              <label>Collision Input A (UTF-8 or 0x hex)</label>
              <input id="modalColA" type="text" value="IoTeX-Canary-Input-Block-0000001" />
            </div>
            <div class="field-group">
              <label>Collision Input B (UTF-8 or 0x hex)</label>
              <input id="modalColB" type="text" value="IoTeX-Canary-Input-Block-0000001IoTeX-Canary-Input-Block-0000001IoTeX-Canary-Input-Block-0000001" />
            </div>
          </div>
          <button id="modalPackCollisionBtn" class="btn">Pack Collision Proof -> Hex</button>
        `
        : "";

    openModal(
      `Step 1: Commit Break — Vault #${vaultId}`,
      `
        <div class="mono" style="font-size:11px;color:var(--text-secondary);word-break:break-all;">
          ${escapeHtml(digestHint)}
        </div>
        ${collisionHelperHtml}
        <div class="field-group">
          <label>Break Proof Bytes (hex)</label>
          <textarea id="modalBreakProof" placeholder="0x..."></textarea>
        </div>
        <div class="mono" style="font-size:11px;color:var(--accent-amber);">
          Required Quadratic ClaimBond: ${bondIOTX.toString()} IOTX • Must reveal 24..1440 blocks after commit.
        </div>
        <button id="modalCommitBreakBtn" class="btn btn-amber">
          Execute commitBreak (Bond ${bondIOTX} IOTX)
        </button>
      `,
    );

    const packBtn = document.getElementById("modalPackCollisionBtn");
    if (packBtn) {
      packBtn.onclick = () => {
        const a = parseTextOrHex(document.getElementById("modalColA").value);
        const b = parseTextOrHex(document.getElementById("modalColB").value);
        document.getElementById("modalBreakProof").value = packCollisionProof(a, b);
      };
    }

    const commitBtn = document.getElementById("modalCommitBreakBtn");
    commitBtn.onclick = async () => {
      const vaultKey = commitKey;
      const capturedRpcUrl = targetRpcUrl;
      const capturedInstanceHash = targetInstanceHash;
      if (state.committingVaults.has(vaultKey)) {
        return;
      }
      state.committingVaults.add(vaultKey);
      commitBtn.disabled = true;
      const attemptId = bytesToHex(crypto.getRandomValues(new Uint8Array(8)), false);
      try {
        const proofInputHex = document.getElementById("modalBreakProof").value;
        const reserved = await withCrossTabCommitLock(vaultKey, async () => {
          if (!state.walletAddress || state.walletAddress.toLowerCase() !== owner.toLowerCase()) {
            throw new Error("Connected wallet changed; reopen Break Challenge modal.");
          }
          assertModalNetworkMatch(capturedRpcUrl, capturedInstanceHash, "Break Challenge");
          if (listCommitAttemptsForVaultKey(vaultKey).length > 0) {
            throw new Error("A pending commit attempt already exists for this vault.");
          }
          const { vault: liveVault, blockNumber: liveTip } = await fetchConsistentVaultSnapshot(modalVault.vaultId, capturedRpcUrl);
          if (liveVault.status !== 1) {
            throw new Error(`Vault #${modalVault.vaultId} is already settled (${VAULT_STATUS_LABELS[liveVault.status] || liveVault.status}).`);
          }
          if (liveVault.schemeId !== modalVault.schemeId || liveVault.mode !== modalVault.mode) {
            throw new Error("Vault parameters changed on-chain; reopen Break Challenge modal.");
          }
          const proofBytes = hexToBytes(proofInputHex);
          const saltBytes = crypto.getRandomValues(new Uint8Array(32));
          const saltHex = bytesToHex(saltBytes, true);
          const cHash = commitHash(
            BUNKERNET_CHAIN_ID,
            liveVault.vaultId,
            liveVault.schemeId,
            liveVault.mode,
            owner,
            saltHex,
            proofBytes,
          );
          const liveK = await computePostPruneActiveCommits(liveVault, capturedRpcUrl, liveTip);
          const liveBondIOTX = CONSTANTS.CLAIM_BOND_IOTX * (liveK + 1n) * (liveK + 1n);
          const data = Vault.encodeCommitBreak(liveVault.vaultId, cHash);
          const bondWei = liveBondIOTX * 1000000000000000000n;
          const proofHex = bytesToHex(proofBytes, true);

          if (listCommitAttemptsForVaultKey(vaultKey).length > 0) {
            throw new Error("Another tab reserved a pending commit attempt for this vault.");
          }
          // Persist commit secret & proof under its own attempt key BEFORE submitting commitBreak.
          createCommitAttempt(vaultKey, {
            attemptId,
            commitment: cHash,
            commitHash: cHash,
            vaultId: String(liveVault.vaultId),
            owner,
            saltHex,
            proofHex,
            createdAt: Date.now(),
            createdBlockHint: liveTip.toString(),
            status: "submitting",
            commitId: null,
            commitBlock: null,
            txHash: null,
          });
          return { data, bondWei };
        });

        let submittedTxHash = null;
        try {
          const rcpt = await sendWalletTx({
            to: ADDR.VAULT,
            data: reserved.data,
            valueRau: reserved.bondWei,
            gas: 5000000n,
            expectedFrom: owner,
            rpcEndpoint: capturedRpcUrl,
            expectedInstanceHash: capturedInstanceHash,
            onSubmitted: (txHash) => {
              submittedTxHash = txHash;
              updateCommitAttemptIfMatch(vaultKey, attemptId, {
                status: "submitted",
                txHash,
              });
            },
          });
          const commitId = extractCommitIdFromReceipt(rcpt);
          updateCommitAttemptIfMatch(vaultKey, attemptId, {
            status: "confirmed",
            commitId: commitId.toString(),
            commitBlock: BigInt(rcpt.blockNumber).toString(),
            txHash: rcpt.transactionHash || submittedTxHash,
          });
          closeModal();
          await refreshArena({ force: true });
        } catch (submitErr) {
          // Only delete stored attempt on definitive pre-broadcast user rejection (code 4001) or definitive pre-broadcast client failure.
          // NEVER delete on ambiguous network/RPC timeout errors or receipt timeouts!
          if (!submittedTxHash && (submitErr?.preBroadcastRejected || isUserRejectedError(submitErr))) {
            clearCommitAttemptIfMatch(vaultKey, attemptId);
          } else {
            updateCommitAttemptIfMatch(vaultKey, attemptId, {
              status: submittedTxHash ? "submitted" : "ambiguous",
              ...(submittedTxHash ? { txHash: submittedTxHash } : {}),
              lastError: String(submitErr?.message || submitErr),
            });
            renderVaults();
          }
          throw submitErr;
        }
      } catch (err) {
        logActivity(`commitBreak error: ${err.message}`);
        alert(err.message);
      } finally {
        state.committingVaults.delete(vaultKey);
        commitBtn.disabled = false;
      }
    };
  }
}

function extractCommitIdFromReceipt(rcpt) {
  for (const lg of rcpt.logs || []) {
    if (lg.topics && lg.topics.length >= 3 && lg.topics[0].toLowerCase() === BREAK_COMMITTED_TOPIC) {
      return BigInt(lg.topics[2]);
    }
  }
  return 1n;
}

// --- Supplier Studio ---

function setStudioModule(bytes, name) {
  if (!bytes || bytes.length === 0 || bytes.length > 131072 || bytes.length % 4 !== 0) {
    throw new Error("Module must be non-empty, <= 131,072 bytes, and 4-byte aligned");
  }
  state.studioCode = bytes;
  state.studioCodeName = name;
  const kHash = bytesToHex(keccak256(bytes), true);
  const sHash = bytesToHex(sha256(bytes), false);
  els.binFileMeta.textContent = `${name} • ${bytes.length.toLocaleString("en-US")} bytes • codeHash ${shortHex(kHash)} • sha256:${sHash.slice(0, 16)}...`;
}

async function runSandboxTest() {
  try {
    if (!state.studioCode) {
      throw new Error("Load a compiled RV64IM .bin module first");
    }
    const kind = Number(els.studioKind.value);
    const maxGas = BigInt(els.studioMaxGas.value || "5000000");
    const inputBytes = parseTextOrHex(els.studioDigest.value);
    const pkBytes = kind === 1 ? hexToBytes(els.studioPubKey.value) : new Uint8Array(0);
    const sigBytes = kind === 1 ? hexToBytes(els.studioSig.value) : new Uint8Array(0);
    const selectorVal = kind === 1 ? CONSTANTS.SELECTOR_VERIFY : CONSTANTS.SELECTOR_HASH;

    const frame = encodeInputFrame(selectorVal, pkBytes, inputBytes, sigBytes);
    const calldata = Sandbox.encodeExecute(state.studioCode, frame, maxGas);
    const outHex = await ethCall(ADDR.SANDBOX, calldata, "0x4c4b400");
    const res = Sandbox.decodeExecute(outHex);

    let negText = "N/A";
    if (kind === 1 && sigBytes.length > 0) {
      const badSig = new Uint8Array(sigBytes);
      badSig[0] ^= 0x01;
      const badFrame = encodeInputFrame(selectorVal, pkBytes, inputBytes, badSig);
      const badOut = await ethCall(ADDR.SANDBOX, Sandbox.encodeExecute(state.studioCode, badFrame, maxGas), "0x4c4b400");
      const badRes = Sandbox.decodeExecute(badOut);
      negText = badRes.success && !badRes.valid ? "PASS (1-bit flip rejected)" : "WARNING (1-bit flip accepted!)";
    } else if (kind === 2 && inputBytes.length > 0) {
      const badIn = new Uint8Array(inputBytes);
      badIn[0] ^= 0x01;
      const badFrame = encodeInputFrame(selectorVal, pkBytes, badIn, sigBytes);
      const badOut = await ethCall(ADDR.SANDBOX, Sandbox.encodeExecute(state.studioCode, badFrame, maxGas), "0x4c4b400");
      const badRes = Sandbox.decodeExecute(badOut);
      negText = badRes.success && badRes.output !== res.output ? "PASS (1-bit flip changed digest)" : "WARNING (output unchanged!)";
    }

    const gasNum = Number(res.gasUsed);
    const capNum = Math.max(1, Number(maxGas));
    const pct = Math.min(100, (gasNum / capNum) * 100);
    els.sandboxGasFill.style.width = `${pct.toFixed(1)}%`;
    els.sandboxGasFill.className = gasNum > capNum ? "gas-meter-fill warn" : "gas-meter-fill";
    els.sandboxGasText.textContent = `${gasNum.toLocaleString("en-US")} / ${capNum.toLocaleString("en-US")} gas (${pct.toFixed(1)}%)`;
    els.sandboxStatusText.textContent = res.success && res.valid ? "PASS (VALID)" : res.success ? "REJECTED (INVALID)" : "TRAPPED / FAILED";
    els.sandboxDetailsText.textContent =
      `Output: ${res.output} | Negative 1-Bit-Flip Test: ${negText}`;
    logActivity(`Sandbox 0x67000C tested ${state.studioCodeName}: success=${res.success} valid=${res.valid} gas=${res.gasUsed}`);
  } catch (err) {
    els.sandboxStatusText.textContent = "ERROR";
    els.sandboxDetailsText.textContent = err.message;
    logActivity(`Sandbox error: ${err.message}`);
  }
}

async function publishCipher() {
  try {
    if (!state.studioCode) {
      throw new Error("Load an RV64IM .bin module first");
    }
    const kind = Number(els.studioKind.value);
    const pkMin = kind === 1 ? Number(els.studioPkMin.value || 0) : 0;
    const pkMax = kind === 1 ? Number(els.studioPkMax.value || 0) : 0;
    const sigMax = kind === 1 ? Number(els.studioSigMax.value || 0) : 0;
    const maxGas = BigInt(els.studioMaxGas.value || "5000000");
    const shaHex = bytesToHex(sha256(state.studioCode), false);
    const uri = `sha256:${shaHex} name=${state.studioCodeName || "custom"}`;

    const calldata = Registry.encodeRegisterArenaScheme(
      kind,
      state.studioCode,
      pkMin,
      pkMax,
      sigMax,
      maxGas,
      uri,
    );
    const rcpt = await sendWalletTx({
      to: ADDR.REGISTRY,
      data: calldata,
      valueRau: 0n,
      gas: null,
      fallbackGas: 20000000n,
    });
    const topicSig = bytesToHex(keccak256("SchemeRegistered(uint16,uint8,uint8,bytes32,address)"), true).toLowerCase();
    for (const lg of rcpt.logs || []) {
      if (lg.topics && lg.topics.length >= 2 && lg.topics[0].toLowerCase() === topicSig) {
        const sid = Number(BigInt(lg.topics[1]));
        els.vaultSchemeId.value = String(sid);
        logActivity(`Published cipher algId=${sid} (0x${sid.toString(16)})`);
        break;
      }
    }
    await refreshArena({ force: true });
  } catch (err) {
    logActivity(`Publish cipher failed: ${err.message}`);
    alert(err.message);
  }
}

async function reserveChallenge() {
  try {
    if (!state.walletAddress) {
      await connectWallet();
      if (!state.walletAddress) return;
    }
    const schemeId = Number(els.vaultSchemeId.value);
    const mode = Number(els.vaultMode.value);
    const bountyIOTX = BigInt(els.vaultBountyIOTX.value || "10000");
    if (bountyIOTX < CONSTANTS.MIN_BOUNTY_IOTX) {
      throw new Error(`Minimum BountyStake is ${CONSTANTS.MIN_BOUNTY_IOTX} IOTX`);
    }
    const lockUntilBlock = state.blockNumber + 80n + CONSTANTS.MIN_LOCK_BLOCKS + 1000n;
    const seedOrPk = parseTextOrHex(els.vaultSeedOrPk.value);
    const pkBytes = mode === 1 ? seedOrPk : new Uint8Array(0);
    const seedBytes = mode === 1 ? new Uint8Array(0) : seedOrPk;
    const uri = els.vaultCorpusURI.value.trim();

    const conf = challengeConfigHash(
      schemeId,
      state.walletAddress,
      lockUntilBlock,
      mode,
      pkBytes,
      seedBytes,
    );
    const reserveOwner = state.walletAddress;
    const reserveRpcUrl = state.rpcUrl;
    const reserveInstanceHash = state.instanceBlock1Hash;
    const rcpt = await sendWalletTx({
      to: ADDR.VAULT,
      data: Vault.encodeReserveChallenge(conf),
      valueRau: 0n,
      gas: 1000000n,
      expectedFrom: reserveOwner,
      rpcEndpoint: reserveRpcUrl,
      expectedInstanceHash: reserveInstanceHash,
    });
    const anchorBlock = BigInt(rcpt.blockNumber) + CONSTANTS.ANCHOR_DELAY_BLOCKS;
    state.pendingAnchor = {
      schemeId,
      mode,
      lockUntilBlock,
      pkBytes,
      seedBytes,
      bountyIOTX,
      uri,
      anchorBlock,
      owner: reserveOwner,
      rpcUrl: reserveRpcUrl,
      instanceBlock1Hash: reserveInstanceHash,
    };
    updateAnchorStatus();
    logActivity(`Reserved challenge anchor block #${anchorBlock}. Wait until block #${anchorBlock + 1n}.`);
    await refreshArena({ force: true });
  } catch (err) {
    logActivity(`reserveChallenge failed: ${err.message}`);
    alert(err.message);
  }
}

async function createBountyVault() {
  try {
    if (!state.pendingAnchor) {
      throw new Error("Reserve challenge first");
    }
    const p = state.pendingAnchor;
    if (p.rpcUrl && p.rpcUrl !== state.rpcUrl) {
      state.pendingAnchor = null;
      updateAnchorStatus();
      throw new Error("RPC endpoint changed since reserveChallenge; re-reserve on the current network");
    }
    if (
      p.instanceBlock1Hash &&
      state.instanceBlock1Hash &&
      p.instanceBlock1Hash.toLowerCase() !== state.instanceBlock1Hash.toLowerCase()
    ) {
      state.pendingAnchor = null;
      updateAnchorStatus();
      throw new Error("Chain instance changed since reserveChallenge; re-reserve on the current instance");
    }
    if (state.blockNumber <= p.anchorBlock) {
      throw new Error(`Anchor block #${p.anchorBlock} not finalized yet (current #${state.blockNumber})`);
    }
    let data;
    if (p.mode === 1) {
      const sigA = hexToBytes(els.vaultSigA.value);
      const sigB = hexToBytes(els.vaultSigB.value);
      data = Vault.encodeCreateSignatureVault(
        p.schemeId,
        p.lockUntilBlock,
        p.pkBytes,
        "0x" + "00".repeat(32),
        p.uri,
        p.anchorBlock,
        sigA,
        sigB,
      );
    } else {
      data = Vault.encodeCreateHashVault(
        p.schemeId,
        p.mode,
        p.lockUntilBlock,
        p.anchorBlock,
        p.seedBytes,
        p.uri,
      );
    }
    // Dynamically estimate gas up to 80,000,000 (ActionGasLimit) with 45,000,000 fallback.
    await sendWalletTx({
      to: ADDR.VAULT,
      data,
      valueRau: p.bountyIOTX * 1000000000000000000n,
      gas: null,
      fallbackGas: CONSTANTS.DEFAULT_VAULT_CREATE_GAS,
      expectedFrom: p.owner || null,
      rpcEndpoint: p.rpcUrl || state.rpcUrl,
      expectedInstanceHash: p.instanceBlock1Hash || state.instanceBlock1Hash,
    });
    state.pendingAnchor = null;
    updateAnchorStatus();
    await refreshArena({ force: true });
  } catch (err) {
    logActivity(`createVault failed: ${err.message}`);
    alert(err.message);
  }
}

function updateAnchorStatus() {
  if (!state.pendingAnchor) {
    els.createVaultBtn.disabled = true;
    els.vaultAnchorStatus.textContent = "";
    return;
  }
  if (
    state.pendingAnchor.rpcUrl &&
    state.pendingAnchor.rpcUrl !== state.rpcUrl
  ) {
    state.pendingAnchor = null;
    els.createVaultBtn.disabled = true;
    els.vaultAnchorStatus.textContent = "";
    return;
  }
  if (
    state.pendingAnchor.owner &&
    (!state.walletAddress || state.walletAddress.toLowerCase() !== state.pendingAnchor.owner.toLowerCase())
  ) {
    els.createVaultBtn.disabled = true;
    els.vaultAnchorStatus.textContent = `Anchor #${state.pendingAnchor.anchorBlock} reserved by ${shortAddr(state.pendingAnchor.owner)} — switch wallet or re-reserve.`;
    return;
  }
  const target = state.pendingAnchor.anchorBlock + 1n;
  if (state.blockNumber >= target) {
    els.createVaultBtn.disabled = false;
    els.vaultAnchorStatus.textContent = `Anchor #${state.pendingAnchor.anchorBlock} ready!`;
  } else {
    els.createVaultBtn.disabled = true;
    els.vaultAnchorStatus.textContent = `Waiting ${target - state.blockNumber} block(s) for anchor #${state.pendingAnchor.anchorBlock}...`;
  }
}

async function loadCanarySample() {
  try {
    const hashScheme = state.schemes.find((s) => s.kind === 2 && s.schemeId >= 0x8000);
    if (hashScheme) {
      const codeHex = await ethCall(ADDR.REGISTRY, Registry.encodeGetModuleCode(hashScheme.schemeId));
      const modHex = Registry.decodeGetModuleCode(codeHex);
      const bytes = hexToBytes(modHex);
      setStudioModule(bytes, `onchain-${hashScheme.schemeId}.bin`);
      els.studioKind.value = "2";
      els.studioPkMin.value = "0";
      els.studioPkMax.value = "0";
      els.studioSigMax.value = "0";
      els.studioDigest.value = "IoTeX-Canary-Input-Block-0000001";
      els.studioPubKey.value = "";
      els.studioSig.value = "";
      logActivity(`Loaded real RV64IM module from 0x670001 scheme ${hashScheme.schemeId}.`);
      return;
    }
  } catch {
    // Fallback below if node has no seeded hash scheme yet.
  }

  const words = [
    0x02054283, 0x02154303, 0x02254383, 0x0062c2b3,
    0x0072c2b3, 0x0012b513, 0x00000893, 0x00000073,
  ];
  const sample = new Uint8Array(words.length * 4);
  const dv = new DataView(sample.buffer);
  words.forEach((w, i) => dv.setUint32(i * 4, w, true));
  setStudioModule(sample, "toy_xor_sample.bin");
  els.studioKind.value = "1";
  els.studioPkMin.value = "1";
  els.studioPkMax.value = "32";
  els.studioSigMax.value = "32";
  els.studioPubKey.value = "0xaa";
  els.studioDigest.value = "0x55";
  els.studioSig.value = "0xff";
  logActivity("Loaded built-in RV64IM sample verifier (pk=0xaa, digest=0x55, sig=0xff).");
}

// --- Smart Account Wallet (0x64000B) ---

function switchWorkspaceTab(tabName) {
  const showSmart = tabName === "smartAccount";
  els.tabArenaBtn.classList.toggle("active", !showSmart);
  els.tabSmartAccountBtn.classList.toggle("active", showSmart);
  els.arenaStudioSection.classList.toggle("hidden", showSmart);
  els.smartAccountSection.classList.toggle("hidden", !showSmart);
}

function getSelectedSmartAccountScheme() {
  const sid = Number(els.saSchemeIdInput.value || 0);
  return state.schemes.find((s) => s.schemeId === sid) || null;
}

function resolvedWotsVariant() {
  const explicit = els.saWotsVariantSelect.value;
  if (explicit === "abc" || explicit === "wots_sha256") {
    return explicit;
  }
  const scheme = getSelectedSmartAccountScheme();
  return detectWotsVariant(scheme) || "abc";
}

function populateSmartAccountSchemes() {
  const sigSchemes = state.schemes.filter((s) => s.kind === 1 && s.tier !== 5);
  const currentVal = els.saSchemeIdInput.value;
  if (!sigSchemes.length) {
    els.saSchemeSelect.innerHTML = `<option value="">No active SIGNATURE schemes found</option>`;
    return;
  }

  // Prefer browser WOTS schemes first so developers can test 1-click keygen immediately.
  const sorted = [...sigSchemes].sort((a, b) => {
    const wa = detectWotsVariant(a) ? 0 : 1;
    const wb = detectWotsVariant(b) ? 0 : 1;
    if (wa !== wb) return wa - wb;
    return a.schemeId - b.schemeId;
  });

  els.saSchemeSelect.innerHTML = sorted
    .map((s) => {
      const idHex = "0x" + s.schemeId.toString(16).padStart(4, "0");
      const wotsVar = detectWotsVariant(s);
      const tag = wotsVar ? `[Browser WOTS: ${wotsVar}]` : (s.schemeId === 0x12 ? "[Native SLH-DSA-192s]" : "[Custom/PQ]");
      const label = `${idHex} (${s.schemeId}) ${tag} ${s.metadataURI ? s.metadataURI.slice(0, 48) : ""}`;
      return `<option value="${s.schemeId}">${escapeHtml(label)}</option>`;
    })
    .join("");

  const match = sorted.find((s) => String(s.schemeId) === String(currentVal));
  const chosen = match || sorted[0];
  els.saSchemeSelect.value = String(chosen.schemeId);
  els.saSchemeIdInput.value = String(chosen.schemeId);
  syncSignerModeUI();
}

function hasUsableSmartAccountNonce() {
  const sa = state.smartAccount;
  if (!sa.address || sa.nonceError || sa.nonce === null) return false;
  return !sa.deployed || sa.nonceKnown;
}

function updateSmartAccountSignAvailability() {
  if (!els.saSignIntentBtn) return;
  const isBrowser = els.saSignerModeSelect.value === "wots_browser";
  const sa = state.smartAccount;
  const blockedByNonce = Boolean(sa.address) && (sa.nonceError || (sa.deployed && !sa.nonceKnown));
  els.saSignIntentBtn.disabled = !isBrowser || blockedByNonce;
}

function setSmartAccountAddress(addr) {
  const prev = state.smartAccount.address;
  if (!prev || prev.toLowerCase() !== String(addr || "").toLowerCase()) {
    state.smartAccount = {
      address: addr,
      deployed: false,
      balanceRau: 0n,
      nonce: null,
      nonceKnown: false,
      nonceError: false,
      onChainSchemeId: 0,
      onChainSchemeKnown: false,
    };
  }
  els.saComputedAddrVal.textContent = addr || "--";
}

function syncSignerModeUI() {
  const mode = els.saSignerModeSelect.value;
  const isBrowser = mode === "wots_browser";
  els.saWotsControls.classList.toggle("hidden", !isBrowser);
  els.saSignIntentBtn.classList.toggle("hidden", !isBrowser);
  updateSmartAccountSignAvailability();
}

async function generateBrowserWotsKeypair() {
  try {
    const scheme = getSelectedSmartAccountScheme();
    const detected = detectWotsVariant(scheme);
    if (els.saWotsVariantSelect.value === "auto" && scheme && !detected) {
      throw new Error(
        `Selected scheme ${scheme.schemeId} is not a WOTS-SHA256 template. Select abc_wots / wots_sha256 or switch Signer Mode to Custom Hex.`,
      );
    }
    const variant = resolvedWotsVariant();
    const secretBytes = crypto.getRandomValues(new Uint8Array(32));
    const secretHex = bytesToHex(secretBytes, true);
    const { publicKeyHex } = await wotsKeypairFromSecret(secretBytes, variant);

    els.saSecretHexInput.value = secretHex;
    els.saPubKeyInput.value = publicKeyHex;
    els.saExecSigInput.value = "";
    logSmartAccountActivity(`Generated fresh ${variant} WOTS-SHA256 keypair (pk=${shortHex(publicKeyHex)}) via WebCrypto SHA-256.`);
    await computeCounterfactualSmartAccount();
  } catch (err) {
    logSmartAccountActivity(`Keygen failed: ${err.message}`);
    alert(err.message);
  }
}

async function computeCounterfactualSmartAccount() {
  const rpcEndpoint = state.rpcUrl;
  const gen = state.refreshGen;
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl;
  try {
    const factoryAddr = els.saFactoryInput.value.trim();
    if (!/^0x[0-9a-fA-F]{40}$/.test(factoryAddr)) {
      throw new Error("Enter a valid CipherAccountFactory address (or run with --seed-demo-vaults).");
    }
    const schemeId = Number(els.saSchemeIdInput.value || 0);
    if (!schemeId) throw new Error("Select a valid Signature schemeId.");
    const pkBytes = hexToBytes(els.saPubKeyInput.value || "");
    if (!pkBytes.length) throw new Error("Generate or paste a Cipher Public Key first.");
    const recSchemeId = Number(els.saRecoverySchemeInput.value || 0);
    const recHash = els.saRecoveryHashInput.value.trim() || ZERO_BYTES32;
    const saltHex = els.saSaltInput.value.trim() || ZERO_BYTES32;

    let computedAddr;
    try {
      const callData = Factory.encodeComputeAddress(schemeId, pkBytes, recSchemeId, recHash, saltHex);
      const outHex = await ethCall(factoryAddr, callData, "0x4c4b400", rpcEndpoint);
      computedAddr = Factory.decodeComputeAddress(outHex);
    } catch {
      if (isStale()) return;
      computedAddr = computeCreate2Address(factoryAddr, schemeId, pkBytes, recSchemeId, recHash, saltHex);
    }
    if (isStale()) return;

    setSmartAccountAddress(computedAddr);
    logSmartAccountActivity(`Computed counterfactual Smart Account: ${computedAddr}`);
    await refreshSmartAccountState();
    if (isStale()) return;
    updateIntentDigestPreview();
  } catch (err) {
    if (isStale()) return;
    logSmartAccountActivity(`computeAddress failed: ${err.message}`);
    alert(err.message);
  }
}

async function refreshSmartAccountState(signal = null) {
  const acct = state.smartAccount.address;
  if (!acct || !/^0x[0-9a-fA-F]{40}$/.test(acct)) {
    updateSmartAccountSignAvailability();
    return;
  }
  const rpcEndpoint = state.rpcUrl;
  const gen = state.refreshGen;
  const isStale = () =>
    Boolean(signal?.aborted) ||
    gen !== state.refreshGen ||
    rpcEndpoint !== state.rpcUrl ||
    state.smartAccount.address.toLowerCase() !== acct.toLowerCase();
  const prev = { ...state.smartAccount };
  try {
    const [codeHex, balHex] = await Promise.all([
      rpcCall("eth_getCode", [acct, "latest"], rpcEndpoint, { signal }),
      rpcCall("eth_getBalance", [acct, "latest"], rpcEndpoint, { signal }),
    ]);
    if (isStale()) return;

    const hasCode = Boolean(codeHex && strip0x(codeHex).length > 0);
    const balRau = BigInt(balHex || "0x0");
    let nonce = prev.nonce;
    let nonceKnown = false;
    let nonceError = false;
    let onChainSchemeId = prev.onChainSchemeKnown ? prev.onChainSchemeId : 0;
    let onChainSchemeKnown = prev.onChainSchemeKnown;

    if (!hasCode) {
      nonce = 0n;
      nonceKnown = true;
      nonceError = false;
      onChainSchemeId = 0;
      onChainSchemeKnown = true;
    } else {
      const [nonceRes, schemeRes] = await Promise.allSettled([
        ethCall(acct, Account.encodeNonce(), "0x4c4b400", rpcEndpoint, { signal }),
        ethCall(acct, Account.encodeActiveSchemeId(), "0x4c4b400", rpcEndpoint, { signal }),
      ]);
      if (isStale()) return;

      if (nonceRes.status === "fulfilled") {
        nonce = Account.decodeNonce(nonceRes.value);
        nonceKnown = true;
        nonceError = false;
      } else {
        // Fail closed: keep any prior telemetry for display instead of fabricating nonce=0.
        nonce = prev.deployed && prev.nonce !== null ? prev.nonce : null;
        nonceKnown = false;
        nonceError = true;
      }
      if (schemeRes.status === "fulfilled") {
        onChainSchemeId = Account.decodeActiveSchemeId(schemeRes.value);
        onChainSchemeKnown = true;
      }
    }

    state.smartAccount.deployed = hasCode;
    state.smartAccount.balanceRau = balRau;
    state.smartAccount.nonce = nonce;
    state.smartAccount.nonceKnown = nonceKnown;
    state.smartAccount.nonceError = nonceError;
    state.smartAccount.onChainSchemeId = onChainSchemeId;
    state.smartAccount.onChainSchemeKnown = onChainSchemeKnown;

    els.saDeployStatusBadge.className = hasCode ? "badge badge-ok" : "badge badge-warn";
    els.saDeployStatusBadge.textContent = hasCode
      ? `DEPLOYED (EIP-1167 • ${strip0x(codeHex).length / 2}B)`
      : "Counterfactual (Not Deployed)";
    els.saAccountBalanceVal.textContent = `${formatIOTX(balRau, 4)} IOTX`;
    els.saAccountNonceVal.textContent = nonceError
      ? (nonce !== null ? `${nonce} (stale; RPC error)` : "Unknown (RPC error)")
      : (nonce !== null ? nonce.toString() : "--");
    els.saAccountOnChainSchemeVal.textContent = hasCode
      ? (onChainSchemeKnown
        ? `0x${onChainSchemeId.toString(16).padStart(4, "0")} (${onChainSchemeId})`
        : "Unknown (RPC error)")
      : "--";
    updateSmartAccountSignAvailability();
    updateIntentDigestPreview();
  } catch (err) {
    if (err?.name === "AbortError" || isStale()) return;
    // Fail closed on outer telemetry error while preserving previously displayed values.
    state.smartAccount.nonceKnown = false;
    state.smartAccount.nonceError = true;
    els.saAccountNonceVal.textContent =
      prev.nonce !== null ? `${prev.nonce} (stale; RPC error)` : "Unknown (RPC error)";
    updateSmartAccountSignAvailability();
    updateIntentDigestPreview();
  }
}

async function assertSelectedRpcMatchesRelayer() {
  if (!window.location.protocol.startsWith("http") || !state.clusterMeta?.relayerEnabled) {
    throw new Error("Local devnet relayer is unavailable; switch route to Connected MetaMask Wallet.");
  }
  if (state.chainId !== null && state.chainId !== BUNKERNET_CHAIN_ID) {
    throw new Error(
      `Selected RPC has ChainID ${state.chainId}, expected ${BUNKERNET_CHAIN_ID} (BunkerNet) to use the local relayer.`,
    );
  }
  const relayerRpc = "/rpc";
  const [relayerBlk1, relayerChainHex, selectedBlk1] = await Promise.all([
    rpcCall("eth_getBlockByNumber", ["0x1", false], relayerRpc, { timeoutMs: CLUSTER_META_TIMEOUT_MS }),
    rpcCall("eth_chainId", [], relayerRpc, { timeoutMs: CLUSTER_META_TIMEOUT_MS }).catch(() => null),
    state.rpcUrl === relayerRpc
      ? Promise.resolve(null)
      : rpcCall("eth_getBlockByNumber", ["0x1", false], state.rpcUrl, { timeoutMs: CLUSTER_META_TIMEOUT_MS }),
  ]);
  if (relayerChainHex && Number(BigInt(relayerChainHex)) !== BUNKERNET_CHAIN_ID) {
    throw new Error("Local server relayer RPC is not on BunkerNet ChainID 4691.");
  }
  if (!relayerBlk1 || !relayerBlk1.hash) {
    throw new Error("Local server relayer block #1 hash is unavailable; wait for block #1 before submitting.");
  }
  if (state.rpcUrl !== relayerRpc) {
    const selectedHash = selectedBlk1?.hash || state.instanceBlock1Hash;
    if (!selectedHash) {
      throw new Error(
        `Selected RPC (${state.rpcUrl}) returned no block #1 hash; cannot verify network matches local relayer.`,
      );
    }
    if (selectedHash.toLowerCase() !== relayerBlk1.hash.toLowerCase()) {
      throw new Error(
        `Selected RPC (${state.rpcUrl}, block #1 ${shortHex(selectedHash)}) points to a different chain instance than this server's local relayer (${shortHex(relayerBlk1.hash)}). Switch RPC to /rpc or use MetaMask wallet.`,
      );
    }
  }
}

async function relayCipherTransaction(to, data, valueRau = 0n) {
  await assertSelectedRpcMatchesRelayer();
  const res = await fetchJsonWithDeadline(
    "/api/relay-cipher-tx",
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        to,
        data,
        valueRau: valueRau.toString(),
      }),
    },
    RELAY_TIMEOUT_MS,
  );
  if (!res.ok) {
    let errMsg = `Relayer HTTP ${res.status}`;
    try {
      const parsed = JSON.parse(res.text || "{}");
      if (parsed.error) errMsg = parsed.error;
    } catch {
      if (res.text) errMsg = res.text;
    }
    throw new Error(errMsg);
  }
  return res.data || {};
}

async function createSmartAccount() {
  try {
    const factoryAddr = els.saFactoryInput.value.trim();
    if (!/^0x[0-9a-fA-F]{40}$/.test(factoryAddr)) {
      throw new Error("Invalid CipherAccountFactory address");
    }
    const schemeId = Number(els.saSchemeIdInput.value || 0);
    const pkBytes = hexToBytes(els.saPubKeyInput.value || "");
    if (!pkBytes.length) throw new Error("Generate or paste a Cipher Public Key first.");
    const recSchemeId = Number(els.saRecoverySchemeInput.value || 0);
    const recHash = els.saRecoveryHashInput.value.trim() || ZERO_BYTES32;
    const saltHex = els.saSaltInput.value.trim() || ZERO_BYTES32;
    const valueRau = parseIOTXToRau(els.saCreateFundIOTX.value || "0");

    const data = Factory.encodeCreateAccount(schemeId, pkBytes, recSchemeId, recHash, saltHex);
    const route = els.saRouteSelect.value;

    if (route === "relayer") {
      logSmartAccountActivity(`Submitting CipherAccountFactory.createAccount via devnet relayer...`);
      const res = await relayCipherTransaction(factoryAddr, data, valueRau);
      logSmartAccountActivity(`Deployed Smart Account tx=${res.txHash} (gasUsed=${BigInt(res.gasUsed || "0x0")})`);
    } else {
      const rcpt = await sendWalletTx({
        to: factoryAddr,
        data,
        valueRau,
        gas: null,
        fallbackGas: 5000000n,
      });
      logSmartAccountActivity(`Deployed Smart Account via MetaMask tx=${rcpt.transactionHash}`);
    }
    await computeCounterfactualSmartAccount();
    await refreshArena({ force: true });
  } catch (err) {
    logSmartAccountActivity(`Deploy account failed: ${err.message}`);
    alert(err.message);
  }
}

async function fundSmartAccountViaWallet() {
  try {
    const acct = state.smartAccount.address;
    if (!acct || !/^0x[0-9a-fA-F]{40}$/.test(acct)) {
      throw new Error("Compute a Smart Account address first.");
    }
    const valueRau = parseIOTXToRau(els.saTopUpIOTX.value || "0");
    if (valueRau <= 0n) throw new Error("Enter a positive IOTX top-up amount.");
    const rcpt = await sendWalletTx({
      to: acct,
      data: "0x",
      valueRau,
      gas: 50000n,
    });
    logSmartAccountActivity(`Funded ${shortAddr(acct)} with ${formatIOTX(valueRau, 2)} IOTX (tx=${rcpt.transactionHash})`);
    await refreshSmartAccountState();
    await refreshArena({ force: true });
  } catch (err) {
    logSmartAccountActivity(`Fund account failed: ${err.message}`);
    alert(err.message);
  }
}

function updateIntentDigestPreview() {
  if (!els.saIntentDigestVal) return;
  try {
    const acct = state.smartAccount.address;
    const to = els.saExecToInput.value.trim();
    if (!acct || !/^0x[0-9a-fA-F]{40}$/.test(acct) || !/^0x[0-9a-fA-F]{40}$/.test(to)) {
      els.saIntentDigestVal.textContent = "Compute smart account address and enter valid target address";
      return null;
    }
    if (!hasUsableSmartAccountNonce()) {
      els.saIntentDigestVal.textContent = "Unavailable: account nonce could not be fetched from RPC";
      return null;
    }
    const valueRau = parseIOTXToRau(els.saExecValueInput.value || "0");
    const dataBytes = hexToBytes(els.saExecDataInput.value || "0x");
    const deadline = BigInt(els.saExecDeadlineInput.value || "0");
    const digest = accountIntentDigest(
      BigInt(state.chainId || BUNKERNET_CHAIN_ID),
      acct,
      to,
      valueRau,
      dataBytes,
      state.smartAccount.nonce,
      deadline,
    );
    els.saIntentDigestVal.textContent = `${digest} (nonce=${state.smartAccount.nonce})`;
    return digest;
  } catch (err) {
    els.saIntentDigestVal.textContent = `Invalid intent inputs: ${err.message}`;
    return null;
  }
}

function wotsKeyStorageName(keyFp) {
  return `${WOTS_SIGNED_KEY_PREFIX}${keyFp}`;
}

function computeLegacySeedFingerprint(variant, secretBytes) {
  return bytesToHex(
    sha256(
      new TextEncoder().encode(
        `BUNKERNET_WOTS_KEY_FP_v1:${variant}:${bytesToHex(secretBytes, true).toLowerCase()}`,
      ),
    ),
    true,
  ).toLowerCase();
}

function normalizeParsedWotsEntry(parsed, label = "WOTS one-time key tracking entry") {
  if (typeof parsed === "string") {
    const trimmed = parsed.trim().toLowerCase();
    if (!trimmed) {
      throw new Error(`${label} in localStorage has invalid empty digest; refusing to sign to protect OTS key.`);
    }
    return { digest: trimmed, inFlight: false, token: "" };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed) || typeof parsed.digest !== "string" || !parsed.digest.trim()) {
    throw new Error(`${label} in localStorage has invalid format; refusing to sign to protect OTS key.`);
  }
  return { ...parsed, digest: parsed.digest.trim().toLowerCase() };
}

function parseStoredWotsEntryRaw(raw, label = "WOTS one-time key tracking entry") {
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error(`${label} in localStorage is corrupted; refusing to sign to protect OTS key.`);
  }
  return normalizeParsedWotsEntry(parsed, label);
}

function collectLegacyV1WotsEntries(legacyFps) {
  let raw = null;
  try {
    raw = localStorage.getItem(WOTS_SIGNED_STORAGE_KEY);
  } catch (err) {
    throw new Error(`Cannot access legacy localStorage WOTS store: ${err.message}`);
  }
  if (!raw) return [];
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error("Legacy WOTS one-time key tracking store in localStorage is corrupted; refusing to sign to protect OTS keys.");
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("Legacy WOTS one-time key tracking store in localStorage has invalid format; refusing to sign to protect OTS keys.");
  }
  const out = [];
  for (const fp of legacyFps) {
    if (!Object.prototype.hasOwnProperty.call(parsed, fp)) continue;
    const val = parsed[fp];
    if (val === undefined) continue;
    out.push(normalizeParsedWotsEntry(val, "Legacy WOTS one-time key tracking entry"));
  }
  return out;
}

function collectLegacyV2WotsEntries(legacyFps) {
  const out = [];
  for (const fp of legacyFps) {
    let raw = null;
    try {
      raw = localStorage.getItem(wotsKeyStorageName(fp));
    } catch (err) {
      throw new Error(`Cannot access legacy localStorage WOTS entry: ${err.message}`);
    }
    if (!raw) continue;
    out.push(parseStoredWotsEntryRaw(raw, "Legacy WOTS one-time key entry"));
  }
  return out;
}

function writeAndVerifyWotsSlot(storageKey, serialized, expectedDigest) {
  localStorage.setItem(storageKey, serialized);
  const readRaw = localStorage.getItem(storageKey);
  const check = readRaw ? parseStoredWotsEntryRaw(readRaw) : null;
  if (!check || check.digest !== expectedDigest) {
    throw new Error("storage read-back verification failed");
  }
}

function getStoredWotsEntry(variant, publicKeyHex, legacyFps = []) {
  const storageKey = wotsBurnStorageKey(variant, publicKeyHex);
  let raw = null;
  try {
    raw = localStorage.getItem(storageKey);
  } catch (err) {
    throw new Error(`Cannot access localStorage for WOTS one-time key tracking: ${err.message}`);
  }
  const canonicalEntry = raw ? parseStoredWotsEntryRaw(raw) : null;
  const legacyEntries = legacyFps.length > 0
    ? [...collectLegacyV2WotsEntries(legacyFps), ...collectLegacyV1WotsEntries(legacyFps)]
    : [];

  const allEntries = canonicalEntry ? [canonicalEntry, ...legacyEntries] : legacyEntries;
  if (allEntries.length === 0) {
    return null;
  }

  let selected = allEntries.find((e) => !e.inFlight) || allEntries[0];
  for (const e of allEntries) {
    if (e.digest !== selected.digest) {
      throw new Error("Conflicting WOTS one-time digest bindings in localStorage; refusing to sign to protect OTS key.");
    }
  }

  // Keep canonical v3 and legacy v2 slots synchronized so older open tabs and equivalent seed encodings both stay protected.
  const promoted = { ...selected, publicKeyHex };
  if (!canonicalEntry || (!promoted.inFlight && canonicalEntry.inFlight)) {
    saveStoredWotsEntry(variant, publicKeyHex, promoted, legacyFps);
  } else if (legacyFps.length > 0 && !promoted.inFlight) {
    saveStoredWotsEntry(variant, publicKeyHex, promoted, legacyFps);
  }
  return selected;
}

function saveStoredWotsEntry(variant, publicKeyHex, entry, legacyFps = []) {
  const storageKey = wotsBurnStorageKey(variant, publicKeyHex);
  const normDigest = String(entry.digest || "").toLowerCase();
  const next = { ...entry, digest: normDigest, publicKeyHex };
  const serialized = JSON.stringify(next);
  try {
    writeAndVerifyWotsSlot(storageKey, serialized, normDigest);
    // Mirror to v2 seed-keyed slots so open pre-upgrade tabs cannot reuse the same seed while active.
    for (const fp of legacyFps) {
      writeAndVerifyWotsSlot(wotsKeyStorageName(fp), serialized, normDigest);
    }
  } catch (err) {
    throw new Error(
      `Cannot persist WOTS one-time digest binding to localStorage (${err.message}); aborted before signing to protect OTS key.`,
    );
  }
}

function deleteStoredWotsInFlight(variant, publicKeyHex, token, legacyFps = []) {
  const keys = [wotsBurnStorageKey(variant, publicKeyHex), ...legacyFps.map((fp) => wotsKeyStorageName(fp))];
  for (const storageKey of keys) {
    try {
      const raw = localStorage.getItem(storageKey);
      if (!raw) continue;
      const cur = JSON.parse(raw);
      if (cur && typeof cur === "object" && cur.inFlight && cur.token === token) {
        localStorage.removeItem(storageKey);
      }
    } catch {
      // Ignore storage errors on cleanup.
    }
  }
}

async function withCrossTabWotsLock(variant, publicKeyHex, legacyFps, fn) {
  if (typeof globalThis.navigator !== "undefined" && typeof globalThis.navigator?.locks?.request === "function") {
    const legacyLocks = Array.from(new Set(legacyFps.map((fp) => `bunkernet_wots_${fp}`))).sort();
    const acquireAll = async (idx) => {
      if (idx >= legacyLocks.length) {
        return fn();
      }
      return globalThis.navigator.locks.request(legacyLocks[idx], () => acquireAll(idx + 1));
    };
    return globalThis.navigator.locks.request(wotsLockName(variant, publicKeyHex), () => acquireAll(0));
  }
  throw new Error(
    "Browser WOTS signing requires a secure context (localhost or HTTPS) with navigator.locks enabled to prevent cross-tab one-time-key reuse. Switch to Custom Hex mode for offline CLI signing.",
  );
}

async function signIntentBrowserWots() {
  let reservedCanonicalKey = null;
  let reservedVariant = null;
  let reservedPubKeyHex = null;
  let reservedLegacyFps = [];
  let reservedDigest = null;
  let attemptToken = null;
  let committedToSign = false;
  let priorCompletedEntry = null;
  try {
    const acct = state.smartAccount.address;
    if (!acct || !/^0x[0-9a-fA-F]{40}$/.test(acct)) {
      throw new Error("Compute Smart Account address first.");
    }
    if (!hasUsableSmartAccountNonce()) {
      throw new Error("Cannot sign IntentDigest: deployed smart account nonce could not be fetched from RPC. Refresh account telemetry before signing.");
    }
    const rpcEndpoint = state.rpcUrl;
    const gen = state.refreshGen;
    const expectedNonce = state.smartAccount.nonce;
    const secretBytes = hexToBytes(els.saSecretHexInput.value || "");
    if (!secretBytes.length) {
      throw new Error("Generate a Browser WOTS keypair first.");
    }
    const to = els.saExecToInput.value.trim();
    const valueRau = parseIOTXToRau(els.saExecValueInput.value || "0");
    const dataBytes = hexToBytes(els.saExecDataInput.value || "0x");
    const deadline = BigInt(els.saExecDeadlineInput.value || "0");
    const digest = accountIntentDigest(
      BigInt(state.chainId || BUNKERNET_CHAIN_ID),
      acct,
      to,
      valueRau,
      dataBytes,
      expectedNonce,
      deadline,
    );

    const variant = resolvedWotsVariant();
    // Derive canonical publicKeyHex FIRST so all equivalent seeds (e.g. non-32B S vs SHA256("WOTS-MASTER-v1"||S)) share one lock and burn record.
    const [{ publicKeyHex }, masterBytes] = await Promise.all([
      wotsKeypairFromSecret(secretBytes, variant),
      wotsMasterKey(secretBytes, variant),
    ]);
    const normDerivedPk = strip0x(publicKeyHex).toLowerCase();
    const uiPk = els.saPubKeyInput.value.trim();
    if (uiPk && strip0x(uiPk).toLowerCase() !== normDerivedPk) {
      throw new Error("Derived WOTS public key does not match Smart Account Cipher Public Key input; regenerate or recompute before signing.");
    }

    const wotsCanonicalId = wotsCanonicalKey(variant, publicKeyHex);
    const legacySeedFps = [computeLegacySeedFingerprint(variant, secretBytes)];
    if (variant !== "abc" && secretBytes.length !== 32) {
      legacySeedFps.push(computeLegacySeedFingerprint(variant, masterBytes));
    }

    const normalizedDigest = digest.toLowerCase();
    attemptToken = bytesToHex(crypto.getRandomValues(new Uint8Array(16)), true);

    const sigHex = await withCrossTabWotsLock(variant, publicKeyHex, legacySeedFps, async () => {
      const priorEntry = state.wotsSignedDigests.get(wotsCanonicalId);
      const latestStored = getStoredWotsEntry(variant, publicKeyHex, legacySeedFps);
      const recordedDigest = priorEntry?.digest || latestStored?.digest || null;
      if (recordedDigest && recordedDigest !== normalizedDigest) {
        throw new Error(
          `Refusing WOTS one-time key reuse: this key (${shortHex(publicKeyHex)}) already signed (or is signing) digest ${shortHex(recordedDigest)}. Generate a fresh keypair before signing a new intent.`,
        );
      }
      if (priorEntry?.inFlight) {
        throw new Error("WOTS signing is already in progress for this key.");
      }
      if (priorEntry && !priorEntry.inFlight && priorEntry.digest === normalizedDigest) {
        priorCompletedEntry = { ...priorEntry };
      } else if (latestStored && !latestStored.inFlight && latestStored.digest === normalizedDigest) {
        priorCompletedEntry = { digest: latestStored.digest, inFlight: false, token: latestStored.token || "" };
      }
      if (latestStored?.inFlight && latestStored.token !== attemptToken && Date.now() - (latestStored.ts || 0) < 30000) {
        throw new Error("WOTS signing is already in progress for this key in another tab.");
      }

      state.wotsSignedDigests.set(wotsCanonicalId, { digest: normalizedDigest, inFlight: true, token: attemptToken });
      reservedCanonicalKey = wotsCanonicalId;
      reservedVariant = variant;
      reservedPubKeyHex = publicKeyHex;
      reservedLegacyFps = legacySeedFps;
      reservedDigest = normalizedDigest;

      // Never overwrite an already-completed digest binding with an in-flight marker in persistent storage.
      if (!latestStored || latestStored.inFlight) {
        saveStoredWotsEntry(
          variant,
          publicKeyHex,
          {
            digest: normalizedDigest,
            inFlight: true,
            token: attemptToken,
            ts: Date.now(),
          },
          legacySeedFps,
        );
      }
      const verifyReserve = getStoredWotsEntry(variant, publicKeyHex, legacySeedFps);
      if (verifyReserve && verifyReserve.digest !== normalizedDigest) {
        throw new Error("Refusing concurrent WOTS signing conflict with another tab.");
      }

      const codeNow = await rpcCall("eth_getCode", [acct, "latest"], rpcEndpoint);
      if (gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || state.smartAccount.address.toLowerCase() !== acct.toLowerCase()) {
        throw new Error("RPC endpoint or Smart Account switched during verification; aborted before burning OTS key.");
      }
      const deployedNow = Boolean(codeNow && strip0x(codeNow).length > 0);
      if (deployedNow) {
        const liveNonceHex = await ethCall(acct, Account.encodeNonce(), "0x4c4b400", rpcEndpoint);
        if (gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || state.smartAccount.address.toLowerCase() !== acct.toLowerCase()) {
          throw new Error("RPC endpoint or Smart Account switched during verification; aborted before burning OTS key.");
        }
        const liveNonce = Account.decodeNonce(liveNonceHex);
        if (liveNonce !== expectedNonce) {
          state.smartAccount.deployed = true;
          state.smartAccount.nonce = liveNonce;
          state.smartAccount.nonceKnown = true;
          state.smartAccount.nonceError = false;
          updateSmartAccountSignAvailability();
          updateIntentDigestPreview();
          throw new Error(`Smart Account nonce changed on-chain (${expectedNonce} -> ${liveNonce}); aborted before burning WOTS key.`);
        }
        const callHex = await ethCall(
          acct,
          Account.encodeGetIntentDigest(to, valueRau, dataBytes, expectedNonce, deadline),
          "0x4c4b400",
          rpcEndpoint,
        );
        if (gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl || state.smartAccount.address.toLowerCase() !== acct.toLowerCase()) {
          throw new Error("RPC endpoint or Smart Account switched during verification; aborted before burning OTS key.");
        }
        const onChainDigest = Account.decodeBytes32(callHex);
        if (onChainDigest.toLowerCase() !== digest.toLowerCase()) {
          throw new Error(`IntentDigest mismatch: local=${digest} onChain=${onChainDigest}`);
        }
      }

      const preCommit = getStoredWotsEntry(variant, publicKeyHex, legacySeedFps);
      if (preCommit && preCommit.digest !== normalizedDigest) {
        throw new Error("Refusing WOTS one-time key reuse after concurrent digest reservation.");
      }

      saveStoredWotsEntry(
        variant,
        publicKeyHex,
        {
          digest: normalizedDigest,
          inFlight: false,
          token: attemptToken,
          ts: Date.now(),
        },
        legacySeedFps,
      );
      state.wotsSignedDigests.set(wotsCanonicalId, { digest: normalizedDigest, inFlight: false, token: attemptToken });
      committedToSign = true;

      const signed = await wotsSignDigest(secretBytes, digest, variant);
      return signed.sigHex;
    });

    els.saExecSigInput.value = sigHex;
    logSmartAccountActivity(
      `Signed IntentDigest ${shortHex(digest)} (nonce=${expectedNonce}) with ${variant} WOTS-SHA256 (pk=${shortHex(publicKeyHex)}). OTS key bound to this digest.`,
    );
  } catch (err) {
    if (reservedCanonicalKey && !committedToSign) {
      const cur = state.wotsSignedDigests.get(reservedCanonicalKey);
      if (cur?.inFlight && cur.digest === reservedDigest && cur.token === attemptToken) {
        if (priorCompletedEntry) {
          state.wotsSignedDigests.set(reservedCanonicalKey, { ...priorCompletedEntry, inFlight: false });
        } else {
          state.wotsSignedDigests.delete(reservedCanonicalKey);
        }
      }
      if (attemptToken && !priorCompletedEntry && reservedVariant && reservedPubKeyHex) {
        deleteStoredWotsInFlight(reservedVariant, reservedPubKeyHex, attemptToken, reservedLegacyFps);
      }
    }
    logSmartAccountActivity(`Intent signing failed: ${err.message}`);
    alert(err.message);
  }
}

async function executeWithCipherTx() {
  try {
    const acct = state.smartAccount.address;
    if (!acct || !/^0x[0-9a-fA-F]{40}$/.test(acct)) {
      throw new Error("Compute and deploy a Smart Account first.");
    }
    const to = els.saExecToInput.value.trim();
    const valueRau = parseIOTXToRau(els.saExecValueInput.value || "0");
    const dataBytes = hexToBytes(els.saExecDataInput.value || "0x");
    const deadline = BigInt(els.saExecDeadlineInput.value || "0");
    const sigBytes = hexToBytes(els.saExecSigInput.value || "");
    if (!sigBytes.length) {
      throw new Error("Sign the IntentDigest or paste a valid Pluggable Cipher signature.");
    }
    const calldata = Account.encodeExecuteWithCipher(to, valueRau, dataBytes, deadline, sigBytes);
    const route = els.saRouteSelect.value;
    if (route === "relayer") {
      logSmartAccountActivity(`Relaying executeWithCipher(${shortAddr(to)}, ${formatIOTX(valueRau, 4)} IOTX)...`);
      const res = await relayCipherTransaction(acct, calldata, 0n);
      logSmartAccountActivity(
        `executeWithCipher CONFIRMED tx=${res.txHash} (gasUsed=${BigInt(res.gasUsed || "0x0")}, block=${BigInt(res.blockNumber || "0x0")})`,
      );
    } else {
      const rcpt = await sendWalletTx({
        to: acct,
        data: calldata,
        valueRau: 0n,
        gas: null,
        fallbackGas: 15000000n,
      });
      logSmartAccountActivity(`executeWithCipher CONFIRMED via MetaMask tx=${rcpt.transactionHash}`);
    }
    els.saExecSigInput.value = "";
    state.smartAccount.nonceKnown = false;
    await refreshSmartAccountState();
    await refreshArena({ force: true });
  } catch (err) {
    logSmartAccountActivity(`executeWithCipher failed: ${err.message}`);
    alert(err.message);
  }
}

async function loadSeededSmartAccountDemo() {
  const demo = state.clusterMeta?.seeded?.demoSmartAccount;
  if (!demo) {
    alert("No seeded demo smart account metadata returned by /api/cluster.");
    return;
  }
  els.saFactoryInput.value = demo.factoryAddress;
  els.saSchemeIdInput.value = String(demo.schemeId);
  if (els.saSchemeSelect.querySelector(`option[value="${demo.schemeId}"]`)) {
    els.saSchemeSelect.value = String(demo.schemeId);
  }
  els.saPubKeyInput.value = demo.pubKeyHex.startsWith("0x") ? demo.pubKeyHex : `0x${demo.pubKeyHex}`;
  els.saSaltInput.value = demo.saltHex || ZERO_BYTES32;
  els.saRecoverySchemeInput.value = String(demo.recoverySchemeId ?? 0);
  els.saRecoveryHashInput.value = demo.recoveryPubKeyHash || ZERO_BYTES32;
  els.saSignerModeSelect.value = "custom_hex";
  syncSignerModeUI();
  setSmartAccountAddress(demo.accountAddress);
  logSmartAccountActivity(`Loaded seeded ${demo.schemeName} demo Smart Account: ${demo.accountAddress}`);
  await refreshSmartAccountState();
}

// --- Helpers ---

function parseTextOrHex(str) {
  const s = String(str || "");
  if (s.startsWith("0x") || s.startsWith("0X")) {
    return hexToBytes(s);
  }
  return new TextEncoder().encode(s);
}

function shortHex(h) {
  const s = String(h || "");
  if (s.length <= 16) return s;
  return `${s.slice(0, 10)}...${s.slice(-6)}`;
}

function shortAddr(a) {
  const s = String(a || "");
  if (s.length <= 12) return s;
  return `${s.slice(0, 6)}...${s.slice(-4)}`;
}

function escapeHtml(s) {
  return String(s ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
}

// --- Wire Events & Bootstrap ---

function bindEvents() {
  els.rpcPresetSelect.addEventListener("change", () => {
    const v = els.rpcPresetSelect.value;
    if (v !== "custom") {
      els.rpcUrlInput.value = v;
    }
  });
  els.rpcApplyBtn.addEventListener("click", async () => {
    if (state.activePollController) {
      state.activePollController.abort(new Error("RPC endpoint switched"));
      state.activePollController = null;
    }
    state.refreshGen += 1;
    state.refreshInFlight = null;
    state.chainId = null;
    state.rpcUrl = els.rpcUrlInput.value.trim() || "/rpc";
    state.instanceBlock1Hash = null;
    state.instanceId = null;
    resetChainDiscoveryCaches();
    updateAnchorStatus();
    logActivity(`Switched RPC endpoint to ${state.rpcUrl}`);
    await refreshArena({ force: true });
  });

  els.tabArenaBtn.addEventListener("click", () => switchWorkspaceTab("arena"));
  els.tabSmartAccountBtn.addEventListener("click", () => switchWorkspaceTab("smartAccount"));

  els.walletConnectBtn.addEventListener("click", connectWallet);
  els.claimCreditBtn.addEventListener("click", claimPendingCredit);
  els.refreshArenaBtn.addEventListener("click", () => refreshArena({ force: true }));
  els.modalCloseBtn.addEventListener("click", closeModal);
  els.modalBackdrop.addEventListener("click", (e) => {
    if (e.target === els.modalBackdrop) closeModal();
  });

  els.vaultFilterSelect.addEventListener("change", () => {
    state.vaultFilter = els.vaultFilterSelect.value;
    state.vaultVisibleLimit = VAULT_PAGE_SIZE;
    renderVaults();
  });
  els.vaultLoadMoreBtn.addEventListener("click", () => {
    state.vaultVisibleLimit += VAULT_PAGE_SIZE;
    renderVaults();
  });

  els.vaultList.addEventListener("click", (e) => {
    const btn = e.target.closest("button[data-action]");
    if (!btn) return;
    const action = btn.dataset.action;
    const vaultId = BigInt(btn.dataset.vault);
    handleVaultAction(action, vaultId);
  });

  els.binFileInput.addEventListener("change", async (e) => {
    const file = e.target.files && e.target.files[0];
    if (!file) return;
    try {
      const buf = new Uint8Array(await file.arrayBuffer());
      setStudioModule(buf, file.name);
      logActivity(`Loaded ${file.name} (${buf.length} bytes)`);
    } catch (err) {
      logActivity(`Invalid module file: ${err.message}`);
      alert(err.message);
    }
  });

  els.studioKind.addEventListener("change", () => {
    const isSig = els.studioKind.value === "1";
    if (!isSig) {
      els.studioPkMin.value = "0";
      els.studioPkMax.value = "0";
      els.studioSigMax.value = "0";
    }
  });

  els.vaultMode.addEventListener("change", () => {
    els.sigSelfTestRow.style.display = els.vaultMode.value === "1" ? "grid" : "none";
  });

  els.loadSampleBtn.addEventListener("click", loadCanarySample);
  els.sandboxTestBtn.addEventListener("click", runSandboxTest);
  els.publishCipherBtn.addEventListener("click", publishCipher);
  els.reserveChallengeBtn.addEventListener("click", reserveChallenge);
  els.createVaultBtn.addEventListener("click", createBountyVault);

  // Smart Account Wallet bindings
  els.saLoadDemoBtn.addEventListener("click", loadSeededSmartAccountDemo);
  els.saSchemeSelect.addEventListener("change", () => {
    if (els.saSchemeSelect.value) {
      els.saSchemeIdInput.value = els.saSchemeSelect.value;
    }
  });
  els.saSignerModeSelect.addEventListener("change", syncSignerModeUI);
  els.saGenKeyBtn.addEventListener("click", generateBrowserWotsKeypair);
  els.saRandomSaltBtn.addEventListener("click", () => {
    els.saSaltInput.value = bytesToHex(crypto.getRandomValues(new Uint8Array(32)), true);
  });
  els.saComputeAddrBtn.addEventListener("click", computeCounterfactualSmartAccount);
  els.saRefreshAcctBtn.addEventListener("click", () => refreshSmartAccountState());
  els.saCreateAccountBtn.addEventListener("click", createSmartAccount);
  els.saFundWalletBtn.addEventListener("click", fundSmartAccountViaWallet);
  els.saSignIntentBtn.addEventListener("click", signIntentBrowserWots);
  els.saExecuteBtn.addEventListener("click", executeWithCipherTx);
  for (const el of [els.saExecToInput, els.saExecValueInput, els.saExecDeadlineInput, els.saExecDataInput]) {
    el.addEventListener("input", updateIntentDigestPreview);
  }

  if (window.ethereum && typeof window.ethereum.on === "function") {
    window.ethereum.on("accountsChanged", async (accounts) => {
      state.walletAddress = accounts && accounts.length > 0 ? accounts[0] : null;
      els.walletConnectBtn.textContent = state.walletAddress
        ? shortAddr(state.walletAddress)
        : "Add / Connect BunkerNet (4691)";
      if (!state.walletAddress) {
        els.walletAddrVal.textContent = "Not Connected";
        els.walletBalVal.textContent = "Connect MetaMask";
        state.pendingCreditRau = 0n;
        els.pendingCreditVal.textContent = "Credit: 0 IOTX";
        els.claimCreditBtn.disabled = true;
      } else {
        await refreshWalletBalance();
      }
      renderVaults();
      updateAnchorStatus();
    });
  }
}

function applyClusterMeta(meta, options = {}) {
  const { preserveSelectedRpc = false } = options;
  state.clusterMeta = meta;
  if (!preserveSelectedRpc && meta.rpcUrl) {
    state.rpcUrl = meta.rpcUrl;
    els.rpcUrlInput.value = state.rpcUrl;
  }
  if (meta.validators) {
    els.pqTlsBadge.textContent = `PQ-TLS: Strict (${meta.validators} validators)`;
  }
  const factoryAddr = meta.cipherAccountFactory || meta.seeded?.cipherAccountFactory || "";
  if (factoryAddr) {
    const currentFactory = els.saFactoryInput.value.trim();
    if (
      !preserveSelectedRpc ||
      currentFactory === "" ||
      (state.lastClusterFactory && currentFactory.toLowerCase() === state.lastClusterFactory.toLowerCase())
    ) {
      els.saFactoryInput.value = factoryAddr;
    }
    state.lastClusterFactory = factoryAddr;
    els.factoryHeaderBadge.textContent = `CipherAccountFactory: ${shortAddr(factoryAddr)}`;
  } else {
    els.factoryHeaderBadge.textContent = "CipherAccountFactory: Not seeded";
  }
  if (els.saLoadDemoBtn) {
    els.saLoadDemoBtn.disabled = !meta.seeded?.demoSmartAccount;
  }
  if (!preserveSelectedRpc && !meta.relayerEnabled && els.saRouteSelect) {
    els.saRouteSelect.value = "wallet";
  }
}

async function refreshClusterMetaIfIncomplete(signal = null, isStale = () => false, options = {}) {
  if (!window.location.protocol.startsWith("http")) return;
  const { force = false } = options;
  const needsMeta = force || !state.clusterMeta?.cipherAccountFactory || !state.clusterMeta?.seeded?.demoSmartAccount;
  if (!needsMeta) return;
  try {
    const resp = await fetchJsonWithDeadline("/api/cluster", {}, CLUSTER_META_TIMEOUT_MS, signal);
    if (isStale()) return;
    if (resp.ok && resp.data) {
      applyClusterMeta(resp.data, { preserveSelectedRpc: true });
    }
  } catch {
    // Cluster metadata polling is best-effort while seeding finishes.
  }
}

async function init() {
  bindEvents();
  syncSignerModeUI();

  try {
    const resp = await fetchJsonWithDeadline("/api/cluster", {}, CLUSTER_META_TIMEOUT_MS);
    if (resp.ok && resp.data) {
      applyClusterMeta(resp.data);
    } else {
      state.rpcUrl = "http://127.0.0.1:15014";
      els.rpcPresetSelect.value = state.rpcUrl;
      els.rpcUrlInput.value = state.rpcUrl;
    }
  } catch {
    state.rpcUrl = "http://127.0.0.1:15014";
    els.rpcPresetSelect.value = state.rpcUrl;
    els.rpcUrlInput.value = state.rpcUrl;
  }

  await refreshArena({ force: true });
  const schedulePoll = () => {
    if (state.refreshTimer) {
      clearTimeout(state.refreshTimer);
    }
    state.refreshTimer = setTimeout(async () => {
      try {
        await refreshArena();
      } catch {
        // Errors are already logged inside doRefreshArena; keep polling alive.
      } finally {
        schedulePoll();
      }
    }, 2500);
  };
  schedulePoll();
}

init();
