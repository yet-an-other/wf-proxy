# wf-proxy engineering specification

`wf-proxy` is a stateless Go HTTP service that replaces the watchface subsystem of `watch-cluster` behind `GET /watch-api/v2/YAFace` for two live Garmin Connect IQ watch faces (`ya-watchface` and `ya-twf`). It drops Kafka, Postgres, nginx sidecars, and self-hosted monitoring while preserving wire compatibility for shipped watch faces.

Read [GLOSSARY.md](../GLOSSARY.md) for domain vocabulary and [docs/adr/](./adr/) for architectural decision records ([0001](./adr/0001-watchface-http-contract-compatibility.md) through [0005](./adr/0005-single-node-k3s-hosting-and-deployment-topology.md)). Operational staging checks, DNS cutover, rollback, and old-cluster retirement live in [docs/runbook.md](./runbook.md).

Target operating envelope: 20 to 30 req/min (~29k to 43k req/day, ~1.0M to 1.3M req/month), 2 stateless replicas for zero-downtime deploys, ~$15/month total budget across EU VM hosting, AWS S3, and Grafana Cloud Free.

---

## 1. HTTP wire contract

See [ADR 0001](./adr/0001-watchface-http-contract-compatibility.md). Shipped Garmin watch faces cannot be force-updated.

### 1.1 Routes, methods, health endpoints, and headers

| Route | Exposure | Method | Behavior |
| --- | --- | --- | --- |
| `/watch-api/v2/YAFace` | Public (Traefik rate-limited) | `GET` | Main watchface endpoint. Match path case-insensitively with optional trailing slash and optional `v2.0` version alias (for example `/watch-api/v2.0/yaface/`). |
| `/watch-api/v2/YAFace` (aliases) | Public | Non-`GET` | Return `405 Method Not Allowed` with `Allow: GET` and empty body. |
| `/watch-api/health` | Public (exempt from Traefik rate limit) | `GET` | External uptime check for Grafana Cloud Synthetic Monitoring. Returns `200` `text/plain` `ok` when ready, `503` `text/plain` `unhealthy` while draining. Emits no **Watch Usage Event**. |
| `/health/live` | Pod-internal only (never routed on ingress) | `GET` | Kubelet liveness probe. Returns `200` `text/plain` `Healthy` (or `503` `Unhealthy`). Excluded from HTTP request/duration metrics and **Watch Usage Events**. |
| `/health/ready` | Pod-internal only (never routed on ingress) | `GET` | Kubelet readiness probe. Returns `200` `application/json; charset=utf-8` `{"status":"Healthy","serverVersion":"<version>"}` when ready, or `503` `{"status":"Unhealthy","serverVersion":"<version>"}` while draining. Excluded from HTTP request/duration metrics and **Watch Usage Events**. |
| Any other path (including `/watch-api/v1/...`, `/watch-api/v3/...`, `/metrics`, `/`) | Public / internal | Any | Plain `404 Not Found` (no `400 UnsupportedApiVersion`, no HTML error page). |

Response headers:
- Set `Content-Type: application/json; charset=utf-8` on every `200`, `400`, `429`, `500`, and `503` response on `/watch-api/v2/YAFace`.
- Do not emit `Access-Control-Allow-Origin`, `api-supported-versions`, or `api-deprecated-versions`.
- Never return HTTP `403`. `ya-twf` interprets `403` as `UNAUTHORIZED` and drops to hourly retries with no catch-ups.

### 1.2 Query parameters and validation

Match query parameter keys case-insensitively. When a key repeats, use the first value. All HTTP `400` responses use the `ErrorResponse` JSON object (never RFC 7807 `ValidationProblemDetails`).

| Param | Required | Rules |
| --- | --- | --- |
| `did` | Yes | **Device ID**. Non-empty, non-whitespace, never trimmed, case-sensitive for rate-limit keys. Accept literal `"unknown"` and `"null"`. Missing, empty, or whitespace-only returns `400` `ErrorResponse` (`"Query parameter 'did' is required"`) before any rate-limit check, and increments `wf_proxy.rate_limit.rejected{reason="missing_device_id"}`. |
| `an` | No | **App Name** (for example `"twf"` from `ya-twf`; absent on `ya-watchface`). Recorded in **Watch Usage Events** and logs. Never alters response JSON. |
| `dn`, `av`, `fw`, `ciqv` | No | Optional client metadata (`device_name`, `face_version`, `framework_version`, `ciq_version`) recorded in **Watch Usage Events**. Blank values normalize to `null` in the event. |
| `lat`, `lon` | No | Finite IEEE-754 floats in `[-90, 90]` and `[-180, 180]`. Unparseable, `NaN`, `Inf`, or out-of-range returns `400` `ErrorResponse`. If either is omitted or empty, skip both **Location** and weather (`statusCode: 0`). |
| `wp` | No | Case-insensitive weather provider. Omitted or empty skips weather (`weather.status.statusCode = 0`) even when `lat`/`lon` are present. `"OpenWeather"` calls OpenWeather (`weatherProvider: "OpenWeather"`). `"AppleDarkSky"` and `"DarkSky"` both call Apple WeatherKit (`weatherProvider: "AppleDarkSky"`). Any other non-empty value returns per-section `weather.status.statusCode = -1` so **Location** and exchange still succeed. |
| `bc`, `tc` | No | Currency codes. If either is omitted or empty, or `bc` equals `tc` case-insensitively, skip exchange (`exchange.status.statusCode = 0`). Otherwise trim whitespace, uppercase, and require `^[A-Z]{3}$`; malformed codes return per-section `exchange.status.statusCode = -1` (not HTTP `400`). |
| `apiToken`, `wapikey`, others | No | Silently ignored. |

### 1.3 JSON wire schemas

Never use `omitempty` on `WatchResponse`, section objects, `ErrorResponse`, or base `RequestStatus` fields. Only `RequestStatus.stale` and `RequestStatus.cacheAgeSeconds` use `omitempty` so healthy BLE payloads stay compact. Drop the four leaked `watch-cluster` fields (`location.requestId`, `weather.requestId`, `exchange.requestId`, `exchange.remoteSource`).

#### `WatchResponse` (`200 OK`)

| Field | JSON type | Skipped / default value | Notes |
| --- | --- | --- | --- |
| `requestId` | `string` | `<processID>-<hex_seq>` | Always populated. |
| `serverVersion` | `string` | Build `-ldflags` version | `"dev"` locally, `sha-<short>` on `main`, `v*` on release tags. |
| `ref-interval` | `int` | `15` (`REF_INTERVAL`) | Positive integer minutes. |
| `location` | `object` | Always present, never `null` | See `LocationSection`. |
| `weather` | `object` | Always present, never `null` | See `WeatherSection`. |
| `exchange` | `object` | Always present, never `null` | See `ExchangeSection`. |

#### `LocationSection`

| Field | JSON type | Skipped / error default | Notes |
| --- | --- | --- | --- |
| `cityName` | `string \| null` | `null` | **Location Display Name**. Explicit `null` when skipped, failed, or open ocean. |
| `localityName` | `string` | `""` | **Locality**. Key must always exist because `ya-twf` checks `hasKey("localityName")`. |
| `countryName` | `string` | `""` | **Country Name**. |
| `countryCode` | `string` | `""` | **Country Code** (uppercase ISO 3166-1 alpha-3 or `""`). |
| `status` | `RequestStatus` | `{statusCode: 0, errorDescription: null, errorCode: 0}` | Always present. |

#### `WeatherSection`

| Field | JSON type | Skipped / error default | Notes |
| --- | --- | --- | --- |
| `weatherProvider` | `string \| null` | `null` | `"AppleDarkSky"`, `"OpenWeather"`, or `null`. |
| `icon` | `string \| null` | `null` | Mapped icon string or `null`. |
| `precipProbability` | `number` | `0` | `0..1` fraction (`0` on OpenWeather). |
| `temperature` | `number` | `0` | Celsius. |
| `temperatureHigh` | `number \| null` | `null` | **Daily High Temperature** in Celsius (WeatherKit only; `null` on OpenWeather or when unavailable). |
| `temperatureLow` | `number \| null` | `null` | **Daily Low Temperature** in Celsius (WeatherKit only; `null` on OpenWeather or when unavailable). |
| `windSpeed` | `number` | `0` | m/s (standard JSON `float64`, no synthetic trailing zeros). |
| `humidity` | `number` | `0` | `0..1` fraction. |
| `pressure` | `number` | `0` | hPa / mbar. |
| `status` | `RequestStatus` | `{statusCode: 0, errorDescription: null, errorCode: 0}` | Always present. |

