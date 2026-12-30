WITH normalized AS (
  SELECT
    device_id,
    COALESCE(app_name, 'ya-watchface') AS app,
    request_time::DATE AS dt
  FROM events
),
first_seen AS (
  SELECT
    device_id,
    app,
    MIN(dt) AS first_seen_date
  FROM normalized
  GROUP BY device_id, app
)
SELECT
  n.dt,
  COUNT(DISTINCT CASE WHEN n.dt = f.first_seen_date THEN (n.device_id, n.app) END) AS "New",
  COUNT(DISTINCT CASE WHEN n.dt > f.first_seen_date THEN (n.device_id, n.app) END) AS "Old",
  COUNT(DISTINCT (n.device_id, n.app)) AS "Total"
FROM normalized n
JOIN first_seen f
  ON n.device_id = f.device_id
 AND n.app = f.app
WHERE n.dt >= CURRENT_DATE - INTERVAL 30 DAY
  AND n.dt < CURRENT_DATE
GROUP BY n.dt
ORDER BY n.dt ASC;
