#!/usr/bin/env bash
# Regenerates ../vectors-*.jsonl from the XMSS reference implementation
# (https://github.com/XMSS/xmss-reference, CC0) in a throwaway Debian
# container. See ../README.md. Usage, from any directory:
#
#   pkg/pqcrypto/xmss/testdata/refgen/gen.sh
#
# Needs docker and network access (apt and git inside the container).
set -euo pipefail

REF_COMMIT=171ccbd26f098542a67eb5d2b128281c80bd71a6
IMAGE=debian:bookworm-slim

here=$(cd "$(dirname "$0")" && pwd)
out=$(cd "$here/.." && pwd)

# Leaves signed for the full h = 16 set: first leaves, the middle, the
# IIP-66 standby threshold and the last leaves (65535 is the final leaf).
leaves16=(0 1 2 1023 32767 32768 59999 60000 65533 65534 65535)
# Every leaf of the h = 4 set.
leaves4=$(seq 0 15)

docker run --rm -i \
  -v "$here:/refgen:ro" -v "$out:/out" \
  -e REF_COMMIT="$REF_COMMIT" \
  -e LEAVES16="${leaves16[*]}" -e LEAVES4="$leaves4" \
  "$IMAGE" bash -euo pipefail <<'EOF'
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends ca-certificates git gcc libc6-dev libssl-dev >/dev/null
git clone -q https://github.com/XMSS/xmss-reference /src
cd /src
git checkout -q "$REF_COMMIT"
# The reference refuses to sign the last leaf 2^h - 1 (it wipes the key and
# emits index 0xFFFFFFFF); RFC 8391 and IIP-66 allow it. Patch only that check.
git apply /refgen/last-leaf.diff
mkdir -p gen
cp /refgen/gen_vectors.c gen/
gcc -O3 -o gen/gen_vectors gen/gen_vectors.c params.c hash.c fips202.c \
  hash_address.c randombytes.c wots.c xmss.c xmss_core.c xmss_commons.c utils.c -lcrypto

# One process per leaf (each recomputes the key pair and the whole tree, as
# xmss_core.c does), run in parallel. Every process must exit 0 and print
# exactly the shared key header plus the line of its own leaf; only then is
# the output file replaced.
gen_set() {
  local set=$1 dst=$2; shift 2
  local first=$1 tmp idx pid failed=0
  local -a pids=()
  tmp=$(mktemp -d)
  for idx in "$@"; do
    ./gen/gen_vectors "$set" "$idx" >"$tmp/$idx.jsonl" &
    pids+=("$!")
  done
  for pid in "${pids[@]}"; do
    wait "$pid" || failed=1
  done
  if [ "$failed" -ne 0 ]; then
    echo "gen_vectors failed for $set" >&2
    return 1
  fi
  for idx in "$@"; do
    if [ "$(wc -l <"$tmp/$idx.jsonl")" -ne 2 ] ||
      ! cmp -s <(head -n1 "$tmp/$first.jsonl") <(head -n1 "$tmp/$idx.jsonl") ||
      [[ "$(sed -n 2p "$tmp/$idx.jsonl")" != "{\"idx\":$idx,"* ]]; then
      echo "unexpected output for $set leaf $idx" >&2
      return 1
    fi
  done
  {
    head -n1 "$tmp/$first.jsonl"
    for idx in "$@"; do sed -n 2p "$tmp/$idx.jsonl"; done
  } >"$dst.tmp"
  mv "$dst.tmp" "$dst"
}
gen_set sha2_4_192 /out/vectors-sha2_4_192.jsonl $LEAVES4
gen_set sha2_16_192 /out/vectors-sha2_16_192.jsonl $LEAVES16
echo "reference commit: $(git rev-parse HEAD)"
echo "patched xmss_core.c sha256: $(sha256sum xmss_core.c | cut -d' ' -f1)"
EOF
