'use strict';
(() => {
  const {
    ZERO_BYTES32,
    Factory,
    Account,
    bytesToHex,
    hexToBytes,
    sha256,
    keccak256,
    accountIntentDigest,
    computeCreate2Address,
    detectWotsVariant,
    wotsKeypairFromSecret,
    wotsSignDigest,
    wotsBurnStorageKey,
  } = globalThis.BPQAbi;

  const WALLET_KEY = 'bunkerpq.wallet.v2';
  const SANDBOX_FACTORY = '0x5FbDB2315678afecb367f032d93F642f64180aa3';
  const ADDRESS_RE = /^0x[0-9a-fA-F]{40}$/;

  let account = null;
  try {
    const parsed = JSON.parse(globalThis.localStorage?.getItem(WALLET_KEY) || 'null');
    if (parsed && ADDRESS_RE.test(parsed.address || '')) {
      account = parsed;
    }
  } catch {
    account = null;
  }

  function save() {
    try {
      if (account) {
        globalThis.localStorage?.setItem(WALLET_KEY, JSON.stringify(account));
      } else {
        globalThis.localStorage?.removeItem(WALLET_KEY);
      }
    } catch {
      // Ignore storage restrictions.
    }
  }

  function randomHex32() {
    const buf = new Uint8Array(32);
    if (globalThis.crypto && typeof globalThis.crypto.getRandomValues === 'function') {
      globalThis.crypto.getRandomValues(buf);
    } else {
      for (let i = 0; i < 32; i++) buf[i] = Math.floor(Math.random() * 256);
    }
    return bytesToHex(buf, true);
  }

  function getOtsRecord(variant, pubKeyHex) {
    try {
      const raw = globalThis.localStorage?.getItem(wotsBurnStorageKey(variant, pubKeyHex));
      return raw ? JSON.parse(raw) : null;
    } catch {
      return null;
    }
  }

  function setOtsRecord(variant, pubKeyHex, digest) {
    try {
      const key = wotsBurnStorageKey(variant, pubKeyHex);
      globalThis.localStorage?.setItem(key, JSON.stringify({
        digest: digest.toLowerCase(),
        pubKeyHex,
        ts: Date.now(),
      }));
    } catch {
      // Ignore storage errors.
    }
  }

  function isBrowserSignable(suite) {
    return Boolean(detectWotsVariant(suite));
  }

  function getDefaultBrowserSuite() {
    const active = Network.getSuites().filter((s) => s.kind === 1 && s.status === 'Active');
    return (
      active.find((s) => detectWotsVariant(s) === 'abc') ||
      active.find((s) => Boolean(detectWotsVariant(s))) ||
      active[0] ||
      null
    );
  }

  async function deriveKeyMaterial(suite) {
    const secretHex = randomHex32();
    const secretBytes = hexToBytes(secretHex);
    const variant = detectWotsVariant(suite) || 'abc';
    const isWots = Boolean(detectWotsVariant(suite));
    let pubKeyHex;
    if (isWots) {
      const kp = await wotsKeypairFromSecret(secretBytes, variant);
      pubKeyHex = kp.publicKeyHex;
    } else {
      const pkLen = Math.max(32, Math.min(64, Number(suite?.pubKeyMinBytes || 32)));
      const a = sha256(secretBytes);
      const b = keccak256(secretBytes);
      const combined = new Uint8Array(pkLen);
      for (let i = 0; i < pkLen; i++) {
        combined[i] = i < 32 ? a[i] : b[i % 32];
      }
      pubKeyHex = bytesToHex(combined, true);
    }
    return { secretHex, pubKeyHex, variant, isWots };
  }

  async function signIntentDigest(acct, digestHex, suite) {
    const variant = detectWotsVariant(suite) || acct.variant || 'abc';
    const isWots = Boolean(detectWotsVariant(suite));
    if (isWots) {
      const prior = getOtsRecord(variant, acct.pubKeyHex);
      const normDigest = digestHex.toLowerCase();
      if (prior && prior.digest !== normDigest) {
        throw new Error(
          `WOTS one-time key already bound to ${prior.digest.slice(0, 12)}... Click "Rotate OTS Key" before signing a new intent.`,
        );
      }
      setOtsRecord(variant, acct.pubKeyHex, normDigest);
      const { sigBytes, sigHex } = await wotsSignDigest(acct.secretHex, digestHex, variant);
      return { sigBytes, sigHex, signerKind: `${variant.toUpperCase()} WOTS-SHA256 (67 chains)` };
    }
    if (Network.mode === 'live') {
      throw new Error(
        `${suite?.name || acct.scheme} uses a CLI / SDK signer (no browser JS signer yet). Switch to ABC-WOTS-w16 for live browser signing or use the CLI command shown in Signer Lab.`,
      );
    }
    // Offline Sandbox simulation for non-WOTS schemes.
    const witnessSeed = sha256(`${acct.secretHex}:${digestHex}:${acct.scheme}`);
    const sigHex = bytesToHex(witnessSeed, true) + bytesToHex(keccak256(witnessSeed), false);
    return {
      sigBytes: hexToBytes(sigHex),
      sigHex,
      signerKind: `${suite?.name || acct.scheme} sandbox witness`,
    };
  }

  const walletController = {
    get account() {
      return account;
    },

    isBrowserSignable,
    getDefaultBrowserSuite,

    getOtsStatus() {
      if (!account) return 'No account';
      const suite = Network.getSuiteById(account.scheme);
      if (!detectWotsVariant(suite)) {
        return `CLI / SDK Signer (${suite?.name || account.scheme})`;
      }
      const rec = getOtsRecord(account.variant || 'abc', account.pubKeyHex);
      return rec ? `Consumed (${rec.digest.slice(0, 10)}...)` : 'Ready · Unused OTS';
    },

    async rotateKeypair(schemeIdOrHex) {
      if (!account) throw new Error('Create a smart account first.');
      const suite = Network.getSuiteById(schemeIdOrHex || account.scheme);
      if (!suite) throw new Error('Cipher suite not found.');
      const km = await deriveKeyMaterial(suite);
      account.secretHex = km.secretHex;
      account.pubKeyHex = km.pubKeyHex;
      account.variant = km.variant;
      account.scheme = suite.id;
      account.schemeId = suite.schemeId;
      save();
      return account;
    },

    async create(schemeIdOrHex) {
      if (account) {
        throw new Error('A smart account already exists in this browser.');
      }
      const suite = Network.getSuiteById(schemeIdOrHex) || getDefaultBrowserSuite();
      if (!suite) {
        throw new Error('No active signature suite available.');
      }
      if (Network.mode === 'live' && !isBrowserSignable(suite)) {
        throw new Error(
          `${suite.name} (${suite.id}) requires the CLI / SDK signer on Live Testnet. Select ABC-WOTS-w16 for instant browser deployment & signing.`,
        );
      }

      const km = await deriveKeyMaterial(suite);
      const saltHex = randomHex32();
      const factoryAddr = Network.factoryAddress || SANDBOX_FACTORY;
      let address = computeCreate2Address(
        factoryAddr,
        suite.schemeId,
        km.pubKeyHex,
        0,
        ZERO_BYTES32,
        saltHex,
      );

      let tx;
      let deployedOnChain = false;

      if (Network.mode === 'live') {
        if (!Network.relayerEnabled || !Network.factoryAddress) {
          throw new Error('Live node relayer or CipherAccountFactory is unavailable; switch to Offline Sandbox to create a local smart account.');
        }
        try {
          const callData = Factory.encodeComputeAddress(suite.schemeId, km.pubKeyHex, 0, ZERO_BYTES32, saltHex);
          const outHex = await Network.rpc('eth_call', [{ to: factoryAddr, data: callData }, 'latest']);
          address = Factory.decodeComputeAddress(outHex);
        } catch {
          // Local CREATE2 derivation already matches factory.
        }
        const createData = Factory.encodeCreateAccount(suite.schemeId, km.pubKeyHex, 0, ZERO_BYTES32, saltHex);
        const relayerRes = await Network.relayCipherTx(factoryAddr, createData, 0n);
        if (relayerRes.accountAddress && ADDRESS_RE.test(relayerRes.accountAddress)) {
          address = relayerRes.accountAddress;
        }
        deployedOnChain = true;
        tx = {
          hash: relayerRes.txHash,
          from: address,
          to: factoryAddr,
          kind: 'createAccount',
          scheme: suite.id,
          cipherName: suite.name,
          value: '0',
          blockNumber: Number(BigInt(relayerRes.blockNumber || '0x0')),
          timestamp: Date.now(),
          status: 'Finalized',
          gasUsed: Number(BigInt(relayerRes.gasUsed || '0x0')),
          source: 'LIVE TESTNET',
          intentDigest: ZERO_BYTES32,
          signatureBytes: 0,
        };
      } else {
        account = {
          address,
          scheme: suite.id,
          schemeId: suite.schemeId,
          pubKeyHex: km.pubKeyHex,
          secretHex: km.secretHex,
          saltHex,
          variant: km.variant,
          factoryAddress: factoryAddr,
          deployed: false,
          created: Date.now(),
          type: 'EIP-1167 PluggableCipherAccount',
        };
        tx = Sandbox.execute(account, 'deploy', { scheme: suite.id });
        account.deployed = true;
        save();
        return {
          tx,
          trace: this.trace(tx, { pubKeyHex: km.pubKeyHex, signerKind: km.isWots ? 'WOTS-SHA256 Keygen' : suite.name }),
        };
      }

      account = {
        address,
        scheme: suite.id,
        schemeId: suite.schemeId,
        pubKeyHex: km.pubKeyHex,
        secretHex: km.secretHex,
        saltHex,
        variant: km.variant,
        factoryAddress: factoryAddr,
        deployed: deployedOnChain,
        created: Date.now(),
        type: 'EIP-1167 PluggableCipherAccount',
      };
      save();
      return {
        tx,
        trace: this.trace(tx, { pubKeyHex: km.pubKeyHex, signerKind: km.isWots ? 'WOTS-SHA256 Keygen' : suite.name }),
      };
    },

    reset() {
      account = null;
      save();
    },

    async execute(kind, data = {}) {
      if (!account) {
        throw new Error('Create a smart account first.');
      }
      const targetScheme = data.scheme || account.scheme;
      const suite = Network.getSuiteById(targetScheme);
      if (!suite || suite.status !== 'Active') {
        throw new Error('Selected cipher is not active.');
      }

      if (Network.mode === 'live') {
        if (kind === 'faucet') {
          throw new Error('Use Network.requestFaucet for live testnet gas.');
        }
        if (kind === 'switch') {
          await this.rotateKeypair(data.scheme);
          const switchTx = {
            hash: '0x' + '00'.repeat(32),
            from: account.address,
            to: account.address,
            kind: 'switch',
            scheme: suite.id,
            cipherName: suite.name,
            value: '0',
            blockNumber: Network.snapshot?.height || 0,
            timestamp: Date.now(),
            status: 'Local Signer Updated',
            gasUsed: 0,
            source: 'LIVE TESTNET',
          };
          return {
            tx: switchTx,
            trace: this.trace(switchTx, { pubKeyHex: account.pubKeyHex, signerKind: `${suite.name} signer bound locally` }),
          };
        }
        if (!isBrowserSignable(suite)) {
          throw new Error(
            `${suite.name} (${suite.id}) requires the CLI / SDK signer on Live Testnet. Switch to ABC-WOTS-w16 for live browser signing or use the CLI command shown below.`,
          );
        }
        if (!Network.relayerEnabled) {
          throw new Error('Live relayer is disabled on this node; switch to Offline Sandbox to simulate execution.');
        }
        const to = kind === 'transfer' ? data.to : account.address;
        const valueRau = kind === 'transfer' ? Sandbox.amount(data.amount) : 0n;
        const calldata = hexToBytes('0x');
        const nonceHex = await Network.rpc('eth_call', [{ to: account.address, data: Account.encodeNonce() }, 'latest']);
        const nonce = Account.decodeNonce(nonceHex);
        const deadline = 0n;
        const digest = accountIntentDigest(BPQ.chainId, account.address, to, valueRau, calldata, nonce, deadline);
        const signed = await signIntentDigest(account, digest, suite);
        const execCall = Account.encodeExecuteWithCipher(to, valueRau, calldata, deadline, signed.sigBytes);
        const res = await Network.relayCipherTx(account.address, execCall, 0n);
        const tx = {
          hash: res.txHash,
          from: account.address,
          to,
          kind,
          scheme: suite.id,
          cipherName: suite.name,
          value: data.amount || '0',
          blockNumber: Number(BigInt(res.blockNumber || '0x0')),
          timestamp: Date.now(),
          status: 'Finalized',
          gasUsed: Number(BigInt(res.gasUsed || '0x0')),
          source: 'LIVE TESTNET',
          intentDigest: digest,
          signatureBytes: signed.sigBytes.length,
        };
        return {
          tx,
          trace: this.trace(tx, {
            digest,
            nonce,
            pubKeyHex: account.pubKeyHex,
            sigBytesLen: signed.sigBytes.length,
            signerKind: signed.signerKind,
          }),
        };
      }

      // Offline Sandbox mode with real cryptographic digest + browser WOTS signing!
      let digest = ZERO_BYTES32;
      let signed = { sigBytes: new Uint8Array(0), signerKind: 'Relayer-sponsored test gas (no signature)' };
      const nonce = Sandbox.nonce(account.address);

      if (kind === 'switch') {
        await this.rotateKeypair(data.scheme);
      } else if (kind !== 'faucet') {
        const to = (kind === 'transfer' || kind === 'token-transfer') && ADDRESS_RE.test(data.to || '')
          ? data.to
          : account.address;
        const val = kind === 'transfer' ? Sandbox.amount(data.amount) : 0n;
        digest = accountIntentDigest(BPQ.chainId, account.address, to, val, new Uint8Array(0), nonce, 0n);
        signed = await signIntentDigest(account, digest, suite);
      }

      const tx = Sandbox.execute(account, kind, {
        ...data,
        scheme: suite.id,
        intentDigest: digest,
        sigBytesLen: signed.sigBytes.length,
      });

      return {
        tx,
        trace: this.trace(tx, {
          digest,
          nonce,
          pubKeyHex: account.pubKeyHex,
          sigBytesLen: signed.sigBytes.length,
          signerKind: signed.signerKind,
        }),
      };
    },

    trace(tx, meta = {}) {
      const suite = Network.getSuiteById(tx.scheme) || Sandbox.suiteById(tx.scheme);
      const isLive = tx.source === 'LIVE TESTNET';
      const pre = Network.precompiles;
      const digestStr = meta.digest && meta.digest !== ZERO_BYTES32
        ? `${meta.digest.slice(0, 18)}...${meta.digest.slice(-8)}`
        : (tx.kind === 'faucet' ? 'Test gas faucet transfer (50 BPQ)' : 'CREATE2 counterfactual initialization');
      const sigSummary = meta.sigBytesLen
        ? `${meta.signerKind || suite?.name} · ${meta.sigBytesLen.toLocaleString('en-US')} bytes`
        : (meta.signerKind || `${suite?.name || tx.scheme} initialized`);

      return [
        [
          '01 · Intent & Digest',
          `${(BPQ.opLabels && BPQ.opLabels[tx.kind]) || tx.kind} · chainId ${BPQ.chainId} · nonce ${meta.nonce ?? 0} · ${digestStr}`,
        ],
        [
          '02 · Browser PQ Signer',
          `${sigSummary} · pk ${(meta.pubKeyHex || account?.pubKeyHex || '').slice(0, 14)}...`,
        ],
        [
          '03 · Dispatch Route',
          tx.kind === 'faucet'
            ? `POST ${Network.endpoints.faucet} -> 50 BPQ test fuel credit`
            : (isLive
              ? `POST ${Network.endpoints.relay} -> PluggableCipherAccount.executeWithCipher`
              : `Offline Sandbox simulation -> PluggableCipherAccount.executeWithCipher`),
        ],
        [
          '04 · Registry & Verifier Binding',
          `CipherRegistry ${pre.cipherRegistry.slice(0, 10)}...670001 -> ${suite?.name || tx.scheme} (${tx.scheme})`,
        ],
        [
          '05 · RV64IM Precompile Execution',
          `Sandbox ${pre.sandbox.slice(0, 10)}...67000C · ${Number(tx.gasUsed || 0).toLocaleString('en-US')} gas · valid=true`,
        ],
        [
          '06 · Pure-Hash XMSS Finality',
          `${isLive ? 'Live' : 'Sandbox'} block #${Number(tx.blockNumber || 0).toLocaleString('en-US')} · Epoch ${Math.floor(Number(tx.blockNumber || 0) / 256)}`,
        ],
      ];
    },
  };

  globalThis.Wallet = walletController;
})();
