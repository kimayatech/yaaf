#!/usr/bin/env bash
# Adds gVisor and its RuntimeClass to a kind cluster with one node, for tests of the
# gke-gvisor driver: e2e/kind-gvisor.sh <cluster>
set -euo pipefail
node=$1-control-plane
release=20261222
sum=31e62ce6ba3725149fc4f9012794d5922fde798af6961ef17f39021f71fcf18e5db670dc0963fd79d816c88cb4efd883e3e8c329399363eb27f4bc25f8a8930c
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
curl -fsSL --retry 5 -o "$dir/gvisor.tar.bz2" "https://storage.googleapis.com/gvisor/releases/release/$release/x86_64/gvisor.tar.bz2"
echo "$sum  $dir/gvisor.tar.bz2" | sha512sum --check --quiet
mkdir "$dir/bin"
tar -xjf "$dir/gvisor.tar.bz2" -C "$dir/bin"
docker cp -q "$dir/bin/." "$node:/usr/local/bin/"
docker exec -i "$node" sh -c 'cat >> /etc/containerd/config.toml && systemctl restart containerd' <<'TOML'

[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
TOML
kubectl --context "kind-$1" wait --for=condition=Ready node --all --timeout=60s
kubectl --context "kind-$1" apply -f - <<'YAML'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
YAML
