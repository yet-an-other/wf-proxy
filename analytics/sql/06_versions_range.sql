SELECT
  COALESCE(face_version, 'nil') AS face_version,
  COUNT(DISTINCT device_id) AS devices
FROM events
WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)
GROUP BY 1
ORDER BY devices DESC, face_version ASC;
