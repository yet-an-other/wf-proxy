SELECT
  request_time::DATE AS dt,
  COUNT(*) AS requests,
  COUNT(DISTINCT device_id) AS devices,
  COUNT(*) FILTER (WHERE http_status >= 500) AS errors_5xx,
  CAST(ROUND(quantile_cont(duration_ms, 0.50) FILTER (WHERE duration_ms IS NOT NULL)) AS BIGINT) AS p50_ms,
  CAST(ROUND(quantile_cont(duration_ms, 0.95) FILTER (WHERE duration_ms IS NOT NULL)) AS BIGINT) AS p95_ms
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
GROUP BY 1
ORDER BY 1 ASC;
