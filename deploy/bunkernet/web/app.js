'use strict';
(() => {
  const {
    ADDR,
    hexToBytes,
    bytesToHex,
    sha256,
    keccak256,
    formatTestGas,
  } = globalThis.BPQAbi;

  const GAS_UNIT = 'test-IOTX';
  const ESCROW_UNIT = 'test units';
  const opLabel = (kind) => (BPQ.opLabels && BPQ.opLabels[kind]) || kind;

  const $ = (id) => document.getElementById(id);

  function esc(val) {
    return String(val ?? '').replace(/[&<>"']/g, (ch) => ({
      '&': '&amp;',
      '<': '&lt;',
      '>': '&gt;',
      '"': '&quot;',
      "'": '&#39;',
    }[ch]));
  }

  function shortHex(v) {
    const s = String(v || '');
    return s.length > 18 ? `${s.slice(0, 10)}…${s.slice(-6)}` : s;
  }

  function num(v) {
    return Number(v || 0).toLocaleString('en-US');
  }

  function txExplorerHref(txHash) {
    return BPQ.explorerTxUrl(txHash, Network.meta?.explorerUrl);
  }

  function blockExplorerHref(blockNum) {
    return BPQ.explorerBlockUrl(blockNum, Network.meta?.explorerUrl);
  }

  let toastTimer = null;
  let activeTierTab = 'all';
  let activeSubnetTab = 'all';
  let activeCommit = null;
  let refreshInFlight = null;
  let refreshQueued = false;
  let lastBlocks = [];
  let lastTxs = [];
  let selectedWalletCipher = '';

  function toast(message) {
    const el = $('toast');
    el.textContent = message;
    el.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.remove('show'), 5000);
  }

  async function guard(fn, btn) {
    if (btn && btn.disabled) return;
    try {
      if (btn) btn.disabled = true;
      await fn();
    } catch (err) {
      toast(err?.message || 'Operation failed.');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function openDialog(id) {
    const dlg = $(id);
    if (dlg && typeof dlg.showModal === 'function') {
      dlg.showModal();
    }
  }

  function route() {
    const raw = (globalThis.location?.hash || '').slice(1).toLowerCase();
    if (raw === 'faucet-panel') {
      document.querySelectorAll('.view').forEach((section) => {
        section.hidden = section.id !== 'view-arena';
      });
      document.querySelectorAll('nav a[data-route]').forEach((link) => {
        const isActive = link.dataset.route === 'arena';
        link.classList.toggle('active', isActive);
        if (isActive) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
      });
      $('faucet-panel')?.scrollIntoView({ behavior: 'smooth', block: 'start' });
      return;
    }

    const mapped = raw === 'overview' || raw === 'subnets' || raw === '' ? 'arena' : raw;
    const valid = ['arena', 'ciphers', 'wallet', 'explorer', 'developers'].includes(mapped) ? mapped : 'arena';

    document.querySelectorAll('.view').forEach((section) => {
      section.hidden = section.id !== `view-${valid}`;
    });
    document.querySelectorAll('nav a[data-route]').forEach((link) => {
      const isActive = link.dataset.route === valid;
      link.classList.toggle('active', isActive);
      if (isActive) {
        link.setAttribute('aria-current', 'page');
      } else {
        link.removeAttribute('aria-current');
      }
    });
  }

  function updateDynamicLinksAndDocs() {
    const base = Network.endpoints.api || BPQ.endpoints.api;
    const hubRpc = Network.endpoints.rpc || `${base}/rpc`;
    const s9001Rpc = Network.endpoints.subnet9001Rpc || `${base}/rpc/subnet-9001`;
    const s9002Rpc = Network.endpoints.subnet9002Rpc || `${base}/rpc/subnet-9002`;
    const networkApi = Network.endpoints.network || `${base}/api/network`;
    const explorerBase = Network.explorerBaseUrl || BPQ.getExplorerBaseUrl();

    const navEx = $('nav-block-explorer');
    if (navEx) navEx.href = explorerBase;
    const footerEx = $('footer-block-explorer');
    if (footerEx) footerEx.href = explorerBase;
    const openBs = $('open-full-blockscout');
    if (openBs) openBs.href = explorerBase;

    const customRpcInput = $('custom-rpc');
    if (customRpcInput && !customRpcInput.value) {
      customRpcInput.value = hubRpc;
    }

    const setTxt = (id, text) => {
      const el = $(id);
      if (el) el.textContent = text;
    };

    setTxt('doc-hub-rpc', hubRpc);
    setTxt('doc-s9001-rpc', s9001Rpc);
    setTxt('doc-s9002-rpc', s9002Rpc);
    setTxt('doc-network-api', networkApi);
    setTxt('doc-explorer-url', explorerBase);

    const registryAddr = Network.meta?.contracts?.lightClientRegistry
      || Network.meta?.lightClientRegistry
      || '<REGISTRY_ADDR>';

    setTxt('cli-code', `# Build the CLI from the pqai branch
git clone -b pqai https://github.com/iotexproject/iotex-core.git
cd iotex-core && go build -o bunkernet-cli ./tools/bunkernet-cli

# Scaffold your plugin and test your verifier against the Hub sandbox locally
./bunkernet-cli init --name my-subnet --alg MyScheme
./bunkernet-cli test --plugin compact-mq

# Start the isolated sidecar and register your subnet on the Hub
./bunkernet-cli sidecar --plugin compact-mq --sock /tmp/bunkernet-sidecar.sock
./bunkernet-cli register --rpc ${hubRpc} --registry ${registryAddr} --plugin compact-mq
./bunkernet-cli scorecard --rpc ${hubRpc} --registry ${registryAddr}`);

    setTxt('network-code', JSON.stringify({
      chainId: '0x1253',
      chainName: 'BunkerNet Hub',
      nativeCurrency: { name: 'Test IOTX', symbol: 'IOTX', decimals: 18 },
      rpcUrls: [hubRpc],
      blockExplorerUrls: [explorerBase],
      subnets: {
        '0x9001': s9001Rpc,
        '0x9002': s9002Rpc,
      },
    }, null, 2));

    setTxt('foundry-code', `cast block-number --rpc-url ${hubRpc}
cast block-number --rpc-url ${s9001Rpc}
cast block-number --rpc-url ${s9002Rpc}
cast call 0x0000000000000000000000000000000000670001 "finalizedBlock()(uint64)" --rpc-url ${hubRpc}`);

    setTxt('viem-code', `import { defineChain, createPublicClient, http } from 'viem';

export const bunkernet = defineChain({
  id: 4691,
  name: 'BunkerNet Hub',
  nativeCurrency: { name: 'Test IOTX', symbol: 'IOTX', decimals: 18 },
  rpcUrls: { default: { http: ['${hubRpc}'] } },
  blockExplorers: { default: { name: 'Blockscout', url: '${explorerBase}' } },
});

const client = createPublicClient({ chain: bunkernet, transport: http() });`);
  }

  function setSelectOptions(id, selectedValue) {
    const el = $(id);
    if (!el) return;
    const prev = selectedValue || el.value;
    const suites = Network.getSuites().filter((s) => s.kind === 1 || id === 'break-scheme');
    el.innerHTML = suites
      .map((s) => `<option value="${esc(s.id)}">${esc(s.name)} (${esc(s.id)})</option>`)
      .join('');
    if ([...el.options].some((opt) => opt.value === prev)) {
      el.value = prev;
    }
  }

  function tierTagClass(tier) {
    const t = String(tier || '').toLowerCase();
    if (t === 'anchor') return 'tier-tag anchor';
    if (t === 'canary') return 'tier-tag canary';
    if (t === 'quarantined' || t === 'broken') return 'tier-tag quarantined';
    return 'tier-tag';
  }

  function statusDotClass(status) {
    const s = String(status || '').toLowerCase();
    if (s === 'quarantined' || s === 'broken' || s === 'halted' || s === 'failed') return 'status-dot quarantined';
    if (s === 'active' || s === 'finalized' || s === 'confirmed' || s === 'success') return 'status-dot live';
    return 'status-dot';
  }

  function renderLedger() {
    const suites = Network.getSuites();
    const filtered = suites.filter((s) => {
      if (activeTierTab === 'all') return true;
      if (activeTierTab === 'Anchor') return s.tier === 'Anchor';
      if (activeTierTab === 'Active') return s.tier === 'Active' || s.tier === 'Combiner';
      if (activeTierTab === 'Canary') return s.tier === 'Canary' || s.tier === 'Quarantined' || s.status === 'Quarantined' || s.status === 'Broken';
      return true;
    });

    const activeCount = suites.filter((s) => s.status === 'Active').length;
    const totalBounty = Network.mode === 'live' && Network.snapshot
      ? Network.snapshot.totalBountyPool
      : suites.reduce((sum, s) => sum + Number(s.bounty || 0), 0);

    const kpiSuites = $('kpi-suites');
    if (kpiSuites) kpiSuites.textContent = num(activeCount);
    const kpiBounty = $('kpi-bounty');
    if (kpiBounty) kpiBounty.textContent = `${num(totalBounty)} ${ESCROW_UNIT}`;

    if (!filtered.length) {
      $('registry-table').innerHTML = '<div class="empty-cell">No cipher suites match this filter.</div>';
      return;
    }

    $('registry-table').innerHTML = `
      <table>
        <thead>
          <tr>
            <th>ID</th>
            <th>Cipher Suite</th>
            <th>Family</th>
            <th>Tier</th>
            <th class="num-col">Verification Gas</th>
            <th class="num-col">Challenge Escrow</th>
            <th>Status</th>
            <th>Action</th>
          </tr>
        </thead>
        <tbody>
          ${filtered.map((s) => `
            <tr class="clickable-row" data-scheme-row="${esc(s.id)}">
              <td class="mono">${esc(s.id)}</td>
              <td>
                <div class="suite-cell">
                  <span class="suite-name">${esc(s.name)}</span>
                  <span class="suite-sub">${esc(shortHex(s.codeHash))}</span>
                </div>
              </td>
              <td>${esc(s.family || s.kindLabel)}</td>
              <td><span class="${tierTagClass(s.tier)}">${esc(s.tier)}</span></td>
              <td class="num-col">${num(s.gas)}</td>
              <td class="num-col">
                <div class="escrow-cell">
                  <span>${Number(s.bounty || 0) > 0 ? num(s.bounty) : '—'}</span>
                  <span class="suite-sub">${Number(s.bounty || 0) > 0 && s.status === 'Active' ? 'Open challenge · 0-value' : 'No open challenge'}</span>
                </div>
              </td>
              <td>
                <span class="status-cell">
                  <span class="${statusDotClass(s.status)}"></span>
                  <span>${esc(s.status)}</span>
                </span>
              </td>
              <td>
                <button type="button" class="link-btn" data-scheme="${esc(s.id)}">Inspect</button>
              </td>
            </tr>
          `).join('')}
        </tbody>
      </table>
    `;
  }

  function renderActivityFeed() {
    const container = $('live-activity-table');
    if (!container) return;
    const items = Network.getActivity();
    if (!items || !items.length) {
      container.innerHTML = '<div class="empty-cell">Waiting for live on-chain checkpoints, cross-cipher transfers, or PQ-ICM messages…</div>';
      return;
    }

    container.innerHTML = `
      <table>
        <thead>
          <tr>
            <th>Event</th>
            <th>Details</th>
            <th>Cipher / Subnet</th>
            <th class="num-col">Block</th>
            <th>Transaction</th>
          </tr>
        </thead>
        <tbody>
          ${items.slice(0, 12).map((item) => {
            const href = txExplorerHref(item.hash);
            const txCell = href
              ? `<a class="link-btn" href="${esc(href)}" target="_blank" rel="noopener">${esc(shortHex(item.hash))} ↗</a>`
              : (item.hash ? `<button type="button" class="link-btn" data-tx="${esc(item.hash)}">${esc(shortHex(item.hash))}</button>` : '—');
            return `
              <tr>
                <td><span class="tier-tag">${esc(item.label || opLabel(item.kind))}</span></td>
                <td class="activity-summary">${esc(item.summary || `${opLabel(item.kind)} ${item.value && item.value !== '0' ? `· ${item.value} ${GAS_UNIT}` : ''}`)}</td>
                <td class="mono">${esc(item.cipherName || item.subnetId || item.scheme || 'Hub')}</td>
                <td class="num-col">${item.blockNumber ? `#${num(item.blockNumber)}` : '—'}</td>
                <td>${txCell}</td>
              </tr>
            `;
          }).join('')}
        </tbody>
      </table>
    `;
  }

  function renderTransactionsTable(containerId, txs, emptyMsg) {
    const container = $(containerId);
    if (!container) return;
    if (!txs || !txs.length) {
      container.innerHTML = `<div class="empty-cell">${esc(emptyMsg)}</div>`;
      return;
    }
    container.innerHTML = `
      <table>
        <thead>
          <tr>
            <th>Transaction</th>
            <th>Operation</th>
            <th>Cipher</th>
            <th class="num-col">Block</th>
            <th>Status</th>
          </tr>
        </thead>
        <tbody>
          ${txs.slice(0, 25).map((t) => {
            const href = txExplorerHref(t.hash);
            return `
              <tr class="clickable-row" data-tx-row="${esc(t.hash)}">
                <td>
                  <button type="button" class="link-btn" data-tx="${esc(t.hash)}">${esc(shortHex(t.hash))}</button>
                  ${href ? `<a class="inline-ext" href="${esc(href)}" target="_blank" rel="noopener" title="Open in Blockscout">↗</a>` : ''}
                </td>
                <td class="mono">${esc(opLabel(t.kind))}</td>
                <td><span class="tier-tag">${esc(t.cipherName || t.scheme)}</span></td>
                <td class="num-col">${num(t.blockNumber)}</td>
                <td>
                  <span class="status-cell">
                    <span class="${statusDotClass(t.status)}"></span>
                    <span>${esc(t.status)}</span>
                  </span>
                </td>
              </tr>
            `;
          }).join('')}
        </tbody>
      </table>
    `;
  }

  function renderBlocksList(blocks) {
    const el = $('block-list');
    if (!el) return;
    if (!blocks || !blocks.length) {
      el.innerHTML = '<div class="empty-cell">No blocks indexed yet.</div>';
      return;
    }
    el.innerHTML = blocks.map((b) => `
      <button type="button" class="block-row" data-block="${b.number}">
        <div>
          <div class="block-height">#${num(b.number)}</div>
          <div class="block-meta">${esc(shortHex(b.hash))}</div>
        </div>
        <div class="block-right">
          <div>Epoch ${num(b.xmssEpoch)} · Leaf ${num(b.xmssLeaf)}</div>
          <div>${b.transactions.length} tx · ${esc(b.consensus)}</div>
        </div>
      </button>
    `).join('');
  }

  async function renderWallet() {
    const acct = Wallet.account;
    const preferredCipher = selectedWalletCipher || $('wallet-cipher')?.value || acct?.scheme;
    setSelectOptions('wallet-cipher', preferredCipher);
    setSelectOptions('break-scheme');

    const useWalletBtn = $('faucet-use-wallet');
    if (useWalletBtn) {
      useWalletBtn.hidden = !acct;
    }

    const isLive = Network.mode === 'live';
    const modeTag = $('wallet-mode-banner');
    if (modeTag) {
      modeTag.textContent = isLive
        ? (Network.relayerEnabled ? 'LIVE TESTNET · SPONSORED RELAYER' : 'LIVE TESTNET · FAUCET ENABLED')
        : 'OFFLINE SANDBOX · LOCAL DETERMINISTIC';
      modeTag.className = isLive ? 'mode-tag is-live' : 'mode-tag';
    }
    const histMode = $('wallet-history-mode');
    if (histMode) histMode.textContent = isLive ? 'LIVE TESTNET' : 'OFFLINE SANDBOX';

    $('account-address').textContent = acct ? acct.address : 'Not created';
    $('copy-address').disabled = !acct;
    $('create-account').hidden = Boolean(acct);
    $('reset-account').hidden = !acct;
    $('faucet').disabled = !acct;
    $('rotate-key').disabled = !acct;
    $('switch-cipher').disabled = !acct;
    $('mint-token').disabled = !acct || isLive;

    if (!acct) {
      $('wallet-balance').textContent = '0.0000';
      $('wallet-nonce').textContent = '0';
      $('wallet-ots').textContent = 'No account';
      $('token-balance').textContent = 'slot: 0.0000';
      renderTransactionsTable('wallet-history', [], 'Create a smart account to record verifiable cipher transactions.');
      return;
    }

    $('wallet-ots').textContent = Wallet.getOtsStatus();

    if (isLive) {
      try {
        const balHex = await Network.rpc('eth_getBalance', [acct.address, 'latest']);
        $('wallet-balance').textContent = formatTestGas(BigInt(balHex || '0x0'), 4);
      } catch {
        $('wallet-balance').textContent = '0.0000';
      }
      try {
        const nonceHex = await Network.rpc('eth_call', [{ to: acct.address, data: globalThis.BPQAbi.Account.encodeNonce() }, 'latest']);
        $('wallet-nonce').textContent = String(globalThis.BPQAbi.Account.decodeNonce(nonceHex));
      } catch {
        $('wallet-nonce').textContent = '0';
      }
      const acctTxs = lastTxs.filter((t) => String(t.from || '').toLowerCase() === acct.address.toLowerCase());
      renderTransactionsTable('wallet-history', acctTxs, 'Submit an authenticated call via Signer Lab to trace live transactions.');
    } else {
      $('wallet-balance').textContent = Sandbox.format(Sandbox.balance(acct.address));
      $('wallet-nonce').textContent = String(Sandbox.nonce(acct.address));
      $('token-balance').textContent = `slot: ${Sandbox.format(Sandbox.tokenBalance(acct.address))}`;
      const acctTxs = Sandbox.state.txs.filter((t) => t.from.toLowerCase() === acct.address.toLowerCase());
      renderTransactionsTable('wallet-history', acctTxs, 'No local calls yet. Request 50 test-IOTX, then verify an authenticated call.');
    }
  }

  function renderNetworkChrome() {
    const isLive = Network.mode === 'live';
    $('network-dot').className = isLive ? 'status-dot live' : 'status-dot';
    $('network-label').textContent = isLive ? 'LIVE TESTNET' : 'OFFLINE SANDBOX';
    $('network-label').className = isLive ? 'ticker-mode is-live' : 'ticker-mode';
    $('connection-status').textContent = Network.reason;

    const subMeta = $('subnets-live-meta');
    if (subMeta) {
      subMeta.textContent = isLive
        ? 'LIVE /api/network · POLLING EVERY 10S'
        : 'OFFLINE SANDBOX · REFERENCE BENCHMARKS';
    }

    const exBadge = $('explorer-source');
    if (exBadge) {
      exBadge.textContent = isLive ? 'LIVE TESTNET · CHAIN 4691' : 'OFFLINE SANDBOX · 2.5s BLOCKS';
      exBadge.className = isLive ? 'mode-tag is-live' : 'mode-tag';
    }

    updateDynamicLinksAndDocs();

    const meta = Network.meta;
    const pre = Network.precompiles;
    $('network-meta-summary').innerHTML = `
      <div class="kv-item"><span class="kv-label">Mode</span><span class="mono-meta">${isLive ? 'LIVE TESTNET' : 'OFFLINE SANDBOX'}</span></div>
      <div class="kv-item"><span class="kv-label">Hub JSON-RPC</span><span class="mono-meta">${esc(Network.endpoints.rpc)}</span></div>
      <div class="kv-item"><span class="kv-label">Network API</span><span class="mono-meta">${esc(Network.endpoints.network)}</span></div>
      <div class="kv-item"><span class="kv-label">Block Explorer</span><span class="mono-meta">${esc(Network.explorerBaseUrl)}</span></div>
      <div class="kv-item"><span class="kv-label">CipherRegistry</span><span class="mono-meta">${esc(shortHex(pre.cipherRegistry))}</span></div>
      <div class="kv-item"><span class="kv-label">BountyVault</span><span class="mono-meta">${esc(shortHex(pre.bountyVault))}</span></div>
      <div class="kv-item"><span class="kv-label">RV64IM Sandbox</span><span class="mono-meta">${esc(shortHex(pre.sandbox))}</span></div>
      <div class="kv-item"><span class="kv-label">Sponsored Relayer</span><span class="mono-meta">${isLive ? (meta?.relayerEnabled ? 'Enabled' : 'Faucet Active') : 'Simulated Locally'}</span></div>
    `;
  }

  function renderSubnets() {
    const el = $('subnets-cards');
    const all = Network.getSubnets();
    const activeCount = all.filter((s) => s.status === 'Active').length;
    const quarantinedCount = all.filter((s) => s.status === 'Quarantined').length;

    const kpiSub = $('kpi-subnets');
    if (kpiSub) {
      kpiSub.textContent = quarantinedCount > 0
        ? `${activeCount} active · ${quarantinedCount} halted`
        : `${activeCount} active`;
    }

    const s9001 = all.find((s) => s.id.toLowerCase() === '0x9001');
    const s9002 = all.find((s) => s.id.toLowerCase() === '0x9002');
    const kpi9001 = $('kpi-subnet-9001');
    if (kpi9001) {
      kpi9001.textContent = s9001 ? `#${num(s9001.liveHeight || s9001.finalizedHeight)}` : '—';
    }
    const kpi9002 = $('kpi-subnet-9002');
    if (kpi9002) {
      kpi9002.textContent = s9002 ? `#${num(s9002.liveHeight || s9002.finalizedHeight)}` : '—';
    }

    if (!el) return;
    const filtered = all.filter((s) => activeSubnetTab === 'all' || s.status === activeSubnetTab);
    if (!filtered.length) {
      el.innerHTML = '<div class="empty-cell">No consensus subnets match this filter.</div>';
      return;
    }

    el.innerHTML = filtered.map((s) => {
      const isHalted = s.status === 'Quarantined';
      const txUrl = txExplorerHref(s.txHash);
      return `
        <article class="subnet-card ${isHalted ? 'is-halted' : ''}" data-subnet-row="${esc(s.id)}" tabindex="0" role="button">
          <div class="subnet-card-head">
            <div>
              <div class="subnet-card-meta">
                <span class="mono">${esc(s.id)}</span>
                <span>·</span>
                <span>${esc(s.track)}</span>
              </div>
              <h3>${esc(s.name)}</h3>
            </div>
            <span class="status-pill ${isHalted ? 'is-halted' : 'is-active'}">
              <span class="${statusDotClass(s.status)}"></span>
              <span>${esc(isHalted ? 'Halted' : 'Active')}</span>
            </span>
          </div>
          <p class="subnet-card-desc">${esc(s.description)}</p>
          <div class="subnet-card-stats">
            <div>
              <span class="stat-k">Consensus Scheme</span>
              <span class="stat-v">${esc(s.algFamily)}</span>
            </div>
            <div>
              <span class="stat-k">Finalized / Ckpts</span>
              <span class="stat-v mono">#${num(s.finalizedHeight)} · ${num(s.checkpoints)}</span>
            </div>
            <div>
              <span class="stat-k">Proof / Gas</span>
              <span class="stat-v mono">${num(s.qcBytes)} B · ${num(s.verifyGas)}</span>
            </div>
            <div>
              <span class="stat-k">Escrow Balance</span>
              <span class="stat-v mono">${esc(s.escrowBalance || '—')}</span>
            </div>
          </div>
          ${txUrl ? `
            <div class="subnet-card-foot">
              <span class="mono-meta">Latest Checkpoint Tx</span>
              <a class="link-btn subnet-tx-link" href="${esc(txUrl)}" target="_blank" rel="noopener">${esc(shortHex(s.txHash))} ↗</a>
            </div>
          ` : ''}
        </article>
      `;
    }).join('');
  }

  async function refresh() {
    if (refreshInFlight) {
      refreshQueued = true;
      return refreshInFlight;
    }
    refreshInFlight = (async () => {
      try {
        do {
          refreshQueued = false;
          let height;
          if (Network.mode === 'live') {
            const snap = await Network.syncLiveData();
            if (snap) {
              height = snap.height;
              lastBlocks = snap.blocks;
              lastTxs = snap.txs;
            }
          }

          if (Network.mode === 'sandbox') {
            height = Sandbox.height();
            lastBlocks = Sandbox.recentBlocks(6);
            lastTxs = Sandbox.state.txs;
          }

          if (Number.isSafeInteger(height)) {
            $('kpi-height').textContent = `#${num(height)}`;
            $('ticker-height').textContent = num(height);
          }

          renderNetworkChrome();
          renderSubnets();
          renderActivityFeed();
          renderLedger();
          renderBlocksList(lastBlocks);
          renderTransactionsTable(
            'recent-transactions',
            lastTxs,
            Network.mode === 'live' ? 'No transactions in recent live blocks.' : 'No sandbox transactions yet.',
          );
          await renderWallet();
        } while (refreshQueued);
      } catch (err) {
        toast(err?.message || 'Refresh failed.');
      } finally {
        refreshInFlight = null;
      }
    })();
    return refreshInFlight;
  }

  function showDrawer(kicker, title, rows, extraHtml = '') {
    $('detail-kicker').textContent = kicker;
    $('detail-title').textContent = title;
    $('detail-content').innerHTML = `
      <dl class="drawer-dl">
        ${rows.map(([k, v]) => `
          <div class="drawer-row">
            <dt>${esc(k)}</dt>
            <dd>${esc(typeof v === 'object' ? JSON.stringify(v) : String(v ?? '—'))}</dd>
          </div>
        `).join('')}
      </dl>
      ${extraHtml}
    `;
    openDialog('detail-drawer');
  }

  function showSubnetDrawer(id) {
    const s = Network.getSubnets().find((x) => x.id.toLowerCase() === String(id || '').toLowerCase());
    if (!s) throw new Error('Consensus subnet not found.');
    const txUrl = txExplorerHref(s.txHash);
    const rpcDisplay = s.rpcPath
      ? (/^https?:\/\//i.test(s.rpcPath) ? s.rpcPath : `${Network.endpoints.api}${s.rpcPath}`)
      : '—';
    const rows = [
      ['Subnet ID', `${s.id} (${s.subnetId})`],
      ['Name', s.name],
      ['Algorithm Family', s.algFamily],
      ['Status', s.status],
      ['Participation Track', s.track],
      ['Live / Finalized Height', `#${num(s.liveHeight || s.finalizedHeight)} / #${num(s.finalizedHeight)} (${num(s.checkpoints)} checkpoints)`],
      ['RV64IM VerifyQC Binary', s.verifyQCBinBytes ? `${num(s.verifyQCBinBytes)} bytes` : '—'],
      ['Measured QC Size', `${num(s.qcBytes)} bytes`],
      ['Measured Verify Gas', `${num(s.verifyGas)} gas`],
      ['Committee Quorum', s.quorum],
      ['Escrow Balance', s.escrowBalance || '—'],
      ['Escrow Firewall', s.escrowStatus],
      ['Subnet RPC', rpcDisplay],
      ...(s.txHash ? [['Latest Tx Hash', s.txHash]] : []),
      ['Overview', s.description],
    ];
    const extraHtml = txUrl
      ? `<div class="btn-row"><a class="btn-primary" href="${esc(txUrl)}" target="_blank" rel="noopener">Open Latest Tx in Blockscout ↗</a></div>`
      : '';
    showDrawer('CONSENSUS SUBNET INSPECTOR', s.name, rows, extraHtml);
  }

  function showSchemeDrawer(id) {
    const s = Network.getSuiteById(id);
    if (!s) throw new Error('Cipher suite not found.');
    const pre = Network.precompiles;
    const txUrl = txExplorerHref(s.txHash);
    const rows = [
      ['Scheme ID', `${s.id} (${s.schemeId})`],
      ['Family', s.family || s.kindLabel],
      ['Tier', s.tier],
      ['Status', s.status],
      ['Verification Gas Limit', `${num(s.gas)} gas`],
      ['Challenge Escrow', s.vaultId ? `Vault #${s.vaultId} · ${num(s.bounty)} ${ESCROW_UNIT} (zero value)` : `${num(s.bounty)} ${ESCROW_UNIT} (zero value)`],
      ...(s.shieldPool || s.swordPool ? [['Shield / Sword Escrow', `${num(s.shieldPool || 0)} / ${num(s.swordPool || 0)} ${ESCROW_UNIT}`]] : []),
      ['CodeHash', s.codeHash],
      ['Key / Sig Bounds', `pk ${s.pubKeyMinBytes}..${s.pubKeyMaxBytes}B · sig <= ${s.sigMaxBytes}B`],
      ['CipherRegistry', pre.cipherRegistry],
      ['BountyVault', pre.bountyVault],
      ['Survived Blocks', num(s.survivedBlocks || 0)],
      ['Metadata URI', s.metadataURI || '—'],
      ['Settlement Note', BPQ.escrowFootnote],
    ];

    const actionsHtml = `
      <div class="btn-row">
        <button type="button" class="btn-primary" data-test-drive="${esc(s.id)}">Test-Drive in Signer Lab</button>
        <button type="button" class="btn-secondary" data-hunt="${esc(s.id)}">Challenge via Commit-Reveal</button>
        ${txUrl ? `<a class="btn-ghost-sm" href="${esc(txUrl)}" target="_blank" rel="noopener">Blockscout Tx ↗</a>` : ''}
      </div>
    `;
    showDrawer('CIPHER & CHALLENGE INSPECTOR', s.name, rows, actionsHtml);
  }

  async function showBlockDrawer(n) {
    let blk;
    if (Network.mode === 'live' && Network.rpcOnline) {
      const b = await Network.rpc('eth_getBlockByNumber', ['0x' + Number(n).toString(16), true]);
      if (!b) throw new Error('Block not found.');
      const bNum = Number(BigInt(b.number || '0x0'));
      blk = {
        number: bNum,
        hash: b.hash,
        parentHash: b.parentHash,
        xmssEpoch: Math.floor(bNum / 256),
        xmssLeaf: bNum,
        consensus: 'Pure-Hash XMSS',
        txCount: Array.isArray(b.transactions) ? b.transactions.length : 0,
        source: 'LIVE TESTNET',
      };
    } else {
      const b = Sandbox.block(Number(n));
      blk = {
        number: b.number,
        hash: b.hash,
        parentHash: b.parentHash,
        xmssEpoch: b.xmssEpoch,
        xmssLeaf: b.xmssLeaf,
        consensus: b.consensus,
        txCount: b.transactions.length,
        source: b.source,
      };
    }

    const blkUrl = blockExplorerHref(blk.number);
    const extraHtml = blkUrl
      ? `<div class="btn-row"><a class="btn-primary" href="${esc(blkUrl)}" target="_blank" rel="noopener">Open Block in Blockscout ↗</a></div>`
      : '';

    showDrawer('BLOCK INSPECTOR', `Block #${num(blk.number)}`, [
      ['Source', blk.source],
      ['Block Hash', blk.hash],
      ['Parent Hash', blk.parentHash],
      ['Consensus', blk.consensus],
      ['XMSS Epoch / Leaf', `Epoch ${num(blk.xmssEpoch)} · Leaf ${num(blk.xmssLeaf)}`],
      ['Transactions', String(blk.txCount)],
    ], extraHtml);
  }

  async function showTxDrawer(hash) {
    let tx = lastTxs.find((t) => String(t.hash || '').toLowerCase() === String(hash).toLowerCase())
      || Network.getActivity().find((t) => String(t.hash || '').toLowerCase() === String(hash).toLowerCase());
    if (!tx && Network.mode === 'live' && Network.rpcOnline) {
      const raw = await Network.rpc('eth_getTransactionByHash', [hash]);
      if (!raw) throw new Error('Transaction not found.');
      tx = {
        hash: raw.hash,
        from: raw.from,
        to: raw.to || ADDR.REGISTRY,
        kind: raw.input && raw.input !== '0x' ? 'contractCall' : 'transfer',
        cipherName: 'Live RPC Tx',
        scheme: 'EVM',
        blockNumber: Number(BigInt(raw.blockNumber || '0x0')),
        gasUsed: Number(BigInt(raw.gas || '0x0')),
        value: formatTestGas(BigInt(raw.value || '0x0'), 4),
        status: 'Finalized',
        source: 'LIVE TESTNET',
      };
    }
    if (!tx) throw new Error('Transaction not found.');

    const txUrl = txExplorerHref(tx.hash);
    const extraHtml = txUrl
      ? `<div class="btn-row"><a class="btn-primary" href="${esc(txUrl)}" target="_blank" rel="noopener">Open in Blockscout ↗</a></div>`
      : '';

    showDrawer('TRANSACTION INSPECTOR', shortHex(tx.hash), [
      ['Source', tx.source || (Network.mode === 'live' ? 'LIVE TESTNET' : 'OFFLINE SANDBOX')],
      ['Tx Hash', tx.hash],
      ['Operation', opLabel(tx.kind)],
      ['Cipher Suite', `${tx.cipherName || tx.scheme} (${tx.scheme})`],
      ['From', tx.from || '—'],
      ['To', tx.to || '—'],
      ['Call Value', `${tx.value || '0'} ${GAS_UNIT} (zero value)`],
      ['Block', `#${num(tx.blockNumber)}`],
      ['Gas Used', num(tx.gasUsed || 0)],
      ['Status', tx.status || 'Finalized'],
    ], extraHtml);
  }

  function renderTrace(steps) {
    $('execution-trace').innerHTML = steps.map(([title, detail]) => `
      <li class="trace-step">
        <div class="trace-title">${esc(title)}</div>
        <div class="trace-detail">${esc(detail)}</div>
      </li>
    `).join('');
  }

  async function runWalletAction(kind, data, btn) {
    await guard(async () => {
      if (kind === 'faucet' && Network.mode === 'live' && Wallet.account) {
        const res = await Network.requestFaucet(Wallet.account.address, 'hub');
        await refresh();
        toast(res.message || 'Sent 50 test-IOTX to your smart account.');
        return;
      }
      const result = kind === 'deploy'
        ? await Wallet.create($('wallet-cipher').value)
        : await Wallet.execute(kind, data);
      renderTrace(result.trace);
      await refresh();
      toast(Network.mode === 'live' ? 'Transaction confirmed on Live Testnet.' : 'Operation finalized in Offline Sandbox.');
    }, btn);
  }

  function parseProofInput(str) {
    const clean = String(str || '').trim();
    if (!clean) throw new Error('Enter break proof bytes or witness text.');
    if (/^0x[0-9a-fA-F]+$/.test(clean) && clean.length % 2 === 0) {
      return hexToBytes(clean);
    }
    return new TextEncoder().encode(clean);
  }

  function normalizeSaltHex(str) {
    const clean = String(str || '').trim();
    if (/^0x[0-9a-fA-F]{64}$/.test(clean)) {
      return clean.toLowerCase();
    }
    if (clean.length < 8) {
      throw new Error('Secret salt must be at least 8 characters or a 32-byte 0x hex string.');
    }
    return bytesToHex(sha256(clean), true);
  }

  async function readBinaryOrSample(fileInput, name) {
    const file = fileInput?.files?.[0];
    if (file) {
      if (!file.name.toLowerCase().endsWith('.bin') || file.size === 0 || file.size > 131072) {
        throw new Error('Select a non-empty .bin file <= 128 KiB.');
      }
      const bytes = new Uint8Array(await file.arrayBuffer());
      if (bytes.length % 4 !== 0) {
        throw new Error('RV64IM binary must be 4-byte aligned.');
      }
      return bytes;
    }
    const base = new TextEncoder().encode(`RV64IM:${name || 'cipher'}`);
    const padLen = Math.max(32, Math.ceil(base.length / 4) * 4);
    const out = new Uint8Array(padLen);
    out.set(base);
    return out;
  }

  function wireEvents() {
    globalThis.addEventListener('hashchange', route);
    globalThis.addEventListener('networkchange', () => {
      renderNetworkChrome();
      refresh();
    });

    document.addEventListener('click', (e) => {
      if (e.target.closest('a.subnet-tx-link') || e.target.closest('a.inline-ext')) {
        return;
      }

      const closeBtn = e.target.closest('[data-close]');
      if (closeBtn) {
        closeBtn.closest('dialog')?.close();
        return;
      }

      const tabBtn = e.target.closest('[data-tier-tab]');
      if (tabBtn) {
        activeTierTab = tabBtn.dataset.tierTab;
        document.querySelectorAll('[data-tier-tab]').forEach((b) => {
          const active = b === tabBtn;
          b.classList.toggle('active', active);
          b.setAttribute('aria-selected', active ? 'true' : 'false');
        });
        renderLedger();
        return;
      }

      const subnetTab = e.target.closest('[data-subnet-tab]');
      if (subnetTab) {
        activeSubnetTab = subnetTab.dataset.subnetTab;
        document.querySelectorAll('[data-subnet-tab]').forEach((b) => {
          const active = b === subnetTab;
          b.classList.toggle('active', active);
          b.setAttribute('aria-selected', active ? 'true' : 'false');
        });
        renderSubnets();
        return;
      }

      const testDriveBtn = e.target.closest('[data-test-drive]');
      if (testDriveBtn) {
        const sid = testDriveBtn.dataset.testDrive;
        selectedWalletCipher = sid;
        $('detail-drawer').close();
        setSelectOptions('wallet-cipher', sid);
        if (globalThis.location) globalThis.location.hash = '#wallet';
        route();
        toast(`Selected ${sid} in Signer Lab.`);
        return;
      }

      const huntBtn = e.target.closest('[data-hunt]');
      if (huntBtn) {
        const sid = huntBtn.dataset.hunt;
        $('detail-drawer').close();
        setSelectOptions('break-scheme', sid);
        openDialog('break-modal');
        return;
      }

      const copyBtn = e.target.closest('[data-copy]');
      if (copyBtn) {
        guard(async () => {
          const txt = $(copyBtn.dataset.copy)?.textContent || '';
          if (globalThis.navigator?.clipboard?.writeText) {
            await globalThis.navigator.clipboard.writeText(txt);
          }
          toast('Copied to clipboard.');
        });
        return;
      }

      const subnetRow = e.target.closest('[data-subnet-row]');
      if (subnetRow) {
        guard(() => showSubnetDrawer(subnetRow.dataset.subnetRow));
        return;
      }

      const schemeBtn = e.target.closest('[data-scheme]') || e.target.closest('[data-scheme-row]');
      if (schemeBtn) {
        const id = schemeBtn.dataset.scheme || schemeBtn.dataset.schemeRow;
        guard(() => showSchemeDrawer(id));
        return;
      }

      const blockBtn = e.target.closest('[data-block]');
      if (blockBtn) {
        guard(() => showBlockDrawer(Number(blockBtn.dataset.block)));
        return;
      }

      const txBtn = e.target.closest('[data-tx]') || e.target.closest('[data-tx-row]');
      if (txBtn) {
        const hash = txBtn.dataset.tx || txBtn.dataset.txRow;
        guard(() => showTxDrawer(hash));
      }
    });

    // Home Test Gas Faucet
    const faucetUseBtn = $('faucet-use-wallet');
    if (faucetUseBtn) {
      faucetUseBtn.onclick = () => {
        if (Wallet.account?.address) {
          $('faucet-address').value = Wallet.account.address;
        }
      };
    }

    const homeFaucetForm = $('home-faucet-form');
    if (homeFaucetForm) {
      homeFaucetForm.onsubmit = (e) => {
        e.preventDefault();
        guard(async () => {
          const addr = $('faucet-address').value.trim();
          const target = $('faucet-network').value;
          const resultBox = $('faucet-result');
          resultBox.hidden = false;
          resultBox.className = 'faucet-result';
          resultBox.textContent = 'Submitting faucet transaction…';

          try {
            const res = await Network.requestFaucet(addr, target);
            const txUrl = txExplorerHref(res.txHash);
            const targetLabel = target === 'hub' ? 'BunkerNet Hub (4691)' : `Subnet ${target}`;
            resultBox.className = 'faucet-result is-success';
            resultBox.innerHTML = `
              <div>
                <strong>${esc(res.amount)} sent on ${esc(targetLabel)}</strong>
                <span class="mono-meta"> · ${esc(shortHex(res.address))}</span>
                ${res.mode === 'sandbox' ? '<span class="mono-meta"> · Offline Sandbox</span>' : ''}
              </div>
              ${txUrl
                ? `<a class="link-btn" href="${esc(txUrl)}" target="_blank" rel="noopener">View Tx ${esc(shortHex(res.txHash))} in Blockscout ↗</a>`
                : (res.txHash ? `<span class="mono-meta">Tx: ${esc(shortHex(res.txHash))}</span>` : '')}
            `;
            toast(`Sent ${res.amount} on ${targetLabel}.`);
            await refresh();
          } catch (err) {
            resultBox.className = 'faucet-result is-error';
            resultBox.textContent = err?.message || 'Faucet request failed.';
            throw err;
          }
        }, $('home-faucet-submit'));
      };
    }

    $('network-button').onclick = () => openDialog('network-modal');
    $('use-sandbox').onclick = () => {
      Network.sandbox();
      $('network-modal').close();
      toast('Switched to Offline Sandbox.');
    };

    const connectTo = async (url, btn) => guard(async () => {
      toast('Connecting to endpoint...');
      const ok = await Network.connect(url);
      $('network-modal').close();
      await refresh();
      toast(ok ? 'Connected to BunkerNet Live Testnet.' : Network.reason);
    }, btn);

    $('use-live').onclick = (e) => connectTo(BPQ.endpoints.rpc, e.currentTarget);
    $('rpc-form').onsubmit = (e) => {
      e.preventDefault();
      connectTo($('custom-rpc').value, e.submitter);
    };

    $('open-register').onclick = () => {
      $('sandbox-probe-result').hidden = true;
      openDialog('register-modal');
    };
    $('open-break').onclick = () => openDialog('break-modal');

    $('probe-sandbox-btn').onclick = (e) => guard(async () => {
      const code = await readBinaryOrSample($('cipher-file'), $('cipher-name').value.trim());
      const kind = Number($('cipher-kind').value);
      const maxGas = BigInt($('cipher-max-gas').value || 5000000);
      const pkLen = Math.max(0, Number($('cipher-pk-bytes').value || 32));
      const sigLen = Math.max(0, Number($('cipher-sig-bytes').value || 64));
      const res = await Network.probeSandbox({
        codeBytes: code,
        kind,
        pkBytes: new Uint8Array(pkLen).fill(0xaa),
        inputBytes: new TextEncoder().encode('bunkerpq-sandbox-probe'),
        sigBytes: new Uint8Array(Math.min(sigLen, 256)).fill(0x55),
        maxGas,
      });
      const box = $('sandbox-probe-result');
      box.hidden = false;
      box.textContent = `[${res.mode}] ${res.precompile} · valid=${res.valid} · gas=${num(res.gasUsed)} · ${res.negativeCheck} · codeHash=${shortHex(res.codeHash)}`;
    }, e.currentTarget);

    $('register-form').onsubmit = (e) => {
      e.preventDefault();
      guard(async () => {
        const name = $('cipher-name').value.trim();
        const kind = Number($('cipher-kind').value);
        const pkBytes = Number($('cipher-pk-bytes').value || 32);
        const sigBytes = Number($('cipher-sig-bytes').value || 2144);
        const maxGas = Number($('cipher-max-gas').value || 5000000);
        const bytes = await readBinaryOrSample($('cipher-file'), name);
        const codeHash = bytesToHex(keccak256(bytes), true);

        if (Network.mode === 'live') {
          throw new Error('Live 0x670001 registration requires a wallet signer (MetaMask). Switch to Offline Sandbox to test instant registration.');
        }
        const entry = Sandbox.register({
          name,
          kind,
          codeHash,
          pkMin: pkBytes,
          pkMax: pkBytes,
          sigMax: sigBytes,
          maxGas,
          metadataURI: `name=${name}`,
        });
        $('register-modal').close();
        await refresh();
        toast(`Registered ${entry.name} (${entry.id}). Available in Signer Lab.`);
      }, e.submitter);
    };

    $('gen-break-salt').onclick = () => {
      const buf = new Uint8Array(32);
      if (globalThis.crypto?.getRandomValues) {
        globalThis.crypto.getRandomValues(buf);
      } else {
        for (let i = 0; i < 32; i++) buf[i] = Math.floor(Math.random() * 256);
      }
      $('break-salt').value = bytesToHex(buf, true);
    };

    $('break-form').onsubmit = (e) => {
      e.preventDefault();
      guard(async () => {
        if (Network.mode === 'live') {
          throw new Error('Live 0x670002 commitBreak requires a wallet transaction. Switch to Offline Sandbox to test commit-reveal locally.');
        }
        const proofBytes = parseProofInput($('break-proof').value);
        const saltHex = normalizeSaltHex($('break-salt').value);
        const caller = Wallet.account?.address || '0x0000000000000000000000000000000000001001';
        activeCommit = Sandbox.commit($('break-scheme').value, proofBytes, saltHex, caller);
        $('commit-status').textContent = `Committed ${shortHex(activeCommit.id)} at block #${num(activeCommit.height)}. Wait one block, then reveal.`;
        $('reveal-button').disabled = false;
        await refresh();
        toast('Proof commitment recorded.');
      }, e.submitter);
    };

    $('reveal-button').onclick = (e) => guard(async () => {
      if (!activeCommit) throw new Error('Commit a proof first.');
      const proofBytes = parseProofInput($('break-proof').value);
      const saltHex = normalizeSaltHex($('break-salt').value);
      const revealed = Sandbox.reveal(activeCommit.id, proofBytes, saltHex);
      $('commit-status').textContent = `Revealed ${shortHex(revealed.id)}. Vault state updated in sandbox.`;
      activeCommit = null;
      $('reveal-button').disabled = true;
      await refresh();
      toast('Break proof revealed.');
    }, e.currentTarget);

    $('wallet-cipher').onchange = (e) => {
      selectedWalletCipher = e.target.value;
    };
    $('create-account').onclick = (e) => runWalletAction('deploy', {}, e.currentTarget);
    $('faucet').onclick = (e) => runWalletAction('faucet', {}, e.currentTarget);
    $('mint-token').onclick = (e) => runWalletAction('mint', {}, e.currentTarget);
    $('switch-cipher').onclick = (e) => {
      selectedWalletCipher = $('wallet-cipher').value;
      runWalletAction('switch', { scheme: $('wallet-cipher').value }, e.currentTarget);
    };
    $('rotate-key').onclick = (e) => guard(async () => {
      await Wallet.rotateKeypair($('wallet-cipher').value);
      await renderWallet();
      toast('Generated fresh one-time WOTS keypair.');
    }, e.currentTarget);
    $('reset-account').onclick = () => {
      selectedWalletCipher = '';
      Wallet.reset();
      renderWallet();
      toast('Cleared local smart account.');
    };
    $('copy-address').onclick = () => guard(async () => {
      if (!Wallet.account) throw new Error('Create an account first.');
      if (globalThis.navigator?.clipboard?.writeText) {
        await globalThis.navigator.clipboard.writeText(Wallet.account.address);
      }
      toast('Address copied.');
    });

    $('transfer-form').onsubmit = (e) => {
      e.preventDefault();
      runWalletAction('transfer', {
        to: $('transfer-to').value.trim(),
        amount: $('transfer-amount').value.trim(),
      }, e.submitter);
    };

    $('token-form').onsubmit = (e) => {
      e.preventDefault();
      runWalletAction('token-transfer', {
        to: $('token-to').value.trim(),
        amount: $('token-amount').value.trim(),
      }, e.submitter);
    };

    $('search-form').onsubmit = (e) => {
      e.preventDefault();
      guard(async () => {
        const q = $('search-input').value.trim();
        if (/^\d+$/.test(q)) return showBlockDrawer(Number(q));
        if (/^0x[\da-f]{4}$/i.test(q)) return showSchemeDrawer(q);
        if (/^0x[\da-f]{64}$/i.test(q)) return showTxDrawer(q);
        if (/^0x[\da-f]{40}$/i.test(q)) {
          const balHex = await Network.rpc('eth_getBalance', [q, 'latest']);
          const addrUrl = BPQ.explorerAddressUrl(q, Network.meta?.explorerUrl);
          const extra = addrUrl
            ? `<div class="btn-row"><a class="btn-primary" href="${esc(addrUrl)}" target="_blank" rel="noopener">Open Address in Blockscout ↗</a></div>`
            : '';
          return showDrawer('ADDRESS INSPECTOR', shortHex(q), [
            ['Address', q],
            ['Test Gas Balance', `${formatTestGas(BigInt(balHex || '0x0'), 4)} ${GAS_UNIT} (zero value)`],
            ['Mode', Network.mode === 'live' ? 'LIVE TESTNET' : 'OFFLINE SANDBOX'],
          ], extra);
        }
        throw new Error('Enter a block height, 0x tx hash, 0x address, or 4-digit scheme ID.');
      }, e.submitter);
    };
  }

  async function bootstrap() {
    wireEvents();
    updateDynamicLinksAndDocs();
    route();
    await refresh();
    // Auto-connect to live /api/network and /rpc on load; falls back to Offline Sandbox only if unreachable.
    await Network.connect(BPQ.endpoints.rpc);
    await refresh();
    setInterval(() => {
      if (!globalThis.document?.hidden) {
        refresh();
      }
    }, BPQ.pollIntervalMs || 10000);
  }

  bootstrap();
})();
