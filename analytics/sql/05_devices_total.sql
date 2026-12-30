SELECT
  COALESCE(device_name, 'nil') AS device_name,
  COUNT(DISTINCT device_id) AS devices
FROM events
GROUP BY 1
ORDER BY devices DESC, device_name ASC;
