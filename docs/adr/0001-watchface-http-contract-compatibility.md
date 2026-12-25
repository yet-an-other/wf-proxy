# Watchface HTTP contract and compatibility rules

`wf-proxy` replaces `watch-cluster` behind `GET /watch-api/v2/YAFace` for two live Garmin Connect IQ watch faces (`ya-watchface` and `ya-twf`) that cannot be force-updated. We lock a drop-in JSON wire contract with strict structural guarantees and four deliberate deviations from `watch-cluster`: never returning HTTP `403`, skipping weather when `wp` is omitted, returning HTTP `503` when every requested upstream fails, and dropping four leaked internal JSON fields (`location.requestId`, `weather.requestId`, `exchange.requestId`, and `exchange.remoteSource`).

## Considered options

- **Byte-for-byte `watch-cluster` clone**: keeps leaked nested `requestId` and `exchange.remoteSource` fields (~130 wasted bytes per BLE payload), preserves the bug where omitted `wp` burns an OpenWeather call for location-only `ya-twf` watches, and returns HTTP `200` even when every requested upstream fails (masking outages from `ya-twf` exponential backoff).
- **Clean Go JSON with `omitempty` and standard `403` auth errors**: breaks both shipped watch faces. `ya-watchface` crashes if `location`, `weather`, `exchange`, or `status` is absent or if `exchangeRate` is `null`; `ya-twf` checks `hasKey("localityName")` and falls back to `cityName` (dropping the country flag) if `localityName` is omitted; `ya-twf` treats HTTP `403` as `UNAUTHORIZED` and drops to hourly retries with no catch-ups.
- **Branch `weather.icon` on `an` (**App Name**) to send raw Apple condition codes**: breaks already-shipped `ya-twf` builds, which already send `an=twf` and whitelist only the 10 legacy icon strings.

## Consequences

- **Never return HTTP `403`.** Missing or blank **Device ID** returns `400` (`ErrorResponse`), rate or quota rejections return `429` with `Retry-After`, and `apiToken` and `wapikey` are silently ignored.
- **Never use `omitempty` on `WatchResponse` fields.** All three section objects (`location`, `weather`, `exchange`) and their `status` blocks must always serialize; numeric fields default to `0` (`temperatureHigh` and `temperatureLow` stay `null` when unavailable so `0` Celsius is unambiguous); `localityName`, `countryName`, and `countryCode` serialize as `""` when empty; nullable strings (`cityName`, `weatherProvider`, `icon`, `errorDescription`) serialize as explicit `null`.
- **Omitted `wp` skips weather (`statusCode: 0`).** Every `ya-watchface` v2 build sends `wp` explicitly, while `ya-twf` omits `wp` when only **Location** is enabled. Unknown non-empty `wp` values return `weather.status.statusCode = -1`.
- **All-failed requests return HTTP `503`.** Returning `200` when at least one requested upstream succeeds (or zero upstreams are requested) preserves partial data, while returning `503` when every requested upstream fails or times out triggers `ya-twf` backoff and `ya-watchface` connection error state.
- **Keep the 39 existing weather icon mappings fixed.** New strings in `weather.icon` (such as `"haze-night"` for Apple WeatherKit `Haze` at night and kebab-case strings for any future unmapped Apple condition code) are additive-only for previously unmapped conditions so old watches never lose an existing icon.
