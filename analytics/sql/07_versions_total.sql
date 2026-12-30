SELECT
  COALESCE(face_version, 'nil') AS face_version,
  COUNT(DISTINCT device_id) AS devices
FROM events
GROUP BY 1
ORDER BY devices DESC, face_version ASC;
