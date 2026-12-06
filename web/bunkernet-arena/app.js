import {
  ADDR,
  BUNKERNET_CHAIN_ID,
  BUNKERNET_CHAIN_ID_HEX,
  CONSTANTS,
  KIND_LABELS,
  MODE_LABELS,
  Registry,
  SELECTORS,
  Sandbox,
  TIER_LABELS,
  VAULT_STATUS_LABELS,
  Vault,
  bytesToHex,
  challengeConfigHash,
  commitHash,
  encodeInputFrame,
  formatIOTX,
  hexToBytes,
  keccak256,
  packCollisionProof,
  parseIOTXToRau,
  sha256,
  strip0x,
  targetDigest,
} from "./abi.js";

// --- State ---

const state = {
  rpcUrl: window.location.protocol.startsWith("http") ? "/rpc" : "http://127.0.0.1:15014",
  chainId: null,
  blockNumber: 0n,
  finalizedBlock: 0n,
  schemes: [],
  vaults: [],
  vaultPools: new Map(), // vaultId -> { shield: bigint, sword: bigint, tickets: number }
  lastScannedBlock: 0n,
  instanceBlock1Hash: null,
  instanceId: null,
  poolIndexLoadedHash: null,
  totals: null,
  walletAddress: null,
  studioCode: null,
  studioCodeName: "",
  pendingAnchor: null, // { schemeId, mode, lockUntilBlock, pkBytes, seedBytes, uri, anchorBlock, sigA, sigB }
  reqCounter: 0,
  refreshGen: 0,
  refreshTimer: null,
  refreshInFlight: null,
  committingVaults: new Set(),
  openRevealModal: null,
};

const COMMIT_STORAGE_KEY = "bunkernet_arena_pending_commits_v1";
const POOL_INDEX_PREFIX = "bunkernet_arena_pool_index_v1:";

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
  refreshArenaBtn: document.getElementById("refreshArenaBtn"),
  cipherTableBody: document.getElementById("cipherTableBody"),
  vaultList: document.getElementById("vaultList"),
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
};

// --- Logging & Storage ---

function logActivity(msg) {
  const ts = new Date().toLocaleTimeString();
  const prev = els.activityLog.textContent;
  const lines = prev ? prev.split("\n") : [];
  lines.unshift(`[${ts}] ${msg}`);
  els.activityLog.textContent = lines.slice(0, 40).join("\n");
}

function commitStorageKey(vaultId, caller = state.walletAddress) {
  const net = (state.instanceBlock1Hash || state.rpcUrl || "default").toLowerCase();
  const who = (caller || "anon").toLowerCase();
  return `${net}:${who}:${String(vaultId)}`;
}

function loadCommits() {
  try {
    return JSON.parse(localStorage.getItem(COMMIT_STORAGE_KEY) || "{}");
  } catch {
    return {};
  }
}

function getCommitByKey(key) {
  const all = loadCommits();
  return all[key] || null;
}

function saveCommitByKey(key, entry) {
  const all = loadCommits();
  all[key] = entry;
  localStorage.setItem(COMMIT_STORAGE_KEY, JSON.stringify(all));
}

function clearCommitByKey(key) {
  const all = loadCommits();
  delete all[key];
  localStorage.setItem(COMMIT_STORAGE_KEY, JSON.stringify(all));
}

function getPendingCommit(vaultId, caller = state.walletAddress) {
  if (!caller) return null;
  return getCommitByKey(commitStorageKey(vaultId, caller));
}

function saveCommit(vaultId, entry, caller = state.walletAddress) {
  saveCommitByKey(commitStorageKey(vaultId, caller), entry);
}

function clearCommit(vaultId, caller = state.walletAddress) {
  clearCommitByKey(commitStorageKey(vaultId, caller));
}

// --- JSON-RPC Helpers ---

async function rpcCall(method, params = [], rpcEndpoint = state.rpcUrl) {
  const res = await fetch(rpcEndpoint, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: ++state.reqCounter,
      method,
      params,
    }),
  });
  if (!res.ok) {
    throw new Error(`HTTP ${res.status}: ${await res.text()}`);
  }
  const payload = await res.json();
  if (payload.error) {
    throw new Error(payload.error.message || `RPC error ${payload.error.code}`);
  }
  return payload.result;
}

async function ethCall(to, data, gas = "0x17d7840", rpcEndpoint = state.rpcUrl) {
  return rpcCall("eth_call", [{ to, data, gas }, "latest"], rpcEndpoint);
}

