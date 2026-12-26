'use strict';
(() => {
  const STORAGE_KEY = 'bunkerpq.web3wallet.v1';
  const TARGET_CHAIN_DEC = 4691;
  const TARGET_CHAIN_HEX = '0x1253';

  const discovered = new Map();

  function detectProviderName(p, infoName) {
    if (infoName) return infoName;
    if (!p) return 'Web3 Wallet';
    if (p.isRabby) return 'Rabby Wallet';
    if (p.isOKExWallet || p.isOkxWallet) return 'OKX Wallet';
    if (p.isCoinbaseWallet) return 'Coinbase Wallet';
    if (p.isMetaMask) return 'MetaMask';
    return 'Browser Wallet';
  }

  function registerAnnounced(ev) {
    const detail = ev?.detail;
    if (!detail || !detail.provider) return;
    const key = detail.info?.rdns || detail.info?.uuid || detail.info?.name || 'injected';
    discovered.set(key, {
      key,
      name: detectProviderName(detail.provider, detail.info?.name),
      rdns: detail.info?.rdns || '',
      provider: detail.provider,
    });
    emitChange();
  }

  if (typeof globalThis.addEventListener === 'function') {
    globalThis.addEventListener('eip6963:announceProvider', registerAnnounced);
    try {
      globalThis.dispatchEvent(new Event('eip6963:requestProvider'));
    } catch {
      // Ignore environments without Event constructor
    }
  }

  function getProviders() {
    const list = Array.from(discovered.values());
    const eth = globalThis.ethereum;
    if (eth) {
      const candidates = Array.isArray(eth.providers) && eth.providers.length ? eth.providers : [eth];
      candidates.forEach((p, idx) => {
        if (!list.some((item) => item.provider === p)) {
          const name = detectProviderName(p, '');
          list.push({
            key: `window-${name.toLowerCase().replace(/\s+/g, '-')}-${idx}`,
            name,
            rdns: p.isRabby ? 'io.rabby' : (p.isMetaMask ? 'io.metamask' : ''),
            provider: p,
          });
        }
      });
    }
    // Sort Rabby and MetaMask to the front
    list.sort((a, b) => {
      const score = (x) => {
        const n = x.name.toLowerCase();
        if (n.includes('rabby')) return 0;
        if (n.includes('metamask')) return 1;
        return 2;
      };
      return score(a) - score(b);
    });
    return list;
  }

  let activeProviderEntry = null;
  let boundProvider = null;
  let address = '';
  let chainIdHex = '';
  let balanceWei = 0n;

  function loadPref() {
    try {
      return JSON.parse(globalThis.localStorage?.getItem(STORAGE_KEY) || 'null');
    } catch {
      return null;
    }
  }

  function savePref(obj) {
    try {
      if (obj) globalThis.localStorage?.setItem(STORAGE_KEY, JSON.stringify(obj));
      else globalThis.localStorage?.removeItem(STORAGE_KEY);
    } catch {
      // Ignore storage errors
    }
  }

  function formatBpq(weiBig, maxFrac = 4) {
    const v = BigInt(weiBig || 0n);
    const whole = v / 10n ** 18n;
    const rem = v % 10n ** 18n;
    const wholeStr = whole.toLocaleString('en-US');
    if (rem === 0n || maxFrac <= 0) return wholeStr;
    const frac = rem.toString().padStart(18, '0').slice(0, maxFrac).replace(/0+$/, '');
    return frac ? `${wholeStr}.${frac}` : wholeStr;
  }

  function getChainParams() {
    const rpcUrl = globalThis.BPQ?.endpoints?.rpc || 'https://bunkerpq.ai/rpc';
    const explorerUrl = globalThis.BPQ?.getExplorerBaseUrl?.() || 'https://explorer.bunkerpq.ai';
    return {
      chainId: TARGET_CHAIN_HEX,
      chainName: 'BunkerNet Hub',
      nativeCurrency: {
        name: 'BPQ Test Fuel',
        symbol: 'BPQ',
        decimals: 18,
      },
      rpcUrls: [rpcUrl],
      blockExplorerUrls: [explorerUrl],
    };
  }

  function getState() {
    const cidDec = chainIdHex ? Number(BigInt(chainIdHex)) : 0;
    return {
      hasExtension: getProviders().length > 0,
      providers: getProviders().map((p) => ({ key: p.key, name: p.name, rdns: p.rdns })),
      connected: Boolean(address),
      address,
      walletName: activeProviderEntry?.name || '',
      chainIdHex,
      chainIdDec: cidDec,
      onBunkerNet: cidDec === TARGET_CHAIN_DEC,
      balanceWei,
      balanceFormatted: formatBpq(balanceWei, 3),
    };
  }

  function emitChange() {
    if (typeof globalThis.dispatchEvent === 'function') {
      globalThis.dispatchEvent(new CustomEvent('web3walletchange', { detail: getState() }));
    }
  }

  async function refreshBalance() {
    if (!address) {
      balanceWei = 0n;
      emitChange();
      return 0n;
    }
    try {
      let hexBal = null;
      if (globalThis.Network && globalThis.Network.mode === 'live') {
        hexBal = await globalThis.Network.rpc('eth_getBalance', [address, 'latest']);
      } else if (activeProviderEntry?.provider) {
        hexBal = await activeProviderEntry.provider.request({
          method: 'eth_getBalance',
          params: [address, 'latest'],
        });
      }
      if (hexBal) {
        balanceWei = BigInt(hexBal);
      }
    } catch {
      // Keep last known balance on transient RPC hiccup
    }
    emitChange();
    return balanceWei;
  }

  function handleAccountsChanged(accs) {
    if (!Array.isArray(accs) || accs.length === 0) {
      address = '';
      balanceWei = 0n;
      savePref(null);
      emitChange();
      return;
    }
    address = String(accs[0]);
    refreshBalance();
  }

  function handleChainChanged(cid) {
    chainIdHex = String(cid || '');
    refreshBalance();
  }

  function bindProviderEvents(entry) {
    if (boundProvider && typeof boundProvider.removeListener === 'function') {
      try {
        boundProvider.removeListener('accountsChanged', handleAccountsChanged);
        boundProvider.removeListener('chainChanged', handleChainChanged);
      } catch {
        // Ignore
      }
    }
    activeProviderEntry = entry;
    boundProvider = entry?.provider || null;
    if (boundProvider && typeof boundProvider.on === 'function') {
      boundProvider.on('accountsChanged', handleAccountsChanged);
      boundProvider.on('chainChanged', handleChainChanged);
    }
  }

  async function ensureBunkerNetChain(provider) {
    const p = provider || activeProviderEntry?.provider;
    if (!p) throw new Error('No MetaMask or Rabby wallet detected.');
    try {
      const cur = await p.request({ method: 'eth_chainId' });
      chainIdHex = String(cur || '');
      if (Number(BigInt(chainIdHex || '0x0')) === TARGET_CHAIN_DEC) {
        emitChange();
        return true;
      }
    } catch {
      // Continue to switch/add
    }

    try {
      await p.request({
        method: 'wallet_switchEthereumChain',
        params: [{ chainId: TARGET_CHAIN_HEX }],
      });
    } catch (err) {
      const code = err?.code ?? err?.data?.originalError?.code;
      const msg = String(err?.message || '').toLowerCase();
      if (code === 4001) {
        throw new Error('Network switch cancelled in wallet.');
      }
      if (code === 4902 || code === -32603 || msg.includes('unrecognized') || msg.includes('not added') || msg.includes('unknown chain')) {
        await p.request({
          method: 'wallet_addEthereumChain',
          params: [getChainParams()],
        });
      } else {
        // Fallback attempt to add chain directly
        await p.request({
          method: 'wallet_addEthereumChain',
          params: [getChainParams()],
        });
      }
    }

    try {
      chainIdHex = String(await p.request({ method: 'eth_chainId' }) || TARGET_CHAIN_HEX);
    } catch {
      chainIdHex = TARGET_CHAIN_HEX;
    }
    emitChange();
    return true;
  }

  async function addNetworkToWallet() {
    const p = activeProviderEntry?.provider || getProviders()[0]?.provider;
    if (!p) throw new Error('Install MetaMask or Rabby first.');
    await p.request({
      method: 'wallet_addEthereumChain',
      params: [getChainParams()],
    });
    chainIdHex = String(await p.request({ method: 'eth_chainId' }).catch(() => TARGET_CHAIN_HEX));
    emitChange();
    return true;
  }

  async function connect(preferredKey = '') {
    const list = getProviders();
    if (!list.length) {
      const err = new Error('No MetaMask or Rabby browser extension detected.');
      err.code = 'NO_WALLET';
      throw err;
    }
    const chosen = (preferredKey && list.find((x) => x.key === preferredKey || x.rdns === preferredKey)) || list[0];
    bindProviderEvents(chosen);

    const accs = await chosen.provider.request({ method: 'eth_requestAccounts' });
    if (!Array.isArray(accs) || !accs[0]) {
      throw new Error('No account returned by wallet.');
    }
    address = String(accs[0]);
    savePref({ connected: true, key: chosen.key, rdns: chosen.rdns });

    try {
      await ensureBunkerNetChain(chosen.provider);
    } catch {
      // Even if user postpones chain switch, keep address connected so PoUW mining still credits their 0x address!
      try {
        chainIdHex = String(await chosen.provider.request({ method: 'eth_chainId' }) || '');
      } catch {
        chainIdHex = '';
      }
    }

    await refreshBalance();
    return getState();
  }

  function disconnect() {
    address = '';
    balanceWei = 0n;
    savePref(null);
    emitChange();
  }

  async function silentRestore() {
    const pref = loadPref();
    if (!pref || !pref.connected) return;
    const list = getProviders();
    if (!list.length) return;
    const chosen = list.find((x) => (pref.rdns && x.rdns === pref.rdns) || x.key === pref.key) || list[0];
    try {
      const accs = await chosen.provider.request({ method: 'eth_accounts' });
      if (Array.isArray(accs) && accs[0]) {
        bindProviderEvents(chosen);
        address = String(accs[0]);
        chainIdHex = String(await chosen.provider.request({ method: 'eth_chainId' }).catch(() => ''));
        await refreshBalance();
      }
    } catch {
      // Silent restore never throws
    }
  }

  globalThis.Web3Wallet = {
    TARGET_CHAIN_DEC,
    TARGET_CHAIN_HEX,
    getState,
    getProviders,
    connect,
    disconnect,
    ensureBunkerNetChain,
    addNetworkToWallet,
    refreshBalance,
    silentRestore,
  };
})();