#### `ExchangeSection`

| Field | JSON type | Skipped / error default | Notes |
| --- | --- | --- | --- |
| `exchangeRate` | `number` | `0` | Never `null` (`ya-watchface` crashes on `null`). |
| `status` | `RequestStatus` | `{statusCode: 0, errorDescription: null, errorCode: 0}` | Always present. |

#### `RequestStatus`

| Field | JSON type | Default | Notes |
| --- | --- | --- | --- |
| `statusCode` | `int` | `0` | `-1` Error, `0` HasNotBeenRequested, `1` Ok (including stale-if-error). |
| `errorDescription` | `string \| null` | `null` | `null` on fresh Ok/skip; upstream reason on error; `"stale cache: <reason>"` on stale-if-error. |
| `errorCode` | `int` | `0` | `0` on fresh Ok/skip; upstream HTTP status code or `500` on timeout/transport failure/internal error (also set on stale-if-error). |
| `stale` | `bool` (`omitempty`) | omitted | Included as `true` only when serving stale cache after an upstream failure. |
| `cacheAgeSeconds` | `int` (`omitempty`) | omitted | Included as integer seconds since fetch only when `stale` is `true`. |

#### `ErrorResponse` (`400`, `429`, `500`, `503`)

| Field | JSON type | Notes |
| --- | --- | --- |
| `statusCode` | `int` | `400`, `429`, `500`, or `503`. |
| `statusMessage` | `string \| null` | `"Bad Request"`, `"Too Many Requests"`, `"Internal Server Error"`, or `"Service Unavailable"` (or `null` where omitted). |
| `description` | `string \| null` | Human-readable detail (`"Query parameter 'did' is required"`, `"Too many requests, retry after <N>"`, `"Server Error: temporarily unable to process request"`, etc.). |
| `traceId` | `string \| null` | Populated with `requestId` (`<processID>-<hex_seq>`). |
| `serverVersion` | `string` | Build `-ldflags` version. |

#### Example healthy `200 OK` response

```json
{
  "requestId": "a1b2c3d4-00000001",
  "serverVersion": "sha-1a2b3c4",
  "ref-interval": 15,
  "location": {
    "cityName": "Vienna, Austria",
    "localityName": "Vienna",
    "countryName": "Austria",
    "countryCode": "AUT",
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 }
  },
  "weather": {
    "weatherProvider": "AppleDarkSky",
    "icon": "cloudy",
    "precipProbability": 0.3,
    "temperature": 3.4,
    "temperatureHigh": 5.2,
    "temperatureLow": -1.7,
    "windSpeed": 5,
    "humidity": 0.81,
    "pressure": 1021.5,
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 }
  },
  "exchange": {
    "exchangeRate": 1.0842,
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 }
  }
}
```

#### Example stale-if-error `RequestStatus`

```json
{
  "statusCode": 1,
  "errorDescription": "stale cache: upstream 503",
  "errorCode": 503,
  "stale": true,
  "cacheAgeSeconds": 1842
}
```

### 1.4 Timeouts and partial-failure semantics

- Per-upstream call timeout: `5s`.
- Overall request deadline: `6s`.
- Return HTTP `200` `WatchResponse` when at least one requested section succeeds (fresh or stale-if-error), or when zero upstream sections were requested.
- Return HTTP `503` `ErrorResponse` (`statusMessage: "Service Unavailable"`, `description: "Server Error: temporarily unable to process request"`) when every requested upstream section fails with no usable stale cache.
- Return HTTP `500` `ErrorResponse` on recovered panics or unhandled internal errors. A panic in a resolver or shared fetch fails each waiting request without terminating the process. Join the workers before completing the response and its Watch Usage Event.

### 1.5 Intentional parity deltas vs `watch-cluster`

1. Dropped leaked JSON keys: `location.requestId`, `weather.requestId`, `exchange.requestId`, `exchange.remoteSource`.
2. Dropped headers: `Access-Control-Allow-Origin`, `api-supported-versions`, `api-deprecated-versions`.
3. Omitted `wp` skips weather (`statusCode: 0`); unknown non-empty `wp` returns `weather.status.statusCode = -1`.
4. All `400` responses return `ErrorResponse` JSON (no `ValidationProblemDetails`); out-of-range `lat`/`lon` return `400`; malformed `bc`/`tc` return `exchange.status.statusCode = -1`.
5. `cityName` omits trailing `", "` when **Country Name** is empty.
6. WeatherKit `windSpeed` uses `kmh / 3.6` as standard JSON `float64` (no fake decimal trailing zeros).
7. WeatherKit `Haze` at night emits `"haze-night"` and future unmapped `conditionCode` values emit lowercase kebab-case instead of `null`.
8. All-requested-upstreams-failed returns `503` instead of `200`; timeouts are `5s` per upstream / `6s` overall instead of `15s` / `100s`.
9. Unmatched paths and `/v1`/`/v3` return plain `404` instead of `400 UnsupportedApiVersion` or HTML.
10. Daily quota is evaluated before recording the 5s burst entry, burst key uses **Device ID** alone (ignoring path casing/slash), and `Retry-After` reports integer ceiling seconds remaining (minimum `1`).

---

## 2. Upstream providers, caching, fallbacks, and rate limiting

See [ADR 0002](./adr/0002-upstream-caching-fallbacks-and-rate-limiting.md). No Redis or Valkey. Every upstream uses bounded per-replica in-memory LRU caching (`github.com/hashicorp/golang-lru/v2/simplelru`) wrapped with `golang.org/x/sync/singleflight` `DoChan`.

### 2.1 Detached `singleflight` and cache summary

Run cache misses inside `singleflight.DoChan` using a `5s`-bounded context derived from a process-level `drainCtx` (`context.WithoutCancel`). Callers `select` on `<-ch` and `<-reqCtx.Done()`, so a dropped BLE phone connection stops waiting immediately without aborting coalesced peers.

| Subsystem | Cache key | Fresh TTL | Stale-if-error grace | Cap |
| --- | --- | --- | --- | --- |
| **Location** (Geoapify) | Rounded coords `0.001°` (~111 m), no **Device ID** | 7 days | 30 days total age | 50,000 entries |
| **Weather** (WeatherKit, OpenWeather) | `(provider, roundedLat, roundedLon, ianaTimezone)` at `0.05°` (~5.5 km) | 15 min (capped by WeatherKit `metadata.expireTime` when shorter) | 60 min total age | 20,000 entries |
| **FX primary** (TwelveData) | Direct `<BC>/<TC>` (uppercase); reuse `B/A` as `1 / rate(A/B)` | 60 min (negative cache 1 hour) | 24 hours total age (last resort if Frankfurter also fails) | 1,000 shared entries (positive + negative counted separately for `wf_proxy.cache.entries`) |
| **FX fallback** (Frankfurter v2) | Single bulk USD table | 60 min | 24 hours total age (5 min retry cooldown) | 1 bulk table |

### 2.2 Location (Geoapify)

