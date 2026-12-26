'use strict';

const DIRECT_MAX_STEPS = 131072;
const CKPT_STRIDE = 8192;
let cancelledJobId = null;

function mod(a, m) {
  const r = a % m;
  return r < 0n ? r + m : r;
}

function modInv(a, m) {
  let t = 0n;
  let newT = 1n;
  let r = m;
  let newR = mod(a, m);
  while (newR !== 0n) {
    const q = r / newR;
    const tmpT = t - q * newT;
    t = newT;
    newT = tmpT;
    const tmpR = r - q * newR;
    r = newR;
    newR = tmpR;
  }
  if (r > 1n) throw new Error('element not invertible');
  return t < 0n ? t + m : t;
}

function ecAdd(P, Q, aCoeff, p) {
  if (!P) return Q;
  if (!Q) return P;
  const [x1, y1] = P;
  const [x2, y2] = Q;
  let lam;
  if (x1 === x2) {
    if (mod(y1 + y2, p) === 0n) return null;
    lam = mod((3n * x1 * x1 + aCoeff) * modInv(2n * y1, p), p);
  } else {
    lam = mod((y2 - y1) * modInv(x2 - x1, p), p);
  }
  const x3 = mod(lam * lam - x1 - x2, p);
  const y3 = mod(lam * (x1 - x3) - y1, p);
  return [x3, y3];
}

function ecMul(k, P, aCoeff, p) {
  let R = null;
  let Q = P;
  let s = k;
  while (s > 0n) {
    if (s & 1n) R = ecAdd(R, Q, aCoeff, p);
    Q = ecAdd(Q, Q, aCoeff, p);
    s >>= 1n;
  }
  return R;
}

async function sha256Bytes(data) {
  const bytes = typeof data === 'string' ? new TextEncoder().encode(data) : data;
  const buf = await crypto.subtle.digest('SHA-256', bytes);
  return new Uint8Array(buf);
}

function bytesToBigIntBE(u8) {
  let v = 0n;
  for (let i = 0; i < u8.length; i++) {
    v = (v << 8n) | BigInt(u8[i]);
  }
  return v;
}

function bytesToHexRaw(u8) {
  let out = '';
  for (let i = 0; i < u8.length; i++) {
    out += u8[i].toString(16).padStart(2, '0');
  }
  return out;
}

function trailingZeroBits(x, maxBits) {
  if (x === 0n) return maxBits;
  let tz = 0;
  let v = x;
  while ((v & 1n) === 0n && tz < maxBits) {
    tz++;
    v >>= 1n;
  }
  return tz;
}

function randomHex(nBytes) {
  const u8 = new Uint8Array(nBytes);
  crypto.getRandomValues(u8);
  return bytesToHexRaw(u8);
}

async function deriveStartScalars(tierSeed, minerLower, walkNonce, n) {
  const ha = await sha256Bytes(`BunkerNet-WalkA-v1|${tierSeed}|${minerLower}|${walkNonce}`);
  const hb = await sha256Bytes(`BunkerNet-WalkB-v1|${tierSeed}|${minerLower}|${walkNonce}`);
  const nMinus1 = n - 1n;
  const a0 = (bytesToBigIntBE(ha) % nMinus1) + 1n;
  const b0 = (bytesToBigIntBE(hb) % nMinus1) + 1n;
  return [a0, b0];
}

