#!/usr/bin/env bash
# Installs what the stand needs on a plain Linux amd64 host with working netfilter and BPF (a Debian
# 13 VM or server). Run as root. Idempotent. Every binary is verified against the checksum its
# project publishes. Called by remote.sh; usable by hand.
set -euo pipefail

KIND_VERSION=${KIND_VERSION:-v0.33.0}    # e2e.yaml pins the kind CLI and the node image together
KUBECTL_VERSION=${KUBECTL_VERSION:-v1.37.4}
HELM_VERSION=${HELM_VERSION:-v4.3.3}
YQ_VERSION=${YQ_VERSION:-v4.55.1}
GO_VERSION=${GO_VERSION:-go1.27.5}       # go.mod toolchain
BIN=/usr/local/bin

log() { printf '==> %s\n' "$*" >&2; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

export DEBIAN_FRONTEND=noninteractive
if ! command -v docker >/dev/null || ! docker buildx version >/dev/null 2>&1; then
  log "apt: docker.io, buildx, tools"
  apt-get update -qq
  apt-get install -y -qq docker.io docker-buildx git make curl ca-certificates tar jq iptables conntrack >/dev/null
fi
systemctl enable --now docker >/dev/null 2>&1
docker info >/dev/null

fetch() { curl -fsSL --retry 5 -o "$2" "$1"; }

if ! kind version 2>/dev/null | grep "$KIND_VERSION" >/dev/null; then
  log "kind $KIND_VERSION"
  fetch "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-amd64" "$tmp/kind"
  fetch "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-amd64.sha256sum" "$tmp/kind.sha"
  (cd "$tmp" && awk '{print $1"  kind"}' kind.sha | sha256sum -c -)
  install -m 0755 "$tmp/kind" $BIN/kind
fi

if ! kubectl version --client 2>/dev/null | grep "$KUBECTL_VERSION" >/dev/null; then
  log "kubectl $KUBECTL_VERSION"
  fetch "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/amd64/kubectl" "$tmp/kubectl"
  echo "$(curl -fsSL "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/amd64/kubectl.sha256")  kubectl" >"$tmp/kubectl.sha"
  (cd "$tmp" && sha256sum -c kubectl.sha)
  install -m 0755 "$tmp/kubectl" $BIN/kubectl
fi

if ! helm version --short 2>/dev/null | grep "$HELM_VERSION" >/dev/null; then
  log "helm $HELM_VERSION"
  f=helm-$HELM_VERSION-linux-amd64.tar.gz
  fetch "https://get.helm.sh/$f" "$tmp/$f"
  fetch "https://get.helm.sh/$f.sha256sum" "$tmp/$f.sha"
  (cd "$tmp" && sha256sum -c "$f.sha" && tar -xzf "$f" linux-amd64/helm)
  install -m 0755 "$tmp/linux-amd64/helm" $BIN/helm
fi

if ! yq --version 2>/dev/null | grep "mikefarah.*$YQ_VERSION" >/dev/null; then
  log "yq $YQ_VERSION"
  fetch "https://github.com/mikefarah/yq/releases/download/$YQ_VERSION/yq_linux_amd64" "$tmp/yq"
  fetch "https://github.com/mikefarah/yq/releases/download/$YQ_VERSION/checksums" "$tmp/yq.sums"
  fetch "https://github.com/mikefarah/yq/releases/download/$YQ_VERSION/checksums_hashes_order" "$tmp/yq.order"
  # Column of SHA-256 in the multi-hash file: position in checksums_hashes_order, plus the name column.
  col=$(($(grep -n -x 'SHA-256' "$tmp/yq.order" | cut -d: -f1) + 1))
  want=$(awk -v c="$col" '$1=="yq_linux_amd64"{print $c}' "$tmp/yq.sums")
  [ -n "$want" ] || { echo "yq checksum not found" >&2; exit 1; }
  echo "$want  $tmp/yq" | sha256sum -c -
  install -m 0755 "$tmp/yq" $BIN/yq
fi

if ! /usr/local/go/bin/go version 2>/dev/null | grep "$GO_VERSION " >/dev/null; then
  log "$GO_VERSION"
  fetch "https://go.dev/dl/?mode=json&include=all" "$tmp/go.json"
  f=$GO_VERSION.linux-amd64.tar.gz
  want=$(jq -r --arg f "$f" '.[].files[] | select(.filename==$f) | .sha256' "$tmp/go.json")
  [ -n "$want" ] || { echo "$f not published" >&2; exit 1; }
  fetch "https://go.dev/dl/$f" "$tmp/$f"
  echo "$want  $tmp/$f" | sha256sum -c -
  rm -rf /usr/local/go
  tar -C /usr/local -xzf "$tmp/$f"
fi
ln -sf /usr/local/go/bin/go /usr/local/bin/go

# Many kind nodes on one host need more inotify instances than the default.
sysctl -qw fs.inotify.max_user_instances=8192 fs.inotify.max_user_watches=1048576
log "ready: $(docker --version | cut -d, -f1); $(kind version | cut -d' ' -f1-2); $(kubectl version --client | head -1); helm $(helm version --short); $(yq --version | cut -d' ' -f4); $(go version | cut -d' ' -f3)"
