# Watch-cluster v2 HTTP wire contract audit

Audit of the live HTTP contract served by `watch-cluster` (`GET /watch-api/v2/YAFace`, `/health/*`, and `/metrics`), derived directly from source code, Kubernetes manifests, Bruno collections, and unit tests in `../watch-cluster/` (commit `19a37c4`). All file citations below are repo-relative paths inside `watch-cluster`.

In production, traffic crosses four hops before reaching upstream providers: Traefik IngressRoute (`ivan-b.com`, TLS) -> nginx sidecar (`:8080`) -> `IB.WatchCluster.Api` Kestrel (`:80`, .NET 6) -> Kafka (`watch-request` / `watch-response`) -> three `IB.WatchCluster.ServiceHost` workers (`LocationInfo`, `WeatherInfo`, `ExchangeRateInfo`).

## Endpoints, routing, rewrites, and CORS

### External ingress (Traefik)

Traefik only routes `/watch-api` on HTTPS (`websecure`). Health checks and `/metrics` are not exposed externally.

- Base `IngressRoute` matches `Host('') && PathPrefix('/watch-api')` on entrypoint `websecure` and forwards to service `watchface-api` port `8080` (`deploy/argo-watchface/base/ingress.yaml:7-16`, `deploy/argo-watchface/base/service-wfapi.yaml:8-13`).
- Production (Hetzner) patches the match to `Host('ivan-b.com') && PathPrefix('/watch-api')` (`deploy/argo-watchface/overlays/hetzner/kustomization.yaml:12-24`).
- Dev (Proxmox) patches the match to `Host('watch.bdgn.me') && PathPrefix('/watch-api')` (`deploy/argo-watchface/overlays/proxmox/kustomization.yaml:12-24`).

### Nginx sidecar rewrites and error interception

The nginx sidecar listens on `:8080` and proxies to Kestrel on `127.0.0.1:80` (`deploy/argo-watchface/base/configmap-nginx.yaml:10-16`, `deploy/argo-watchface/base/deployment-api.yaml:19,33`).

| Incoming path on nginx `:8080` | Proxied upstream path on Kestrel `:80` | Headers forwarded | Notes and source |
| --- | --- | --- | --- |
| `/watch-api/<rest>` | `/api/<rest>` | `Host`, `X-Real-IP` | Active watchface prefix (`deploy/argo-watchface/base/configmap-nginx.yaml:57-61`). Prefix has a trailing slash, so bare `/watch-api` triggers nginx's 301 redirect to `/watch-api/`, which then 404s upstream. |
| `/garminapi/wf-service/<rest>` | `/api/v1/YAFace/<rest>` | `Host`, `X-Real-IP` | Legacy v1 rewrite (`deploy/argo-watchface/base/configmap-nginx.yaml:48-53`). Not exposed on Traefik `IngressRoute`, and v1 has no action in `YaFaceController` (returns 400 `UnsupportedApiVersion`). |
| `/health<rest>` | `/health<rest>` | Default nginx | Proxied as-is without stripping (`deploy/argo-watchface/base/configmap-nginx.yaml:69-71`). Not exposed on Traefik. |
| `/metrics<rest>` | `/metrics<rest>` | Default nginx | Proxied as-is (`deploy/argo-watchface/base/configmap-nginx.yaml:73-75`). Not exposed on Traefik, and Kestrel has no `/metrics` handler (returns 404). |
| `/garminapi/routelist/<id>` and `/api/v2.0/YASail/` | `/api/v2.0/YaSail/...` | `X-Real-IP` (routelist only) | Sailing app routes, out of scope for `wf-proxy` (`deploy/argo-watchface/base/configmap-nginx.yaml:41-44,63-65`). |
| `/favicon.ico` | None (static / `=204`) | None | Returns 204 if missing (`deploy/argo-watchface/base/configmap-nginx.yaml:79-83`). |
| `/` and unmatched paths | None (`try_files $uri $uri/ = 404`) | None | Serves `index.html` or `error404.html` (`deploy/argo-watchface/base/configmap-nginx.yaml:29-37`, `deploy/argo-watchface/base/configmap-homeroot.yaml:7-89`). |

Nginx sets `recursive_error_pages on;`, `proxy_intercept_errors on;`, and `error_page 404 /error404.html;` (`deploy/argo-watchface/base/configmap-nginx.yaml:22-23,29-33`). Any `404` returned by Kestrel (including `/metrics` or an unknown path under `/watch-api/`) is intercepted and replaced with `text/html` from `error404.html`. Non-404 status codes (`400`, `405`, `429`, `500`, `503`) pass through untouched.

### CORS headers

- `IB.WatchCluster.Api` registers no ASP.NET Core CORS middleware (`IB.WatchCluster.Api/Program.cs:118-142`).
- Nginx adds `add_header Access-Control-Allow-Origin * always;` at the `server` block level (`deploy/argo-watchface/base/configmap-nginx.yaml:25`), applying to every response code (2xx, 4xx, 5xx) served through port `8080`.
- There is no `OPTIONS` preflight handler and no `Access-Control-Allow-Methods` or `Access-Control-Allow-Headers` on `watchface-nginx` (unlike `deploy/argo-sailingapp/base/configmap-nginx.yaml:43-55`).
- `HealthcheckWriter.HealthResultResponseJsonFull` also appends `Access-Control-Allow-Origin: *` directly in Kestrel (`IB.WatchCluster.Abstract/Services/HealthcheckWriter.cs:48`), so hitting `/health/ready` via nginx `:8080` produces two `Access-Control-Allow-Origin: *` headers.

### Kestrel routing, casing, trailing slashes, and API versioning

- Controller route: `[Route("api/v{version:apiVersion}/[controller]")]` on `YaFaceController`, with `[ApiVersion("1.0", Deprecated = true), ApiVersion("2.0")]` and `[HttpGet(Name = "WatchRequest"), MapToApiVersion("2.0")]` (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:18-19,51`).
- Path matching is case-insensitive in ASP.NET Core routing, while clients use `GET /watch-api/v2/YAFace` (`bruno/YA-WatchFace/watchface.bru:8`, `test.http:2`, `IB.WatchCluster.XUnitTest/UnitTests/ApiTests/YaFaceRequestTest.cs:26`). `YAFace`, `YaFace`, and `yaface` all route to `YaFaceController.Get`.
- Both `/watch-api/v2/YAFace` and `/watch-api/v2.0/YAFace` match `{version:apiVersion}` as version `2.0`.
- Trailing slash `/watch-api/v2/YAFace/` rewrites to `/api/v2/YAFace/` and routes to the same action, with one subtle side effect: `RequestRateLimit` includes `context.HttpContext.Request.Path` verbatim in its 5-second throttle key (`device-key:{keyValue}-{path}`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:73-74`), so different path casing or a trailing slash creates a separate burst-throttle bucket.
- API versioning config (`IB.WatchCluster.Api/Program.cs:104-110`):
  - `AssumeDefaultVersionWhenUnspecified = true`, `DefaultApiVersion = new ApiVersion(1, 0)`.
  - `ReportApiVersions = true`: ASP.NET Core MVC Versioning attaches `api-supported-versions: 2.0` and `api-deprecated-versions: 1.0` headers on normal `YaFaceController` responses.
  - `ErrorResponses = new VersioningErrorProvider()`: unsupported version calls (e.g. `GET /watch-api/v1/YAFace` or `GET /watch-api/v3/YAFace`) return HTTP `400` with an `ErrorResponse` body (`IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:12-23`).

