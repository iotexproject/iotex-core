# BunkerNet v2 Production / Netcup Deployment Bundle

This directory provides a 100% self-contained, cloud-agnostic deployment layout for the **IoTeX BunkerNet v2** live stack:

- **BunkerNet Hub** (`ChainID=3`, `EVMNetworkID=4691`, JSON-RPC `:8545`, gRPC `:14014`)
- **Subnet `0x9001` (`CompactMQ-GF256`)** (`ChainID=3001`, `EVMNetworkID=46911`, JSON-RPC `:8555` + isolated Unix-socket PQ consensus sidecar)
- **Subnet `0x9002` (`Alice-WOTS-Quorum`)** (`ChainID=3002`, `EVMNetworkID=46912`, JSON-RPC `:8565` + isolated Unix-socket PQ consensus sidecar)
- **Continuous Background Checkpoint Relayer** anchoring Sidecar-signed `VerifyQC` checkpoints into Hub `LightClientRegistry` (`0x67000C` RV64IM sandbox)
- **Live Telemetry, Faucet, Sponsored Relayer & CORS JSON-RPC Proxy API** (`:8080`)

## Hardware & OS Requirements (Netcup RS / Root Server or Any Ubuntu 24.04 x86_64 VM)

- **OS:** Ubuntu 24.04 LTS (`x86_64`)
- **CPU:** 4+ vCPU with hardware SHA extensions (`sha_ni` recommended; verify with `lscpu | grep sha_ni`)
- **RAM:** 8 GB minimum (16–32 GB recommended for smooth multi-chain DB caching)
- **Disk:** 40 GB+ NVMe SSD
- **Toolchain:** Go 1.24+ (tested on Go 1.26.0), `gcc` / `build-essential`, `git`

## 10-Minute Netcup Migration Guide (Single-Host)

### 1. Prepare Ubuntu 24.04 Host

```bash
sudo apt-get update && sudo apt-get install -y build-essential git curl jq ufw
```

Install Go (if `/usr/local/go/bin/go` is not already installed):

```bash
curl -fsSL https://go.dev/dl/go1.26.0.linux-amd64.tar.gz | sudo tar -C /usr/local -xz
echo 'export PATH=$PATH:/usr/local/go/bin' | sudo tee /etc/profile.d/go.sh
export PATH=$PATH:/usr/local/go/bin
```

### 2. Clone Repository & Run Installer

```bash
sudo mkdir -p /opt/bunkernet
sudo chown "$(id -u):$(id -g)" /opt/bunkernet
git clone -b pqai https://github.com/iotexproject/iotex-core.git /opt/bunkernet/iotex-core
cd /opt/bunkernet/iotex-core
sudo ./deploy/bunkernet/install.sh
```

`install.sh` is fully idempotent:
1. Creates the `bunkernet` system user and `/var/lib/bunkernet` persistent state directory.
2. Compiles `/usr/local/bin/bunkernet-stack` from `./tools/bunkernet-stack`.
3. Installs `/etc/systemd/system/bunkernet-stack.service`.
4. Reloads systemd and restarts `bunkernet-stack.service`.

### 3. Open Firewall Ports

```bash
sudo ufw allow 22/tcp
sudo ufw allow 8080/tcp   # Telemetry / Faucet / Relayer / CORS RPC Proxy
sudo ufw allow 8545/tcp   # Hub EVM JSON-RPC (Chain 4691)
sudo ufw allow 8555/tcp   # Subnet 0x9001 JSON-RPC (Chain 46911)
sudo ufw allow 8565/tcp   # Subnet 0x9002 JSON-RPC (Chain 46912)
sudo ufw allow 14014/tcp  # Hub gRPC
sudo ufw enable
```

### 4. Optional Environment Overrides (`/etc/bunkernet/stack.env`)

Create `/etc/bunkernet/stack.env` to customize ports, intervals, or the advertised public hostname/IP:

```env
BUNKERNET_DATA_DIR=/var/lib/bunkernet
BUNKERNET_PUBLIC_HOST=rpc.bunkerpq.ai
BUNKERNET_HUB_RPC_PORT=8545
BUNKERNET_HUB_GRPC_PORT=14014
BUNKERNET_SUBNET_9001_RPC_PORT=8555
BUNKERNET_SUBNET_9002_RPC_PORT=8565
BUNKERNET_API_PORT=8080
BUNKERNET_BLOCK_INTERVAL=2500ms
BUNKERNET_CHECKPOINT_INTERVAL=20s
```

Then restart:

```bash
sudo systemctl restart bunkernet-stack
```

### 5. Optional HTTPS Reverse Proxy (Caddy)

