"""Build a steady-state workload. The same series descriptors drive both backfills and live scrapes."""
from collections import Counter
import json
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "alert-sim"))
import sim


def generate(n, mode, path):
    c = sim.Cluster(dict(nodes=n, zones=3, topology=mode), "3.0")
    plan = sim.sparse_plan_30(c.nodes, zone=c.zone) if mode == "sparse" else {
        a: [b for b in c.nodes if a != b] for a in c.nodes}
    with path.open("w") as out:
        def emit(name, labels, value=1, period=0, loss=0):
            if name not in ("up", "process_start_time_seconds") and ":" not in name:
                name = "kconmon_ng_" + name
            print(json.dumps(dict(name=name, labels=labels, value=value, period=period,
                                  loss=loss), separators=(",", ":")), file=out)

        ctrl = dict(job="kconmon-ng-controller", pod="ctrl-0", instance="ctrl-0:9091")
        emit("up", ctrl)
        for key, v in dict(leader=1, expected_agents=n, registered_agents=n, external_agents=0).items():
            emit("controller_"+key, ctrl, v)
        for inf in ("nodes", "pods"):
            emit("controller_informer_synced", dict(ctrl, informer=inf))
        for reason in sim.DEGRADED_REASONS:
            emit("controller_degraded", dict(ctrl, reason=reason), 0)
        for op in ("read", "write"):
            emit("controller_state_store_errors_total", dict(ctrl, op=op), 0)
        for i, a in enumerate(c.nodes):
            z = c.zone[a]
            base = dict(job="kconmon-ng-agent", pod="agent-"+a, node=a, instance=f"10.244.{i}.1:9091")
            own = dict(base, source_node=a)
            src = dict(own, source_zone=z)
            emit("up", base)
            emit("process_start_time_seconds", base, 1700000000)
            for key, value in dict(sched_latency_p99_seconds=.0004, cpu_throttled_ratio=0,
                                   cpu_pressure_some_ratio=.02, peer_breaks_total=0,
                                   peer_breaks_long_total=0, pmtu_probe_bytes=1500).items():
                emit("agent_"+key, own, value)
            for key in ("ready", "schedulable"):
                emit("node_"+key, dict(ctrl, node=a, zone=z))
            emit("node_maintenance", dict(ctrl, node=a), 0)
            emit("agent_container_started_seconds", dict(ctrl, node=a), 1700000000)
            for s in sim.AGENT_STATES:
                emit("node_agent", dict(ctrl, node=a, zone=z, state=s, external="false"), int(s == "registered"))
            for s in sim.POD_STATES:
                emit("node_agent_pod", dict(ctrl, node=a, state=s), int(s == "ready"))
            for result in ("success", "fail"):
                v = int(result == "success")
                emit("dns_results_total", dict(src, result=result, resolver="system",
                     host="kubernetes.default.svc.cluster.local"), v, 1)
                emit("external_results_total", dict(src, result=result, target="example.org",
                     target_kind="host", check_type="tcp"), v, 30)
            emit("external_target_via", dict(own, target="example.org", via="gateway"))
            gw = dict(src, target="gateway", target_kind="gateway")
            emit("uplink_target_info", dict(gw, address=f"10.{i}.0.1"))
            emit("uplink_bursts_dropped_total", dict(own, reason="late"), 0)
            for d in ("sent", "received"):
                emit("uplink_packets_"+d+"_total", gw, 10, 5)
            # Source zero drops one UDP packet per ten sent on each outgoing edge.
            loss = int(i == 0)
            by_zone = Counter(c.zone[b] for b in plan[a])
            for scope, k in [("near", by_zone[z]), ("far", len(plan[a])-by_zone[z])]:
                if k:
                    for d in ("sent", "received"):
                        emit("peer_packets_"+d+"_total", dict(src, peer_scope=scope), 6*k, 5,
                             k*loss if d == "received" else 0)
                    emit("kconmon:uplink_loss:ratio", dict(node=a, kind=scope), loss/12)
            emit("kconmon:uplink_loss:ratio", dict(node=a, kind="gateway"), 0)
            for edge in ("rise", "fall"):
                emit(f"kconmon:node_episode_{edge}:bool", dict(node=a), 0)

            def results(prefix, labs, count):
                for proto in ("tcp", "icmp", "udp", "pmtu"):
                    for r in ("success", "fail"):
                        emit(prefix+proto+"_results_total", dict(labs, result=r),
                             count if r == "success" else 0, 60 if proto == "pmtu" else 5)

            for zone, k in by_zone.items():
                labs = dict(base, source_zone=z, destination_zone=zone)
                results("zone_", labs, k)
                emit("zone_pair_order", labs, int(z < zone))
                for d in ("sent", "received"):
                    emit("zone_icmp_packets_"+d+"_total", labs, k, 5)
                    emit("zone_udp_packets_"+d+"_total", labs, 5*k, 5, k*loss if d == "received" else 0)
            for b in plan[a]:
                pair = dict(source_node=a, destination_node=b, source_zone=z, destination_zone=c.zone[b])
                labs = {**base, **pair}
                results("", labs, 1)
                emit("probe_intended", dict(own, destination_node=b))
                emit("pair_order", labs, int(a < b))
                emit("udp_packets_sent_total", labs, 5, 5)
                emit("udp_packets_received_total", labs, 5, 5, loss)
                emit("udp_packet_loss_ratio", labs, .1*loss)
                for key in ("pmtu_bytes", "pmtu_probe_bytes"):
                    emit(key, labs, 1500)
                # Synthetic steady history for the inputs to the 24h and 7d subqueries.
                for key in ("pair_udp_loss:ratio_fast", "pair_loss:ratio_15m", "pair_fail:ratio_fast"):
                    emit("kconmon:"+key, pair, 0 if key.startswith("pair_fail") else loss*.1)
        emit("kconmon:cluster_degraded:bool", {}, 0)
    return sum(map(len, plan.values()))
