#!/usr/bin/env bash
# Real-kernel check of the trace engine (uplink card K1): a -> r1 -> r2 -> b in network namespaces
# with 10% netem loss on r1 -> r2, the test binary run in a as uid 65532 with no capabilities.
# ICMP and UDP, IPv4 and IPv6, ping_group_range "1 0" (UDP fallback) and open, and through
# MASQUERADE on r1 (a pod's SNAT). Needs root, iproute2 with tc netem, iptables, ip6tables and
# setpriv. Run it in a privileged container or on a CI VM, never in a workstation's own namespace.
#
#   TRACE_TEST_BIN  a prebuilt `go test -c -tags tracenetns ./internal/checker/trace` binary;
#                   without it the script builds one with the go on PATH.
#   TRACE_CYCLES    cycles per case (default 400: at 200 one case in eight misses 10% +- 5 by chance)
#   TRACE_INTERVAL  one cycle (default 20ms)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)

tmp=$(mktemp -d)
chmod 755 "$tmp"
bin=$tmp/trace.test
del_ns() {
  for ns in a r1 r2 b; do ip netns del "$ns" 2>/dev/null || true; done
}
cleanup() {
  del_ns
  rm -rf "$tmp"
}
trap cleanup EXIT

if [[ -n "${TRACE_TEST_BIN:-}" ]]; then
  cp "$TRACE_TEST_BIN" "$bin"
else
  (cd "$here/../../../../.." && go test -c -tags tracenetns -o "$bin" ./internal/checker/trace)
fi
chmod 755 "$bin"
del_ns

for ns in a r1 r2 b; do ip netns add "$ns"; ip -n "$ns" link set lo up; done
ip link add va type veth peer name r1a; ip link set va netns a; ip link set r1a netns r1
ip link add r1b type veth peer name r2a; ip link set r1b netns r1; ip link set r2a netns r2
ip link add r2b type veth peer name vb; ip link set r2b netns r2; ip link set vb netns b
ip -n a addr add 10.1.0.2/24 dev va; ip -n a addr add fd00:1::2/64 dev va nodad
ip -n r1 addr add 10.1.0.1/24 dev r1a; ip -n r1 addr add fd00:1::1/64 dev r1a nodad
ip -n r1 addr add 10.2.0.1/24 dev r1b; ip -n r1 addr add fd00:12::1/64 dev r1b nodad
ip -n r2 addr add 10.2.0.2/24 dev r2a; ip -n r2 addr add fd00:12::2/64 dev r2a nodad
ip -n r2 addr add 10.3.0.1/24 dev r2b; ip -n r2 addr add fd00:3::1/64 dev r2b nodad
ip -n b addr add 10.3.0.2/24 dev vb; ip -n b addr add fd00:3::2/64 dev vb nodad
ip -n a link set va up; ip -n r1 link set r1a up; ip -n r1 link set r1b up
ip -n r2 link set r2a up; ip -n r2 link set r2b up; ip -n b link set vb up
ip -n a route add default via 10.1.0.1; ip -n a -6 route add default via fd00:1::1
ip -n r1 route add default via 10.2.0.2; ip -n r1 -6 route add default via fd00:12::2
ip -n r2 route add 10.1.0.0/24 via 10.2.0.1; ip -n r2 -6 route add fd00:1::/64 via fd00:12::1
ip -n b route add default via 10.3.0.1; ip -n b -6 route add default via fd00:3::1
for ns in r1 r2; do
  ip netns exec "$ns" sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
done
# The kernel's default ICMP error rate limit (one a second per destination) would read as loss at
# a 20ms cycle; the routers here answer every probe, as the test assumes of a router at 1s.
for ns in r1 r2 b; do
  ip netns exec "$ns" sysctl -qw net.ipv4.icmp_ratelimit=0 net.ipv6.icmp.ratelimit=0
done
ip netns exec r1 tc qdisc add dev r1b root netem loss 10%

unprivileged=(setpriv --reuid 65532 --regid 65532 --clear-groups --inh-caps=-all --bounding-set=-all --no-new-privs)
fails=0
trace_case() { # name dst hops want_mode [forced mode]
  echo "== $1"
  if ! ip netns exec a env TRACE_DST="$2" TRACE_HOPS="$3" TRACE_WANT_MODE="$4" TRACE_MODE="${5:-}" \
      TRACE_LOSSY=2,3 TRACE_LOSS=10 TRACE_CYCLES="${TRACE_CYCLES:-400}" TRACE_INTERVAL="${TRACE_INTERVAL:-20ms}" \
      "${unprivileged[@]}" "$bin" -test.run '^TestNetns$' -test.v -test.count=1; then
    echo "FAIL: $1"; fails=$((fails + 1))
  fi
}
hops4=10.1.0.1,10.2.0.2,10.3.0.2
hops6=fd00:1::1,fd00:12::2,fd00:3::2

echo "kernel $(uname -r); ping_group_range in a: $(ip netns exec a sysctl -n net.ipv4.ping_group_range)"
trace_case "IPv4, ping socket denied: UDP" 10.3.0.2 "$hops4" udp
trace_case "IPv6, ping socket denied: UDP" fd00:3::2 "$hops6" udp

ip netns exec a sysctl -qw net.ipv4.ping_group_range="0 2147483647"
trace_case "IPv4 ICMP" 10.3.0.2 "$hops4" icmp
trace_case "IPv6 ICMP" fd00:3::2 "$hops6" icmp

# A pod's SNAT: r2 no longer routes back to a, only conntrack on r1 returns the routers' errors.
ip netns exec r1 iptables -t nat -A POSTROUTING -s 10.1.0.0/24 -o r1b -j MASQUERADE
ip -n r2 route del 10.1.0.0/24
trace_case "IPv4 ICMP through MASQUERADE" 10.3.0.2 "$hops4" icmp
trace_case "IPv4 UDP through MASQUERADE" 10.3.0.2 "$hops4" udp udp
if ip netns exec r1 ip6tables -t nat -A POSTROUTING -s fd00:1::/64 -o r1b -j MASQUERADE 2>/dev/null; then
  ip -n r2 -6 route del fd00:1::/64
  trace_case "IPv6 ICMP through MASQUERADE" fd00:3::2 "$hops6" icmp
  trace_case "IPv6 UDP through MASQUERADE" fd00:3::2 "$hops6" udp udp
else
  echo "SKIP: no IPv6 NAT in this kernel"
fi

if ((fails > 0)); then
  echo "trace-netns: $fails case(s) failed"; exit 1
fi
echo "trace-netns: ICMP with IP_RECVERR and the UDP fallback read hop 1 clean and the hops past a 10% link" \
  "at 10% +- 5, over IPv4 and IPv6, through MASQUERADE, as uid 65532 with no capabilities"
