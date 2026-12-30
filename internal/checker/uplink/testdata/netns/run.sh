#!/usr/bin/env bash
# Real-kernel check of the uplink checker: pod p -> node n (MASQUERADE, as a CNI's SNAT) -> r1 -> r2
# -> anchor b in network namespaces, the test binary run as uid 65532 with no capabilities. Cases:
# the netlink route lookup, host-network discovery (route), pod-network discovery (the TTL walk with
# its self rules: the pod's gateway, the node's addresses, a silent hop 1, a Calico-style link-local
# gateway, a tunnel address answering hop 1), the ping socket denied by ping_group_range, and the
# burst counts behind 20% netem loss.
# Needs root, iproute2 with tc netem, iptables and setpriv. Run it in a privileged container or on a
# CI VM, never in a workstation's own namespace.
#
#   UPLINK_TEST_BIN  a prebuilt `go test -c -tags uplinknetns ./internal/checker/uplink` binary;
#                    without it the script builds one with the go on PATH.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)

tmp=$(mktemp -d)
chmod 755 "$tmp"
bin=$tmp/uplink.test
del_ns() {
  for ns in p p2 p3 n r1 r2 b; do ip netns del "$ns" 2>/dev/null || true; done
}
cleanup() {
  del_ns
  rm -rf "$tmp"
}
trap cleanup EXIT

if [[ -n "${UPLINK_TEST_BIN:-}" ]]; then
  cp "$UPLINK_TEST_BIN" "$bin"
else
  (cd "$here/../../../../.." && go test -c -tags uplinknetns -o "$bin" ./internal/checker/uplink)
fi
chmod 755 "$bin"
del_ns

for ns in p n r1 r2 b; do ip netns add "$ns"; ip -n "$ns" link set lo up; done
ip link add pe type veth peer name vp; ip link set pe netns p; ip link set vp netns n
ip link add upl type veth peer name r1a; ip link set upl netns n; ip link set r1a netns r1
ip link add r1b type veth peer name r2a; ip link set r1b netns r1; ip link set r2a netns r2
ip link add r2b type veth peer name vb; ip link set r2b netns r2; ip link set vb netns b
ip -n p addr add 10.244.0.2/24 dev pe
ip -n n addr add 10.244.0.1/24 dev vp; ip -n n addr add 192.168.10.2/24 dev upl
ip -n r1 addr add 192.168.10.1/24 dev r1a; ip -n r1 addr add 10.2.0.1/24 dev r1b
ip -n r2 addr add 10.2.0.2/24 dev r2a; ip -n r2 addr add 10.3.0.1/24 dev r2b
ip -n b addr add 10.3.0.2/24 dev vb
ip -n p link set pe up; ip -n n link set vp up; ip -n n link set upl up
ip -n r1 link set r1a up; ip -n r1 link set r1b up; ip -n r2 link set r2a up; ip -n r2 link set r2b up
ip -n b link set vb up
ip -n p route add default via 10.244.0.1
ip -n n route add default via 192.168.10.1
ip -n r1 route add default via 10.2.0.2
ip -n r2 route add 192.168.10.0/24 via 10.2.0.1
ip -n b route add default via 10.3.0.1
for ns in n r1 r2; do ip netns exec "$ns" sysctl -qw net.ipv4.ip_forward=1; done
for ns in n r1 r2 b; do ip netns exec "$ns" sysctl -qw net.ipv4.icmp_ratelimit=0; done
# The pod's packets leave the node under its address, as a CNI's SNAT toward the underlay.
ip netns exec n iptables -t nat -A POSTROUTING -s 10.244.0.0/16 -o upl -j MASQUERADE

unprivileged=(setpriv --reuid 65532 --regid 65532 --clear-groups --inh-caps=-all --bounding-set=-all --no-new-privs)
fails=0
run() { # name netns env... -- test regexp
  local name=$1 ns=$2; shift 2
  echo "== $name"
  if ! ip netns exec "$ns" env UPLINK_ANCHOR=10.3.0.2 "$@" "${unprivileged[@]}" "$bin" -test.run '^TestNetns' -test.v -test.count=1; then
    echo "FAIL: $name"; fails=$((fails + 1))
  fi
}
open_ping() { ip netns exec "$1" sysctl -qw net.ipv4.ping_group_range="0 2147483647"; }

echo "kernel $(uname -r)"
run "route lookup in the node" n UPLINK_ROUTE_GATEWAY=192.168.10.1 UPLINK_ON_LINK=192.168.10.1

open_ping n
run "host network: the route names the gateway" n UPLINK_HOST_NETWORK=true UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok

open_ping p
run "pod network: the walk skips the node and finds r1" p UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok

ip netns exec n iptables -A OUTPUT -p icmp --icmp-type time-exceeded -j DROP
run "pod network: hop 1 silent" p UPLINK_HOST_IPS=192.168.10.2 UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok
ip netns exec n iptables -D OUTPUT -p icmp --icmp-type time-exceeded -j DROP

ip netns exec p sysctl -qw net.ipv4.ping_group_range="1 0"
run "pod network: ping socket denied, gateway still found" p UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=socket_denied
open_ping p

ip netns exec n tc qdisc add dev upl root netem loss 20%
run "host network: 20% loss on the uplink" n UPLINK_HOST_NETWORK=true UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok UPLINK_ROUNDS=20 UPLINK_LOSS=20
ip netns exec n tc qdisc del dev upl root

# Calico's shape: the pod's gateway is 169.254.1.1 on a link with no address on the node's side, so
# the node answers TTL 1 from one of its own addresses. The node keeps only its uplink address here.
ip netns del p
ip netns add p2; ip -n p2 link set lo up
ip link add pe type veth peer name vp2; ip link set pe netns p2; ip link set vp2 netns n
ip -n p2 addr add 10.244.0.3/32 dev pe; ip -n p2 link set pe up; ip -n n link set vp2 up
ip -n p2 route add 169.254.1.1 dev pe scope link; ip -n p2 route add default via 169.254.1.1 dev pe
ip -n n route add 10.244.0.3/32 dev vp2
ip netns exec n sysctl -qw net.ipv4.conf.vp2.proxy_arp=1
open_ping p2
run "pod network, link-local gateway: the node answers from its own address" p2 UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok

# A tunnel or overlay address answers TTL 1 (cilium_host, flannel.1, tunl0, a vxlan device): the route
# back to the pod names it as its source, and it is neither a node address nor the pod's gateway.
ip -n n link add tun0 type dummy; ip -n n addr add 10.250.0.1/32 dev tun0; ip -n n link set tun0 up
ip netns add p3; ip -n p3 link set lo up
ip link add pe type veth peer name vp3; ip link set pe netns p3; ip link set vp3 netns n
ip -n p3 addr add 10.244.0.4/32 dev pe; ip -n p3 link set pe up; ip -n n link set vp3 up
ip -n p3 route add 169.254.1.1 dev pe scope link; ip -n p3 route add default via 169.254.1.1 dev pe
ip -n n route add 10.244.0.4/32 dev vp3 src 10.250.0.1
ip netns exec n sysctl -qw net.ipv4.conf.vp3.proxy_arp=1
open_ping p3
run "pod network, a tunnel address answers hop 1: still the node" p3 UPLINK_HOST_IPS=192.168.10.2 \
  UPLINK_WANT_GATEWAY=192.168.10.1 UPLINK_WANT_STATE=ok

if ((fails > 0)); then
  echo "uplink-netns: $fails case(s) failed"; exit 1
fi
echo "uplink-netns: route and walk discovery, self hops, silent hop 1, socket denied and burst loss," \
  "as uid 65532 with no capabilities"