### Health check endpoints (`/health/*`)

`IB.WatchCluster.Api` exposes two Kestrel health endpoints on port `80`, probed directly by Kubernetes without going through nginx (`IB.WatchCluster.Api/Program.cs:99-102,135-140`, `deploy/argo-watchface/base/deployment-api.yaml:81-101`):

1. `GET /health/ready` (startup and readiness probes):
   - Runs two checks: `"self"` (`collectorHandler.IsRunning`) and `"kafka"` (default check name from `.AddKafka(kafkaConfig.BuildProducerConfig(), "healthcheck")` targeting topic `"healthcheck"`, `IB.WatchCluster.Api/Program.cs:101-102`).
   - Uses `HealthcheckWriter.HealthResultResponseJsonFull(HttpContext, HealthReport)` (`IB.WatchCluster.Abstract/Services/HealthcheckWriter.cs:44-84`).
   - Status code: `200` when `Healthy` or `Degraded`, `503` when `Unhealthy` (set by ASP.NET Core `HealthCheckMiddleware`).
   - Headers: `Content-Type: application/json; charset=utf-8`, `Access-Control-Allow-Origin: *`.
   - Body: indented JSON:
     ```json
     {
       "serverVersion": "1.0.26357.42-stable",
       "status": "Healthy",
       "totalDuration": "00:00:00.0123456",
       "results": {
         "self": { "status": "Healthy", "description": null, "data": {} },
         "kafka": { "status": "Healthy", "description": null, "data": {} }
       }
     }
     ```
   - `deploy/argo-watchface/base/configmap-homeroot.yaml:45-47` fetches `/health/ready` from browser JS to render `data.serverVersion` on the static welcome page.

2. `GET /health/live` (liveness probe):
   - Filters checks by `r => r.Name.Contains("self")` (`IB.WatchCluster.Api/Program.cs:138-140`).
   - Uses ASP.NET Core's default response writer: `Content-Type: text/plain`, body `"Healthy"` (`200`) or `"Unhealthy"` (`503`), no CORS header from Kestrel.

Worker pods (`ServiceHost` and `DbSink`) run a separate `HttpListener`-based `HealthcheckPublisherService` on port `80` with default prefixes `/health/live/` (returns `application/text; charset=utf-8` status text) and `/health/ready/` (returns the same JSON schema with `Cache-Control: no-store, no-cache`, `Connection: close`, `Access-Control-Allow-Origin: *`) (`IB.WatchCluster.Abstract/Services/HealthcheckConfig.cs:14-36`, `IB.WatchCluster.Abstract/Services/HealthcheckPublisherService.cs:36-74`, `IB.WatchCluster.Abstract/Services/HealthcheckWriter.cs:13-39`).

### Metrics endpoint (`/metrics`)

`/metrics` is dead in live `watch-cluster`.

- `deploy/argo-watchface/base/configmap-nginx.yaml:73-75` proxies `/metrics` to `http://watch-server/metrics`, and `IB.WatchCluster.Api/IB.WatchCluster.Api.csproj:21` references `OpenTelemetry.Exporter.Prometheus` `1.3.0-beta.1`.
- However, `IB.WatchCluster.Api/Program.cs:64-68` only attaches `.AddOtlpExporter(...)` and never calls `AddPrometheusExporter` or `UseOpenTelemetryPrometheusScrapingEndpoint`. `IB.WatchCluster.ServiceHost/Program.cs:64-68` and `IB.WatchCluster.DbSink/Program.cs:57-60` likewise push Service Telemetry exclusively via OTLP gRPC.
- Calling `GET /metrics` on Kestrel returns `404 Not Found` (empty body). Calling `GET /metrics` through nginx `:8080` returns `404 Not Found` with `error404.html`.

## Query parameters for `GET /watch-api/v2/YAFace`

Action signature: `public async Task<ActionResult<WatchResponse>> Get([FromQuery] WatchRequest watchRequest)` (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:57`).

### Declared query parameters (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs`)