```caddyfile
rpc.bunkerpq.ai {
    reverse_proxy 127.0.0.1:8080
}
```

Port `8080` serves `/api/health`, `/api/network`, `/api/faucet`, `/api/relay-cipher-tx`, `/rpc` (Hub), `/rpc/9001`, and `/rpc/9002` with CORS headers enabled.

## 2-Host Split Option (High-Throughput Netcup Setup)

To separate frontend/reverse-proxy/API traffic from the consensus & blockchain node:

1. **Host A (Chain + Sidecar + Relayer Node):** Run `bunkernet-stack.service` with `8545`, `8555`, `8565`, `8080`, `14014` restricted to Host B's private/WireGuard IP.
2. **Host B (Edge Proxy / Web Gateway):** Terminate TLS (Caddy/Nginx) and proxy `/api/*` and `/rpc*` to `http://<HOST_A_PRIVATE_IP>:8080` (and optionally serve static `bunkerpq-web` assets directly).

## Persistence & Backup

All persistent state lives under `/var/lib/bunkernet`:
- `keys.json` (mode `0600`) — deterministic deployer, faucet, relayer, actor, and PQ anchor keys. **Back up securely and never commit to git.**
- `sidecar-keys.json` (mode `0600`) — cached PQ committee keys for instant restarts.
- `state.json` — deployed contract addresses, registered schemes/subnets, and activity ring buffer.
- `hub/`, `subnet-9001/`, `subnet-9002/` — on-disk blockchain & trie DBs.
- `sockets/` — mode `0600` Unix domain sockets for the PQ consensus sidecars.

To migrate an existing node with zero state loss:
```bash
sudo systemctl stop bunkernet-stack
rsync -avz /var/lib/bunkernet/ newhost:/var/lib/bunkernet/
```
Then start `bunkernet-stack.service` on the new host; bootstrap automatically detects the persisted state and resumes advancing blocks and checkpoints.

## Blockscout Explorer, Nginx Gateway & Live Website

This directory also includes the portable explorer, reverse proxy, and live dashboard assets:

- `deploy/bunkernet/blockscout/` (`docker-compose.yml`, `.env.example`) — self-hosted open-source Blockscout v2 indexing Hub Chain `4691` (UI `:3000`, API `:4000`).
- `deploy/bunkernet/nginx/bunkernet.conf` — Nginx reverse proxy serving the static site (`/`), Hub & Subnet JSON-RPC (`/rpc`, `/rpc/subnet-9001`, `/rpc/subnet-9002`), live API (`/api/`), and `/explorer` redirect.
- `deploy/bunkernet/web/` — BunkerNet v2 live website (10s polling of `/api/network` & `/rpc`, live Hub & Subnet cards, activity feed with Blockscout links, and interactive Test Gas Faucet).

To launch Blockscout + Web + Nginx on a Netcup host (or on Host B in a 2-host split):

```bash
# 1. Install Nginx + Docker Compose
sudo apt-get install -y nginx docker.io docker-compose-v2

# 2. Deploy static website
sudo mkdir -p /var/www/bunkernet
sudo rsync -a --delete ./deploy/bunkernet/web/ /var/www/bunkernet/
sudo chown -R www-data:www-data /var/www/bunkernet

# 3. Install Nginx site
sudo cp ./deploy/bunkernet/nginx/bunkernet.conf /etc/nginx/sites-available/bunkernet.conf
sudo ln -sf /etc/nginx/sites-available/bunkernet.conf /etc/nginx/sites-enabled/bunkernet.conf
sudo rm -f /etc/nginx/sites-enabled/default
sudo nginx -t && sudo systemctl reload nginx

# 4. Launch Blockscout (set EXPLORER_HOST and PUBLIC_HUB_RPC_URL in .env)
cd ./deploy/bunkernet/blockscout
cp .env.example .env
# Edit .env: set EXPLORER_HOST=<PUBLIC_IP_OR_DOMAIN>, HUB_RPC_URL=http://host.docker.internal:8545 (or Host A IP)
sudo docker compose up -d
```

## Verification Commands

```bash
curl -s http://127.0.0.1:8080/api/health | jq .
curl -s http://127.0.0.1:8080/api/network | jq '{chainId,hubHeight,subnet9001Height,subnet9002Height,contracts,suites:(.suites|length),subnets:(.subnets|map({id,name,status,finalizedHeight,checkpoints,qcBytes,lastVerifyGas}))}'
curl -s -X POST http://127.0.0.1:8545 -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'
curl -s -X POST http://127.0.0.1:8555 -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'
curl -s -X POST http://127.0.0.1:8565 -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'
```
