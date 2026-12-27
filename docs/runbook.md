# wf-proxy operational runbook

Step-by-step guide for provisioning prerequisites, running the staging gate on `watch.bdgn.me`, cutting over `ivan-b.com` from `watch-cluster` (`49.13.47.129`), rolling back if needed, and safely retiring the old `watchface` workloads after a 7-day soak.

See [docs/spec.md](./spec.md) for architecture and wire contracts, and [ADR 0005](./adr/0005-single-node-k3s-hosting-and-deployment-topology.md) for hosting topology.

---

## 1. Prerequisites

### Staging prerequisites (`watch.bdgn.me`)

1. Provision the internal Proxmox staging VM (4 vCPU / 8 GB RAM / 80 GB disk) in `homelab-v3` running the shared single-node K3s bootstrap (Kine/SQLite, Traefik `HelmChartConfig` with `externalTrafficPolicy: Local`, `cert-manager` with Cloudflare DNS-01 `ClusterIssuer/letsencrypt-dns`) and internal split-horizon DNS for `watch.bdgn.me`.
2. Create the dedicated staging AWS S3 bucket in `eu-central-1` (for example `ib.wf-proxy-events-staging`) with a **7-day object expiration lifecycle rule** and a 1-day abort-incomplete-multipart rule.
3. Create a write-only staging IAM user scoped strictly to `s3:PutObject` on `arn:aws:s3:::ib.wf-proxy-events-staging/raw/*`.
4. Create Grafana Cloud OTLP push credentials, a Grafana Cloud Service Account token (dashboards, folders, alerting), and a Synthetic Monitoring access token.
5. Populate and encrypt `deploy/overlays/staging/staging.sops.env` using SOPS/`age` (`ENV=staging`, shared read-only upstream API keys, staging S3 bucket and IAM creds, Grafana Cloud OTLP endpoint and headers).

### Production prerequisites (`ivan-b.com`)

1. Provision the cloud 4 vCPU / 8 GB EU VM (Hetzner `CX33`, or OVHcloud `VPS-2` / Netcup `VPS Lite 2 G12.5s` fallback) with the exact same K3s bootstrap and firewall (`80/tcp`, `443/tcp`, custom SSH port; `6443` closed publicly behind SSH tunnel or WireGuard).
2. Create the dedicated production AWS S3 bucket in `eu-central-1` (for example `ib.wf-proxy-events`) on **indefinite S3 Standard** with a 1-day abort-incomplete-multipart lifecycle rule.
3. Create two separate production IAM credentials:
   - Write-only replica IAM user: `s3:PutObject` on `arn:aws:s3:::ib.wf-proxy-events/raw/*`.
   - Local DuckDB analytics/compaction IAM profile: `s3:ListBucket` on the bucket, `s3:GetObject` on `*`, `s3:PutObject` on `daily/*`, `s3:DeleteObject` on `raw/*`.
4. Provision the write-only `ntfy` user and Bearer token on `https://ntfy.bdgn.me` (`prox-n2` LXC):
   ```sh
   ntfy user add --role=user grafana-wf-proxy
   ntfy access grafana-wf-proxy wf-proxy write-only
   ntfy token add --label="grafana-cloud-wf-proxy" grafana-wf-proxy
   ```
5. Populate and encrypt `deploy/overlays/prod/prod.sops.env` (`ENV=prod`, zero `"none"` values) and `observability/observability.sops.env` (Grafana URL, Service Account token, Synthetic Monitoring token, `ntfy` Bearer token, datasource UIDs).

---

## 2. Staging verification gate (`watch.bdgn.me`)

Run every destructive and end-to-end check on internal staging before touching production DNS:

1. **Deploy staging**: run `./deploy/deploy.sh staging` and confirm both `wf-proxy` replicas reach `Ready` and `cert-manager` marks `watch.bdgn.me` TLS `Ready`.
2. **Startup and health check**: inspect pod startup logs and internal `/health/ready`:
   - Confirm expected `serverVersion` (`sha-<short>` or `v*` semver).
   - Confirm the Apple WeatherKit JWT `exp` `INFO` log line with no `<30d` `WARN` or expired `ERROR`.
   - Confirm zero `"none"` warnings for prod-required subsystems.
3. **Side-by-side live parity suite**:
   ```sh
   go -C src test -tags=parity -v ./internal/... \
     -old https://ivan-b.com \
     -new https://watch.bdgn.me
   ```
   Require 100% pass across all 11 cases.