| Param | C# property | CLR type | Required? | Default when omitted | Validation and case sensitivity | Effect on processing and source |
| --- | --- | --- | --- | --- | --- | --- |
| `did` | `DeviceId` | `string` | Yes (by `RequestRateLimit`) | `null` | Query key lookup is case-insensitive (`Request.Query.TryGetValue`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:61`). Value must not be null, empty, or whitespace (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:63`). Not trimmed. Rate-limit and quota keys are case-sensitive. Multiple values use the first value only (`FirstOrDefault()`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:62`, tested in `IB.WatchCluster.XUnitTest/UnitTests/ApiTests/YaFaceRequestTest.cs:81`). Placeholders `"unknown"` and `"null"` are accepted (`IB.WatchCluster.XUnitTest/UnitTests/ApiTests/YaFaceRequestTest.cs:92-100`, `docs/adr/0001-open-watchface-api-keyed-by-device-id.md:15`). | Keys the 5s throttle, 24h daily quota, Location cache (`loc-{did}`), and Watch Usage Event (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:37-38`). |
| `lat` | `Lat` | `decimal?` | No | `null` | MVC parses as `decimal` (invariant culture for query strings in ASP.NET Core). Unparseable value triggers `[ApiController]` `400 ValidationProblemDetails`. No `[-90, 90]` range check. | Both `lat` and `lon` must be non-null to invoke Location and Weather; if either is null, both skip (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:55`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:39`). `IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:23-25`. |
| `lon` | `Lon` | `decimal?` | No | `null` | Same as `lat`; no `[-180, 180]` range check. | Paired with `lat` (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:30-32`). |
| `wp` | `WeatherProvider` | `string` | No | `null` (acts as `OpenWeather`) | Parsed with `Enum.TryParse(watchRequest.WeatherProvider, true, out weatherProvider)` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:44`): case-insensitive names (`OpenWeather`, `DarkSky`, `AppleDarkSky`) and numeric strings (`"0"`, `"1"`, `"2"`). Omitted, empty, or unknown non-numeric text silently falls back to `OpenWeather` (`0`). Undefined integer strings (e.g. `"3"`, `"99"`) hit the switch default and return `statusCode: -1` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:46-53`). | `"DarkSky"` and `"AppleDarkSky"` both call Apple WeatherKit and emit `"weatherProvider": "AppleDarkSky"` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:49-50,117`). `IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:76-77`. |
| `bc` | `BaseCurrency` | `string` | No | `null` | No format validation. Case-sensitive equality check against `tc` and case-sensitive cache key `er-{bc}-{tc}` (`IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:42-47`). | Passed verbatim into TwelveData/ExchangeHost URL templates (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:79-81`). |
| `tc` | `TargetCurrency` | `string` | No | `null` | Same as `bc`. | Exchange is skipped when `bc` is null/empty, `tc` is null/empty, or `bc == tc` (`IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:41-45`, `IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:83-85`). |
| `dn` | `DeviceName` | `string` | No | `null` | None. | Stored in Watch Usage Event (`DeviceInfo.DeviceName`); unused by providers (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:64-65`). |
| `av` | `Version` | `string` | No | `null` | None. | Stored in Watch Usage Event (`CityInfo.FaceVersion`); unused by providers (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:44-45`). |
| `fw` | `Framework` | `string` | No | `null` | None. | Stored in Watch Usage Event (`CityInfo.FrameworkVersion`); unused by providers (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:50-52`). |
| `ciqv` | `CiqVersion` | `string` | No | `null` | None. | Stored in Watch Usage Event (`CityInfo.CIQVersion`); unused by providers (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:57-59`). |
| `wapikey` | `DarkskyKey` | `string` | No | `null` | None. | Legacy DarkSky API key. Still bound onto `WatchRequest` and serialized to Kafka, not saved to Postgres (no `[Column]`), and completely ignored by `WeatherService.ProcessAsync` (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:70-71`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:48-49`). |

### Legacy ignored parameters and accidental model-bound properties

- `apiToken` is not declared on `WatchRequest` and is ignored regardless of value (`""`, arbitrary string) because released watch faces still send it (`docs/adr/0001-open-watchface-api-keyed-by-device-id.md:13`, `IB.WatchCluster.XUnitTest/UnitTests/ApiTests/YaFaceRequestTest.cs:65-73`). Any other unrecognized query parameter is likewise ignored by MVC model binding.
- Three internal properties on `WatchRequest` lack `[FromQuery]` and `[BindNever]`, so MVC's `[FromQuery]` complex-type binder still binds them case-insensitively if a client passes them (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchRequest.cs:18,88,91`):
  - `RequestId` (`string`): immediately overwritten by `Request.HttpContext.TraceIdentifier` in `YaFaceController.Get` (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:63-64`).
  - `RequestTime` (`DateTime`, default `DateTime.UtcNow`): passing an unparseable `?RequestTime=bad` causes a `400 ValidationProblemDetails`.
  - `DeviceDataId` (`int?`, default `null`): passing an unparseable `?DeviceDataId=bad` causes a `400 ValidationProblemDetails`.
- `IB.WatchCluster.Abstract/IB.WatchCluster.Abstract.csproj:5` uses `<Nullable>warnings</Nullable>`, not `<Nullable>enable</Nullable>`, so reference-type properties on `WatchRequest` are nullable-oblivious and ASP.NET Core 6 does not infer `[Required]` on any `string` property (confirmed by `IB.WatchCluster.XUnitTest/UnitTests/ApiTests/YaFaceRequestTest.cs:70,98` succeeding with only `?did=...`).

### Filter execution order quirk

`[ApiController]` registers `ModelStateInvalidFilter` at order `-2000`, which runs before `RequestRateLimit` (default `ActionFilterAttribute` order `0`). Consequently:

- `?did=abc&lat=notanumber` fails model validation first and returns HTTP `400` with `Content-Type: application/problem+json; charset=utf-8` (`ValidationProblemDetails`), without consuming the 5-second throttle or 24-hour quota.
- `?lat=notanumber` (missing `did` AND bad `lat`) also returns `ValidationProblemDetails` rather than `RequestRateLimit`'s `ErrorResponse`.

## JSON response schemas and serialization details

### ASP.NET Core 6 serialization rules

`IB.WatchCluster.Api/Program.cs:95` calls `builder.Services.AddControllers()` with no `AddJsonOptions` override. Both MVC responses (`WatchResponse`, `RequestRateLimit` `ObjectResult`, `VersioningErrorProvider` `ObjectResult`) and `ExceptionHandlerMiddleware` (`response.WriteAsJsonAsync`, `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:64`) therefore use `System.Text.Json` with `JsonSerializerDefaults.Web`:

- Property naming: explicit `[JsonPropertyName(...)]` wins; properties without `[JsonPropertyName]` use `JsonNamingPolicy.CamelCase`.
- Null handling: `DefaultIgnoreCondition = JsonIgnoreCondition.Never`. Every `null` property is emitted explicitly as `null`, never omitted.
- Enums: no `JsonStringEnumConverter` is configured, so `RequestStatusCode` serializes as an integer (`-1`, `0`, `1`).
- Decimals: C# `decimal` serializes as a JSON number preserving its internal scale (trailing fractional zeros). Because `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:157` multiplies WeatherKit's km/h `windSpeed` by `0.277778M`, a WeatherKit input of `18.0` produces `5.0000040M`, which serializes as `5.0000040` (and survives Kafka JSON round-tripping with the same scale). OpenWeather's `humidity / 100` normalizes trailing zeros in C# decimal division (`50m / 100` -> `0.5`, `51m / 100` -> `0.51`). Default `decimal` (`0m`) serializes as `0`.
- `Content-Type`: `application/json; charset=utf-8` on all `200`, `400` (`ErrorResponse`), `429`, `500`, and `503` responses (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:17`, `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:64`).

### `WatchResponse` schema

Sources: `IB.WatchCluster.Abstract/Entity/BaseApiResponse.cs:8-17`, `IB.WatchCluster.Abstract/Entity/WatchFace/WatchResponse.cs:8-39`, `IB.WatchCluster.Abstract/Entity/WatchFace/LocationInfo.cs:10-81`, `IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:10-86`, `IB.WatchCluster.Abstract/Entity/WatchFace/ExchangeRateInfo.cs:10-34`, `IB.WatchCluster.Abstract/Entity/WatchFace/RequestStatus.cs:9-67`, `IB.WatchCluster.Abstract/SolutionInfo.cs:11-29`.