function effectiveWalletRpcUrl(rpcEndpoint = state.rpcUrl) {
  if (rpcEndpoint.startsWith("/")) {
    return `${window.location.origin}${rpcEndpoint}`;
  }
  return rpcEndpoint;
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

// --- MetaMask / Web3 Wallet ---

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
    } catch (switchErr) {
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

async function refreshWalletBalance(rpcEndpoint = state.rpcUrl) {
  if (!state.walletAddress) return;
  try {
    const balHex = await rpcCall("eth_getBalance", [state.walletAddress, "latest"], rpcEndpoint);
    if (rpcEndpoint !== state.rpcUrl) return;
    const bal = BigInt(balHex || "0x0");
    els.walletAddrVal.textContent = shortAddr(state.walletAddress);
    els.walletBalVal.textContent = `${formatIOTX(bal, 4)} IOTX`;
  } catch {
    if (rpcEndpoint === state.rpcUrl) {
      els.walletBalVal.textContent = "Balance unavailable";
    }
  }
}

async function estimateTxGas({ from, to, data, valueRau = 0n, fallbackGas = 10000000n, rpcEndpoint = state.rpcUrl }) {
  const maxActionGas = 25000000n;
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
    );
    const est = BigInt(estHex || "0x0");
    if (est > 0n) {
      const padded = (est * 12n) / 10n + 25000n;
      return padded > maxActionGas ? maxActionGas : padded;
    }
  } catch {
    // Fall back to explicit safe upper bound when pre-flight estimation is unavailable.
  }
  return fallbackGas > maxActionGas ? maxActionGas : fallbackGas;
}