async function buildMerkleProofs(ckpts, endX, steps) {
  const totalLeaves = ckpts.length;
  let treeSize = 1;
  let depth = 0;
  while (treeSize < totalLeaves) {
    treeSize <<= 1;
    depth++;
  }

  const zeroLeaf = new Uint8Array(32);
  const level0 = new Array(treeSize);
  for (let i = 0; i < totalLeaves; i++) {
    const [ca, cb] = ckpts[i];
    level0[i] = await sha256Bytes(`BN-CKPT-V1:${i}:${ca.toString(16)}:${cb.toString(16)}`);
  }
  for (let i = totalLeaves; i < treeSize; i++) {
    level0[i] = zeroLeaf;
  }

  const layers = [level0];
  let cur = level0;
  for (let d = 0; d < depth; d++) {
    const nxt = new Array(cur.length >> 1);
    for (let i = 0; i < cur.length; i += 2) {
      const pair = new Uint8Array(64);
      pair.set(cur[i], 0);
      pair.set(cur[i + 1], 32);
      nxt[i >> 1] = await sha256Bytes(pair);
    }
    layers.push(nxt);
    cur = nxt;
  }

  const rootHex = bytesToHexRaw(layers[layers.length - 1][0]);
  const numSegs = totalLeaves - 1;
  const reqSet = new Set([0, numSegs - 1]);
  if (numSegs > 2) {
    const interior = BigInt(numSegs - 2);
    for (const tag of [1, 2]) {
      const h = await sha256Bytes(`BN-FS-${tag}|${rootHex}|${endX.toString(16)}:${steps}`);
      const top64 = bytesToBigIntBE(h.subarray(0, 8));
      const r = 1 + Number(top64 % interior);
      reqSet.add(r);
    }
  }

  const merklePath = (leafIdx) => {
    const sibs = [];
    let idx = leafIdx;
    for (let d = 0; d < depth; d++) {
      sibs.push('0x' + bytesToHexRaw(layers[d][idx ^ 1]));
      idx >>= 1;
    }
    return sibs;
  };

  const sortedSegs = Array.from(reqSet).sort((a, b) => a - b);
  const segmentProofs = sortedSegs.map((segIdx) => {
    const [sa, sb] = ckpts[segIdx];
    const [ea, eb] = ckpts[segIdx + 1];
    return {
      segIdx,
      startA: '0x' + sa.toString(16),
      startB: '0x' + sb.toString(16),
      endA: '0x' + ea.toString(16),
      endB: '0x' + eb.toString(16),
      proofStart: merklePath(segIdx),
      proofEnd: merklePath(segIdx + 1),
    };
  });

  return { ckptRoot: '0x' + rootHex, segmentProofs };
}

