SELECT
  location_display_name,
  country_code,
  COUNT(DISTINCT device_id) AS devices,
  ROUND(AVG(lat), 4) AS avg_lat,
  ROUND(AVG(lon), 4) AS avg_lon
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
  AND location_display_name IS NOT NULL
GROUP BY location_display_name, country_code
ORDER BY devices DESC, location_display_name ASC;