| JSON path | C# property | Key source | JSON type | Value on success | Value when skipped (`statusCode: 0`) | Value on failure/timeout (`statusCode: -1`) |
| --- | --- | --- | --- | --- | --- | --- |
| `requestId` | `WatchResponse.RequestId` | camelCase (no attribute) | `string` | Kestrel `HttpContext.TraceIdentifier` (e.g. `"0HMPN4J5K2A1B:00000001"`) (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:63`, `IB.WatchCluster.Api/Services/CollectorHandler.cs:26`) | Same | Same (if at least 1 handler answered; if 0 answered, HTTP `503`) |
| `serverVersion` | `BaseApiResponse.ServerVersion` | `[JsonPropertyName]` | `string` | `AssemblyInformationalVersionAttribute` of `IB.WatchCluster.Abstract` (`IB.WatchCluster.Abstract/SolutionInfo.cs:11-18`). CI sets `1.0.YYDDD.<run_number>-stable` (`.github/workflows/main-build.yml:32,44`); local csproj default is `1.0.0.0-dev-local` (`IB.WatchCluster.Abstract/IB.WatchCluster.Abstract.csproj:7`). | Same | Same |
| `ref-interval` | `WatchResponse.RefInterval` | `[JsonPropertyName]` | `integer` | `15` in live k8s (`deploy/argo-watchface/base/deployment-api.yaml:48-49`). Layered defaults: `40` on class/config (`IB.WatchCluster.Abstract/Entity/WatchFace/WatchResponse.cs:37`, `IB.WatchCluster.Api/Entity/Configuration/ApiConfiguration.cs:28`), `20` in `IB.WatchCluster.Api/appsettings.json:4`, overridden to `15` by `ApiConfiguration__RefreshInterval` in deployment (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:116`). | Same | Same |
| `location.requestId` | `LocationInfo.RequestId` | camelCase (no attribute) | `string \| null` | Same `requestId` (`IB.WatchCluster.ServiceHost/Infrastructure/ProcessingService.cs:47`) | Same `requestId` | Same `requestId` on HTTP error; `null` on collector 15s timeout (`IB.WatchCluster.Api/Services/CollectorHandler.cs:35-37`) |
| `location.cityName` | `LocationInfo.CityName` | `[JsonPropertyName]` | `string \| null` | Location Display Name: `"<locality>, <country>"`, or `"<country>"` if no Locality, or `null` if Geoapify returns empty `features` (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:128-144`) | `null` | `null` |
| `location.localityName` | `LocationInfo.LocalityName` | `[JsonPropertyName]` | `string` | Locality string (e.g. `"Berlin"`), or `""` if none (`IB.WatchCluster.Abstract/Entity/WatchFace/LocationInfo.cs:59-60`, `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:134-135,144`) | `""` | `""` |
| `location.countryName` | `LocationInfo.CountryName` | `[JsonPropertyName]` | `string` | Country Name (e.g. `"Germany"`), or `""` if none (`IB.WatchCluster.Abstract/Entity/WatchFace/LocationInfo.cs:65-66`, `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:139,144`) | `""` | `""` |
| `location.countryCode` | `LocationInfo.CountryCode` | `[JsonPropertyName]` | `string` | Uppercase ISO 3166-1 alpha-3 Country Code (e.g. `"DEU"`), or `""` if unknown/user-assigned (`IB.WatchCluster.Abstract/Entity/WatchFace/LocationInfo.cs:72-73`, `IB.WatchCluster.ServiceHost/Infrastructure/CountryCodeConverter.cs:14-40`) | `""` | `""` |
| `location.status` | `LocationInfo.RequestStatus` | `[JsonPropertyName("status")]` | `object` | `{ "statusCode": 1, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": 0, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": -1, ... }` (see `RequestStatus` below) |
| `weather.requestId` | `WeatherInfo.RequestId` | camelCase (no attribute) | `string \| null` | Same `requestId` (`IB.WatchCluster.ServiceHost/Infrastructure/ProcessingService.cs:47`) | Same `requestId` | Same `requestId` on handler error; `null` on collector 15s timeout |
| `weather.weatherProvider` | `WeatherInfo.WeatherProvider` | `[JsonPropertyName]` | `string \| null` | `"AppleDarkSky"` or `"OpenWeather"` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:117,245`) | `null` | `null` |
| `weather.icon` | `WeatherInfo.Icon` | `[JsonPropertyName]` | `string \| null` | Mapped icon string (10 values) or `null` on Apple WeatherKit miss (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:149-151,272`) | `null` | `null` |
| `weather.precipProbability` | `WeatherInfo.PrecipProbability` | `[JsonPropertyName]` | `number` | `0..1` fraction (WeatherKit) or `0` (OpenWeather) (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:152-154`) | `0` | `0` |
| `weather.temperature` | `WeatherInfo.Temperature` | `[JsonPropertyName]` | `number` | Current temperature in Celsius (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:41-43`) | `0` | `0` |
| `weather.temperatureHigh` | `WeatherInfo.TemperatureHigh` | `[JsonPropertyName]` | `number \| null` | Daily High Temperature in Celsius (WeatherKit only), or `null` on OpenWeather / missing daily forecast / failed timezone lookup (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:49-51`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:155-156,182-203`) | `null` | `null` |
| `weather.temperatureLow` | `WeatherInfo.TemperatureLow` | `[JsonPropertyName]` | `number \| null` | Daily Low Temperature in Celsius (WeatherKit only), or `null` under the same rules as `temperatureHigh` (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:57-59`) | `null` | `null` |
| `weather.windSpeed` | `WeatherInfo.WindSpeed` | `[JsonPropertyName]` | `number` | Wind speed in m/s (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:64-66`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:157,281`) | `0` | `0` |
| `weather.humidity` | `WeatherInfo.Humidity` | `[JsonPropertyName]` | `number` | Relative humidity as `0..1` fraction (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:71-72`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:277`) | `0` | `0` |
| `weather.pressure` | `WeatherInfo.Pressure` | `[JsonPropertyName]` | `number` | Atmospheric pressure in hPa / mbar (`IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:77-78`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:279`) | `0` | `0` |
| `weather.status` | `WeatherInfo.RequestStatus` | `[JsonPropertyName("status")]` | `object` | `{ "statusCode": 1, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": 0, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": -1, ... }` |
| `exchange.requestId` | `ExchangeRateInfo.RequestId` | camelCase (no attribute) | `string \| null` | Same `requestId` (`IB.WatchCluster.ServiceHost/Infrastructure/ProcessingService.cs:47`; cached `ExchangeRateInfo` instances are mutated in place here) | Same `requestId` | Same `requestId` on handler error; `null` on collector 15s timeout |
| `exchange.exchangeRate` | `ExchangeRateInfo.ExchangeRate` | `[JsonPropertyName]` | `number` | Exchange rate decimal (`IB.WatchCluster.Abstract/Entity/WatchFace/ExchangeRateInfo.cs:22-24`) | `0` | `0` |
| `exchange.status` | `ExchangeRateInfo.RequestStatus` | `[JsonPropertyName("status")]` | `object` | `{ "statusCode": 1, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": 0, "errorDescription": null, "errorCode": 0 }` | `{ "statusCode": -1, ... }` |
| `exchange.remoteSource` | `ExchangeRateInfo.RemoteSource` | camelCase (no attribute) | `string` | `"TwelveData"` or `"ExchangeHost"` (`IB.WatchCluster.ServiceHost/Services/CurrencyExchange/TwelveData.cs:26`, `IB.WatchCluster.ServiceHost/Services/CurrencyExchange/ExchangeHost.cs:27`, `IB.WatchCluster.Abstract/Entity/WatchFace/ExchangeRateInfo.cs:32`) | `""` | `""` |

### `RequestStatus` schema (`IB.WatchCluster.Abstract/Entity/WatchFace/RequestStatus.cs:9-67`)

| JSON field | CLR type | Default | Values and notes |
| --- | --- | --- | --- |
| `statusCode` | `RequestStatusCode` (`enum`, serialized as int) | `0` | `-1` (`Error`), `0` (`HasNotBeenRequested`), `1` (`Ok`) (`IB.WatchCluster.Abstract/Entity/WatchFace/RequestStatus.cs:34-35,50-66`). |
| `errorDescription` | `string` | `null` | `null` on success, skip, generic error, or collector timeout; `HttpStatusCode.ToString()` (e.g. `"Unauthorized"`, `"BadRequest"`, `"TooManyRequests"`) on non-2xx upstream HTTP responses (`IB.WatchCluster.Abstract/Entity/WatchFace/RequestStatus.cs:24-29`); `"Internal Server Error"` on caught `WeatherService` exceptions (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:61`). |
| `errorCode` | `int` | `0` | `0` on success, skip, generic error, or collector timeout; upstream HTTP status integer (e.g. `400`, `401`, `429`) on non-2xx upstream responses (`IB.WatchCluster.Abstract/Entity/WatchFace/RequestStatus.cs:28`); `500` on caught `WeatherService` exceptions (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:60`). |

### `ErrorResponse` schema (`IB.WatchCluster.Abstract/Entity/ErrorResponse.cs:8-31`)

Every error emitted by `RequestRateLimit`, `ExceptionHandlerMiddleware`, or `VersioningErrorProvider` uses `ErrorResponse` (inheriting `serverVersion` from `BaseApiResponse`). Null properties are always emitted as `null`.

| JSON field | Type | `RequestRateLimit` (`400` / `429`) | `ExceptionHandlerMiddleware` (`503` / `500` / `404`) | `VersioningErrorProvider` (`400`) |
| --- | --- | --- | --- | --- |
| `statusCode` | `int` | `400` or `429` (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:108`) | `ex.HttpStatus` (`503`), `404`, or `500` (`IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:41,48,55`) | `context.StatusCode` (typically `400`, `IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:16`) |
| `statusMessage` | `string \| null` | `null` (not set in `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:108`) | `"API Exception"` (for `ApiException` including `503`), `"Not Found"`, or `"Internal Server Error"` (`IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:42,49,56`) | `context.ErrorCode` (e.g. `"UnsupportedApiVersion"`, `IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:17`) |
| `description` | `string \| null` | `"Query parameter 'did' is required"` or `"Too many requests, retry after <N>"` (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:67,102`) | Exception message (`"Server Error: Unable deliver message to the queue"`, `"Server Error: temporarily unable to process request"`, or raw `exception.Message`, `IB.WatchCluster.Api/Controllers/YaFaceController.cs:103,113`, `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:43,57`) | `context.Message` (`IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:18`) |
| `traceId` | `string \| null` | `null` (not set in `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:108`) | `Activity.Current?.TraceId.ToString()` (32-char hex W3C trace ID or `null`, `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:35,44,51,58`) | `null` (not set in `IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:14-19`) |
| `serverVersion` | `string` | `SolutionInfo.Version` (`IB.WatchCluster.Abstract/Entity/BaseApiResponse.cs:13-15`) | `SolutionInfo.Version` | `SolutionInfo.Version` |

### Wire JSON examples

Successful response (Vienna, Apple WeatherKit, EUR/USD):

```json
{
  "requestId": "0HMPN4J5K2A1B:00000001",
  "location": {
    "requestId": "0HMPN4J5K2A1B:00000001",
    "cityName": "Vienna, Austria",
    "localityName": "Vienna",
    "countryName": "Austria",
    "countryCode": "AUT",
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 }
  },
  "weather": {
    "requestId": "0HMPN4J5K2A1B:00000001",
    "weatherProvider": "AppleDarkSky",
    "icon": "cloudy",
    "precipProbability": 0.3,
    "temperature": 3.4,
    "temperatureHigh": 5.2,
    "temperatureLow": -1.7,
    "windSpeed": 5.0000040,
    "humidity": 0.81,
    "pressure": 1021.5,
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 }
  },
  "exchange": {
    "requestId": "0HMPN4J5K2A1B:00000001",
    "exchangeRate": 1.0842,
    "status": { "statusCode": 1, "errorDescription": null, "errorCode": 0 },
    "remoteSource": "TwelveData"
  },
  "ref-interval": 15,
  "serverVersion": "1.0.26357.42-stable"
}
```

Missing `did` (`400 Bad Request`):

```json
{
  "statusCode": 400,
  "statusMessage": null,
  "description": "Query parameter 'did' is required",
  "traceId": null,
  "serverVersion": "1.0.26357.42-stable"
}
```

Burst throttle (`429 Too Many Requests`, with header `Retry-After: 5`):

```json
{
  "statusCode": 429,
  "statusMessage": null,
  "description": "Too many requests, retry after 5",
  "traceId": null,
  "serverVersion": "1.0.26357.42-stable"
}
```

Zero-message collector timeout (`503 Service Unavailable`):

```json
{
  "statusCode": 503,
  "statusMessage": "API Exception",
  "description": "Server Error: temporarily unable to process request",
  "traceId": "4bf92f3577b34da6a3ce929d0e0e4736",
  "serverVersion": "1.0.26357.42-stable"
}
```

## HTTP status codes and rate limiting

| Status | Trigger | Response body | Extra headers | Source |
| --- | --- | --- | --- | --- |
| `200` | At least 1 of 3 worker responses arrives within 15s (even if all 3 report `statusCode: 0` or `-1`) | `WatchResponse` JSON | `api-supported-versions: 2.0`, `api-deprecated-versions: 1.0`, `Access-Control-Allow-Origin: *` (nginx) | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:72-77`, `IB.WatchCluster.Api/Services/CollectorHandler.cs:16-32`, `deploy/argo-watchface/base/configmap-nginx.yaml:25` |
| `400` | Missing, empty, or whitespace `did` | `ErrorResponse` JSON (`statusMessage: null`, `traceId: null`) | Same | `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:63-69,105-113` |
| `400` | Unparseable `lat`, `lon`, `RequestTime`, or `DeviceDataId` | RFC 7807 `ValidationProblemDetails` (`application/problem+json`) | `Access-Control-Allow-Origin: *` (nginx) | `[ApiController]` on `IB.WatchCluster.Api/Controllers/YaFaceController.cs:16` |
| `400` | Unsupported API version (e.g. `/watch-api/v1/YAFace` or `/watch-api/v3/YAFace`) | `ErrorResponse` JSON (`statusMessage: "UnsupportedApiVersion"`) | Same | `IB.WatchCluster.Api/Infrastructure/VersioningErrorProvider.cs:12-23`, `IB.WatchCluster.Api/Program.cs:109` |
| `404` | Unmatched route or `/metrics` | `error404.html` (`text/html`) via nginx; empty body on Kestrel | `Access-Control-Allow-Origin: *` (nginx) | `deploy/argo-watchface/base/configmap-nginx.yaml:23,29-33,73-75` |
| `405` | Non-GET method on `/watch-api/v2/YAFace` | Empty body | `Allow: GET`, `Access-Control-Allow-Origin: *` (nginx) | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:51` |
| `429` | Same `did` within 5s burst window, or over 300 req / 24h daily quota | `ErrorResponse` JSON (`statusMessage: null`, `traceId: null`, `description: "Too many requests, retry after <N>"`) | `Retry-After: <integer seconds>`, `api-supported-versions`, `api-deprecated-versions`, `Access-Control-Allow-Origin: *` (nginx) | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:55`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:77-113`, `IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:17-57` |
| `503` | Kafka `ProduceRequestAsync` status is not `PersistenceStatus.Persisted`, or 0 of 3 messages arrive in 15s | `ErrorResponse` JSON (`statusMessage: "API Exception"`, `traceId` populated) | `Access-Control-Allow-Origin: *` (nginx) | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:100-114`, `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:39-45` |
| `500` | Any other unhandled exception (e.g. Kafka broker exception during produce) | `ErrorResponse` JSON (`statusMessage: "Internal Server Error"`, raw `exception.Message`, `traceId` populated) | `Access-Control-Allow-Origin: *` (nginx) | `IB.WatchCluster.Api/Middleware/ExceptionHandlerMiddleware.cs:53-59` |

### Why `403` is never returned

`docs/adr/0001-open-watchface-api-keyed-by-device-id.md:3,14` documents a hard client constraint: the `ya-twf` Garmin watch face permanently stops polling after receiving HTTP `403` until the user manually changes settings on their phone. Authentication was removed in commit `19a37c4` (no `UseAuthentication`, no `TokenAuthenticationHandler`), missing `did` returns `400`, and throttling/quota exhaustion returns `429`.

### Rate-limit mechanics and quirks

1. **5-second burst throttle** (`IB.WatchCluster.Api/Controllers/YaFaceController.cs:55`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:73-86`):
   - Cache key is `$"device-key:{keyValue}-{path}"` in a `static readonly MemoryCache` (unbounded size, in-memory per replica).
   - Because `path` is `HttpContext.Request.Path` (e.g. `/api/v2/YAFace`), varying case or adding a trailing slash uses a different cache key.
   - `Retry-After` on burst throttle is always `"5"` (`TimeSpan.FromSeconds(Seconds)`), not the remaining TTL of the cache entry (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:79,98-102`).
2. **Daily quota** (`IB.WatchCluster.Api/Entity/Configuration/ApiConfiguration.cs:20-21`, `IB.WatchCluster.Api/appsettings.json:5`, `IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:17-57`):
   - Limit: `300` requests per 24 hours from the first request of that Device ID (Garmin wakes a watch face at most every 5 minutes = 288 req/day).
   - Key is uppercase hex `SHA256(UTF8(did))` (case-sensitive). `MemoryCache` has `SizeLimit = 100_000`; once 100,000 keys are live, new keys are not retained across calls and effectively go uncounted (`IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:14-17,28,41-47`).
   - `Retry-After` is `(int)Math.Ceiling((resetAt - now).TotalSeconds)` (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:100`, `IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:55`).
3. **Order-of-operations quirk** (`IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:84-91`):
   - When the 5-second throttle misses, `RequestRateLimit` inserts the 5-second throttle entry **before** calling `_dailyQuota.TryConsume(...)`.
   - If the request is rejected by the daily quota (say with `Retry-After: 43200`), a retry 2 seconds later hits the 5-second throttle first and receives `Retry-After: 5` instead of `43198`.
4. **In-memory per-replica state**: both caches reset on pod restart and are not shared across replicas (`IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:10`, `docs/adr/0001-open-watchface-api-keyed-by-device-id.md:17`). Currently prod runs `replicas: 1` for `watchface-api` (`deploy/argo-watchface/overlays/hetzner/kustomization.yaml:42-43`).

## Data transformations, units, and weather icon mappings

### Location (`GeoapifyService` and `CountryCodeConverter`)

- Upstream request: `https://api.geoapify.com/v1/geocode/reverse?lon={lon}&lat={lat}&apiKey={key}` with invariant-culture decimal formatting (`IB.WatchCluster.ServiceHost/appsettings.json:21`, `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:110-114`).
- Cache: `static MemoryCache` keyed by `loc-{deviceId}` for `24 hours`, hitting only on exact `decimal` equality `locationCache.Latitude == lat && locationCache.Longitude == lon`; any coordinate change removes and replaces the entry (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:73-97`).
- Locality precedence (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:134-135`): first present JSON string property among `city`, `town`, `village`, `hamlet`, `municipality`, `suburb`, `county`, `state`; otherwise `""`.
- Country Name (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:139`): JSON string property `country`; otherwise `""`.
- Location Display Name (`cityName`, `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:133-144`):
  - Both Locality and Country Name present: `"{localityName}, {countryName}"`.
  - Only Country Name present: `"{countryName}"` (no leading comma).
  - Only Locality present (empty `country`): `"{localityName}, "` (leaves a trailing comma and space).
  - Empty `features` array (e.g. open ocean): returns `RequestStatusCode.Ok` (`1`) with `cityName: null`, `localityName: ""`, `countryName: ""`, `countryCode: ""` (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:128-129`, tested in `IB.WatchCluster.XUnitTest/UnitTests/HostTest/GeoapifyServiceTest.cs:190-215`).
- Country Code (`IB.WatchCluster.ServiceHost/Infrastructure/CountryCodeConverter.cs:14-40`): converts Geoapify `country_code` (ISO 3166-1 alpha-2) via `.NET RegionInfo(code).ThreeLetterISORegionName` to uppercase alpha-3. Returns `""` if missing, length != 2, non-ASCII letter, unknown to `RegionInfo`, or in ISO 3166-1 user-assigned ranges (`AA`, `QM`-`QZ`, `XA`-`XZ` including Kosovo `XK`, `ZZ`, tested in `IB.WatchCluster.XUnitTest/UnitTests/HostTest/GeoapifyServiceTest.cs:258-282`).

### Weather units and formulas (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs`)

| Field | Wire unit | Apple WeatherKit (`AppleDarkSky` and `DarkSky`) | OpenWeather (`OpenWeather`, default) |
| --- | --- | --- | --- |
| `temperature` | Celsius | `currentWeather.temperature` directly (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:143`, WeatherKit default is Celsius) | `main.temp` with `units=metric` (`IB.WatchCluster.ServiceHost/appsettings.json:28`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:280`) |
| `temperatureHigh` | Celsius (or `null`) | `forecastDaily.days[0].temperatureMax` only if `GeoTimeZone` lookup succeeded AND both `temperatureMax` and `temperatureMin` are JSON numbers; else `null` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:119,155-156,182-203`) | Always `null` (`IB.WatchCluster.XUnitTest/UnitTests/HostTest/OpenWeatherTest.cs:54-55`) |
| `temperatureLow` | Celsius (or `null`) | `forecastDaily.days[0].temperatureMin` under the same rule as `temperatureHigh` | Always `null` |
| `windSpeed` | m/s | `currentWeather.windSpeed * 0.277778M` (WeatherKit returns km/h; decimal multiplication keeps trailing zeros, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:157`) | `wind.speed` directly (m/s under `units=metric`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:281`) |
| `humidity` | `0..1` fraction | `currentWeather.humidity` directly (`0..1`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:143`) | `main.humidity / 100` (`0..100` -> `0..1`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:277`) |
| `pressure` | hPa / mbar | `currentWeather.pressure` directly (no conversion; contradicts stale comment `in mm` in `IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:75`) | `main.pressure` directly (hPa, no conversion, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:279`) |
| `precipProbability` | `0..1` fraction | `forecastHourly.hours[0].precipitationChance` if `forecastHourly` is present (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:152-154`; throws if `hours` is empty) | Always `0` |

Timezone lookup for Apple WeatherKit (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:119-125,166-176`): calls `GeoTimeZone.TimeZoneLookup.GetTimeZone((double)lat, (double)lon).Result`. If lookup fails or throws, passes `timezone=UTC` in the request URL and skips `ReadDailyHighLow`, leaving `temperatureHigh` and `temperatureLow` as `null`.

