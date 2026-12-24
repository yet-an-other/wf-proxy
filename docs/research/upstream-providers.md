# Upstream provider APIs, quotas, and fallbacks

Audit of the four external APIs called by `watch-cluster` (`../watch-cluster/IB.WatchCluster.ServiceHost/`) against current primary vendor documentation, pricing, and licensing. All quota projections target **20 to 30 req/min** (28,800 to 43,200 req/day, 864,000 to 1,296,000 req/month over a 30-day month) across **2 stateless replicas** within a ~$15/month total infrastructure budget.

## Key findings

1. **`api.exchangerate.host` is broken as a keyless fallback.** Live probe of `https://api.exchangerate.host/convert?from=EUR&to=USD` returns HTTP `401 Unauthorized` (`missing_access_key`). The service moved to APILayer with a 100 req/month non-commercial free tier that excludes `/convert`; paid plans start at $14.99/month.
2. **Uncached Apple WeatherKit exceeds the 500,000 calls/month included tier.** Total watch traffic is 864k to 1.30M req/month. If WeatherKit serves more than 38% to 58% of requests without caching, it crosses 500k/month and jumps to $49.99/month (1M calls) or $99.99/month (2M calls).
3. **Geoapify's current cache (`Device ID` + exact coordinates) risks breaking 3,000 credits/day.** Any GPS drift of even `0.000001` degrees (~11 cm) misses the cache, and watches reporting placeholder `Device ID` values (`unknown` or `null`) overwrite each other's single slot. Rounding the cache key to ~1.1 km (`0.01` degrees) and dropping `Device ID` from the key keeps usage well inside the free tier without breaking **Locality** resolution.
4. **TwelveData Basic has both a tight quota (8 credits/min, 800/day) and a non-commercial license.** At 90-minute TTL per pair on 2 stateless replicas, ~25 distinct active pairs exhaust 800/day, and cold-start bursts over 8/min trip `watch-cluster`'s 2-failure Polly circuit breaker for 1 full hour. TwelveData's pricing terms restrict Basic (and all Individual plans) to personal or internal use, not user-facing apps.
5. **Two stateless replicas halve per-replica cache efficiency under round-robin.** Watch clients default to a 20-minute refresh interval (`ApiConfiguration:RefreshInterval = 20`). Under round-robin across 2 replicas, a single watch hits the same replica only once every ~40 minutes, so a 10 to 15 minute per-replica weather TTL gets near-zero hits for isolated watches unless coordinates are bucketed to metro scale (~5 to 11 km) or traffic is routed consistently by tile/device.

## Quota summary at 20 to 30 req/min on 2 replicas

Workload baseline: 28,800 to 43,200 req/day (864k to 1.30M req/month). At the configured 20-minute watch refresh cadence (`IB.WatchCluster.Api/appsettings.json:4`), that corresponds to roughly 400 to 900 active watches per day (illustrative fleet estimate; actual active device count depends on watch settings and sleep hours).

| Provider | Free tier quota | Paid step-up | Current `watch-cluster` cache | Projected calls (current cache, 2 replicas) | Projected calls (improved cache, 2 replicas) | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| **Geoapify** | 3,000 credits/day (~90k/mo), 5 req/s (soft daily limit) | $59/mo (10k/day) | 24h per `Device ID` + exact lat/lon | ~1,200/day stationary; 4,800 to 7,200+/day with normal GPS drift/commutes (**over limit**) | Key by `0.01°` (~1.1 km) tile, 24h to 7d TTL: ~300 to 1,200/day (**safe**) | Keep on Free with rounded-coord cache |
| **Apple WeatherKit** | 500,000 calls/mo (with $99/yr Apple Developer Program) | $49.99/mo (1M/mo), $99.99/mo (2M/mo) | None | 432k to 1.30M/mo at 50% to 100% provider share (**over limit**) | Key by `0.05°` to `0.1°` tile + IANA timezone, 15 to 20m TTL (or LB affinity): cuts clustered/fast-polling traffic 40% to 75% | Keep, must add spatial TTL cache and live ES256 JWT signing |
| **OpenWeatherMap v2.5** | 60 calls/min, 1,000,000 calls/mo | $40/mo (Startup, 10M/mo) | None | 20 to 30/min avg (burst risk >60/min); 864k to 1.30M/mo if 100% share | Same spatial TTL cache keeps bursts <60/min and monthly total well under 1M/mo | Keep on Free with spatial TTL cache |
| **TwelveData** | 8 credits/min, 800/day (non-commercial) | $29/mo Individual; $149/mo Business | 90m per exact `bc-tc` pair | 32 calls/day per active pair (>25 pairs breaks 800/day; cold bursts break 8/min) | Normalize case + invert cached `B/A` helps ~1.5 to 2x, still tight and non-commercial | Replace as primary or demote behind bulk-table FX API |
| **`exchangerate.host`** | 100 req/mo (keyed, non-commercial, no `/convert`) | $14.99/mo (10k/mo) | Fallback for TwelveData | Fails with HTTP 401 on every fallback call | Remove | Broken; replace with Frankfurter v2 or ExchangeRate-API |
| **Frankfurter v2** (recommended FX replacement) | No API key, no daily/monthly cap (abuse rate limit) | $0 (MIT open source, self-hostable) | N/A | N/A | 1 bulk `base=USD` fetch per 60 to 90m per replica = 32 to 48 calls/day (~1,000 to 1,440/mo) for all 219 currencies | Best FX fallback or primary |

