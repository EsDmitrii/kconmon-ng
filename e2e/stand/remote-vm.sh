#!/usr/bin/env bash
# Runs as root ON a Hetzner rescue server. The rescue kernel has no BPF syscall, no nf_tables and no
# iptables modules, so kind cannot run on it: Cilium needs BPF and kube-proxy needs netfilter. This
# boots a Debian 13 cloud image under QEMU/KVM (user-mode networking, ssh on 127.0.0.1:2222, key
# /tmp/vm/key) and leaves the host's disks, network and kernel alone; everything lives in RAM under
# /tmp/vm. Idempotent: a VM that already answers is reused. Prints nothing but progress on stderr.
#   VM_CPUS (default nproc-4, at least 4)  VM_MEM (default 64G)  VM_DISK (default 80G, sparse)
set -euo pipefail

DIR=/tmp/vm
IMG_URL=https://cloud.debian.org/images/cloud/trixie/latest
IMG=debian-13-genericcloud-amd64.qcow2
VM_CPUS=${VM_CPUS:-$(($(nproc) > 8 ? $(nproc) - 4 : 4))}
VM_MEM=${VM_MEM:-64G}
VM_DISK=${VM_DISK:-80G}
log() { printf '==> %s\n' "$*" >&2; }
vmssh() { ssh -i "$DIR/key" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
  -o ConnectTimeout=5 -o BatchMode=yes -p 2222 root@127.0.0.1 "$@"; }

mkdir -p "$DIR"
if [ -f "$DIR/key" ] && vmssh true 2>/dev/null; then log "vm already up"; exit 0; fi
[ -e /dev/kvm ] || modprobe kvm_intel 2>/dev/null || modprobe kvm_amd 2>/dev/null || true
[ -e /dev/kvm ] || { echo "no /dev/kvm on this host" >&2; exit 1; }

if ! command -v qemu-system-x86_64 >/dev/null || ! command -v genisoimage >/dev/null; then
  log "apt: qemu"
  DEBIAN_FRONTEND=noninteractive apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq qemu-system-x86 qemu-utils genisoimage curl ca-certificates >/dev/null
fi
cd "$DIR"
if [ ! -f "$IMG" ]; then
  log "fetching $IMG"
  curl -fsSL --retry 5 -O "$IMG_URL/SHA512SUMS"
  curl -fsSL --retry 5 -O "$IMG_URL/$IMG"
  grep " $IMG\$" SHA512SUMS | sha512sum -c -
fi
[ -f key ] || ssh-keygen -q -t ed25519 -N "" -f key
mkdir -p seed
printf '#cloud-config\ndisable_root: false\nssh_pwauth: false\nssh_authorized_keys:\n  - %s\n' "$(cat key.pub)" >seed/user-data
printf 'instance-id: stand\nlocal-hostname: stand\n' >seed/meta-data
genisoimage -quiet -output seed.iso -volid cidata -joliet -rock seed/user-data seed/meta-data
rm -f disk.qcow2
qemu-img create -q -f qcow2 -F qcow2 -b "$IMG" disk.qcow2 "$VM_DISK"
log "booting vm: $VM_CPUS cpus, $VM_MEM"
qemu-system-x86_64 -enable-kvm -cpu host -smp "$VM_CPUS" -m "$VM_MEM" \
  -drive file=disk.qcow2,if=virtio -drive file=seed.iso,if=virtio,media=cdrom \
  -netdev user,id=n0,hostfwd=tcp:127.0.0.1:2222-:22 -device virtio-net-pci,netdev=n0 \
  -display none -serial file:"$DIR/console.log" -daemonize -pidfile "$DIR/qemu.pid"
for _ in $(seq 120); do vmssh true 2>/dev/null && { log "vm up"; exit 0; }; sleep 2; done
echo "vm did not come up; see $DIR/console.log" >&2
exit 1