- Endpoint: `GET https://api.geoapify.com/v1/geocode/reverse?lon={lon}&lat={lat}&apiKey={GEOAPIFY_API_KEY}` using rounded `0.001°` coordinates formatted with `strconv.FormatFloat(..., 'f', 3, 64)`.
- Cache valid `statusCode: 1` responses including empty `features` (open ocean); never cache errors.
- **Locality** (`localityName`): first non-empty string property in `features[0].properties` among `city`, `town`, `village`, `hamlet`, `municipality`, `suburb`, `county`, `state`; else `""`.
- **Country Name** (`countryName`): `features[0].properties.country`; else `""`.
- **Country Code** (`countryCode`): convert `features[0].properties.country_code` (ISO 3166-1 alpha-2) to uppercase ISO 3166-1 alpha-3 via a static Go lookup table. Return `""` if missing, not 2 ASCII letters, unknown, or in user-assigned ranges (`AA`, `QM` to `QZ`, `XA` to `XZ` including `XK`, `ZZ`).
- **Location Display Name** (`cityName`):
  - Both **Locality** and **Country Name** non-empty: `"<locality>, <country>"`.
  - Only **Country Name** non-empty: `"<country>"`.
  - Only **Locality** non-empty: `"<locality>"` (no trailing comma).
  - Both empty (or empty `features`): `null` (with `statusCode: 1`).

### 2.3 Weather (Apple WeatherKit and OpenWeatherMap)

- No cross-provider weather fallback. Stale-if-error cushions short outages while preserving schema and `weatherProvider`.
- Timezone lookup: compute `ianaTimezone` from **raw** request coordinates via `tzf.NewEmbeddedFinder()` (~30 KB heap, 4.18 MB rodata, concurrent-safe, embedded for distroless). Note argument order: `finder.GetTimezoneName(lon, lat)` takes **longitude first, latitude second**.
  - If lookup fails or returns empty, pass `timezone=UTC` to WeatherKit, use `"UTC"` in the cache key, and leave `temperatureHigh` and `temperatureLow` as `null`.
- Coordinate rounding for cache key and upstream query: round to `0.05°` (`math.Round(v*20)/20`).

#### Apple WeatherKit (`wp=AppleDarkSky` or `wp=DarkSky`)

- Output `weatherProvider`: `"AppleDarkSky"`.
- Endpoint:
  `GET https://weatherkit.apple.com/api/v1/weather/en-UK/{lat}/{lon}?dataSets=currentWeather,forecastHourly,forecastDaily&timezone={urlEncodedTZ}&hourlyEnd={now+2h RFC3339}&dailyEnd={now+2d RFC3339}`