---

## 1. Geoapify reverse geocoding

### How `watch-cluster` calls and parses it

- **Endpoint template** (`IB.WatchCluster.ServiceHost/appsettings.json:20-23`):
  `https://api.geoapify.com/v1/geocode/reverse?lon={0}&lat={1}&apiKey={2}`
  `GeoapifyService.cs:110-114` formats `lon` then `lat` with `CultureInfo.InvariantCulture`. Neither `format`, `lang`, nor `type` is set, so Geoapify returns its default GeoJSON `FeatureCollection` at address precision.
- **Empty results** (`GeoapifyService.cs:126-129`, tested in `GeoapifyServiceTest.cs:190-215`): when `features` is empty, returns `RequestStatusCode.Ok` with `cityName = null` and empty strings for `localityName`, `countryName`, and `countryCode`.
- **Field extraction** (`GeoapifyService.cs:131-155`): reads `features[0].properties`.
  - **Locality** (`localityName`): first string property found in order: `city`, `town`, `village`, `hamlet`, `municipality`, `suburb`, `county`, `state`.
  - **Country Name** (`countryName`): `country`.
  - **Location Display Name** (`cityName`): `"{locality}, {country}"` when **Locality** is non-empty, otherwise `"{country}"`. Subtle quirk in `GeoapifyService.cs:136-144`: if **Locality** is present and `country` is empty, it produces `"{locality}, "` with a trailing comma.
  - **Country Code** (`countryCode`): reads `country_code` (lowercase ISO 3166-1 alpha-2 from Geoapify, e.g. `"us"`, `"de"`) and converts to uppercase ISO 3166-1 alpha-3 via `CountryCodeConverter.ToAlpha3` (`IB.WatchCluster.ServiceHost/Infrastructure/CountryCodeConverter.cs:14-41`).
- **Alpha-2 to alpha-3 conversion** (`CountryCodeConverter.cs:14-41`, tested in `GeoapifyServiceTest.cs:258-282`):
  - Rejects any input whose length is not 2, contains non-ASCII letters, or falls in ISO 3166-1 user-assigned ranges (`AA`, `QM` to `QZ`, `XA` to `XZ`, `ZZ`, which explicitly rejects `"xk"` for Kosovo).
  - Resolves via .NET `new RegionInfo(code).ThreeLetterISORegionName`, returning uppercase 3-letter code or empty string.
  - **Go equivalent**: Go's standard library has no `RegionInfo`. A static `map[[2]byte]string` of the 249 officially assigned ISO 3166-1 alpha-2 to alpha-3 entries is ~3 KB, adds zero dependencies, avoids OS ICU discrepancies, and naturally returns `""` for user-assigned codes like `XK` and `ZZ`.
- **Current cache** (`GeoapifyService.cs:20,73-100`): unbounded in-process `MemoryCache`, keyed by `loc-{Device ID}`, 24-hour absolute TTL, storing `{ LocationInfo, Latitude, Longitude }`. Only successful (`Ok`) responses are cached. A hit requires exact decimal equality on both coordinates (`GeoapifyService.cs:78`, verified in `GeoapifyServiceTest.cs:130-164`).

### Official limits, pricing, and terms

