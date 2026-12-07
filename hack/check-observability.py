#!/usr/bin/env python3
"""Validate the Helm monitoring resources with Helm, PyYAML and promtool."""

import json
from pathlib import Path
import subprocess
import tempfile

import yaml

ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy/helm/e2bgateway"
MONITORING = [
    "--set", "monitoring.serviceMonitor.enabled=true",
    "--set", "monitoring.prometheusRule.enabled=true",
    "--set", "monitoring.dashboard.enabled=true",
]


def render(*args):
    output = subprocess.check_output(
        ["helm", "template", "check", str(CHART), "-n", "testing", *args], text=True,
    )
    return [resource for resource in yaml.safe_load_all(output) if resource]


def monitoring_resources(resources):
    return [resource for resource in resources if resource["kind"] in {"ServiceMonitor", "PrometheusRule"}
            or "grafana_dashboard" in resource["metadata"].get("labels", {})]


def main():
    dashboard = ROOT / "deploy/grafana/e2bgateway.json"
    assert dashboard.read_bytes() == (CHART / "monitoring/e2bgateway.json").read_bytes()
    assert not monitoring_resources(render())
    assert not monitoring_resources(render(*MONITORING, "--set", "config.observability.metrics.enabled=false"))
    resources = render(*MONITORING, "--set-string", "config.observability.metrics.prefix=2-test",
                       "--set", "monitoring.serviceMonitor.labels.release=monitoring")
    monitor, rule, configmap = (
        next(resource for resource in monitoring_resources(resources) if resource["kind"] == kind)
        for kind in ("ServiceMonitor", "PrometheusRule", "ConfigMap")
    )
    service = next(resource for resource in resources if resource["kind"] == "Service")
    assert monitor["metadata"]["labels"]["release"] == "monitoring"
    assert monitor["spec"]["endpoints"] == [{"port": "http", "path": "/metrics", "interval": "30s"}]
    assert monitor["spec"]["selector"]["matchLabels"].items() <= service["metadata"]["labels"].items()
    panel_targets = [target for panel in json.loads(next(iter(configmap["data"].values())))["panels"]
                     for target in panel["targets"]]
    assert all("_2_test_" in target["expr"] for target in panel_targets)

    rules = rule["spec"]["groups"][0]["rules"]
    target = f'namespace="testing",service="{service["metadata"]["name"]}"'
    assert all(target in entry["expr"] for entry in rules)
    with tempfile.TemporaryDirectory() as temp:
        tmp = Path(temp)
        rules_file = tmp / "rules.yaml"
        rules_file.write_text(yaml.safe_dump(rule["spec"]), encoding="utf-8")
        subprocess.run(["promtool", "check", "rules", str(rules_file)], check=True)
        test_alerts(tmp, target, rules)


def test_alerts(tmp, target, rules):
    cases = []
    base_labels = dict(part.split("=") for part in target.replace('"', '').split(","))
    series = [
        ("http_requests_total", ',status="500"', "0+12x75", {}),
        ("http_requests_total", ',status="200"', "0+88x75", {}),
        ("backend_health", ',backend="mock"', "0+0x75", {"backend": "mock"}),
        ("tls_certificate_expiry_timestamp_seconds", "", "518400+0x75", {}),
        ("session_store_redis_up", "", "0+0x75", {}),
    ]
    evaluation = []
    for entry, (_, _, _, labels) in zip(rules, series[1:]):
        annotations = {key: value.replace("{{ $labels.backend }}", "mock")
                       for key, value in entry["annotations"].items()}
        evaluation.append({"eval_time": "70m", "alertname": entry["alert"], "exp_alerts": [
            {"exp_labels": {**base_labels, **entry["labels"], **labels}, "exp_annotations": annotations}
        ]})
    for dataset, tests in [
        (series, evaluation),
        ([(name, labels, {"backend_health": "1+0x75", "session_store_redis_up": "1+0x75",
                          "tls_certificate_expiry_timestamp_seconds": "864000+0x75"}.get(name, "0+0x75"), extra)
          for name, labels, _, extra in series],
         [{"eval_time": "70m", "alertname": entry["alert"], "exp_alerts": []} for entry in rules]),
    ]:
        cases.append({"interval": "1m", "input_series": [
            {"series": f"_2_test_{name}{{{target}{labels}}}", "values": values}
            for name, labels, values, _ in dataset
        ], "alert_rule_test": tests})
    fixture = tmp / "test.yaml"
    fixture.write_text(yaml.safe_dump({"rule_files": ["rules.yaml"], "evaluation_interval": "1m",
                                      "tests": cases}), encoding="utf-8")
    subprocess.run(["promtool", "test", "rules", str(fixture)], check=True)


if __name__ == "__main__":
    main()
