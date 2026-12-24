# Observability, Grafana Cloud limits, and S3 watch analytics

Research for [yet-an-other/wf-proxy#6](https://github.com/yet-an-other/wf-proxy/issues/6), feeding [yet-an-other/wf-proxy#7](https://github.com/yet-an-other/wf-proxy/issues/7).

Baseline workload and constraints from [yet-an-other/wf-proxy#1](https://github.com/yet-an-other/wf-proxy/issues/1):
- Traffic: 20 to 30 req/min (28,800 to 43,200 req/day; 864,000 to 1,296,000 req/30-day month, up to 1,339,200 req/31-day month). Calculations below use 1.0M to 1.3M requests/month.
- Budget: ~$15/month total across Hetzner hosting, S3 storage, and observability.
- Replicas: 2 stateless Go replicas for zero-downtime deploys.
- Existing S3 bucket in `watch-cluster`: `s3://ib.pg-backup` on AWS S3 (`deploy/setup-deployment/base/postgres.yaml:22-30`, `deploy/setup-deployment/overlays/hetzner/kustomization.yaml:58-63`).

---

## Current watch-cluster baseline

### Watch Usage Event storage and materialized views

`watch-cluster` pushes four Kafka message types into Postgres via `IB.WatchCluster.DbSink/SinkService.cs:56-152`, merging them by `requestid` into two tables (`deploy/setup-deployment/base/dump.sql:35-44, 159-185`):

- `"DeviceInfo"`: `id`, `"DeviceId"` (unique), `"DeviceName"`, `"FirstRequestTime"` (defaults to `now()` on first insert via `add_device`, `dump.sql:99-134`, `SinkService.cs:71-76`).
- `"CityInfo"`: `requestid`, `"DeviceInfoId"`, `"RequestTime"`, `"Lat"`, `"Lon"`, `"CityName"` (**Location Display Name**), `"FaceVersion"`, `"FrameworkVersion"`, `"CIQVersion"`, `"Temperature"`, `"Wind"`, `"PrecipProbability"`, `"BaseCurrency"`, `"TargetCurrency"`, `"ExchangeRate"`, `"RequestType"`.
- New split **Location** fields exist in `IB.WatchCluster.Abstract/Entity/WatchFace/LocationInfo.cs:55-76` (`LocalityName`, `CountryName`, `CountryCode`), though `DbSink` only wrote `CityName`. `WeatherInfo.cs:51-62` also carries `TemperatureHigh` and `TemperatureLow` marked `[NotColumn]`.

Because scanning `"CityInfo"` live was slow, a Kubernetes CronJob (`deploy/argo-watchface/base/refresh-view.yaml:1-46`) refreshes three materialized views once daily at 09:00 UTC (`dump.sql:202-255`):
- `total_devices`: all-time `COUNT(DISTINCT d."DeviceId")` grouped by `COALESCE(d."DeviceName", 'nil')`.
- `total_versions`: all-time `COUNT(DISTINCT "DeviceInfoId")` grouped by `"FaceVersion"`.
- `uniq_month`: daily unique devices over the past 1 month (excluding today), split into `"New"` (`FirstRequestTime::date = RequestTime::date`), `"Old"` (`FirstRequestTime::date != RequestTime::date`), and `"Total"` (`New + Old`).

### Service Telemetry instrumentation

`watch-cluster` exports OpenTelemetry metrics and traces via OTLP (`IB.WatchCluster.Api/Program.cs:64-76`, `IB.WatchCluster.ServiceHost/Program.cs:57-67`, `IB.WatchCluster.DbSink/Program.cs:52-60`).

API service metrics (`IB.WatchCluster.Api/Infrastructure/OtelMetrics.cs:15-73`):
- `wc_api_httprequest_count` (counter): labels `status-code`, `endpoint-name`, `endpoint`, `is-websocket`, `is-error` (`Middleware/MetricRequestCounterMiddleware.cs:31-38`).
- `wc_api_message_duration` (histogram, ms).
- `wc_api_active_messages` (observable gauge).
- `wc_api_message_count` (counter): label `is-received` (`Controllers/YaFaceController.cs:130-133`).
- `wc_api_rejected_count` (counter): labels `reason` (`missing-key`, `throttle`, `daily-limit`), `key-field` (`did`) (`Infrastructure/RequestRateLimit.cs:69, 81, 89, 112`). Not yet plotted in the legacy dashboard, worth keeping in `wf-proxy`.
- `wc_api_uptime_gauge` (observable gauge, epoch ms), `wc_api_memoryitems_gauge` (observable gauge, rate-limit cache size).

ServiceHost metrics (`IB.WatchCluster.ServiceHost/Infrastructure/OtelMetrics.cs:15-69`, instantiated per service as `locationinfo`, `weatherinfo`, `exchangerateinfo`):
- `wc_<svc>_uptime_gauge`, `wc_<svc>_memoryitems_gauge`.
- `wc_<svc>_processed_counter` (counter) and `wc_<svc>_processing_duration` (histogram, ms): labels `source-kind` (`Empty`, `Cache`, `Remote`), `status` (`Ok`, `Error`, HTTP status), `remote-source` (`Geoapify`, `AppleDarkSky`, `OpenWeather`, `DarkSky`, `TwelveData`, `ExchangeHost`).
- Cardinality trap in `IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:75-81`: adds a `pair` label formatted as `"{BaseCurrency}:{TargetCurrency}"` from raw caller query params. Because the watchface API is open and keyed only by **Device ID** (`docs/adr/0001-open-watchface-api-keyed-by-device-id.md` in `watch-cluster`), arbitrary `bc`/`tc` strings from a caller would create unbounded Prometheus time series. `wf-proxy` must drop or allowlist `pair` on metrics.

DbSink metric (`IB.WatchCluster.DbSink/Infrastructure/OtelMetrics.cs:5-22`): `wc_dbs_count` with label `type`. Retires with Postgres/Kafka.

### Complete inventory of watch-cluster Grafana panels

`/home/ib/Projects/watch-cluster/grafana-dashboard.json` contains 38 panels across 6 rows: 25 in-scope operational **Service Telemetry** panels (Prometheus), 4 out-of-scope sailing app panels (Prometheus), and 9 **Watch Usage Event** analytics panels (Postgres).

#### Operational Prometheus panels (25 in-scope, 4 out-of-scope)

| Row | Panel (type, line) | PromQL query |
|---|---|---|
| Traefik (L40) | Uptime Traefik (`stat`, L105) | `time() - sum(process_start_time_seconds{namespace="traefik"}) by (node)` (L99) |
| Traefik | Non Success Responses (`piechart`, L174) | `sum(increase(traefik_service_requests_total {code!="200", service="traefik-private"}[$__range])) by (code)` (L168) |
| Traefik | App Requests/Min (`timeseries`, L272) | `sum(rate(traefik_service_requests_total{ exported_service="watchface-watchface-api-40aa5d1055ecfa539cd5@kubernetescrd" }[1m])*60) by (node)` (L266) |
| Traefik | Avg App Request Duration (`stat`, L336) | `sum (rate(traefik_router_request_duration_seconds_sum{ exported_service="..."}[5m])) / sum (rate(traefik_router_request_duration_seconds_count{ exported_service="..."}[5m]) > 0)` (L330) |
| API Service (L349) | Uptime (`stat`, L414) | `time() - wc_api_uptime_gauge/1000` (L408) |
| API Service | Service Requested (`bargauge`, L509) | `[A]` `sum(delta(wc_locationinfo_processed_counter_total{source_kind!="Empty"}[$__range]))` (L479); `[B]` `wc_exchangerateinfo_...` (L490); `[C]` `wc_weatherinfo_...` (L502) |
| API Service | Cached (`bargauge`, L579) | `wc_api_memoryitems_gauge` (L573) |
| API Service | App Requests/Min (`timeseries`, L676) | `increase(wc_api_httprequest_count_total[5m])` (L670) |
| API Service | Avg Processing Duration (`timeseries`, L777) | `sum by (instance, job) (rate(wc_api_message_duration_sum[5m])) / sum by (instance, job) (rate(wc_api_message_duration_count[5m]) > 0)` (L771) |
| Location Service (L790) | Location Uptime (`stat`, L854) | `time() - wc_locationinfo_uptime_gauge/1000` (L848) |
| Location Service | Request Errors (`stat`, L918) | `increase(wc_locationinfo_processed_counter_total{status="Error"}[$__range])` (L912) |
| Location Service | Cache Hit Rate (`piechart`, L990) | `sum(delta(wc_locationinfo_processed_counter_total[$__range])) by (source_kind)` (L984) |
| Location Service | Cached Items (`stat`, L1059) | `wc_locationinfo_memoryitems_gauge` (L1053) |
| Location Service | Avg Processing Duration (`timeseries`, L1160) | `sum (rate(wc_locationinfo_processing_duration_sum[1m])) / sum (rate(wc_locationinfo_processing_duration_count[1m]) > 0)` (L1154) |
| Weather Service (L1173) | Weather Uptime (`stat`, L1237) | `time() - wc_weatherinfo_uptime_gauge/1000` (L1231) |
| Weather Service | Request Errors (`bargauge`, L1310) | `sum(increase(wc_weatherinfo_processed_counter_total{status="Error"}[$__range])) by (remote_source)` (L1304) |
| Weather Service | Weather Providers (`piechart`, L1379) | `sum(delta(wc_weatherinfo_processed_counter_total{source_kind="Remote"} [$__range])) by (remote_source)` (L1373) |
| Weather Service | Avg Processing Duration (`timeseries`, L1480) | `sum by (instance, job) (rate(wc_weatherinfo_processing_duration_sum[5m])) / sum by (instance, job) (rate(wc_weatherinfo_processing_duration_count[5m]) > 0)` (L1474) |
| Exchange Service (L1493) | Exchange Uptime (`stat`, L1557) | `time() - wc_exchangerateinfo_uptime_gauge/1000` (L1551) |
| Exchange Service | Request Errors (`bargauge`, L1631) | `sum(increase(wc_exchangerateinfo_processed_counter_total{status="Error"}[$__range])) by (remote_source)` (L1625) |
| Exchange Service | Exchange Rate Providers (`piechart`, L1700) | `sum(delta(wc_exchangerateinfo_processed_counter_total{source_kind="Remote", remote_source!=""}[$__range])) by (remote_source)` (L1694) |
| Exchange Service | Remote Request/Day (`bargauge`, L1775) | `sum(wc_exchangerateinfo_processed_counter_total{source_kind="Remote", remote_source!=""} - wc_exchangerateinfo_processed_counter_total{source_kind="Remote", remote_source!=""} offset 24h ) by (remote_source)` (L1769) |
| Exchange Service | Cache Hit Rate (`piechart`, L1845) | `sum(delta(wc_exchangerateinfo_processed_counter_total[$__range])) by (source_kind)` (L1839) |
| Exchange Service | Cached Items (`stat`, L1909) | `wc_exchangerateinfo_memoryitems_gauge` (L1903) |
| Exchange Service | Avg Processing Duration (`timeseries`, L2010) | `sum(rate(wc_exchangerateinfo_processing_duration_sum[1m]))/sum(rate(wc_exchangerateinfo_processing_duration_count[1m]) > 0)` (L2004) |
| Database Sync & YA Bot (L2023, out of scope) | YA Bot Uptime (L2087), YA Requests/Day (L2150), YA Legacy API watch requests (L2213), YA API watch requests (L2276) | Sailing app (`wc_yasbot_*`, `RouteList`, `/route-store/users/...`) at L2081, L2144, L2207, L2270. |

Note for `wf-proxy`: merging API, Location, Weather, and Exchange into one Go process drops three redundant per-service uptime gauges and replaces them with one process uptime + HTTP/provider metrics.

#### Data Anlytics Postgres SQL panels (9 panels, row at L2289)

1. **Uniq devices/month** (`timeseries`, L2408; query L2385): `SELECT * FROM uniq_month;` (materialized view in `dump.sql:231-255`, daily `New`, `Old`, `Total` distinct **Device ID** counts for the last 1 month, where `New` requires each device's all-time `FirstRequestTime`).
2. **Uniq devices/today** (`piechart`, L2495; query L2474): live CTE joining `"DeviceInfo"` and `"CityInfo"` for `now()::date`, splitting distinct devices into `New` (`FirstRequestTime::date = RequestTime::date`) and `Old` (`!=`).
3. **Uniq devices avg/h** (`timeseries`, L2613; query L2592): `SELECT date_trunc('hour', "RequestTime") as time, count(distinct("DeviceInfoId")) FROM "CityInfo" WHERE $__timeFilter("RequestTime") AND date_trunc('hour', "RequestTime") != date_trunc('hour', now()) GROUP BY time`.
4. **Devices [range]** (`piechart`, L2700; query L2679): `SELECT NOW() as time, COALESCE(D."DeviceName", 'nil') as "DeviceName", count(distinct(D."DeviceId")) as "Count" FROM "DeviceInfo" D JOIN "CityInfo" C ON D."id" = C."DeviceInfoId" AND $__timeFilter(C."RequestTime") GROUP BY D."DeviceName" ORDER BY "Count" desc`.
5. **Devices Total** (`piechart`, L2796; query L2775): `SELECT NOW() as time, "DeviceName", "count" FROM total_devices ORDER BY "count" desc;` (all-time materialized view, `dump.sql:202-209`).
6. **Versions [range]** (`table`, L2928; query L2907): `select COALESCE("FaceVersion", 'nil') as "Version", count(distinct("DeviceInfoId")) as "Count" from "CityInfo" WHERE $__timeFilter("RequestTime") group by "FaceVersion" order by "Count" desc`. (Note: `FrameworkVersion` and `CIQVersion` are stored in `"CityInfo"` and available for ad-hoc queries, though only `FaceVersion` is plotted here.)
7. **Versions Total** (`table`, L3045; query L3024): `SELECT "Version", "Count" FROM total_versions ORDER BY "Count" desc;` (all-time materialized view, `dump.sql:217-223`).
8. **Geo visual** (`geomap`, L3193; query L3172): `SELECT count(distinct("DeviceInfoId")) AS metric, max("Lat") AS lat, max("Lon") lon, "CityName" FROM "CityInfo" WHERE $__timeFilter("RequestTime") AND "CityName" is not NULL GROUP BY "CityName"`.
9. **Cities** (`table`, L3280; query L3259): `SELECT "CityName", count(distinct("DeviceInfoId")) AS "Count" FROM "CityInfo" WHERE $__timeFilter("RequestTime") AND "Lat" IS NOT NULL GROUP BY "CityName" ORDER BY "Count"`. (Legacy SQL sorts ascending and relies on table UI sorting; `CityName` is **Location Display Name**.)

Two structural requirements jump out from these 9 queries:
1. **Every single panel runs `COUNT(DISTINCT device_id)`.** Plain event counters do not reproduce any of the 9 panels.
2. **Four of the 9 panels depend on all-time history.** `Devices Total` and `Versions Total` scan all-time records, while `Uniq devices/month` and `Uniq devices/today` need each device's lifetime `FirstRequestTime` to split `New` vs `Old`.

---

## Grafana Cloud Free quotas, limits, and volume math

Primary sources: [Grafana Pricing](https://grafana.com/pricing/), [Grafana Cloud Free Tier](https://grafana.com/products/cloud/free-tier/), [Usage limits](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/usage-limits/), [Metrics pricing](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/metrics/), [Loki limits](https://grafana.com/docs/grafana-cloud/send-data/logs/loki-limits/), [OTLP format considerations](https://grafana.com/docs/grafana-cloud/send-data/otlp/otlp-format-considerations/), [Plans and stack tiers](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/stack-plans/), [Users pricing](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/users/), and [Find and use Grafana plugins](https://grafana.com/docs/grafana-cloud/learn-and-build/get-started/learn/find-and-use-plugins/).

| Capability | Grafana Cloud Free quota / limit | Paid cliff (Pro) |
|---|---|---|
| Price | $0 forever, no credit card | $19/month platform fee + usage (exceeds our ~$15/month total budget on its own) |
| Metrics (Mimir / Prometheus) | **10,000 active series/month**, **1 DPM** included per series (10,000 DPM total at 60s interval), **14-day retention** | 10k included then $6.50/1k series, 13-month retention |
| Logs (Loki) | **50 GB ingested/month**, **14-day retention** (hard lookback cap on Free), `max_query_series` = **500**, `max_entries_limit_per_query` = **5,000**, `max_global_streams_per_user` = 5,000, `max_label_names_per_series` = 15, `max_line_size` = 256 KB, query timeout 5 min | 50 GB included then pay-as-you-go, 30-day retention |
| Traces (Tempo) | **50 GB ingested/month**, **14-day retention**, `max_bytes_per_trace` = 3 MB, 500 KB/s rate limit | 50 GB included, 30-day retention |
| Profiles (Pyroscope) | **50 GB ingested/month**, **14-day retention** | 50 GB included, 30-day retention |
| OTLP endpoint (`/otlp/v1/*`) | Native OTLP/HTTP binary protobuf (gzip supported) for metrics, logs, traces. Max 64 MB/request; OTLP logs allow 15 promoted labels + 128 structured metadata attributes (64 KB max). Direct SDK push works without Alloy (Grafana recommends Alloy for production buffering/retries) | Same |
| Users, dashboards, stacks | **3 active users/month** (service accounts excluded), **1,000 dashboards** and **1,000 folders** hard limit, **1 stack** | 3 active users included then $8/active user, up to 3 stacks |
| Plugins | **Catalog-only.** Custom, private, or unsigned plugins cannot be installed | Same |

### Exact math at 20 to 30 req/min (1.0M to 1.3M req/month)

- **Metrics (Service Telemetry)**: Across 2 Go replicas, well-bounded operational metrics (HTTP request counters by status/route, request duration histograms with ~10 buckets, upstream counters/histograms by provider + source_kind + status, rate-limit rejection counters by reason, cache gauges, S3 sink flush counters/buffer gauges, and Go runtime metrics) total **~200 to 400 active series**.
  - At a 60s push/scrape interval (1 DPM): 200 to 400 series = **2% to 4%** of the 10,000 active series quota.
  - At a 15s interval (4 DPM): Grafana bills on `max(active_series, total_DPM / included_DPM)` ([Metrics pricing](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/metrics/)), so 400 series at 4 DPM counts as 1,600 billable series (**16%** of quota). Still trivial.
  - Watch-out: OpenTelemetry exponential histograms map to Prometheus native histograms, which have separate billing rules ([OTLP format considerations](https://grafana.com/docs/grafana-cloud/send-data/otlp/otlp-format-considerations/)). Explicit bucket histograms with ~10 buckets stay simple and predictable.
- **Logs (Service Telemetry + optional Watch Usage Events)**:
  - Operational error/warn/startup logs at 20 to 30 req/min: <0.05 GB/month.
  - Structured **Watch Usage Event** JSON at 200 to 400 bytes/event (or ~520 bytes with verbose snake_case keys):
    - 1.0M events x 200 B = **0.20 GB/month**
    - 1.3M events x 400 B = **0.52 GB/month**
    - 1.3M events x 520 B = **0.68 GB/month**
  - Even logging every single request uses **0.4% to 1.4%** of the 50 GB/month Loki quota.
- **Traces (Tempo)**: At 1.3M requests/month with 1 root span + 3 parallel upstream HTTP spans (~1.5 to 3 KB/trace), 100% trace sampling is **2.0 to 3.9 GB/month** (**4% to 8%** of quota). Sampling at 10% drops this below 0.4 GB/month.

**Verdict on Grafana Cloud Free:** Ingestion volume is nowhere near the limits for **Service Telemetry**. The real constraints are the **14-day retention wall**, **Loki's `max_query_series = 500`**, and the **catalog-only plugin rule**.

---

## Building the 9 watch analytics panels without Postgres

### Option A: Loki LogQL in Grafana Cloud Free

Does not work for the 9 panels, for two independent hard limits:
1. **14-day retention cap** ([Usage limits](https://grafana.com/docs/grafana-cloud/platform/pricing-and-usage/usage-limits/)). Free stacks cannot query logs older than 14 days. That breaks `Uniq devices/month` (needs 30 days + lifetime first-seen), `Uniq devices/today` New/Old split (needs lifetime first-seen), `Devices Total` (all-time), and `Versions Total` (all-time).
2. **`max_query_series = 500`** ([Loki limits](https://grafana.com/docs/grafana-cloud/send-data/logs/loki-limits/), [Loki config limits](https://grafana.com/docs/loki/latest/configure/loki-limits/)). LogQL has no native `COUNT(DISTINCT)` operator. Counting distinct **Device ID** values requires grouping by `device_id` first (`count(count by (device_id) (count_over_time({...} | json [1h])))`), which emits one series per unique **Device ID**. The moment active devices in the query window exceed 500, Loki rejects the query. The same cap hits `Geo visual` and `Cities` once distinct **Location Display Names** exceed 500. (Indexing `device_id` as a stream label is also forbidden by cardinality limits and `max_global_streams_per_user = 5,000`.)

What Loki LogQL can do: low-cardinality **request counts** (not unique devices) by `device_name` or `face_version` over <=14 days.

### Option B: Prometheus / OTel metrics

Cannot replace Postgres for watch analytics. Putting **Device ID**, coordinates (`lat`/`lon`), or **Location Display Name** into metric labels violates Prometheus cardinality limits and blows past Grafana Cloud Free's 10,000 active series cap (and bloats RAM on self-hosted TSDBs).

What metrics can do: approximate **request volume** (not distinct watches) by low-cardinality labels like `device_name` (~50 models), `face_version` (~10 versions), or `country_code` (~100 countries), totaling ~150 to 300 series.

### Option C: S3 Parquet / gzipped NDJSON + query engine

All **Watch Usage Events** land in Hive-partitioned S3 files (`events/dt=YYYY-MM-DD/...`), keeping full multi-year history for pennies/month. How you query them splits into four concrete sub-options:

| Sub-option | Works in Grafana Cloud Free? | Covers all 9 panels? | Monthly cost at 1.3M events/mo | Trade-offs and gotchas |
|---|---|---|---|---|
| **Local DuckDB CLI** over S3 (`httpfs`) | No (ad-hoc local CLI / notebook / HTML script) | **Yes (9/9)**, full Postgres-derived SQL including `MIN(request_time)` CTEs for `New`/`Old` | **$0** query compute | Zero server maintenance, zero extra cloud services. Not a live Grafana panel; you run a saved SQL script when you want product analytics. Supports Hive partitioning (`read_parquet('s3://.../dt=*/*.parquet', hive_partitioning=true)`) ([DuckDB Hive partitioning](https://duckdb.org/docs/2.0/data/partitioning/hive_partitioning), [DuckDB S3 API](https://duckdb.org/docs/2.0/core_extensions/httpfs/s3api)). |
| **Amazon Athena** + `grafana-athena-datasource` | **Yes** (official catalog plugin, [Athena plugin](https://grafana.com/grafana/plugins/grafana-athena-datasource/)) | **Yes (9/9)**, standard SQL (Trino engine v3; DuckDB engine also in preview) | **~$0.05 to $0.25/mo** | Priced at **$5.00/TB scanned** in `eu-central-1` with a **10 MB minimum/query** ($0.00005/query) ([AWS Athena Pricing](https://aws.amazon.com/athena/pricing/) + AWS Pricing API). Daily compacted Parquet (~1 to 2 MB/day, ~400 to 700 MB/year) scans <100 MB even for all-time queries. Requires AWS Glue table DDL, an S3 query-results prefix with lifecycle expiry, and 2 to 5s query latency per panel. Only queries AWS S3 (not R2 or Hetzner). |
| **MotherDuck** + `grafana-duckdb-datasource` | **No.** Plugin is unsigned and not in Grafana plugin catalog ([motherduckdb/grafana-duckdb-datasource](https://github.com/motherduckdb/grafana-duckdb-datasource)) | **Yes (9/9)** in self-hosted Grafana | **$0** on Lite plan (10 GB storage, 10 compute-hours/mo, [MotherDuck Pricing](https://motherduck.com/product/pricing/)) | Requires self-hosted Grafana on an **Ubuntu/glibc** image (Alpine/musl unsupported because `duckdb-go` requires glibc 2.35+) plus `allow_loading_unsigned_plugins`. |
| **`Parquet-S3-Datasource`** (`tobiasworkstech-parquets3-datasource`) | **Yes** (catalog plugin, [Parquet-S3-Datasource](https://grafana.com/grafana/plugins/tobiasworkstech-parquets3-datasource/)) | **No** | $0 | Its README explicitly notes it uses a custom in-memory SQL subset **without CTEs, JOINs, window functions, or `COUNT(DISTINCT)`**. Cannot run the 9 watch analytics queries. |
| **ClickHouse Cloud** | Yes (`grafana-clickhouse-datasource`) | Yes (9/9) | **No free tier** ($300 trial credits for 30 days only, [ClickHouse Pricing](https://clickhouse.com/pricing)) | Eliminated by budget. Self-hosted ClickHouse is also too heavy in RAM for a 4 GB Hetzner VM sharing other services. |

### Option D: Tiny self-hosted analytics store on the Hetzner VM

1. **VictoriaLogs** (single Go binary, Apache 2.0, [VictoriaLogs docs](https://docs.victoriametrics.com/victorialogs/)):
   - Columnar storage in daily partitions with **no high-cardinality penalty** on `device_id` or **Location Display Name**.
   - Native LogsQL `stats by (...) count_uniq(device_id)` ([VictoriaLogs LogsQL](https://docs.victoriametrics.com/victorialogs/logsql/), [VictoriaLogs FAQ](https://docs.victoriametrics.com/victorialogs/faq/)).
   - Official `victoriametrics-logs-datasource` plugin is in the Grafana catalog ([VictoriaLogs Grafana plugin](https://grafana.com/grafana/plugins/victoriametrics-logs-datasource/)), usable from both self-hosted Grafana and Grafana Cloud (if exposed over authenticated HTTPS or Grafana Private Data Source Connect).
   - Configurable retention (`-retentionPeriod` supports multi-year retention).
   - **Panel coverage: 7/9 cleanly, 2/9 awkward.** `Uniq devices avg/h`, `Devices [range]`, `Devices Total`, `Versions [range]`, `Versions Total`, `Geo visual` (via `stats by (location_display_name) count_uniq(device_id) as metric, max(lat) as lat, max(lon) as lon`), and `Cities` all map directly to LogsQL. The `New` vs `Old` lifetime first-seen split in `Uniq devices/month` and `Uniq devices/today` is awkward in LogsQL because it requires computing all-time `min(_time)` per `device_id` and joining back against daily events (or pre-tagging `is_new_device` at ingest, which requires stateful tracking).
2. **Local SQLite or DuckDB file on the Hetzner VM** (materialized from S3 or refreshed by a cron):
   - Runs **all 9/9** exact SQL queries with sub-second latency and near-zero idle RAM.
   - Disk size at 1.3M rows/month: ~50 to 100 MB/month in DuckDB (~0.6 to 1.2 GB/year), or ~150 to 250 MB/month in SQLite (~2 to 3 GB/year with indexes). Pre-aggregated daily rollup tables (matching `uniq_month`, `total_devices`, `total_versions`) fit in a few MB.
   - Connects directly to **self-hosted Grafana** via `frser-sqlite-datasource` ([SQLite plugin](https://grafana.com/grafana/plugins/frser-sqlite-datasource/), catalog-signed) or `motherduckdb/grafana-duckdb-datasource` (unsigned, Ubuntu Grafana image required). Cannot be read directly by Grafana Cloud without exposing an HTTP proxy.

---

## S3 storage, request costs, and Go stateless flush patterns

### Event size measurement (1.3M Watch Usage Events/month)

Modeling a complete **Watch Usage Event** matching `WatchRequest.cs`, `LocationInfo.cs` (including split **Locality**, **Country Name**, **Country Code**, and **Location Display Name**), `WeatherInfo.cs`, and `ExchangeRateInfo.cs` (20 fields):
- **Raw JSON**: ~520 bytes/event with verbose snake_case keys (measured empirically across 100 to 10,000 synthetic events), or ~260 to 380 bytes/event with short keys and `omitempty` on unused currency fields.
- **Gzipped NDJSON (level 6)**:
  - 100-event batch: ~61.8 bytes/event (8.4x compression).
  - 300-event batch: ~56.0 bytes/event (9.3x compression).
  - 1,000-event batch: ~53.9 bytes/event (9.7x compression).
  - Monthly compressed volume at 1.3M events: **~70 to 80 MB/month** (**~0.85 to 1.0 GB/year**; ~45 to 60 MB/month with concise keys).
- **Apache Parquet (zstd)**:
  - **Compacted daily** (~29k to 43k rows/file): dictionary-encodes repeated device models, versions, **Locations**, and currencies to ~25 to 45 bytes/event = **~33 to 59 MB/month** (**~0.4 to 0.7 GB/year**).
  - **Uncompacted small batches** (50 to 150 rows every 5 min): each Parquet file carries ~3 to 6 KB of schema/footer metadata, inflating effective size to ~85 to 160 MB/month and creating ~17,000+ tiny files/month that slow down S3 LIST/GET scans in DuckDB and Athena.

### Flush cadence and PUT counts across 2 stateless replicas

At 20 to 30 req/min total (10 to 15 req/min per replica):

| Flush trigger (per replica) | Events per file | Files & PUTs / day | Files & PUTs / 30-day month | AWS S3 `eu-central-1` PUT cost/mo | Small-file impact on S3 queries |
|---|---|---|---|---|---|
| Every 1 min (or 100 events) | 10 to 15 | 2,880 | 86,400 | $0.47 | Severe (~1.05M files/year without compaction) |
| Every 5 min (or 500 events) | 50 to 75 | 576 | 17,280 | $0.09 | Moderate (~207k files/year without compaction) |
| Every 15 min (or 1,000 events) | 150 to 225 | 192 | 5,760 | $0.03 | Manageable for recent days; still benefits from daily compaction |
| Daily compaction job (1 file/day) | 28,800 to 43,200 | 1 Parquet file | 30 Parquet files | <$0.01 | Optimal: 365 files/year, fast DuckDB and Athena scans |

### Go stateless flush pattern

1. **In-memory ring/slice buffer per replica**: Request handlers append a **Watch Usage Event** to a bounded non-blocking channel (drop and increment a **Service Telemetry** counter if full, never block watch responses). A single background goroutine collects events into a slice and flushes when `len(buf) >= maxEvents` OR a ticker fires (e.g., 5 min or 15 min). Memory footprint is tiny (~50 to 150 KB per replica).
2. **Unique Hive-partitioned object keys**: Write to `events/year=YYYY/month=MM/day=DD/<unix_ms>-<replica_id>-<seq>.ndjson.gz` (or `events/dt=YYYY-MM-DD/...`). Because each replica generates a unique key prefix (`replica_id` / ULID / UUID), multiple replicas flush concurrently with zero coordination, zero locking, and zero overwrite races.
3. **Graceful shutdown flush (`SIGTERM`)**: On shutdown signal, stop accepting new HTTP traffic (`http.Server.Shutdown`), close the event channel so the sink goroutine drains remaining buffered events, and upload one final object using a bounded timeout context (e.g., 5 to 10s). During normal rolling deploys, **zero events are lost**. Only an ungraceful `SIGKILL` or kernel OOM loses up to one flush interval (5 to 15 min of **Watch Usage Events**, acceptable for non-financial product analytics).
4. **Format choice in Go**:
   - **Gzipped NDJSON (`encoding/json` + `compress/gzip` + `aws-sdk-go-v2/service/s3`)**: zero third-party Parquet dependencies, minimal RAM, no Parquet footer bloat on 50 to 200 row flushes. DuckDB reads `.ndjson.gz` directly (`read_json_auto('s3://.../dt=*/*.ndjson.gz', hive_partitioning=true)`).
   - **Optional daily compaction to Parquet**: a 10-line scheduled DuckDB job (or Go batch using `github.com/parquet-go/parquet-go`, [parquet-go README](https://github.com/parquet-go/parquet-go)) rewrites each closed UTC day `dt=YYYY-MM-DD/*.ndjson.gz` into one `dt=YYYY-MM-DD/events.parquet` and deletes the raw chunks. That keeps the Go proxy dead simple while giving Athena and DuckDB fast, columnar, 1-file-per-day storage.

### S3 provider pricing comparison

Assumptions for the monthly cost row: **1.3M Watch Usage Events/month**, **1 GB accumulated storage** (~1 year of data), **17,280 PUTs/month** (5-min flush across 2 replicas), **5,000 GETs/month** (analytics scans), **2 GB/month egress**.

| Provider | Storage rate | Request rates | Egress rate | Monthly cost (our workload) | Notes |
|---|---|---|---|---|---|
| **AWS S3 Standard (`eu-central-1`, Frankfurt)** ([AWS S3 Pricing](https://aws.amazon.com/s3/pricing/) + AWS Pricing API, pub. 2026-12-14) | **$0.0245/GB-mo** (first 50 TB). (`us-east-1`: $0.023/GB-mo) | PUT/COPY/POST/LIST: **$0.0054/1,000** (`us-east-1`: $0.005). GET/SELECT: **$0.00043/1,000** (`us-east-1`: $0.0004) | First **100 GB/mo free** globally across AWS services; $0.09/GB after (AWS DataTransfer API, pub. 2026-12-16) | **~$0.12/mo** ($0.025 storage + $0.093 PUTs + $0.002 GETs + $0 egress). Drops to **$0.06/mo** at 15-min flush | **Already used** by `watch-cluster` (`s3://ib.pg-backup`). Works natively with Amazon Athena if live Grafana Cloud SQL panels are chosen. |
| **Cloudflare R2** ([Cloudflare R2 Pricing](https://developers.cloudflare.com/r2/pricing/)) | Free tier: **10 GB-mo**. Paid: **$0.0185/GB-mo** for new PAYG signups from Jan 1, 2027 (up from $0.015/GB-mo) | Free tier: **1M Class A** (PUT/LIST) and **10M Class B** (GET) / month. Paid: $4.50/1M Class A, $0.36/1M Class B | **$0** always | **$0.00/mo** (fits in free tier for ~10 years) | Adds a separate provider account and credentials. Cannot be queried by Amazon Athena. |
| **Hetzner Object Storage** ([Hetzner Object Storage](https://www.hetzner.com/storage/object-storage/), [Hetzner Object Storage Docs](https://docs.hetzner.com/storage/object-storage/overview/), Hetzner Price API) | Base fee **EUR 6.49/mo excl. VAT** (€0.0104/h cap) includes **1 TB storage** (720 to 744 TB-h). Overage: €0.0087/TB-h | **$0** for all PUT, GET, LIST, DELETE operations | **1 TB included**; internal `eu-central` traffic free; overage €1.00/TB | **EUR 6.49/mo (~$7.00/mo)** minimum even with an empty bucket | Poor fit for <1 GB/year inside a $15/mo total budget: burns almost half the budget for 1,000x excess capacity. |

**Clear takeaway on S3:** Reuse existing **AWS S3** (~$0.06 to $0.12/month) unless you specifically want $0 storage on **Cloudflare R2** and do not need Athena. Skip **Hetzner Object Storage** due to its EUR 6.49/month floor.

---

## Self-hosted observability on Hetzner vs Grafana Cloud Free

### Hetzner Cloud VM baseline (excl. VAT, EU locations)

Primary sources: [Hetzner Cost-Optimized Cloud](https://www.hetzner.com/cloud/cost-optimized/) and [Hetzner Cloud Servers Overview](https://docs.hetzner.com/cloud/servers/overview/). Note that older `CX22` is deprecated (`docs.hetzner.com/cloud/servers/deprecated-plans/`), and public IPv4 costs an extra **EUR 0.50/month** per server.

| Plan | vCPU | RAM | NVMe Disk | Traffic | Price (excl. VAT) | With 1 Primary IPv4 |
|---|---|---|---|---|---|---|
| `CX23` (x86) | 2 shared | 4 GB | 40 GB | 20 TB | EUR 5.99/mo | **EUR 6.49/mo** (~$7.00/mo) |
| `CAX11` (ARM) | 2 shared | 4 GB | 40 GB | 20 TB | EUR 6.49/mo | **EUR 6.99/mo** (~$7.55/mo) |
| `CX33` (x86) | 4 shared | 8 GB | 80 GB | 20 TB | EUR 8.99/mo | **EUR 9.49/mo** (~$10.25/mo) |

Note on EU VAT: if billed with 19% German VAT, `CX23` + IPv4 is EUR 7.72/mo (~$8.35/mo). Two `CX23` VMs (multi-VM HA) cost EUR 12.98/mo excl. VAT (~$14/mo), leaving virtually no budget headroom for paid SaaS or Hetzner Object Storage. One `CX23` running 2 `wf-proxy` containers behind a reverse proxy (Caddy/Traefik) leaves ~$7 to $8/mo of budget headroom.

### Footprint comparison for self-hosted observability

| Stack | Components | Steady-state RAM (spike) | Disk / year (at our volume) | Retention & analytics capability | Maintenance & failure risks |
|---|---|---|---|---|---|
| **Grafana Cloud Free** | Hosted Mimir + Loki + Tempo + Grafana | **0 MB** on VM (add ~40 to 80 MB only if running Grafana Alloy; 0 MB with direct OTLP push from Go) | **0 GB** on VM | **14 days** metrics/logs/traces. 0/9 live watch analytics panels in Loki (needs Athena plugin on S3 for 9/9 live, or local DuckDB ad-hoc) | Zero observability ops, zero upgrades, **alerts survive Hetzner VM outage**. Hard cap of 3 active users and catalog-only plugins. |
| **VictoriaMetrics + VictoriaLogs + Grafana OSS** | `victoria-metrics` single-node + `victoria-logs` single-node + Grafana OSS (all accept OTLP natively: `/opentelemetry/v1/metrics` and `/insert/opentelemetry/v1/logs`, [VM OTLP](https://docs.victoriametrics.com/victoriametrics/integrations/opentelemetry/), [VL OTLP](https://docs.victoriametrics.com/victorialogs/data-ingestion/opentelemetry/)) | **~450 to 900 MB** steady (budget **1.0 to 1.5 GB** with query spikes): VM ~50 to 150 MB, VL ~100 to 250 MB (capped via `-memory.allowedBytes`), Grafana OSS ~200 to 512 MB ([Grafana installation requirements](https://grafana.com/docs/grafana/latest/setup-grafana/installation/): 512 MB min recommended) | **~2.5 to 5 GB/year**: VM ~0.4 to 1.1 B/sample (<100 MB/yr at 400 series, [VM case studies](https://docs.victoriametrics.com/victoriametrics/casestudies/)); VL ~150 to 300 MB/mo compressed (~2 to 4 GB/yr); Grafana ~1 GB | **Multi-year** metrics and logs (limited only by the 40 GB NVMe). **7/9** watch analytics panels live via VictoriaLogs `count_uniq`, or **9/9** live by adding local SQLite/DuckDB datasource plugin in self-hosted Grafana | Fits cleanly on 1x `CX23` (4 GB RAM) alongside 2x Go `wf-proxy` (~60 to 120 MB total) + reverse proxy (~40 MB). You own container upgrades, TLS/auth for Grafana UI, disk-space alerts, dashboard backups, and **fate-sharing** (if the VM dies, monitoring dies unless an external uptime check pings `/healthz`). |
| **Prometheus + Loki (monolithic) + Grafana OSS** | `prometheus` + `loki -target=all` + Grafana OSS | **~750 MB to 1.5 GB** steady (spikes >2 GB on Loki JSON scans): Prometheus ~150 to 350 MB, Loki monolithic ~300 to 600 MB ([Loki deployment modes](https://grafana.com/docs/loki/latest/get-started/deployment-modes/), [Loki sizing](https://grafana.com/docs/loki/latest/setup/size/)), Grafana ~200 to 512 MB | **~3 to 6 GB/year**: Prometheus 1 to 2 B/sample ([Prometheus storage](https://prometheus.io/docs/prometheus/latest/storage/), default 15d retention, configurable), Loki chunks + index | Configurable retention, but **Loki LogQL still lacks `COUNT(DISTINCT)`** and struggles on unindexed JSON scans | Strictly heavier RAM and weaker analytics query support than VictoriaMetrics + VictoriaLogs for this workload. |

---

## Decision matrix for grilling ticket #7

Three architectures fit cleanly inside the ~$15/month budget (assuming 1x Hetzner `CX23` + IPv4 at EUR 6.49/mo + AWS S3 at ~$0.12/mo = **~$7.15/mo** excl. VAT, or **~$14.15/mo** if using 2x `CX23`):

1. **Leanest zero-ops: Grafana Cloud Free (Service Telemetry, 14d) + AWS S3 (Watch Usage Events) + ad-hoc local DuckDB**
   - Total cost: **~$7.15/mo** (1 VM) or **~$14.15/mo** (2 VMs).
   - Pros: Zero observability maintenance on the VM, no fate-sharing for operational alerts, 100% of operational **Service Telemetry** panels work out of the box via OTLP, all 9 product analytics queries work over all-time history via local DuckDB SQL script.
   - Cons: 14-day retention on operational metrics/logs; the 9 watch analytics panels are no longer live in Grafana.
2. **All-live cloud Grafana: Grafana Cloud Free (Service Telemetry, 14d) + AWS S3 (daily compacted Parquet) + Amazon Athena datasource in Grafana Cloud**
   - Total cost: **~$7.30 to $7.50/mo** (1 VM) or **~$14.30 to $14.50/mo** (2 VMs).
   - Pros: Zero self-hosted observability containers, no fate-sharing, and **all 9/9 watch analytics panels stay live in Grafana Cloud** over unlimited history.
   - Cons: Adds daily Parquet compaction + AWS Glue table DDL + S3 Athena result-staging cleanup; 2 to 5s panel query latency; still 14-day retention on operational metrics.
3. **Self-hosted full control: VictoriaMetrics + VictoriaLogs + Grafana OSS on Hetzner `CX23` + AWS S3 archive**
   - Total cost: **~$7.15/mo** (1 VM). Tight on 1x `CX23` only if other heavy apps share the box; 4 GB RAM has ~2 to 2.5 GB spare with just `wf-proxy` + VM + VL + Grafana.
   - Pros: Arbitrary multi-year retention for both **Service Telemetry** and **Watch Usage Events**; VictoriaLogs covers 7/9 analytics panels natively via `count_uniq` (or local SQLite/DuckDB plugin in self-hosted Grafana covers **9/9** including `New`/`Old` splits) with zero AWS Athena/Glue dependency.
   - Cons: You own upgrades, auth/TLS, backups, and disk monitoring for 3 extra containers; **fate-sharing** requires an external uptime check (e.g., UptimeRobot/Healthchecks free tier) to alert if the VM itself goes down.

### Key gotchas to resolve in #7

- **14-day operational retention vs multi-month trends**: Is 14 days enough for operational **Service Telemetry** (uptime, error spikes, cache hit rate, upstream latency), or do you want months of Prometheus history?
- **Live Grafana vs ad-hoc SQL for the 9 watch analytics panels**: How often do you actually open the 9 `Data Anlytics` panels, and do you still need the lifetime `New` vs `Old` split in `Uniq devices/month` and `Uniq devices/today`?
- **Small-file compaction on S3**: If choosing Athena or frequent DuckDB scans over S3, plan for daily compaction from `.ndjson.gz` chunks to 1 daily `.parquet` file so year-long scans hit 365 files instead of 207,000.
- **Cardinality hygiene on `wf-proxy` metrics**: Do not port the raw `pair` label from `CurrencyExchangeService.cs:79` into Prometheus metrics without allowlisting or dropping it.