Culture note: `RequestAppleDarkSky` formats `lat`/`lon` with `CultureInfo.InvariantCulture` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:122-123`), whereas `RequestOpenWeather` uses plain `string.Format` without `InvariantCulture` (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:255`, safe only under invariant/en-US container locale).

### Apple WeatherKit icon mapping (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:79-115,146-151`)

Lookup order: exact `conditionCode` (case-sensitive) first; if not in the map, `conditionCode + (daylight ? "1" : "0")`. If neither matches, `icon` is `null` (no fallback string).

| Apple WeatherKit `conditionCode` | Daylight (`daylight: true`) | Night (`daylight: false`) | Source line |
| --- | --- | --- | --- |
| `Clear` | `clear-day` | `clear-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:81` |
| `Frigid` | `clear-day` | `clear-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:101` |
| `Hot` | `clear-day` | `clear-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:103` |
| `MostlyClear` | `partly-cloudy-day` | `partly-cloudy-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:84` |
| `MostlyCloudy` | `partly-cloudy-day` | `partly-cloudy-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:85` |
| `PartlyCloudy` | `partly-cloudy-day` | `partly-cloudy-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:86` |
| `Cloudy` | `cloudy` | `cloudy` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:82` |
| `WintryMix` | `cloudy` | `cloudy` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:114` |
| `Haze` | `fog` (`Haze1`) | `null` (**bug: `Haze0` missing**) | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:83` |
| `Foggy` | `fog` | `fog` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:108` |
| `Smoky` | `fog` | `fog` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:109` |
| `Breezy` | `wind` | `wind` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:88` |
| `Windy` | `wind` | `wind` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:89` |
| `Hurricane` | `wind` | `wind` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:104` |
| `BlowingDust` | `wind` | `wind` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:107` |
| `Drizzle` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:90` |
| `Rain` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:92` |
| `HeavyRain` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:91` |
| `SunShowers` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:112` |
| `Hail` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:102` |
| `ScatteredThunderstorms` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:87` |
| `IsolatedThunderstorms` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:105` |
| `Thunderstorms` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:113` |
| `StrongStorms` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:110` |
| `TropicalStorm` | `rain` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:106` |
| `Sleet` | `sleet` | `sleet` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:95` |
| `FreezingDrizzle` | `sleet` | `sleet` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:99` |
| `FreezingRain` | `sleet` | `sleet` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:100` |
| `Flurries` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:93` |
| `SunFlurries` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:111` |
| `Snow` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:96` |
| `HeavySnow` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:94` |
| `Blizzard` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:97` |
| `BlowingSnow` | `snow` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:98` |
| Any other `conditionCode` | `null` | `null` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:149-151` |

Total: 40 dictionary entries across 34 condition codes.

### OpenWeather icon mapping (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:246-254,272`)

