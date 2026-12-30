SELECT
  country_code,
  country_name,
  COUNT(DISTINCT device_id) AS devices
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
  AND (country_code IS NOT NULL OR country_name IS NOT NULL)
GROUP BY country_code, country_name
ORDER BY devices DESC, country_code ASC;
