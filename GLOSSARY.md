# wf-proxy

Stateless proxy for Garmin watch faces: given a watch's coordinates and settings, it fetches weather, location, and exchange-rate data from external providers and records usage for analysis.

## Watch

**Device ID**:
The identifier a watch reports for one app on one device, stable across reinstalls. It tells watches apart but does not prove who is calling. Some watches cannot supply one and report a shared placeholder instead.
_Avoid_: API key, credential, user ID

**App Name**:
The short identifier of the watch face app making a request (e.g. `twf`), used to tell watch face apps apart in **Watch Usage Events**. Absent on older watch faces that do not report one.
_Avoid_: Client name, product ID, app ID

## Location

**Location**:
The named place a watch is at, resolved from its coordinates by reverse geocoding.
_Avoid_: City info, geolocation

**Location Display Name**:
The single human-readable string for a **Location**, "locality, country" (e.g. "Berlin, Germany"). Kept for existing watch faces; new consumers should use the separate parts.
_Avoid_: City name (it is not just the city)

**Locality**:
The most specific named place of a **Location** below country level: a city where there is one, otherwise a town, village, suburb, county, or state (e.g. "Berlin", "Bavaria").
_Avoid_: City (it is not always a city)

**Country Name**:
The full name of the country a **Location** is in (e.g. "Germany"), the same text that appears in the **Location Display Name**.
_Avoid_: Region, country region

**Country Code**:
The ISO 3166-1 alpha-3 code of the country a **Location** is in, uppercase (e.g. "DEU"). Empty when the place has no officially assigned code.
_Avoid_: ISO code, country ISO, 2-letter code

## Weather

**Daily High Temperature**:
The highest temperature forecast for the current local calendar day at the watch's position (midnight to midnight), including hours already past, in Celsius. Absent when the weather provider cannot supply it.
_Avoid_: Max temp, temp_max (OpenWeather's temp_max is a spatial spread of current readings, not a daily high)

**Daily Low Temperature**:
The lowest temperature forecast for the current local calendar day at the watch's position (midnight to midnight), including hours already past, in Celsius. Absent when the weather provider cannot supply it.
_Avoid_: Min temp, temp_min

## Telemetry

**Watch Usage Event**:
A single record of a watchface request and its outcome: **App Name**, **Device ID**, device model, software versions, coordinates, resolved **Location**, and weather or exchange values returned. Used for product analytics.
_Avoid_: Telemetry (ambiguous on its own), audit log, metric

**Service Telemetry**:
Operational measurements, logs, and traces produced by the proxy itself: request volume, latency, upstream errors, cache hits, and rate-limit rejections. Used to monitor service health.
_Avoid_: Telemetry (ambiguous on its own), usage data, analytics
