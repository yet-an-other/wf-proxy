# Hetzner hosting options and watch-cluster deployment topology

Audit date: 2026-12-25. Sources: local `../watch-cluster/` deployment manifests and workflows, plus official documentation and live pricing from Hetzner, Kubernetes, K3s, Traefik, Caddy, Docker, CloudNativePG, and `docker-rollout`.

## Key findings for decision #10

1. **`watchface` and `sailingapp` are tightly coupled on the existing Hetzner cluster.** `sailingapp` puts its Traefik `IngressRoute` inside the `watchface` namespace to reuse `watchface-tls` for `ivan-b.com`, stores its `yas_user`, `yas_route`, and `yas_waypoint` tables in the same `WatchService` database inside `pg-watchface`, and receives duplicated copies of the same SOPS secret files (`base.sops.env` and `pg-secret.sops.env`). Deleting the `watchface` namespace or its ArgoCD app will take `sailingapp` offline and stop Postgres backups.
2. **Hetzner Cloud pricing changed in 2026 and the cheapest 4 GB tiers are currently out of stock.** Legacy `CX22`/`CX32` plans are deprecated. Hetzner raised prices for new cloud orders on 2026-06-15 and cut Helsinki (`HEL1`) `CPX`/`CCX` prices by 15% on 2026-11-10. As of 2026-12-25, every Cost-Optimized plan (`CX23` at EUR 5.99/mo, `CAX11` at EUR 6.49/mo) is marked unavailable for new orders. Available Regular Performance plans start at `CPX02` (1 vCPU, 1 GB RAM, EUR 5.49/mo in HEL1) and `CPX12` (1 vCPU, 2 GB RAM, EUR 9.99/mo in HEL1), excl. VAT and incl. Primary IPv4.
3. **Deploying `wf-proxy` into the existing Hetzner k8s cluster costs EUR 0 extra and solves `ivan-b.com` path routing cleanly.** Replacing 9 watchface pods (920 MiB requested memory) with 2 static Go pods frees ~800 MiB of RAM, requires no DNS or TLS changes, and gives real multi-node failover across node reboots. Note that rescaling existing grandfathered Hetzner nodes moves them onto the higher June 2026 pricing.
4. **Moving `wf-proxy` to a standalone Hetzner VM forces a path-routing decision for `ivan-b.com` and rules out single-node k3s at current prices.** Hetzner Cloud Load Balancer (`LB11`, EUR 7.49/mo) cannot route `/watch-api` and `/yas-api/` to different hosts. A standalone `CPX02` (EUR 5.49/mo in HEL1) runs Docker Compose with Caddy or Traefik + `docker-rollout` comfortably, whereas single-node K3s needs at least 2 vCPU and 2 GB RAM (1,596 MiB measured baseline), which requires `CPX22` (EUR 16.99/mo in HEL1) while `CX23`/`CAX11` remain unavailable.

## Current Hetzner topology in watch-cluster

### Cluster-level infrastructure

Cluster bootstrapping and add-on installation live outside `../watch-cluster/`, but the deployment manifests and `grafana-dashboard.json` confirm the components running on Hetzner today:

- **Multi-node Kubernetes (at least 3 nodes).** `Cluster/pg-watchface` runs `instances: 3` with `affinity.enablePodAntiAffinity: true` and `topologyKey: kubernetes.io/hostname` (`../watch-cluster/deploy/setup-deployment/base/postgres.yaml#L8,L56-L58`).
- **Traefik ingress controller.** Runs in namespace `traefik` (`../watch-cluster/grafana-dashboard.json#L99`) serving `traefik.io/v1alpha1` `IngressRoute` objects on entrypoint `websecure` (`../watch-cluster/deploy/argo-watchface/base/ingress.yaml#L1-L8`). Because `IngressRoute/sailingapp` sits in namespace `watchface` and targets a Service in namespace `sailingapp`, Traefik currently runs with `providers.kubernetesCRD.allowCrossNamespace=true` ([Traefik Kubernetes CRD docs](https://doc.traefik.io/traefik/reference/install-configuration/providers/kubernetes/kubernetes-crd/)).
- **cert-manager.** Issues TLS certificates via `ClusterIssuer/letsencrypt-dns` using DNS-01 validation (`../watch-cluster/deploy/argo-watchface/base/certificate.yaml#L1-L12`).
- **ArgoCD.** Runs in namespace `argocd` and manages two `Application` objects (`watchface` and `sailingapp`) pointing to `https://github.com/Laverlin/WatchCluster` at `HEAD` (`../watch-cluster/deploy/setup-deployment/base/argo-deploy-watchface.yaml#L1-L17`, `../watch-cluster/deploy/setup-deployment/base/argo-deploy-sailingapp.yaml#L1-L17`). Neither specifies `syncPolicy.automated`; both set `PrunePropagationPolicy=foreground`.
- **CloudNativePG and Longhorn.** CNPG manages `pg-watchface` backed by `storageClass: local-longhorn` (`../watch-cluster/deploy/setup-deployment/base/postgres.yaml#L1-L5,L52-L53`).
- **Shared Kafka and observability.** Secrets inject `KAFKA_URL`, `LOKI_URL`, and `OTEL_URL` into both apps (`../watch-cluster/deploy/setup-deployment/base/base.sops.env#L1-L3`). `../watch-cluster/grafana-dashboard.json#L99,L266,L3292` queries Prometheus (scraping Traefik and app metrics) and `pg-watchface` directly for watchface product analytics.

### Workload inventory, replicas, and resource requests

All Hetzner workloads come from three Kustomize overlays: `deploy/setup-deployment/overlays/hetzner`, `deploy/argo-watchface/overlays/hetzner`, and `deploy/argo-sailingapp/overlays/hetzner`. None of the Deployments or CNPG clusters define CPU requests, CPU limits, or memory limits.

| Namespace | Workload | Kind | Replicas (Hetzner) | Image | Explicit mem request | Probes | Source |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `watchface` | `watchface-api` (nginx sidecar + .NET 6 API) | Deployment | 1 | `nginx:alpine`, `ilaverlin/watchcluster-api:latest` | 20 Mi + 200 Mi = 220 Mi | startup, readiness, liveness (`/health/ready`, `/health/live`) on API only | `../watch-cluster/deploy/argo-watchface/base/deployment-api.yaml#L1-L105`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L42-L43` |
| `watchface` | `watchface-dbsink` | Deployment | 2 | `ilaverlin/watchcluster-dbsink:latest` | 50 Mi x 2 = 100 Mi | startup, liveness | `../watch-cluster/deploy/argo-watchface/base/deployment-dbsink.yaml#L1-L72`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L44-L45` |
| `watchface` | `watchface-exchange` | Deployment | 2 | `ilaverlin/watchcluster-servicehost:latest` | 100 Mi x 2 = 200 Mi | startup, liveness | `../watch-cluster/deploy/argo-watchface/base/deployment-exchange.yaml#L1-L66`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L46-L47` |
| `watchface` | `watchface-location` | Deployment | 2 | `ilaverlin/watchcluster-servicehost:latest` | 100 Mi x 2 = 200 Mi | startup, liveness | `../watch-cluster/deploy/argo-watchface/base/deployment-location.yaml#L1-L61`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L48-L49` |
| `watchface` | `watchface-weather` | Deployment | 2 | `ilaverlin/watchcluster-servicehost:latest` | 100 Mi x 2 = 200 Mi | startup, liveness | `../watch-cluster/deploy/argo-watchface/base/deployment-weather.yaml#L1-L66`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L50-L51` |
| `watchface` | `watchface-view-refresh` | CronJob (`0 9 * * *`) | 1/day | `ilaverlin/pg-client:latest` | none | none | `../watch-cluster/deploy/argo-watchface/base/refresh-view.yaml#L3-L48` |
| `watchface` | `pg-watchface` | CNPG `Cluster` | 3 | CNPG default PG | none (15 Gi PVC x 3 on `local-longhorn`) | CNPG managed | `../watch-cluster/deploy/setup-deployment/base/postgres.yaml#L1-L58` |
| `sailingapp` | `sailingapp-api` (nginx sidecar + Go Gin API) | Deployment | 1 | `nginx:alpine`, `ilaverlin/yas-restapi:latest` | 20 Mi + none | none | `../watch-cluster/deploy/argo-sailingapp/base/deployment-api.yaml#L1-L70`, `../watch-cluster/deploy/argo-sailingapp/overlays/hetzner/kustomization.yaml#L38-L40` |
| `sailingapp` | `sailingapp-bot` | Deployment | 1 | `ilaverlin/yas-bot:latest` | none | startup, liveness | `../watch-cluster/deploy/argo-sailingapp/base/deployment-bot.yaml#L1-L63` |
| `sailingapp` | `sailingapp-processor` | Deployment | 1 | `ilaverlin/yas-processor:latest` | none | none | `../watch-cluster/deploy/argo-sailingapp/base/deployment-processor.yaml#L1-L43` |

Two deployment quirks stand out in the current manifests:

- **`watchface-api` runs only 1 replica today.** Even though the Kafka worker deployments run 2 replicas each, the HTTP front door runs `count: 1` (`../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L42-L43`), and its nginx sidecar has no readiness probe or `preStop` hook.
- **Broken JSON patch in `sailingapp` Hetzner overlay.** `../watch-cluster/deploy/argo-sailingapp/overlays/hetzner/kustomization.yaml#L11-L21` targets `labelSelector: kubernetes.io/language=go` and patches `/spec/template/spec/containers/2/env/0/value`, even though `sailingapp-api` only has container indices 0 and 1 and `sailingapp-processor` only has index 0.

### CI/CD, container registry, and secrets management

- **Docker Hub registry (`ilaverlin/*`).** `../watch-cluster/.github/workflows/main-build.yml#L54-L115` builds and pushes 6 images (`watchcluster-api`, `watchcluster-servicehost`, `watchcluster-dbsink`, `yas-bot`, `yas-restapi`, `yas-processor`) tagged both `:latest` and `:1.0.<YYDDD>.<run_number>`. The workflow runs on both `push` and `pull_request` to `main` (`main-build.yml#L3-L8`), so PR builds overwrite `:latest` on Docker Hub.
- **Mutable `:latest` deployment tags.** Every Deployment references `:latest`. Because Kubernetes Deployments only trigger rollouts when `.spec.template` changes ([Kubernetes Deployments docs](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/)), pushing a new `:latest` image does not cause ArgoCD to roll pods automatically.
- **SOPS + age secret workflow.** `../watch-cluster/.sops.yaml#L1-L3` encrypts `*.sops.env` files with a single `age` public key. `../watch-cluster/deploy/setup-deployment.sh#L39-L57` copies `deploy/setup-deployment/` to `$HOME/projects/deploy/wf-deploy`, decrypts all `*.sops.*` files locally with `sops -d`, runs `kubectl apply --kubeconfig "$HOME/remote-kube/$1/config" -k "$TEMP_DEPLOY_DIR/overlays/$1"`, and deletes the temporary directory via `trap cleanup EXIT`.

## Coupling between watchface and sailingapp

Retiring the old `watchface` stack requires untangling five shared surfaces. Deleting `Namespace/watchface` or ArgoCD `Application/watchface` before decoupling will break `sailingapp`.

1. **Shared `ivan-b.com` TLS certificate and Traefik `IngressRoute` namespace.**
   - `Certificate/watchface` lives in namespace `watchface`, requests a cert for `ivan-b.com` from `ClusterIssuer/letsencrypt-dns`, and writes `Secret/watchface-tls` in namespace `watchface` (`../watch-cluster/deploy/argo-watchface/base/certificate.yaml#L1-L12`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L25-L38`).
   - `IngressRoute/watchface-api` routes `Host('ivan-b.com') && PathPrefix('/watch-api')` to `watchface-api:8080` using `watchface-tls` (`../watch-cluster/deploy/argo-watchface/base/ingress.yaml#L1-L16`, `../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L10-L23`).
   - `IngressRoute/sailingapp` is also deployed into **namespace `watchface`** (`../watch-cluster/deploy/argo-sailingapp/base/ingress.yaml#L4-L5,L12-L17`) so it can reference `tls.secretName: watchface-tls`, while forwarding `Host('ivan-b.com') && PathPrefix('/yas-api/')` cross-namespace to `Service/sailingapp:8080` in namespace `sailingapp` (`../watch-cluster/deploy/argo-sailingapp/overlays/hetzner/kustomization.yaml#L22-L35`).
   - Because `../watch-cluster/deploy/argo-watchface/base/kustomization.yaml#L20,L31` owns both `namespace.yaml` and `certificate.yaml`, pruning `argo-watchface` destroys `watchface-tls` and `IngressRoute/sailingapp`.

2. **Shared CloudNativePG cluster and single `WatchService` database.**
   - `Cluster/pg-watchface` and daily `ScheduledBackup/pg-watchface-backup` (`0 0 0 * * *`) live in namespace `watchface` (`../watch-cluster/deploy/setup-deployment/base/postgres.yaml#L4-L5`, `../watch-cluster/deploy/setup-deployment/overlays/hetzner/scheduled-backup.yaml#L5-L12`).
   - Both `sailingapp-api` and `sailingapp-processor` read `YASR_pgUrl` from `Secret/pg-secret` key `wf_pg_url` (`../watch-cluster/deploy/argo-sailingapp/base/deployment-api.yaml#L55-L59`, `../watch-cluster/deploy/argo-sailingapp/base/deployment-processor.yaml#L39-L43`).
   - `../watch-cluster/deploy/setup-deployment/base/dump.sql#L40-L45,L287-L334` and `../watch-cluster/IB.YasDataApi/dal/database/schema.sql#L1-L30` confirm that `yas_user`, `yas_route`, and `yas_waypoint` reside in schema `public` of the same `WatchService` database as `DeviceInfo` and watchface analytics tables.
   - `pg-watchface` backs up WAL and base backups to `s3://ib.pg-backup/pg-hetzner` using `aws_key_id` and `aws_secret_key` from `Secret/watchface` in namespace `watchface` (`../watch-cluster/deploy/setup-deployment/base/postgres.yaml#L22-L29`, `../watch-cluster/deploy/setup-deployment/overlays/hetzner/kustomization.yaml#L48-L65`). Because `endpointURL` is omitted, CloudNativePG uses Amazon S3 by default ([CloudNativePG Object Stores Appendix](https://cloudnative-pg.io/documentation/1.24/appendixes/object_stores/)).

3. **Duplicated monolithic SOPS secrets.**
   - `../watch-cluster/deploy/setup-deployment/base/kustomization.yaml#L18-L35` generates `Secret/watchface` (ns `watchface`) and `Secret/sailingapp` (ns `sailingapp`) from the exact same `base.env` merged with `hetzner.env`, and duplicates `pg-secret.env` into both namespaces.
   - `../watch-cluster/deploy/setup-deployment/base/base.sops.env#L1-L16` mixes upstream watchface API keys (`LOCATION_AUTH_KEY`, `APPLE_DARK_SKY_KEY`, `OPEN_WEATHER_KEY`, `TWELVE_DATA_KEY`, `CURRENCY_CONVERTER_KEY`, `DARK_SKY_KEY`), sailingapp Telegram keys (`TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`), and cluster-wide infra keys (`KAFKA_URL`, `LOKI_URL`, `OTEL_URL`, `aws_key_id`, `aws_secret_key`, `az_storage_account`, `az_sas_token`). `hetzner.sops.env` overrides only `TELEGRAM_BOT_TOKEN`.

4. **Shared Kafka and observability infrastructure.**
   - `sailingapp-api`, `sailingapp-bot`, and `sailingapp-processor` all depend on `KAFKA_URL` (topic `yas-msgs`) and `OTEL_URL`; `sailingapp-bot` also depends on `LOKI_URL` (`../watch-cluster/deploy/argo-sailingapp/base/deployment-bot.yaml#L24-L47`). Dropping Kafka and Loki/OTel from `wf-proxy` reduces load on those services but does not allow removing them from the cluster while `sailingapp` runs.

5. **Dead legacy routes in `watchface-nginx`.**
   - `../watch-cluster/deploy/argo-watchface/base/configmap-nginx.yaml#L39-L65` still defines proxy blocks for `/garminapi/routelist/`, `/garminapi/wf-service/`, and `/api/v2.0/YASail/`. Traefik's Hetzner `IngressRoute` only routes `PathPrefix('/watch-api')` to `watchface-api` (`../watch-cluster/deploy/argo-watchface/overlays/hetzner/kustomization.yaml#L22`), so those legacy nginx rules receive no traffic via `ivan-b.com`.

## Hetzner Cloud server tiers and pricing

All prices below were verified on 2026-12-25 from Hetzner's official product pages and documentation. Every server price is **excl. VAT** (EU consumers add local VAT, e.g. 19% in Germany) and **includes one Primary IPv4 address** (EUR 0.50/mo, USD 0.60/mo; IPv6-only servers subtract EUR 0.50/mo) ([Hetzner IP pricing](https://docs.hetzner.com/general/infrastructure-and-availability/ipv4-pricing/)).

### 2026 pricing changes and deprecation rules

- **Legacy `CX22`/`CX32` deprecated.** Gen1 (`CX11`-`CX51`) and Gen2 (`CX22`-`CX52`) plans are retired and unavailable for new orders ([Hetzner Deprecated server plans](https://docs.hetzner.com/cloud/servers/deprecated-plans/)).
- **2026-06-15 price hike for new orders and rescales.** Hetzner increased monthly prices on all cloud server plans for new orders and rescales due to hardware procurement costs. Existing rented servers keep legacy pricing unless rescaled or transferred to a project in a different currency ([Hetzner Pressroom, 2026-05-27 / edited 2026-06-15](https://www.hetzner.com/pressroom/standardization-and-price-adjustment-of-our-server-products/); [Hetzner Billing FAQ](https://docs.hetzner.com/cloud/billing/faq/)).
- **2026-11-10 Helsinki discount.** Hetzner cut `CPX` (Regular Performance) and `CCX` (General Purpose) prices in Helsinki (`HEL1`) by 15% for new orders and rescales ([Hetzner Pressroom, 2026-11-10](https://www.hetzner.com/pressroom/price-reduction-cloud-servers-in-helsinki-now-15-percent-cheaper/)).
- **Cost-Optimized stock shortage.** Hetzner explicitly notes limited hardware supply on Cost-Optimized plans and temporary location restrictions ([Hetzner General FAQ](https://docs.hetzner.com/cloud/general/faq/)). As of 2026-12-25, every `CX` and `CAX` tier on [hetzner.com/cloud/cost-optimized](https://www.hetzner.com/cloud/cost-optimized/) carries the `not available` status.

### EU (`eu-central`) shared-vCPU tiers near the ~$15/month budget

All EU servers (`FSN1` Falkenstein, `NBG1` Nuremberg, `HEL1` Helsinki) include **20 TB/month** outbound traffic, with EUR 1.00/TB overage; inbound traffic and internal traffic within `eu-central` (including between Hetzner Cloud servers over public or private IPs) are free ([Hetzner Billing FAQ](https://docs.hetzner.com/cloud/billing/faq/)).

| Plan | Line | Architecture | vCPU | RAM | NVMe | HEL1 (EUR/mo) | FSN1 / NBG1 (EUR/mo) | Status (2026-12-25) | Source |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `CPX02` | Regular Performance | Shared AMD (x86_64) | 1 | 1 GB | 20 GB | 5.49 | 6.49 | Available | [hetzner.com/cloud/regular-performance](https://www.hetzner.com/cloud/regular-performance/) |
| `CPX12` | Regular Performance | Shared AMD (x86_64) | 1 | 2 GB | 40 GB | 9.99 | 11.99 | Available | [hetzner.com/cloud/regular-performance](https://www.hetzner.com/cloud/regular-performance/) |
| `CPX22` | Regular Performance | Shared AMD (x86_64) | 2 | 4 GB | 80 GB | 16.99 | 19.99 (NBG1) | Available (over budget alone) | [hetzner.com/cloud/regular-performance](https://www.hetzner.com/cloud/regular-performance/) |
| `CX23` | Cost-Optimized | Shared Intel/AMD | 2 | 4 GB | 40 GB | 5.99 | 5.99 (NBG1) | Not available | [hetzner.com/cloud/cost-optimized](https://www.hetzner.com/cloud/cost-optimized/) |
| `CAX11` | Cost-Optimized | Shared Ampere (Arm64) | 2 | 4 GB | 40 GB | 6.49 | 6.49 (NBG1) | Not available | [hetzner.com/cloud/cost-optimized](https://www.hetzner.com/cloud/cost-optimized/) |
| `CX33` | Cost-Optimized | Shared Intel/AMD | 4 | 8 GB | 80 GB | 8.99 | 8.99 (NBG1) | Not available | [hetzner.com/cloud/cost-optimized](https://www.hetzner.com/cloud/cost-optimized/) |
| `CAX21` | Cost-Optimized | Shared Ampere (Arm64) | 4 | 8 GB | 80 GB | 10.99 | 10.99 (NBG1) | Not available | [hetzner.com/cloud/cost-optimized](https://www.hetzner.com/cloud/cost-optimized/) |

US (`ASH`, `HIL`) and Singapore (`SIN`) tiers start higher (`CPX11` US at EUR 17.99/mo with 1 TB traffic; `CPX02` SIN at EUR 7.99/mo with 0.5 TB traffic) and add cross-zone egress fees if talking to the existing EU cluster ([Hetzner Locations](https://docs.hetzner.com/cloud/general/locations/)).

### Relevant Hetzner add-ons and budget fit

| Product | Price (excl. VAT) | Key limits and notes | Source |
| --- | --- | --- | --- |
| Primary IPv4 | EUR 0.50/mo (USD 0.60/mo) | Already included in server prices above. IPv6 is free, but public Garmin watch clients require IPv4 unless fronted by an IPv4 proxy. | [Hetzner Primary IPs](https://docs.hetzner.com/cloud/servers/primary-ips/overview/) |
| Cloud Firewall | EUR 0 | Up to 500 rules per firewall, 80,000 concurrent connections per server. | [Hetzner Firewalls](https://docs.hetzner.com/cloud/firewalls/overview/) |
| Cloud Private Networks | EUR 0 | Free internal traffic within `eu-central`. | [Hetzner Billing FAQ](https://docs.hetzner.com/cloud/billing/faq/) |
| Load Balancer `LB11` | EUR 7.49/mo | 10,000 concurrent connections, 5 services, 25 targets, 10 TLS certs, 1 TB EU traffic, incl. IPv4. Port-level Round Robin or Least Connections only; no URL path routing across different target pools. | [hetzner.com/cloud/load-balancer](https://www.hetzner.com/cloud/load-balancer/), [Hetzner Load Balancers Overview](https://docs.hetzner.com/networking/load-balancers/overview/) |
| Hetzner Object Storage (S3) | EUR 6.49/mo base | Includes 1 TB storage + 1 TB egress; billed hourly whenever at least 1 bucket exists (even if empty). Free PUT/GET/DELETE and free `eu-central` internal traffic. **64 KB minimum billable object size.** | [hetzner.com/storage/object-storage](https://www.hetzner.com/storage/object-storage/) |
| Automated VM Backups | 20% of server price | 7 daily slots. Unneeded for a stateless proxy deployed from Git and container registry. | [Hetzner Billing FAQ](https://docs.hetzner.com/cloud/billing/faq/) |

For a ~$15/month total budget covering compute, S3 **Watch Usage Event** storage, and **Service Telemetry** observability:

- **Reusing existing AWS S3 (`s3://ib.pg-backup`) beats Hetzner Object Storage.** Storing ~1M to 1.3M monthly **Watch Usage Events** as batched Parquet or compressed JSONL uses well under 1 GB/year, which costs cents/month on AWS S3 versus Hetzner Object Storage's EUR 6.49/mo minimum floor.
- **Avoid rescaling grandfathered cluster nodes unless downsizing beats the June 2026 rate jump.** Deleting the old watchface pods frees ~800 MiB of RAM on the existing cluster, but rescaling any existing pre-June-2026 Hetzner VM resets its billing rate to current prices ([Hetzner Billing FAQ](https://docs.hetzner.com/cloud/billing/faq/)). Check current invoice prices before resizing existing nodes.

## Zero-downtime multi-replica deployment options

`wf-proxy` is a small stateless Go binary handling 20 to 30 req/min (~0.5 req/sec). Running 2 replicas is for zero-downtime deploys and process resilience, not CPU saturation. Each Go replica typically needs ~15 to 40 MiB RAM at this traffic level.

### Option A: Existing Hetzner Kubernetes cluster alongside `sailingapp`

- **Rollout mechanics.** A standard Kubernetes `Deployment` with `replicas: 2`, `strategy.type: RollingUpdate`, `maxSurge: 1`, and `maxUnavailable: 0` brings up a third pod, waits for its `readinessProbe` (`/health/ready`) to pass, and only then terminates one old pod at a time ([Kubernetes Deployments](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/)).
- **Zero-dropped-request shutdown.** During pod deletion, kubelet sends `SIGTERM` in parallel with EndpointSlice updates removing the pod from Service endpoints ([Kubernetes Termination of Pods](https://kubernetes.io/docs/concepts/workloads/pods/pod-termination/)). Adding a `lifecycle.preStop` delay (5s) before Go's `http.Server.Shutdown()` drains in-flight upstream requests (within `terminationGracePeriodSeconds: 30`) eliminates the EndpointSlice propagation race.
- **Multi-node resilience.** Adding preferred `podAntiAffinity` across `kubernetes.io/hostname` places the 2 replicas on different nodes of the existing 3+ node cluster, surviving single-node OS reboots or host maintenance without downtime.
- **Routing and TLS.** Zero DNS or certificate changes. Update `IngressRoute/watchface-api` to route `Host('ivan-b.com') && PathPrefix('/watch-api')` directly to `Service/wf-proxy` (dropping the `nginx` sidecar completely) while leaving `watchface-tls`, `Certificate/watchface`, `IngressRoute/sailingapp`, and `pg-watchface` untouched.
- **Deploy trigger fix.** Replace `:latest` tags with immutable git SHA or semver tags so ArgoCD or `kubectl set image` triggers deterministic rollouts and clean `kubectl rollout undo` rollbacks.
- **Cost and tradeoffs.** EUR 0 incremental hosting cost, and retiring the old watchface pods frees ~800 MiB of RAM on the cluster. The catch is that `wf-proxy` stays tied to the existing cluster's upgrade and operational lifecycle.

### Option B: Standalone Hetzner VM with Docker Compose and reverse proxy

Plain `docker compose up --no-deps -d wf-proxy` stops, destroys, and recreates containers in place, causing brief downtime ([Docker Compose in production](https://docs.docker.com/compose/how-tos/production/)). `deploy.update_config` in the Compose Deploy Specification is executed by Docker Swarm (`docker stack deploy`), not standalone `docker compose` ([Compose Deploy Specification](https://docs.docker.com/reference/compose-file/deploy/)). Two proven patterns avoid downtime on a single Docker host:

1. **Caddy + two-slot blue/green or sequential replica rolling update (simplest and lowest risk).**
   - Caddy obtains and renews Let's Encrypt certificates automatically on ports 80/443 ([Caddy Automatic HTTPS](https://caddyserver.com/docs/automatic-https)) and applies config changes with zero dropped connections via `caddy reload` ([Caddy CLI docs](https://caddyserver.com/docs/command-line)).
   - Run two Compose services (`wf-proxy-a` and `wf-proxy-b` on loopback ports, e.g. `127.0.0.1:8081` and `127.0.0.1:8082`) behind Caddy `reverse_proxy` with active health checks (`health_uri /health/ready`, `health_interval 2s`), passive health checks (`fail_duration 10s`), and retries (`lb_try_duration 5s`, `lb_retries 2`; Caddy retries `GET` requests by default, which covers every watchface request) ([Caddy reverse_proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)).
   - During deployment, mark replica A draining (or swap the Caddyfile to route only to B and run `caddy reload`), wait for in-flight requests to finish, recreate replica A with the new image, wait for `/health/ready`, then repeat for replica B. No Docker socket access is exposed to the proxy.
2. **Traefik (Docker provider) + `docker-rollout` CLI plugin.**
   - Run `wf-proxy` with `deploy.replicas: 2` (no `container_name:` and no host `ports:` bindings). Traefik discovers containers via Docker labels and drops unhealthy backends via `loadBalancer.healthcheck` ([Traefik Docker provider](https://doc.traefik.io/traefik/reference/install-configuration/providers/docker/), [Traefik HTTP Services](https://doc.traefik.io/traefik/reference/routing-configuration/http/load-balancing/service/)).
   - Running `docker rollout wf-proxy --pre-stop-hook "..."` scales from 2 to 4 containers, waits for Docker `HEALTHCHECK` plus `--wait-after-healthy` (default 3s), runs the pre-stop hook to fail the old containers' healthchecks and sleep while draining, then removes the old containers ([wowu/docker-rollout README](https://github.com/wowu/docker-rollout)).
   - Traefik's Docker provider requires access to `/var/run/docker.sock`, which grants root-equivalent host privileges unless restricted behind a read-only socket proxy ([Traefik Docker API Access security note](https://doc.traefik.io/traefik/reference/install-configuration/providers/docker/)).

- **VM sizing and cost.** Fits easily on `CPX02` (1 vCPU, 1 GB RAM, 20 GB NVMe, **EUR 5.49/mo in HEL1** or EUR 6.49/mo in FSN1/NBG1, excl. VAT). Two Go replicas (~60 MiB) + Caddy (~40 MiB) + OS and Docker daemon (~250 MiB) use ~350 to 400 MiB total, leaving ~600 MiB free. If `CX23` (2 vCPU, 4 GB, EUR 5.99/mo) or `CAX11` (2 vCPU, 4 GB Arm64, EUR 6.49/mo) returns to stock, 4 GB costs only EUR 0.50 to 1.00 more.
- **Single-host limit.** Zero-downtime deploys work cleanly, but host kernel reboots or Hetzner hypervisor maintenance still cause a short outage because both replicas share one VM.

#### Routing `ivan-b.com/watch-api` vs `ivan-b.com/yas-api/` when split across hosts

Released Garmin Connect IQ watch faces hardcode `https://ivan-b.com/watch-api/v2/YAFace`, and `sailingapp` shares the same apex hostname (`ivan-b.com/yas-api/`). Standard DNS `A`/`AAAA` records can point `ivan-b.com` to only one IP, and Hetzner's `LB11` does not support URL path routing to separate target pools. Splitting `wf-proxy` onto a standalone VM requires one of four routing topologies:

1. **Standalone VM owns `ivan-b.com` DNS and reverse-proxies `/yas-api/` to the existing k8s cluster.** Caddy (or Traefik) on the new VM terminates TLS for `ivan-b.com`, serves `/watch-api` locally, and proxies `/yas-api/` to the k8s cluster (free traffic inside `eu-central`, ideally over a shared Hetzner Private Network). `wf-proxy` stays up during k8s maintenance, though a VM reboot briefly interrupts both apps. Requires transferring ACME cert issuance for `ivan-b.com` to the VM (HTTP-01 or DNS-01).
2. **Existing k8s Traefik keeps `ivan-b.com` DNS and proxies `/watch-api` to the new VM.** Uses a Traefik File provider or Kubernetes `ExternalName` Service (`providers.kubernetesCRD.allowExternalNameServices=true`) pointing to the VM over Private Network. Easy cutover, but `wf-proxy` inherits every outage on the old cluster, negating most of the isolation benefit.
3. **Cloudflare reverse proxy / Worker in front of `ivan-b.com`.** Routes `/watch-api*` to the new VM and `/yas-api*` to the k8s cluster so both origins fail independently. Adds an external DNS/TLS proxy hop and Cloudflare Worker/routing config to maintain.
4. **Move `sailingapp` to a subdomain (e.g. `yas.ivan-b.com`).** Cleanest DNS split because `ivan-b.com` then belongs solely to `wf-proxy`, but requires changing `sailingapp` clients (which map #1 marks out of scope).

### Option C: Standalone Hetzner VM running single-node K3s

- **Rollout mechanics.** Same Kubernetes `Deployment` rolling updates (`maxSurge: 1`, `maxUnavailable: 0`, probes, `preStop`) as Option A, with Traefik v3 and `ServiceLB` (hostPort 80/443) bundled out of the box ([K3s Networking Services](https://docs.k3s.io/networking/networking-services)).
- **Hardware and cost mismatch.** Official K3s documentation lists **2 CPU cores and 2 GB RAM** as the minimum for a K3s Server node ([K3s Requirements](https://docs.k3s.io/installation/requirements)). Official K3s profiling measures **1,596 MiB RAM** (Kine/SQLite) or **1,606 MiB RAM** (embedded etcd) for a single-node server with packaged components and a minimal workload ([K3s Resource Profiling](https://docs.k3s.io/reference/resource-profiling)).
  - `CPX02` (1 vCPU, 1 GB, EUR 5.49/mo) cannot run K3s reliably.
  - `CPX12` (1 vCPU, 2 GB, EUR 9.99/mo HEL1 / EUR 11.99/mo DE) misses the 2-core minimum, leaves minimal headroom after control plane + Traefik + cert-manager, and eats ~65% to 80% of the ~$15/month budget before VAT, S3, and observability.
  - `CPX22` (2 vCPU, 4 GB, EUR 16.99/mo HEL1) blows the entire budget on compute alone.
- **Verdict.** Single-node K3s gives no availability advantage over Option B (still one VM, still has the `ivan-b.com` split-routing problem), costs more RAM and money while `CX23`/`CAX11` are out of stock, and keeps Kubernetes control-plane maintenance for a single Go service.

## Side-by-side comparison for grilling ticket #10

| Dimension | Option A: Existing Hetzner k8s cluster | Option B: Standalone VM (`CPX02` HEL1) + Docker Compose + Caddy/Traefik | Option C: Standalone VM + single-node K3s |
| --- | --- | --- | --- |
| Incremental monthly compute (excl. VAT) | EUR 0 | EUR 5.49 (`CPX02` HEL1) or EUR 5.99 (`CX23` when restocked) | EUR 9.99 (`CPX12` HEL1, underspec) or EUR 16.99 (`CPX22` HEL1) |
| Fits ~$15/mo total budget (with S3 + observability) | Easily | Yes (with AWS S3 and free/cheap observability) | No (until `CX23`/`CAX11` restocks) |
| Zero-downtime deploys (2+ replicas) | Native (`RollingUpdate`, `maxSurge: 1`, `maxUnavailable: 0`, `preStop`) | Yes (Caddy reload/sequential drain, or Traefik + `docker-rollout`) | Native (same as Option A) |
| Survives single-node reboot | Yes (anti-affinity across 3+ cluster nodes) | No (single VM) | No (single VM) |
| `ivan-b.com` path routing (`/watch-api` vs `/yas-api/`) | Already works natively in Traefik | Requires cross-host reverse proxy hop or moving `sailingapp` subdomain | Same split-routing burden as Option B |
| TLS management | Existing cert-manager (`letsencrypt-dns`, `watchface-tls`) | Caddy automatic HTTPS or Traefik ACME | Bundled Traefik + cert-manager or Traefik ACME |
| Operational overhead | Zero new infra; reuses existing ArgoCD + SOPS workflow | Low (1 VM, systemd/Compose, Caddyfile, SSH/GH Actions deploy) | High for 1 service (K3s upgrades + control plane + split routing) |
| Decoupled from `sailingapp` / old cluster | No (shares cluster, ingress, cert) | Yes if VM owns `ivan-b.com` DNS (VM proxies `/yas-api/` to cluster) | Same as Option B |

## Open questions to resolve in ticket #10

1. **Is the existing Hetzner k8s cluster staying up indefinitely for `sailingapp`, or is retiring that cluster a goal?** If the cluster stays up for `sailingapp` anyway, Option A saves EUR 5.49+/mo, avoids split-host routing on `ivan-b.com`, and keeps multi-node failover. If retiring the cluster is planned, Option B (`CPX02` HEL1 + Docker Compose + Caddy) avoids investing in Kubernetes manifests you plan to throw away.
2. **What are the current Hetzner node specs and grandfathered prices on the existing cluster?** Because rescaling existing nodes triggers June 2026 pricing, check whether freeing ~800 MiB of watchface RAM actually saves money or merely creates headroom.
3. **If choosing Option B, which host owns `ivan-b.com` DNS?** Putting Caddy on the new VM as the front door (proxying `/yas-api/` to the cluster over Private Network) isolates `wf-proxy` from cluster restarts; keeping Traefik in front is simpler for cutover but leaves `wf-proxy` dependent on the old cluster.
4. **How should `watchface` resources be safely pruned from `watch-cluster` without breaking `sailingapp`?** Before deleting `argo-watchface`, `Certificate/watchface` (`watchface-tls`), `IngressRoute/sailingapp`, `Cluster/pg-watchface`, and the S3 backup credentials in `Secret/watchface` must stay intact or be migrated into `sailingapp` / shared cluster config.
