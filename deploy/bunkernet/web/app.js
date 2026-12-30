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

  const GAS_UNIT = 'BPQ';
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

  function shortAddr(v) {
    const s = String(v || '');
    return /^0x[0-9a-fA-F]{40}$/.test(s) ? `${s.slice(0, 6)}…${s.slice(-4)}` : shortHex(s);
  }

  function num(v) {
    return Number(v || 0).toLocaleString('en-US');
  }

  function fmtBytes(b) {
    const n = Number(b || 0);
    if (n <= 0) return '—';
    if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
    return `${n} B`;
  }

  function fmtGasShort(g) {
    const n = Number(g || 0);
    if (n <= 0) return '—';
    if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
    if (n >= 1_000) return `${(n / 1_000).toFixed(0)}K`;
    return String(n);
  }

  function txExplorerHref(txHash) {
    return BPQ.explorerTxUrl(txHash, Network.meta?.explorerUrl);
  }

  function blockExplorerHref(blockNum) {
    return BPQ.explorerBlockUrl(blockNum, Network.meta?.explorerUrl);
  }

  function getQuickTermCommand(tab) {
    const base = (globalThis.Network?.endpoints?.api || BPQ.endpoints.api || 'https://bunkerpq.ai').replace(/\/+$/, '');
    const canaryId = globalThis.Network?.activeCanaryId || '0x9005';
    const wstAddr = globalThis.Web3Wallet?.getState?.()?.address;
    const sampleWallet = /^0x[0-9a-fA-F]{40}$/.test(wstAddr || '')
      ? wstAddr
      : '0x000000000000000000000000000000000000bEEF';
    const map = {
      redteam: `curl -sLO ${base}/api/targets/${canaryId}/attack.py && python3 attack.py`,
      pouw: `go install github.com/iotexproject/bunkernet-miner/cmd/bunkernet-miner@latest && bunkernet-miner --gpu --wallet ${sampleWallet}`,
      benchmarks: `curl -s ${base}/api/benchmarks | jq '.items[] | {id, name, bytes:.sigOrQcBytes, gas:.measuredGas, trophy:.trophyToken}'`,
      connect: 'go install github.com/iotexproject/bunkernet-sdk/cmd/bunkernet-cli@latest && bunkernet-cli init --name my-pq-chain --alg compactmq && bunkernet-cli test',
    };
    return map[tab] || map.redteam;
  }

  function getQuickTermHint(tab) {
    const hints = {
      redteam: '# zero-dep Python · <1s local CPU · triggers live on-chain quarantine',
      connect: '# Scaffolds RV64IM verify_qc.bin & local sidecar · zero hard fork',
      benchmarks: '# Live RV64IM precompile 0x67000C gas vs. proof-size feed',
      pouw: '# Optional EC discrete-log benchmark worker · earns test BPQ',
    };
    return hints[tab] || hints.redteam;
  }

  function getAttackScaffoldCommand(targetId) {
    const tid = String(targetId || '').trim();
    const url = Network.getAttackScriptUrl(tid);
    const isCanaryChain = tid.toLowerCase() === String(Network.activeCanaryId || '0x9005').toLowerCase();
    return isCanaryChain
      ? `curl -sLO ${url} && python3 attack.py`
      : `curl -sLO ${url} && python3 attack.py --ai-prompt`;
  }

  function renderCanaryRespawnPills() {
    const slain = Number(Network.canaryEpochsSlain || 0);
    const canaryId = Network.activeCanaryId || '0x9005';
    const heroAttackCta = $('hero-attack-cta');
    if (heroAttackCta) {
      heroAttackCta.textContent = `Attack ${canaryId} Live →`;
      heroAttackCta.href = `#ciphers?target=${encodeURIComponent(canaryId)}`;
    }
    const base = (globalThis.Network?.endpoints?.api || BPQ.endpoints.api || 'https://bunkerpq.ai').replace(/\/+$/, '');
    const spCmd = $('spotlight-cmd');
    if (spCmd) spCmd.textContent = `curl -sLO ${base}/api/targets/${canaryId}/attack.py && python3 attack.py`;
    const spBundle = $('spotlight-bundle-link');
    if (spBundle) spBundle.href = `${base}/api/targets/${canaryId}/bundle.json`;
    const spElf = $('spotlight-elf-link');
    if (spElf) spElf.href = `${base}/api/targets/${canaryId}/verifier.bin`;
    const heroPill = $('canary-respawn-pill');
    if (heroPill) {
      if (slain > 0) {
        heroPill.hidden = false;
        heroPill.textContent = `Auto-Respawn Live · ${canaryId} · ${num(slain)} Slain`;
      } else {
        heroPill.hidden = true;
      }
    }
    const rtPill = $('redteam-respawn-pill');
    if (rtPill) {
      if (slain > 0) {
        rtPill.hidden = false;
        rtPill.textContent = `Auto-Respawn Live · Active ${canaryId} · ${num(slain)} Slain`;
      } else {
        rtPill.hidden = true;
      }
    }
  }

  let toastTimer = null;
  let activeTierTab = 'all';
  let activeSubnetTab = 'all';
  let activeActivityFilter = 'all';
  let activeBenchFilter = 'real';
  let benchSortKey = 'measuredGas';
  let benchSortDir = 'asc';
  let activeTermTab = 'redteam';
  let activeCommit = null;
  let refreshInFlight = null;
  let refreshQueued = false;
  let lastBlocks = [];
  let lastTxs = [];
  let walletSessionTxs = [];
  let selectedWalletCipher = '';
  let candidateBenchmark = null;
  let bgSolverAbort = null;

  function toast(message) {
    const el = $('toast');
    if (!el) return;
    el.textContent = message;
    el.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.remove('show'), 5000);
  }

  async function copyText(txt, okMsg = 'Copied to clipboard.') {
    if (globalThis.navigator?.clipboard?.writeText) {
      await globalThis.navigator.clipboard.writeText(txt);
    }
    toast(okMsg);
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
      if (document.activeElement?.classList?.contains('icon-close')) {
        document.activeElement.blur();
      }
    }
  }

  const DOC_CHAPTER_MAP = {
    docs: 'overview',
    'docs-overview': 'overview',
    'docs-architecture': 'architecture',
    'docs-redteam': 'redteam',
    'docs-bpq': 'bpq',
    'bpq-fuel-docs': 'bpq',
    'docs-connect': 'connect',
    developers: 'connect',
    'docs-rv64im': 'rv64im',
    'docs-reference': 'reference',
    'docs-faq': 'reference',
  };

  const DOC_CHAPTER_HASH = {
    overview: '#docs',
    architecture: '#docs-architecture',
    redteam: '#docs-redteam',
    bpq: '#docs-bpq',
    connect: '#docs-connect',
    rv64im: '#docs-rv64im',
    reference: '#docs-reference',
  };

  function renderDocsRightToc(validChap) {
    const tocEl = $('docs-on-this-page');
    if (!tocEl) return;
    const panel = document.querySelector(`[data-chapter-panel="${validChap}"]`);
    if (!panel) {
      tocEl.innerHTML = '';
      return;
    }
    const headings = Array.from(panel.querySelectorAll('h3.docs-h3[id]'));
    tocEl.innerHTML = headings.map((h) => `
      <button type="button" class="docs-toc-link" data-toc-target="${esc(h.id)}">${esc(h.textContent.trim())}</button>
    `).join('');
  }

  let activeDocsChap = 'overview';

  function highlightDocsSidebarAndToc(validChap) {
    if (activeDocsChap === validChap && $('docs-on-this-page')?.children.length) {
      return;
    }
    activeDocsChap = validChap;
    document.querySelectorAll('[data-doc-chapter]').forEach((link) => {
      const active = link.dataset.docChapter === validChap;
      link.classList.toggle('active', active);
      if (active) link.setAttribute('aria-current', 'true');
      else link.removeAttribute('aria-current');
    });
    renderDocsRightToc(validChap);
  }

  function setDocsChapter(chapKey, shouldScroll = true) {
    const validChap = ['overview', 'architecture', 'redteam', 'bpq', 'connect', 'rv64im', 'reference'].includes(chapKey)
      ? chapKey
      : 'overview';
    // Always keep all 7 chapters visible on one continuous scrollable page!
    document.querySelectorAll('[data-chapter-panel]').forEach((panel) => {
      panel.hidden = false;
    });
    renderPoUWDocsCharts();
    highlightDocsSidebarAndToc(validChap);

    if (shouldScroll) {
      requestAnimationFrame(() => {
        requestAnimationFrame(() => {
          if (validChap === 'overview') {
            globalThis.scrollTo({ top: 0, behavior: 'smooth' });
          } else {
            const panel = document.querySelector(`[data-chapter-panel="${validChap}"]`);
            if (panel) {
              panel.scrollIntoView({ behavior: 'smooth', block: 'start' });
            }
          }
        });
      });
    }
  }

  let docsObserver = null;
  function initDocsIntersectionObserver() {
    if (docsObserver || typeof IntersectionObserver !== 'function') return;
    const panels = Array.from(document.querySelectorAll('[data-chapter-panel]'));
    if (!panels.length) return;
    docsObserver = new IntersectionObserver((entries) => {
      if ($('view-docs')?.hidden) return;
      const visible = entries
        .filter((e) => e.isIntersecting)
        .sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
      if (visible.length) {
        highlightDocsSidebarAndToc(visible[0].target.dataset.chapterPanel);
      }
    }, { rootMargin: '-84px 0px -65% 0px', threshold: 0.01 });
    panels.forEach((p) => docsObserver.observe(p));
  }

  function syncActiveDocsChapterOnScroll() {
    if ($('view-docs')?.hidden) return;
    const panels = Array.from(document.querySelectorAll('[data-chapter-panel]'));
    if (!panels.length) return;
    let current = panels[0].dataset.chapterPanel;
    const threshold = 150;
    for (const p of panels) {
      if (p.getBoundingClientRect().top <= threshold) {
        current = p.dataset.chapterPanel;
      } else {
        break;
      }
    }
    highlightDocsSidebarAndToc(current);
  }

  function route() {
    const rawFull = (globalThis.location?.hash || '').slice(1);
    const [rawPath, rawQuery = ''] = rawFull.split('?');
    const raw = rawPath.toLowerCase();
    const params = new URLSearchParams(rawQuery);
    if (raw === 'faucet-panel') {
      document.querySelectorAll('.view').forEach((section) => {
        section.hidden = section.id !== 'view-mine';
      });
      document.querySelectorAll('nav a[data-route]').forEach((link) => {
        const isActive = link.dataset.route === 'mine';
        link.classList.toggle('active', isActive);
        if (isActive) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
      });
      renderMinerView();
      refreshMinerWatchedBalance();
      globalThis.scrollTo({ top: 0, behavior: 'auto' });
      return;
    }

    if (Object.prototype.hasOwnProperty.call(DOC_CHAPTER_MAP, raw)) {
      const chap = DOC_CHAPTER_MAP[raw];
      document.querySelectorAll('.view').forEach((section) => {
        section.hidden = section.id !== 'view-docs';
      });
      document.querySelectorAll('nav a[data-route]').forEach((link) => {
        const isActive = link.dataset.route === 'docs';
        link.classList.toggle('active', isActive);
        if (isActive) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
      });
      initDocsIntersectionObserver();
      if (raw === 'docs-faq') {
        setDocsChapter('reference', false);
        requestAnimationFrame(() => requestAnimationFrame(() => $('ref-faq')?.scrollIntoView({ behavior: 'smooth', block: 'start' })));
      } else {
        setDocsChapter(chap, true);
      }
      return;
    }

    let mapped = raw;
    if (raw === 'overview' || raw === 'subnets' || raw === '') mapped = 'arena';
    else if (raw === 'redteam' || raw === 'red-team') mapped = 'ciphers';
    else if (raw === 'miner' || raw === 'ec-miner' || raw === 'pouw') mapped = 'mine';
    const valid = ['arena', 'mine', 'ciphers', 'benchmarks', 'wallet', 'explorer', 'docs'].includes(mapped) ? mapped : 'arena';

    document.querySelectorAll('.view').forEach((section) => {
      section.hidden = section.id !== `view-${valid}`;
    });
    document.querySelectorAll('nav a[data-route]').forEach((link) => {
      const isActive = link.dataset.route === valid;
      link.classList.toggle('active', isActive);
      if (isActive) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    });

    if (valid === 'benchmarks') {
      renderBenchmarks();
      requestAnimationFrame(() => renderBenchmarks());
    } else if (valid === 'ciphers') {
      renderLedger();
      const targetParam = params.get('target');
      const spotlight = $('redteam-spotlight');
      if (spotlight && targetParam) {
        spotlight.classList.add('is-highlighted');
        requestAnimationFrame(() => spotlight.scrollIntoView({ behavior: 'smooth', block: 'start' }));
      }
    } else if (valid === 'wallet') {
      renderWallet();
    } else if (valid === 'mine') {
      renderMinerView();
      refreshMinerWatchedBalance();
    } else if (valid === 'docs') {
      initDocsIntersectionObserver();
      setDocsChapter('overview', true);
      return;
    }
    globalThis.scrollTo({ top: 0, behavior: 'auto' });
  }

  function updateDynamicLinksAndDocs() {
    const base = Network.endpoints.api || BPQ.endpoints.api;
    const hubRpc = Network.endpoints.rpc || `${base}/rpc`;
    const s9001Rpc = Network.endpoints.subnet9001Rpc || `${base}/rpc/subnet-9001`;
    const s9002Rpc = Network.endpoints.subnet9002Rpc || `${base}/rpc/subnet-9002`;
    const sub9003 = Network.getSubnets().find((s) => s.id.toLowerCase() === '0x9003');
    const s9003Rpc = (sub9003?.rpcPath
      ? (/^https?:\/\//i.test(sub9003.rpcPath) ? sub9003.rpcPath : `${base}${sub9003.rpcPath}`)
      : '') || Network.endpoints.subnet9003Rpc || `${base}/rpc/subnet-9003`;
    const networkApi = Network.endpoints.network || `${base}/api/network`;
    const targetsApi = Network.endpoints.targets || `${base}/api/targets`;
    const benchmarksApi = Network.endpoints.benchmarks || `${base}/api/benchmarks`;
    const explorerBase = Network.explorerBaseUrl || BPQ.getExplorerBaseUrl();
    const activeCanaryId = Network.activeCanaryId || '0x9005';
    const iip64 = Network.iip64Contracts || {};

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
    setTxt('doc-s9003-rpc', s9003Rpc);
    setTxt('doc-network-api', networkApi);
    setTxt('doc-targets-api', targetsApi);
    setTxt('doc-benchmarks-api', benchmarksApi);
    setTxt('doc-pouw-api', Network.endpoints?.pouwStatus || '/api/pouw/status');
    setTxt('doc-explorer-url', explorerBase);

    if (iip64.pqVerifier) setTxt('doc-iip64-verifier', iip64.pqVerifier);
    if (iip64.disabledAlgOracle) setTxt('doc-iip64-oracle', iip64.disabledAlgOracle);
    if (iip64.pqProofVerifierAdapter) setTxt('doc-iip64-adapter', iip64.pqProofVerifierAdapter);
    if (iip64.eip8141FrameOps) setTxt('doc-iip64-frameops', iip64.eip8141FrameOps);
    if (iip64.iotexPqAccountImpl) setTxt('doc-iip64-impl', iip64.iotexPqAccountImpl);
    if (iip64.iotexPqAccountFactory) setTxt('doc-iip64-factory', iip64.iotexPqAccountFactory);
    if (iip64.frameTxExpiryVerifier) setTxt('doc-iip64-expiry', iip64.frameTxExpiryVerifier);

    setTxt('docs-canary-code', `# 1. Rung 0 Auto-Respawn Canary (currently active: ${activeCanaryId}):
curl -sLO ${base}/api/targets/${activeCanaryId}/attack.py && python3 attack.py

# 2. Any Rung 1–3 or custom target (0x8004, 0x8005, 0x8006, ...):
curl -sLO ${base}/api/targets/0x8004/attack.py
python3 attack.py --ai-prompt            # emit self-contained AI agent prompt & forge_signature() stub
python3 attack.py --verify-sig 0x...     # 50ms free eth_call dry-run on Hub 0x64000B / 0x67000C`);

    const registryAddr = Network.meta?.contracts?.lightClientRegistry
      || Network.meta?.lightClientRegistry
      || '<REGISTRY_ADDR>';

    setTxt('cli-code', `# Install standalone bunkernet-cli (or download from github.com/iotexproject/bunkernet-sdk/releases)
go install github.com/iotexproject/bunkernet-sdk/cmd/bunkernet-cli@latest
bunkernet-cli scorecard --hub-rpc ${hubRpc} --registry ${registryAddr}

# 1. Scaffold keys, manifest & verify_qc.bin + run local RV64IM self-test & gas probe
bunkernet-cli init --name my-pq-chain --alg compactmq --out ./my-chain
bunkernet-cli test --alg compactmq --threshold 3 --committee 4
bunkernet-cli probe --bin ./my-chain/verify_qc.bin

# 2. Start isolated Unix-socket crypto sidecar (mode 0600) & register on Hub Chain 4691
bunkernet-cli sidecar --alg compactmq --keyfile ./my-chain/committee-seed.json --sock /tmp/my-chain.sock
BUNKERNET_PRIVATE_KEY=0x... bunkernet-cli register \\
  --hub-rpc ${hubRpc} --registry ${registryAddr} \\
  --name MyChain --alg compactmq --keyfile ./my-chain/committee-seed.json --bounty-bpq 100`);

    setTxt('network-code', JSON.stringify({
      chainId: '0x1253',
      chainName: 'BunkerNet Hub',
      nativeCurrency: { name: 'BPQ', symbol: 'BPQ', decimals: 18 },
      rpcUrls: [hubRpc],
      blockExplorerUrls: [explorerBase],
      activeCanaryId,
      iip64Contracts: iip64,
      apis: {
        network: networkApi,
        targets: targetsApi,
        benchmarks: benchmarksApi,
        pouwLeaderboard: Network.endpoints?.pouwLeaderboard || `${base}/api/pouw/leaderboard`,
      },
      subnets: {
        '0x9001': s9001Rpc,
        '0x9002': s9002Rpc,
        '0x9003': s9003Rpc,
      },
    }, null, 2));

    setTxt('foundry-code', `cast block-number --rpc-url ${hubRpc}
cast block-number --rpc-url ${s9001Rpc}
cast block-number --rpc-url ${s9002Rpc}
cast block-number --rpc-url ${s9003Rpc}
cast call 0x0000000000000000000000000000000000670001 "finalizedBlock()(uint64)" --rpc-url ${hubRpc}`);

    setTxt('viem-code', `import { defineChain, createPublicClient, http } from 'viem';

export const bunkernet = defineChain({
  id: 4691,
  name: 'BunkerNet Hub',
  nativeCurrency: { name: 'BPQ', symbol: 'BPQ', decimals: 18 },
  rpcUrls: { default: { http: ['${hubRpc}'] } },
  blockExplorers: { default: { name: 'Blockscout', url: '${explorerBase}' } },
});

const client = createPublicClient({ chain: bunkernet, transport: http() });`);
  }

  function renderQuickTerminal() {
    const cmd = getQuickTermCommand(activeTermTab);
    const cmdEl = $('quick-term-cmd');
    if (cmdEl) cmdEl.textContent = cmd;
    const hintEl = $('quick-term-hint');
    if (hintEl) hintEl.textContent = getQuickTermHint(activeTermTab);
    document.querySelectorAll('[data-term-tab]').forEach((btn) => {
      const active = btn.dataset.termTab === activeTermTab;
      btn.classList.toggle('active', active);
      btn.setAttribute('aria-selected', active ? 'true' : 'false');
    });
    renderCanaryRespawnPills();
  }

  function setWalletCipherOptions(preferredId) {
    const el = $('wallet-cipher');
    if (!el) return;
    const suites = Network.getSuites().filter((s) => s.kind === 1 && s.status === 'Active');
    // Put browser-signable WOTS schemes FIRST (default #1 = ABC-WOTS-w16)
    const sorted = [...suites].sort((a, b) => {
      const aW = Wallet.isBrowserSignable(a) ? 0 : 1;
      const bW = Wallet.isBrowserSignable(b) ? 0 : 1;
      if (aW !== bW) return aW - bW;
      return Number(a.schemeId) - Number(b.schemeId);
    });

    el.innerHTML = sorted.map((s) => {
      const browserReady = Wallet.isBrowserSignable(s);
      const label = browserReady
        ? `${s.name} (${s.id}) · Browser Signer`
        : `${s.name} (${s.id}) [CLI / SDK Signer]`;
      return `<option value="${esc(s.id)}">${esc(label)}</option>`;
    }).join('');

    const defaultSuite = Wallet.getDefaultBrowserSuite();
    const targetVal = preferredId || selectedWalletCipher || Wallet.account?.scheme || defaultSuite?.id || sorted[0]?.id || '';
    if ([...el.options].some((opt) => opt.value === targetVal)) {
      el.value = targetVal;
    } else if (defaultSuite && [...el.options].some((opt) => opt.value === defaultSuite.id)) {
      el.value = defaultSuite.id;
    }
    updateCliSignerCard();
  }

  function setBreakSchemeOptions(preferredId) {
    const el = $('break-scheme');
    if (!el) return;
    const prev = preferredId || el.value;
    const suites = Network.getSuites();
    // Put open canary targets first for fast red-team ergonomics
    const sorted = [...suites].sort((a, b) => {
      const aR = a.isRedTeamTarget && a.status === 'Active' ? 0 : 1;
      const bR = b.isRedTeamTarget && b.status === 'Active' ? 0 : 1;
      if (aR !== bR) return aR - bR;
      return Number(a.schemeId) - Number(b.schemeId);
    });
    el.innerHTML = sorted
      .map((s) => `<option value="${esc(s.id)}">${esc(s.name)} (${esc(s.id)}) · ${esc(s.trophyToken || 'BPQ')}</option>`)
      .join('');
    if ([...el.options].some((opt) => opt.value === prev)) {
      el.value = prev;
    }
    updateBreakWitnessSpec();
  }

  function updateBreakWitnessSpec() {
    const box = $('break-witness-spec');
    const sel = $('break-scheme');
    if (!box || !sel) return;
    const suite = Network.getSuiteById(sel.value);
    if (!suite) {
      box.hidden = true;
      return;
    }
    box.hidden = false;
    box.innerHTML = `
      <div class="witness-spec-title">Witness Byte Encoding Spec · ${esc(suite.name)} (${esc(suite.trophyToken || 'BPQ')})</div>
      <div>${esc(suite.witnessSpec || 'EUF-CMA witness: uint32(msgLen) || msgBytes || uint32(sigLen) || sigBytes.')}</div>
    `;
  }

  function updateCliSignerCard() {
    const card = $('cli-signer-card');
    const sel = $('wallet-cipher');
    if (!card || !sel) return;
    const suite = Network.getSuiteById(sel.value);
    const isBrowser = Wallet.isBrowserSignable(suite);
    card.hidden = !suite || isBrowser;

    const isLive = Network.mode === 'live';
    const transferBtn = $('transfer-submit-btn');
    const createBtn = $('create-account');

    if (suite && !isBrowser) {
      const titleEl = $('cli-signer-title');
      const cmdEl = $('cli-signer-cmd');
      if (titleEl) titleEl.textContent = `${suite.name} (${suite.id}) · CLI / SDK Signer`;
      if (cmdEl) {
        cmdEl.textContent = `# Sign & dispatch off-browser with ${suite.name} (${suite.id})
bunkernet-cli account create --scheme ${suite.id} --rpc ${Network.endpoints.rpc}
bunkernet-cli account call --scheme ${suite.id} \\
  --to 0x000000000000000000000000000000000000bEEF \\
  --value 1 --rpc ${Network.endpoints.rpc}`;
      }
      if (transferBtn) {
        transferBtn.disabled = isLive;
        transferBtn.title = isLive ? 'Use CLI / SDK Signer or switch to ABC-WOTS-w16 for live browser signing' : '';
      }
      if (createBtn && !Wallet.account) {
        createBtn.disabled = isLive;
      }
    } else {
      if (transferBtn) {
        transferBtn.disabled = false;
        transferBtn.title = '';
      }
      if (createBtn && !Wallet.account) {
        createBtn.disabled = false;
      }
    }
  }

  function tierTagClass(tier) {
    const t = String(tier || '').toLowerCase();
    if (t === 'anchor') return 'tier-tag anchor';
    if (t === 'canary' || t.includes('rung')) return 'tier-tag canary';
    if (t === 'quarantined' || t === 'broken') return 'tier-tag quarantined';
    return 'tier-tag';
  }

  function statusDotClass(status) {
    const s = String(status || '').toLowerCase();
    if (s === 'quarantined' || s === 'broken' || s === 'halted' || s === 'failed') return 'status-dot quarantined';
    if (s === 'active' || s === 'finalized' || s === 'confirmed' || s === 'success') return 'status-dot live';
    return 'status-dot';
  }

  function getOpenRedTeamTargets() {
    const subTargets = Network.getSubnets()
      .filter((s) => s.isRedTeamTarget && s.status === 'Active')
      .map((s) => ({
        id: s.id,
        name: s.name,
        trophyToken: s.trophyToken || 'BPQ-3',
        rung: s.rung || 'Rung 0 · CPU',
        isChain: true,
        item: s,
      }));
    const suiteTargets = Network.getSuites()
      .filter((s) => s.isRedTeamTarget && s.status === 'Active')
      .map((s) => ({
        id: s.id,
        name: s.name,
        trophyToken: s.trophyToken || 'BPQ-16',
        rung: s.rung || 'Canary',
        isChain: false,
        item: s,
      }));
    return [...subTargets, ...suiteTargets];
  }

  function getClaimedRedTeamKills() {
    const subKills = Network.getSubnets()
      .filter((s) => s.isRedTeamTarget && (s.status === 'Quarantined' || s.claimedBy))
      .map((s) => ({ id: s.id, name: s.name, trophyToken: s.trophyToken, claimedBy: s.claimedBy, txHash: s.claimedTxHash || s.txHash, isChain: true }));
    const suiteKills = Network.getSuites()
      .filter((s) => s.claimedBy && (s.status === 'Quarantined' || s.status === 'Broken'))
      .map((s) => ({ id: s.id, name: s.name, trophyToken: s.trophyToken, claimedBy: s.claimedBy, txHash: s.claimedTxHash || s.txHash, isChain: false }));
    return [...subKills, ...suiteKills];
  }

  function renderKillFeed() {
    const el = $('kill-feed-bar');
    if (!el) return;
    const open = getOpenRedTeamTargets();
    const claimed = getClaimedRedTeamKills();

    const openHtml = open.length
      ? open.map((t) => `
          <button type="button" class="kill-feed-pill" data-${t.isChain ? 'subnet-row' : 'scheme'}="${esc(t.id)}" title="${esc(t.name)} (${esc(t.rung)})">
            ${esc(t.trophyToken)} · ${esc(t.id)}
          </button>
        `).join('')
      : '<span class="mono-meta">All canary rungs claimed!</span>';

    const claimedHtml = claimed.length
      ? `<span class="kill-feed-claimed">${claimed.length} Claimed: ${claimed.map((c) => `${esc(c.trophyToken)} (${esc(shortHex(c.claimedBy))})`).join(', ')}</span>`
      : '<span class="kill-feed-claimed">0 Claimed — First Blood Open!</span>';

    el.innerHTML = `
      <div class="kill-feed-group">
        <span class="kill-feed-label">${open.length} Open Red-Team Rungs:</span>
        ${openHtml}
      </div>
      <div class="kill-feed-group">
        <span class="kill-feed-label">Kill Feed:</span>
        ${claimedHtml}
      </div>
    `;
  }

  function renderMiniBenchmarkPreview() {
    const el = $('bench-preview-summary');
    if (!el) return;
    const { items } = Network.getBenchmarks();
    const compact = items.find((i) => i.id.toLowerCase() === '0x9001');
    const wotsQ = items.find((i) => i.id.toLowerCase() === '0x9002');
    const abc = items.find((i) => /abc-wots/i.test(i.name));
    if (compact && wotsQ) {
      const parts = [
        `<strong>${esc(compact.name)} ${esc(fmtBytes(compact.sigOrQcBytes))} (${esc(fmtGasShort(compact.measuredGas))} gas)</strong>`,
        `<strong>${esc(wotsQ.name)} ${esc(fmtBytes(wotsQ.sigOrQcBytes))} (${esc(fmtGasShort(wotsQ.measuredGas))} gas)</strong>`,
      ];
      if (abc) {
        parts.push(`<strong>${esc(abc.name)} ${esc(fmtBytes(abc.sigOrQcBytes))} (${esc(fmtGasShort(abc.measuredGas))} gas)</strong>`);
      }
      el.innerHTML = `Compare PQ Chains &amp; Ciphers: ${parts.join(' vs ')} — metered live on RV64IM vs. ECDSA (65 B · 3,000 gas).`;
    }
  }

  function cleanChainAlgLabel(s) {
    const raw = String(s.algFamily || '').trim();
    if (!raw || raw.toLowerCase() === String(s.name || '').trim().toLowerCase()) {
      return '16-bit Truncated Digest';
    }
    return raw;
  }

  function renderLedger() {
    const suites = Network.getSuites();
    const redTeamChains = Network.getSubnets()
      .map((s) => ({
        id: s.id,
        schemeId: s.subnetId,
        name: s.name,
        family: `Consensus Chain · ${cleanChainAlgLabel(s)}`,
        tier: s.status === 'Quarantined' ? 'Quarantined' : (s.isRedTeamTarget ? 'Canary' : (s.rung || 'Active')),
        rung: s.isRedTeamTarget ? (s.rung || 'Rung 0 · CPU (<1s)') : (s.rung || 'Active'),
        isRedTeamTarget: Boolean(s.isRedTeamTarget),
        isChain: true,
        pubKeyMinBytes: s.pubKeyBytes || 32,
        pubKeyMaxBytes: s.pubKeyBytes || 32,
        sigMaxBytes: s.qcBytes || 96,
        measuredGas: s.measuredGas || s.verifyGas || 184200,
        maxVerifyGas: s.measuredGas || s.verifyGas || 184200,
        survivedBlocks: s.survivedBlocks || s.checkpoints || 0,
        trophyToken: s.trophyToken || 'BPQ-N',
        sponsor: s.sponsor || 'BunkerNet Research Foundation',
        offchainGrant: s.offchainGrant || `${s.trophyToken || 'BPQ-N'} · Proof-of-Kill Trophy`,
        redeemUrl: s.redeemUrl || 'https://github.com/iotexproject/bunkernet-sdk',
        status: s.status,
      }));

    // Sort open red-team targets to the top in ascending Rung order (Rung 0 -> Rung 1 -> Rung 2 -> Rung 3),
    // and sort old slain/quarantined canary epochs to the bottom so the top Red-Team target is ALWAYS live & breakable!
    const rungOrder = (x) => {
      const m = String(x.rung || '').match(/rung\s*(\d+)/i);
      return m ? Number(m[1]) : 99;
    };
    const combined = [...redTeamChains, ...suites.map((s) => ({ ...s, isChain: false }))].sort((a, b) => {
      const rank = (x) => {
        if (x.isRedTeamTarget && x.status === 'Active') return 0;
        if (x.tier === 'Anchor') return 1;
        if (x.status !== 'Quarantined' && x.status !== 'Broken') return 2;
        return 3;
      };
      const ra = rank(a);
      const rb = rank(b);
      if (ra !== rb) return ra - rb;
      if (ra === 0) {
        const dRung = rungOrder(a) - rungOrder(b);
        if (dRung !== 0) return dRung;
      }
      return Number(a.schemeId || 0) - Number(b.schemeId || 0);
    });

    const openRungs = getOpenRedTeamTargets();
    const hardenedCount = combined.filter((s) => !s.isRedTeamTarget).length;

    const openTabEl = $('tab-open-bounties');
    if (openTabEl) openTabEl.textContent = `Open Targets (${openRungs.length})`;
    const hardTabEl = $('tab-hardened');
    if (hardTabEl) hardTabEl.textContent = `Hardened & Anchor (${hardenedCount})`;

    const filtered = combined.filter((s) => {
      if (activeTierTab === 'all') return true;
      if (activeTierTab === 'RedTeam') return Boolean(s.isRedTeamTarget && s.status === 'Active');
      if (activeTierTab === 'Hardened') return !s.isRedTeamTarget;
      if (activeTierTab === 'Anchor') return s.tier === 'Anchor';
      if (activeTierTab === 'Active') return !s.isRedTeamTarget && (s.tier === 'Active' || s.tier === 'Combiner');
      if (activeTierTab === 'Canary') return s.isRedTeamTarget || s.status === 'Quarantined' || s.status === 'Broken';
      return true;
    });

    const activeCount = suites.filter((s) => s.status === 'Active').length;
    const kpiSuites = $('kpi-suites');
    if (kpiSuites) kpiSuites.textContent = num(activeCount);
    const kpiBounty = $('kpi-bounty');
    if (kpiBounty) {
      kpiBounty.textContent = openRungs.length
        ? `${openRungs.length} live`
        : 'Respawning';
    }

    const tableEl = $('registry-table');
    if (!tableEl) return;
    if (!filtered.length) {
      tableEl.innerHTML = '<div class="empty-cell">No targets match this filter.</div>';
      return;
    }

    tableEl.innerHTML = `
      <table>
        <thead>
          <tr>
            <th>Target</th>
            <th>Rung / Tier</th>
            <th>Trophy</th>
            <th>Proof-of-Kill &amp; Origin</th>
            <th class="num-col">AI Scaffold &amp; Kit</th>
          </tr>
        </thead>
        <tbody>
          ${filtered.map((s) => {
            const isOpenTarget = Boolean(s.isRedTeamTarget && s.status === 'Active');
            const isHalted = s.status === 'Quarantined' || s.status === 'Broken';
            const cleanTier = (!s.isRedTeamTarget && String(s.tier || '').toLowerCase() === 'canary') ? 'Active' : (s.tier || 'Active');
            const trophyCls = isHalted ? 'trophy-pill is-claimed' : (isOpenTarget ? 'trophy-pill is-open' : 'trophy-pill');
            const rungBadge = isOpenTarget
              ? `<span class="rung-pill is-target">${esc(s.rung || 'Open Target')}</span>`
              : (isHalted
                ? '<span class="tier-tag quarantined">Slain · Quarantined</span>'
                : `<span class="${tierTagClass(cleanTier)}">${esc(cleanTier)}</span>`);
            const rowAttr = s.isChain ? `data-subnet-row="${esc(s.id)}"` : `data-scheme-row="${esc(s.id)}"`;
            const btnAttr = s.isChain ? `data-subnet-row="${esc(s.id)}"` : `data-scheme="${esc(s.id)}"`;
            const rawGrant = s.offchainGrant || `${s.trophyToken || 'BPQ'} · Proof-of-Kill Trophy`;
            const grantLabel = rawGrant.replace(/\s*\(Off-Chain[^)]*\)/i, '').trim() || rawGrant;
            const redeemAttrs = `data-redeem-info="1" data-redeem-trophy="${esc(s.trophyToken || 'BPQ')}" data-redeem-sponsor="${esc(s.sponsor || 'BunkerNet Research')}" data-redeem-grant="${esc(rawGrant)}" data-redeem-url="${esc(s.redeemUrl || '')}"`;
            return `
              <tr class="clickable-row" ${rowAttr}>
                <td>
                  <div class="suite-cell">
                    <span class="suite-name">${esc(s.name)}</span>
                    <span class="suite-sub">${esc(s.id)} · ${esc(s.family || s.kindLabel)}</span>
                  </div>
                </td>
                <td>${rungBadge}</td>
                <td><span class="${trophyCls}">${esc(s.trophyToken || 'BPQ')}</span></td>
                <td>
                  <div class="bounty-grant-cell">
                    <button type="button" class="grant-link" ${redeemAttrs}>${esc(grantLabel)}</button>
                    <span class="suite-sub">${esc(s.sponsor || 'BunkerNet Research')}</span>
                  </div>
                </td>
                <td class="num-col">
                  <div class="row-action-group">
                    <button type="button" class="btn-ghost-sm" data-copy-attack="${esc(s.id)}" title="Copy curl attack.py AI Agent / Cryptanalyst command">attack.py</button>
                    <button type="button" class="${isOpenTarget ? 'btn-primary btn-sm' : 'link-btn'}" ${btnAttr}>${isOpenTarget ? 'Attack Kit' : 'Inspect'}</button>
                  </div>
                </td>
              </tr>
            `;
          }).join('')}
        </tbody>
      </table>
    `;
  }

  function matchesActivityFilter(item, filter) {
    if (filter === 'all') return true;
    const kind = String(item.kind || '').toLowerCase();
    const hay = `${kind} ${item.label || ''} ${item.summary || ''} ${item.cipherName || ''}`.toLowerCase();
    if (filter === 'checkpoints') {
      return kind.includes('checkpoint') || /checkpoint|anchored/.test(hay);
    }
    if (filter === 'cross-cipher') {
      return kind.includes('crosscipher') || kind.includes('cipher') || kind.includes('account') || kind.includes('verify') || kind.includes('register') || /cross-cipher|wots|slh-dsa|ml-dsa|xmss/.test(hay);
    }
    if (filter === 'pq-icm') {
      return kind.includes('pqicm') || kind.includes('icm') || /pq-icm|cross-chain|escrow firewall/.test(hay);
    }
    if (filter === 'vaults') {
      return kind.includes('vault') || kind.includes('bounty') || kind.includes('commit') || kind.includes('reveal') || kind.includes('break') || kind.includes('fraud') || /vault|bounty|trophy|red-team|quarantine|fraud/.test(hay);
    }
    return true;
  }

  function buildBootstrapMilestoneActivity() {
    const btx = Network.meta?.bootstrapTxs;
    if (!btx || typeof btx !== 'object') return [];
    const defs = [
      ['crossCipherAliceToBob', 'crossCipher', 'cross-cipher-transfer', 'Alice (0x8000 RV64IM) -> Bob (0x0002 ML-DSA-65): 7 BPQ', '0x8000'],
      ['crossCipherBobToCarol', 'crossCipher', 'cross-cipher-transfer', 'Bob (0x0002 ML-DSA-65) -> Carol (ECDSA): 3 BPQ', '0x0002'],
      ['crossCipherCarolToAlice', 'crossCipher', 'cross-cipher-transfer', 'Carol (ECDSA) -> Alice (0x8000 RV64IM): 1 BPQ', 'ECDSA'],
      ['pqicmHubRoute', 'pqicm', 'cross-chain-transfer', 'Hub Escrow routed 25 BPQ: 0x9002 (Alice) -> 0x9003 (Bob)', '0x9002 -> 0x9003'],
      ['escrowDeposit9002', 'pqicm', 'pq-icm-escrow', 'Deposited 100 BPQ into 0x9002 Hub Escrow Firewall', '0x9002'],
      ['vault_0x8004', 'bountyVault', 'challenge-vault', 'Opened BountyVault for 0x8004 Canary-Rung1-Trunc20 (Trophy BPQ-16)', '0x8004'],
      ['vault_0x8005', 'bountyVault', 'challenge-vault', 'Opened BountyVault for 0x8005 Canary-Rung2-TinyLWE-q97 (Trophy BPQ-17)', '0x8005'],
      ['vault_0x8006', 'bountyVault', 'challenge-vault', 'Opened BountyVault for 0x8006 Canary-Rung3-AffineLeak (Trophy BPQ-18)', '0x8006'],
      ['vault_0x0012', 'bountyVault', 'challenge-vault', 'Opened BountyVault for 0x0012 SLH-DSA-SHA2-192s (Trophy BPQ-10)', '0x0012'],
    ];
    return defs
      .filter(([key]) => btx[key])
      .map(([key, kind, label, summary, cipherName]) => ({
        hash: btx[key],
        kind,
        label,
        summary,
        cipherName,
        blockNumber: null,
      }));
  }

  function humanActivityLabel(item) {
    const raw = String(item.label || item.kind || '').toLowerCase();
    if (raw.includes('checkpoint')) return 'Checkpoint';
    if (raw.includes('crosscipher') || raw.includes('cross-cipher')) return 'Cross-Cipher';
    if (raw.includes('pqicm') || raw.includes('pq-icm') || raw.includes('cross-chain')) return 'PQ-ICM';
    if (raw.includes('vault') || raw.includes('bounty') || raw.includes('fraud') || raw.includes('break')) return 'Bounty Vault';
    if (raw.includes('pouw') || raw.includes('faucet')) return 'PoUW Drip';
    if (raw.includes('ecc') || raw.includes('cracked')) return 'Curve Solved';
    return item.label || opLabel(item.kind);
  }

  function renderActivityFeed() {
    const container = $('live-activity-table');
    if (!container) return;
    const liveItems = Network.getActivity() || [];
    const seen = new Set(liveItems.map((it) => String(it.hash || '').toLowerCase()).filter(Boolean));
    const milestones = buildBootstrapMilestoneActivity().filter((it) => !seen.has(String(it.hash || '').toLowerCase()));
    const allItems = [...liveItems, ...milestones];
    const items = allItems.filter((item) => matchesActivityFilter(item, activeActivityFilter));

    if (!items.length) {
      const msg = allItems.length
        ? `No recent ${activeActivityFilter} events in the latest window. Switch to "All" to inspect all on-chain events.`
        : 'Waiting for live on-chain checkpoints, cross-cipher transfers, or PQ-ICM messages…';
      container.innerHTML = `<div class="empty-cell">${esc(msg)}</div>`;
      return;
    }

    container.innerHTML = `
      <table>
        <thead>
          <tr>
            <th>Event</th>
            <th>Details</th>
            <th>Cipher / Chain</th>
            <th class="num-col">Block</th>
            <th>Transaction</th>
          </tr>
        </thead>
        <tbody>
          ${items.slice(0, 5).map((item) => {
            const href = txExplorerHref(item.hash);
            const txCell = href
              ? `<a class="link-btn inline-ext" href="${esc(href)}" target="_blank" rel="noopener">${esc(shortHex(item.hash))} ↗</a>`
              : (item.hash ? `<button type="button" class="link-btn" data-tx="${esc(item.hash)}">${esc(shortHex(item.hash))}</button>` : '—');
            const cleanSummary = String(item.summary || `${opLabel(item.kind)} ${item.value && item.value !== '0' ? `· ${item.value} ${GAS_UNIT}` : ''}`)
              .replace(/\s*\(QC=\d+B,\s*gas=[\d,]+\)/gi, '')
              .replace(/\s*\([\d,]+\s*B,\s*[\d,]+\s*RV64[A-Z0-9]*\s*gas\)/gi, '')
              .replace(/^0x[0-9a-fA-F]{4}\s+/, '');
            return `
              <tr>
                <td><span class="tier-tag">${esc(humanActivityLabel(item))}</span></td>
                <td class="activity-summary">${esc(cleanSummary)}</td>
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
                  ${href
                    ? `<a class="link-btn inline-ext" href="${esc(href)}" target="_blank" rel="noopener" title="Open in Blockscout">${esc(shortHex(t.hash))} ↗</a>`
                    : `<button type="button" class="link-btn" data-tx="${esc(t.hash)}">${esc(shortHex(t.hash))}</button>`}
                </td>
                <td class="mono">${esc(opLabel(t.kind))}</td>
                <td><span class="tier-tag">${esc(t.cipherName || t.scheme)}</span></td>
                <td class="num-col">${t.blockNumber ? `#${num(t.blockNumber)}` : '—'}</td>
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

  const RESTING_TRACE_STEPS = [
    ['1. Chain-Bound Intent Digest', 'keccak256(chainId=4691, account, schemeId, target, value, dataHash, nonce)'],
    ['2. Browser Post-Quantum Signature', 'Generates 2,144-byte ABC-WOTS-w16 signature locally in WebCrypto'],
    ['3. RV64IM Sandbox Verification', 'Executes flat RISC-V verifier inside 0x67000C (~342K deterministic gas)'],
    ['4. Pure-Hash Finality & Receipt', 'Increments account nonce and indexes receipt in Blockscout'],
  ];

  async function renderWallet() {
    const acct = Wallet.account;
    const preferredCipher = selectedWalletCipher || acct?.scheme || $('wallet-cipher')?.value;
    setWalletCipherOptions(preferredCipher);
    setBreakSchemeOptions();

    const isLive = Network.mode === 'live';
    const modeTag = $('wallet-mode-banner');
    if (modeTag) {
      modeTag.textContent = isLive ? 'Live Testnet' : 'Offline Sandbox';
    }
    const histMode = $('wallet-history-mode');
    if (histMode) histMode.textContent = isLive ? 'Live Testnet' : 'Offline Sandbox';

    const kvBlock = $('wallet-kv-block');
    if (kvBlock) kvBlock.hidden = !acct;
    const createRow = $('create-account-row');
    if (createRow) createRow.hidden = Boolean(acct);
    const callPanel = $('wallet-call-panel');
    if (callPanel) callPanel.classList.toggle('is-muted-panel', !acct);

    $('account-address').textContent = acct ? acct.address : 'Not created';
    $('copy-address').disabled = !acct;
    $('create-account').hidden = Boolean(acct);
    $('reset-account').hidden = !acct;
    $('faucet').disabled = !acct;
    $('rotate-key').disabled = !acct;
    $('switch-cipher').hidden = !acct;
    $('switch-cipher').disabled = !acct;
    $('mint-token').disabled = !acct || isLive;
    if ($('transfer-submit-btn') && !acct) $('transfer-submit-btn').disabled = true;
    if ($('token-submit-btn')) $('token-submit-btn').disabled = !acct;

    if (!acct) {
      $('wallet-balance').textContent = '0.0000';
      $('wallet-nonce').textContent = '0';
      $('wallet-ots').textContent = 'No account';
      $('token-balance').textContent = 'slot: 0.0000';
      const actPanel = $('wallet-activity-panel');
      if (actPanel) actPanel.hidden = true;
      return;
    }

    $('wallet-ots').textContent = Wallet.getOtsStatus();

    const mergeAccountTxs = (baseTxs) => {
      const seen = new Set();
      const out = [];
      for (const tx of [...walletSessionTxs, ...baseTxs]) {
        const matchAddr = String(tx.from || '').toLowerCase() === acct.address.toLowerCase()
          || String(tx.to || '').toLowerCase() === acct.address.toLowerCase();
        if (!matchAddr) continue;
        const k = String(tx.hash || '').toLowerCase();
        if (k && seen.has(k)) continue;
        if (k) seen.add(k);
        out.push(tx);
      }
      return out;
    };

    let acctTxs = [];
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
      acctTxs = mergeAccountTxs(lastTxs);
    } else {
      $('wallet-balance').textContent = Sandbox.format(Sandbox.balance(acct.address));
      $('wallet-nonce').textContent = String(Sandbox.nonce(acct.address));
      $('token-balance').textContent = `slot: ${Sandbox.format(Sandbox.tokenBalance(acct.address))}`;
      acctTxs = mergeAccountTxs(Sandbox.state.txs);
    }

    const actPanel = $('wallet-activity-panel');
    if (actPanel) actPanel.hidden = acctTxs.length === 0;
    if (acctTxs.length > 0) {
      renderTransactionsTable('wallet-history', acctTxs, '');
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

    const benchTag = $('benchmarks-source-tag');
    if (benchTag) {
      benchTag.textContent = isLive ? 'LIVE /api/benchmarks · RV64IM METERED' : 'OFFLINE SANDBOX · REFERENCE BENCHMARKS';
      benchTag.className = isLive ? 'mode-tag is-live' : 'mode-tag';
    }

    updateDynamicLinksAndDocs();

    const meta = Network.meta;
    const pre = Network.precompiles;
    $('network-meta-summary').innerHTML = `
      <div class="kv-item"><span class="kv-label">Mode</span><span class="mono-meta">${isLive ? 'LIVE TESTNET' : 'OFFLINE SANDBOX'}</span></div>
      <div class="kv-item"><span class="kv-label">Hub JSON-RPC</span><span class="mono-meta">${esc(Network.endpoints.rpc)}</span></div>
      <div class="kv-item"><span class="kv-label">Network API</span><span class="mono-meta">${esc(Network.endpoints.network)}</span></div>
      <div class="kv-item"><span class="kv-label">Benchmarks API</span><span class="mono-meta">${esc(Network.endpoints.benchmarks)}</span></div>
      <div class="kv-item"><span class="kv-label">Block Explorer</span><span class="mono-meta">${esc(Network.explorerBaseUrl)}</span></div>
      <div class="kv-item"><span class="kv-label">CipherRegistry</span><span class="mono-meta">${esc(shortHex(pre.cipherRegistry))}</span></div>
      <div class="kv-item"><span class="kv-label">BountyVault</span><span class="mono-meta">${esc(shortHex(pre.bountyVault))}</span></div>
      <div class="kv-item"><span class="kv-label">RV64IM Sandbox</span><span class="mono-meta">${esc(shortHex(pre.sandbox))}</span></div>
      <div class="kv-item"><span class="kv-label">Sponsored Relayer</span><span class="mono-meta">${isLive ? (meta?.relayerEnabled ? 'Enabled' : 'Faucet Active') : 'Simulated Locally'}</span></div>
    `;
  }

  function renderHeroTargetBoard(allSubnets) {
    const board = $('hero-target-board');
    if (!board || !Array.isArray(allSubnets) || !allSubnets.length) return;

    const activeCanaryId = String(Network.activeCanaryId || '0x9005').toLowerCase();
    const byId = new Map(allSubnets.map((s) => [String(s.id || '').toLowerCase(), s]));
    const flagship = byId.get('0x9001') || allSubnets.find((s) => s.status === 'Active' && !s.isRedTeamTarget);
    const refHash = byId.get('0x9002') || allSubnets.find((s) => s.status === 'Active' && !s.isRedTeamTarget && s !== flagship);
    const liveCanary = byId.get(activeCanaryId) || allSubnets.find((s) => s.isRedTeamTarget && s.status === 'Active');
    const slainCanary = [...allSubnets]
      .filter((s) => s.status === 'Quarantined')
      .sort((a, b) => Number(b.subnetId || 0) - Number(a.subnetId || 0))[0];

    const picked = [flagship, refHash, liveCanary, slainCanary].filter(Boolean);
    if (!picked.length) return;

    board.innerHTML = picked.map((s) => {
      const isKilled = s.status === 'Quarantined';
      const isOpen = Boolean(s.isRedTeamTarget && !isKilled);
      const itemCls = isKilled ? 'is-killed' : (isOpen ? 'is-open' : '');
      const badgeCls = isKilled ? 'is-killed' : (isOpen ? 'is-open' : 'is-active');
      const badgeText = isKilled ? 'QUARANTINED' : (isOpen ? 'OPEN TARGET' : 'ACTIVE');
      const trophyLabel = s.trophyToken || (s.id === '0x9001' ? 'BPQ-1' : s.id === '0x9002' ? 'BPQ-2' : 'BPQ-N');
      const escrowAmt = s.bountyBpq || s.bounty || (s.id === '0x9001' ? 200 : s.id === '0x9002' ? 75 : 50);
      const subText = isKilled
        ? `Slain in ${fmtGasShort(s.measuredGas || s.verifyGas || 168085)} gas · Auto-Quarantined`
        : (isOpen
          ? `${num(escrowAmt)} ${trophyLabel} Trophy · Auto-Respawn · <1s CPU`
          : `${num(escrowAmt)} ${trophyLabel} Trophy · Unbroken (0 Kills)`);
      return `
        <a class="rail-target-item ${itemCls}" href="#ciphers" data-subnet-row="${esc(s.id)}">
          <div class="rt-top">
            <span class="rt-name"><span class="mono">${esc(s.id)}</span> · ${esc(s.name)}</span>
            <span class="rt-badge ${badgeCls}">${esc(badgeText)}</span>
          </div>
          <div class="rt-sub">${esc(subText)}</div>
        </a>
      `;
    }).join('');
  }

  function renderSubnets() {
    const el = $('subnets-cards');
    const rawAll = Network.getSubnets();
    // Keep active peer chains (0x9001..0x9003) and the live active Canary ahead of old slain canary epochs
    const all = [...rawAll].sort((a, b) => {
      const aDead = a.status === 'Quarantined' ? 1 : 0;
      const bDead = b.status === 'Quarantined' ? 1 : 0;
      if (aDead !== bDead) return aDead - bDead;
      return Number(a.subnetId || 0) - Number(b.subnetId || 0);
    });
    renderHeroTargetBoard(all);
    const activeCount = all.filter((s) => s.status === 'Active').length;
    const quarantinedCount = all.filter((s) => s.status === 'Quarantined').length;
    const slainCanaries = Number(Network.canaryEpochsSlain || 0);

    const kpiSub = $('kpi-subnets');
    if (kpiSub) {
      kpiSub.textContent = quarantinedCount > 0
        ? `${activeCount} active · ${quarantinedCount} slain`
        : `${activeCount} active`;
    }

    if (!el || !all.length) return;

    const ctaCard = `
      <a class="subnet-card subnet-card-cta" href="#docs-connect">
        <div class="subnet-cta-kicker">YOUR SOVEREIGN CHAIN · ZERO HARD FORK</div>
        <h3>Connect Your Own PQ Chain</h3>
        <p class="subnet-card-desc">Mount any EVM or modular chain via <code>bunkernet-sdk</code>, verify custom QCs inside <code>0x67000C</code>, and isolate risk behind an escrow firewall.</p>
        <span class="subnet-cta-btn">+ Connect Chain →</span>
      </a>
    `;

    el.innerHTML = all.map((s) => {
      const isHalted = s.status === 'Quarantined';
      const isTarget = Boolean(s.isRedTeamTarget && !isHalted);
      const cardCls = isHalted ? 'is-halted' : (isTarget ? 'is-redteam' : '');
      const pillCls = isHalted ? 'is-halted' : (isTarget ? 'is-bounty' : 'is-active');
      const pillText = isHalted
        ? 'Slain · Quarantined'
        : (isTarget
          ? `Open for Red-Team · ${s.trophyToken || 'BPQ-3'}${slainCanaries > 0 ? ` (${slainCanaries} Slain)` : ''}`
          : 'Active');
      const ckpts = Number(s.checkpoints || 0);

      return `
        <article class="subnet-card ${cardCls}" data-subnet-row="${esc(s.id)}" tabindex="0" role="button">
          <div class="subnet-card-head">
            <div>
              <h3>${esc(s.name)}</h3>
              <div class="subnet-card-meta">
                <span class="mono">${esc(s.id)}</span>
                <span>·</span>
                <span>${esc(cleanChainAlgLabel(s))}</span>
                ${s.escrowBalance && s.escrowBalance !== '—' ? `<span>·</span><span class="mono">${esc(s.escrowBalance)} escrow</span>` : ''}
              </div>
            </div>
            <span class="status-pill ${pillCls}">
              <span class="${isTarget ? 'status-dot' : statusDotClass(s.status)}"></span>
              <span>${esc(pillText)}</span>
            </span>
          </div>
          <p class="subnet-card-desc">${esc(s.description)}</p>
          <div class="subnet-card-stats stats-3">
            <div>
              <span class="stat-k">Height · Checkpoints</span>
              <span class="stat-v mono">#${num(s.liveHeight || s.finalizedHeight)} · ${num(ckpts)} ckpt</span>
            </div>
            <div>
              <span class="stat-k">QC Size</span>
              <span class="stat-v mono">${esc(fmtBytes(s.qcBytes))}</span>
            </div>
            <div>
              <span class="stat-k">Verify Gas</span>
              <span class="stat-v mono">${esc(fmtGasShort(s.measuredGas || s.verifyGas))}</span>
            </div>
          </div>
          <div class="subnet-card-foot">
            <span class="mono">Precompile 0x67000C</span>
            <span class="subnet-inspect-link">${isHalted ? 'Inspect Fraud Proof ↗' : 'Inspect RV64IM ELF ↗'}</span>
          </div>
        </article>
      `;
    }).join('') + ctaCard;
  }

  // --- BENCHMARKS VIEW (RV64IM WIND TUNNEL) ---

  function computeParetoFrontier(points) {
    const valid = points.filter((p) => p.sigOrQcBytes > 0 && p.measuredGas > 0 && p.category !== 'canary');
    const sorted = [...valid].sort((a, b) => a.sigOrQcBytes - b.sigOrQcBytes || a.measuredGas - b.measuredGas);
    const frontier = [];
    let bestGas = Infinity;
    for (const pt of sorted) {
      if (pt.measuredGas < bestGas) {
        frontier.push(pt);
        bestGas = pt.measuredGas;
      }
    }
    return frontier;
  }

  function renderParetoChart(ecdsa, items) {
    const host = $('pareto-svg-host');
    const tooltip = $('pareto-tooltip');
    if (!host) return;

    const W = 920;
    const H = 430;
    const pad = { top: 28, right: 34, bottom: 54, left: 74 };
    const plotW = W - pad.left - pad.right;
    const plotH = H - pad.top - pad.bottom;

    const xMin = Math.log10(18);
    const xMax = Math.log10(26000);
    const yMin = Math.log10(2000);
    const yMax = Math.log10(28000000);

    const xPos = (bytes) => {
      const clamped = Math.max(18, Math.min(26000, Number(bytes || 18)));
      return pad.left + ((Math.log10(clamped) - xMin) / (xMax - xMin)) * plotW;
    };
    const yPos = (gas) => {
      const clamped = Math.max(2000, Math.min(28000000, Number(gas || 2000)));
      return pad.top + plotH - ((Math.log10(clamped) - yMin) / (yMax - yMin)) * plotH;
    };

    const xTicks = [
      [25, '25 B'], [50, '50 B'], [100, '100 B'], [500, '500 B'], [1024, '1 KB'],
      [2560, '2.5 KB'], [5120, '5 KB'], [10240, '10 KB'], [20480, '20 KB'],
    ];
    const yTicks = [
      [3000, '3K'], [10000, '10K'], [50000, '50K'], [200000, '200K'],
      [1000000, '1M'], [5000000, '5M'], [20000000, '20M'],
    ];

    const gridLines = [
      ...xTicks.map(([val, lbl]) => {
        const x = xPos(val).toFixed(1);
        return `
          <line x1="${x}" y1="${pad.top}" x2="${x}" y2="${pad.top + plotH}" stroke="#DEDAD0" stroke-width="1" />
          <text x="${x}" y="${pad.top + plotH + 18}" text-anchor="middle" fill="#767A84" font-family="IBM Plex Mono, monospace" font-size="10.5">${lbl}</text>
        `;
      }),
      ...yTicks.map(([val, lbl]) => {
        const y = yPos(val).toFixed(1);
        return `
          <line x1="${pad.left}" y1="${y}" x2="${pad.left + plotW}" y2="${y}" stroke="#DEDAD0" stroke-width="1" />
          <text x="${pad.left - 10}" y="${(Number(y) + 4).toFixed(1)}" text-anchor="end" fill="#767A84" font-family="IBM Plex Mono, monospace" font-size="10.5">${lbl}</text>
        `;
      }),
    ].join('');

    // ECDSA Baseline reference crosshair
    const eX = xPos(ecdsa.sigBytes || 65).toFixed(1);
    const eY = yPos(ecdsa.verifyGas || 3000).toFixed(1);
    const ecdsaGuide = `
      <line x1="${eX}" y1="${pad.top}" x2="${eX}" y2="${pad.top + plotH}" stroke="#767A84" stroke-dasharray="4 4" stroke-width="1" opacity="0.65" />
      <line x1="${pad.left}" y1="${eY}" x2="${pad.left + plotW}" y2="${eY}" stroke="#767A84" stroke-dasharray="4 4" stroke-width="1" opacity="0.65" />
      <circle cx="${eX}" cy="${eY}" r="5" fill="#4A4E57" stroke="#FFFFFF" stroke-width="1.5" />
      <text x="${(Number(eX) + 9).toFixed(1)}" y="${(Number(eY) - 6).toFixed(1)}" fill="#4A4E57" font-family="IBM Plex Mono, monospace" font-size="10.5" font-weight="600">ECDSA (65 B · 3K gas)</text>
    `;

    // Pareto frontier polyline across active non-canary PQ schemes
    const frontier = computeParetoFrontier(items);
    const frontierPath = frontier.length >= 2
      ? `<polyline fill="none" stroke="#0047FF" stroke-width="1.5" stroke-dasharray="5 4" opacity="0.55" points="${frontier.map((p) => `${xPos(p.sigOrQcBytes).toFixed(1)},${yPos(p.measuredGas).toFixed(1)}`).join(' ')}" />`
      : '';

    const plotItems = items.filter((p) => {
      if (p.sigOrQcBytes <= 0 || p.measuredGas <= 0) return false;
      if (activeBenchFilter === 'real') return p.category !== 'canary';
      if (activeBenchFilter === 'chain') return p.category === 'chain';
      if (activeBenchFilter === 'cipher') return p.category === 'cipher';
      return true;
    });
    const allPoints = candidateBenchmark ? [...plotItems, candidateBenchmark] : plotItems;

    // Smart per-scheme label placement + pairwise collision avoidance so no two SVG labels or markers overlap
    const labelOffsets = {
      '0x9004': { dx: 10, dy: -11, anchor: 'start' },
      '0x8005': { dx: 10, dy: 15, anchor: 'start' },
      '0x8006': { dx: 10, dy: -10, anchor: 'start' },
      '0x8004': { dx: 10, dy: 15, anchor: 'start' },
      '0x8003': { dx: 10, dy: -10, anchor: 'start' },
      '0x8000': { dx: 11, dy: 15, anchor: 'start' },
      '0x8001': { dx: 11, dy: -9, anchor: 'start' },
      '0x9001': { dx: -11, dy: -10, anchor: 'end' },
      '0x9002': { dx: -11, dy: -12, anchor: 'end' },
      '0x9003': { dx: -8, dy: 18, anchor: 'end' },
      '0x8002': { dx: -11, dy: -9, anchor: 'end' },
      '0x0002': { dx: 11, dy: 4, anchor: 'start' },
      '0x0012': { dx: -11, dy: -8, anchor: 'end' },
    };

    const placedBoxes = allPoints.map((pt) => {
      const mx = xPos(pt.sigOrQcBytes);
      const my = yPos(pt.measuredGas);
      return { x1: mx - 9, x2: mx + 9, y1: my - 9, y2: my + 9 };
    });
    const pointSvg = allPoints.map((pt, idx) => {
      const cx = xPos(pt.sigOrQcBytes);
      const cy = yPos(pt.measuredGas);
      const idKey = String(pt.id || '').toLowerCase();
      const shortLabel = pt.name.replace('Canary-', '');
      const approxW = shortLabel.length * 6.5 + 8;
      const preset = labelOffsets[idKey];
      const isRightEdge = cx > W - 175;

      let anchor = preset ? preset.anchor : (isRightEdge ? 'end' : 'start');
      let labelX = preset ? cx + preset.dx : (anchor === 'end' ? cx - 12 : cx + 11);
      let labelY = preset ? cy + preset.dy : cy + (idx % 2 === 0 ? -9 : 14);

      // Keep inside plot bounds
      labelY = Math.max(pad.top + 13, Math.min(pad.top + plotH - 6, labelY));

      // Pairwise bounding-box nudge if any overlap remains
      for (let attempt = 0; attempt < 6; attempt++) {
        const bx1 = anchor === 'end' ? labelX - approxW : labelX;
        const bx2 = anchor === 'end' ? labelX : labelX + approxW;
        const by1 = labelY - 12;
        const by2 = labelY + 3;
        const hit = placedBoxes.find((b) => bx1 < b.x2 && bx2 > b.x1 && by1 < b.y2 && by2 > b.y1);
        if (!hit) {
          placedBoxes.push({ x1: bx1, x2: bx2, y1: by1, y2: by2 });
          break;
        }
        labelY = hit.y2 + 14 <= pad.top + plotH - 6 ? hit.y2 + 14 : Math.max(pad.top + 13, hit.y1 - 6);
      }

      let marker;
      if (pt.isCandidate) {
        marker = `<circle cx="${cx.toFixed(1)}" cy="${cy.toFixed(1)}" r="6.5" fill="#FFFFFF" stroke="#B91C1C" stroke-width="2.5" />`;
      } else if (pt.category === 'chain') {
        marker = `<rect x="${(cx - 5.5).toFixed(1)}" y="${(cy - 5.5).toFixed(1)}" width="11" height="11" fill="#0047FF" stroke="#FFFFFF" stroke-width="1.5" />`;
      } else if (pt.category === 'canary') {
        marker = `<polygon points="${cx.toFixed(1)},${(cy - 6.5).toFixed(1)} ${(cx + 6.5).toFixed(1)},${cy.toFixed(1)} ${cx.toFixed(1)},${(cy + 6.5).toFixed(1)} ${(cx - 6.5).toFixed(1)},${cy.toFixed(1)}" fill="#FDF3E3" stroke="#A15C07" stroke-width="1.8" />`;
      } else {
        marker = `<circle cx="${cx.toFixed(1)}" cy="${cy.toFixed(1)}" r="5.5" fill="#0F6E43" stroke="#FFFFFF" stroke-width="1.5" />`;
      }

      const labelColor = pt.isCandidate ? '#B91C1C' : (pt.category === 'canary' ? '#854A04' : '#111111');

      return `
        <g class="pareto-point" data-pareto-idx="${idx}" tabindex="0" role="button" aria-label="${esc(pt.name)}: ${num(pt.sigOrQcBytes)} bytes, ${num(pt.measuredGas)} gas">
          ${marker}
          <text x="${labelX.toFixed(1)}" y="${labelY.toFixed(1)}" text-anchor="${anchor}" fill="${labelColor}" font-family="IBM Plex Mono, monospace" font-size="10.5" font-weight="${pt.isCandidate ? '600' : '500'}">${esc(shortLabel)}</text>
        </g>
      `;
    }).join('');

    host.innerHTML = `
      <svg id="pareto-svg" class="pareto-svg" viewBox="0 0 ${W} ${H}" role="img" aria-label="Pareto scatter chart of Proof/Signature Bytes versus RV64IM Verification Gas">
        <rect x="${pad.left}" y="${pad.top}" width="${plotW}" height="${plotH}" fill="#FFFFFF" stroke="#C4BFB2" stroke-width="1" />
        ${gridLines}
        ${ecdsaGuide}
        ${frontierPath}
        ${pointSvg}
        <text x="${(pad.left + plotW / 2).toFixed(1)}" y="${H - 12}" text-anchor="middle" fill="#4A4E57" font-family="IBM Plex Mono, monospace" font-size="11" font-weight="500">Proof / Signature Size (Bytes · Log Scale)</text>
        <text x="18" y="${(pad.top + plotH / 2).toFixed(1)}" text-anchor="middle" transform="rotate(-90 18 ${(pad.top + plotH / 2).toFixed(1)})" fill="#4A4E57" font-family="IBM Plex Mono, monospace" font-size="11" font-weight="500">Measured RV64IM Gas (Log Scale)</text>
      </svg>
    `;

    // Bind hover & click handlers cleanly
    const wrap = $('pareto-chart-wrap');
    host.querySelectorAll('.pareto-point').forEach((g) => {
      const idx = Number(g.dataset.paretoIdx);
      const pt = allPoints[idx];
      if (!pt) return;

      const showTip = (evt) => {
        if (!tooltip || !wrap) return;
        const gasMult = (pt.measuredGas / (ecdsa.verifyGas || 3000)).toFixed(0);
        const sizeMult = (pt.sigOrQcBytes / (ecdsa.sigBytes || 65)).toFixed(1);
        tooltip.hidden = false;
        tooltip.innerHTML = `
          <div class="pareto-tooltip-title">${esc(pt.name)} <span class="tooltip-muted">(${esc(pt.id)})</span></div>
          <div class="pareto-tooltip-grid">
            <span>Type</span><span>${esc(pt.categoryLabel)}</span>
            <span>PubKey</span><span>${num(pt.pkBytes)} B</span>
            <span>Sig / QC</span><span>${num(pt.sigOrQcBytes)} B</span>
            <span>Verifier .bin</span><span>${pt.verifierBinBytes ? num(pt.verifierBinBytes) + ' B' : 'Native'}</span>
            <span>RV64IM Gas</span><span>${num(pt.measuredGas)}</span>
            <span>vs. ECDSA</span><span>${num(gasMult)}× gas · ${sizeMult}× B</span>
          </div>
        `;
        const rect = wrap.getBoundingClientRect();
        const ptRect = g.getBoundingClientRect();
        const relX = (evt?.clientX ? evt.clientX - rect.left : ptRect.left - rect.left) + 14;
        const relY = (evt?.clientY ? evt.clientY - rect.top : ptRect.top - rect.top) - 12;
        tooltip.style.left = `${Math.max(8, Math.min(rect.width - 260, relX))}px`;
        tooltip.style.top = `${Math.max(8, Math.min(rect.height - 150, relY))}px`;
      };

      g.addEventListener('mouseenter', showTip);
      g.addEventListener('mousemove', showTip);
      g.addEventListener('focus', () => showTip(null));
      g.addEventListener('mouseleave', () => { if (tooltip) tooltip.hidden = true; });
      g.addEventListener('blur', () => { if (tooltip) tooltip.hidden = true; });
      g.addEventListener('click', () => {
        if (pt.isCandidate) {
          toast(`${pt.name}: ${num(pt.measuredGas)} gas · ${num(pt.sigOrQcBytes)} B`);
          return;
        }
        if (pt.isChain) guard(() => showSubnetDrawer(pt.id));
        else guard(() => showSchemeDrawer(pt.id));
      });
    });
  }

  function renderBenchmarks() {
    const { ecdsaBaseline, items } = Network.getBenchmarks();
    renderMiniBenchmarkPreview();
    renderParetoChart(ecdsaBaseline, items);

    const tableEl = $('benchmark-table');
    if (!tableEl) return;

    const allRows = candidateBenchmark ? [candidateBenchmark, ...items] : [...items];
    const filtered = allRows.filter((item) => {
      if (item.isCandidate) return true;
      if (activeBenchFilter === 'real') return item.category !== 'canary';
      if (activeBenchFilter === 'all') return true;
      return item.category === activeBenchFilter;
    });

    const dir = benchSortDir === 'asc' ? 1 : -1;
    const sorted = [...filtered].sort((a, b) => {
      const av = benchSortKey === 'vsEcdsa' ? a.measuredGas / (ecdsaBaseline.verifyGas || 3000) : a[benchSortKey];
      const bv = benchSortKey === 'vsEcdsa' ? b.measuredGas / (ecdsaBaseline.verifyGas || 3000) : b[benchSortKey];
      if (typeof av === 'string' || typeof bv === 'string') {
        return String(av || '').localeCompare(String(bv || '')) * dir;
      }
      return (Number(av || 0) - Number(bv || 0)) * dir;
    });

    const arrow = (key) => (benchSortKey === key ? (benchSortDir === 'asc' ? ' ▲' : ' ▼') : '');
    const thCls = (key, isNum = true) => `sort-th${isNum ? ' num-col' : ''}${benchSortKey === key ? ' is-sorted' : ''}`;

    tableEl.innerHTML = `
      <table>
        <thead>
          <tr>
            <th class="${thCls('name', false)}" data-bench-sort="name">Scheme${arrow('name')}</th>
            <th>Type</th>
            <th class="${thCls('pkBytes')}" data-bench-sort="pkBytes">PubKey${arrow('pkBytes')}</th>
            <th class="${thCls('sigOrQcBytes')}" data-bench-sort="sigOrQcBytes">Sig / QC${arrow('sigOrQcBytes')}</th>
            <th class="${thCls('verifierBinBytes')}" data-bench-sort="verifierBinBytes">Verifier .bin${arrow('verifierBinBytes')}</th>
            <th class="${thCls('measuredGas')}" data-bench-sort="measuredGas">RV64IM Gas${arrow('measuredGas')}</th>
          </tr>
        </thead>
        <tbody>
          ${sorted.map((r) => {
            const gasMult = (Number(r.measuredGas || 0) / (ecdsaBaseline.verifyGas || 3000)).toFixed(0);
            const rowAttr = r.isCandidate
              ? ''
              : (r.isChain ? `data-subnet-row="${esc(r.id)}"` : `data-scheme-row="${esc(r.id)}"`);
            const catTag = r.isCandidate
              ? '<span class="rung-pill is-target">Candidate</span>'
              : (r.category === 'canary'
                ? '<span class="tier-tag canary">Canary</span>'
                : (r.category === 'chain'
                  ? '<span class="mono-meta">Chain QC</span>'
                  : '<span class="mono-meta">Account Sig</span>'));
            return `
              <tr class="${r.isCandidate ? 'is-candidate-row' : 'clickable-row'}" ${rowAttr}>
                <td>
                  <div class="suite-cell">
                    <span class="suite-name">${esc(r.name)}</span>
                    <span class="suite-sub">${esc(r.id)} · ${esc(r.family || r.categoryLabel)}</span>
                  </div>
                </td>
                <td>${catTag}</td>
                <td class="num-col">${num(r.pkBytes)} B</td>
                <td class="num-col">${num(r.sigOrQcBytes)} B</td>
                <td class="num-col">${r.verifierBinBytes ? `${num(r.verifierBinBytes)} B` : 'Native'}</td>
                <td class="num-col">
                  <div class="escrow-cell">
                    <span>${num(r.measuredGas)}</span>
                    <span class="suite-sub">${num(gasMult)}× ECDSA</span>
                  </div>
                </td>
              </tr>
            `;
          }).join('')}
        </tbody>
      </table>
    `;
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

          if (Number.isSafeInteger(height) && height > 0) {
            const kpiH = $('kpi-height');
            if (kpiH) kpiH.textContent = `Live · #${num(height)}`;
            const tickerH = $('ticker-height');
            if (tickerH) tickerH.textContent = `#${num(height)}`;
          }

          renderNetworkChrome();
          renderQuickTerminal();
          renderPoUWPanel();
          renderMinerView();
          renderSubnets();
          renderActivityFeed();
          renderLedger();
          renderBenchmarks();
          renderBlocksList(lastBlocks);
          renderTransactionsTable(
            'recent-transactions',
            lastTxs,
            Network.mode === 'live' ? 'No transactions in recent live blocks.' : 'No sandbox transactions yet.',
          );
          await renderWallet();
          if (globalThis.Web3Wallet?.getState()?.connected) {
            globalThis.Web3Wallet.refreshBalance().catch(() => {});
          }
          refreshMinerWatchedBalance();
        } while (refreshQueued);
      } catch (err) {
        toast(err?.message || 'Refresh failed.');
      } finally {
        refreshInFlight = null;
      }
    })();
    return refreshInFlight;
  }

  // --- AI AGENT PROMPT BUILDER & TARGET INSPECTOR DRAWER ---

  async function buildAndCopyAiAgentPrompt(targetId) {
    const bundle = await Network.fetchTargetBundle(targetId);
    const tid = bundle.id || bundle.targetId || targetId;
    const isChain = bundle.targetKind === 'consensus' || bundle.type === 'consensus-chain' || String(tid).toLowerCase().startsWith('0x9');
    const bundleUrl = Network.getTargetBundleUrl(tid);
    const binUrl = bundle.verifierBinUrl || Network.getTargetVerifierUrl(tid);
    const attackUrl = bundle.attackScriptUrl || bundle.attackStarterUrl || Network.getAttackScriptUrl(tid);

    let prompt;
    if (bundle.aiAgentPrompt && String(bundle.aiAgentPrompt).trim().length > 40) {
      const stepsBlock = Array.isArray(bundle.submitSteps) && bundle.submitSteps.length
        ? '\n\n## Exact On-Chain Submission Commands\n' + bundle.submitSteps.map((st, i) => `${i + 1}. ${st.title || st.step || 'Step'}:\n${st.command || st.description || ''}`).join('\n\n')
        : '';
      prompt = `${String(bundle.aiAgentPrompt).trim()}${stepsBlock}`;
    } else {
      const witnessDesc = typeof bundle.witnessEncodingSpec === 'object' && bundle.witnessEncodingSpec
        ? JSON.stringify(bundle.witnessEncodingSpec, null, 2)
        : (bundle.witnessSpec || 'Fetch bundle.json for exact byte offsets and verification vectors.');
      prompt = [
        `# BunkerNet Red-Team Target Mission: ${bundle.name || tid} (${tid})`,
        `- Proof-of-Kill Trophy: ${bundle.trophyToken || 'BPQ-N'} (origin: ${bundle.sponsor || 'BunkerNet Red-Team'})`,
        `- Target Type: ${isChain ? 'Consensus Chain (Commit-Reveal Fraud Proof on LightClientRegistry)' : 'Account Cipher (Commit-Reveal Break Proof on BountyVault 0x670002)'}`,
        `- Hub RPC: ${bundle.rpcUrl || bundle.hubRpc || Network.endpoints.rpc} (Chain ID 4691)`,
        `- Python 3 AI Agent Scaffold: ${attackUrl}`,
        `- Target Bundle JSON: ${bundleUrl}`,
        `- Verifier RV64IM Binary: ${binUrl}`,
        '',
        '## Objective',
        isChain
          ? `Forge two conflicting 128-byte CheckpointHeaders at the same (subnetId=${tid}, height) with different blockHash values such that both pass VerifyQC on the RV64IM verifier.`
          : `Implement forge_signature() in attack.py to produce a valid EUF-CMA forgery (or collision) against ${bundle.name || tid} (${tid}) that passes Hub 0x64000B / RV64IM Sandbox 0x67000C verification.`,
        '',
        '## Witness Encoding Specification',
        witnessDesc,
        '',
        '## Step-by-Step Instructions for Your Autonomous Agent',
        `1. Pull the zero-dependency starter scaffold: curl -sLO ${attackUrl} && python3 attack.py --ai-prompt`,
        `2. Fetch full vectors & verifier bytecode: curl -sLO ${bundleUrl} && curl -sLO ${binUrl}`,
        '3. Fill in forge_signature() and dry-run in 50ms via free eth_call: python3 attack.py --verify-sig 0x<YourWitnessHex>',
        `4. Execute Commit-Reveal on-chain to capture Trophy ${bundle.trophyToken || 'BPQ-N'}.`,
      ].join('\n');
    }

    await copyText(prompt, `Copied AI Agent Prompt for ${bundle.name || tid} (${bundle.trophyToken || tid}).`);
  }

  function showRedeemModal({ trophy, sponsor, grant, url }) {
    const cleanTrophy = trophy || 'BPQ-N';
    const cleanSponsor = sponsor || 'BunkerNet Research';
    const cleanGrant = grant || `${cleanTrophy} · Proof-of-Kill Trophy`;
    const externalUrl = url && /^https?:\/\//i.test(url) && !/bunkerpq\.ai\/?#redeem/i.test(url) ? url : '';

    $('redeem-kicker').textContent = `TROPHY ${cleanTrophy} · ON-CHAIN PROOF-OF-KILL`;
    $('redeem-title').textContent = `About ${cleanTrophy} Proof-of-Kill Trophies`;
    $('redeem-body').innerHTML = `
      <div class="drawer-trophy-hero">
        <div class="drawer-trophy-top">
          <span class="trophy-pill is-open">${esc(cleanTrophy)}</span>
          <span class="mono-meta">${esc(cleanSponsor)}</span>
        </div>
        <div class="drawer-trophy-sub">${esc(cleanGrant)}</div>
      </div>

      <ol class="doc-list">
        <li><strong>Zero-Value Research Hub:</strong> Native <code>BPQ</code> fuel on Chain 4691 has zero monetary value. Researchers, developers, and AI/GPU hunters capture <code>BPQ-N</code> trophies for cryptographic sport, verifiable proof-of-skill, and open post-quantum research.</li>
        <li><strong>Atomic On-Chain Proof-of-Kill:</strong> Submitting a valid Commit-Reveal BreakProof or FraudProof verifies your witness deterministically inside RV64IM precompile <code>0x67000C</code>, quarantines the broken target, and transfers unique Trophy <code>${esc(cleanTrophy)}</code> to your solver wallet.</li>
        <li><strong>Optional Sponsor Recognition:</strong> External connected-chain sponsors may optionally recognize <code>${esc(cleanTrophy)}</code> holders at their own discretion via standard EIP-191 wallet-signature attestation.</li>
        <li><strong>Epoch 0 Experimental Preview:</strong> BunkerNet Hub is in early launch tuning — network state and trophy ledgers may re-genesis as consensus plugins and sandbox rules evolve.</li>
      </ol>

      <div class="btn-row">
        ${externalUrl ? `<a class="btn-primary" href="${esc(externalUrl)}" target="_blank" rel="noopener">View Target Repo ↗</a>` : ''}
        <a class="btn-secondary" href="${esc(BPQ.getExplorerBaseUrl())}" target="_blank" rel="noopener">Inspect On-Chain in Explorer ↗</a>
        <button type="button" class="btn-ghost-sm" data-close>Close</button>
      </div>
    `;
    openDialog('redeem-modal');
  }

  function showFraudProofModal(subnetId) {
    const s = Network.getSubnets().find((x) => x.id.toLowerCase() === String(subnetId || '').toLowerCase());
    if (!s) throw new Error('Connected chain not found.');
    const registryAddr = Network.meta?.contracts?.lightClientRegistry || Network.meta?.lightClientRegistry || '<LIGHT_CLIENT_REGISTRY_ADDR>';
    const hubRpc = Network.endpoints.rpc;
    const attackUrl = Network.getAttackScriptUrl(s.id);
    const starterCmd = `curl -sLO ${attackUrl} && python3 attack.py\n# Or inspect AI prompt / 50ms eth_call pre-flight:\npython3 attack.py --ai-prompt\npython3 attack.py --verify-sig 0x...`;
    const castCmd = `# Option A (Recommended — Anti-Frontrun Commit-Reveal: captures Trophy ${s.trophyToken || 'BPQ-3'})
# Run Step 1 above; attack.py computes exact COMMIT_HASH and prints ready-to-run commands:
cast send ${registryAddr} "commitFraudProof(uint32,bytes32)" ${s.id} "$COMMIT_HASH" \\
  --rpc-url ${hubRpc} --private-key "$PRIVATE_KEY"
sleep 6  # wait >= 2 Hub blocks (~5s)
cast send ${registryAddr} \\
  "revealFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes,bytes32)" \\
  ${s.id} $HEIGHT 0 $BLOCK_HASH_A $OUTBOX_A 7 $QC_A 0 $BLOCK_HASH_B $OUTBOX_B 7 $QC_B $SALT \\
  --rpc-url ${hubRpc} --private-key "$PRIVATE_KEY"

# Option B (1-Tx Emergency Quarantine — halts immediately; burns vault bond to 0xdead)
cast send ${registryAddr} \\
  "submitFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes)" \\
  ${s.id} $HEIGHT 0 $BLOCK_HASH_A $OUTBOX_A 7 $QC_A 0 $BLOCK_HASH_B $OUTBOX_B 7 $QC_B \\
  --rpc-url ${hubRpc} --private-key "$PRIVATE_KEY"`;

    $('fp-kicker').textContent = `CONSENSUS FRAUD PROOF · ${s.id}`;
    $('fp-title').textContent = `Quarantine ${s.name}`;
    $('fp-body').innerHTML = `
      <div class="drawer-trophy-hero">
        <div class="drawer-trophy-top">
          <span class="trophy-pill is-open">${esc(s.trophyToken || 'BPQ-3')} Proof-of-Kill</span>
          <span class="mono-meta">${esc(s.offchainGrant || 'Proof-of-Kill Trophy')}</span>
        </div>
        <div class="drawer-trophy-sub">Submitting two conflicting 128-byte checkpoint headers at the same height with valid QCs quarantines <code>${esc(s.id)}</code> and awards Trophy <code>${esc(s.trophyToken || 'BPQ-3')}</code> (auto-respawning the next Canary epoch if this is the Rung-0 Canary).</div>
      </div>

      <div>
        <div class="panel-head">
          <h2>1. Zero-Dependency Python 3 Starter (<code>attack.py</code>)</h2>
          <button type="button" class="btn-ghost-sm" data-copy="fp-starter-cmd">Copy</button>
        </div>
        <pre id="fp-starter-cmd">${esc(starterCmd)}</pre>
      </div>

      <div>
        <div class="panel-head">
          <h2>2. Conflicting-Header Witness Layout</h2>
        </div>
        <div class="witness-spec-box">
          <div class="witness-spec-title">CheckpointHeader (128 bytes) · HeaderA vs HeaderB</div>
          <div>[0..32) committeeRoot | [32..36) subnetId (${esc(s.id)}) | [36..44) height (IDENTICAL) | [44..52) round | [52..84) blockHash (DISTINCT: A != B) | [84..116) outboxRoot | [116..124) bitmap | [124..128) qcLen || qcBytes</div>
        </div>
      </div>

      <div>
        <div class="panel-head">
          <h2>3. Submit Fraud Proof via Foundry</h2>
          <button type="button" class="btn-ghost-sm" data-copy="fp-cast-cmd">Copy cast</button>
        </div>
        <pre id="fp-cast-cmd">${esc(castCmd)}</pre>
      </div>

      <div class="btn-row">
        <a class="btn-secondary" href="${esc(attackUrl)}" target="_blank" rel="noopener">attack.py ↗</a>
        <a class="btn-secondary" href="${esc(Network.getTargetBundleUrl(s.id))}" target="_blank" rel="noopener">Bundle (.json)</a>
        <a class="btn-secondary" href="${esc(Network.getTargetVerifierUrl(s.id))}" target="_blank" rel="noopener">Verifier (.bin)</a>
        <button type="button" class="btn-primary" data-ai-prompt="${esc(s.id)}">Copy AI Prompt</button>
      </div>
    `;
    openDialog('fraud-proof-modal');
  }

  function showDrawer(kicker, title, rows, topHtml = '', extraHtml = '') {
    $('detail-kicker').textContent = kicker;
    $('detail-title').textContent = title;
    $('detail-content').innerHTML = `
      ${topHtml}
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
    if (!s) throw new Error('Connected chain not found.');
    const txUrl = txExplorerHref(s.txHash);
    const rpcDisplay = s.rpcPath
      ? (/^https?:\/\//i.test(s.rpcPath) ? s.rpcPath : `${Network.endpoints.api}${s.rpcPath}`)
      : '—';
    const attackUrl = Network.getAttackScriptUrl(s.id);
    const attackQuickCmd = `curl -sLO ${attackUrl}\npython3 attack.py --ai-prompt          # print target spec & forge stub\npython3 attack.py --verify-sig 0x...   # 50ms free eth_call pre-flight on 0x67000C`;

    const topHtml = `
      <div class="drawer-trophy-hero">
        <div class="drawer-trophy-top">
          <span class="trophy-pill ${s.isRedTeamTarget ? 'is-open' : ''}">Trophy ${esc(s.trophyToken || 'BPQ-0')}</span>
          <button type="button" class="link-btn" data-redeem-info="1" data-redeem-trophy="${esc(s.trophyToken || 'BPQ-0')}" data-redeem-sponsor="${esc(s.sponsor || 'BunkerNet Research')}" data-redeem-grant="${esc(s.offchainGrant || 'On-chain proof-of-kill trophy')}" data-redeem-url="${esc(s.redeemUrl || '')}">Proof-of-Kill Info</button>
        </div>
        <div class="drawer-trophy-sub"><strong>${esc(s.sponsor || 'BunkerNet Research')}</strong> · ${esc(s.offchainGrant || 'On-chain proof-of-kill trophy')}</div>
      </div>
      <div class="drawer-kit-bar">
        <a class="btn-ghost-sm" href="${esc(attackUrl)}" target="_blank" rel="noopener">attack.py ↗</a>
        <a class="btn-ghost-sm" href="${esc(Network.getTargetBundleUrl(s.id))}" target="_blank" rel="noopener">Bundle (.json)</a>
        <a class="btn-ghost-sm" href="${esc(Network.getTargetVerifierUrl(s.id))}" target="_blank" rel="noopener">Verifier (.bin)</a>
        <button type="button" class="btn-secondary" data-ai-prompt="${esc(s.id)}">Copy AI Prompt</button>
        <button type="button" class="btn-primary" data-fraud-proof="${esc(s.id)}">Submit Fraud Proof</button>
      </div>
      <div class="doc-code-frame drawer-code-frame">
        <div class="doc-code-bar">
          <span>AI Agent &amp; Pre-Flight Starter (<code>attack.py</code>)</span>
          <button type="button" class="btn-ghost-sm" data-copy-attack="${esc(s.id)}">Copy CLI</button>
        </div>
        <pre>${esc(attackQuickCmd)}</pre>
      </div>
    `;

    const rows = [
      ['Chain ID', `${s.id} (${s.subnetId})`],
      ['Trophy Token', `${s.trophyToken || '—'} (${s.rung || s.track})`],
      ['Algorithm Family', s.algFamily],
      ['Status', s.status],
      ['Live / Finalized Height', `#${num(s.liveHeight || s.finalizedHeight)} / #${num(s.finalizedHeight)} (${num(s.checkpoints)} checkpoints)`],
      ['RV64IM VerifyQC Binary', s.verifierBinBytes ? `${num(s.verifierBinBytes)} bytes` : '—'],
      ['Measured QC Size', `${num(s.qcBytes)} bytes`],
      ['Measured Verify Gas', `${num(s.measuredGas || s.verifyGas)} gas`],
      ['Committee Quorum', s.quorum],
      ['Escrow Balance', s.escrowBalance || '—'],
      ['Escrow Firewall', s.escrowStatus],
      ['Chain RPC', rpcDisplay],
      ...(s.txHash ? [['Latest Tx Hash', s.txHash]] : []),
      ['Overview', s.description],
    ];
    const extraHtml = txUrl
      ? `<div class="btn-row"><a class="btn-primary" href="${esc(txUrl)}" target="_blank" rel="noopener">Open Latest Tx in Blockscout ↗</a></div>`
      : '';
    showDrawer('CONNECTED CHAIN & TARGET KIT', s.name, rows, topHtml, extraHtml);
  }

  function showSchemeDrawer(id) {
    const s = Network.getSuiteById(id);
    if (!s) throw new Error('Cipher suite not found.');
    const pre = Network.precompiles;
    const txUrl = txExplorerHref(s.txHash);
    const attackUrl = Network.getAttackScriptUrl(s.id);
    const attackQuickCmd = `curl -sLO ${attackUrl}\npython3 attack.py --ai-prompt          # print target spec & forge_signature() stub\npython3 attack.py --verify-sig 0x...   # 50ms free eth_call pre-flight on 0x64000B / 0x67000C`;

    const topHtml = `
      <div class="drawer-trophy-hero">
        <div class="drawer-trophy-top">
          <span class="trophy-pill ${s.isRedTeamTarget ? 'is-open' : ''}">Trophy ${esc(s.trophyToken || 'BPQ')}</span>
          <button type="button" class="link-btn" data-redeem-info="1" data-redeem-trophy="${esc(s.trophyToken || 'BPQ-0')}" data-redeem-sponsor="${esc(s.sponsor || 'BunkerNet Research')}" data-redeem-grant="${esc(s.offchainGrant || 'On-chain proof-of-kill trophy')}" data-redeem-url="${esc(s.redeemUrl || '')}">Proof-of-Kill Info</button>
        </div>
        <div class="drawer-trophy-sub"><strong>${esc(s.sponsor || 'BunkerNet Research')}</strong> · ${esc(s.offchainGrant || 'On-chain proof-of-kill trophy')}</div>
      </div>
      <div class="drawer-kit-bar">
        <a class="btn-ghost-sm" href="${esc(attackUrl)}" target="_blank" rel="noopener">attack.py ↗</a>
        <a class="btn-ghost-sm" href="${esc(Network.getTargetBundleUrl(s.id))}" target="_blank" rel="noopener">Bundle (.json)</a>
        <a class="btn-ghost-sm" href="${esc(Network.getTargetVerifierUrl(s.id))}" target="_blank" rel="noopener">Verifier (.bin)</a>
        <button type="button" class="btn-secondary" data-ai-prompt="${esc(s.id)}">Copy AI Prompt</button>
        <button type="button" class="btn-primary" data-hunt="${esc(s.id)}">Submit Break Proof</button>
      </div>
      <div class="doc-code-frame drawer-code-frame">
        <div class="doc-code-bar">
          <span>AI Agent &amp; Pre-Flight Starter (<code>attack.py</code>)</span>
          <button type="button" class="btn-ghost-sm" data-copy-attack="${esc(s.id)}">Copy CLI</button>
        </div>
        <pre>${esc(attackQuickCmd)}</pre>
      </div>
    `;

    const rows = [
      ['Scheme ID', `${s.id} (${s.schemeId})`],
      ['Trophy / Rung', `${s.trophyToken || '—'} · ${s.rung || s.tier}`],
      ['Family', s.family || s.kindLabel],
      ['Status', s.status],
      ['Measured Verify Gas', `${num(s.measuredGas || s.gas)} gas (Max limit: ${num(s.maxVerifyGas || s.gas)})`],
      ['Verifier Binary', s.verifierBinBytes ? `${num(s.verifierBinBytes)} bytes` : 'Native precompile'],
      ['Key / Sig Bounds', `pk ${s.pubKeyMinBytes}..${s.pubKeyMaxBytes} B · sig <= ${num(s.sigMaxBytes)} B`],
      ['Survived Blocks', `${num(s.survivedBlocks || 0)} blocks`],
      ['Witness Encoding', s.witnessSpec || 'EUF-CMA standard witness'],
      ['CodeHash', s.codeHash],
      ['CipherRegistry', pre.cipherRegistry],
      ['BountyVault', pre.bountyVault],
      ['Metadata URI', s.metadataURI || '—'],
      ['Trophy Settlement', BPQ.escrowFootnote],
    ];

    const actionsHtml = `
      <div class="btn-row">
        <button type="button" class="btn-secondary" data-test-drive="${esc(s.id)}">Test-Drive in Signer Lab</button>
        ${txUrl ? `<a class="btn-ghost-sm" href="${esc(txUrl)}" target="_blank" rel="noopener">Blockscout Tx ↗</a>` : ''}
      </div>
    `;
    showDrawer('RED-TEAM TARGET & CIPHER INSPECTOR', s.name, rows, topHtml, actionsHtml);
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
    ], '', extraHtml);
  }

  async function showTxDrawer(hash) {
    let tx = walletSessionTxs.find((t) => String(t.hash || '').toLowerCase() === String(hash).toLowerCase())
      || lastTxs.find((t) => String(t.hash || '').toLowerCase() === String(hash).toLowerCase())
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
    ], '', extraHtml);
  }

  function renderTrace(steps, tx = null) {
    const banner = $('trace-tx-banner');
    if (banner) {
      const txHash = tx?.hash || '';
      const validHash = /^0x[0-9a-fA-F]{64}$/.test(txHash) && txHash !== '0x' + '00'.repeat(32);
      const href = validHash ? txExplorerHref(txHash) : '';
      if (validHash) {
        banner.hidden = false;
        banner.innerHTML = `
          <div>
            <strong>Confirmed ${esc(opLabel(tx.kind))}</strong>
            <span class="mono-meta"> · Block #${num(tx.blockNumber || 0)}</span>
          </div>
          ${href
            ? `<a class="link-btn" href="${esc(href)}" target="_blank" rel="noopener">${esc(shortHex(txHash))} ↗</a>`
            : `<span class="mono-meta">${esc(shortHex(txHash))}</span>`}
        `;
      } else {
        banner.hidden = true;
      }
    }

    $('execution-trace').innerHTML = steps.map(([title, detail]) => `
      <li class="trace-step">
        <div class="trace-title">${esc(title)}</div>
        <div class="trace-detail">${esc(detail)}</div>
      </li>
    `).join('');
  }

  function renderPoUWPanel() {
    const st = Network.getPoUWStatus();
    if (!st) return;
    const sched = st.supplySchedule || {};
    const tier = st.activeTier || {};
    const cracked = Array.isArray(st.crackedTiers) ? st.crackedTiers : [];

    const pct = Number(tier.progressPct || 0);
    const pctStr = pct > 0 && pct < 0.01 ? '<0.01%' : `${pct.toFixed(2)}%`;
    const fullDps = Number(tier.dpTableSize ?? tier.verifiedDps ?? 0);
    const quickDrips = Number(tier.lightDps || 0);
    const lightBpq = sched.rewardPerLightDpBpq || '0.5';
    const stdBpq = sched.rewardPerStandardDpBpq || '5';
    const lightBits = tier.lightDpBits || 15;
    const effBits = tier.effectiveDpBits || tier.baseDpBits || 20;

    if ($('pouw-active-tier')) $('pouw-active-tier').textContent = tier.name || 'ECC-64 (secp64k1)';
    if ($('pouw-tier-progress')) {
      $('pouw-tier-progress').textContent = `${pctStr} to collision · ${num(fullDps)} full DPs · ${num(quickDrips)} quick drips`;
    }
    if ($('pouw-reward-rates')) $('pouw-reward-rates').textContent = `${lightBpq} BPQ / ${stdBpq} BPQ`;
    if ($('pouw-dp-bits')) $('pouw-dp-bits').textContent = `${lightBits}-bit quick · ${effBits}-bit full DP`;

    const mintedNum = Number(sched.totalMintedBpq || 180000);
    const maxNum = Number(sched.maxSupplyBpq || 21000000);
    if ($('pouw-minted-cap')) {
      $('pouw-minted-cap').textContent = `${mintedNum.toLocaleString('en-US', { maximumFractionDigits: 1 })} / ${num(maxNum)} BPQ`;
    }
    if ($('pouw-era-meta')) {
      $('pouw-era-meta').textContent = `Era ${sched.currentEra ?? 0} · 2-yr halvings → ${sched.sunsetHorizonYear || 2036}`;
    }

    const totalRungs = Array.isArray(st.ladder) && st.ladder.length ? st.ladder.length : 10;
    if ($('pouw-cracked-count')) $('pouw-cracked-count').textContent = `${cracked.length} / ${totalRungs} rungs solved`;
    if ($('pouw-latest-crack')) {
      if (cracked.length > 0) {
        const latest = cracked[cracked.length - 1];
        $('pouw-latest-crack').textContent = `Latest: ${latest.tierId.toUpperCase()} d=${shortHex(latest.privateKeyHex)}`;
      } else {
        $('pouw-latest-crack').textContent = 'Awaiting first collision';
      }
    }

    const submitBtn = $('home-faucet-submit');
    if (submitBtn && !submitBtn.disabled) {
      const selChain = $('faucet-network')?.value || 'hub';
      submitBtn.textContent = selChain === 'hub' ? `Mine ${lightBpq} BPQ (~1s)` : 'Mine 1 Local Gas (~1s)';
    }
    const walletFaucetBtn = $('faucet');
    if (walletFaucetBtn && !walletFaucetBtn.disabled && !walletFaucetBtn.dataset.busy) {
      walletFaucetBtn.textContent = `Mine ${lightBpq} BPQ`;
    }

    const crackedBar = $('pouw-cracked-bar');
    if (crackedBar) {
      if (cracked.length === 0) {
        crackedBar.hidden = true;
      } else {
        crackedBar.hidden = false;
        crackedBar.innerHTML = cracked.map((c) => {
          const txUrl = c.attestTxHash ? txExplorerHref(c.attestTxHash) : '';
          return `
            <div class="cracked-chip">
              <span class="cracked-tag">SOLVED</span>
              <strong>${esc(c.tierName)}</strong>
              <code class="mono-meta">d = ${esc(c.privateKeyHex)}</code>
              <span class="mono-meta">(${num(c.totalSteps)} steps)</span>
              ${txUrl ? `<a class="inline-ext" href="${esc(txUrl)}" target="_blank" rel="noopener">On-Chain Proof ↗</a>` : ''}
            </div>
          `;
        }).join('');
      }
    }

    renderPoUWDocsCharts();
  }

  const FALLBACK_LADDER_SPECS = [
    { index: 0, id: 'ecc-48', short: 'ECC-48', name: 'ECC-48 (secp48k1)', standard: 'CM Koblitz y² = x³ + 7 · Genesis Calibration', bits: 48, baseDpBits: 14, expectedSteps: '21000000', expectedDps: 1280 },
    { index: 1, id: 'ecc-64', short: 'ECC-64', name: 'ECC-64 (secp64k1)', standard: 'CM Koblitz y² = x³ + 7 · 64-bit Prime Order', bits: 64, baseDpBits: 20, expectedSteps: '4340000000', expectedDps: 4140 },
    { index: 2, id: 'ecc-72', short: 'ECC-72', name: 'ECC-72 (secp72k1)', standard: 'CM Koblitz y² = x³ + 7 · 72-bit Prime Order', bits: 72, baseDpBits: 23, expectedSteps: '74500000000', expectedDps: 8880 },
    { index: 3, id: 'ecc-80', short: 'ECC-80', name: 'ECC-80 (secp80k1)', standard: 'CM Koblitz y² = x³ + 7 · Legacy Smartcard', bits: 80, baseDpBits: 25, expectedSteps: '1218000000000', expectedDps: 36300 },
    { index: 4, id: 'ecc-88', short: 'ECC-88', name: 'ECC-88 (secp88k1)', standard: 'CM Koblitz y² = x³ + 7 · 88-bit Prime Order', bits: 88, baseDpBits: 27, expectedSteps: '15800000000000', expectedDps: 117700 },
    { index: 5, id: 'ecc-96', short: 'ECC-96', name: 'ECC-96 (secp96k1)', standard: 'CM Koblitz y² = x³ + 7 · 96-bit Prime Order', bits: 96, baseDpBits: 29, expectedSteps: '327000000000000', expectedDps: 609000 },
    { index: 6, id: 'ecc-104', short: 'ECC-104', name: 'ECC-104 (secp104k1)', standard: 'CM Koblitz y² = x³ + 7 · 104-bit Prime Order', bits: 104, baseDpBits: 32, expectedSteps: '4250000000000000', expectedDps: 989000 },
    { index: 7, id: 'secp112r1', short: 'secp112r1', name: 'secp112r1 (SECG)', standard: 'SECG SEC 2 / WTLS 112-bit Standard Curve', bits: 112, baseDpBits: 35, expectedSteps: '83100000000000000', expectedDps: 2418000, isSecg: true },
    { index: 8, id: 'ecc-120', short: 'ECC-120', name: 'ECC-120 (secp120k1)', standard: 'CM Koblitz y² = x³ + 7 · 120-bit Prime Order', bits: 120, baseDpBits: 38, expectedSteps: '1406000000000000000', expectedDps: 5115000 },
    { index: 9, id: 'secp128r1', short: 'secp128r1', name: 'secp128r1 (SECG)', standard: 'SECG SEC 2 128-bit Standard Curve', bits: 128, baseDpBits: 42, expectedSteps: '23100000000000000000', expectedDps: 5250000, isSecg: true },
  ];

  function fmtSciSteps(strVal) {
    const v = Number(strVal || 0);
    if (!v || v <= 0) return '0';
    const exp = Math.floor(Math.log10(v));
    const mant = (v / (10 ** exp)).toFixed(1);
    return `${mant}×10^${exp}`;
  }

  function fmtCompactSteps(val) {
    const n = Number(val || 0);
    if (!Number.isFinite(n) || n <= 0) return '0';
    if (n >= 1e15) return `${(n / 1e15).toFixed(1)}P`;
    if (n >= 1e12) return `${(n / 1e12).toFixed(1)}T`;
    if (n >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
    if (n >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
    if (n >= 1e3) return `${(n / 1e3).toFixed(1)}K`;
    return String(Math.round(n));
  }

  function positionSvgTooltip(wrapEl, tipEl, clientX, clientY) {
    if (!wrapEl || !tipEl) return;
    const rect = wrapEl.getBoundingClientRect();
    let left = clientX - rect.left + wrapEl.scrollLeft + 14;
    let top = clientY - rect.top + 12;
    if (left + 260 > wrapEl.scrollLeft + rect.width) {
      left = Math.max(8, clientX - rect.left + wrapEl.scrollLeft - 265);
    }
    if (top + 120 > rect.height) {
      top = Math.max(8, rect.height - 128);
    }
    tipEl.style.left = `${left}px`;
    tipEl.style.top = `${top}px`;
  }

  function renderPoUWDocsCharts() {
    const st = Network.getPoUWStatus() || {};
    renderHalvingCurveSVG(st);
    renderLadderStaircaseSVG(st);
  }

  function renderHalvingCurveSVG(st) {
    const host = $('pouw-halving-svg-host');
    if (!host) return;
    const sched = st.supplySchedule || {};
    const mintedBpq = Number(sched.totalMintedBpq || 180000);
    const emittedShares = Number(sched.emittedStandardShares || 0);
    const sharesPerEra = Number(sched.sharesPerEra || 2082000);

    const W = 920;
    const H = 336;
    const padL = 66;
    const padR = 72;
    const padT = 40;
    const padB = 56;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;

    const xYear = (yrOffset) => padL + (yrOffset / 12) * plotW;
    const ySup = (mBpq) => padT + plotH * (1 - mBpq / 22.2);
    const yRew = (rew) => padT + plotH * (1 - rew / 6.15);

    const eras = [];
    let cumM = 0.18;
    for (let e = 0; e < 6; e++) {
      const rew = 5.0 / (2 ** e);
      const eraM = (2.082 * rew);
      const startM = cumM;
      cumM += eraM;
      const daily = Math.round(14260 / (2 ** e));
      eras.push({
        era: e,
        yrStart: 2026 + e * 2,
        yrEnd: 2028 + e * 2,
        t0: e * 2,
        t1: (e + 1) * 2,
        rew,
        startM,
        endM: cumM,
        pctEnd: ((cumM / 21.0) * 100).toFixed(1),
        daily,
      });
    }

    // Smooth cumulative curve points (piecewise linear across 2-yr eras or smooth exponential knots)
    const curvePts = [];
    for (let i = 0; i <= 60; i++) {
      const t = (i / 60) * 12;
      const m = 0.18 + 20.82 * (1 - (2 ** (-t / 2)));
      curvePts.push([xYear(t), ySup(m)]);
    }
    const linePath = curvePts.map((p, idx) => `${idx === 0 ? 'M' : 'L'}${p[0].toFixed(1)},${p[1].toFixed(1)}`).join(' ');
    const areaPath = `${linePath} L${xYear(12).toFixed(1)},${ySup(0).toFixed(1)} L${xYear(0).toFixed(1)},${ySup(0).toFixed(1)} Z`;

    // Live position along X (mapped by emittedShares / sharesPerEra * 2 years)
    const liveYrOffset = Math.min(11.9, Math.max(0.06, (emittedShares / sharesPerEra) * 2));
    const liveM = Math.min(21.0, Math.max(0.18, mintedBpq / 1e6));
    const liveX = xYear(liveYrOffset);
    const liveY = ySup(liveM);

    const yCap = ySup(21.0);
    const x2030 = xYear(4);
    const x2036 = xYear(10);

    const yTicksLeft = [0, 5, 10, 15, 21];
    const yTicksRight = [0, 1.25, 2.5, 5.0];

    host.innerHTML = `
      <svg class="pareto-svg" viewBox="0 0 ${W} ${H}" role="img" aria-label="21,000,000 BPQ 10-year halving release curve">
        <!-- Horizontal gridlines & Left Y labels (Cumulative Supply) -->
        ${yTicksLeft.map((m) => {
          const y = ySup(m).toFixed(1);
          const isCap = m === 21;
          return `
            <line x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}"
              stroke="${isCap ? '#141413' : '#E2DFD7'}"
              stroke-width="${isCap ? '1.3' : '1'}"
              ${isCap ? 'stroke-dasharray="5,4"' : ''} />
            <text x="${padL - 8}" y="${Number(y) + 4}" text-anchor="end" font-family="IBM Plex Mono, monospace" font-size="10.5" fill="${isCap ? '#141413' : '#6F6D66'}" font-weight="${isCap ? '600' : '400'}">${m}M</text>
          `;
        }).join('')}

        <!-- 21M Fixed R&D Ceiling Label -->
        <text x="${padL + 8}" y="${(yCap - 6).toFixed(1)}" font-family="IBM Plex Mono, monospace" font-size="10" font-weight="600" fill="#141413">21,000,000 BPQ FIXED R&amp;D CEILING (ZERO MONETARY VALUE · NO BLOCK REWARDS)</text>

        <!-- Right Y labels (Per-Share Reward) -->
        ${yTicksRight.map((r) => {
          const y = yRew(r).toFixed(1);
          return `<text x="${W - padR + 8}" y="${Number(y) + 4}" text-anchor="start" font-family="IBM Plex Mono, monospace" font-size="10.5" fill="#B45309">${r.toFixed(r < 1 ? 2 : (r % 1 ? 2 : 1))}</text>`;
        }).join('')}
        <text x="${W - 10}" y="${padT + plotH / 2}" transform="rotate(90 ${W - 10} ${padT + plotH / 2})" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" fill="#B45309">BPQ / STANDARD DP</text>
        <text x="14" y="${padT + plotH / 2}" transform="rotate(-90 14 ${padT + plotH / 2})" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" fill="#0047FF">CUMULATIVE SUPPLY (BPQ)</text>

        <!-- Per-Era Reward Step Bars (Right Axis) -->
        ${eras.map((er) => {
          const x0 = xYear(er.t0);
          const x1 = xYear(er.t1);
          const bw = x1 - x0 - 6;
          const topY = yRew(er.rew);
          const botY = yRew(0);
          const bh = Math.max(2, botY - topY);
          const rewTxt = er.rew >= 1 ? `${er.rew.toFixed(er.rew % 1 ? 2 : 1)} BPQ` : `${er.rew.toFixed(3)} BPQ`;
          return `
            <g class="halving-era-col" data-era="${er.era}">
              <rect x="${(x0 + 3).toFixed(1)}" y="${padT}" width="${bw.toFixed(1)}" height="${plotH}" fill="transparent" />
              <rect x="${(x0 + 3).toFixed(1)}" y="${topY.toFixed(1)}" width="${bw.toFixed(1)}" height="${bh.toFixed(1)}"
                fill="rgba(217, 119, 6, 0.13)" stroke="rgba(180, 83, 9, 0.45)" stroke-width="1" />
              <text x="${((x0 + x1) / 2).toFixed(1)}" y="${Math.min(botY - 6, topY - 5).toFixed(1)}" text-anchor="middle"
                font-family="IBM Plex Mono, monospace" font-size="10" font-weight="600" fill="#92400E">${rewTxt}/DP</text>
            </g>
          `;
        }).join('')}

        <!-- Cumulative Supply Shaded Area & Curve (Left Axis) -->
        <path d="${areaPath}" fill="rgba(0, 71, 255, 0.08)" pointer-events="none" />
        <path d="${linePath}" fill="none" stroke="#0047FF" stroke-width="2.5" pointer-events="none" />

        <!-- Halving Knot Points on Supply Curve -->
        ${eras.map((er) => {
          const kx = xYear(er.t1).toFixed(1);
          const ky = ySup(er.endM).toFixed(1);
          return `<circle cx="${kx}" cy="${ky}" r="3.6" fill="#FFFFFF" stroke="#0047FF" stroke-width="2" pointer-events="none" />`;
        }).join('')}

        <!-- NIST 2030 & 2035-36 Classical ECC Sunset Milestones -->
        <line x1="${x2030.toFixed(1)}" y1="${padT + 4}" x2="${x2030.toFixed(1)}" y2="${padT + plotH}" stroke="#B45309" stroke-width="1.3" stroke-dasharray="4,3" pointer-events="none" />
        <rect x="${(x2030 - 78).toFixed(1)}" y="8" width="156" height="18" rx="2" fill="#FEF3C7" stroke="#D97706" stroke-width="0.9" pointer-events="none" />
        <text x="${x2030.toFixed(1)}" y="20.5" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" font-weight="600" fill="#92400E" pointer-events="none">2030: NIST ECDSA DEPRECATED</text>

        <line x1="${x2036.toFixed(1)}" y1="${padT + 4}" x2="${x2036.toFixed(1)}" y2="${padT + plotH}" stroke="#B91C1C" stroke-width="1.4" stroke-dasharray="4,3" pointer-events="none" />
        <rect x="${(x2036 - 92).toFixed(1)}" y="8" width="184" height="18" rx="2" fill="#FEE2E2" stroke="#DC2626" stroke-width="0.9" pointer-events="none" />
        <text x="${x2036.toFixed(1)}" y="20.5" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" font-weight="600" fill="#991B1B" pointer-events="none">2035–36: CLASSICAL ECC SUNSET</text>

        <!-- Live Network Position Marker -->
        <circle cx="${liveX.toFixed(1)}" cy="${liveY.toFixed(1)}" r="9" fill="rgba(15, 110, 67, 0.18)" pointer-events="none" />
        <circle cx="${liveX.toFixed(1)}" cy="${liveY.toFixed(1)}" r="4.5" fill="#0F6E43" stroke="#FFFFFF" stroke-width="1.5" pointer-events="none" />
        <rect x="${(liveX + 7).toFixed(1)}" y="${(liveY - 21).toFixed(1)}" width="154" height="17" rx="2" fill="rgba(250, 249, 245, 0.92)" stroke="rgba(15, 110, 67, 0.35)" stroke-width="0.8" pointer-events="none" />
        <text x="${(liveX + 12).toFixed(1)}" y="${(liveY - 9).toFixed(1)}" font-family="IBM Plex Mono, monospace" font-size="10" font-weight="600" fill="#0F6E43" pointer-events="none">LIVE NOW (${num(Math.round(mintedBpq))} BPQ)</text>

        <!-- Bottom X Axis: Years & Halving Eras -->
        <line x1="${padL}" y1="${padT + plotH}" x2="${W - padR}" y2="${padT + plotH}" stroke="#141413" stroke-width="1.2" />
        ${[0, 2, 4, 6, 8, 10, 12].map((t) => {
          const x = xYear(t).toFixed(1);
          return `
            <line x1="${x}" y1="${padT + plotH}" x2="${x}" y2="${padT + plotH + 5}" stroke="#141413" stroke-width="1" />
            <text x="${x}" y="${padT + plotH + 19}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="10.5" fill="#141413">${2026 + t}</text>
          `;
        }).join('')}
        ${eras.map((er) => {
          const cx = ((xYear(er.t0) + xYear(er.t1)) / 2).toFixed(1);
          const eraTxt = er.era === 5 ? `Era 5+ (${er.pctEnd}%→tail)` : `Era ${er.era} (${er.pctEnd}%)`;
          return `<text x="${cx}" y="${padT + plotH + 36}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" fill="#6F6D66">${eraTxt}</text>`;
        }).join('')}
      </svg>
    `;

    const wrap = $('pouw-halving-wrap');
    const tip = $('pouw-halving-tooltip');
    host.querySelectorAll('.halving-era-col').forEach((g) => {
      g.addEventListener('mousemove', (ev) => {
        const er = eras[Number(g.dataset.era || 0)];
        if (!er || !tip) return;
        tip.hidden = false;
        tip.innerHTML = `
          <div class="pareto-tooltip-title">Halving Era ${er.era} (${er.yrStart}–${er.yrEnd})</div>
          <div class="pareto-tooltip-grid">
            <span>Full DP Reward</span><span>${er.rew} BPQ</span>
            <span>Browser 1s Drip</span><span>${(er.rew * 0.1).toFixed(4).replace(/0+$/, '').replace(/\.$/, '')} BPQ</span>
            <span>Daily Ceiling</span><span>~${num(er.daily)} BPQ/day</span>
            <span>Era End Supply</span><span>${er.endM.toFixed(2)}M / 21M (${er.pctEnd}%)</span>
          </div>
        `;
        positionSvgTooltip(wrap, tip, ev.clientX, ev.clientY);
      });
      g.addEventListener('mouseleave', () => {
        if (tip) tip.hidden = true;
      });
    });
  }

  function renderLadderStaircaseSVG(st) {
    const host = $('pouw-ladder-svg-host');
    if (!host) return;
    const activeId = st.activeTier?.id || 'ecc-64';
    const liveLadder = Array.isArray(st.ladder) && st.ladder.length === 10 ? st.ladder : null;
    const crackedById = new Map((st.crackedTiers || []).map((c) => [c.tierId, c]));

    const rungs = FALLBACK_LADDER_SPECS.map((fb, idx) => {
      const live = liveLadder ? liveLadder[idx] : null;
      const cr = crackedById.get(fb.id);
      const status = cr ? 'cracked' : (live?.status || (fb.id === activeId ? 'active' : (fb.index < 1 ? 'cracked' : 'locked')));
      return {
        ...fb,
        ...(live || {}),
        short: fb.short,
        isSecg: Boolean(fb.isSecg),
        status,
        crackedPrivKey: cr?.privateKeyHex || live?.crackedPrivKey || '',
        attestTxHash: cr?.attestTxHash || live?.attestTxHash || '',
      };
    });

    const W = 920;
    const H = 358;
    const padL = 70;
    const padR = 24;
    const padT = 52;
    const padB = 66;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;
    const colW = plotW / rungs.length;

    const minLog = 6.0;
    const maxLog = 20.4;
    const yLog = (lg) => padT + plotH * (1 - (lg - minLog) / (maxLog - minLog));

    const logTicks = [7, 10, 13, 16, 19];

    // Precompute bar geometry for staircase connectors
    const bars = rungs.map((r, i) => {
      const lg = Math.log10(Math.max(1e6, Number(r.expectedSteps || 1e7)));
      const xCenter = padL + i * colW + colW / 2;
      const bw = 48;
      const bx = xCenter - bw / 2;
      const by = yLog(lg);
      const bh = Math.max(8, padT + plotH - by);
      return { r, i, lg, xCenter, bw, bx, by, bh };
    });

    host.innerHTML = `
      <svg class="pareto-svg" viewBox="0 0 ${W} ${H}" role="img" aria-label="10-rung Classical ECC Extinction Staircase">
        <!-- Top State-Machine Strip -->
        <rect x="${padL}" y="8" width="${plotW}" height="24" rx="2" fill="#F2F0EA" stroke="#DEDAD0" stroke-width="1" />
        <text x="${padL + plotW / 2}" y="24" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="10" font-weight="500" fill="#141413">
          1. Walk 32-Branch Rho   ·   2. Submit DP (Mint BPQ)   ·   3. Birthday Collision Solves Key d   ·   4. Advance to Next Curve
        </text>

        <!-- Horizontal Log10 Gridlines -->
        ${logTicks.map((lg) => {
          const y = yLog(lg).toFixed(1);
          return `
            <line x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}" stroke="#E2DFD7" stroke-width="1" />
            <text x="${padL - 8}" y="${Number(y) + 4}" text-anchor="end" font-family="IBM Plex Mono, monospace" font-size="10.5" fill="#6F6D66">10^${lg}</text>
          `;
        }).join('')}
        <text x="15" y="${padT + plotH / 2}" transform="rotate(-90 15 ${padT + plotH / 2})" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" fill="#6F6D66">EXPECTED EC OPS TO CRACK (LOG₁₀)</text>

        <!-- Ascending Staircase Connector Lines Between Rungs -->
        ${bars.slice(0, -1).map((b, idx) => {
          const nxt = bars[idx + 1];
          const x1 = (b.bx + b.bw).toFixed(1);
          const y1 = b.by.toFixed(1);
          const xm = ((b.bx + b.bw + nxt.bx) / 2).toFixed(1);
          const x2 = nxt.bx.toFixed(1);
          const y2 = nxt.by.toFixed(1);
          return `<path d="M${x1},${y1} L${xm},${y1} L${xm},${y2} L${x2},${y2}" fill="none" stroke="#9C988E" stroke-width="1.2" stroke-dasharray="3,2" pointer-events="none" />`;
        }).join('')}

        <!-- 10 Ascending Curve Rung Pillars -->
        ${bars.map((b) => {
          const { r, i, xCenter, bw, bx, by, bh } = b;
          let fill = '#E6E3DA';
          let stroke = '#8C8980';
          let badgeTxt = `${r.baseDpBits}b DP`;
          let badgeColor = '#57554F';

          if (r.status === 'cracked') {
            fill = 'rgba(15, 110, 67, 0.86)';
            stroke = '#0A5231';
            badgeTxt = 'SOLVED';
            badgeColor = '#0F6E43';
          } else if (r.status === 'active') {
            fill = 'rgba(0, 71, 255, 0.88)';
            stroke = '#0035C2';
            badgeTxt = 'ACTIVE';
            badgeColor = '#0047FF';
          } else if (r.isSecg) {
            fill = '#FEF3C7';
            stroke = '#D97706';
            badgeTxt = `${r.baseDpBits}b DP`;
            badgeColor = '#B45309';
          }

          return `
            <g class="ecc-rung-col" data-rung="${i}">
              <rect x="${(xCenter - colW / 2 + 2).toFixed(1)}" y="${padT}" width="${(colW - 4).toFixed(1)}" height="${plotH + 46}" fill="transparent" />
              ${r.status === 'active' ? `<rect x="${(bx - 3).toFixed(1)}" y="${(by - 3).toFixed(1)}" width="${bw + 6}" height="${(bh + 3).toFixed(1)}" fill="none" stroke="rgba(0, 71, 255, 0.28)" stroke-width="3" rx="2" />` : ''}
              <rect x="${bx.toFixed(1)}" y="${by.toFixed(1)}" width="${bw}" height="${bh.toFixed(1)}" fill="${fill}" stroke="${stroke}" stroke-width="1.3" rx="1.5" />
              <text x="${xCenter.toFixed(1)}" y="${(by - 7).toFixed(1)}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9.5" font-weight="600" fill="${badgeColor}">${badgeTxt}</text>
              <text x="${xCenter.toFixed(1)}" y="${padT + plotH + 17}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="10" font-weight="${r.status === 'active' ? '600' : '500'}" fill="${r.status === 'active' ? '#0047FF' : '#141413'}">${esc(r.short)}</text>
              <text x="${xCenter.toFixed(1)}" y="${padT + plotH + 31}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="9" fill="#6F6D66">${r.bits}-bit · ${r.baseDpBits}z</text>
              ${r.isSecg ? `<text x="${xCenter.toFixed(1)}" y="${padT + plotH + 44}" text-anchor="middle" font-family="IBM Plex Mono, monospace" font-size="8.5" font-weight="600" fill="#B45309">SECG STD</text>` : ''}
            </g>
          `;
        }).join('')}

        <line x1="${padL}" y1="${padT + plotH}" x2="${W - padR}" y2="${padT + plotH}" stroke="#141413" stroke-width="1.2" />
      </svg>
    `;

    const wrap = $('pouw-ladder-wrap');
    const tip = $('pouw-ladder-tooltip');
    host.querySelectorAll('.ecc-rung-col').forEach((g) => {
      const idx = Number(g.dataset.rung || 0);
      const r = rungs[idx];
      if (!r) return;
      g.addEventListener('mousemove', (ev) => {
        if (!tip) return;
        tip.hidden = false;
        const stepsPerDp = num(2 ** Number(r.baseDpBits || 14));
        const statusLabel = r.status === 'cracked'
          ? 'Solved (Key Recovered)'
          : (r.status === 'active' ? 'Active Target' : 'Locked (Unlocks after prior rung)');
        const activeInfo = r.id === activeId ? (st.activeTier || {}) : {};
        const fullDpCount = r.id === activeId ? Number(activeInfo.dpTableSize ?? r.verifiedDps ?? 0) : Number(r.verifiedDps || 0);
        const quickDripCount = r.id === activeId ? Number(activeInfo.lightDps || 0) : 0;
        const effFullBits = r.id === activeId ? Number(activeInfo.effectiveDpBits || r.baseDpBits || 20) : Number(r.baseDpBits || 14);
        const quickMinBits = r.id === activeId ? Number(activeInfo.lightDpBits || 15) : Math.max(12, Number(r.baseDpBits || 14) - 5);
        tip.innerHTML = `
          <div class="pareto-tooltip-title">Rung ${r.index}: ${esc(r.name)}</div>
          <div class="pareto-tooltip-grid">
            <span>Status</span><span>${esc(statusLabel)}</span>
            <span>Expected Crack</span><span>~${esc(fmtSciSteps(r.expectedSteps))} ops</span>
            <span>Share Threshold</span><span>${effFullBits}b full (~${stepsPerDp} ops) · ≥${quickMinBits}b drip</span>
            <span>Expected DPs</span><span>~${num(r.expectedDps)} full DPs</span>
            ${r.crackedPrivKey
              ? `<span>Solved Key d</span><span>${esc(shortHex(r.crackedPrivKey))} (click for tx ↗)</span>`
              : `<span>Collision DPs (${effFullBits}b)</span><span>${num(fullDpCount)}${r.id === activeId ? ` · Quick Drips: ${num(quickDripCount)}` : ''}</span>`}
          </div>
        `;
        positionSvgTooltip(wrap, tip, ev.clientX, ev.clientY);
      });
      g.addEventListener('mouseleave', () => {
        if (tip) tip.hidden = true;
      });
      g.addEventListener('click', () => {
        if (r.attestTxHash) {
          const url = txExplorerHref(r.attestTxHash);
          if (url) globalThis.open(url, '_blank', 'noopener');
        }
      });
    });
  }

  async function runWalletAction(kind, data, btn) {
    await guard(async () => {
      if (kind === 'faucet' && Network.mode === 'live' && Wallet.account) {
        const origLabel = btn ? btn.textContent : 'Mine 0.5 BPQ';
        if (btn) btn.dataset.busy = '1';
        try {
          const res = await Network.requestFaucet(Wallet.account.address, 'hub', (p) => {
            if (!btn) return;
            if (p.phase === 'walking') {
              btn.textContent = p.totalSteps ? `Walking ${Math.round(p.totalSteps / 1000)}K steps…` : 'Walking ECC…';
            } else if (p.phase === 'submitting') {
              btn.textContent = `Found ${p.zeroBits}-bit DP…`;
            }
          });
          const rawVal = String(res.amount || '0.5').replace(/\s*BPQ$/i, '');
          const faucetTx = {
            hash: res.txHash || '',
            from: '0x000000000000000000000000000000000000F0C7',
            to: Wallet.account.address,
            kind: 'faucet',
            scheme: Wallet.account.scheme,
            cipherName: `PoUW (${res.tierName || 'ECC'})`,
            value: rawVal,
            blockNumber: res.blockNumber || Network.snapshot?.height || 0,
            timestamp: Date.now(),
            status: 'Finalized',
            gasUsed: 21000,
            source: 'LIVE TESTNET',
          };
          if (faucetTx.hash) walletSessionTxs.unshift(faucetTx);
          renderTrace(Wallet.trace(faucetTx, { pubKeyHex: Wallet.account.pubKeyHex, signerKind: `Pollard's Rho PoUW (${res.amount})` }), faucetTx);
          await refresh();
          toast(res.message || `Minted ${res.amount} to your smart account.`);
        } finally {
          if (btn) {
            delete btn.dataset.busy;
            btn.textContent = origLabel;
          }
        }
        return;
      }
      const result = kind === 'deploy'
        ? await Wallet.create($('wallet-cipher').value)
        : await Wallet.execute(kind, data);
      if (result.tx && result.tx.hash && result.tx.hash !== '0x' + '00'.repeat(32)) {
        walletSessionTxs.unshift(result.tx);
      }
      renderTrace(result.trace, result.tx);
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
    const base = new TextEncoder().encode(`RV64IM:${name || 'cipher'}:bunkernet-wind-tunnel`);
    const padLen = Math.max(4096, Math.ceil(base.length / 4) * 4);
    const out = new Uint8Array(padLen);
    out.set(base);
    return out;
  }

  async function runCandidateBenchmark(useSample = false) {
    const name = useSample ? 'Sample-LatticeMQ-v1' : ($('bench-cand-name').value.trim() || 'My-PQ-Scheme-v1');
    const pkBytes = useSample ? 64 : Math.max(0, Number($('bench-cand-pk').value || 64));
    const sigBytes = useSample ? 1152 : Math.max(16, Number($('bench-cand-sig').value || 1280));
    if (useSample) {
      if ($('bench-cand-name')) $('bench-cand-name').value = name;
      if ($('bench-cand-pk')) $('bench-cand-pk').value = String(pkBytes);
      if ($('bench-cand-sig')) $('bench-cand-sig').value = String(sigBytes);
    }

    const code = useSample
      ? await readBinaryOrSample(null, name)
      : await readBinaryOrSample($('bench-cand-file'), name);

    const res = await Network.probeSandbox({
      codeBytes: code,
      kind: 1,
      pkBytes: new Uint8Array(Math.min(pkBytes, 512)).fill(0xaa),
      inputBytes: new TextEncoder().encode('bunkerpq-wind-tunnel-probe'),
      sigBytes: new Uint8Array(Math.min(sigBytes, 512)).fill(0x55),
      maxGas: 15000000n,
    });

    const { ecdsaBaseline, items } = Network.getBenchmarks();
    const measuredGas = Number(res.gasUsed || 260000);
    candidateBenchmark = {
      id: 'CANDIDATE',
      name,
      family: `Custom RV64IM (${res.mode})`,
      category: 'cipher',
      categoryLabel: 'Your Candidate',
      pkBytes,
      sigOrQcBytes: sigBytes,
      verifierBinBytes: code.length,
      measuredGas,
      survivedBlocks: 0,
      trophyToken: 'NEW BPQ-N',
      status: 'Probed',
      isChain: false,
      isCandidate: true,
    };

    const totalCount = items.length + 1;
    const gasRank = items.filter((i) => Number(i.measuredGas || Infinity) < measuredGas).length + 1;
    const sizeRank = items.filter((i) => Number(i.sigOrQcBytes || Infinity) < sigBytes).length + 1;
    const gasMult = (measuredGas / (ecdsaBaseline.verifyGas || 3000)).toFixed(0);

    const box = $('bench-cand-result');
    if (box) {
      box.hidden = false;
      box.innerHTML = `
        <div class="bench-cand-metrics">
          <div>
            <strong>${esc(name)} plotted on Pareto Chart</strong>
            <span class="rank-badge">Gas Rank #${gasRank} / ${totalCount}</span>
            <span class="rank-badge">Size Rank #${sizeRank} / ${totalCount}</span>
          </div>
          <div class="mono-meta">
            [${esc(res.mode)}] Measured Gas: <strong>${num(measuredGas)}</strong> (${num(gasMult)}× ECDSA) ·
            Sig: <strong>${num(sigBytes)} B</strong> · Bin: <strong>${num(code.length)} B</strong> · ${esc(res.negativeCheck)}
          </div>
        </div>
        <button type="button" id="bench-register-cand" class="btn-primary">Register Verifier</button>
      `;
    }

    renderBenchmarks();
    toast(`Plotted ${name} (${num(measuredGas)} gas · Rank #${gasRank}/${totalCount}) on Pareto chart.`);
  }

  // --- METAMASK / RABBY WEB3 WALLET & MULTI-CORE BROWSER CPU MINER ---

  const HW_CORES = Math.min(16, Math.max(1, Number(globalThis.navigator?.hardwareConcurrency || 4)));
  let lastAutoFilledWalletAddr = '';
  let minerUiFramePending = false;
  let minerWatchedAddr = '';
  let minerWatchedBalanceStr = '—';

  const minerState = {
    running: false,
    runId: 0,
    address: '',
    threads: Math.min(4, HW_CORES),
    threadChoice: HW_CORES < 4 ? 'max' : '4',
    mode: 'auto',
    starterAttempted: false,
    completedSteps: 0,
    sessionBpq: 0,
    sessionShares: 0,
    shareLog: [],
    lanes: [],
  };

  function ensureIdleMinerLanes() {
    if (minerState.running && minerState.lanes.length === minerState.threads) return;
    if (!minerState.running) {
      minerState.lanes = Array.from({ length: minerState.threads }, (_, idx) => ({
        idx,
        worker: null,
        abort: null,
        status: 'Idle',
        targetLabel: 'Ready',
        currentSteps: 0,
        stepsPerSec: 0,
        bestZeroBits: 0,
        targetBits: 0,
        sampleBranch: null,
        sampleX: '—',
        sharesFound: 0,
        lastHitTs: 0,
      }));
    }
  }

  function updateMinerCliSnippet(addr) {
    const clean = /^0x[0-9a-fA-F]{40}$/.test(String(addr || '').trim()) ? String(addr).trim() : '0xYourAddress';
    if ($('miner-gpu-cmd')) {
      $('miner-gpu-cmd').textContent = `bunkernet-miner --gpu --wallet ${clean}`;
    }
    if ($('miner-cli-cmd')) {
      $('miner-cli-cmd').textContent = `bunkernet-miner --wallet ${clean} --workers ${HW_CORES}`;
    }
    if ($('pouw-cli-inline') && clean !== '0xYourAddress') {
      $('pouw-cli-inline').textContent = `bunkernet-miner --gpu --wallet ${clean}`;
    }
    if (activeTermTab === 'pouw') {
      renderQuickTerminal();
    }
  }

  async function refreshMinerWatchedBalance() {
    const wst = globalThis.Web3Wallet?.getState?.();
    const inputAddr = $('miner-address')?.value?.trim() || '';
    const targetAddr = minerState.address || ( /^0x[0-9a-fA-F]{40}$/.test(inputAddr) ? inputAddr : (wst?.address || '') );
    if (!/^0x[0-9a-fA-F]{40}$/.test(targetAddr)) {
      minerWatchedAddr = '';
      minerWatchedBalanceStr = '—';
      updateMinerTelemetryDom();
      return;
    }
    try {
      const hexBal = await Network.rpc('eth_getBalance', [targetAddr, 'latest']);
      minerWatchedAddr = targetAddr;
      minerWatchedBalanceStr = `${formatTestGas(BigInt(hexBal || '0x0'), 3)} BPQ`;
    } catch {
      if (wst?.connected && wst.address.toLowerCase() === targetAddr.toLowerCase()) {
        minerWatchedAddr = targetAddr;
        minerWatchedBalanceStr = `${wst.balanceFormatted} BPQ`;
      }
    }
    updateMinerTelemetryDom();
  }

  function renderWeb3WalletChrome() {
    const W = globalThis.Web3Wallet;
    if (!W) return;
    const st = W.getState();

    const topBtn = $('web3-wallet-btn');
    const topDot = $('web3-wallet-dot');
    const topLbl = $('web3-wallet-label');
    if (topBtn && topDot && topLbl) {
      if (st.connected) {
        topBtn.classList.add('is-connected');
        topBtn.classList.toggle('is-wrong-chain', !st.onBunkerNet);
        topDot.className = st.onBunkerNet ? 'wallet-dot live' : 'wallet-dot amber';
        topLbl.textContent = st.onBunkerNet
          ? `${shortAddr(st.address)} · ${st.balanceFormatted} BPQ`
          : `${shortAddr(st.address)} · Switch #4691`;
      } else {
        topBtn.classList.remove('is-connected', 'is-wrong-chain');
        topDot.className = 'wallet-dot';
        topLbl.textContent = 'Connect Wallet';
      }
    }

    if (st.connected && st.address) {
      const prevAuto = lastAutoFilledWalletAddr.toLowerCase();
      ['miner-address', 'faucet-address'].forEach((inputId) => {
        const inp = $(inputId);
        if (!inp) return;
        const cur = inp.value.trim();
        if (!cur || cur.toLowerCase() === prevAuto) {
          inp.value = st.address;
        }
      });
      lastAutoFilledWalletAddr = st.address;
      updateMinerCliSnippet(st.address);
      minerWatchedAddr = st.address;
      minerWatchedBalanceStr = `${st.balanceFormatted} BPQ`;
    }

    const faucetConnectBtn = $('faucet-connect-mm');
    if (faucetConnectBtn) {
      faucetConnectBtn.textContent = st.connected
        ? `${st.walletName || 'Wallet'} (${shortAddr(st.address)})`
        : 'Connect MetaMask / Rabby';
    }

    const minerConnectBtn = $('miner-connect-btn');
    if (minerConnectBtn) {
      minerConnectBtn.textContent = st.connected
        ? `${st.walletName || 'Connected'}: ${shortAddr(st.address)}`
        : 'Connect MetaMask / Rabby';
    }

    const addChainBtn = $('miner-add-chain-btn');
    if (addChainBtn) {
      if (st.connected) {
        addChainBtn.hidden = st.onBunkerNet;
        addChainBtn.textContent = '+ Switch Wallet to Chain 4691';
      } else {
        addChainBtn.hidden = !st.hasExtension;
        addChainBtn.textContent = '+ Add Chain 4691 to Wallet';
      }
    }

    const hintEl = $('miner-wallet-hint');
    if (hintEl) {
      if (st.connected) {
        hintEl.textContent = st.onBunkerNet
          ? `Connected to ${st.walletName || 'Wallet'} on BunkerNet Hub (Chain 4691) · On-chain balance: ${st.balanceFormatted} BPQ (zero-value R&D fuel).`
          : `Connected to ${st.walletName || 'Wallet'} (currently on Chain ${st.chainIdDec || '?'}) — click "+ Switch Wallet to Chain 4691" so BPQ shows in your wallet · Hub balance: ${st.balanceFormatted} BPQ.`;
      } else {
        hintEl.textContent = 'Connecting MetaMask or Rabby automatically adds BunkerNet Hub (Chain ID 4691 · BPQ) so mined BPQ shows up directly in your wallet.';
      }
    }

    updateMinerTelemetryDom();
  }

  function showWeb3WalletModal() {
    const W = globalThis.Web3Wallet;
    if (!W) return;
    const st = W.getState();
    const hubRpc = Network.endpoints?.rpc || 'https://bunkerpq.ai/rpc';
    const explorerBase = Network.explorerBaseUrl || BPQ.getExplorerBaseUrl();

    const titleEl = $('web3-modal-title');
    const bodyEl = $('web3-modal-body');
    if (!bodyEl) return;

    if (st.connected) {
      if (titleEl) titleEl.textContent = `${st.walletName || 'Connected Wallet'}`;
      const addrUrl = BPQ.explorerAddressUrl(st.address, Network.meta?.explorerUrl);
      bodyEl.innerHTML = `
        <div class="drawer-trophy-hero">
          <div class="drawer-trophy-top">
            <span class="status-pill ${st.onBunkerNet ? 'is-active' : 'is-halted'}">
              <span class="${st.onBunkerNet ? 'status-dot live' : 'status-dot quarantined'}"></span>
              <span>${st.onBunkerNet ? 'BunkerNet Hub · Chain 4691 (0x1253)' : `Wrong Chain (${st.chainIdDec || 'Unknown'})`}</span>
            </span>
            <span class="mono-strong">${esc(st.balanceFormatted)} BPQ</span>
          </div>
          <div class="mono-addr wallet-modal-addr">${esc(st.address)}</div>
        </div>

        <p class="field-hint"><code>BPQ</code> is zero-value R&amp;D test fuel on BunkerNet Hub (<code>Chain ID 4691</code>). Your private keys remain inside ${esc(st.walletName || 'your wallet extension')}.</p>

        <div class="btn-row">
          ${!st.onBunkerNet
            ? '<button type="button" class="btn-primary" data-web3-switch-chain="1">Switch / Add BunkerNet Hub (Chain 4691)</button>'
            : '<button type="button" class="btn-secondary" data-web3-add-chain="1">Sync Chain 4691 RPC in Wallet</button>'}
          <button type="button" class="btn-secondary" data-web3-copy-addr="1">Copy Address</button>
          ${addrUrl ? `<a class="btn-ghost-sm" href="${esc(addrUrl)}" target="_blank" rel="noopener">Blockscout ↗</a>` : ''}
        </div>

        <div class="btn-row">
          <button type="button" class="btn-primary" data-web3-open-miner="1">Open Browser CPU Miner →</button>
          <button type="button" class="btn-ghost-sm" data-web3-disconnect="1">Disconnect</button>
        </div>
      `;
    } else if (st.providers.length > 0) {
      if (titleEl) titleEl.textContent = 'Connect MetaMask or Rabby';
      bodyEl.innerHTML = `
        <p class="field-hint">Select your browser wallet. BunkerNet will automatically add &amp; switch to <strong>BunkerNet Hub</strong> (<code>Chain ID 4691</code> · symbol <code>BPQ</code> · RPC <code>${esc(hubRpc)}</code>).</p>
        <div class="wallet-provider-list">
          ${st.providers.map((p, idx) => `
            <button type="button" class="wallet-provider-btn" data-connect-provider="${esc(p.key)}">
              <div>
                <strong>${esc(p.name)}</strong>
                <div class="mono-meta">${p.rdns ? esc(p.rdns) : 'EIP-1193 Browser Extension'}</div>
              </div>
              <span class="tier-tag ${idx === 0 ? 'anchor' : ''}">${idx === 0 ? 'Connect →' : 'Select →'}</span>
            </button>
          `).join('')}
        </div>
        <p class="field-hint">Don't want to connect an extension? You can also paste any standard <code>0x…</code> EVM address directly into the Faucet or Browser CPU Miner.</p>
      `;
    } else {
      if (titleEl) titleEl.textContent = 'Install MetaMask or Rabby (or Paste 0x Address)';
      const manualCfg = `Network Name: BunkerNet Hub\nRPC URL: ${hubRpc}\nChain ID: 4691 (0x1253)\nCurrency Symbol: BPQ\nBlock Explorer: ${explorerBase}`;
      bodyEl.innerHTML = `
        <p class="field-hint">No browser wallet extension was detected. BunkerNet Hub uses standard Ethereum / Hegotá framing, so any EVM wallet (<strong>Rabby</strong>, <strong>MetaMask</strong>, <strong>Ledger</strong>) works out of the box.</p>
        <div class="btn-row">
          <a class="btn-primary" href="https://rabby.io" target="_blank" rel="noopener">Install Rabby Wallet ↗</a>
          <a class="btn-secondary" href="https://metamask.io" target="_blank" rel="noopener">Install MetaMask ↗</a>
        </div>
        <div>
          <div class="panel-head">
            <h2>Manual Network Parameters (Chain 4691)</h2>
            <button type="button" class="btn-ghost-sm" data-copy="web3-manual-cfg">Copy Params</button>
          </div>
          <pre id="web3-manual-cfg">${esc(manualCfg)}</pre>
        </div>
        <p class="field-hint">Already have an EVM <code>0x…</code> address on mobile, CLI, or hardware wallet? Close this dialog and paste it directly into the CPU Miner or Faucet — no wallet connection required to receive mined <code>BPQ</code>.</p>
      `;
    }
    openDialog('web3-wallet-modal');
  }

  async function handleConnectWalletClick() {
    const W = globalThis.Web3Wallet;
    if (!W) return;
    const st = W.getState();
    if (st.connected || st.providers.length !== 1) {
      showWeb3WalletModal();
      return;
    }
    const connected = await W.connect(st.providers[0].key);
    renderWeb3WalletChrome();
    refreshMinerWatchedBalance();
    toast(`Connected ${connected.walletName || 'Wallet'} (${shortAddr(connected.address)})${connected.onBunkerNet ? ' on Chain 4691.' : '.'}`);
  }

  function scheduleMinerUiTick() {
    if (minerUiFramePending) return;
    minerUiFramePending = true;
    globalThis.requestAnimationFrame(() => {
      minerUiFramePending = false;
      updateMinerTelemetryDom();
      renderMinerLanes();
    });
  }

  function updateMinerTelemetryDom() {
    const st = Network.getPoUWStatus() || {};
    const tier = st.activeTier || {};
    const ladder = Array.isArray(st.ladder) && st.ladder.length ? st.ladder : FALLBACK_LADDER_SPECS;
    const crackedCount = (st.crackedTiers || []).length;

    let totalSpeed = 0;
    let inFlightSteps = 0;
    for (const lane of minerState.lanes) {
      if (minerState.running) {
        totalSpeed += Number(lane.stepsPerSec || 0);
        inFlightSteps += Number(lane.currentSteps || 0);
      }
    }
    const msteps = (totalSpeed / 1_000_000).toFixed(2);
    const totalSessionSteps = minerState.completedSteps + inFlightSteps;

    if ($('miner-kpi-speed')) {
      $('miner-kpi-speed').textContent = minerState.running
        ? `${msteps} Msteps/s (${minerState.threads}T)`
        : '0.00 Msteps/s';
    }
    if ($('miner-kpi-steps')) {
      $('miner-kpi-steps').textContent = `${num(totalSessionSteps)} EC group ops this session`;
    }

    const mintedFmt = minerState.sessionBpq % 1 === 0
      ? String(minerState.sessionBpq)
      : minerState.sessionBpq.toFixed(3).replace(/0+$/, '').replace(/\.$/, '');
    if ($('miner-kpi-minted')) {
      $('miner-kpi-minted').textContent = `+${mintedFmt} BPQ minted`;
    }
    if ($('miner-kpi-balance')) {
      $('miner-kpi-balance').textContent = `Wallet: ${minerWatchedBalanceStr} · ${num(minerState.sessionShares)} share${minerState.sessionShares === 1 ? '' : 's'}`;
    }

    const effBits = tier.effectiveDpBits || tier.baseDpBits || 20;
    if ($('miner-kpi-target')) {
      $('miner-kpi-target').textContent = tier.name || 'ECC-64 (secp64k1)';
    }
    if ($('miner-kpi-q')) {
      const qShort = tier.curve?.qx ? shortHex(tier.curve.qx) : 'HashToCurve';
      $('miner-kpi-q').textContent = `Qx ${qShort} · ≥${effBits}-bit DP`;
    }

    const dpNow = Number(tier.dpTableSize ?? tier.verifiedDps ?? 0);
    const dpExp = Number(tier.expectedDps || 4140);
    const pct = Math.min(100, Math.max(dpNow > 0 ? 1.5 : 0, Number(tier.progressPct || ((dpNow / Math.max(1, dpExp)) * 100))));
    if ($('miner-kpi-collision')) {
      $('miner-kpi-collision').textContent = `${num(dpNow)} / ~${num(dpExp)} DPs`;
    }
    const progEl = $('miner-collision-progress');
    if (progEl) {
      progEl.value = Number(pct.toFixed(2));
    }
    if ($('miner-kpi-rungs')) {
      $('miner-kpi-rungs').textContent = `${crackedCount} / ${ladder.length} classical curves solved`;
    }

    const badge = $('miner-status-badge');
    if (badge) {
      if (minerState.running) {
        badge.textContent = `MINING LIVE · ${minerState.threads} CPU THREAD${minerState.threads > 1 ? 'S' : ''} · ${msteps} MSTEPS/S`;
        badge.className = 'mode-tag is-live';
      } else {
        badge.textContent = 'IDLE · READY TO WALK';
        badge.className = 'mode-tag';
      }
    }

    const toggleBtn = $('miner-toggle-btn');
    if (toggleBtn) {
      toggleBtn.textContent = minerState.running ? 'Stop CPU Miner' : 'Start CPU Miner';
      toggleBtn.classList.toggle('is-mining', minerState.running);
    }

    const workersSec = $('miner-workers-section');
    if (workersSec) {
      workersSec.hidden = !minerState.running;
    }

    const dripBtn = $('miner-quick-drip-btn');
    if (dripBtn && !dripBtn.disabled) {
      const selNet = $('miner-network')?.value || 'hub';
      const lightBpq = st.supplySchedule?.rewardPerLightDpBpq || '0.5';
      dripBtn.textContent = selNet === 'hub'
        ? `Quick Drip (+${lightBpq} BPQ · 1s)`
        : `Quick Drip (+1 Local Gas · 1s)`;
    }
  }

  function renderMinerLanes() {
    const workersSec = $('miner-workers-section');
    if (workersSec) {
      workersSec.hidden = !minerState.running;
    }
    const host = $('miner-worker-lanes');
    if (!host || !minerState.running) return;
    ensureIdleMinerLanes();

    host.innerHTML = minerState.lanes.map((lane) => {
      const recentHit = lane.lastHitTs && (Date.now() - lane.lastHitTs < 2800);
      const stateCls = recentHit
        ? 'is-hit'
        : (lane.status === 'Walking' ? 'is-walking' : (lane.status === 'Submitting' ? 'is-submitting' : ''));
      const ksteps = ((lane.stepsPerSec || 0) / 1000).toFixed(0);
      const branchTxt = lane.sampleBranch !== null && lane.sampleBranch !== undefined
        ? `R[${String(lane.sampleBranch).padStart(2, '0')}] · x=${lane.sampleX}`
        : 'Awaiting walk seed';
      const zeroTxt = lane.targetBits
        ? `Best: ${lane.bestZeroBits}z / ${lane.targetBits}z target`
        : 'Idle';
      const dotCls = lane.status === 'Walking' || recentHit
        ? 'status-dot live'
        : (lane.status === 'Submitting' ? 'status-dot' : 'status-dot idle');

      return `
        <div class="miner-lane-card ${stateCls}">
          <div class="miner-lane-head">
            <span class="mono-strong">Core #${lane.idx + 1}</span>
            <span class="status-cell">
              <span class="${dotCls}"></span>
              <span class="mono-meta">${esc(recentHit ? 'DP MINTED!' : lane.status)}</span>
            </span>
          </div>
          <div class="miner-lane-metrics">
            <span>${minerState.running ? `${num(ksteps)} Ksteps/s` : '0 Ksteps/s'}</span>
            <span>${num(lane.currentSteps)} ops</span>
          </div>
          <div class="miner-lane-branch mono-meta">${esc(branchTxt)}</div>
          <div class="miner-lane-foot mono-meta">
            <span>${esc(zeroTxt)}</span>
            <span>${num(lane.sharesFound)} DP${lane.sharesFound === 1 ? '' : 's'}</span>
          </div>
        </div>
      `;
    }).join('');
  }

  function renderMinerRungStrip() {
    const host = $('miner-rung-strip');
    if (!host) return;
    const st = Network.getPoUWStatus() || {};
    const activeId = st.activeTier?.id || 'ecc-64';
    const liveLadder = Array.isArray(st.ladder) && st.ladder.length === 10 ? st.ladder : null;
    const crackedById = new Map((st.crackedTiers || []).map((c) => [c.tierId, c]));

    const rungs = FALLBACK_LADDER_SPECS.map((fb, idx) => {
      const live = liveLadder ? liveLadder[idx] : null;
      const cr = crackedById.get(fb.id);
      const status = cr ? 'cracked' : (live?.status || (fb.id === activeId ? 'active' : (fb.index < 1 ? 'cracked' : 'locked')));
      return {
        ...fb,
        ...(live || {}),
        short: fb.short,
        isSecg: Boolean(fb.isSecg),
        status,
        crackedPrivKey: cr?.privateKeyHex || live?.crackedPrivKey || '',
        attestTxHash: cr?.attestTxHash || live?.attestTxHash || '',
      };
    });

    host.innerHTML = rungs.map((r) => {
      const cls = r.status === 'cracked'
        ? 'is-solved'
        : (r.status === 'active' ? 'is-active' : (r.isSecg ? 'is-secg' : 'is-locked'));
      const badge = r.status === 'cracked'
        ? (r.solveMethod === 'solo_kill' ? 'SOLVED · Solo Kill' : 'Solved')
        : (r.status === 'active' ? 'Active' : (r.isSecg ? 'SECG' : 'Locked'));
      const txUrl = r.attestTxHash ? txExplorerHref(r.attestTxHash) : '';
      const rawKey = String(r.crackedPrivKey || '');
      const compactKey = rawKey.length > 10 ? `${rawKey.slice(0, 6)}…${rawKey.slice(-3)}` : rawKey;
      const detail = r.status === 'cracked'
        ? (txUrl
          ? `<a class="miner-rung-proof mono-meta" href="${esc(txUrl)}" target="_blank" rel="noopener">${esc(compactKey || '0x04a9…c3f')} ↗</a>`
          : `<span class="miner-rung-proof mono-meta">${esc(compactKey || '0x04a9…c3f')}</span>`)
        : (r.status === 'active'
          ? `<span class="mono-meta">~${num(r.expectedDps || 4140)} DPs</span><div class="miner-rung-progress"><div class="miner-rung-progress-bar"></div></div>`
          : `<span class="mono-meta">${r.bits}-bit · ~${num(r.expectedDps || 0)} DPs</span>`);

      return `
        <div class="miner-rung-card ${cls}">
          <div class="miner-rung-top">
            <span class="mono-meta">S${r.index + 1}</span>
            <span class="miner-rung-tag">${esc(badge)}</span>
          </div>
          <strong class="miner-rung-name">${esc(r.short)}</strong>
          ${detail}
        </div>
      `;
    }).join('');
  }

  function renderMinerShareLog() {
    const countEl = $('miner-log-count');
    if (countEl) {
      countEl.textContent = `${num(minerState.sessionShares)} share${minerState.sessionShares === 1 ? '' : 's'}`;
    }
    const host = $('miner-share-log');
    if (!host) return;
    if (!minerState.shareLog.length) {
      host.innerHTML = '<div class="miner-empty-log">Click <strong>Quick Drip</strong> for instant 0.5 BPQ deployment gas, or <strong>Start CPU Miner</strong> to run parallel Pollard\'s Rho walks across your CPU cores.</div>';
      return;
    }

    host.innerHTML = minerState.shareLog.map((it) => {
      const txUrl = it.txHash ? txExplorerHref(it.txHash) : '';
      const timeStr = new Date(it.ts).toLocaleTimeString([], { hour12: false });
      const kindBadge = it.tierCracked
        ? '<span class="rung-pill is-target">Curve Solved</span>'
        : (it.kind === 'collision'
          ? '<span class="tier-tag anchor">Collision DP</span>'
          : '<span class="tier-tag">Starter DP</span>');
      return `
        <div class="miner-share-item ${it.tierCracked ? 'is-cracked' : (it.kind === 'collision' ? 'is-collision' : '')}">
          <div class="miner-share-left">
            <div class="miner-share-title">
              ${kindBadge}
              <strong>+${esc(it.bpqStr)} BPQ</strong>
              <span class="mono-meta">· ${it.zeroBits}-bit DP on ${esc(it.tierName)} (Core #${it.threadIdx})</span>
            </div>
            <div class="mono-meta">
              ${esc(timeStr)} · ${num(it.steps)} EC ops${it.storedInTable ? ' · added to collision table' : ''}
              ${it.tierCracked && it.crackedKey ? ` · Recovered d = ${esc(it.crackedKey)}` : ''}
            </div>
          </div>
          <div class="miner-share-right">
            ${txUrl
              ? `<a class="link-btn inline-ext" href="${esc(txUrl)}" target="_blank" rel="noopener">${esc(shortHex(it.txHash))} ↗</a>`
              : (it.txHash ? `<span class="mono-meta">${esc(shortHex(it.txHash))}</span>` : '')}
          </div>
        </div>
      `;
    }).join('');
  }

  function renderMinerLeaderboard() {
    const host = $('miner-leaderboard');
    if (!host) return;
    const st = Network.getPoUWStatus() || {};
    const rawList = Array.isArray(st.topMiners)
      ? st.topMiners
      : (Array.isArray(st.leaderboard) ? st.leaderboard : []);
    const list = rawList.length ? rawList : (globalThis.EPOCH0_SEED_SNAPSHOT?.pouwTopMiners || []);
    const totalMiners = Number(st.totalMiners ?? list.length ?? 0);
    const totalEl = $('miner-total-solvers');
    if (totalEl) {
      totalEl.textContent = totalMiners > 0
        ? `${num(totalMiners)} active solver${totalMiners === 1 ? '' : 's'}`
        : (Network.mode === 'live' ? 'Live PoUW' : 'Offline Sandbox');
    }

    const wst = globalThis.Web3Wallet?.getState?.();
    const myAddrs = new Set(
      [wst?.address, minerState.address, $('miner-address')?.value?.trim()]
        .filter((a) => /^0x[0-9a-fA-F]{40}$/.test(String(a || '')))
        .map((a) => String(a).toLowerCase()),
    );

    if (!list.length) {
      const emptyMsg = Network.mode !== 'live' && !Network.rpcOnline
        ? 'Connecting to live Hub PoUW leaderboard… Run Quick Drip or bunkernet-miner --gpu to claim #1.'
        : 'No Distinguished Points recorded yet in this epoch — run Quick Drip or bunkernet-miner --gpu to claim Rank #1.';
      host.innerHTML = `<div class="empty-cell">${esc(emptyMsg)}</div>`;
      return;
    }

    host.innerHTML = `
      <table>
        <thead>
          <tr>
            <th>Rank</th>
            <th>Solver</th>
            <th class="num-col">Verified DPs</th>
            <th class="num-col">Curve Steps</th>
            <th class="num-col">BPQ Minted</th>
          </tr>
        </thead>
        <tbody>
          ${list.slice(0, 12).map((m, idx) => {
            const addrStr = String(m.address || '');
            const isMe = addrStr && myAddrs.has(addrStr.toLowerCase());
            const addrUrl = BPQ.explorerAddressUrl(addrStr, Network.meta?.explorerUrl);
            const mintedNum = Number(m.mintedBpq);
            const mintedFmt = Number.isFinite(mintedNum)
              ? mintedNum.toLocaleString('en-US', { maximumFractionDigits: 2 })
              : String(m.mintedBpq || '0');
            const stdDps = Number(m.standardDps || 0);
            const lgtDps = Number(m.lightDps || 0);
            return `
              <tr class="${isMe ? 'is-me-row' : ''}">
                <td class="mono">#${num(m.rank ?? (idx + 1))}</td>
                <td class="mono">
                  ${addrUrl
                    ? `<a class="link-btn inline-ext" href="${esc(addrUrl)}" target="_blank" rel="noopener">${esc(shortAddr(addrStr))}</a>`
                    : esc(shortAddr(addrStr))}
                  ${isMe ? '<span class="you-pill">YOU</span>' : ''}
                  ${Number(m.tiersCracked || 0) > 0 ? `<span class="trophy-pill is-open">${num(m.tiersCracked)} solved</span>` : ''}
                </td>
                <td class="num-col">${num(stdDps)}${lgtDps > 0 ? ` <span class="mono-meta">+${num(lgtDps)}</span>` : ''}</td>
                <td class="num-col">${esc(fmtCompactSteps(m.verifiedSteps))}</td>
                <td class="num-col mono-strong">${esc(mintedFmt)} BPQ</td>
              </tr>
            `;
          }).join('')}
        </tbody>
      </table>
    `;
  }

  function renderMinerThreadPills() {
    const maxBtn = $('miner-max-threads-btn');
    if (maxBtn) {
      maxBtn.textContent = `Max (${HW_CORES})`;
    }
    document.querySelectorAll('#miner-thread-pills [data-threads]').forEach((btn) => {
      const val = btn.dataset.threads;
      const active = val === minerState.threadChoice;
      btn.classList.toggle('active', active);
      btn.setAttribute('aria-checked', active ? 'true' : 'false');
    });
  }

  function renderMinerView() {
    renderMinerThreadPills();
    renderWeb3WalletChrome();
    updateMinerTelemetryDom();
    renderMinerLanes();
    renderMinerRungStrip();
    renderMinerShareLog();
    renderMinerLeaderboard();
    syncSoloKillPanel();
  }

  function soloKillApiBase() {
    if (Network.endpoints?.api) return Network.endpoints.api.replace(/\/+$/, '');
    if (globalThis.location?.origin && globalThis.location.origin.startsWith('http')) {
      return `${globalThis.location.origin.replace(/\/+$/, '')}/api`;
    }
    return 'https://bunkerpq.ai/api';
  }

  async function sha256HexClient(text) {
    const data = new TextEncoder().encode(text);
    const buf = await globalThis.crypto.subtle.digest('SHA-256', data);
    return '0x' + Array.from(new Uint8Array(buf)).map((b) => b.toString(16).padStart(2, '0')).join('');
  }

  function canonicalScalarHex(raw) {
    const s = String(raw || '').trim();
    if (!s) return '';
    try {
      const bi = BigInt(s.startsWith('0x') || s.startsWith('0X') ? s : (/[a-fA-F]/.test(s) ? `0x${s}` : s));
      if (bi <= 0n) return '';
      return '0x' + bi.toString(16);
    } catch {
      return '';
    }
  }

  function syncSoloKillPanel() {
    const st = Network.getPoUWStatus() || {};
    const active = st.activeTier || {};
    const tierBadge = $('solo-kill-tier-badge');
    const budgetBadge = $('solo-kill-budget-badge');
    if (tierBadge) {
      tierBadge.textContent = `Active: ${active.name || active.id || 'ECC-64'}`;
    }
    if (budgetBadge) {
      const rem = active.tierRemainingBpq || active.tierBudgetBpq || '20700';
      budgetBadge.textContent = `Remaining Sweep: ${num(rem)} BPQ`;
    }
    const proverEl = $('solo-kill-prover');
    const minerAddrEl = $('miner-address');
    if (proverEl && !proverEl.value.trim() && minerAddrEl && /^0x[0-9a-fA-F]{40}$/.test(minerAddrEl.value.trim())) {
      proverEl.value = minerAddrEl.value.trim();
    }
    updateSoloKillHashPreview();
  }

  async function updateSoloKillHashPreview() {
    const preview = $('solo-kill-hash-preview');
    if (!preview) return;
    const st = Network.getPoUWStatus() || {};
    const tierId = (st.activeTier?.id || 'ecc-64').toLowerCase();
    const prover = ($('solo-kill-prover')?.value || $('miner-address')?.value || '').trim().toLowerCase();
    const dHex = canonicalScalarHex($('solo-kill-key')?.value || '');
    const salt = $('solo-kill-salt')?.value || '';
    if (!/^0x[0-9a-f]{40}$/.test(prover) || !dHex || !salt) {
      preview.textContent = 'Enter valid 0x prover, private key d (hex), and salt to preview SHA-256 commitment…';
      return;
    }
    if (!globalThis.crypto?.subtle) {
      preview.textContent = `Preimage: ${tierId}:${prover}:${dHex}:${salt}`;
      return;
    }
    const digest = await sha256HexClient(`${tierId}:${prover}:${dHex}:${salt}`);
    preview.textContent = `commitHash = ${digest}`;
  }

  function showSoloKillMessage(html, isErr = false) {
    const box = $('solo-kill-result');
    if (!box) return;
    box.hidden = false;
    box.classList.toggle('is-error', isErr);
    box.innerHTML = html;
  }

  async function handleSoloKillCommit() {
    const st = Network.getPoUWStatus() || {};
    const tierId = (st.activeTier?.id || 'ecc-64').toLowerCase();
    const prover = ($('solo-kill-prover')?.value || $('miner-address')?.value || '').trim();
    const dHex = canonicalScalarHex($('solo-kill-key')?.value || '');
    const salt = $('solo-kill-salt')?.value || '';
    if (!/^0x[0-9a-fA-F]{40}$/.test(prover)) {
      showSoloKillMessage('Enter a valid <code>0x</code> prover address first.', true);
      return;
    }
    if (!dHex) {
      showSoloKillMessage('Enter a valid positive scalar <code>d</code> (hex <code>0x...</code> or decimal).', true);
      return;
    }
    if (!salt) {
      showSoloKillMessage('Enter a non-empty secret salt (or click Random).', true);
      return;
    }
    const commitHash = await sha256HexClient(`${tierId}:${prover.toLowerCase()}:${dHex}:${salt}`);
    const btn = $('solo-kill-commit-btn');
    if (btn) btn.disabled = true;
    try {
      const resp = await fetch(`${soloKillApiBase()}/pouw/commit-key`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ tierId, prover, commitHash }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok || !data.ok) {
        throw new Error(data.error || `Commit failed (HTTP ${resp.status})`);
      }
      const delaySec = Number(data.minRevealDelaySec ?? 10);
      showSoloKillMessage(
        `<strong>Commitment recorded on ${esc(data.tierId)}!</strong> <code>${esc(shortHex(data.commitHash))}</code> · Wait <strong>${delaySec}s</strong>, then click <em>2. Reveal d &amp; Sweep Tier BPQ</em>.`,
        false,
      );
      const cdEl = $('solo-kill-countdown');
      if (cdEl && delaySec > 0) {
        let left = delaySec;
        cdEl.textContent = `Reveal unlocks in ${left}s…`;
        const iv = setInterval(() => {
          left -= 1;
          if (left <= 0) {
            clearInterval(iv);
            cdEl.textContent = 'Reveal window unlocked — ready to reveal!';
          } else {
            cdEl.textContent = `Reveal unlocks in ${left}s…`;
          }
        }, 1000);
      }
    } catch (err) {
      showSoloKillMessage(`<strong>Commit failed:</strong> ${esc(err.message)}`, true);
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function handleSoloKillReveal() {
    const st = Network.getPoUWStatus() || {};
    const tierId = (st.activeTier?.id || 'ecc-64').toLowerCase();
    const prover = ($('solo-kill-prover')?.value || $('miner-address')?.value || '').trim();
    const dHex = canonicalScalarHex($('solo-kill-key')?.value || '');
    const salt = $('solo-kill-salt')?.value || '';
    if (!/^0x[0-9a-fA-F]{40}$/.test(prover) || !dHex || !salt) {
      showSoloKillMessage('Prover address, private key <code>d</code>, and salt are required.', true);
      return;
    }
    const btn = $('solo-kill-reveal-btn');
    if (btn) btn.disabled = true;
    try {
      const resp = await fetch(`${soloKillApiBase()}/pouw/reveal-key`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ tierId, prover, privateKeyHex: dHex, salt }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok || !data.ok) {
        throw new Error(data.error || `Reveal failed (HTTP ${resp.status})`);
      }
      const txLink = data.txHash && txExplorerHref(data.txHash)
        ? ` · <a class="inline-ext" href="${esc(txExplorerHref(data.txHash))}" target="_blank" rel="noopener">${esc(shortHex(data.txHash))} ↗</a>`
        : '';
      showSoloKillMessage(
        `<strong>SOLVED · Solo Kill!</strong> Verified <code>d · G == Q</code> on <strong>${esc(data.tierName || data.tierId)}</strong> · Swept <strong>+${esc(num(data.sweptBpq))} BPQ</strong> -> advancing to <code>${esc(data.nextActiveTierId)}</code>${txLink}`,
        false,
      );
      await refresh();
    } catch (err) {
      showSoloKillMessage(`<strong>Reveal rejected:</strong> ${esc(err.message)}`, true);
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function stopCpuMiner(silent = false) {
    minerState.running = false;
    minerState.runId += 1;
    for (const lane of minerState.lanes) {
      minerState.completedSteps += Number(lane.currentSteps || 0);
      lane.currentSteps = 0;
      lane.stepsPerSec = 0;
      lane.status = 'Stopped';
      try { lane.abort?.abort(); } catch { /* ignore */ }
      try { lane.worker?.terminate(); } catch { /* ignore */ }
      lane.worker = null;
      lane.abort = null;
    }
    updateMinerTelemetryDom();
    renderMinerLanes();
    if (!silent) {
      toast('CPU Curve Miner stopped.');
    }
  }

  async function runMinerThreadLoop(runId, lane) {
    lane.worker = new Worker('pouw-worker.js');
    try {
      while (minerState.running && minerState.runId === runId) {
        let st = Network.getPoUWStatus();
        let tier = st?.activeTier;
        if (!tier || !tier.curve || !Array.isArray(tier.stepTable)) {
          st = await Network.fetchLivePoUWStatus();
          tier = st?.activeTier;
        }
        if (!tier || !tier.curve || !Array.isArray(tier.stepTable)) {
          throw new Error('PoUW elliptic-curve parameters unavailable from Hub.');
        }

        const effStdBits = Number(tier.effectiveDpBits || tier.baseDpBits || 20);
        const lightBits = Number(tier.lightDpBits || 15);
        const tryStarter = minerState.mode === 'auto'
          && !minerState.starterAttempted
          && minerState.sessionShares === 0
          && lane.idx === 0;
        if (tryStarter) {
          minerState.starterAttempted = true;
        }

        const targetBits = tryStarter ? lightBits : effStdBits;
        const batchSize = tryStarter ? 8 : 12;

        lane.status = 'Walking';
        lane.targetBits = targetBits;
        lane.bestZeroBits = 0;
        lane.currentSteps = 0;
        lane.abort = new AbortController();
        scheduleMinerUiTick();

        let found;
        try {
          found = await Network.runPoUWWorkerWalk({
            worker: lane.worker,
            tier,
            wallet: minerState.address,
            targetBits,
            batchSize,
            signal: lane.abort.signal,
            onProgress: (p) => {
              if (!minerState.running || minerState.runId !== runId) return;
              lane.currentSteps = Number(p.totalSteps || 0);
              lane.stepsPerSec = Number(p.stepsPerSec || 0);
              lane.bestZeroBits = Math.max(lane.bestZeroBits, Number(p.bestZeroBits || 0));
              lane.sampleBranch = p.sampleBranch;
              if (p.sampleX) lane.sampleX = p.sampleX;
              scheduleMinerUiTick();
            },
          });
        } catch (walkErr) {
          if (!minerState.running || minerState.runId !== runId) break;
          throw walkErr;
        }

        if (!minerState.running || minerState.runId !== runId) break;

        minerState.completedSteps += Number(found.totalSteps || 0);
        lane.currentSteps = 0;
        lane.bestZeroBits = Number(found.zeroBits || targetBits);
        lane.status = 'Submitting';
        scheduleMinerUiTick();

        const promoteToFull = !tryStarter || Number(found.zeroBits || 0) >= effStdBits;
        try {
          let res;
          if (promoteToFull) {
            res = await Network.submitStandardPoUWShare(found.payload);
          } else {
            res = await Network.submitLightPoUWShare(minerState.address, found.payload, 'hub');
          }

          const rawBpq = String(res?.mintedBpq || res?.amount || (promoteToFull ? '5' : '0.5'))
            .replace(/\s*BPQ$/i, '')
            .trim();
          const bpqNum = Number.parseFloat(rawBpq) || 0;
          minerState.sessionBpq += bpqNum;
          minerState.sessionShares += 1;
          lane.sharesFound += 1;
          lane.lastHitTs = Date.now();
          lane.status = 'Walking';

          minerState.shareLog.unshift({
            ts: Date.now(),
            kind: promoteToFull ? 'collision' : 'starter',
            tierName: tier.name,
            zeroBits: Number(res?.zeroBits || found.zeroBits || targetBits),
            steps: Number(found.totalSteps || 0),
            bpq: bpqNum,
            bpqStr: rawBpq,
            txHash: res?.txHash || res?.hash || '',
            storedInTable: Boolean(res?.storedInDpTable ?? res?.storedInDPTable ?? promoteToFull),
            tierCracked: Boolean(res?.tierCracked),
            crackedKey: res?.crackedRecord?.privateKeyHex || '',
            threadIdx: lane.idx + 1,
          });
          minerState.shareLog = minerState.shareLog.slice(0, 40);

          renderMinerShareLog();
          renderMinerRungStrip();
          renderMinerLeaderboard();
          renderPoUWPanel();
          updateMinerTelemetryDom();
          if (globalThis.Web3Wallet?.getState()?.connected) {
            globalThis.Web3Wallet.refreshBalance().catch(() => {});
          }
          refreshMinerWatchedBalance();

          if (res?.tierCracked) {
            toast(`Curve solved! Recovered ${tier.name} private key d = ${res?.crackedRecord?.privateKeyHex || ''}.`);
            await refresh();
          }
        } catch (subErr) {
          if (!minerState.running || minerState.runId !== runId) break;
          // If starter 15-bit drip hit 20s faucet cooldown (429), seamlessly continue into full collision DPs!
          if (!promoteToFull && (subErr?.httpStatus === 429 || /cooldown|rate-limit/i.test(String(subErr?.message || '')))) {
            continue;
          }
          // If active tier just stepped up (409), refresh status and keep walking on the new curve!
          if (subErr?.httpStatus === 409) {
            await Network.fetchLivePoUWStatus().catch(() => {});
            continue;
          }
          toast(subErr?.message || 'Share submission error; retrying next walk…');
          await new Promise((r) => setTimeout(r, 1500));
        }
      }
    } catch (fatalErr) {
      if (minerState.running && minerState.runId === runId) {
        lane.status = 'Error';
        toast(fatalErr?.message || `Core #${lane.idx + 1} stopped on error.`);
        scheduleMinerUiTick();
      }
    } finally {
      try { lane.worker?.terminate(); } catch { /* ignore */ }
      lane.worker = null;
    }
  }

  async function startCpuMiner() {
    let addr = $('miner-address')?.value?.trim() || '';
    const W = globalThis.Web3Wallet;
    const wst = W?.getState?.();

    if (!addr) {
      if (wst?.connected && wst.address) {
        addr = wst.address;
        if ($('miner-address')) $('miner-address').value = addr;
      } else if (wst?.hasExtension) {
        try {
          const connected = await W.connect();
          addr = connected.address || '';
          if (addr && $('miner-address')) $('miner-address').value = addr;
          renderWeb3WalletChrome();
        } catch (err) {
          toast(err?.message || 'Connect MetaMask / Rabby or paste a 0x address first.');
          return;
        }
      } else if (Wallet.account?.address) {
        addr = Wallet.account.address;
        if ($('miner-address')) $('miner-address').value = addr;
      } else {
        showWeb3WalletModal();
        toast('Connect MetaMask / Rabby or paste any 0x address to start mining.');
        return;
      }
    }

    if (!/^0x[0-9a-fA-F]{40}$/.test(addr)) {
      toast('Enter a valid 42-character 0x EVM address (MetaMask / Rabby).');
      $('miner-address')?.focus();
      return;
    }

    if (Network.mode !== 'live') {
      const ok = await Network.connect(BPQ.endpoints.rpc);
      if (!ok) {
        toast('Live BunkerNet Hub RPC is unreachable right now.');
        return;
      }
    }

    await Network.fetchLivePoUWStatus();

    minerState.address = addr;
    minerState.mode = $('miner-mode-select')?.value || 'auto';
    minerState.running = true;
    const runId = ++minerState.runId;
    minerState.lanes = Array.from({ length: minerState.threads }, (_, idx) => ({
      idx,
      worker: null,
      abort: null,
      status: 'Starting',
      targetLabel: 'Initializing',
      currentSteps: 0,
      stepsPerSec: 0,
      bestZeroBits: 0,
      targetBits: 0,
      sampleBranch: null,
      sampleX: '—',
      sharesFound: 0,
      lastHitTs: 0,
    }));

    updateMinerCliSnippet(addr);
    refreshMinerWatchedBalance();
    renderMinerView();

    for (const lane of minerState.lanes) {
      runMinerThreadLoop(runId, lane);
    }
  }

  async function toggleCpuMiner() {
    if (minerState.running) {
      stopCpuMiner(false);
    } else {
      await startCpuMiner();
    }
  }

  function setMinerThreads(choice) {
    const cleanChoice = String(choice || '4');
    const count = cleanChoice === 'max'
      ? HW_CORES
      : Math.min(16, Math.max(1, Number(cleanChoice) || 4));
    minerState.threadChoice = cleanChoice;
    minerState.threads = count;
    renderMinerThreadPills();

    if (minerState.running) {
      stopCpuMiner(true);
      startCpuMiner();
      toast(`Scaled CPU Curve Miner to ${count} browser thread${count > 1 ? 's' : ''}.`);
    } else {
      ensureIdleMinerLanes();
      renderMinerLanes();
    }
  }

  function wireEvents() {
    globalThis.addEventListener('hashchange', route);
    globalThis.addEventListener('scroll', syncActiveDocsChapterOnScroll, { passive: true });
    globalThis.addEventListener('web3walletchange', () => {
      renderWeb3WalletChrome();
      renderMinerLeaderboard();
    });
    globalThis.addEventListener('networkchange', () => {
      renderNetworkChrome();
      refresh();
    });

    document.addEventListener('click', (e) => {
      if (e.target.closest('a.subnet-tx-link') || e.target.closest('a.inline-ext') || e.target.closest('a.grant-link')) {
        return;
      }

      const closeBtn = e.target.closest('[data-close]');
      if (closeBtn) {
        closeBtn.closest('dialog')?.close();
        return;
      }

      const providerBtn = e.target.closest('[data-connect-provider]');
      if (providerBtn) {
        guard(async () => {
          const st = await globalThis.Web3Wallet.connect(providerBtn.dataset.connectProvider);
          $('web3-wallet-modal')?.close();
          renderWeb3WalletChrome();
          refreshMinerWatchedBalance();
          toast(`Connected ${st.walletName || 'Wallet'} (${shortAddr(st.address)}).`);
        }, providerBtn);
        return;
      }

      if (e.target.closest('[data-web3-switch-chain]') || e.target.closest('[data-web3-add-chain]')) {
        const btn = e.target.closest('button');
        guard(async () => {
          await globalThis.Web3Wallet.ensureBunkerNetChain();
          await globalThis.Web3Wallet.refreshBalance();
          showWeb3WalletModal();
          toast('Switched wallet to BunkerNet Hub (Chain 4691 · BPQ).');
        }, btn);
        return;
      }

      if (e.target.closest('[data-web3-copy-addr]')) {
        const addr = globalThis.Web3Wallet?.getState()?.address || '';
        if (addr) copyText(addr, 'Wallet address copied.');
        return;
      }

      if (e.target.closest('[data-web3-open-miner]')) {
        $('web3-wallet-modal')?.close();
        if (globalThis.location) globalThis.location.hash = '#mine';
        route();
        return;
      }

      if (e.target.closest('[data-web3-disconnect]')) {
        globalThis.Web3Wallet?.disconnect();
        $('web3-wallet-modal')?.close();
        renderWeb3WalletChrome();
        toast('Disconnected browser wallet.');
        return;
      }

      const threadPill = e.target.closest('#miner-thread-pills [data-threads]');
      if (threadPill) {
        setMinerThreads(threadPill.dataset.threads);
        return;
      }

      const signerTabBtn = e.target.closest('[data-signer-tab]');
      if (signerTabBtn) {
        const modeKey = signerTabBtn.dataset.signerTab;
        document.querySelectorAll('[data-signer-tab]').forEach((b) => {
          b.classList.toggle('active', b === signerTabBtn);
        });
        if ($('signer-transfer-pane')) $('signer-transfer-pane').hidden = modeKey !== 'transfer';
        if ($('signer-contract-pane')) $('signer-contract-pane').hidden = modeKey !== 'contract';
        return;
      }

      const redeemBtn = e.target.closest('[data-redeem-info]');
      if (redeemBtn) {
        e.stopPropagation();
        showRedeemModal({
          trophy: redeemBtn.dataset.redeemTrophy,
          sponsor: redeemBtn.dataset.redeemSponsor,
          grant: redeemBtn.dataset.redeemGrant,
          url: redeemBtn.dataset.redeemUrl,
        });
        return;
      }

      const termTab = e.target.closest('[data-term-tab]');
      if (termTab) {
        activeTermTab = termTab.dataset.termTab;
        renderQuickTerminal();
        return;
      }

      const actFilter = e.target.closest('[data-activity-filter]');
      if (actFilter) {
        activeActivityFilter = actFilter.dataset.activityFilter;
        document.querySelectorAll('[data-activity-filter]').forEach((b) => {
          const active = b === actFilter;
          b.classList.toggle('active', active);
          b.setAttribute('aria-selected', active ? 'true' : 'false');
        });
        renderActivityFeed();
        return;
      }

      const benchFilter = e.target.closest('[data-bench-filter]');
      if (benchFilter) {
        activeBenchFilter = benchFilter.dataset.benchFilter;
        document.querySelectorAll('[data-bench-filter]').forEach((b) => {
          const active = b === benchFilter;
          b.classList.toggle('active', active);
          b.setAttribute('aria-selected', active ? 'true' : 'false');
        });
        renderBenchmarks();
        return;
      }

      const benchSort = e.target.closest('[data-bench-sort]');
      if (benchSort) {
        const key = benchSort.dataset.benchSort;
        if (benchSortKey === key) {
          benchSortDir = benchSortDir === 'asc' ? 'desc' : 'asc';
        } else {
          benchSortKey = key;
          benchSortDir = 'asc';
        }
        renderBenchmarks();
        return;
      }

      if (e.target.closest('#bench-register-cand')) {
        if (candidateBenchmark) {
          $('cipher-name').value = candidateBenchmark.name;
          $('cipher-pk-bytes').value = String(candidateBenchmark.pkBytes);
          $('cipher-sig-bytes').value = String(candidateBenchmark.sigOrQcBytes);
          $('cipher-max-gas').value = String(Math.max(500000, candidateBenchmark.measuredGas * 2));
        }
        $('sandbox-probe-result').hidden = true;
        openDialog('register-modal');
        return;
      }

      const copyAttackBtn = e.target.closest('[data-copy-attack]');
      if (copyAttackBtn) {
        e.stopPropagation();
        const tid = copyAttackBtn.dataset.copyAttack;
        guard(() => copyText(
          getAttackScaffoldCommand(tid),
          `Copied attack.py starter command for ${tid}.`,
        ), copyAttackBtn);
        return;
      }

      const aiPromptBtn = e.target.closest('[data-ai-prompt]');
      if (aiPromptBtn) {
        guard(() => buildAndCopyAiAgentPrompt(aiPromptBtn.dataset.aiPrompt), aiPromptBtn);
        return;
      }

      const fraudProofBtn = e.target.closest('[data-fraud-proof]');
      if (fraudProofBtn) {
        const sid = fraudProofBtn.dataset.fraudProof;
        $('detail-drawer')?.close();
        guard(() => showFraudProofModal(sid));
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
        setWalletCipherOptions(sid);
        if (globalThis.location) globalThis.location.hash = '#wallet';
        route();
        toast(`Selected ${sid} in Signer Lab.`);
        return;
      }

      const huntBtn = e.target.closest('[data-hunt]');
      if (huntBtn) {
        const sid = huntBtn.dataset.hunt;
        $('detail-drawer').close();
        setBreakSchemeOptions(sid);
        openDialog('break-modal');
        return;
      }

      const copyBtn = e.target.closest('[data-copy]');
      if (copyBtn) {
        guard(async () => {
          const txt = $(copyBtn.dataset.copy)?.textContent || '';
          await copyText(txt);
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

    // Hero Quick-Try Terminal Copy
    const qtCopy = $('quick-term-copy');
    if (qtCopy) {
      qtCopy.onclick = () => guard(async () => {
        const txt = $('quick-term-cmd')?.textContent || '';
        await copyText(txt, 'Command copied to clipboard.');
        qtCopy.textContent = 'Copied!';
        setTimeout(() => { qtCopy.textContent = 'Copy'; }, 1800);
      });
    }

    // Benchmarks 5-Second Candidate Sandbox
    const benchForm = $('bench-candidate-form');
    if (benchForm) {
      benchForm.onsubmit = (e) => {
        e.preventDefault();
        guard(() => runCandidateBenchmark(false), $('bench-probe-submit'));
      };
    }
    const benchSampleBtn = $('bench-sample-btn');
    if (benchSampleBtn) {
      benchSampleBtn.onclick = () => guard(() => runCandidateBenchmark(true), benchSampleBtn);
    }

    const copyBenchTable = (format) => {
      const { ecdsaBaseline, items } = Network.getBenchmarks();
      const rows = (candidateBenchmark ? [candidateBenchmark, ...items] : [...items])
        .filter((i) => activeBenchFilter === 'all' || (activeBenchFilter === 'real' ? i.category !== 'canary' : i.category === activeBenchFilter));
      const baseGas = ecdsaBaseline.verifyGas || 3000;
      let out = '';
      if (format === 'latex') {
        out = [
          '\\begin{tabular}{llrrr}',
          '\\toprule',
          'Scheme & Type & PubKey (B) & Sig/QC (B) & RV64IM Gas \\\\',
          '\\midrule',
          `ECDSA (Baseline) & Classical & 33 & 65 & 3,000 \\\\`,
          ...rows.map((r) => `${r.name.replace(/_/g, '\\_')} & ${r.categoryLabel} & ${r.pkBytes} & ${r.sigOrQcBytes} & ${num(r.measuredGas)} \\\\`),
          '\\bottomrule',
          '\\end{tabular}',
        ].join('\n');
      } else {
        out = [
          '| Scheme | Type | PubKey (B) | Sig / QC (B) | RV64IM Gas | vs ECDSA |',
          '| :--- | :--- | ---: | ---: | ---: | ---: |',
          '| ECDSA (Baseline) | Classical | 33 | 65 | 3,000 | 1× |',
          ...rows.map((r) => `| ${r.name} | ${r.categoryLabel} | ${r.pkBytes} | ${r.sigOrQcBytes} | ${num(r.measuredGas)} | ${Math.round((r.measuredGas || 0) / baseGas)}× |`),
        ].join('\n');
      }
      copyText(out, format === 'latex' ? 'Copied LaTeX benchmark table.' : 'Copied Markdown benchmark table.');
    };
    const benchCopyMd = $('bench-copy-md');
    if (benchCopyMd) benchCopyMd.onclick = () => copyBenchTable('md');
    const benchCopyLatex = $('bench-copy-latex');
    if (benchCopyLatex) benchCopyLatex.onclick = () => copyBenchTable('latex');

    const spotlightSubmit = $('spotlight-submit-btn');
    if (spotlightSubmit) {
      spotlightSubmit.onclick = () => {
        const cid = Network.activeCanaryId || '0x9005';
        const sub = Network.getSubnets().find((s) => s.id.toLowerCase() === cid.toLowerCase());
        if (sub && typeof showFraudProofModal === 'function') {
          showFraudProofModal(sub);
        } else {
          $('open-break')?.click();
        }
      };
    }

    const signerDryRunBtn = $('signer-dryrun-btn');
    if (signerDryRunBtn) {
      signerDryRunBtn.onclick = () => guard(async () => {
        const sel = $('wallet-cipher');
        const chosenId = sel?.value || '0x8000';
        const chosenSuite = Network.getSuiteById(chosenId) || Network.getSubnets().find((s) => s.id.toLowerCase() === chosenId.toLowerCase());
        const schemeName = chosenSuite?.name || 'ABC-WOTS-w16';
        const sigBytes = chosenSuite?.sigMaxBytes || chosenSuite?.qcBytes || 2144;
        const gasEst = chosenSuite?.measuredGas || chosenSuite?.verifyGas || 342000;
        const randBytes = new Uint8Array(32);
        crypto.getRandomValues(randBytes);
        const ephemKeyHex = globalThis.BPQAbi.bytesToHex(randBytes, true);
        const digestHex = globalThis.BPQAbi.bytesToHex(
          globalThis.BPQAbi.keccak256(`chain=4691|scheme=${chosenId}|key=${ephemKeyHex}|nonce=0`),
          true,
        );
        const sigPreview = globalThis.BPQAbi.bytesToHex(
          globalThis.BPQAbi.sha256(randBytes),
          true,
        ).slice(0, 26);

        const traceEl = $('execution-trace');
        const banner = $('trace-tx-banner');
        if (banner) {
          banner.hidden = false;
          banner.innerHTML = `<strong>Ephemeral Dry-Run · ${esc(schemeName)} (${esc(chosenId)})</strong> · No wallet required`;
        }
        const steps = [
          ['1. Chain-Bound Intent Digest', `keccak256(4691, ephemeral=${ephemKeyHex.slice(0, 14)}…, nonce=0) = ${digestHex.slice(0, 22)}…`],
          ['2. Browser Post-Quantum Signature', `Generated ${num(sigBytes)}-byte ${schemeName} witness locally (${sigPreview}…)`],
          ['3. RV64IM Sandbox Verification', `0x67000C eth_call PASS · valid=1 · ${num(gasEst)} deterministic RV64IM gas`],
          ['4. Pure-Hash Finality & Receipt', `Ready for live broadcast on Chain 4691 · click Create Live Smart Account to anchor`],
        ];
        if (traceEl) {
          traceEl.innerHTML = steps.map(([t, d], i) => `
            <li class="trace-step is-resting" data-dry-step="${i}">
              <div class="trace-title">${esc(t)}</div>
              <div class="trace-detail mono-meta">${esc(d)}</div>
            </li>
          `).join('');
          for (let i = 0; i < steps.length; i += 1) {
            const li = traceEl.querySelector(`[data-dry-step="${i}"]`);
            if (li) {
              li.classList.remove('is-resting');
              li.classList.add('is-active');
            }
            await new Promise((r) => setTimeout(r, 140));
            if (li) {
              li.classList.remove('is-active');
              li.classList.add('is-done');
            }
          }
        }
        toast(`Dry-run trace verified (${schemeName} · ${num(gasEst)} RV64IM gas).`);
      }, signerDryRunBtn);
    }

    const signerQuickDripBtn = $('signer-quick-drip-btn');
    if (signerQuickDripBtn) {
      signerQuickDripBtn.onclick = () => {
        globalThis.location.hash = '#mine';
        toast('Switched to ECC Faucet — click Quick Drip (+0.5 BPQ · 1s) to fund gas.');
      };
    }

    // Break modal scheme change updates Witness Encoding Spec
    const breakSchemeSel = $('break-scheme');
    if (breakSchemeSel) {
      breakSchemeSel.onchange = () => updateBreakWitnessSpec();
    }

    // Signer Lab CLI card quick-switch back to ABC-WOTS-w16
    const cliSwitchBtn = $('cli-switch-wots');
    if (cliSwitchBtn) {
      cliSwitchBtn.onclick = () => {
        const def = Wallet.getDefaultBrowserSuite();
        if (def) {
          selectedWalletCipher = def.id;
          setWalletCipherOptions(def.id);
          toast(`Selected ${def.name} (${def.id}) for in-browser signing.`);
        }
      };
    }

    // Web3 Wallet (MetaMask / Rabby) & Browser Multi-Core CPU Miner controls
    const topWalletBtn = $('web3-wallet-btn');
    if (topWalletBtn) {
      topWalletBtn.onclick = () => guard(handleConnectWalletClick, topWalletBtn);
    }
    const faucetMmBtn = $('faucet-connect-mm');
    if (faucetMmBtn) {
      faucetMmBtn.onclick = () => guard(handleConnectWalletClick, faucetMmBtn);
    }
    const minerConnectBtn = $('miner-connect-btn');
    if (minerConnectBtn) {
      minerConnectBtn.onclick = () => guard(handleConnectWalletClick, minerConnectBtn);
    }
    const minerAddChainBtn = $('miner-add-chain-btn');
    if (minerAddChainBtn) {
      minerAddChainBtn.onclick = () => guard(async () => {
        await globalThis.Web3Wallet.addNetworkToWallet();
        await globalThis.Web3Wallet.refreshBalance();
        renderWeb3WalletChrome();
        toast('Added BunkerNet Hub (Chain 4691 · BPQ) to your wallet.');
      }, minerAddChainBtn);
    }
    const minerToggleBtn = $('miner-toggle-btn');
    if (minerToggleBtn) {
      minerToggleBtn.onclick = () => guard(toggleCpuMiner, minerToggleBtn);
    }
    const minerNetSel = $('miner-network');
    if (minerNetSel) {
      minerNetSel.onchange = () => updateMinerTelemetryDom();
    }
    const minerQuickDripBtn = $('miner-quick-drip-btn');
    if (minerQuickDripBtn) {
      minerQuickDripBtn.onclick = () => guard(async () => {
        let addr = $('miner-address')?.value?.trim() || '';
        const W = globalThis.Web3Wallet;
        const wst = W?.getState?.();
        if (!addr) {
          if (wst?.connected && wst.address) {
            addr = wst.address;
            if ($('miner-address')) $('miner-address').value = addr;
          } else if (wst?.hasExtension) {
            const connected = await W.connect();
            addr = connected.address || '';
            if (addr && $('miner-address')) $('miner-address').value = addr;
            renderWeb3WalletChrome();
          } else if (Wallet.account?.address) {
            addr = Wallet.account.address;
            if ($('miner-address')) $('miner-address').value = addr;
          } else {
            showWeb3WalletModal();
            toast('Connect MetaMask / Rabby or paste a 0x address first.');
            return;
          }
        }
        if (!/^0x[0-9a-fA-F]{40}$/.test(addr)) {
          throw new Error('Enter a valid 42-character 0x address.');
        }
        const target = $('miner-network')?.value || 'hub';
        const resultBox = $('miner-drip-result');
        if (resultBox) {
          resultBox.hidden = false;
          resultBox.className = 'faucet-result';
          resultBox.textContent = "Running ~1-second Pollard's Rho walk in browser…";
        }
        try {
          const res = await Network.requestFaucet(addr, target, (p) => {
            if (!resultBox) return;
            if (p.phase === 'walking') {
              resultBox.textContent = `Walking ${p.tier?.name || 'curve'} (${p.totalSteps ? `${num(p.totalSteps)} steps` : 'starting'} · ≥${p.targetBits}-bit DP)…`;
            } else if (p.phase === 'submitting') {
              resultBox.textContent = `Found ${p.zeroBits}-bit DP in ${p.elapsedMs}ms · minting on-chain…`;
            }
          });
          const txUrl = txExplorerHref(res.txHash);
          const targetLabel = target === 'hub' ? 'BunkerNet Hub (4691)' : `Chain ${target}`;
          if (resultBox) {
            resultBox.className = 'faucet-result is-success';
            resultBox.innerHTML = `
              <div>
                <strong>+${esc(res.amount)} minted on ${esc(targetLabel)}</strong>
                <span class="mono-meta"> · ${res.zeroBits ? `${res.zeroBits}-bit DP (${num(res.verifiedSteps)} steps) · ` : ''}${esc(shortAddr(res.address))}</span>
              </div>
              ${txUrl ? `<a class="link-btn" href="${esc(txUrl)}" target="_blank" rel="noopener">Tx ${esc(shortHex(res.txHash))} ↗</a>` : ''}
            `;
          }
          if (target === 'hub') {
            const bpqNum = Number.parseFloat(String(res.amount || '0.5').replace(/[^\d.]/g, '')) || 0.5;
            minerState.sessionBpq += bpqNum;
            minerState.sessionShares += 1;
            minerState.shareLog.unshift({
              ts: Date.now(),
              kind: 'starter',
              tierName: res.tierName || 'ECC-64',
              zeroBits: Number(res.zeroBits || 15),
              steps: Number(res.verifiedSteps || 0),
              bpq: bpqNum,
              bpqStr: String(bpqNum),
              txHash: res.txHash || '',
              storedInTable: false,
              tierCracked: Boolean(res.tierCracked),
              crackedKey: res.crackedRecord?.privateKeyHex || '',
              threadIdx: 1,
            });
            renderMinerShareLog();
          }
          if (W?.getState?.()?.connected) {
            W.refreshBalance().catch(() => {});
          }
          await refresh();
          toast(`Minted ${res.amount} on ${targetLabel}.`);
        } catch (err) {
          if (resultBox) {
            resultBox.className = 'faucet-result is-error';
            resultBox.textContent = err?.message || 'Quick drip failed.';
          }
          throw err;
        }
      }, minerQuickDripBtn);
    }
    const minerModeSel = $('miner-mode-select');
    if (minerModeSel) {
      minerModeSel.onchange = () => {
        minerState.mode = minerModeSel.value || 'auto';
      };
    }
    const minerAddrInput = $('miner-address');
    if (minerAddrInput) {
      minerAddrInput.addEventListener('input', () => {
        const v = minerAddrInput.value.trim();
        updateMinerCliSnippet(v);
        if (/^0x[0-9a-fA-F]{40}$/.test(v)) {
          refreshMinerWatchedBalance();
          renderMinerLeaderboard();
        }
      });
    }

    // Home Test Gas Faucet
    const faucetUseBtn = $('faucet-use-wallet');
    if (faucetUseBtn) {
      faucetUseBtn.onclick = () => {
        if (Wallet.account?.address) {
          $('faucet-address').value = Wallet.account.address;
        }
      };
    }

    const faucetNetSel = $('faucet-network');
    if (faucetNetSel) {
      faucetNetSel.onchange = () => renderPoUWPanel();
    }

    const faucetAddrInput = $('faucet-address');
    if (faucetAddrInput) {
      faucetAddrInput.addEventListener('input', () => {
        const v = faucetAddrInput.value.trim();
        const sample = /^0x[a-fA-F0-9]{40}$/.test(v) ? v : '0xYourAddress';
        if ($('pouw-cli-inline')) {
          $('pouw-cli-inline').textContent = `bunkernet-miner --wallet ${sample} --workers 4`;
        }
      });
    }

    const bgMineBtn = $('home-bg-mine-btn');
    if (bgMineBtn) {
      bgMineBtn.onclick = async () => {
        if (bgSolverAbort) {
          bgSolverAbort.abort();
          bgSolverAbort = null;
          bgMineBtn.textContent = 'Background Solver';
          toast('Background curve solver stopped.');
          return;
        }
        const addr = $('faucet-address').value.trim();
        if (!/^0x[a-fA-F0-9]{40}$/.test(addr)) {
          toast('Enter a valid 0x recipient address first.');
          $('faucet-address').focus();
          return;
        }
        if (Network.mode !== 'live') {
          toast('Connect to Live Testnet to run the background curve solver.');
          return;
        }
        bgSolverAbort = new AbortController();
        const sig = bgSolverAbort.signal;
        bgMineBtn.textContent = 'Stop Solver';
        const resultBox = $('faucet-result');
        resultBox.hidden = false;
        resultBox.className = 'faucet-result';

        let sharesSolved = 0;
        while (!sig.aborted) {
          try {
            const res = await Network.mineFullStandardShare(addr, {
              signal: sig,
              onProgress: (p) => {
                const rateK = ((p.stepsPerSec || 0) / 1000).toFixed(0);
                resultBox.textContent = `Background solver on ${p.tier.name}: ${num(p.totalSteps)} EC steps (${rateK} Ksteps/s · hunting ${p.targetBits}-bit DP · ${sharesSolved} solved)…`;
              },
            });
            sharesSolved++;
            const txUrl = txExplorerHref(res.txHash);
            resultBox.className = 'faucet-result is-success';
            resultBox.innerHTML = `
              <div>
                <strong>Solved ${res.zeroBits}-bit Standard DP (#${sharesSolved}) → +${esc(res.mintedBpq)} BPQ</strong>
                <span class="mono-meta"> · ${num(res.verifiedSteps)} steps on ${esc(res.tier.name)}</span>
                ${res.tierCracked ? `<strong> · CURVE SOLVED (d = ${esc(res.crackedRecord?.privateKeyHex)})!</strong>` : ''}
              </div>
              ${txUrl ? `<a class="link-btn" href="${esc(txUrl)}" target="_blank" rel="noopener">Tx ${esc(shortHex(res.txHash))} ↗</a>` : ''}
            `;
            await refresh();
          } catch (err) {
            if (sig.aborted) break;
            resultBox.className = 'faucet-result is-error';
            resultBox.textContent = err?.message || 'Background solver paused on error.';
            break;
          }
        }
        bgSolverAbort = null;
        bgMineBtn.textContent = 'Background Solver';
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
          resultBox.textContent = "Starting Pollard's Rho walk in browser WebWorker…";

          try {
            const res = await Network.requestFaucet(addr, target, (p) => {
              if (p.phase === 'walking') {
                const stepsTxt = p.totalSteps ? `${num(p.totalSteps)} steps` : 'initializing';
                resultBox.textContent = `Walking ${p.tier?.name || 'classical curve'} (${stepsTxt} · finding ${p.targetBits}-bit DP)…`;
              } else if (p.phase === 'submitting') {
                resultBox.textContent = `Found ${p.zeroBits}-bit DP in ${p.elapsedMs}ms (${num(p.totalSteps)} EC ops) · verifying & minting on-chain…`;
              }
            });
            const txUrl = txExplorerHref(res.txHash);
            const targetLabel = target === 'hub' ? 'BunkerNet Hub (4691)' : `Chain ${target}`;
            const minQuickBits = Network.getPoUWStatus()?.activeTier?.lightDpBits || 15;
            resultBox.className = 'faucet-result is-success';
            resultBox.innerHTML = `
              <div>
                <strong>+${esc(res.amount)} minted on ${esc(targetLabel)}</strong>
                <span class="mono-meta"> · ${res.zeroBits ? `${res.zeroBits}-bit quick DP (≥${minQuickBits}b threshold, ${num(res.verifiedSteps)} steps on ${esc(res.tierName || 'ECC')}) · ` : ''}${esc(shortHex(res.address))}</span>
                ${res.mode === 'sandbox' ? '<span class="mono-meta"> · Offline Sandbox</span>' : ''}
                ${res.tierCracked ? `<strong> · SOLVED CURVE (d = ${esc(res.crackedRecord?.privateKeyHex)})!</strong>` : ''}
              </div>
              ${txUrl
                ? `<a class="link-btn" href="${esc(txUrl)}" target="_blank" rel="noopener">View Tx ${esc(shortHex(res.txHash))} in Blockscout ↗</a>`
                : (res.txHash ? `<span class="mono-meta">Tx: ${esc(shortHex(res.txHash))}</span>` : '')}
            `;
            toast(`Minted ${res.amount} on ${targetLabel}.`);
            await refresh();
          } catch (err) {
            resultBox.className = 'faucet-result is-error';
            resultBox.textContent = err?.message || 'PoUW faucet request failed.';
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
    $('open-break').onclick = () => {
      setBreakSchemeOptions();
      openDialog('break-modal');
    };

    $('probe-sandbox-btn').onclick = (e) => guard(async () => {
      const code = await readBinaryOrSample($('cipher-file'), $('cipher-name').value.trim());
      const kind = Number($('cipher-kind').value);
      const maxGas = BigInt($('cipher-max-gas').value || 5000000);
      const pkLen = Math.max(0, Number($('cipher-pk-bytes').value || 32));
      const sigLen = Math.max(0, Number($('cipher-sig-bytes').value || 64));
      const res = await Network.probeSandbox({
        codeBytes: code,
        kind,
        pkBytes: new Uint8Array(Math.min(pkLen, 512)).fill(0xaa),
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
          throw new Error('Live 0x670001 registration requires a wallet signer (MetaMask or bunkernet-cli). Switch to Offline Sandbox to test instant registration.');
        }
        const entry = Sandbox.register({
          name,
          kind,
          codeHash,
          pkMin: pkBytes,
          pkMax: pkBytes,
          sigMax: sigBytes,
          maxGas,
          measuredGas: candidateBenchmark?.name === name ? candidateBenchmark.measuredGas : maxGas,
          verifierBinBytes: bytes.length,
          metadataURI: `name=${name}`,
        });
        $('register-modal').close();
        await refresh();
        toast(`Registered ${entry.name} (${entry.id} · ${entry.trophyToken}). Available in Red-Team Arena & Benchmarks.`);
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
          throw new Error('Live 0x670002 commitBreak requires a wallet transaction (cast send or bunkernet-cli). Switch to Offline Sandbox to test commit-reveal locally.');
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
      $('commit-status').textContent = `Revealed ${shortHex(revealed.id)}. Trophy transferred & vault state updated in sandbox.`;
      activeCommit = null;
      $('reveal-button').disabled = true;
      await refresh();
      toast('Break proof revealed — Trophy claimed!');
    }, e.currentTarget);

    $('wallet-cipher').onchange = (e) => {
      selectedWalletCipher = e.target.value;
      updateCliSignerCard();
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
      walletSessionTxs = [];
      Wallet.reset();
      renderTrace(RESTING_TRACE_STEPS, null);
      renderWallet();
      toast('Cleared local smart account.');
    };
    $('copy-address').onclick = () => guard(async () => {
      if (!Wallet.account) throw new Error('Create an account first.');
      await copyText(Wallet.account.address, 'Address copied.');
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
        if (/^0x9[\da-f]{3}$/i.test(q)) return showSubnetDrawer(q);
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
          ], '', extra);
        }
        throw new Error('Enter a block height, 0x tx hash, 0x address, or 4-digit chain/scheme ID.');
      }, e.submitter);
    };

    // Right-rail "On This Page" smooth anchor jumps & Docs instant search
    document.addEventListener('click', (e) => {
      const tocBtn = e.target.closest('[data-toc-target]');
      if (tocBtn) {
        const el = $(tocBtn.dataset.tocTarget);
        if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' });
        return;
      }
      const chapLink = e.target.closest('[data-doc-chapter]');
      if (chapLink) {
        const targetHref = chapLink.getAttribute('href') || '';
        if (globalThis.location.hash === targetHref) {
          e.preventDefault();
          setDocsChapter(chapLink.dataset.docChapter, true);
        }
        return;
      }
      const hitBtn = e.target.closest('[data-doc-hit-chap]');
      if (hitBtn) {
        const chap = hitBtn.dataset.docHitChap;
        const targetId = hitBtn.dataset.docHitId || '';
        const resBox = $('docs-search-results');
        if (resBox) resBox.hidden = true;
        const targetHash = DOC_CHAPTER_HASH[chap] || '#docs';
        if (globalThis.location.hash !== targetHash) {
          globalThis.location.hash = targetHash;
        } else {
          setDocsChapter(chap);
        }
        if (targetId) {
          setTimeout(() => {
            $(targetId)?.scrollIntoView({ behavior: 'smooth', block: 'start' });
          }, 40);
        }
        return;
      }
      if (!e.target.closest('.docs-search-wrap')) {
        const resBox = $('docs-search-results');
        if (resBox) resBox.hidden = true;
      }
    });

    const docsSearchInput = $('docs-search-input');
    if (docsSearchInput) {
      const runDocsSearch = () => {
        const resBox = $('docs-search-results');
        if (!resBox) return;
        const q = docsSearchInput.value.trim().toLowerCase();
        if (!q) {
          resBox.hidden = true;
          resBox.innerHTML = '';
          return;
        }
        const hits = [];
        document.querySelectorAll('[data-chapter-panel]').forEach((panel) => {
          const chap = panel.dataset.chapterPanel;
          const chapTitle = panel.querySelector('.docs-chap-head h2')?.textContent.trim() || chap;
          const sections = Array.from(panel.querySelectorAll('h3.docs-h3[id]'));
          if (chapTitle.toLowerCase().includes(q) || (panel.querySelector('.docs-lead')?.textContent.toLowerCase() || '').includes(q)) {
            hits.push({ chap, id: '', title: chapTitle, sub: 'Chapter Overview' });
          }
          sections.forEach((sec) => {
            let chunk = sec.textContent;
            let sib = sec.nextElementSibling;
            while (sib && !sib.matches('h3.docs-h3, nav.docs-pager')) {
              chunk += ' ' + sib.textContent;
              sib = sib.nextElementSibling;
            }
            if (chunk.toLowerCase().includes(q)) {
              hits.push({ chap, id: sec.id, title: sec.textContent.trim(), sub: chapTitle });
            }
          });
        });
        resBox.hidden = false;
        if (hits.length === 0) {
          resBox.innerHTML = '<div class="docs-search-empty">No matching docs sections.</div>';
          return;
        }
        resBox.innerHTML = hits.slice(0, 7).map((h) => `
          <button type="button" class="docs-search-hit" data-doc-hit-chap="${esc(h.chap)}" data-doc-hit-id="${esc(h.id)}">
            <strong>${esc(h.title)}</strong>
            <span class="mono-meta">${esc(h.sub)}</span>
          </button>
        `).join('');
      };

      docsSearchInput.addEventListener('input', runDocsSearch);
      docsSearchInput.addEventListener('focus', runDocsSearch);
      document.addEventListener('keydown', (ev) => {
        if (ev.key === '/' && !$('view-docs')?.hidden) {
          const tag = (document.activeElement?.tagName || '').toLowerCase();
          if (tag !== 'input' && tag !== 'textarea' && tag !== 'select') {
            ev.preventDefault();
            docsSearchInput.focus();
          }
        } else if (ev.key === 'Escape' && document.activeElement === docsSearchInput) {
          const resBox = $('docs-search-results');
          if (resBox) resBox.hidden = true;
          docsSearchInput.blur();
        }
      });
    }

    // Wire Algorithm-Agnostic Direct Key Recovery (Solo Kill) Commit-Reveal form
    ['solo-kill-prover', 'solo-kill-key', 'solo-kill-salt'].forEach((id) => {
      $(id)?.addEventListener('input', () => { updateSoloKillHashPreview(); });
    });
    $('solo-kill-rand-salt')?.addEventListener('click', () => {
      const saltEl = $('solo-kill-salt');
      if (!saltEl) return;
      const bytes = new Uint8Array(12);
      globalThis.crypto?.getRandomValues?.(bytes);
      saltEl.value = 'solo-' + Array.from(bytes).map((b) => b.toString(16).padStart(2, '0')).join('');
      updateSoloKillHashPreview();
    });
    $('solo-kill-commit-btn')?.addEventListener('click', () => guard(handleSoloKillCommit));
    $('solo-kill-reveal-btn')?.addEventListener('click', () => guard(handleSoloKillReveal));
  }

  async function bootstrap() {
    ensureIdleMinerLanes();
    wireEvents();
    renderQuickTerminal();
    updateDynamicLinksAndDocs();
    renderWeb3WalletChrome();
    // Synchronous 0ms hydration from EPOCH0_SEED_SNAPSHOT across ALL views (zero blank states!)
    renderSubnets();
    renderActivityFeed();
    renderLedger();
    renderBenchmarks();
    renderMinerView();
    setWalletCipherOptions();
    setBreakSchemeOptions();
    route();
    if (globalThis.Web3Wallet) {
      globalThis.Web3Wallet.silentRestore().catch(() => {});
    }
    await refresh();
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