4. **Traefik IP rate-limit check (staging only)**: send >80 rapid requests with distinct **Device ID**s from one client IP while attaching a forged `X-Forwarded-For` header.
   - Confirm Traefik returns HTTP `429` once the `60/min` burst `20` limit trips (proving `externalTrafficPolicy: Local` + `ipStrategy.depth: 0` ignores spoofed headers).
   - Confirm `GET https://watch.bdgn.me/watch-api/health` still returns `200 ok` during the burst.
5. **Zero-downtime rolling drain check (staging only)**: drive continuous requests at ~2 req/s against `https://watch.bdgn.me/watch-api/v2/YAFace` while deploying a new image tag with `./deploy/deploy.sh staging`.
   - Confirm zero non-200 responses across the rollout (`preStop.sleep: 5s` + `7s` HTTP drain).
   - Confirm terminating pods flush buffered **Watch Usage Events** to S3 cleanly with zero `shutdown_timeout` drops.
6. **Observability and `requestId` correlation check**:
   - Confirm `wf-proxy Operations` shows staging data under `$env="staging"` (`deployment_environment_name="staging"`).
   - Confirm zero `wf-proxy-prod` alerts fire from staging traffic or rate-limit bursts.
   - Trace one parity request's `<processID>-<hex_seq>` `requestId` across response JSON, Grafana Loki logs, and the gzipped NDJSON chunk in `ib.wf-proxy-events-staging`.
7. **DuckDB analytics dry run**:
   - Run `./analytics/report.sh all --bucket ib.wf-proxy-events-staging` on day one to confirm empty `daily/` glob handling over `raw/` only.
   - After UTC `00:30` (or using a synthetic past-date `raw/dt=2025-01-01/` object in the staging bucket), run `./analytics/compact.sh --bucket ib.wf-proxy-events-staging` followed by `./analytics/report.sh all --bucket ib.wf-proxy-events-staging` to confirm zstd Parquet output, exact `COUNT(*)` check, `raw/` cleanup, and mixed `daily/` + `raw/` reads.
8. **Real watch smoke test**: point a real `ya-twf` watch (or Connect IQ simulator) at `https://watch.bdgn.me/watch-api/v2/YAFace` via the `wcUrl` setting and confirm **Location**, Weather, and FX tiles render cleanly.

---

## 3. Production pre-cutover and DNS cutover

1. **Deploy prod K3s workload**: run `./deploy/deploy.sh prod`. Wait for `cert-manager` Cloudflare DNS-01 to mark `ivan-b.com` `Certificate` `Ready` and both `wf-proxy` replicas `Ready`.
2. **Verify prod pod startup**: check internal `/health/ready` (`serverVersion`), WeatherKit JWT `exp` `INFO` log (no `<30d` `WARN` or expired `ERROR`), and `deployment_environment_name="prod"` metrics arriving in Grafana Cloud (`wf-proxy Operations` with `$env="prod"`).
3. **Verify prod routes before DNS flip** (replace `<new-vm-ip>` with the cloud VM IPv4):
   - Health and TLS check:
     ```sh
     curl -i --resolve ivan-b.com:443:<new-vm-ip> https://ivan-b.com/watch-api/health
     ```
     Expect `200 ok` with a valid Let's Encrypt certificate for `ivan-b.com`.
   - Non-destructive read-only parity pass (never run the destructive IP rate-limit burst on prod):
     ```sh
     go -C src test -tags=parity -v ./internal/... \
       -old https://ivan-b.com \
       -new https://ivan-b.com \
       -new-ip <new-vm-ip>
     ```
   - Transition `/yas-api/` proxy check (read-only, zero mutation of `sailingapp` state):
     ```sh
     curl -i -X OPTIONS --resolve ivan-b.com:443:<new-vm-ip> \
       https://ivan-b.com/yas-api/user-store/users/0
     ```
     Expect `204` with `Access-Control-Allow-Origin: *` from `sailingapp-nginx`, plus a read-only `GET` (`get-yas-user` / `get-yas-routes` from `watch-cluster/bruno/YA-Sailing/`).
4. **Provision Grafana dashboard, alerts, and Synthetic Monitoring**:
   ```sh
   ./observability/sync.sh
   ```
   Because prod pods already push metrics, `WfProxyMetricsSilent` stays green while `wf-proxy-health` probes `https://ivan-b.com/watch-api/health` on the old cluster (`404`). Let `WfProxyEndpointDown` fire once after 3 minutes as an intentional end-to-end `ntfy` delivery proof (`[FIRING]`, priority `4`).