- Auth: `Authorization: Bearer <APPLE_WEATHERKIT_TOKEN>` (replaces `watch-cluster`'s `APPLE_DARK_SKY_KEY`).
- Startup JWT validation (when `APPLE_WEATHERKIT_TOKEN != "none"`): decode the 2nd base64url segment without signature verification. Fail startup if not 3 dot-separated base64url segments or unparseable JSON payload. Log `exp` at `INFO`, log `WARN` if expiring within 30 days, and log `ERROR` without crashing if already expired.
- Field mapping:
  - `temperature`: `currentWeather.temperature` (Celsius).
  - `humidity`: `currentWeather.humidity` (`0..1`).
  - `pressure`: `currentWeather.pressure` (hPa/mbar).
  - `windSpeed`: `currentWeather.windSpeed / 3.6` (km/h to m/s).
  - `precipProbability`: `forecastHourly.hours[0].precipitationChance` when `len(hours) > 0`, else `0`.
  - `temperatureHigh` / `temperatureLow`: `forecastDaily.days[0].temperatureMax` and `temperatureMin` only when timezone lookup succeeded, `len(days) > 0`, and both fields are non-null numbers; else `null`.
  - Cache TTL: `min(15m, expireTime - now)` when `currentWeather.metadata.expireTime` parses in the future (floored at `1m` if already near expiry).
- Icon mapping (guard optional `currentWeather.daylight`; if omitted/`nil`, treat as `true`):

| Apple `conditionCode` | Daylight (`true`) | Night (`false`) |
| --- | --- | --- |
| `Clear` | `clear-day` | `clear-night` |
| `Frigid` | `clear-day` | `clear-night` |
| `Hot` | `clear-day` | `clear-night` |
| `MostlyClear` | `partly-cloudy-day` | `partly-cloudy-night` |
| `MostlyCloudy` | `partly-cloudy-day` | `partly-cloudy-night` |
| `PartlyCloudy` | `partly-cloudy-day` | `partly-cloudy-night` |
| `Haze` | `fog` | `haze-night` |
| `Cloudy`, `WintryMix` | `cloudy` | `cloudy` |
| `Foggy`, `Smoky` | `fog` | `fog` |
| `Breezy`, `Windy`, `Hurricane`, `BlowingDust` | `wind` | `wind` |
| `Drizzle`, `Rain`, `HeavyRain`, `SunShowers`, `Hail`, `ScatteredThunderstorms`, `IsolatedThunderstorms`, `Thunderstorms`, `StrongStorms`, `TropicalStorm` | `rain` | `rain` |
| `Sleet`, `FreezingDrizzle`, `FreezingRain` | `sleet` | `sleet` |
| `Flurries`, `SunFlurries`, `Snow`, `HeavySnow`, `Blizzard`, `BlowingSnow` | `snow` | `snow` |
| Any other non-empty `conditionCode` | lowercase kebab-case (for example `BlowingHail` -> `blowing-hail`) | same |
| Empty `conditionCode` | `null` | `null` |

#### OpenWeatherMap (`wp=OpenWeather`)

- Output `weatherProvider`: `"OpenWeather"`.
- Endpoint: `GET https://api.openweathermap.org/data/2.5/weather?lat={lat}&lon={lon}&units=metric&appid={OPENWEATHER_API_KEY}`.
- Field mapping:
  - `temperature`: `main.temp` (Celsius).
  - `humidity`: `main.humidity / 100.0` (`0..1`).
  - `pressure`: `main.pressure` (hPa).
  - `windSpeed`: `wind.speed` (m/s).
  - `precipProbability`: `0`.
  - `temperatureHigh`, `temperatureLow`: always `null`.
- Icon mapping (`weather[0].icon`):

| OpenWeather icon code | Output `icon` |
| --- | --- |
| `01d` | `clear-day` |
| `01n` | `clear-night` |
| `02d`, `04d` | `partly-cloudy-day` |
| `02n`, `04n` | `partly-cloudy-night` |
| `03d`, `03n` | `cloudy` |
| `09d`, `09n`, `10d`, `10n`, `11d`, `11n` | `rain` |
| `13d`, `13n` | `snow` |
| `50d`, `50n` | `fog` |
| Any other or missing value | `clear-day` |

### 2.4 Currency exchange (TwelveData and Frankfurter v2)

- **Primary (TwelveData)**:
  - Endpoint: `GET https://api.twelvedata.com/exchange_rate?symbol={BC}/{TC}&apikey={TWELVEDATA_API_KEY}` (single API key).
  - Parse root JSON `rate` (`float64 > 0`). Note TwelveData can return HTTP `200` with `{"status":"error","code":400|404|429,...}`; inspect JSON `code`/`status` as well as HTTP status.
  - Positive cache: store `<BC>/<TC>` for `60m` fresh / `24h` stale. On lookup for `<BC>/<TC>`, also check `<TC>/<BC>` and return `1 / rate`.
  - Negative cache: cache invalid/unsupported symbols (`400`, `404`, or missing/zero `rate`) for `1h` inside the same 1,000-entry LRU (tracking positive and negative entry counts separately so `wf_proxy.cache.entries` reports `cache="exchange"` and `cache="exchange_negative"` accurately).
  - Local `8 req/min` guard: sliding/fixed 1-minute token counter; when 8 calls have been made in the last 60s, route overflow straight to Frankfurter v2 without hitting TwelveData `429`.
  - Circuit breaker: opens **only** on `429`, `5xx`, or transport/timeout errors (never `400`/`404`/invalid symbol). Cooldown is `60s` on transient errors or per-minute `429`, or until next `00:00 UTC` when the `429` body indicates daily `800/day` exhaustion (for example message mentioning `"day"`/`"daily"`). Exposes `wf_proxy.fx.circuit_breaker.open{provider="TwelveData"}` (`0` or `1`).
- **Fallback (Frankfurter v2)**:
  - Endpoint: `GET https://api.frankfurter.dev/v2/rates?base=usd` (no API key).
  - Verified JSON shape: array of objects `[{"date":"2026-12-25","base":"USD","quote":"EUR","rate":0.9596}, ...]`. Build `rates := map[string]float64{"USD": 1.0}` and insert `rates[strings.ToUpper(item.Quote)] = item.Rate` for every positive rate.
  - Compute cross-rate `rates[TC] / rates[BC]`.
  - Cache table for `60m` fresh / `24h` stale with a `5m` retry cooldown on failure.
- **Resolution precedence**:
  1. Fresh TwelveData cache (`<= 60m`, direct or inverse `1 / rate(B/A)`); if fresh negative cache hit (`<= 1h`), return `statusCode: -1` immediately without calling Frankfurter unless TwelveData itself is disabled (`TWELVEDATA_API_KEY=none`).
  2. Call TwelveData via `singleflight` if enabled, breaker closed, and under `8 req/min` guard.
  3. On TwelveData disabled, throttled, breaker open, or transient failure, serve from Frankfurter v2 bulk USD table (`<= 60m` returns fresh `statusCode: 1`; `> 60m` up to `24h` after a Frankfurter refresh failure returns stale-if-error `statusCode: 1`).
  4. If Frankfurter cannot answer (unsupported currency or fetch failure) and a stale TwelveData entry exists (`<= 24h`, direct or inverse), serve that stale entry with stale-if-error.
  5. Otherwise return `exchange.status.statusCode = -1`.

### 2.5 Rate limiting

- **In-process per replica (`internal/ratelimit`)**:
  - Key: SHA-256 hash of raw, untrimmed, case-sensitive `did` (including `"unknown"` and `"null"`). Bounded to `100,000` keys (evicting expired/oldest at cap).
  - Limits: `300 req / 24h` fixed window from first request AND `1 req / 5s` burst window.
  - Evaluation order: evaluate the `300 / 24h` daily quota **before** recording the `1 / 5s` burst timestamp, so retries after daily exhaustion keep the true remaining 24h `Retry-After`.
  - Rejection: HTTP `429` `ErrorResponse` (`description: "Too many requests, retry after <N>"`) with `Retry-After: <N>` header (`int(math.Ceil(remaining.Seconds()))`, minimum `1`). Never return `403`.
- **Reverse proxy (Traefik)**: `60 req/min` sustained, burst `20`, `ipStrategy.depth: 0` (ignores spoofed `X-Forwarded-For`), HTTP `429`, exempting `/watch-api/health`.

---

## 3. Watch Usage Event schema and S3 pipeline

See [ADR 0004](./adr/0004-watch-usage-event-schema-and-s3-pipeline.md).

### 3.1 Emission scope

Emit one **Watch Usage Event** for every handled `GET /watch-api/v2/YAFace` request that passes query validation and rate limiting (`200`, `500`, `503`). Skip `400`, `429`, `404`, `405`, `/health/live`, `/health/ready`, and `/watch-api/health`.

### 3.2 Flat 33-column explicit-null NDJSON schema

Every NDJSON line serializes all 33 keys explicitly (no `omitempty`). Future schema additions must be strictly additive.

| # | Column | JSON / Parquet type | Rules |
| --- | --- | --- | --- |
| 1 | `request_id` | `string` | Same `<processID>-<hex_seq>` as response `requestId` / `traceId`. |
| 2 | `request_time` | `string` (UTC RFC3339Millis) / `TIMESTAMP` | Request start UTC timestamp (`2006-01-02T15:04:05.000Z`). |
| 3 | `device_id` | `string` | Raw `did` parameter. |
| 4 | `app_name` | `string \| null` | Raw trimmed `an`, or `null` when omitted/blank. |
| 5 | `device_name` | `string \| null` | Raw trimmed `dn`, or `null`. |
| 6 | `face_version` | `string \| null` | Raw trimmed `av`, or `null`. |
| 7 | `framework_version` | `string \| null` | Raw trimmed `fw`, or `null`. |
| 8 | `ciq_version` | `string \| null` | Raw trimmed `ciqv`, or `null`. |
| 9 | `lat` | `double \| null` | Rounded to `0.01°` (`math.Round(v*100)/100`) only when building the event; `null` if omitted. |
| 10 | `lon` | `double \| null` | Rounded to `0.01°` (`math.Round(v*100)/100`) only when building the event; `null` if omitted. |
| 11 | `location_display_name` | `string \| null` | **Location Display Name**; `null` when empty, open ocean, skipped, or failed. |
| 12 | `locality_name` | `string \| null` | **Locality**; `null` when empty, skipped, or failed. |
| 13 | `country_name` | `string \| null` | **Country Name**; `null` when empty, skipped, or failed. |
| 14 | `country_code` | `string \| null` | **Country Code** (alpha-3); `null` when empty, skipped, or failed. |
| 15 | `weather_provider_requested` | `string \| null` | Trimmed input `wp`, or `null` when omitted/blank. |
| 16 | `weather_provider` | `string \| null` | `"AppleDarkSky"`, `"OpenWeather"`, or `null` when skipped/failed. |
| 17 | `icon` | `string \| null` | Mapped icon string, or `null` when skipped/failed/empty. |
| 18 | `temperature` | `double \| null` | Celsius, or `null` when weather `statusCode != 1`. |
| 19 | `temperature_high` | `double \| null` | **Daily High Temperature**, or `null` (always `null` on OpenWeather). |
| 20 | `temperature_low` | `double \| null` | **Daily Low Temperature**, or `null` (always `null` on OpenWeather). |
| 21 | `wind_speed` | `double \| null` | m/s, or `null` when weather `statusCode != 1`. |
| 22 | `precip_probability` | `double \| null` | `0..1`, or `null` when skipped/failed or on OpenWeather. |
| 23 | `humidity` | `double \| null` | `0..1`, or `null` when weather `statusCode != 1`. |
| 24 | `pressure` | `double \| null` | hPa, or `null` when weather `statusCode != 1`. |
| 25 | `base_currency` | `string \| null` | Uppercase trimmed `bc` when valid, raw trimmed when malformed, `null` when omitted/blank. |
| 26 | `target_currency` | `string \| null` | Uppercase trimmed `tc` when valid, raw trimmed when malformed, `null` when omitted/blank. |
| 27 | `exchange_rate` | `double \| null` | Rate, or `null` when skipped/failed. |
| 28 | `exchange_provider` | `string \| null` | `"TwelveData"`, `"Frankfurter"`, or `null` when skipped/failed. |
| 29 | `http_status` | `int` | `200`, `500`, or `503`. |
| 30 | `duration_ms` | `int` | Request handling latency in integer milliseconds. |
| 31 | `location_source` | `string` | One of `"skipped"`, `"cache"`, `"stale"`, `"remote"`, `"error"`. |
| 32 | `weather_source` | `string` | One of `"skipped"`, `"cache"`, `"stale"`, `"remote"`, `"error"`. |
| 33 | `exchange_source` | `string` | One of `"skipped"`, `"cache"`, `"stale"`, `"remote"`, `"error"`. |

### 3.3 S3 layout, batching, retries, and drain

- Dedicated AWS S3 bucket in `eu-central-1` (prod: `ib.wf-proxy-events` on indefinite S3 Standard + 1-day abort-incomplete-multipart rule; staging: `ib.wf-proxy-events-staging` with 7-day lifecycle auto-expiry).
- Replicas use a write-only IAM key (`s3:PutObject` on `raw/*`). Local analytics uses separate IAM credentials (`s3:ListBucket`, `s3:GetObject`, `s3:PutObject` on `daily/*`, `s3:DeleteObject` on `raw/*`).
- Object key: `raw/dt=YYYY-MM-DD/<unix_ms>-<processID>-<seq>.ndjson.gz` (gzipped UTF-8 NDJSON).
- Enqueue: non-blocking push to a 1,000-event buffered channel. If full, drop immediately, log at `ERROR`, and increment `wf_proxy.s3.events_dropped{reason="channel_full"}`.
- Flush triggers: every `15m` OR `1,000` accumulated events, whichever comes first. Split each flush batch by `event.RequestTime.UTC().Format("2006-01-02")` so UTC midnight boundaries land in the exact `dt=` partition.
- Retry queue: on `PutObject` failure, retain the already-gzipped batch and its original S3 key in a bounded queue capped at `10,000` events (~700 KB RAM). Retry with jittered exponential backoff (`5s` initial, `2x` factor, `5m` cap) reusing the exact S3 key. When the 10,000-event cap fills, drop the oldest pending batch, log at `ERROR`, and increment `wf_proxy.s3.events_dropped{reason="retry_queue_full"}`.
- Shutdown flush: on `SIGTERM`, after HTTP drain finishes, close the channel. The `10s` budget covers in-flight uploads, retries and final flushes. At expiry cancel active uploads, log the unsent event count and increment `wf_proxy.s3.events_dropped{reason="shutdown_timeout"}` before flushing Service Telemetry.

---

## 4. Service Telemetry, Grafana Cloud, alerts, and `ntfy`

See [ADR 0003](./adr/0003-observability-and-watch-analytics.md). Direct OTLP/HTTP push from Go to Grafana Cloud Free (metrics + structured operational logs only, no traces/Tempo, no Alloy, no `/metrics`).

### 4.1 OTel resource attributes and logging rules

Set four standard OTel resource attributes once on `resource.Resource` (auto-promoted in Grafana Cloud Mimir and Loki):
- `service.name = "wf-proxy"` (`service_name`)
- `deployment.environment.name = "prod" | "staging" | "local"` (`deployment_environment_name`)
- `service.instance.id = <POD_NAME or processID>` (`service_instance_id`)
- `service.version = <serverVersion>` (`service_version`)

Cardinality and privacy rules:
- Never place raw FX `pair`, **Device ID**, coordinates, **Location Display Name**, or raw URL paths in metric labels or Loki stream labels.
- Exclude `/health/live` and `/health/ready` from `wf_proxy.http.requests` and `wf_proxy.http.request.duration`.
- Dual `slog.Handler`: JSON to `stdout` + `otelslog` bridge when OTLP is enabled.
- Default `LOG_LEVEL=info` logs startup/shutdown (`INFO`), slow requests `>2s` (`WARN`), and upstream/S3/5xx failures (`WARN`/`ERROR`); fast `200` requests log at `DEBUG` only.
- Structured log attributes (Loki structured metadata, zero stream cardinality): `request_id`, `app_name`, `device_id`, `route`, `status`, `duration_ms`, `error`. Never log raw `lat`/`lon`, API keys, tokens, or `Authorization` headers.

### 4.2 Metric catalog (13 groups, 60s periodic push)

| OTel instrument (type, unit) | PromQL metric name | Labels and explicit buckets |
| --- | --- | --- |
| `wf_proxy.http.requests` (`Int64Counter`, `{request}`) | `wf_proxy_http_requests_total` | `route` (`"/watch-api/v2/YAFace"`, `"/watch-api/health"`, `"other"`), `status_code` |
| `wf_proxy.http.request.duration` (`Float64Histogram`, `s`) | `wf_proxy_http_request_duration_seconds_{bucket,sum,count}` | `route`; explicit buckets `[0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 6]` |
| `wf_proxy.http.inflight` (`Int64UpDownCounter`, `{request}`) | `wf_proxy_http_inflight` | none |
| `wf_proxy.rate_limit.rejected` (`Int64Counter`, `{request}`) | `wf_proxy_rate_limit_rejected_total` | `reason` (`"missing_device_id"`, `"throttle_5s"`, `"daily_quota"`) |
| `wf_proxy.section.requests` (`Int64Counter`, `{request}`) | `wf_proxy_section_requests_total` | `section` (`"location"`, `"weather"`, `"exchange"`), `source` (`"skipped"`, `"cache"`, `"stale"`, `"remote"`, `"error"`) |
| `wf_proxy.upstream.requests` (`Int64Counter`, `{request}`) | `wf_proxy_upstream_requests_total` | `provider` (`"Geoapify"`, `"AppleDarkSky"`, `"OpenWeather"`, `"TwelveData"`, `"Frankfurter"`), `outcome` (`"ok"`, `"auth_error"`, `"rate_limited"`, `"client_error"`, `"server_error"`, `"timeout"`, `"network_error"`) |
| `wf_proxy.upstream.duration` (`Float64Histogram`, `s`) | `wf_proxy_upstream_duration_seconds_{bucket,sum,count}` | `provider`; explicit buckets `[0.05, 0.1, 0.25, 0.5, 1, 2, 3.5, 5.5]` |
| `wf_proxy.fx.circuit_breaker.open` (`Int64ObservableGauge`) | `wf_proxy_fx_circuit_breaker_open` | `provider` (`"TwelveData"`), value `0` or `1` |
| `wf_proxy.cache.entries` (`Int64ObservableGauge`, `{entry}`) | `wf_proxy_cache_entries` | `cache` (`"location"`, `"weather"`, `"exchange"`, `"exchange_negative"`, `"rate_limit"`) |
| `wf_proxy.s3.flushes` (`Int64Counter`, `{flush}`) | `wf_proxy_s3_flushes_total` | `status` (`"ok"`, `"error"`) |
| `wf_proxy.s3.events_dropped` (`Int64Counter`, `{event}`) | `wf_proxy_s3_events_dropped_total` | `reason` (`"channel_full"`, `"retry_queue_full"`, `"shutdown_timeout"`) |
| `wf_proxy.s3.pending_events` (`Int64ObservableGauge`, `{event}`) | `wf_proxy_s3_pending_events` | none |
| Process and runtime (4 observable gauges) | `wf_proxy_process_start_time_seconds`, `wf_proxy_runtime_mem_alloc_bytes`, `wf_proxy_runtime_mem_sys_bytes`, `wf_proxy_runtime_goroutines` | none (per pod via `service_instance_id`) |

### 4.3 Dashboard (`wf-proxy Operations`)

Single consolidated dashboard with `$env` variable (`"prod"` | `"staging"`, default `"prod"`) filtering all `deployment_environment_name="$env"` panels across 5 rows:
1. **Overview and external health**: Synthetic availability (`probe_success{job="wf-proxy-health"}`), TLS days remaining (`(probe_ssl_earliest_cert_expiry{job="wf-proxy-health"} - time()) / 86400`), replica uptime (`time() - wf_proxy_process_start_time_seconds`), req/min by `status_code`, p50/p95 HTTP latency, rate-limit rejections by `reason`.
2. **Sections and cache**: Requested vs skipped per section, `source` breakdown (`cache`/`stale`/`remote`/`error`) per section, LRU and rate-limit entry counts.
3. **Upstreams and quota watch**: 24h outbound calls per `provider` with quota threshold lines (Geoapify 3k/day, TwelveData 800/day, WeatherKit ~16.6k/day run-rate vs 500k/mo), upstream error counts by `provider` and `outcome`, upstream p95 latency by `provider`, TwelveData circuit-breaker state.
4. **S3 event sink**: Flush rate (`ok` vs `error`), pending events vs 10,000 cap, dropped events by `reason`.
5. **Runtime and operational logs**: Go heap alloc and sys memory vs 256Mi limit, goroutines per replica, Loki log panel (`{service_name="wf-proxy", deployment_environment_name="$env"}`).

### 4.4 Synthetic Monitoring, 13 alert rules, `ntfy`, and `observability/sync.sh`

- **Synthetic Monitoring HTTP check**: job `wf-proxy-health`, `GET https://watch.ivan-b.com/watch-api/health`, frequency `60s`, timeout `5000ms`, expect HTTP `200` + body `ok`, valid TLS required, 1 EU probe (`Frankfurt` or `Amsterdam`).
- **Unified Alerting rule group (`wf-proxy-prod`, interval `1m`)**:

| Rule | Severity | `for` | `noDataState` | PromQL expression |
| --- | --- | --- | --- | --- |
| `WfProxyEndpointDown` | `critical` | `3m` | `Alerting` | `min(probe_success{job="wf-proxy-health"}) == 0` |
| `WfProxyMetricsSilent` | `critical` | `3m` | `Alerting` | `count(wf_proxy_process_start_time_seconds{service_name="wf-proxy", deployment_environment_name="prod"}) < 1` |
| `WfProxyReplicaDegraded` | `warning` | `10m` | `OK` | `count(wf_proxy_process_start_time_seconds{service_name="wf-proxy", deployment_environment_name="prod"}) < 2` |
| `WfProxyTlsCertExpiring` | `warning` | `1h` | `OK` | `(min(probe_ssl_earliest_cert_expiry{job="wf-proxy-health"}) - time()) / 86400 < 14` |
| `WfProxy5xxSpike` | `critical` | `5m` | `OK` | `sum(increase(wf_proxy_http_requests_total{deployment_environment_name="prod", route="/watch-api/v2/YAFace", status_code=~"5.."}[5m])) >= 3 and (sum(rate(wf_proxy_http_requests_total{deployment_environment_name="prod", route="/watch-api/v2/YAFace", status_code=~"5.."}[5m])) / clamp_min(sum(rate(wf_proxy_http_requests_total{deployment_environment_name="prod", route="/watch-api/v2/YAFace"}[5m])), 1e-9)) > 0.05` |
| `WfProxyUpstreamAuthFailure` | `critical` | `2m` | `OK` | `sum by (provider) (increase(wf_proxy_upstream_requests_total{deployment_environment_name="prod", outcome="auth_error"}[5m])) >= 2` |
| `WfProxyUpstreamOutage` | `critical` | `10m` | `OK` | `(sum by (provider) (increase(wf_proxy_upstream_requests_total{deployment_environment_name="prod", provider=~"Geoapify|AppleDarkSky|OpenWeather", outcome=~"server_error|timeout|network_error|rate_limited"}[10m])) >= 5) and (sum by (provider) (rate(wf_proxy_upstream_requests_total{deployment_environment_name="prod", provider=~"Geoapify|AppleDarkSky|OpenWeather", outcome=~"server_error|timeout|network_error|rate_limited"}[10m])) / clamp_min(sum by (provider) (rate(wf_proxy_upstream_requests_total{deployment_environment_name="prod", provider=~"Geoapify|AppleDarkSky|OpenWeather"}[10m])), 1e-9)) > 0.5` |
| `WfProxyFxTotalFailure` | `critical` | `5m` | `OK` | `(sum(increase(wf_proxy_upstream_requests_total{deployment_environment_name="prod", provider="Frankfurter", outcome!="ok"}[15m])) >= 2) or (sum(increase(wf_proxy_section_requests_total{deployment_environment_name="prod", section="exchange", source="error"}[10m])) >= 3)` |
| `WfProxyFxFallbackActive` | `info` | `5m` | `OK` | `max(wf_proxy_fx_circuit_breaker_open{deployment_environment_name="prod", provider="TwelveData"}) == 1` |
| `WfProxyS3SinkErrors` | `warning` | `10m` | `OK` | `(sum(increase(wf_proxy_s3_flushes_total{deployment_environment_name="prod", status="error"}[15m])) >= 3) or (max(wf_proxy_s3_pending_events{deployment_environment_name="prod"}) > 2000)` |
| `WfProxyS3EventsDropped` | `critical` | `0m` | `OK` | `sum(increase(wf_proxy_s3_events_dropped_total{deployment_environment_name="prod"}[10m])) >= 1` |
| `WfProxyHighLatency` | `warning` | `10m` | `OK` | `(histogram_quantile(0.95, sum by (le) (rate(wf_proxy_http_request_duration_seconds_bucket{deployment_environment_name="prod", route="/watch-api/v2/YAFace"}[5m]))) > 3.5) and (sum(rate(wf_proxy_http_request_duration_seconds_count{deployment_environment_name="prod", route="/watch-api/v2/YAFace"}[5m])) > 0.05)` |
| `WfProxyRateLimitFlood` | `warning` | `10m` | `OK` | `sum(increase(wf_proxy_rate_limit_rejected_total{deployment_environment_name="prod", reason=~"throttle_5s|daily_quota"}[5m])) >= 25` |

- **`ntfy` Webhook contact point**: `POST https://ntfy.bdgn.me/` with `Authorization: Bearer <token>` (write-only user `grafana-wf-proxy` on topic `wf-proxy`) and Grafana Custom Payload JSON (`coll.Dict` + `data.ToJSON`):
  - `topic`: `"wf-proxy"`
  - `title`: `"[FIRING] <alertname>"` or `"[RESOLVED] <alertname>"`
  - `priority`: `4` (`critical` firing), `3` (`warning` firing), `2` (`info` firing or any `resolved` alert)
  - `tags`: `["rotating_light"]` (`critical`), `["warning"]` (`warning`), `["information_source"]` (`info`), `["white_check_mark"]` (`resolved`)
  - `click`: `.ExternalURL`, `message`: alert annotations summary and labels
- **Notification policy**: send both firing and resolved notifications; `group_by: ["alertname", "severity"]`, `group_wait: 30s`, `group_interval: 5m`, repeat intervals `4h` (`critical`), `12h` (`warning`), `24h` (`info`).
- **Provisioning (`observability/`)**: checked-in JSON files for folder, dashboard, alert rule group, contact point, notification policy, and Synthetic Monitoring check, applied idempotently by `./observability/sync.sh` (`curl` + `jq`) reading SOPS-encrypted secrets from `observability/observability.sops.env` (Grafana URL, Service Account token, Synthetic Monitoring token, `ntfy` Bearer token, datasource UIDs) and passing `X-Disable-Provenance: true` on alerting API calls.

---

## 5. Local DuckDB compaction and product analytics (`analytics/`)

- Credentials: DuckDB `httpfs` with `CREATE SECRET (TYPE s3, PROVIDER credential_chain, REGION 'eu-central-1')` reusing local `AWS_PROFILE` / `~/.aws/credentials`.
- Both `analytics/compact.sh` and `analytics/report.sh` default to `S3_BUCKET="${S3_BUCKET:-ib.wf-proxy-events}"` and accept `--bucket <name>` so staging dry runs can target `ib.wf-proxy-events-staging`.
- **`analytics/compact.sh [--bucket <name>]`**:
  1. For each UTC date under `raw/` strictly older than `(now_utc - 30m)::date`, list the exact `*.ndjson.gz` keys. Include dates already in `daily/` because uploads can arrive late.
  2. Read only those keys. Keep existing daily rows and append events not already present by `(request_id, request_time)` so retrying cleanup cannot double-count a request. Match columns by name.
  3. Stage a local zstd Parquet file and check its row count against the merged rows. Publish to `daily/dt=YYYY-MM-DD/events.parquet` by atomic rename locally or by conditional S3 upload against the prior ETag, requiring absence for a new day.
  4. Delete only the listed input keys after successful verification and publication. A later batch stays in `raw/` until the next compaction. Daily-first reports include it after that compaction.
- **`analytics/report.sh [view|all] [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--app twf|ya-watchface|all] [--csv] [--html [out.html]] [--publish] [--publish-path <stem>] [--no-overwrite] [--compact] [--bucket <name>]`**:
  - Build a temporary `events` view combining `daily/dt=*/events.parquet` and uncompacted `raw/dt=*/*.ndjson.gz` (filtering `raw/` to `dt` partitions absent from `daily/` so a partial compaction never double-counts). Check prefix existence before globbing so empty `daily/` or `raw/` never crashes DuckDB on day one.
  - Default range for range views: last 30 UTC days.
  - Normalize missing **App Name** via `COALESCE(app_name, 'ya-watchface')`.
  - Compute lifetime `first_seen_date = MIN(request_time::DATE)` grouped by `(device_id, COALESCE(app_name, 'ya-watchface'))` and split `New` vs `Old` with conditional `COUNT(DISTINCT)` (never an `INNER JOIN` that drops zero-new days). Count shared placeholder **Device ID**s as-is for legacy parity. Label daily, today and monthly totals as App Name and Device ID pairs. Range and all-time summaries count distinct Device IDs across the selected apps.
  - `--html [out.html]` runs a single-pass DuckDB export across all views and all 3 app slices (`all`, `ya-watchface`, `twf`), then invokes `analytics/render_html.py` (Python 3 stdlib, zero external CDN dependencies) to build a self-contained HTML report with inline SVG charts, an inline world bubble map, auto light/dark theme, and interactive app/range toggles. No **Device ID**s are emitted.
  - `--publish` builds the HTML report and publishes it directly via `pubhub publish` (default rolling path `wf-proxy/analytics/watch-usage`, guarded against non-production buckets unless `--publish-path` is explicitly given) plus `pubhub describe-project`. `--compact` optionally runs `analytics/compact.sh` before querying.
- **SQL views (`analytics/sql/`)**:
  1. `01_uniq_devices_month.sql`: last 30 closed UTC days (`dt`, `New`, `Old`, `Total`).
  2. `02_uniq_devices_today.sql`: today UTC (`New`, `Old`, `Total`).
  3. `03_uniq_devices_hourly.sql`: hourly distinct devices in range, excluding the current incomplete UTC hour.
  4. `04_devices_range.sql`: `COALESCE(device_name, 'nil')`, distinct devices desc in range.
  5. `05_devices_total.sql`: `COALESCE(device_name, 'nil')`, distinct devices desc all-time.
  6. `06_versions_range.sql`: `COALESCE(face_version, 'nil')`, distinct devices desc in range.
  7. `07_versions_total.sql`: `COALESCE(face_version, 'nil')`, distinct devices desc all-time.
  8. `08_locations_range.sql`: `location_display_name`, `country_code`, distinct devices desc, `AVG(lat)`, `AVG(lon)` (`--csv` friendly, replaces legacy `Geo visual` + `Cities`).
  9. `09_countries_range.sql`: `country_code`, `country_name`, distinct devices desc in range.
  10. `10_apps_and_sources.sql`: `COALESCE(app_name, 'ya-watchface')` range and all-time distinct devices, plus weather/FX provider and `*_source` provenance breakdown.
  11. `11_monthly_history.sql`: monthly distinct devices (`New`, `Old`, `Total`) and request volume across full all-time history.
  12. `12_currency_pairs_range.sql`: top `base_currency/target_currency` pairs (distinct devices and requests) in range.
  13. `13_daily_traffic_range.sql`: daily requests, distinct devices, `5xx` error count, and p50/p95 `duration_ms` latency in range.

---

## 6. Go service architecture, config contract, packaging, and testing

### 6.1 Repository and package layout (`github.com/yet-an-other/wf-proxy`)

Top-level directories: `src/` (Go module root: `go.mod`, `cmd/wf-proxy/`, `internal/`), `deploy/` (`base/`, `overlays/staging/`, `overlays/prod/`, `deploy.sh`), `observability/` (Grafana JSON + `sync.sh` + `observability.sops.env.example`), `analytics/` (`compact.sh`, `report.sh`, `sql/01..10_*.sql`), `docs/` (`spec.md`, `runbook.md`, `adr/`, `agents/`), `GLOSSARY.md`, `.env.local.example`, `Dockerfile`, `.github/workflows/`.

Inside `src/`, flat domain-aligned `internal/` deep modules behind narrow 1-method or 2-method interfaces (no hexagonal ports/adapters layers):
- `cmd/wf-proxy`: composition root, `-ldflags "-X main.version=..."`, embedded `_ "time/tzdata"`, `SIGTERM`/`SIGINT` drain orchestration.
- `internal/config`: env loading, defaults, fail-fast validation, `"none"` sentinel handling, WeatherKit JWT payload decode and `exp` check.
- `internal/httpapi`: stdlib `net/http` case-insensitive dispatcher, query parsing/validation, rate-limit check, 3-way parallel fan-out, explicit-null DTOs, panic recovery (`500` `ErrorResponse` + `500` **Watch Usage Event** after validation and rate limiting), HTTP **Service Telemetry** middleware.
- `internal/cache`: generic thread-safe bounded LRU wrapping `simplelru` + fresh TTL + stale-if-error grace + detached `singleflight` `DoChan`.
- `internal/ratelimit`: per-**Device ID** `300/24h` + `1/5s` limiter bounded to 100k hashed keys, injectable clock.
- `internal/location`: Geoapify client, `0.001°` rounding, **Locality** chain, alpha-2 to alpha-3 table, **Location Display Name**, 7d/30d/50k cache.
- `internal/weather`: Apple WeatherKit and OpenWeatherMap clients, `tzf.NewEmbeddedFinder()` raw-coord timezone, `(provider, 0.05°, ianaTimezone)` 15m/60m/20k cache.
- `internal/exchange`: TwelveData direct + inverse cache + 1h negative cache (1,000 shared entries with separate positive/negative counts), `8 req/min` guard, circuit breaker, Frankfurter v2 bulk USD table fallback.
- `internal/events`: 33-column explicit-null NDJSON struct, 1,000-event channel, 15m/1,000-event UTC-split gzipped batcher, 10,000-event retry queue, 1-method `ObjectPutter` seam + `aws-sdk-go-v2/service/s3` adapter (or no-op/debug-log adapter when `S3_BUCKET=none`).
- `internal/telemetry`: OTLP/HTTP `MeterProvider` + `LoggerProvider` + dual `slog` JSON stdout + `otelslog`, 4 resource attributes, all 13 metric groups.

### 6.2 Third-party dependencies

Keep `go.mod` minimal (stdlib `net/http`, `log/slog`, `compress/gzip`, `encoding/json`, `crypto/rand`, `crypto/sha256`, `time/tzdata`):
- `github.com/ringsaturn/tzf/v2`
- `golang.org/x/sync/singleflight`
- `github.com/hashicorp/golang-lru/v2`
- `github.com/aws/aws-sdk-go-v2` (`config`, `credentials`, `service/s3`)
- Official OTel Go SDK (`otel`, `sdk/metric`, `sdk/log`, `exporters/otlp/otlpmetric/otlpmetrichttp`, `exporters/otlp/otlplog/otlploghttp`, `contrib/bridges/otelslog`)
- Zero router frameworks (`chi`/`gin`/`echo`) and zero test/mock frameworks (`testify`/`gomock`).

### 6.3 HTTP server, outbound client, runtime IDs, and shutdown drain

- **HTTP server (`http.Server`)**: `ReadHeaderTimeout: 5s`, `ReadTimeout: 10s`, `WriteTimeout: 10s`, `IdleTimeout: 60s`, `MaxHeaderBytes: 16 KiB`.
- **Shared outbound `http.Client` / `http.Transport`**: `ForceAttemptHTTP2: true`, `MaxIdleConns: 100`, `MaxIdleConnsPerHost: 20`, `IdleConnTimeout: 90s`, dial `3s`, TLS handshake `3s`, `ResponseHeaderTimeout: 5s`, `User-Agent: wf-proxy/<version>`, no `Client.Timeout` (use per-call `5s` context), `io.LimitReader(resp.Body, 2<<20)` (2 MiB cap).
- **Runtime IDs**:
  - `processID`: random 8-char lowercase hex (`4` bytes `crypto/rand`) generated once at startup.
  - `service.instance.id`: `POD_NAME` if non-empty, else `processID`.
  - `requestId`: `<processID>-<hex_seq>` (atomic counter formatted as 8-char lowercase hex, 17 bytes on BLE).
  - `serverVersion`: `-ldflags "-X main.version=..."` (`"dev"` default).
- **`SIGTERM` / `SIGINT` drain** (runs after kubelet's 5s `preStop.sleep` inside `terminationGracePeriodSeconds: 35`):
  1. Flip atomic `ready = false` so `/health/ready` and `/watch-api/health` immediately return `503` while `/health/live` stays `200`.
  2. Run `http.Server.Shutdown` (`7s` budget). Cancel `drainCtx` only after `Shutdown` returns so detached `singleflight` fetches finish cleanly.
  3. Close the event channel and flush remaining S3 batches (`10s` budget; record `shutdown_timeout` drops if exceeded).
  4. Flush and shut down OTel `MeterProvider` and `LoggerProvider` (`3s` budget).

### 6.4 Environment-variable configuration

Operational limits locked in ADRs 0001 to 0004 (timeouts, cache TTLs/caps, rate limits, flush triggers, drain budgets) stay Go constants (injectable via struct fields in unit tests). Each incremental build slice adds its own env vars as that subsystem lands.

| Env var | Default / Required | `"none"` sentinel (`ENV != "prod"` only) | Validation |
| --- | --- | --- | --- |
| `ENV` | `local` | N/A | `prod`, `staging`, or `local`. |
| `LISTEN_ADDR` | `:8080` | N/A | Non-empty host:port. |
| `LOG_LEVEL` | `info` | N/A | `debug`, `info`, or `warn`. |
| `REF_INTERVAL` | `15` | N/A | Positive integer minutes. |
| `POD_NAME` | `""` | N/A | Optional K8s Downward API pod name for `service.instance.id`. |
| `GEOAPIFY_API_KEY` | Required | Disables Geoapify (`statusCode: -1` if called) | Non-empty; `"none"` rejected when `ENV=prod`. |
| `APPLE_WEATHERKIT_TOKEN` | Required | Disables WeatherKit (`statusCode: -1` if called), skips JWT check | Non-empty; `"none"` rejected when `ENV=prod`; JWT check per Section 2.3. |
| `OPENWEATHER_API_KEY` | Required | Disables OpenWeather (`statusCode: -1` if called) | Non-empty; `"none"` rejected when `ENV=prod`. |
| `TWELVEDATA_API_KEY` | Required | Disables TwelveData (routes straight to Frankfurter v2) | Non-empty; `"none"` rejected when `ENV=prod`. |
| `S3_BUCKET` | Required | No-op/debug-log event sink; skips AWS cred check | Non-empty; `"none"` rejected when `ENV=prod`. |
| `AWS_REGION` | `eu-central-1` | N/A | Non-empty when `S3_BUCKET != "none"`. |
| `AWS_ACCESS_KEY_ID` | Required when `S3_BUCKET != "none"` | Skipped when `S3_BUCKET=none` | Non-empty. |
| `AWS_SECRET_ACCESS_KEY` | Required when `S3_BUCKET != "none"` | Skipped when `S3_BUCKET=none` | Non-empty. |
| `S3_ENDPOINT` | `""` | N/A | Optional custom S3 endpoint for local MinIO/testing only. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Required | Disables OTLP push (stdout JSON logs stay on); skips headers check | Non-empty URL; `"none"` rejected when `ENV=prod`. |
| `OTEL_EXPORTER_OTLP_HEADERS` | Required when OTLP enabled | Skipped when endpoint is `none` | Non-empty (for example `Authorization=Basic%20...`). |

Unset or blank required vars fail fast in every environment. Explicit `"none"` logs a startup `WARN` for each disabled subsystem and is rejected when `ENV=prod`.

### 6.5 Container, CI, and testing contract

- **Dockerfile**: multi-stage build, `CGO_ENABLED=0` native `GOARCH` cross-compilation (`linux/amd64`, `linux/arm64`, no QEMU), runtime base `gcr.io/distroless/static-debian12:nonroot`.
- **CI (`.github/workflows/ci.yml`)**:
  - PRs and pushes: `gofmt -l`, `go vet ./...`, `go test -race ./...`, static build check. Never push container images on PRs.
  - `main` push and `v*` semver tags: build and push multi-arch manifest to public `ghcr.io/yet-an-other/wf-proxy` tagged `sha-<short>` and semver.
- **Unit and contract tests**:
  - Inject `now func() time.Time` into `cache`, `ratelimit`, `exchange`, and `events` so multi-day TTLs, 24h quotas, `00:00 UTC` breaker resets, and 15m S3 flushes run deterministically in milliseconds.
  - Drive `httpapi` against `httptest.Server` fake upstreams asserting **raw JSON** keys and values (explicit `null` vs `""` vs `0`, required `localityName`, zero leaked keys, stale-if-error fields, `429` `Retry-After` order, `503` all-failed rule, all 33 NDJSON **Watch Usage Event** columns).
  - Test `events` via the 1-method `ObjectPutter` seam plus one `aws-sdk-go-v2` adapter test against `httptest.Server`.
  - Assert all 13 OTel metric groups, explicit histogram buckets, 4 resource attributes, and `/health/live` + `/health/ready` exclusion via `sdkmetric.NewManualReader()`.
- **Opt-in live and parity tests**:
  - `//go:build live`: manual smoke test against real upstream APIs (never run in CI).
  - `//go:build parity`: side-by-side suite taking `-old` (default `https://ivan-b.com`), `-new` (required), and optional `-new-ip` (custom `net.Dialer` SNI override for pre-DNS-flip validation), using unique synthetic **Device ID**s (`wf-parity-<unix>-<case>`), verifying the 11-case matrix (full `ya-watchface`, `DarkSky` alias, `OpenWeather`, full `ya-twf`, location-only ADR 0001 delta, FX-only, same-currency FX, invalid FX + unknown `wp`, `400` validation errors never `403`, `v2.0` routing + `405` + `/watch-api/health` + external `/health/*` `404`, and `429` back-to-back burst), exact match on location strings/provider/icons (allowing `"haze-night"`), and numeric tolerances (`±1.5°C` / `±5%` weather, `±1%` FX).

---

## 7. K3s deployment topology (`deploy/`)

See [ADR 0005](./adr/0005-single-node-k3s-hosting-and-deployment-topology.md).

- **Hosts**: Single provider-agnostic 4 vCPU / 8 GB EU VM (Hetzner `CX33` primary, OVHcloud `VPS-2` or Netcup `VPS Lite 2 G12.5s` fallback) plus a matching internal Proxmox staging VM (4 vCPU / 8 GB / 80 GB, provisioned in `homelab-v3`). Both run one shared K3s bootstrap (Kine/SQLite, bundled Traefik v3 with `service.spec.externalTrafficPolicy: Local`, `cert-manager` Cloudflare DNS-01 `ClusterIssuer/letsencrypt-dns`, firewall allowing only `80/tcp`, `443/tcp`, and custom SSH port while keeping `6443` private).
- **Kustomize layout (`deploy/`)**:
  - `deploy/base/`: `Namespace/wf-proxy`, `Deployment` (`replicas: 2`, `RollingUpdate` `maxSurge: 1` `maxUnavailable: 0`, `requests: 64Mi / 50m`, `limits: 256Mi` no CPU limit, `POD_NAME` Downward API env, `readinessProbe` `/health/ready`, `livenessProbe` `/health/live`, `lifecycle.preStop.sleep.seconds: 5`, `terminationGracePeriodSeconds: 35`), `PodDisruptionBudget` (`minAvailable: 1`), `Service` (`:8080`), Traefik `RateLimit` `Middleware` (`average: 60`, `period: 1m`, `burst: 20`, `ipStrategy.depth: 0`), split `IngressRoute`s (rate-limit-exempt `Path('/watch-api/health')` and rate-limited `PathPrefix('/watch-api')`) with `tls: {}`. Traefik serves the cluster-owned `kube-system/watch-tls` certificate via `TLSStore/default`.
  - `deploy/overlays/staging/`: hostname `watch.bdgn.me`, `staging.sops.env` (`ENV=staging`, `ib.wf-proxy-events-staging` 7-day bucket), keeps base `RateLimit` (`average: 60`, `burst: 20`).
  - `deploy/overlays/prod/`: permanent hostname `watch.ivan-b.com`, `prod.sops.env` (`ENV=prod`, `ib.wf-proxy-events`, zero `"none"` values), no `/yas-api/` proxy (sailing stays on `ivan-b.com` on the old cluster). Temporarily patches `Middleware/wf-proxy-ratelimit` to `average: 600`, `burst: 100` (still `ipStrategy.depth: 0`) while `watch-cluster` reverse-proxies legacy `ivan-b.com/watch-api` traffic from its node egress IPs; remove that patch once the old cluster is retired.
  - `deploy/deploy.sh staging|prod`: decrypts `<env>.sops.env` via `sops -d`, applies the Kustomize overlay to the target kubeconfig context, and waits for rollout status. Never commits plaintext secrets.
