"""Generate direct promtool checks for missing-agent records across evaluation gaps."""

import sys

import yaml


def case(name, interval, inputs, expression, time, labels, expected):
    return {
        "name": name,
        "interval": interval,
        "input_series": [{"series": key, "values": value} for key, value in inputs.items()],
        "promql_expr_test": [{
            "expr": expression,
            "eval_time": time,
            "exp_samples": [{"labels": labels, "value": expected}],
        }],
    }


def checks(groups, step):
    # Evaluate the real expressions against fixed history. Running the recording
    # rules themselves would fill the very hole these tests are meant to model.
    records = {r["record"]: r["expr"] for g in groups for r in g["rules"] if "record" in r}
    fleet = records["kconmon:agent_missing_fleet:bool"]
    for name, previous, tail, when, expected in [
        ("interrupted", 1, "_ _", "4m30s", 1),
        ("cleared", 0, "_ _", "4m30s", 0),
        ("recovered", 1, "0 0", "4m30s", 0),
        ("expired", 1, "_ _", "15m", 0),
    ]:
        inputs = {f'kconmon:agent_missing:bool{{node="n{i}"}}': f"1+0x3 stale _ _ _ {tail}" for i in (1, 3)}
        inputs["kconmon:agent_missing_fleet:bool"] = f"{previous}+0x3 stale _ _ _ _ _"
        yield case("fleet-" + name, "30s", inputs, fleet, when, "{}", expected)

    # At t=16m the ten-minute age check looks at t=6m. A scrape gap
    # straddling that boundary must not split an existing loss episode.
    missing = records["kconmon:agent_missing:bool"]
    boundary = 360 // step + 1
    for name in ("gap", "join", "not-ready", "recovered", "reused", "rejoined"):
        ready = ["1"] * (960 // step + 1)
        lost = ready.copy()
        departed = ["0"] * len(ready)
        start = boundary - (6 if step == 15 else 3)
        if name in ("gap", "reused", "join"):
            if name == "join":
                start = 0
            ready[start:boundary] = lost[start:boundary] = ["_"] * (boundary - start)
            if name == "reused":
                # Old node departs, disappears, and the name returns after the boundary.
                departed[start:boundary] = ["1"] + ["_"] * (boundary - start - 1)
        elif name == "rejoined":
            # A new node already reporting at the boundary has its own age.
            departed[start:boundary - 1] = ["1"] * (boundary - start - 1)
            lost[start:boundary - 1] = ["0"] * (boundary - start - 1)
        elif name == "not-ready":
            ready[-2] = "0"
        else:
            lost[-2:] = ["0", "0"]
        registered = [{"0": "1", "1": "0", "_": "_"}[v] for v in lost]
        registered = ["0" if d == "1" else r for d, r in zip(departed, registered)]
        inputs = {
            'kconmon_ng_node_ready{node="n1"}': " ".join(ready),
            'kconmon_ng_node_agent{node="n1",state="lost",external="false"}': " ".join(lost),
            'kconmon_ng_node_agent{node="n1",state="registered",external="false"}': " ".join(registered),
            'kconmon_ng_node_agent{node="n1",state="departed",external="false"}': " ".join(departed),
        }
        yield case("lost-" + name, f"{step}s", inputs, missing, "16m", '{node="n1"}', int(name in ("gap", "rejoined")))

    # Five minutes Pending, four healthy. Resetting the rolling majority
    # at every healthy interval loses all three later outages at 15s.
    times = range(0, 3601, step)
    pending = [int(t >= 1800 and (t - 1800) % 540 < 300) for t in times]
    good = [1 - v for v in pending]
    zero = [0] * len(pending)
    cycle = {'kconmon_ng_node_ready{node="n1"}': " ".join("1" for _ in times)}
    pods = {"ready": good, "pending": pending, "crashloop": zero, "not_ready": zero}
    agents = {"registered": good, "lost": zero, "absent": pending, "departed": zero}
    for state, values in pods.items():
        cycle[f'kconmon_ng_node_agent_pod{{node="n1",state="{state}"}}'] = " ".join(map(str, values))
    for state, values in agents.items():
        cycle[f'kconmon_ng_node_agent{{node="n1",state="{state}",external="false"}}'] = " ".join(map(str, values))
    for minute, value in [(38, 0), (42, 1), (47, 0), (51, 1), (56, 0), (60, 1)]:
        yield case(f"pending-cycle-{minute}", f"{step}s", cycle, missing, f"{minute}m", '{node="n1"}', value)


if __name__ == "__main__":
    with open(sys.argv[1]) as source:
        tests = list(checks(yaml.safe_load(source)["groups"], int(sys.argv[2])))
    yaml.safe_dump({"rule_files": [], "evaluation_interval": "30s", "tests": tests}, sys.stdout)
