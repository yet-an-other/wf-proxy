SELECT
  dt,
  COUNT(DISTINCT app_device) FILTER (WHERE dt = first_seen_date) AS "New",
  COUNT(DISTINCT app_device) FILTER (WHERE dt > first_seen_date) AS "Old",
  COUNT(DISTINCT app_device) AS "Total"
FROM app_device_days
WHERE dt >= CURRENT_DATE - INTERVAL 30 DAY
  AND dt < CURRENT_DATE
GROUP BY dt
ORDER BY dt ASC;