- **Endpoint & parameters**: `GET https://api.geoapify.com/v1/geocode/reverse` accepts `lat`, `lon`, `limit`, `type`, `countrycodes`, `lang`, `format` (`geojson` default, `json`, `xml`). Source: [Geoapify Reverse Geocoding API docs](https://apidocs.geoapify.com/docs/geocoding/reverse-geocoding/), [Reverse Geocoding overview](https://www.geoapify.com/reverse-geocoding-api/).
- **Credit cost**: 1 reverse geocoding request costs **1 credit**. Source: [Geoapify Pricing Details](https://www.geoapify.com/pricing-details/).
- **Plans** ([Geoapify Pricing](https://www.geoapify.com/pricing/)):
  - **Free**: 3,000 credits/day (~90,000/month), up to 5 req/sec, no credit card required. Permitted in commercial production with mandatory Geoapify and OpenStreetMap attribution.
  - **API 10**: $59/month for 10,000 credits/day, up to 12 req/sec.
  - **API 25**: $109/month for 25,000 credits/day, up to 15 req/sec.
  - **API 50**: $179/month for 50,000 credits/day, up to 20 req/sec.
- **Over-quota behavior**: Geoapify describes daily quotas as soft limits; they contact accounts that consistently exceed quota to upgrade before blocking ([Geoapify Pricing FAQ](https://www.geoapify.com/pricing/)). Rate limits are evaluated on average rate; sustained overages may be throttled ([Geoapify Pricing Details](https://www.geoapify.com/pricing-details/)).
- **Caching and ToS**: Caching and storing reverse geocoding results on your own servers is explicitly permitted without TTL restrictions because the underlying dataset is open data ([Geoapify homepage](https://www.geoapify.com/), [Reverse Geocoding API](https://www.geoapify.com/reverse-geocoding-api/)). Splitting traffic across multiple Free accounts or projects is explicitly prohibited ([Geoapify Terms and Conditions](https://www.geoapify.com/terms-and-conditions/)).

### Workload evaluation and cache improvement

- **Rate limit**: 20 to 30 req/min (0.33 to 0.50 req/sec) is 10x below the Free tier's 5 req/sec ceiling.
- **Daily quota under current cache**:
  - Uncached worst case: 28,800 to 43,200 credits/day (10x to 14x over the 3,000/day cap).
  - Current `loc-{Device ID}` + exact coords on 2 replicas: 600 stationary watches already consume ~1,200 credits/day (1 cold miss per replica every 24h). Garmin GPS readings routinely drift by 5 to 30 meters (`0.00005°` to `0.0003°`), and commuting users move across coordinates. Just 4 to 6 distinct exact coordinates per watch per day pushes usage to **4,800 to 7,200 credits/day**, exceeding Free and forcing a $59/month plan.
  - Watches sending placeholder **Device ID** (`unknown` or `null`, documented in `watch-cluster/docs/adr/0001-open-watchface-api-keyed-by-device-id.md:15`) collide on the single key `loc-unknown` and evict each other on nearly every request.
- **Recommended cache change**:
  - Drop **Device ID** from the cache key; key by rounded coordinates only.
  - Round to **2 decimal places** (`0.01°`, ~1.11 km latitude x ~0.7 km longitude at 50°N). This absorbs all GPS jitter, deduplicates watches in the same neighborhood, fixes `unknown`/`null` **Device ID** thrashing, and stays granular enough for **Locality** names. If village boundary precision matters more, **3 decimal places** (`0.001°`, ~111 m) still absorbs typical stationary GPS jitter while trading some movement misses.
  - Increase TTL to **7 days** (or keep a bounded LRU cache of e.g. 50,000 entries, ~10 MB RAM, with 7-day TTL). Geoapify explicitly allows indefinite storage of OSM-backed results, and **Locality** and **Country Name** rarely change.
  - **Projected usage**: 600 watches across ~500 distinct `0.01°` tiles with 7-day TTL on 2 replicas drops daily calls to **~150 to 400 credits/day** (5% to 13% of the 3,000/day Free allowance), even with daily commuting.

---

## 2. Apple WeatherKit REST API

### How `watch-cluster` calls and parses it

- **Provider routing** (`IB.WatchCluster.ServiceHost/Services/WeatherService.cs:46-53`): both `wp=AppleDarkSky` and legacy `wp=DarkSky` call `RequestAppleDarkSky`.
- **Endpoint template** (`IB.WatchCluster.ServiceHost/appsettings.json:26`):
  `https://weatherkit.apple.com/api/v1/weather/en-UK/{0}/{1}?dataSets=currentWeather,forecastHourly,forecastDaily&timezone={2}`
  Formats `lat`, `lon` with `CultureInfo.InvariantCulture` and URL-escapes the IANA timezone (`WeatherService.cs:119-124`).
- **Field mapping** (`WeatherService.cs:79-160`, tested in `AppleWeatherKitTest.cs`):
  - `currentWeather`: deserializes `temperature` (°C), `humidity` (0..1), `pressure` (mbar/hPa), `windSpeed` (km/h in WeatherKit per [CurrentWeatherData](https://developer.apple.com/documentation/weatherkitrestapi/currentweather/currentweatherdata), converted to m/s via `* 0.277778` at `WeatherService.cs:157`).
  - `icon`: maps `conditionCode` (or `conditionCode` + `"1"`/`"0"` from `daylight`) through a 40-entry dictionary to DarkSky icon names (`WeatherService.cs:79-115,146-151`).
    - **Quirks to handle in Go**: (1) `WeatherService.cs:83` maps `"Haze1"` to `"fog"` but omits `"Haze0"`, producing a null icon at night. (2) Apple marks `currentWeather.daylight` as optional (`required: false` in [CurrentWeatherData](https://developer.apple.com/documentation/weatherkitrestapi/currentweather/currentweatherdata)), whereas `WeatherService.cs:147` reads it unconditionally and throws if omitted.
  - `forecastHourly`: read only for `hours[0].precipitationChance` (`WeatherService.cs:152-154`).
  - `forecastDaily`: read for **Daily High Temperature** (`days[0].temperatureMax`) and **Daily Low Temperature** (`days[0].temperatureMin`) (`WeatherService.cs:155-156,182-203`). If timezone lookup fails, `watch-cluster` passes `timezone=UTC` (required by Apple) and skips `ReadDailyHighLow`, leaving both fields `null`.
  - **Payload trim opportunity**: `watch-cluster` omits `hourlyEnd` and `dailyEnd`, so Apple returns 24 hours of hourly forecast and 10 days of daily forecast ([GET /api/v1/weather](https://developer.apple.com/documentation/weatherkitrestapi/get-api-v1-weather-_language_-_latitude_-_longitude_)). Passing `hourlyEnd` (+2h) and `dailyEnd` (+2d) shrinks response JSON without changing billing.

### Authentication: Apple spec vs `watch-cluster`

- **Official Apple spec** ([Request authentication for WeatherKit REST API](https://developer.apple.com/documentation/weatherkitrestapi/request-authentication-for-weatherkit-rest-api), [Create a services identifier and private key](https://developer.apple.com/help/account/capabilities/create-a-services-identifier-and-private-key-for-weatherkit/)):
  - Requires an active Apple Developer Program membership ($99/year; [Apple Developer Program](https://developer.apple.com/programs/)).
  - Every request passes `Authorization: Bearer <JWT>` signed with **ES256** (ECDSA P-256 + SHA-256) using the downloaded `.p8` WeatherKit private key.
  - **JWT header**: `alg: "ES256"`, `kid: "<10-char Key ID>"`, `id: "<10-char Team ID>.<Service ID>"`.
  - **JWT payload** (Apple notes: *"Ensure that the token contains only the claims listed below"*): `iss` (10-char Team ID), `iat` (Unix seconds UTC), `exp` (Unix seconds UTC), `sub` (registered Service ID, e.g. `com.example.weatherkit-client`).
  - **TTL and key rotation**: Apple's WeatherKit auth doc does not enforce a short hard max `exp` (its own example spans ~649 days) and advises balancing shorter lifetimes for security against signing overhead. The `.p8` private key itself does not expire; rotation means creating a new key in Apple Developer, deploying it, and revoking the old key.
- **How `watch-cluster` does it**: `WeatherService.cs:128` sends a static pre-signed JWT loaded from `WeatherConfiguration__AppleDarkSkyKey` (`deploy/argo-watchface/base/deployment-weather.yaml:40-44`). It has no JWT signing code, so every token expiration requires manual minting and secret rotation or WeatherKit silently fails with HTTP `401`.
- **Recommended approach for `wf-proxy`**: Mount the `.p8` key plus `Team ID`, `Key ID`, and `Service ID` and mint ES256 JWTs in-process with Go's stdlib (`crypto/ecdsa`, `crypto/sha256`, `crypto/x509`, ~40 lines, zero JWT dependency). Cache each signed JWT for e.g. 50 minutes (with `exp = iat + 3600`) and refresh automatically.

### Offline timezone lookup (Go equivalent of .NET `GeoTimeZone`)

- `watch-cluster` uses `GeoTimeZone` v7.0.0 (`IB.WatchCluster.ServiceHost.csproj:16`, `WeatherService.cs:166-177`), which embeds IANA polygon data from [evansiroky/timezone-boundary-builder](https://github.com/evansiroky/timezone-boundary-builder) (MIT code, ODbL data; [GeoTimeZone README](https://github.com/mattjohnsonpint/GeoTimeZone)).
- **Recommended Go equivalent**: [`github.com/ringsaturn/tzf/v2`](https://github.com/ringsaturn/tzf) (MIT code, ODbL data from the same `timezone-boundary-builder` `2026c` dataset with 444 IANA zones including ocean `Etc/GMT*` zones, protobuf-free in v2, concurrent-safe, `go:embed`ed for scratch/distroless containers):
  - `tzf.NewEmbeddedFinder()`: **~30 KB heap + 4.18 MB rodata**, opens in **2.4 ms**, 333 ns median lookup (1.2 µs near borders), max border displacement ~111 m. Best fit for small stateless replicas.
  - `tzf.NewDefaultFinder()`: 12.8 MiB heap + 10.18 MB rodata, opens in 7.7 to 28 ms, 208 ns median lookup, same ~111 m accuracy.
  - `tzf.NewFullFinder()`: 146.7 MiB heap, exact boundaries (unnecessary for daily temperature rollups).
  - **Parameter order gotcha**: `tzf.GetTimezoneName(lng, lat)` takes **longitude first, latitude second**, opposite of .NET `TimeZoneLookup.GetTimeZone(lat, lon)`.

### Pricing, quotas, and workload math

- **Pricing** ([Get started with WeatherKit](https://developer.apple.com/weatherkit/get-started/)):
  - **500,000 API calls/month**: included with Apple Developer Program membership ($99/year).
  - **1,000,000 calls/month**: $49.99/month.
  - **2,000,000 calls/month**: $99.99/month.
  - Unused calls do not roll over. Combining `currentWeather,forecastHourly,forecastDaily` via the comma-delimited `dataSets` query parameter makes a single HTTP call ([GET /api/v1/weather](https://developer.apple.com/documentation/weatherkitrestapi/get-api-v1-weather-_language_-_latitude_-_longitude_)).
- **Caching and attribution**:
  - Every WeatherKit dataset inherits `ProductData.metadata.expireTime` ([ProductData](https://developer.apple.com/documentation/weatherkitrestapi/productdata), [Metadata](https://developer.apple.com/documentation/weatherkitrestapi/metadata)), giving an explicit validity window for short-TTL caching.
  - Apple does not document a fixed per-second/per-minute rate limit on the REST API, only the monthly call cap.
  - Attribution is mandatory wherever Apple Weather data is displayed: the Apple Weather mark plus legal link to [WeatherKit data sources](https://developer.apple.com/weatherkit/data-source-attribution/) ([Get started with WeatherKit](https://developer.apple.com/weatherkit/get-started/)).
- **Workload math (864k to 1.30M total req/month across 2 replicas)**:
  - **Uncached (current `watch-cluster`)**:
    - 50% WeatherKit share = **432k to 648k calls/month** (crosses 500k above ~23 req/min total).
    - 80% WeatherKit share = **691k to 1.04M calls/month** (exceeds 500k always; risks $99.99/mo tier).
    - 100% WeatherKit share = **864k to 1.30M calls/month** ($49.99 to $99.99/mo, 3x to 6x the entire $15/mo budget).
  - **Impact of a short spatial TTL cache**:
    - **Subtle catch with `RefreshInterval = 20` min and 2 round-robin replicas**: a single watch polling every 20 minutes hits the same replica only once every **~40 minutes**. A 10 or 15 minute per-replica cache TTL gives **0% hit rate for an isolated watch** on its own coordinate tile. Savings come only from (a) watches polling faster than 20 minutes (Garmin allows down to 5-minute background refreshes), (b) multiple watches sharing the same spatial cell, or (c) consistent LB routing / shared cache.
    - **Grid size matters**:
      - `0.01°` (~1.1 km): deduplicates dense neighborhoods and 5-minute pollers, minimal cross-watch sharing in suburban/rural areas.
      - `0.05°` (~5.5 km) or `0.1°` (~11 km): city-scale sharing. Weather conditions vary little across 5 to 11 km, so all watches in the same city share one cache entry per replica. Always compute the IANA timezone from the **original** coordinates and include `timezone` in the cache key `(provider, roundLat, roundLon, tz)` so rounding near a timezone border never shifts **Daily High Temperature** / **Daily Low Temperature** to the wrong day.
      - Example: 150 active `0.05°` cells with watches polling every 20 min. With a **15-minute TTL** and **2 round-robin replicas**, an active cell refreshes at most once every 15 to 20 min per replica (<= 8 calls/hr across both replicas if busy 24/7, typically 3 to 5 calls/hr with diurnal sleep), cutting a 1M/mo metro-clustered workload down to **~300k to 500k/mo**.
      - With **consistent hashing at the load balancer** (hashing by rounded tile so a given tile always hits 1 replica unless that replica is down), the 2x replica duplication disappears and effective cache volume doubles, cutting upstream weather calls by **up to 50% more** with zero shared cache infrastructure.

---

## 3. OpenWeatherMap Current Weather v2.5

### How `watch-cluster` calls and parses it

- **Routing**: selected when `wp=OpenWeather`, AND acts as the silent default when `wp` is missing or invalid (`Enum.TryParse` leaves `default(WeatherProvider) == OpenWeather`, `WeatherService.cs:35,44`, `WeatherProvider.cs:11`).
- **Endpoint template** (`IB.WatchCluster.ServiceHost/appsettings.json:28`):
  `https://api.openweathermap.org/data/2.5/weather?lat={0}&lon={1}&units=metric&appid={2}`
  (Minor bug in `WeatherService.cs:255`: omits `CultureInfo.InvariantCulture` on `lat`/`lon`, harmless on Linux containers and irrelevant in Go.)
- **Field mapping** (`WeatherService.cs:246-286`, tested in `OpenWeatherTest.cs`):
  - `main.temp` -> `temperature` (°C under `units=metric`).
  - `main.humidity / 100` -> `humidity` (0..1 fraction).
  - `main.pressure` -> `pressure` (hPa).
  - `wind.speed` -> `windSpeed` (m/s under `units=metric`).
  - `weather[0].icon` -> mapped via 18-entry map (`01d/n`, `02d/n`, `03d/n`, `04d/n`, `09d/n`, `10d/n`, `11d/n`, `13d/n`, `50d/n`; fallback `"clear-day"`).
  - `precipProbability` = `0`; **Daily High Temperature** (`temperatureHigh`) and **Daily Low Temperature** (`temperatureLow`) = `null`. OpenWeather's docs explicitly confirm that `main.temp_min` and `main.temp_max` in `/data/2.5/weather` are the spatial min/max currently observed across stations in large cities, not daily forecast highs/lows ([OpenWeather Current Weather docs](https://openweathermap.org/current)).

### Official limits, pricing, and terms

- **Endpoint**: `GET https://api.openweathermap.org/data/2.5/weather` remains active on the Free plan ([OpenWeather Current Weather docs](https://openweathermap.org/current)). Note that One Call 3.0/4.0 is a separate pay-as-you-go subscription (1,000 calls/day free, then $0.0015/call; [OpenWeather Pricing](https://openweathermap.org/price)).
- **Free plan ("Free for everyone")** ([OpenWeather Pricing](https://openweathermap.org/price)):
  - **60 API calls/minute** AND **1,000,000 calls/month**.
  - Fixed cap with no overage billing; exceeding limits returns HTTP `429` or temporarily restricts access ([OpenWeather FAQ](https://openweathermap.org/faq), [OpenWeather Guide](https://openweathermap.org/guide)).
  - **Paid step-up**: Startup plan is **$40/month** (600 calls/min, 10,000,000 calls/month; [OpenWeather Pricing](https://openweathermap.org/price)).
- **Licensing and caching**:
  - Commercial use is permitted under the **Open Database Licence (ODbL)** with mandatory visible attribution (`Weather data © OpenWeather`, link, and logo; [OpenWeather FAQ](https://openweathermap.org/faq), [OpenWeather Guide](https://openweathermap.org/guide)).
  - OpenWeather updates weather data every 10 minutes and explicitly recommends caching responses to avoid repeated requests ([OpenWeather Guide](https://openweathermap.org/guide)).

### Workload evaluation

- **Per-minute limit (60 calls/min)**: steady 20 to 30 req/min total sits at 33% to 50% of the cap even if 100% of watches used OpenWeather, leaving headroom in steady state. However, clock-aligned watch wakeups (e.g. `:00`, `:20`, `:40`) or post-deploy retry bursts can spike over 60/min without caching.
- **Monthly limit (1,000,000 calls/month)**:
  - At <=75% share uncached: 648k to 972k calls/month (tight at 30 req/min).
  - At 100% share uncached (e.g. if OpenWeather served as emergency fallback for WeatherKit): 864k to 1.30M calls/month, exceeding 1M/month above 23.1 req/min.
- **With the same spatial TTL cache (`0.05°` to `0.1°`, 10 to 15 min TTL)**: comfortably clears both the 60/min burst limit and the 1M/month cap.

---

## 4. Currency exchange: TwelveData, `exchangerate.host`, and fallbacks

### How `watch-cluster` works today

- **Short-circuit** (`IB.WatchCluster.ServiceHost/Services/CurrencyExchangeService.cs:41-45`): returns empty (`HasNotBeenRequested`) if `bc` or `tc` is missing or `bc == tc`.
- **Cache** (`CurrencyExchangeService.cs:15,47-62`): unbounded per-replica `MemoryCache`, keyed by `er-{bc}-{tc}` (case-sensitive, no inverse lookup so `EUR-USD` and `USD-EUR` are separate calls), **90-minute TTL**. Only caches when `StatusCode == Ok && ExchangeRate != 0`.
- **Primary (`TwelveData`)** (`TwelveData.cs:14-28`, `appsettings.json:36`):
  `GET https://api.twelvedata.com/exchange_rate?symbol={bc}/{tc}&apikey={key}`
  Reads root JSON `rate`. If `rate` is absent on HTTP 200, sets `ExchangeRate = 0` and `StatusCode = Ok`.
- **Fallback (`ExchangeHost`)** (`ExchangeHost.cs:14-34`, `appsettings.json:33`):
  `GET https://api.exchangerate.host/convert?from={bc}&to={tc}` (no API key). Reads `info.rate`.
- **Unused legacy code**: `CurrencyConverter` (`free.currconv.com`) is not registered in `Program.cs:105-111`, though `CurrencyConverterKey` is still marked `[Required]` (`CurrencyExchangeConfiguration.cs:14-15`) and mounted from Kubernetes secrets (`deployment-exchange.yaml:40-44`).
- **Polly circuit breaker + fallback (`CurrencyExchangeService.cs:86-120`)**:
  - Inner `CircuitBreakerAsync` wraps `TwelveData`: breaks after **2 consecutive failures** (`Exception`, `StatusCode == Error`, or `ExchangeRate == 0`) for **1 hour** (`durationOfBreak: TimeSpan.FromHours(1)`).
  - Outer `FallbackAsync` wraps the breaker and invokes `ExchangeHost` whenever `TwelveData` fails or the circuit is open.
  - **Severe flaw in existing breaker logic**: two requests for any bad/unsupported pair (typo, obsolete code like `RUR`, or missing symbol) return `StatusCode == Error` or `ExchangeRate == 0`, which trips the **global** circuit breaker for all currency pairs for 1 hour. Because `ExchangeHost` is now dead, 2 bad client requests break exchange rates for every user on that replica for an hour.

### Verification of `api.exchangerate.host` (broken)

- **Live probe** (`GET https://api.exchangerate.host/convert?from=EUR&to=USD`):
  Returns HTTP `401 Unauthorized`:
  ```json
  {
    "success": false,
    "error": {
      "code": 101,
      "type": "missing_access_key",
      "info": "You have not supplied an API Access Key. [Required format: access_key=YOUR_ACCESS_KEY]"
    }
  }
  ```
- **Current ownership & pricing** ([exchangerate.host](https://exchangerate.host/), [exchangerate.host Pricing](https://exchangerate.host/pricing)):
  - Now operated by **APILayer**.
  - **Free plan**: requires an API key, capped at **100 requests/month**, daily updates, **non-commercial use only**, and excludes Currency Conversion (`/convert`) and Source Currency Switching.
  - **Basic plan**: **$14.99/month** for 10,000 requests/month (plus $0.005996/request overage fees), hourly updates, commercial use, `/convert` included.
- **Conclusion**: `watch-cluster`'s keyless `ExchangeHost` fallback is completely non-functional. Drop it in `wf-proxy`.

### TwelveData official limits, pricing, and workload math

- **Endpoint**: `GET https://api.twelvedata.com/exchange_rate?symbol={BASE}/{QUOTE}&apikey={KEY}` (also supports `Authorization: apikey {KEY}` header). Costs **1 API credit per symbol** ([Exchange rate docs](https://twelvedata.com/docs/llms/currencies/exchange-rate.md), [Introduction](https://twelvedata.com/docs/llms/introduction.md)).
- **Error & rate-limit behavior**: returns JSON `{"code": 429, "message": "...", "status": "error"}` and HTTP error status codes (`400`, `401`, `403`, `404`, `429`, `500`), plus `api-credits-used` and `api-credits-left` response headers ([Introduction](https://twelvedata.com/docs/llms/introduction.md), [Credits support doc](https://support.twelvedata.com/en/articles/5615854-credits), [Control over API usage](https://support.twelvedata.com/en/articles/5713553-control-over-api-usage)).
- **Quotas and pricing** ([Individual Pricing](https://twelvedata.com/pricing), [Business Pricing](https://twelvedata.com/pricing-business.md)):
  - **Basic (free)**: **8 API credits/minute** (resets at top of each minute) and **800 API credits/day** (resets at 00:00 UTC).
  - **Grow (Individual)**: from **$29/month** (55 credits/min, no daily limit).
  - **Venture (Business)**: from **$149/month** (610 credits/min, no daily limit).
- **Licensing constraint**: TwelveData explicitly states that Basic and all Individual plans (Grow/Pro/Ultra) are licensed only for personal or internal use (*"the data stays with you or your own company or institution and is not shown to anyone outside it. Basic is not licensed for commercial use."*). Showing rates to external app users requires a Business plan starting at $149/month ([Individual Pricing](https://twelvedata.com/pricing), [Business Pricing](https://twelvedata.com/pricing-business.md)).
- **Quota math on 2 stateless replicas (90-minute per-pair cache)**:
  - Each active currency pair refreshes up to `24h / 1.5h = 16 times/day` per replica, or **32 calls/day across 2 replicas**.
  - **800 calls/day ceiling**: hit at just **25 distinct active pairs** (`25 * 32 = 800`), before counting inverse pairs (`EUR/USD` + `USD/EUR` count as 2 pairs in `watch-cluster`), restarts, or invalid-pair misses.
  - **8 calls/min ceiling**: shared across both replicas under one API key. Any rolling deploy or cold restart where >8 distinct pairs arrive in the first minute triggers HTTP `429`.

### Reliable free and cheap FX alternatives

Instead of querying per `(bc, tc)` pair (`O(pairs)` calls), fetching one **base-currency rate table** (e.g. `base=USD`) and deriving every pair via cross-rate `rates[tc] / rates[bc]` reduces upstream calls to **O(1)**: 1 call per cache TTL per replica, completely eliminating per-pair quota scaling, inverse-pair duplication, and invalid-pair upstream misses. Cross-rate derivation introduces negligible rounding drift (<0.05%) for a watch face.

| Provider | Endpoint (live-verified) | Coverage | Update cadence | Free quota | Paid tier | Auth & license / caching |
| --- | --- | --- | --- | --- | --- | --- |
| **Frankfurter v2** ([frankfurter.dev](https://frankfurter.dev/)) | `GET https://api.frankfurter.dev/v2/rates?base=usd` (bulk) or `/v2/rate/eur/usd` | **219 currencies** + 39 assets (fiat, metals `XAU`/`XAG`, major CME-referenced crypto like `BTC`/`ETH`/`SOL`/`XRP`/`USDT`) from 133 central banks | Reference rates updated throughout the day as sources publish | **No daily or monthly quota** (abuse rate limit only) | **$0** (MIT open source, self-hostable via Docker) | **No API key**. Free for commercial use (blended rates); caching explicitly encouraged; no mandatory attribution ([FAQ](https://frankfurter.dev/), [License](https://frankfurter.dev/license/)). No public SLA unless self-hosted. |
| **ExchangeRate-API** ([exchangerate-api.com](https://www.exchangerate-api.com/docs/free)) | Open: `GET https://open.er-api.com/v6/latest/USD`<br>Standard: `GET https://v6.exchangerate-api.com/v6/{KEY}/latest/USD` | **165 ISO 4217 fiat currencies** (excludes `KPW` and crypto; [Supported Currencies](https://www.exchangerate-api.com/docs/supported-currencies)) | Open & Free: once/24h<br>Pro: every 60 min | Open: keyless, safe at 1 req/hr (20m cooldown on 429)<br>Free: 1,500 req/mo | **Pro**: **$10/mo** (30k req/mo, hourly) | Commercial use allowed; caching permitted; Open tier requires attribution link. **Caveat**: [Terms](https://www.exchangerate-api.com/terms) prohibit using data in a service offering programmatic FX access (worth confirming fit vs Frankfurter for a public watch endpoint). |
| **Open Exchange Rates** ([openexchangerates.org](https://openexchangerates.org/signup)) | `GET https://openexchangerates.org/api/latest.json?app_id={KEY}` | 200+ currencies (USD base on Free) | Hourly | **1,000 req/mo** ([Free Plan](https://openexchangerates.org/signup/free)) | **Developer**: **$12/mo** (10k req/mo, hourly, any base) | API key required. At 90m TTL on 2 replicas, bulk `latest.json` uses 32 calls/day (~960/mo, tight); 2h TTL uses 24/day (~720/mo, safe). |

**Recommendation for FX**:
- **Primary candidate**: **Frankfurter v2** bulk `GET https://api.frankfurter.dev/v2/rates?base=usd` cached for **60 to 90 minutes** per replica (32 to 48 calls/day total across 2 replicas, covers 219 fiat currencies plus metals and major crypto, zero API key, zero commercial licensing risk, MIT self-hostable if needed).
- **Fallback candidate**: **ExchangeRate-API Open Access** (`GET https://open.er-api.com/v6/latest/USD`, cached 60 min to 24h) or **Open Exchange Rates Free** (`latest.json`, cached 2h, hourly updates).
- **If keeping TwelveData as primary** (only needed if watches require live intraday spot quotes or obscure crypto pairs absent from Frankfurter):
  1. Replace `ExchangeHost` fallback with **Frankfurter v2**.
  2. Normalize currency codes to uppercase and satisfy `B/A` as `1 / rate(A/B)` from cache.
  3. Add singleflight per pair to prevent concurrent misses burning the 8/min cap.
  4. Never trip the circuit breaker on client/symbol errors (`400`/`404` or missing `rate`); trip only on `429`/`5xx`/network failures, and use a short cooldown (e.g. 60 seconds for per-minute `429` resets, or fallback until 00:00 UTC on daily exhaustion) instead of 1 hour.
  5. Note the TwelveData Basic commercial/public-display licensing restriction before deciding in ticket #5.

---

## 5. Cross-cutting caching and 2-replica mechanics

Running 2 stateless replicas without a shared cache introduces three operational effects directly visible in the quota math:

1. **2x cold-cache multiplier**: every cache entry (rounded Geoapify tile, weather tile, FX rate table) is fetched once per replica. For Geoapify (~150 to 400 calls/day) and bulk FX (32 to 48 calls/day), 2x is negligible. For WeatherKit (500k calls/month cap), 2x matters.
2. **Round-robin splits periodic polls**: a watch polling every 20 minutes hits Replica A at `t=0`, Replica B at `t=20`, Replica A at `t=40`. Per-replica TTLs shorter than 40 minutes will miss on every poll from a lone watch. Two simple ways to avoid a shared Redis/Valkey dependency while keeping ~$15/month cost:
   - **Coarser weather grid (`0.05°` or `0.1°`) + 15 to 20 min TTL**: shares entries across nearby watches in the same city.
   - **Consistent routing at the reverse proxy** (or primary + passive standby for zero-downtime deploys): keeps one watch/tile on one replica in steady state, halving upstream calls across all three subsystems.
3. **Singleflight + bounded LRU**: `watch-cluster` uses unbounded `MemoryCache` instances (`GeoapifyService.cs:20`, `CurrencyExchangeService.cs:15`) with no in-flight coalescing. `wf-proxy` should bound every in-memory cache (fixed entry cap / LRU) and wrap upstream fetches in `singleflight.Group` so concurrent misses on a cold replica collapse to 1 upstream call.

---

## 6. Inputs and gotchas for grilling ticket #5

Concrete items to resolve when designing upstream resilience, caching, and configuration in issue #5:

1. **Weather caching strategy**: choose grid precision (`0.05°` ~5.5 km vs `0.1°` ~11 km), TTL (10, 15, or 20 min, capped by WeatherKit's `metadata.expireTime`), and whether the load balancer uses consistent hashing or round-robin. Confirm current Apple WeatherKit vs OpenWeather traffic split from live metrics/logs if available, because >50% WeatherKit share uncached breaks 500k/month.
2. **Apple WeatherKit auth migration**: switch from static pre-signed bearer JWT (`APPLE_DARK_SKY_KEY`) to in-process ES256 JWT signing from the `.p8` key + Team ID + Key ID + Service ID. Also fix the `Haze0` icon gap and optional `daylight` field guard from `WeatherService.cs`.
3. **Geoapify cache key**: drop `Device ID`, round coordinates to `0.01°` (~1.1 km) or `0.001°` (~111 m), bump TTL to 7 days with bounded LRU. Decide whether to keep `watch-cluster`'s trailing-comma quirk when `country` is empty or normalize it cleanly.
4. **FX provider choice**: replace broken `exchangerate.host` immediately. Decide whether to switch primary to **Frankfurter v2** bulk USD table (zero key, zero quota, commercial-safe, covers 219 currencies + major crypto) with ExchangeRate-API / Open Exchange Rates as fallback, or keep TwelveData as primary despite Basic's 8/min + 800/day limits and non-commercial terms.
5. **Circuit breaker scoping**: if keeping a primary + fallback FX chain, only trip the breaker on transport errors, `429`, and `5xx` (never `400`/`404`/unknown pair), and replace the 1-hour break with a minute-scale cooldown aligned to upstream reset windows.
6. **Timeouts & partial failure**: `watch-cluster`'s `CollectorHandler.cs:21` enforces a 15-second overall collect window with no per-upstream timeout on `HttpClient` (defaults to 100s!). `wf-proxy` should set explicit per-upstream timeouts (e.g. 3 to 5s) so one slow provider degrades only its own JSON block instead of hanging the watch response.
