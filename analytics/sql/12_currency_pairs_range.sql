SELECT
  UPPER(TRIM(base_currency)) || '/' || UPPER(TRIM(target_currency)) AS pair,
  COUNT(DISTINCT device_id) AS devices,
  COUNT(*) AS requests
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
  AND NULLIF(TRIM(base_currency), '') IS NOT NULL
  AND NULLIF(TRIM(target_currency), '') IS NOT NULL
GROUP BY 1
ORDER BY devices DESC, requests DESC, pair ASC;