5. **Lower DNS TTL**: in Cloudflare DNS, confirm `ivan-b.com` is **DNS-only (grey cloud)** and **IPv4-only (`A` record only, no `AAAA`)** so real client IPs reach Traefik `ipStrategy.depth: 0` untouched. Lower `ivan-b.com` `A` TTL from `300s` to `60s` and wait at least 10 minutes. Leave `zitadel.ivan-b.com` (`A 49.13.47.129`) untouched.
6. **Flip DNS**: change `ivan-b.com` `A` from `49.13.47.129` to `<new-vm-ip>` (keep grey cloud, TTL `60s`).
7. **Immediate post-flip checks (first 30 minutes)**:
   - Confirm `https://ivan-b.com/watch-api/health` resolves to `<new-vm-ip>` and returns `200 ok`.
   - Confirm `WfProxyEndpointDown` clears and sends a silent `[RESOLVED]` (priority `2`) notification to `ntfy`.
   - Watch live traffic on `wf-proxy Operations` (`$env="prod"`): steady 20 to 30 req/min, `5xx` near 0%, cache hit rates climbing, normal upstream error rates, zero unexpected `429` spikes.
   - Confirm live `https://ivan-b.com/yas-api/` read check succeeds.
   - After 15 minutes, confirm the first `raw/dt=YYYY-MM-DD/*.ndjson.gz` files land in `ib.wf-proxy-events` and `./analytics/report.sh 02_uniq_devices_today` reads them cleanly.

---

## 4. 7-day warm soak and rollback

Keep the old `watchface` pods running warm on `49.13.47.129` for **7 days** after DNS flip at EUR 0 extra cost (the 6-node cluster stays up for `sailingapp` and `zitadel.ivan-b.com`). This covers weekday and weekend FX traffic, multiple UTC-day `./analytics/compact.sh` + `./analytics/report.sh` cycles, and a full week of live watches.

### Hard rollback triggers (revert DNS immediately)

1. Any `/yas-api/` regression breaking `sailingapp`.
2. `WfProxyEndpointDown` or sustained `>5%` `5xx` for 5 minutes that is not resolved immediately.
3. `WfProxyUpstreamAuthFailure` on Geoapify, Apple WeatherKit, or OpenWeather that cannot be rotated in under 5 minutes.
4. Confirmed wire breakage on live `ya-watchface` or `ya-twf` watches.

### Fix forward (do not revert DNS)

- S3 flush errors while the 11 to 16 hour in-memory retry buffer holds pending batches.
- TwelveData circuit-breaker fallback to Frankfurter (`WfProxyFxFallbackActive`, `info`).
- Single replica restart while the second replica serves traffic.

### Rollback procedure (~60s propagation while TTL is `60s`)

1. In Cloudflare DNS, set `ivan-b.com` `A` back to `49.13.47.129` (grey cloud).
2. Confirm `curl "https://ivan-b.com/watch-api/v2/YAFace?did=rollback-check"` serves from old `watch-cluster` and `/yas-api/` works directly on `49.13.47.129`.
3. Silence `WfProxyEndpointDown` in Grafana while investigating on the new VM.

Once the 7-day soak passes cleanly, raise `ivan-b.com` `A` TTL back from `60s` to `300s`.

---

## 5. Post-soak retirement of old `watchface` workloads

Make **zero git edits** to `watch-cluster` and **do not** delete or prune `Application/watchface` in ArgoCD (`PrunePropagationPolicy=foreground` risks deleting shared `Namespace/watchface` and `Certificate/watchface`).

Run these targeted `kubectl` commands against the old Hetzner cluster:

```sh
kubectl -n watchface scale deployment \
  watchface-api watchface-dbsink watchface-exchange watchface-location watchface-weather \
  --replicas=0
kubectl -n watchface patch cronjob watchface-view-refresh -p '{"spec":{"suspend":true}}'
kubectl -n watchface delete ingressroute watchface-api
```

**Must remain untouched** on the old cluster until `sailingapp` migrates and the 6-node cluster is decommissioned:
- `Namespace/watchface`
- `Certificate/watchface` and `Secret/watchface-tls`
- `IngressRoute/sailingapp` (in namespace `watchface`)
- `Cluster/pg-watchface` and `ScheduledBackup/pg-watchface-backup` (holds `sailingapp` tables in `WatchService`)
- `Secret/watchface` (CNPG S3 backup credentials) and `Secret/pg-secret`
- Kafka (`yas-msgs` topic used by `sailingapp-api`, `sailingapp-bot`, and `sailingapp-processor`)

Verify the live `https://ivan-b.com/yas-api/` read check succeeds immediately after running the commands above. Once `sailingapp` eventually migrates off the old cluster, delete the single `/yas-api/` transition proxy manifest from `deploy/overlays/prod/`.