| OpenWeather `weather[0].icon` | Output `icon` | Source line |
| --- | --- | --- |
| `01d` | `clear-day` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:248` |
| `01n` | `clear-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:248` |
| `02d`, `04d` | `partly-cloudy-day` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:253` |
| `02n`, `04n` | `partly-cloudy-night` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:253` |
| `03d`, `03n` | `cloudy` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:252` |
| `09d`, `09n`, `10d`, `10n`, `11d`, `11n` | `rain` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:249` |
| `13d`, `13n` | `snow` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:250` |
| `50d`, `50n` | `fog` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:251` |
| Any other / null value | `clear-day` | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:272` |

Complete non-null output icon vocabulary across both providers (10 values): `clear-day`, `clear-night`, `partly-cloudy-day`, `partly-cloudy-night`, `cloudy`, `rain`, `snow`, `sleet`, `fog`, `wind`.

### Exchange rate (`CurrencyExchangeService`, `TwelveData`, `ExchangeHost`)

- Primary: `TwelveData` (`https://api.twelvedata.com/exchange_rate?symbol={bc}/{tc}&apikey={key}`, reads root `rate`, sets `remoteSource: "TwelveData"`, `IB.WatchCluster.ServiceHost/appsettings.json:36`, `IB.WatchCluster.ServiceHost/Services/CurrencyExchange/TwelveData.cs:14-27`).
- Fallback: `ExchangeHost` (`https://api.exchangerate.host/convert?from={bc}&to={tc}`, reads `info.rate`, sets `remoteSource: "ExchangeHost"`; returns `statusCode: -1` if `info` is absent, `IB.WatchCluster.ServiceHost/appsettings.json:33`, `IB.WatchCluster.ServiceHost/Services/CurrencyExchange/ExchangeHost.cs:14-33`).
- Polly policy (`IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:85-120`): treats exceptions, `statusCode == Error`, or `exchangeRate == 0` as failure; falls back to `ExchangeHost`; circuit breaker trips after `2` consecutive primary failures for `1 hour`.
- Cache (`IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:47-63`): caches only when `statusCode == Ok && exchangeRate != 0` for `90 minutes` under `er-{bc}-{tc}`.

