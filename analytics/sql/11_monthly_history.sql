WITH normalized AS (
  SELECT
    device_id,
    COALESCE(app_name, 'ya-watchface') AS app,
    date_trunc('month', request_time::TIMESTAMP)::DATE AS month_utc
  FROM events
),
first_seen AS (
  SELECT
    device_id,
    app,
    MIN(month_utc) AS first_seen_month
  FROM normalized
  GROUP BY device_id, app
)
SELECT
  strftime(n.month_utc, '%Y-%m') AS month_utc,
  COUNT(DISTINCT CASE WHEN n.month_utc = f.first_seen_month THEN (n.device_id, n.app) END) AS "New",
  COUNT(DISTINCT CASE WHEN n.month_utc > f.first_seen_month THEN (n.device_id, n.app) END) AS "Old",
  COUNT(DISTINCT (n.device_id, n.app)) AS "Total",
  COUNT(*) AS requests
FROM normalized n
JOIN first_seen f
  ON n.device_id = f.device_id
 AND n.app = f.app
GROUP BY n.month_utc
ORDER BY n.month_utc ASC;