async function sendWalletTx({
  to,
  data,
  valueRau = 0n,
  gas = null,
  expectedFrom = null,
  rpcEndpoint = null,
  expectedInstanceHash = null,
  onSubmitted = null,
}) {
  if (!window.ethereum || !state.walletAddress) {
    await connectWallet();
    if (!state.walletAddress) throw new Error("Wallet not connected");
  }
  const targetRpc = rpcEndpoint || state.rpcUrl;
  const targetInstanceHash = expectedInstanceHash || state.instanceBlock1Hash;
  const accounts = await window.ethereum.request({ method: "eth_accounts" }).catch(() => null);
  const activeFrom = accounts && accounts.length > 0 ? accounts[0] : state.walletAddress;
  if (!activeFrom) throw new Error("Wallet not connected");
  state.walletAddress = activeFrom;
  if (expectedFrom && activeFrom.toLowerCase() !== expectedFrom.toLowerCase()) {
    throw new Error(`Connected wallet (${shortAddr(activeFrom)}) does not match required owner (${shortAddr(expectedFrom)}).`);
  }
  const chainIdHex = await window.ethereum.request({ method: "eth_chainId" });
  if (BigInt(chainIdHex) !== BigInt(BUNKERNET_CHAIN_ID)) {
    await window.ethereum.request({
      method: "wallet_switchEthereumChain",
      params: [{ chainId: BUNKERNET_CHAIN_ID_HEX }],
    });
  }
  await assertWalletMatchesDashboardNetwork(targetInstanceHash, targetRpc);
  const txGas = gas !== null
    ? gas
    : await estimateTxGas({ from: activeFrom, to, data, valueRau, fallbackGas: 24000000n, rpcEndpoint: targetRpc });
  const gasPriceHex = await rpcCall("eth_gasPrice", [], targetRpc).catch(() => "0xe8d4a51000");
  const txParams = {
    from: activeFrom,
    to,
    data,
    value: "0x" + valueRau.toString(16),
    gas: "0x" + txGas.toString(16),
    gasPrice: gasPriceHex,
  };
  const txHash = await window.ethereum.request({
    method: "eth_sendTransaction",
    params: [txParams],
  });
  logActivity(`Tx submitted: ${txHash}`);
  if (typeof onSubmitted === "function") {
    onSubmitted(txHash);
  }
  const receipt = await waitForReceipt(txHash, 90000, targetRpc);
  if (BigInt(receipt.status || "0x0") !== 1n) {
    throw new Error(`Transaction reverted: ${txHash}`);
  }
  logActivity(`Tx confirmed in block #${BigInt(receipt.blockNumber)} (${txHash})`);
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

// --- Chain State Discovery ---

function isExecutionRevertError(err) {
  const msg = String(err && err.message ? err.message : err);
  return /revert/i.test(msg);
}

async function discoverSchemes(rpcEndpoint = state.rpcUrl) {
  const schemes = [];
  const fetchScheme = async (id) => {
    const hex = await ethCall(ADDR.REGISTRY, Registry.encodeGetScheme(id), "0x17d7840", rpcEndpoint);
    const rec = Registry.decodeGetScheme(hex);
    let survived = 0n;
    try {
      const sHex = await ethCall(ADDR.VAULT, Vault.encodeSchemeSurvivedBountyBlocks(id), "0x17d7840", rpcEndpoint);
      survived = Vault.decodeSchemeSurvivedBountyBlocks(sHex);
    } catch {
      survived = 0n;
    }
    return { ...rec, survivedBlocks: survived };
  };

  try {
    schemes.push(await fetchScheme(0x0012));
  } catch (err) {
    if (!isExecutionRevertError(err)) {
      throw err;
    }
    // Anchor may not be initialized yet before block 1.
  }
  for (let id = 0x8000; id <= 0xffff; id++) {
    try {
      schemes.push(await fetchScheme(id));
    } catch (err) {
      if (!isExecutionRevertError(err)) {
        throw err;
      }
      break;
    }
  }
  return schemes;
}

async function discoverVaults(rpcEndpoint = state.rpcUrl) {
  const vaults = [];
  for (let id = 1n; ; id++) {
    try {
      const hex = await ethCall(ADDR.VAULT, Vault.encodeGetVault(id), "0x17d7840", rpcEndpoint);
      const v = Vault.decodeGetVault(hex);
      let survived = 0n;
      try {
        const sHex = await ethCall(ADDR.VAULT, Vault.encodeSurvivedBountyBlocks(id), "0x17d7840", rpcEndpoint);
        survived = Vault.decodeSurvivedBountyBlocks(sHex);
      } catch {
        survived = 0n;
      }
      vaults.push({ ...v, survivedBlocks: survived });
    } catch (err) {
      if (!isExecutionRevertError(err)) {
        throw err;
      }
      break;
    }
  }
  return vaults;
}

// Incrementally scan block txs to 0x670002 so each vault shows Shield vs Sword pool bars.
// Note: EVM contract-originated internal calls do not emit pool logs and are reconciled
// against chainwide accountingTotals() in the UI when multiple active vaults exist.
async function scanVaultPools(tipBlock, vaults = [], gen = state.refreshGen, rpcEndpoint = state.rpcUrl, instanceHash = state.instanceBlock1Hash) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl;
  if (isStale()) return;

  if (vaults.length === 0) {
    if (state.totals && state.totals.totalDeposited === 0n) {
      state.lastScannedBlock = tipBlock;
      savePoolIndex(instanceHash);
    }
    return;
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

  const maxBlocksPerRefresh = 400n;
  const start = state.lastScannedBlock + 1n;
  if (tipBlock < start || isStale()) return;
  const end = tipBlock - start > maxBlocksPerRefresh ? start + maxBlocksPerRefresh : tipBlock;

  const vaultTarget = ADDR.VAULT.toLowerCase();
  for (let h = start; h <= end; h++) {
    if (isStale()) return;
    const blockDeltas = new Map();
    try {
      const blk = await rpcCall("eth_getBlockByNumber", ["0x" + h.toString(16), true], rpcEndpoint);
      if (isStale()) return;
      if (blk && Array.isArray(blk.transactions)) {
        for (const tx of blk.transactions) {
          if (!tx.to || tx.to.toLowerCase() !== vaultTarget || !tx.input || tx.input.length < 74) {
            continue;
          }
          const sel = tx.input.slice(0, 10).toLowerCase();
          if (
            sel !== SELECTORS.backShield.toLowerCase() &&
            sel !== SELECTORS.backSword.toLowerCase() &&
            sel !== SELECTORS.submitAttackTicket.toLowerCase()
          ) {
            continue;
          }
          const rcpt = await rpcCall("eth_getTransactionReceipt", [tx.hash], rpcEndpoint);
          if (isStale()) return;
          if (!rcpt || BigInt(rcpt.status || "0x0") !== 1n) {
            continue;
          }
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
    } catch {
      break;
    }
    if (isStale()) return;
    for (const [vid, delta] of blockDeltas.entries()) {
      const entry = state.vaultPools.get(vid) || { shield: 0n, sword: 0n, tickets: 0 };
      entry.shield += delta.shield;
      entry.sword += delta.sword;
      entry.tickets += delta.tickets;
      state.vaultPools.set(vid, entry);
    }
    state.lastScannedBlock = h;
  }
  savePoolIndex(instanceHash);
}

async function refreshArena() {
  if (state.refreshInFlight) {
    return state.refreshInFlight;
  }
  const gen = state.refreshGen;
  const rpcEndpoint = state.rpcUrl;
  let promise;
  promise = (async () => {
    try {
      await doRefreshArena(gen, rpcEndpoint);
    } finally {
      if (state.refreshInFlight === promise) {
        state.refreshInFlight = null;
      }
    }
  })();
  state.refreshInFlight = promise;
  return promise;
}

async function doRefreshArena(gen = state.refreshGen, rpcEndpoint = state.rpcUrl) {
  const isStale = () => gen !== state.refreshGen || rpcEndpoint !== state.rpcUrl;
  try {
    const chainIdHex = await rpcCall("eth_chainId", [], rpcEndpoint);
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

    const blockHex = await rpcCall("eth_blockNumber", [], rpcEndpoint);
    if (isStale()) return;
    state.blockNumber = BigInt(blockHex || "0x0");
    els.blockHeightVal.textContent = `#${state.blockNumber.toLocaleString("en-US")}`;
    if (state.blockNumber < state.lastScannedBlock) {
      state.lastScannedBlock = 0n;
      state.vaultPools.clear();
      state.pendingAnchor = null;
    }
    if (state.blockNumber >= 1n) {
      const blk1 = await rpcCall("eth_getBlockByNumber", ["0x1", false], rpcEndpoint).catch(() => null);
      if (isStale()) return;
      if (blk1 && blk1.hash) {
        if (state.instanceBlock1Hash && blk1.hash.toLowerCase() !== state.instanceBlock1Hash.toLowerCase()) {
          state.lastScannedBlock = 0n;
          state.vaultPools.clear();
          state.pendingAnchor = null;
          state.poolIndexLoadedHash = null;
          logActivity(`Detected new chain instance at ${rpcEndpoint} (block #1 ${shortHex(blk1.hash)}); reset pool cache.`);
        }
        state.instanceBlock1Hash = blk1.hash;
        state.instanceId = blk1.hash;
        if (state.poolIndexLoadedHash !== blk1.hash) {
          loadPoolIndex(blk1.hash, state.blockNumber);
          state.poolIndexLoadedHash = blk1.hash;
        }
      }
    }

    try {
      const finHex = await ethCall(ADDR.REGISTRY, Registry.encodeFinalizedBlock(), "0x17d7840", rpcEndpoint);
      if (isStale()) return;
      state.finalizedBlock = Registry.decodeFinalizedBlock(finHex);
      els.finalizedBlockVal.textContent = `Finalized: #${state.finalizedBlock.toLocaleString("en-US")} | Auto-Poll: ON`;
    } catch {
      if (isStale()) return;
      els.finalizedBlockVal.textContent = "Finalized: -- | Auto-Poll: ON";
    }

    const burnHex = await rpcCall("eth_getBalance", [ADDR.BURN_SINK, "latest"], rpcEndpoint);
    if (isStale()) return;
    const burnBal = BigInt(burnHex || "0x0");
    els.burnBalanceVal.textContent = `${formatIOTX(burnBal, 2)} IOTX`;

    try {
      const totalsHex = await ethCall(ADDR.VAULT, Vault.encodeAccountingTotals(), "0x17d7840", rpcEndpoint);
      if (isStale()) return;
      const totals = Vault.decodeAccountingTotals(totalsHex);
      state.totals = totals;
      els.totalBountyVal.textContent = `${formatIOTX(totals.bountyBalance, 2)} IOTX`;
      els.accountingSummarySub.textContent =
        `Shield: ${formatIOTX(totals.shieldPool, 0)} | Sword: ${formatIOTX(totals.swordPool, 0)} | Deposited: ${formatIOTX(totals.totalDeposited, 0)} IOTX`;
    } catch {
      if (isStale()) return;
      state.totals = null;
      els.totalBountyVal.textContent = "0 IOTX";
    }

    const schemes = await discoverSchemes(rpcEndpoint);
    if (isStale()) return;
    const vaults = await discoverVaults(rpcEndpoint);
    if (isStale()) return;
    await scanVaultPools(state.blockNumber, vaults, gen, rpcEndpoint, state.instanceBlock1Hash);
    if (isStale()) return;
    state.schemes = schemes;
    state.vaults = vaults;

    renderCiphers();
    renderVaults();
    refreshOpenRevealModal();
    updateAnchorStatus();
    await refreshWalletBalance(rpcEndpoint);
  } catch (err) {
    if (isStale()) return;
    els.chainBadge.className = "badge badge-danger";
    els.chainBadge.textContent = "RPC Offline";
    logActivity(`RPC poll error: ${err.message}`);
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

  els.vaultList.innerHTML = state.vaults
    .map((v) => {
      const scheme = schemeMap.get(v.schemeId);
      const tier = scheme ? scheme.tier : 0;
      const tierLabel = TIER_LABELS[tier] || `TIER_${tier}`;
      const statusLabel = VAULT_STATUS_LABELS[v.status] || `STATUS_${v.status}`;
      const modeLabel = MODE_LABELS[v.mode] || `MODE_${v.mode}`;
      const pools = state.vaultPools.get(v.vaultId) || { shield: 0n, sword: 0n, tickets: 0 };
      const isBroken = v.status === 2;
      const isSettled = v.status !== 1;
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

      return `
        <article class="vault-card ${isBroken ? "broken" : ""}" data-vault-id="${v.vaultId}">
          <div class="vault-top">
            <div class="vault-title">
              <span>Vault #${v.vaultId}</span>
              <span class="badge">${escapeHtml(modeLabel)}</span>
              <span class="${tierBadgeClass(tier)}">${escapeHtml(tierLabel)}</span>
              <span class="badge ${isBroken ? "badge-danger" : "badge-ok"}">${statusLabel}</span>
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
            Ticket Fee: min 10 IOTX (40% Jackpot / 40% Shield Yield / 20% Burn to 0x...dEaD) • Tickets: ${pools.tickets} • Active Commits: ${v.activeUnrevealedCommits}
            ${isBroken ? ` • Winner: ${shortAddr(v.winner)} (Escrow: ${formatIOTX(v.winnerEscrow, 2)} IOTX)` : ""}
          </div>

          <div class="vault-actions">
            <button class="btn btn-shield" data-action="backShield" data-vault="${v.vaultId}" ${isSettled ? "disabled" : ""}>
              Back Shield
            </button>
            <button class="btn btn-sword" data-action="backSword" data-vault="${v.vaultId}" ${isSettled ? "disabled" : ""}>
              Back Sword
            </button>
            <button class="btn" data-action="attackTicket" data-vault="${v.vaultId}" ${isSettled ? "disabled" : ""}>
              Submit Attack Ticket
            </button>
            <button class="btn btn-amber" data-action="breakChallenge" data-vault="${v.vaultId}" ${isSettled ? "disabled" : ""}>
              ${pendingCommit ? "Reveal Pending Break" : "Launch Break Challenge (Commit -> Reveal)"}
            </button>
          </div>
        </article>
      `;
    })
    .join("");
}

// --- Modal Workflows ---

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
      const vaultHex = await ethCall(ADDR.VAULT, Vault.encodeGetVault(vaultId), "0x17d7840", rpcEndpoint);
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
  const topicSig = bytesToHex(keccak256("BreakCommitted(uint64,uint64,address,bytes32)"), true);
  const vaultTopic = "0x" + BigInt(vault.vaultId).toString(16).padStart(64, "0");
  const nextBlock = tipBlock + 1n;
  // Bound query strictly to the MAX_REVEAL_BLOCKS (1440) reveal window so it never
  // exceeds API RangeQueryLimit (default 2000 blocks) on long-lived vaults.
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
          topics: [topicSig, vaultTopic],
        },
      ],
      rpcEndpoint,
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

async function handleVaultAction(action, vaultId) {
  const vault = state.vaults.find((v) => v.vaultId === vaultId);
  if (!vault) return;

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
        await refreshArena();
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
          rpcEndpoint: capturedRpcUrl,
          expectedInstanceHash: capturedInstanceHash,
        });
        closeModal();
        await refreshArena();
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
    const pending = getCommitByKey(commitKey);
    const { vault: snapVault, blockNumber: snapBlk } = await fetchConsistentVaultSnapshot(vaultId, targetRpcUrl);
    const k = await computePostPruneActiveCommits(snapVault, targetRpcUrl, snapBlk);
    const bondIOTX = CONSTANTS.CLAIM_BOND_IOTX * (k + 1n) * (k + 1n);

    if (pending) {
      // If commit receipt was interrupted after submission, attempt recovery before rendering Reveal UI.
      if ((!pending.commitBlock || !pending.commitId) && pending.txHash) {
        try {
          const recovered = await rpcCall("eth_getTransactionReceipt", [pending.txHash], targetRpcUrl);
          const minedStatus = recovered && recovered.blockNumber ? BigInt(recovered.status || "0x0") : null;
          if (minedStatus === 1n) {
            pending.commitId = extractCommitIdFromReceipt(recovered).toString();
            pending.commitBlock = BigInt(recovered.blockNumber).toString();
            pending.status = "confirmed";
            saveCommitByKey(commitKey, pending);
          } else if (minedStatus !== null) {
            clearCommitByKey(commitKey);
            alert(`Previous commitBreak transaction failed on-chain (status ${recovered.status}); local pending secret cleared.`);
            await refreshArena();
            return;
          }
        } catch {
          // RPC temporary failure: keep secret safe and show pending status below.
        }
      }
      const hasReceipt = pending.commitBlock !== null && pending.commitBlock !== undefined && pending.commitId;
      const commitBlk = hasReceipt ? BigInt(pending.commitBlock) : 0n;
      const revealAt = commitBlk + CONSTANTS.MIN_REVEAL_BLOCKS;
      const ready = hasReceipt && state.blockNumber >= revealAt;
      const remaining = hasReceipt ? (ready ? 0n : revealAt - state.blockNumber) : 0n;
      state.openRevealModal = { vaultId, owner, commitBlk, hasReceipt };
      openModal(
        `Step 2: Reveal Break — Vault #${vaultId}`,
        `
          <div class="sandbox-result">
            <div>Commit ID: <strong>${hasReceipt ? pending.commitId : "Pending receipt recovery"}</strong>${hasReceipt ? ` (block #${commitBlk})` : ""}</div>
            ${pending.txHash ? `<div>Tx Hash: <code>${escapeHtml(pending.txHash)}</code></div>` : ""}
            ${hasReceipt
              ? `<div>Reveal Window: #${revealAt} .. #${commitBlk + CONSTANTS.MAX_REVEAL_BLOCKS}</div>
                 <div id="modalRevealStatusText">Status: <strong>${ready ? "READY TO REVEAL" : `Wait ${remaining} more block(s)`}</strong></div>`
              : `<div>Secret salt & proof are safely persisted locally. Refresh once the commit tx mines.</div>`}
          </div>
          <div style="display:flex;gap:8px;flex-wrap:wrap;">
            ${hasReceipt
              ? `<button id="modalRevealBreakBtn" class="btn btn-sword" ${ready ? "" : "disabled"}>
                   Execute revealBreak(${vaultId}, ${pending.commitId})
                 </button>`
              : `<button id="modalRetryRecoverBtn" class="btn btn-amber">Check Commit Receipt</button>`}
            <button id="modalDiscardCommitBtn" class="btn">Discard Local Commit</button>
          </div>
        `,
      );
      document.getElementById("modalDiscardCommitBtn").onclick = () => {
        clearCommitByKey(commitKey);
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
              expectedFrom: owner,
              rpcEndpoint: targetRpcUrl,
              expectedInstanceHash: targetInstanceHash,
            });
            clearCommitByKey(commitKey);
            closeModal();
            await refreshArena();
          } catch (err) {
            logActivity(`revealBreak failed: ${err.message}`);
            alert(err.message);
          }
        };
      }
      return;
    }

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
      if (state.committingVaults.has(vaultKey) || getCommitByKey(vaultKey)) {
        return;
      }
      state.committingVaults.add(vaultKey);
      commitBtn.disabled = true;
      const attemptId = bytesToHex(crypto.getRandomValues(new Uint8Array(8)), false);
      try {
        if (!state.walletAddress || state.walletAddress.toLowerCase() !== owner.toLowerCase()) {
          throw new Error("Connected wallet changed; reopen Break Challenge modal.");
        }
        assertModalNetworkMatch(capturedRpcUrl, capturedInstanceHash, "Break Challenge");
        if (getCommitByKey(vaultKey)) {
          throw new Error("A pending commit already exists for this vault");
        }
        const { vault: liveVault, blockNumber: liveTip } = await fetchConsistentVaultSnapshot(modalVault.vaultId, capturedRpcUrl);
        if (liveVault.schemeId !== modalVault.schemeId || liveVault.mode !== modalVault.mode) {
          throw new Error("Vault parameters changed on-chain; reopen Break Challenge modal.");
        }
        const proofBytes = hexToBytes(document.getElementById("modalBreakProof").value);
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
        let submittedTxHash = null;
        // Persist commit secret & proof BEFORE submitting tx under the captured network key.
        saveCommitByKey(vaultKey, {
          attemptId,
          status: "submitting",
          commitId: null,
          commitBlock: null,
          txHash: null,
          commitHash: cHash,
          saltHex,
          proofHex,
        });
        try {
          const rcpt = await sendWalletTx({
            to: ADDR.VAULT,
            data,
            valueRau: bondWei,
            gas: 5000000n,
            expectedFrom: owner,
            rpcEndpoint: capturedRpcUrl,
            expectedInstanceHash: capturedInstanceHash,
            onSubmitted: (txHash) => {
              submittedTxHash = txHash;
              saveCommitByKey(vaultKey, {
                attemptId,
                status: "submitted",
                commitId: null,
                commitBlock: null,
                txHash,
                commitHash: cHash,
                saltHex,
                proofHex,
              });
            },
          });
          const commitId = extractCommitIdFromReceipt(rcpt);
          saveCommitByKey(vaultKey, {
            attemptId,
            status: "confirmed",
            commitId: commitId.toString(),
            commitBlock: BigInt(rcpt.blockNumber).toString(),
            txHash: rcpt.transactionHash || submittedTxHash,
            commitHash: cHash,
            saltHex,
            proofHex,
          });
          closeModal();
          await refreshArena();
        } catch (submitErr) {
          if (!submittedTxHash && getCommitByKey(vaultKey)?.attemptId === attemptId) {
            clearCommitByKey(vaultKey);
          }
          throw submitErr;
        }
      } catch (err) {
        logActivity(`commitBreak failed: ${err.message}`);
        alert(err.message);
      } finally {
        state.committingVaults.delete(vaultKey);
        commitBtn.disabled = false;
      }
    };
  }
}

function extractCommitIdFromReceipt(rcpt) {
  const topicSig = bytesToHex(keccak256("BreakCommitted(uint64,uint64,address,bytes32)"), true).toLowerCase();
  for (const lg of rcpt.logs || []) {
    if (lg.topics && lg.topics.length >= 3 && lg.topics[0].toLowerCase() === topicSig) {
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
    const outHex = await ethCall(ADDR.SANDBOX, calldata, "0x17d7840");
    const res = Sandbox.decodeExecute(outHex);

    // Automatic 1-bit-flip negative test!
    let negText = "N/A";
    if (kind === 1 && sigBytes.length > 0) {
      const badSig = new Uint8Array(sigBytes);
      badSig[0] ^= 0x01;
      const badFrame = encodeInputFrame(selectorVal, pkBytes, inputBytes, badSig);
      const badOut = await ethCall(ADDR.SANDBOX, Sandbox.encodeExecute(state.studioCode, badFrame, maxGas));
      const badRes = Sandbox.decodeExecute(badOut);
      negText = badRes.success && !badRes.valid ? "PASS (1-bit flip rejected)" : "WARNING (1-bit flip accepted!)";
    } else if (kind === 2 && inputBytes.length > 0) {
      const badIn = new Uint8Array(inputBytes);
      badIn[0] ^= 0x01;
      const badFrame = encodeInputFrame(selectorVal, pkBytes, badIn, sigBytes);
      const badOut = await ethCall(ADDR.SANDBOX, Sandbox.encodeExecute(state.studioCode, badFrame, maxGas));
      const badRes = Sandbox.decodeExecute(badOut);
      negText = badRes.success && badRes.output !== res.output ? "PASS (1-bit flip changed digest)" : "WARNING (output unchanged!)";
    }

    const gasNum = Number(res.gasUsed);
    const pct = Math.min(100, (gasNum / Number(CONSTANTS.MAX_VERIFY_GAS_MAINNET)) * 100);
    els.sandboxGasFill.style.width = `${pct.toFixed(1)}%`;
    els.sandboxGasFill.className = gasNum > Number(CONSTANTS.MAX_VERIFY_GAS_MAINNET) ? "gas-meter-fill warn" : "gas-meter-fill";
    els.sandboxGasText.textContent = `${gasNum.toLocaleString("en-US")} / 5,000,000 gas (${pct.toFixed(1)}%)`;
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
    const rcpt = await sendWalletTx({ to: ADDR.REGISTRY, data: calldata, valueRau: 0n, gas: null });
    const topicSig = bytesToHex(keccak256("SchemeRegistered(uint16,uint8,uint8,bytes32,address)"), true).toLowerCase();
    for (const lg of rcpt.logs || []) {
      if (lg.topics && lg.topics.length >= 2 && lg.topics[0].toLowerCase() === topicSig) {
        const sid = Number(BigInt(lg.topics[1]));
        els.vaultSchemeId.value = String(sid);
        logActivity(`Published cipher algId=${sid} (0x${sid.toString(16)})`);
        break;
      }
    }
    await refreshArena();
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
    await refreshArena();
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
    await sendWalletTx({
      to: ADDR.VAULT,
      data,
      valueRau: p.bountyIOTX * 1000000000000000000n,
      gas: 20000000n,
      expectedFrom: p.owner || null,
      rpcEndpoint: p.rpcUrl || state.rpcUrl,
      expectedInstanceHash: p.instanceBlock1Hash || state.instanceBlock1Hash,
    });
    state.pendingAnchor = null;
    updateAnchorStatus();
    await refreshArena();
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
    // Prefer fetching a real compiled Rust RV64IM module already registered on 0x670001.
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

  // Minimal deterministic RV64IM verifier: checks sig[0] == (pk[0] ^ input[0]), ecall halt.
  // Instructions (little-endian uint32):
  //   lbu t0, 32(a0)   -> pk[0]    (0x02054283)
  //   lbu t1, 33(a0)   -> input[0] (0x02154303)
  //   lbu t2, 34(a0)   -> sig[0]   (0x02254383)
  //   xor t0, t0, t1               (0x0062c2b3)
  //   xor t0, t0, t2               (0x0072c2b3)
  //   seqz a0, t0                  (0x0012b513) -> sltiu a0, t0, 1
  //   li a7, 0                     (0x00000893)
  //   ecall                        (0x00000073)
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
    state.refreshGen += 1;
    state.refreshInFlight = null;
    state.rpcUrl = els.rpcUrlInput.value.trim() || "/rpc";
    state.lastScannedBlock = 0n;
    state.instanceBlock1Hash = null;
    state.instanceId = null;
    state.poolIndexLoadedHash = null;
    state.totals = null;
    state.vaultPools.clear();
    state.pendingAnchor = null;
    updateAnchorStatus();
    logActivity(`Switched RPC endpoint to ${state.rpcUrl}`);
    await refreshArena();
  });

  els.walletConnectBtn.addEventListener("click", connectWallet);
  els.refreshArenaBtn.addEventListener("click", refreshArena);
  els.modalCloseBtn.addEventListener("click", closeModal);
  els.modalBackdrop.addEventListener("click", (e) => {
    if (e.target === els.modalBackdrop) closeModal();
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

  if (window.ethereum && typeof window.ethereum.on === "function") {
    window.ethereum.on("accountsChanged", async (accounts) => {
      state.walletAddress = accounts && accounts.length > 0 ? accounts[0] : null;
      els.walletConnectBtn.textContent = state.walletAddress
        ? shortAddr(state.walletAddress)
        : "Connect / Add BunkerNet (4691)";
      if (!state.walletAddress) {
        els.walletAddrVal.textContent = "Not connected";
        els.walletBalVal.textContent = "Connect MetaMask";
      } else {
        await refreshWalletBalance();
      }
      renderVaults();
      updateAnchorStatus();
    });
  }
}

async function init() {
  bindEvents();

  // Check if served by bunkernet-launch --serve-arena; otherwise fall back to localhost:15014.
  try {
    const resp = await fetch("/api/cluster");
    if (resp.ok) {
      const meta = await resp.json();
      state.rpcUrl = meta.rpcUrl || "/rpc";
      els.rpcUrlInput.value = state.rpcUrl;
      els.pqTlsBadge.textContent = `PQ-TLS: Strict (${meta.validators} validators)`;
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

  await refreshArena();
  const schedulePoll = () => {
    state.refreshTimer = setTimeout(async () => {
      try {
        await refreshArena();
      } finally {
        schedulePoll();
      }
    }, 2500);
  };
  schedulePoll();
}

init();
