SELECT
  COALESCE(device_name, 'nil') AS device_name,
  COUNT(DISTINCT device_id) AS devices
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
GROUP BY 1
ORDER BY devices DESC, device_name ASC;
