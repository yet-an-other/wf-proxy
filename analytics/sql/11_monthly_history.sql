WITH monthly AS (
  SELECT
    date_trunc('month', dt) AS month_start,
    date_trunc('month', first_seen_date) AS first_seen_month,
    app_device,
    requests
  FROM app_device_days
)
SELECT
  strftime(month_start, '%Y-%m') AS month_utc,
  COUNT(DISTINCT app_device) FILTER (WHERE month_start = first_seen_month) AS "New",
  COUNT(DISTINCT app_device) FILTER (WHERE month_start > first_seen_month) AS "Old",
  COUNT(DISTINCT app_device) AS "Total",
  SUM(requests) AS requests
FROM monthly
GROUP BY month_start
ORDER BY month_start ASC;
