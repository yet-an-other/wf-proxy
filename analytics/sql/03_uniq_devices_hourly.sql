SELECT
  date_trunc('hour', request_time::TIMESTAMP) AS hour_utc,
  COUNT(DISTINCT device_id) AS devices
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
  AND date_trunc('hour', request_time::TIMESTAMP) < date_trunc('hour', CURRENT_TIMESTAMP::TIMESTAMP)
GROUP BY hour_utc
ORDER BY hour_utc ASC;
