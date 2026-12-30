#!/usr/bin/env bash
# Runs stand events on a remote Linux server, from the checkout this script is in (the Mac or any
# coordinator; nothing is read from the server's git). The server is either a normal Linux host
# (kernel with BPF and netfilter, root ssh) or a Hetzner rescue system, where the kernel has neither
# and the stand runs inside a QEMU/KVM Debian guest (remote-vm.sh). Detected, not configured.
#
#   remote.sh [-F ssh_config] <host> all <cni> <metrics> <event>...   everything below, in order
#   remote.sh [-F ssh_config] <host> vm | setup | sync | up <cni> <metrics> | chaos <event>... |
#                                    down | fetch [dir] | sh '<command in the stand environment>'
#
# `all` = vm (rescue only) + setup (docker, kind, kubectl, helm, yq, go: remote-setup.sh) + sync (git
# archive of HEAD of this checkout) + up + chaos + down + fetch. The event run is detached on the
# server and polled, so a dropped ssh connection loses nothing; run `fetch` later. One stand per
# server (the cluster name is fixed), so fan events out as one server each.
#   Records: ./remote-out/<host>/ (chaos JSON, logs, timing.txt). Timing is in seconds.
set -euo pipefail

SSHF=()
if [ "${1:-}" = -F ]; then SSHF=(-F "$2"); shift 2; fi
HOST=${1:?usage: remote.sh [-F ssh_config] <host> <command> ...}
CMD=${2:-all}
shift 2 || true
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
OUT=${KCONMON_REMOTE_OUT:-$PWD/remote-out}/$HOST
REMOTE_DIR=/root/kconmon-ng
STATE=/root/stand
log() { printf '==> %s [%s]\n' "$*" "$HOST" >&2; }
hs() { ssh "${SSHF[@]}" -o ServerAliveInterval=30 "$HOST" "$@"; }   # the server itself

VMSSH='ssh -i /tmp/vm/key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ServerAliveInterval=30 -p 2222 root@127.0.0.1'
# The rescue kernel answers ENOSYS to bpf(2); a kernel that does not is used directly.
needs_vm() {
  hs "python3 -c 'import ctypes,sys; sys.exit(0 if ctypes.CDLL(None,use_errno=True).syscall(321,0,0,0)==-1 and ctypes.get_errno()==38 else 1)'" 2>/dev/null
}
if needs_vm; then WRAP=$VMSSH; else WRAP=; fi

# stand: stdin is the script, run in the stand environment on the stand's own host (guest or server)
stand() { if [ -n "$WRAP" ]; then hs "$WRAP bash -s"; else hs "bash -s"; fi; }
pipe_in() { if [ -n "$WRAP" ]; then hs "$WRAP \"$1\""; else hs "$1"; fi; }

cmd_vm() {
  if [ -n "$WRAP" ]; then
    log "rescue kernel (no bpf): starting the QEMU guest"
    hs bash -s <"$HERE/remote-vm.sh"
  else
    log "kernel has bpf: no VM needed"
  fi
}
cmd_setup() { log "setup"; stand <"$HERE/remote-setup.sh"; }
cmd_sync() {
  log "sync HEAD $(git -C "$ROOT" rev-parse --short HEAD)"
  git -C "$ROOT" archive --format=tar HEAD | pipe_in "rm -rf $REMOTE_DIR && mkdir -p $REMOTE_DIR && tar -x -C $REMOTE_DIR"
}
env_prefix() { printf "export KCONMON_STAND_DIR=%s PATH=/usr/local/go/bin:\$PATH; cd %s; " "$STATE" "$REMOTE_DIR"; }
cmd_sh() { stand <<<"$(env_prefix)$*"; }
cmd_up() { log "up $*"; stand <<<"$(env_prefix) mkdir -p $STATE; e2e/stand/stand.sh up $*"; }
cmd_down() { log "down"; stand <<<"$(env_prefix) e2e/stand/stand.sh down; docker ps -aq | xargs -r docker rm -f >/dev/null 2>&1 || true"; }
cmd_fetch() {
  local to=${1:-$OUT}
  mkdir -p "$to"
  pipe_in "cd $STATE && tar -c --exclude=kubeconfig --exclude=kconmon-kube-cache --exclude=helm artifacts *.log *.json timing.txt 2>/dev/null" | tar -x -C "$to" 2>/dev/null || true
  log "records in $to"
}

# Detached: nohup in the guest, poll for the marker. cni, metrics, events.
cmd_event() {
  local cni=$1 metrics=$2; shift 2
  local ev=$*
  stand <<EOS
$(env_prefix)
mkdir -p $STATE; rm -f $STATE/done $STATE/timing.txt
cat >$STATE/run.sh <<'RUN'
set -uo pipefail
cd $REMOTE_DIR; export KCONMON_STAND_DIR=$STATE PATH=/usr/local/go/bin:\$PATH
t() { echo "\$1 \$(date +%s)" >>$STATE/timing.txt; }
t start
e2e/stand/stand.sh up $cni $metrics; rc=\$?; t up_done
if [ \$rc = 0 ]; then e2e/stand/stand.sh chaos $(printf '%q ' "$@"); rc=\$?; fi
t chaos_done
e2e/stand/stand.sh down; docker ps -aq | xargs -r docker rm -f >/dev/null 2>&1
t down_done
echo \$rc >$STATE/done
RUN
setsid nohup bash $STATE/run.sh >/root/run-event.log 2>&1 </dev/null &
EOS
  log "event $ev ($cni, $metrics) started; polling"
  local n=0
  until stand <<<"test -f $STATE/done" 2>/dev/null; do
    sleep 60; n=$((n + 1))
    [ $((n % 5)) = 0 ] && log "running ${n} min; $(stand <<<"tail -n1 $STATE/chaos.log | cut -c1-120" 2>/dev/null)"
  done
  local rc
  rc=$(stand <<<"cat $STATE/done")
  cmd_fetch
  log "event finished, exit $rc"
  return "$rc"
}

case "$CMD" in
  vm) cmd_vm ;;
  setup) cmd_setup ;;
  sync) cmd_sync ;;
  sh) cmd_sh "$*" ;;
  up) cmd_up "$@" ;;
  chaos) cmd_event "${KCONMON_STAND_CNI:-cilium}" "${KCONMON_STAND_METRICS:-both}" "$@" ;;
  down) cmd_down ;;
  fetch) cmd_fetch "$@" ;;
  all)
    [ "$#" -ge 3 ] || { sed -n '2,16p' "$0" >&2; exit 2; }
    cni=$1 metrics=$2; shift 2
    cmd_vm; WRAP=$(needs_vm && echo "$VMSSH" || true)
    cmd_setup; cmd_sync
    cmd_event "$cni" "$metrics" "$@"
    ;;
  *) sed -n '2,16p' "$0" >&2; exit 2 ;;
esac
