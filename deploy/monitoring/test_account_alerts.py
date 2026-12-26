"""Run with python3 deploy/monitoring/test_account_alerts.py (requires Docker)."""

import json
from pathlib import Path
import re
import subprocess

ALERTS = Path(__file__).parent / "grafana/provisioning/alerting"


def expression(uid):
    for path in ALERTS.glob("*-alerts.yml"):
        for rule in path.read_text().split("      - uid: dexarb-")[1:]:
            if rule.startswith(uid + "\n"):
                if uid in ("exchange-account-unhealthy", "cex-capability-blocked", "account-check-stale"):
                    assert "noDataState: KeepLast" in rule
                return re.search(r"expr: '(.+)'", rule)[1]
    raise ValueError(uid)


def cases(uid, series, expected):
    return {
        "interval": "1m",
        "input_series": [{"series": name, "values": values} for name, values in series.items()],
        "promql_expr_test": [
            {
                "expr": expression(uid),
                "eval_time": f"{minute}m",
                "exp_samples": [] if value is None else [{"labels": labels, "value": value}],
            }
            for minute, (labels, value) in enumerate(expected)
        ],
    }


if __name__ == "__main__":
    dex = '{category="DEX",provider="Bisq"}'
    age = '{provider="Bisq"}'
    accounts = {
        "dex_account_healthy" + dex: "0 stale 0 1 0",
        "dex_account_health_age_seconds" + age: "10 stale 20 30 1801",
        'dex_account_healthy{category="Bank",provider="N26"}': "0+0x4",
        'dex_account_healthy{category="CEX",provider="Coinbase"}': "0+0x4",
        'dex_account_healthy{category="unknown",provider="LND wallet"}': "0+0x4",
    }
    tests = [
        cases("exchange-account-unhealthy", accounts,
              [(dex, 1), ("", None), (dex, 1), (dex, 0), (dex, 0)]),
        cases("account-check-stale", accounts,
              [(age, 0), ("", None), (age, 0), (age, 0), (age, 1)]),
        cases("lnd-down-or-locked", {
            'dex_lnd_wallet_up{job="taker"}': "1 1 0 stale",
            'dex_lnd_wallet_state{job="taker",state="LOCKED"}': "0 1 0 0",
        }, [("{}", v) for v in (0, 1, 1, 1)]),
        cases("bitcoin-rpc-down", {"dex_bitcoind_rpc_up": "1 0 1"},
              [("{}", v) for v in (0, 1, 0)]),
        cases("account-telemetry", {"dex_account_monitoring_up": "0 1"},
              [("{}", v) for v in (1, 0)]),
    ]
    cex = 'dex_cex_capability_blocked{provider="Binance",capability="hedge",reason="missing_permission"}'
    tests.append(cases("cex-capability-blocked", {cex: "1 stale 1"},
                       [(cex, 1), ("", None), (cex, 1)]))
    subprocess.run(
        ["docker", "run", "--rm", "-i", "--entrypoint", "sh", "prom/prometheus:v3.16.0",
         "-ec", "cat >/tmp/test.yml && promtool test rules /tmp/test.yml"],
        input=json.dumps({"tests": tests}), text=True, check=True,
    )
