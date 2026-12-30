WITH scoped AS (
  SELECT
    device_id,
    COALESCE(app_name, 'ya-watchface') AS app,
    COALESCE(weather_provider, 'none') AS weather_provider,
    COALESCE(exchange_provider, 'none') AS exchange_provider,
    location_source,
    weather_source,
    exchange_source,
    request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params) AS in_range
  FROM events
)
SELECT
  section,
  app,
  label,
  COUNT(*) FILTER (WHERE in_range) AS range_requests,
  COUNT(DISTINCT device_id) FILTER (WHERE in_range) AS range_devices,
  COUNT(DISTINCT device_id) AS total_devices
FROM (
  SELECT 'app' AS section, app, app AS label, device_id, in_range FROM scoped
  UNION ALL
  SELECT 'weather_provider', app, weather_provider, device_id, in_range FROM scoped
  UNION ALL
  SELECT 'exchange_provider', app, exchange_provider, device_id, in_range FROM scoped
  UNION ALL
  SELECT 'location_source', app, location_source, device_id, in_range FROM scoped
  UNION ALL
  SELECT 'weather_source', app, weather_source, device_id, in_range FROM scoped
  UNION ALL
  SELECT 'exchange_source', app, exchange_source, device_id, in_range FROM scoped
)
GROUP BY section, app, label
ORDER BY section ASC, app ASC, range_requests DESC, total_devices DESC, label ASC;