async function runMineJob(msg) {
  const { jobId, tier, wallet, targetBits, batchSize = 8 } = msg;
  const t0 = performance.now();
  const walletLower = String(wallet).trim().toLowerCase();
  const c = tier.curve;
  const p = BigInt(c.p);
  const aCoeff = BigInt(c.a);
  const n = BigInt(c.n);
  const G = [BigInt(c.gx), BigInt(c.gy)];
  const Q = [BigInt(c.qx), BigInt(c.qy)];
  const bits = Number(tier.bits);
  const tierSeed = tier.tierSeed;

  const rxTbl = tier.stepTable.map((s) => BigInt(s.rx));
  const ryTbl = tier.stepTable.map((s) => BigInt(s.ry));
  const uTbl = tier.stepTable.map((s) => BigInt(s.u));
  const vTbl = tier.stepTable.map((s) => BigInt(s.v));

  const mask = (1n << BigInt(targetBits)) - 1n;
  const baseNonce = randomHex(6);
  const nonces = [];
  const xs = new Array(batchSize);
  const ys = new Array(batchSize);
  const as = new Array(batchSize);
  const bs = new Array(batchSize);
  const ckpts = new Array(batchSize);

  for (let i = 0; i < batchSize; i++) {
    const wn = `${baseNonce}-${i}`;
    nonces.push(wn);
    let [a0, b0] = await deriveStartScalars(tierSeed, walletLower, wn, n);
    let P0 = ecAdd(ecMul(a0, G, aCoeff, p), ecMul(b0, Q, aCoeff, p), aCoeff, p);
    if (!P0) {
      a0 = (a0 + 1n) % n;
      P0 = ecAdd(ecMul(a0, G, aCoeff, p), ecMul(b0, Q, aCoeff, p), aCoeff, p);
    }
    xs[i] = P0[0];
    ys[i] = P0[1];
    as[i] = a0;
    bs[i] = b0;
    ckpts[i] = [[a0, b0]];
  }

  let steps = 0;
  let bestZeroBits = 0;
  const dens = new Array(batchSize);
  const nums = new Array(batchSize);
  const prefix = new Array(batchSize);
  const js = new Array(batchSize);

  while (true) {
    if (cancelledJobId === jobId) {
      self.postMessage({ type: 'cancelled', jobId });
      return;
    }

    steps++;
    let prod = 1n;
    let hasSpecial = false;

    for (let i = 0; i < batchSize; i++) {
      const x = xs[i];
      const j = Number(((x >> 16n) ^ (x >> 29n) ^ (x >> 41n)) & 31n);
      js[i] = j;
      let dx = rxTbl[j] - x;
      if (dx < 0n) dx += p;
      if (dx === 0n) {
        hasSpecial = true;
        dens[i] = 1n;
        nums[i] = 0n;
      } else {
        dens[i] = dx;
        let dy = ryTbl[j] - ys[i];
        if (dy < 0n) dy += p;
        nums[i] = dy;
      }
      prefix[i] = prod;
      prod = (prod * dens[i]) % p;
    }

    let invAll = modInv(prod, p);
    for (let i = batchSize - 1; i >= 0; i--) {
      const invDx = (invAll * prefix[i]) % p;
      invAll = (invAll * dens[i]) % p;
      const j = js[i];
      if (hasSpecial && xs[i] === rxTbl[j]) {
        let Pnext = ecAdd([xs[i], ys[i]], [rxTbl[j], ryTbl[j]], aCoeff, p);
        if (!Pnext) {
          as[i] = (as[i] + 1n) % n;
          Pnext = ecAdd([xs[i], ys[i]], G, aCoeff, p);
        } else {
          as[i] = (as[i] + uTbl[j]) % n;
          bs[i] = (bs[i] + vTbl[j]) % n;
        }
        xs[i] = Pnext[0];
        ys[i] = Pnext[1];
      } else {
        const lam = (nums[i] * invDx) % p;
        const nx = mod(lam * lam - xs[i] - rxTbl[j], p);
        const ny = mod(lam * (xs[i] - nx) - ys[i], p);
        xs[i] = nx;
        ys[i] = ny;
        let na = as[i] + uTbl[j];
        if (na >= n) na -= n;
        let nb = bs[i] + vTbl[j];
        if (nb >= n) nb -= n;
        as[i] = na;
        bs[i] = nb;
      }
    }

    const isStride = (steps % CKPT_STRIDE) === 0;
    if (isStride) {
      for (let i = 0; i < batchSize; i++) {
        ckpts[i].push([as[i], bs[i]]);
      }
    }

    for (let i = 0; i < batchSize; i++) {
      if ((xs[i] & 255n) === 0n) {
        const zNow = trailingZeroBits(xs[i], bits);
        if (zNow > bestZeroBits) bestZeroBits = zNow;
      }
      if ((xs[i] & mask) === 0n) {
        if (!isStride && steps > DIRECT_MAX_STEPS) {
          ckpts[i].push([as[i], bs[i]]);
        }
        const payload = {
          miner: walletLower,
          tierId: tier.id,
          walkNonce: nonces[i],
          steps,
          endA: '0x' + as[i].toString(16),
          endB: '0x' + bs[i].toString(16),
          endX: '0x' + xs[i].toString(16),
          endY: '0x' + ys[i].toString(16),
        };
        if (steps > DIRECT_MAX_STEPS) {
          const mp = await buildMerkleProofs(ckpts[i], xs[i], steps);
          payload.ckptRoot = mp.ckptRoot;
          payload.segmentProofs = mp.segmentProofs;
        }
        const elapsedMs = Math.max(1, Math.round(performance.now() - t0));
        const zbits = trailingZeroBits(xs[i], bits);
        self.postMessage({
          type: 'found',
          jobId,
          payload,
          zeroBits: zbits,
          walkSteps: steps,
          totalSteps: steps * batchSize,
          elapsedMs,
        });
        return;
      }
    }

    if ((steps & 1023) === 0) {
      const elapsedSec = Math.max(0.001, (performance.now() - t0) / 1000);
      const totalSteps = steps * batchSize;
      self.postMessage({
        type: 'progress',
        jobId,
        walkSteps: steps,
        totalSteps,
        stepsPerSec: Math.round(totalSteps / elapsedSec),
        bestZeroBits,
        sampleBranch: js[0],
        sampleX: '0x' + xs[0].toString(16).padStart(12, '0').slice(0, 12),
      });
      // Yield briefly to allow 'stop' messages to be processed
      await new Promise((r) => setTimeout(r, 0));
    }
  }
}

self.onmessage = (ev) => {
  const msg = ev.data || {};
  if (msg.cmd === 'stop') {
    cancelledJobId = msg.jobId || cancelledJobId;
    return;
  }
  if (msg.cmd === 'mine') {
    runMineJob(msg).catch((err) => {
      self.postMessage({ type: 'error', jobId: msg.jobId, error: err?.message || String(err) });
    });
  }
};
