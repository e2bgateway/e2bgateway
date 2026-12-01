# Gateway observability implementation plan

**Issue** #107
**Spec** [Gateway observability deployment](../specs/2026-12-01-observability-design.md)

1. Add regression coverage for backend attribution, trace parenting and forwarding, Redis availability transitions, and local rate-limit rejection counts.
2. Update the existing HTTP instrumentation, register the new metrics, and add spans around the sandbox creation and envd proxy calls.
3. Build the dashboard and Helm resources. Validate discovery selectors, opt-in behavior, custom metric prefixes, and alert firing with `hack/check-observability.py`.
4. Provision Grafana with the dashboard, generate mock gateway traffic, and capture the dashboard screenshot. Query the sandbox creation trace in Jaeger and verify its parent-child relationship.
5. Document metrics, Helm values, alerts, and trace troubleshooting. Run the repository's format, lint, vet, OpenAPI, race, and Linux build checks before submitting.