## Partial-failure semantics, skip conditions, and timeouts

### Partial-failure and skip matrix

As long as at least 1 of the 3 workers publishes a response within 15 seconds, `GET /watch-api/v2/YAFace` returns HTTP `200 OK` with per-section `status` objects (`IB.WatchCluster.Api/Services/CollectorHandler.cs:16-37`, `IB.WatchCluster.Api/Controllers/YaFaceController.cs:106-119`).

| Scenario | HTTP status | Section `statusCode` | `errorCode` | `errorDescription` | Section data fields | Source |
| --- | --- | --- | --- | --- | --- | --- |
| `lat` or `lon` omitted | `200` | `location`: `0`, `weather`: `0` | `0` | `null` | Defaults (`cityName: null`, `""` strings, `0` numbers, `temperatureHigh/Low: null`) | `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:55-56`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:39-40` |
| `bc` or `tc` omitted/empty, or `bc == tc` | `200` | `exchange`: `0` | `0` | `null` | `exchangeRate: 0`, `remoteSource: ""` | `IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:41-45`, `bruno/YA-WatchFace/watchface copy.bru:8` |
| Upstream returns non-2xx HTTP status (e.g. 401, 429) | `200` | `-1` | Upstream HTTP code | `HttpStatusCode.ToString()` | Defaults (`null` / `""` / `0`) | `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:116-121`, `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:134-138,258-262`, `IB.WatchCluster.ServiceHost/Services/CurrencyExchange/ExchangeRateBase.cs:42-46` |
| `WeatherService` throws (network, timeout, malformed JSON, empty `hours`) | `200` | `-1` | `500` | `"Internal Server Error"` | Defaults (note: if thrown mid-parse, fields stay default) | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:55-64` |
| `wp` is undefined numeric enum (e.g. `wp=99`) | `200` | `-1` | `0` | `null` | Defaults | `IB.WatchCluster.ServiceHost/Services/WeatherService.cs:44,52` |
| `ExchangeRateBase` throws (both primary and fallback fail/throw) | `200` | `-1` | `0` | `null` | `exchangeRate: 0`, `remoteSource: ""` | `IB.WatchCluster.ServiceHost/Services/CurrencyExchange/ExchangeRateBase.cs:53-57` |
| `GeoapifyService` throws (network, DNS, 100s timeout, malformed JSON) | `200` (if Weather or Exchange answers) or `503` (if none answers) | `-1` (synthesized after 15s wait) | `0` | `null` | Defaults, and `location.requestId` is `null` | **Bug**: `GeoapifyService.ProcessAsync` has no `catch` (`IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:52-70`), and `IB.WatchCluster.Abstract/Kafka/KafkaBroker.cs:103` invokes `messageHandler(message)` without awaiting it, so no `LocationInfo` message is ever sent and `CollectorHandler` stalls the entire request for 15s. |
| 1 or 2 workers miss the 15s collector window | `200` | Missing section(s): `-1` | `0` | `null` | Missing section gets `new T { RequestStatus = new RequestStatus(Error) }` with nested `requestId: null` | `IB.WatchCluster.Api/Services/CollectorHandler.cs:18-37`, `IB.WatchCluster.XUnitTest/UnitTests/ApiTests/CollectorTest.cs:178-212` |
| 0 of 3 workers answer within 15s | `503` | N/A (`ErrorResponse`) | N/A | `"Server Error: temporarily unable to process request"` | `ErrorResponse` JSON | `IB.WatchCluster.Api/Services/CollectorHandler.cs:26`, `IB.WatchCluster.Api/Controllers/YaFaceController.cs:109-114` |
| Kafka request publish fails | `503` | N/A (`ErrorResponse`) | N/A | `"Server Error: Unable deliver message to the queue"` | `ErrorResponse` JSON | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:100-104` |

### End-to-end timeout and TTL inventory

| Layer / mechanism | Duration | Behavior when exceeded | Source |
| --- | --- | --- | --- |
| Traefik IngressRoute | Default (no custom `ServersTransport`) | Standard Traefik proxy timeouts | `deploy/argo-watchface/base/ingress.yaml:1-16` |
| Nginx sidecar `proxy_*_timeout` | Default 60s (connect / send / read) | Nginx 504 (well above 15s API cutoff) | `deploy/argo-watchface/base/configmap-nginx.yaml:57-61` |
| Kafka producer `ProduceRequestAsync` | `Confluent.Kafka` default (`message.timeout.ms = 300000`) | Throws `ProduceException` -> `500` `ErrorResponse` | `IB.WatchCluster.Abstract/Entity/Configuration/KafkaConfigurationExtensions.cs:14-17`, `IB.WatchCluster.Abstract/Kafka/KafkaBroker.cs:159-162` |
| API `CollectorHandler` per-request wait | **15 seconds** | Returns `200` with partial data (if 1-2 arrived) or `503` (if 0 arrived). Client disconnect (`RequestAborted`) does not cancel waiting. | `IB.WatchCluster.Api/Services/CollectorHandler.cs:20-21` |
| API `CollectorHandler` `ReplaySubject` buffer | **1 minute** | Retains recent `watch-response` messages in memory | `IB.WatchCluster.Api/Services/CollectorHandler.cs:10` |
| ServiceHost upstream `HttpClient` | **100 seconds** (.NET default; none configured) | Exceeds 15s API cutoff, so slow upstreams cause 15s partial/full timeout while worker keeps waiting in background | `IB.WatchCluster.ServiceHost/Program.cs:95-109` |
| ServiceHost / DbSink Kafka healthcheck | **30 seconds** | Marks readiness unhealthy | `IB.WatchCluster.ServiceHost/Program.cs:90`, `IB.WatchCluster.DbSink/Program.cs:86` |
| Burst throttle window (`RequestRateLimit`) | **5 seconds** | `429` with `Retry-After: 5` | `IB.WatchCluster.Api/Controllers/YaFaceController.cs:55`, `IB.WatchCluster.Api/Infrastructure/RequestRateLimit.cs:85` |
| Daily quota window (`DailyQuota`) | **24 hours** (rolling from first call per `did`) | `429` with `Retry-After: <ceil remaining seconds>` | `IB.WatchCluster.Api/Infrastructure/DailyQuota.cs:18,44,55` |
| Location cache (`GeoapifyService`) | **24 hours** (exact lat/lon match per `did`) | Re-fetches from Geoapify | `IB.WatchCluster.ServiceHost/Services/GeoapifyService.cs:96` |
| Exchange rate cache (`CurrencyExchangeService`) | **90 minutes** (per `{bc}-{tc}` pair) | Re-fetches from TwelveData / ExchangeHost | `IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:60` |
| Exchange circuit breaker break duration | **1 hour** (after 2 failures) | Calls `ExchangeHost` directly | `IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:93-94` |

## Surprising quirks and gotchas for ticket #3

1. **Nested `requestId` and `exchange.remoteSource` leak onto the wire.** `LocationInfo`, `WeatherInfo`, and `ExchangeRateInfo` inherit `IHandlerResult.RequestId`, and `ExchangeRateInfo` exposes `RemoteSource`, none with `[JsonIgnore]`. ASP.NET Core serializes `"requestId"` inside all three nested objects and `"remoteSource"` inside `"exchange"`. Decide whether `wf-proxy` must emit them or can drop them.
2. **Live `ref-interval` is `15`, not `20` or `40`.** `WatchResponse.cs` and `ApiConfiguration.cs` default to `40`, `IB.WatchCluster.Api/appsettings.json` sets `20`, and `deploy/argo-watchface/base/deployment-api.yaml` overrides it to `15`.
3. **Null vs empty string is asymmetric across fields.** On error or skip, `location.cityName`, `weather.weatherProvider`, `weather.icon`, `weather.temperatureHigh`, `weather.temperatureLow`, `status.errorDescription`, `ErrorResponse.statusMessage`, and `ErrorResponse.traceId` serialize as explicit `null` (never omitted), while `localityName`, `countryName`, `countryCode`, and `remoteSource` serialize as `""`. Decide whether Go structs should keep explicit `null` vs `omitempty`.
4. **`ErrorResponse` is not the only `400` format.** Invalid `lat`/`lon` returns RFC 7807 `ValidationProblemDetails` (`application/problem+json`) before `RequestRateLimit` runs, while missing `did` returns `ErrorResponse` (`application/json`).
5. **`Haze` at night returns `"icon": null` on Apple WeatherKit.** `conditionIcons` defines `"Haze1"` but omits `"Haze0"`, and WeatherKit has no default fallback icon (unlike OpenWeather's `"clear-day"`).
6. **Wind speed decimal trailing zeros.** Multiplying WeatherKit km/h by `0.277778M` in C# `decimal` emits trailing zeros (e.g. `5.0000040`). Go `float64` JSON encoding strips trailing zeros; confirm watch faces parse standard JSON numbers without caring about formatting.
7. **Pressure is hPa/mbar, not mmHg.** `IB.WatchCluster.Abstract/Entity/WatchFace/WeatherInfo.cs:75` claims `in mm`, but both Apple WeatherKit and OpenWeather return hPa untouched.
8. **`wp` parsing edge cases.** Missing/empty/unrecognized `wp` silently falls back to `OpenWeather`; `"DarkSky"` routes to Apple WeatherKit and returns `"weatherProvider": "AppleDarkSky"`; numeric strings `"0"`/`"1"`/`"2"` parse as enum values while `"99"` yields `statusCode: -1`.
9. **Daily-limit `Retry-After` overwritten by burst throttle.** `RequestRateLimit` inserts the 5s throttle entry before checking `DailyQuota`, so a second call within 5s after exceeding 300/day gets `Retry-After: 5` instead of the remaining 24h window. Also, burst throttle keys include raw `Request.Path` (casing and trailing slash).
10. **CORS lives in nginx, not the app.** Dropping the nginx sidecar means `wf-proxy` must decide whether to emit `Access-Control-Allow-Origin: *` directly (and whether any browser consumer still needs it, e.g. a status page).
11. **`/metrics` is currently a `404` and `/health/*` is internal-only.** Nothing scrapes `/metrics` on `watch-cluster` (it pushes OTLP), and Traefik only exposes `/watch-api`.
12. **`GeoapifyService` swallows exceptions into a 15-second stall.** Fixing that in `wf-proxy` with a real per-provider timeout will fail fast instead of hanging 15 seconds on Geoapify errors.
