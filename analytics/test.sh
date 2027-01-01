#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
compact_sh="${script_dir}/compact.sh"
report_sh="${script_dir}/report.sh"

tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/wf-proxy-analytics-test.XXXXXX")"
cleanup() {
  rm -rf "$tmp_dir"
}
trap cleanup EXIT INT TERM

passed=0
pass() {
  echo "PASS: $1"
  passed=$((passed + 1))
}

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

assert_contains() {
  local haystack="$1"
  local needle="$2"
  local msg="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    echo "expected to find: $needle" >&2
    echo "actual output:" >&2
    echo "$haystack" >&2
    fail "$msg"
  fi
}

assert_not_contains() {
  local haystack="$1"
  local needle="$2"
  local msg="$3"
  if [[ "$haystack" == *"$needle"* ]]; then
    echo "expected NOT to find: $needle" >&2
    echo "actual output:" >&2
    echo "$haystack" >&2
    fail "$msg"
  fi
}

make_event_json() {
  local req_id="$1"
  local req_time="$2"
  local device_id="$3"
  local app_name_json="$4"
  printf '{"request_id":"%s","request_time":"%s","device_id":"%s","app_name":%s,"device_name":"fenix7","face_version":"1.2.3","framework_version":"4.0","ciq_version":"4.2.4","lat":52.52,"lon":13.4,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":"OpenWeather","weather_provider":"OpenWeather","icon":"clear-day","temperature":12.5,"temperature_high":null,"temperature_low":null,"wind_speed":3.2,"precip_probability":null,"humidity":0.6,"pressure":1015.0,"base_currency":"USD","target_currency":"EUR","exchange_rate":0.92,"exchange_provider":"TwelveData","http_status":200,"duration_ms":42,"location_source":"cache","weather_source":"remote","exchange_source":"cache"}\n' \
    "$req_id" "$req_time" "$device_id" "$app_name_json"
}

write_gz_fixture() {
  local path="$1"
  shift
  mkdir -p "$(dirname "$path")"
  printf '%s\n' "$@" | gzip -c > "$path"
}

# Create a fake duckdb binary that records arguments and SQL, and optionally simulates COPY/COUNT.
fake_bin="${tmp_dir}/fake-bin"
mkdir -p "$fake_bin"

cat > "${fake_bin}/duckdb" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
log_file="${FAKE_DUCKDB_LOG:?}"
printf 'ARGS: %s\n' "$*" >> "$log_file"
sql=""
for ((i=1; i<=$#; i++)); do
  if [[ "${!i}" == "-c" ]]; then
    j=$((i + 1))
    sql="${!j}"
    break
  fi
done
if [[ -z "$sql" ]]; then
  sql="$(cat)"
fi
printf 'SQL_BEGIN\n%s\nSQL_END\n' "$sql" >> "$log_file"

if [[ "$sql" == *"COPY ("* ]]; then
  # Extract local destination path if present and touch a placeholder parquet file.
  if [[ "$sql" =~ TO\ \'([^\']+events\.parquet)\' ]]; then
    dest="${BASH_REMATCH[1]}"
    if [[ "$dest" != s3://* ]]; then
      mkdir -p "$(dirname "$dest")"
      printf 'PAR1' > "$dest"
    fi
  fi
fi

if [[ "$sql" == *"AS raw_count"* ]]; then
  printf '%s\n' "${FAKE_VERIFY_COUNTS:-3|3}"
  exit 0
fi

printf '%s\n' "${FAKE_REPORT_OUTPUT:-ok}"
EOF
chmod +x "${fake_bin}/duckdb"

cat > "${fake_bin}/aws" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
log_file="${FAKE_AWS_LOG:?}"
printf 'AWS (profile=%s): %s\n' "${AWS_PROFILE:-}" "$*" >> "$log_file"
if [[ "${1:-}" == "configure" && "${2:-}" == "list-profiles" ]]; then
  printf '%s\n' "${FAKE_AWS_PROFILES:-wf-proxy-events}"
  exit 0
fi
if [[ "${1:-}" == "configure" && "${2:-}" == "export-credentials" ]]; then
  printf 'AWS_ACCESS_KEY_ID=AKIAFAKEKEY\nAWS_SECRET_ACCESS_KEY=FAKESECRET\n'
  exit 0
fi
if [[ "${1:-}" == "s3api" && "${2:-}" == "list-objects-v2" ]]; then
  if [[ "${FAKE_S3_FAIL:-false}" == "true" ]]; then
    echo "aws: [ERROR]: AccessDenied" >&2
    exit 254
  fi
  prefix=""
  for ((i=1; i<=$#; i++)); do
    if [[ "${!i}" == "--prefix" ]]; then
      j=$((i + 1))
      prefix="${!j}"
      break
    fi
  done
  if [[ "$prefix" == "raw/" ]]; then
    printf '%s\n' "${FAKE_S3_RAW_PREFIXES:-None}"
  elif [[ "$prefix" == "daily/" ]]; then
    printf '%s\n' "${FAKE_S3_DAILY_PREFIXES:-None}"
  elif [[ "$prefix" == raw/dt=*/ ]]; then
    printf '%sa.ndjson.gz\t%sb.ndjson.gz\t%sother.txt\n' "$prefix" "$prefix" "$prefix"
  fi
  exit 0
fi
case "$1 $2" in
  "s3api head-object") echo '"previous"'; exit 0 ;;
  "s3api put-object") exit "${FAKE_PUT_EXIT:-0}" ;;
  "s3api delete-objects") echo 0; exit 0 ;;
esac
echo "unexpected aws call: $*" >&2
exit 1
EOF
chmod +x "${fake_bin}/aws"

query_sql="${tmp_dir}/query.sql"
cat > "$query_sql" <<'EOF'
SELECT COUNT(*) AS cnt FROM events;
EOF

today_utc="$(date -u +%Y-%m-%d)"

# ---------------------------------------------------------------------------
# 1. Offline contract tests (always run, no DuckDB CLI required)
# ---------------------------------------------------------------------------

# 1a. report.sh with empty daily/ (day-one raw/ only)
data_1a="${tmp_dir}/data_1a"
write_gz_fixture "${data_1a}/raw/dt=2025-01-01/1000-a-1.ndjson.gz" \
  "$(make_event_json "r1" "2025-01-01T10:00:00.000Z" "dev1" "null")"

log_1a="${tmp_dir}/log_1a.txt"
FAKE_DUCKDB_LOG="$log_1a" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$report_sh" "$query_sql" --local-dir "$data_1a" >/dev/null

sql_1a="$(cat "$log_1a")"
assert_contains "$sql_1a" "read_json_auto(['${data_1a}/raw/dt=2025-01-01/*.ndjson.gz']" "empty daily/ should read raw/"
assert_not_contains "$sql_1a" "read_parquet" "empty daily/ must not glob daily/"
assert_not_contains "$sql_1a" "CREATE SECRET" "local mode must not emit S3 secret"
pass "report.sh empty daily/ skips daily glob"

# 1b. report.sh with empty daily/ AND empty raw/ (brand-new bucket)
data_1b="${tmp_dir}/data_1b"
mkdir -p "$data_1b"
log_1b="${tmp_dir}/log_1b.txt"
FAKE_DUCKDB_LOG="$log_1b" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$report_sh" "$query_sql" --local-dir "$data_1b" >/dev/null

sql_1b="$(cat "$log_1b")"
assert_contains "$sql_1b" "WHERE FALSE" "empty bucket should use empty typed fallback view"
assert_contains "$sql_1b" "CAST(NULL AS TIMESTAMP) AS request_time" "empty bucket view must type request_time as TIMESTAMP"
assert_not_contains "$sql_1b" "read_parquet" "empty bucket must not glob daily/"
assert_not_contains "$sql_1b" "read_json_auto" "empty bucket must not glob raw/"
pass "report.sh empty bucket uses typed empty view"

# 1c. report.sh mixed daily/ + raw/ deduplication
data_1c="${tmp_dir}/data_1c"
mkdir -p "${data_1c}/daily/dt=2025-01-01" "${data_1c}/daily/dt=2025-01-02"
printf 'PAR1' > "${data_1c}/daily/dt=2025-01-01/events.parquet"
printf 'PAR1' > "${data_1c}/daily/dt=2025-01-02/events.parquet"
write_gz_fixture "${data_1c}/raw/dt=2025-01-01/dup.ndjson.gz" \
  "$(make_event_json "r1" "2025-01-01T10:00:00.000Z" "dev1" "null")"
write_gz_fixture "${data_1c}/raw/dt=2025-01-03/new.ndjson.gz" \
  "$(make_event_json "r2" "2025-01-03T10:00:00.000Z" "dev2" '"twf"')"

log_1c="${tmp_dir}/log_1c.txt"
FAKE_DUCKDB_LOG="$log_1c" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$report_sh" "$query_sql" --local-dir "$data_1c" --from 2025-01-01 --to 2025-01-03 --app twf --csv >/dev/null

sql_1c="$(cat "$log_1c")"
assert_contains "$sql_1c" "ARGS: -batch -csv" "--csv should pass -csv to duckdb"
assert_contains "$sql_1c" "read_parquet('${data_1c}/daily/dt=*/events.parquet'" "mixed mode should read daily/"
assert_contains "$sql_1c" "UNION ALL BY NAME" "mixed mode should union daily/ and uncompacted raw/"
assert_contains "$sql_1c" "raw/dt=2025-01-03/*.ndjson.gz" "mixed mode should include uncompacted raw/ date"
assert_not_contains "$sql_1c" "raw/dt=2025-01-01" "mixed mode must exclude raw/ date already in daily/"
assert_contains "$sql_1c" "report_app(app_name) = 'twf'" "--app twf filter should be applied"
assert_contains "$sql_1c" "DATE '2025-01-01' AS from_date" "--from should populate report_params"
assert_contains "$sql_1c" "DATE '2025-01-03' AS to_date" "--to should populate report_params"
pass "report.sh mixed daily/+raw/ deduplication and CLI flags"

# 1d. report.sh S3 mode (--bucket override + httpfs secret)
log_1d="${tmp_dir}/log_1d.txt"
aws_1d="${tmp_dir}/aws_1d.txt"
FAKE_DUCKDB_LOG="$log_1d" FAKE_AWS_LOG="$aws_1d" \
  FAKE_S3_DAILY_PREFIXES="daily/dt=2025-01-01/" \
  FAKE_S3_RAW_PREFIXES="raw/dt=2025-01-01/ raw/dt=2025-01-02/" \
  DUCKDB_BIN="${fake_bin}/duckdb" AWS_BIN="${fake_bin}/aws" \
  "$report_sh" "$query_sql" --bucket ib.wf-proxy-events-staging >/dev/null

sql_1d="$(cat "$log_1d")"
aws_out_1d="$(cat "$aws_1d")"
assert_contains "$aws_out_1d" "AWS (profile=wf-proxy-events): s3api list-objects-v2" "S3 mode should default to wf-proxy-events profile when present"
assert_contains "$sql_1d" ".output /dev/null" "prelude output must be suppressed before query output"
assert_contains "$sql_1d" "LOAD httpfs;" "S3 mode must load httpfs"
assert_contains "$sql_1d" "CREATE SECRET (TYPE s3, PROVIDER config, KEY_ID 'AKIAFAKEKEY', SECRET 'FAKESECRET', REGION 'eu-central-1');" "S3 mode must configure httpfs config secret from aws credentials"
assert_contains "$sql_1d" "s3://ib.wf-proxy-events-staging/daily/dt=*/events.parquet" "S3 mode must use --bucket override"
assert_contains "$sql_1d" "s3://ib.wf-proxy-events-staging/raw/dt=2025-01-02/*.ndjson.gz" "S3 mode must include uncompacted raw/"
assert_not_contains "$sql_1d" "raw/dt=2025-01-01" "S3 mode must exclude compacted raw/ date"
pass "report.sh S3 mode with --bucket override and httpfs secret"

# 1d1. report.sh fails fast when S3 ListObjectsV2 returns an error
if FAKE_DUCKDB_LOG="${tmp_dir}/log_1d1.txt" FAKE_AWS_LOG="${tmp_dir}/aws_1d1.txt" \
  FAKE_S3_FAIL=true DUCKDB_BIN="${fake_bin}/duckdb" AWS_BIN="${fake_bin}/aws" \
  "$report_sh" "$query_sql" --bucket ib.wf-proxy-events-staging >/dev/null 2>&1; then
  fail "report.sh must exit non-zero when S3 list-objects-v2 fails"
fi
pass "report.sh fails fast on S3 ListObjectsV2 error"

# 1d2. report.sh --to without --from computes 30 inclusive days ending at --to
log_1d2="${tmp_dir}/log_1d2.txt"
FAKE_DUCKDB_LOG="$log_1d2" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$report_sh" "$query_sql" --local-dir "$data_1b" --to 2025-06-30 >/dev/null
sql_1d2="$(cat "$log_1d2")"
assert_contains "$sql_1d2" "DATE '2025-06-01' AS from_date" "--to without --from should default to 30 inclusive days"
assert_contains "$sql_1d2" "DATE '2025-06-30' AS to_date" "--to should be preserved"
pass "report.sh --to without --from defaults to 30 inclusive days"

# 1e. compact.sh happy path + cutoff + already-compacted replay (local)
data_1e="${tmp_dir}/data_1e"
write_gz_fixture "${data_1e}/raw/dt=2025-01-01/1.ndjson.gz" \
  "$(make_event_json "r1" "2025-01-01T10:00:00.000Z" "dev1" "null")"
write_gz_fixture "${data_1e}/raw/dt=2025-01-02/1.ndjson.gz" \
  "$(make_event_json "r2" "2025-01-02T10:00:00.000Z" "dev2" "null")"
mkdir -p "${data_1e}/daily/dt=2025-01-02"
printf 'PAR1' > "${data_1e}/daily/dt=2025-01-02/events.parquet"
write_gz_fixture "${data_1e}/raw/dt=${today_utc}/1.ndjson.gz" \
  "$(make_event_json "r3" "${today_utc}T00:01:00.000Z" "dev3" "null")"

log_1e="${tmp_dir}/log_1e.txt"
FAKE_DUCKDB_LOG="$log_1e" FAKE_VERIFY_COUNTS="1|1" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$compact_sh" --local-dir "$data_1e" >/dev/null

[[ -f "${data_1e}/daily/dt=2025-01-01/events.parquet" ]] || fail "2025-01-01 parquet should be created"
[[ ! -d "${data_1e}/raw/dt=2025-01-01" ]] || fail "2025-01-01 raw/ should be removed after verified compaction"
[[ ! -d "${data_1e}/raw/dt=2025-01-02" ]] || fail "reconciled raw/ should be removed"
[[ -d "${data_1e}/raw/dt=${today_utc}" ]] || fail "today UTC raw/ must not be compacted or deleted"
sql_1e="$(cat "$log_1e")"
assert_contains "$sql_1e" "union_by_name=true" "compact.sh must use union_by_name=true"
assert_contains "$sql_1e" "FORMAT PARQUET, COMPRESSION ZSTD" "compact.sh must write zstd Parquet"
pass "compact.sh cutoff, reconciliation, and verified delete"

# 1f. compact.sh count mismatch must abort deletion and exit non-zero
data_1f="${tmp_dir}/data_1f"
write_gz_fixture "${data_1f}/raw/dt=2025-01-05/1.ndjson.gz" \
  "$(make_event_json "r1" "2025-01-05T10:00:00.000Z" "dev1" "null")"
log_1f="${tmp_dir}/log_1f.txt"
if FAKE_DUCKDB_LOG="$log_1f" FAKE_VERIFY_COUNTS="3|2" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$compact_sh" --local-dir "$data_1f" >/dev/null 2>&1; then
  fail "compact.sh should exit non-zero on COUNT(*) mismatch"
fi
[[ -d "${data_1f}/raw/dt=2025-01-05" ]] || fail "raw/dt=2025-01-05 must NOT be deleted on COUNT(*) mismatch"
[[ ! -f "${data_1f}/daily/dt=2025-01-05/events.parquet" ]] || fail "unverified daily parquet must be cleaned up on COUNT(*) mismatch"
pass "compact.sh preserves raw/ and cleans up unverified parquet on COUNT(*) mismatch"

# 1g. Publish conditionally, then delete just the keys DuckDB read.
log_1g="${tmp_dir}/log_1g.txt"
aws_1g="${tmp_dir}/aws_1g.txt"
FAKE_DUCKDB_LOG="$log_1g" FAKE_AWS_LOG="$aws_1g" FAKE_VERIFY_COUNTS="5|5" \
  FAKE_S3_RAW_PREFIXES="raw/dt=2025-01-01/ raw/dt=${today_utc}/" \
  FAKE_S3_DAILY_PREFIXES="None" \
  DUCKDB_BIN="${fake_bin}/duckdb" AWS_BIN="${fake_bin}/aws" \
  "$compact_sh" --bucket ib.wf-proxy-events-staging >/dev/null

aws_out_1g="$(cat "$aws_1g")"
assert_contains "$aws_out_1g" "s3api put-object --bucket ib.wf-proxy-events-staging --key daily/dt=2025-01-01/events.parquet" "publish verified file"
assert_contains "$aws_out_1g" "--if-none-match *" "never overwrite a concurrently published day"
assert_contains "$aws_out_1g" 'Objects=[{Key=raw/dt=2025-01-01/a.ndjson.gz},{Key=raw/dt=2025-01-01/b.ndjson.gz}]' "delete only the snapshot"
assert_not_contains "$aws_out_1g" "--recursive" "never remove a whole date"
assert_contains "$(cat "$log_1g")" "a.ndjson.gz','s3://ib.wf-proxy-events-staging/raw/dt=2025-01-01/b.ndjson.gz" "read the same S3 keys"
assert_not_contains "$aws_out_1g" "dt=${today_utc}" "S3 mode must not delete today UTC raw/"
pass "compact.sh deletes only verified S3 keys"

aws_conflict="${tmp_dir}/conflict.log"
if FAKE_DUCKDB_LOG="$log_1g" FAKE_AWS_LOG="$aws_conflict" FAKE_PUT_EXIT=1 \
  FAKE_S3_RAW_PREFIXES="raw/dt=2025-01-01/" FAKE_S3_DAILY_PREFIXES="daily/dt=2025-01-01/" \
  DUCKDB_BIN="${fake_bin}/duckdb" AWS_BIN="${fake_bin}/aws" "$compact_sh" >/dev/null 2>&1; then
  fail "a rejected conditional write must fail compaction"
fi
assert_contains "$(cat "$aws_conflict")" '--if-match "previous"' "guard the prior Parquet version"
assert_not_contains "$(cat "$aws_conflict")" "delete-objects" "failed publish must retain every input"
pass "compact.sh concurrent publication preserves raw inputs"

# ---------------------------------------------------------------------------
# 2. Real DuckDB end-to-end tests (when duckdb CLI is installed)
# ---------------------------------------------------------------------------
if command -v duckdb >/dev/null 2>&1; then
  data_real="${tmp_dir}/data_real"
  write_gz_fixture "${data_real}/raw/dt=2025-01-01/1000-a-1.ndjson.gz" \
    "$(make_event_json "r1" "2025-01-01T10:00:00.000Z" "dev1" "null")" \
    "$(make_event_json "r2" "2025-01-01T11:00:00.000Z" "dev2" '"twf"')"
  write_gz_fixture "${data_real}/raw/dt=2025-01-01/1001-b-1.ndjson.gz" \
    "$(make_event_json "r3" "2025-01-01T12:00:00.000Z" "dev3" "null")"
  write_gz_fixture "${data_real}/raw/dt=${today_utc}/2000-a-1.ndjson.gz" \
    "$(make_event_json "r4" "${today_utc}T00:01:00.000Z" "dev4" '"twf"')"

  # Empty daily/ (raw/ only)
  out="$( "$report_sh" "$query_sql" --local-dir "$data_real" --csv )"
  assert_contains "$out" $'cnt\n4' "real duckdb: raw-only count should be 4"

  # A retry can land between the verification query and cleanup.
  interleave="${fake_bin}/interleave"
  cat > "$interleave" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
sql="$(cat)"
duckdb "$@" <<< "$sql"
if [[ "$sql" == *"AS raw_count"* ]]; then
  cp "$LATE_BATCH" "$RAW_DAY/late.ndjson.gz"
fi
EOF
  chmod +x "$interleave"
  raw_day="${data_real}/raw/dt=2025-01-01"
  late_batch="${tmp_dir}/late.ndjson.gz"
  write_gz_fixture "$late_batch" "$(make_event_json r5 2025-01-01T22:00:00.000Z dev5 '"twf"')"
  LATE_BATCH="$late_batch" RAW_DAY="$raw_day" DUCKDB_BIN="$interleave" \
    "$compact_sh" --local-dir "$data_real" >/dev/null
  [[ -f "${data_real}/daily/dt=2025-01-01/events.parquet" ]] || fail "real duckdb: parquet missing"
  [[ -f "$raw_day/late.ndjson.gz" ]] || fail "late batch was deleted without verification"
  [[ ! -f "$raw_day/1000-a-1.ndjson.gz" ]] || fail "verified raw batch not deleted"
  [[ -d "${data_real}/raw/dt=${today_utc}" ]] || fail "real duckdb: today raw/ should remain"

  # Re-add duplicate raw/ for 2025-01-01 and verify zero double-counting
  write_gz_fixture "${data_real}/raw/dt=2025-01-01/dup.ndjson.gz" \
    "$(make_event_json "r1" "2025-01-01T10:00:00.000Z" "dev1" "null")"
  out="$( "$report_sh" "$query_sql" --local-dir "$data_real" --csv )"
  assert_contains "$out" $'cnt\n4' "real duckdb: mixed daily/+raw/ must not double-count"

  # Filter by --app twf (r2 in daily + r4 in raw = 2)
  out="$( "$report_sh" "$query_sql" --local-dir "$data_real" --app twf --csv )"
  assert_contains "$out" $'cnt\n2' "real duckdb: --app twf count should be 2"

  # Filter by --app ya-watchface (r1 + r3 with null app_name = 2)
  out="$( "$report_sh" "$query_sql" --local-dir "$data_real" --app ya-watchface --csv )"
  assert_contains "$out" $'cnt\n2' "real duckdb: --app ya-watchface count should be 2"

  "$compact_sh" --local-dir "$data_real" >/dev/null
  [[ ! -d "$raw_day" ]] || fail "late batch was not reconciled"
  out="$( "$report_sh" "$query_sql" --local-dir "$data_real" --csv )"
  assert_contains "$out" $'cnt\n5' "report must include the late event exactly once"
  printf 'SELECT request_id FROM events ORDER BY request_id;\n' > "${tmp_dir}/ids.sql"
  ids="$("$report_sh" "${tmp_dir}/ids.sql" --local-dir "$data_real" --csv)"
  [[ "$ids" == $'request_id\nr1\nr2\nr3\nr4\nr5' ]] || fail "merged event IDs do not match the inputs"
  pass "compaction retains a late batch and reconciles it without counting replays"

  # Empty bucket
  empty_real="${tmp_dir}/empty_real"
  mkdir -p "$empty_real"
  out="$( "$report_sh" "$query_sql" --local-dir "$empty_real" --csv )"
  assert_contains "$out" $'cnt\n0' "real duckdb: empty bucket count should be 0"

  pass "real duckdb end-to-end compaction, deduplication, and empty-glob tests"

  # -------------------------------------------------------------------------
  # 3. Real DuckDB tests for all 10 product analytics SQL views (analytics/sql/01..10)
  # -------------------------------------------------------------------------
  data_views="${tmp_dir}/data_views"
  old_day="$(date -u -d '45 days ago' +%Y-%m-%d)"
  day_m3="$(date -u -d '3 days ago' +%Y-%m-%d)"
  day_m2="$(date -u -d '2 days ago' +%Y-%m-%d)"
  day_m1="$(date -u -d '1 day ago' +%Y-%m-%d)"
  cur_hour="$(date -u +%H)"

  # Historical day (45 days ago): dev_hist (ya-watchface, fenix6, v1.0) and dev_ret (ya-watchface, null device/ver)
  write_gz_fixture "${data_views}/raw/dt=${old_day}/1.ndjson.gz" \
    '{"request_id":"h1","request_time":"'"${old_day}"'T10:00:00.000Z","device_id":"dev_hist","app_name":null,"device_name":"fenix6","face_version":"1.0.0","framework_version":"4.0","ciq_version":"4.0","lat":48.14,"lon":11.58,"location_display_name":"Munich, Germany","locality_name":"Munich","country_name":"Germany","country_code":"DEU","weather_provider_requested":"OpenWeather","weather_provider":"OpenWeather","icon":"clear-day","temperature":10.0,"temperature_high":null,"temperature_low":null,"wind_speed":2.0,"precip_probability":null,"humidity":0.5,"pressure":1012.0,"base_currency":"USD","target_currency":"EUR","exchange_rate":0.91,"exchange_provider":"Frankfurter","http_status":200,"duration_ms":30,"location_source":"remote","weather_source":"remote","exchange_source":"remote"}' \
    '{"request_id":"h2","request_time":"'"${old_day}"'T11:00:00.000Z","device_id":"dev_ret","app_name":null,"device_name":null,"face_version":null,"framework_version":null,"ciq_version":null,"lat":52.52,"lon":13.40,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":"AppleDarkSky","weather_provider":"AppleDarkSky","icon":"cloudy","temperature":8.0,"temperature_high":10.0,"temperature_low":5.0,"wind_speed":4.0,"precip_probability":0.2,"humidity":0.7,"pressure":1010.0,"base_currency":null,"target_currency":null,"exchange_rate":null,"exchange_provider":null,"http_status":200,"duration_ms":25,"location_source":"cache","weather_source":"cache","exchange_source":"skipped"}'

  # day_m3: dev_new1 (ya-watchface) + "unknown" placeholder (twf)
  write_gz_fixture "${data_views}/raw/dt=${day_m3}/1.ndjson.gz" \
    '{"request_id":"m3a","request_time":"'"${day_m3}"'T08:15:00.000Z","device_id":"dev_new1","app_name":null,"device_name":"fenix7","face_version":"2.0.0","framework_version":"4.0","ciq_version":"4.2","lat":52.50,"lon":13.40,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":"OpenWeather","weather_provider":"OpenWeather","icon":"clear-day","temperature":12.0,"temperature_high":null,"temperature_low":null,"wind_speed":3.0,"precip_probability":null,"humidity":0.6,"pressure":1015.0,"base_currency":"USD","target_currency":"EUR","exchange_rate":0.92,"exchange_provider":"TwelveData","http_status":200,"duration_ms":40,"location_source":"cache","weather_source":"remote","exchange_source":"cache"}' \
    '{"request_id":"m3b","request_time":"'"${day_m3}"'T08:45:00.000Z","device_id":"unknown","app_name":"twf","device_name":"epix2","face_version":"3.0.0","framework_version":"4.0","ciq_version":"4.2","lat":51.51,"lon":-0.13,"location_display_name":"London, United Kingdom","locality_name":"London","country_name":"United Kingdom","country_code":"GBR","weather_provider_requested":"AppleDarkSky","weather_provider":"AppleDarkSky","icon":"rain","temperature":9.0,"temperature_high":11.0,"temperature_low":6.0,"wind_speed":5.0,"precip_probability":0.8,"humidity":0.85,"pressure":1005.0,"base_currency":"GBP","target_currency":"USD","exchange_rate":1.27,"exchange_provider":"Frankfurter","http_status":200,"duration_ms":55,"location_source":"remote","weather_source":"stale","exchange_source":"remote"}'

  # day_m2: ONLY returning device dev_ret (zero new devices -> must NOT be dropped!)
  write_gz_fixture "${data_views}/raw/dt=${day_m2}/1.ndjson.gz" \
    '{"request_id":"m2a","request_time":"'"${day_m2}"'T12:00:00.000Z","device_id":"dev_ret","app_name":null,"device_name":null,"face_version":null,"framework_version":null,"ciq_version":null,"lat":52.54,"lon":13.42,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":null,"weather_provider":null,"icon":null,"temperature":null,"temperature_high":null,"temperature_low":null,"wind_speed":null,"precip_probability":null,"humidity":null,"pressure":null,"base_currency":null,"target_currency":null,"exchange_rate":null,"exchange_provider":null,"http_status":200,"duration_ms":10,"location_source":"cache","weather_source":"skipped","exchange_source":"skipped"}'

  # day_m1: dev_new2 (twf, null location_display_name)
  write_gz_fixture "${data_views}/raw/dt=${day_m1}/1.ndjson.gz" \
    '{"request_id":"m1a","request_time":"'"${day_m1}"'T14:00:00.000Z","device_id":"dev_new2","app_name":"twf","device_name":"epix2","face_version":"3.0.0","framework_version":"4.0","ciq_version":"4.2","lat":null,"lon":null,"location_display_name":null,"locality_name":null,"country_name":null,"country_code":null,"weather_provider_requested":null,"weather_provider":null,"icon":null,"temperature":null,"temperature_high":null,"temperature_low":null,"wind_speed":null,"precip_probability":null,"humidity":null,"pressure":null,"base_currency":"USD","target_currency":"EUR","exchange_rate":0.92,"exchange_provider":"TwelveData","http_status":200,"duration_ms":18,"location_source":"skipped","weather_source":"skipped","exchange_source":"cache"}'

  # today_utc: dev_today_new (new today, current incomplete UTC hour) + dev_ret (returning today, current incomplete UTC hour)
  write_gz_fixture "${data_views}/raw/dt=${today_utc}/1.ndjson.gz" \
    '{"request_id":"t1","request_time":"'"${today_utc}T${cur_hour}"':01:00.000Z","device_id":"dev_today_new","app_name":null,"device_name":"fenix7","face_version":"2.0.0","framework_version":"4.0","ciq_version":"4.2","lat":52.52,"lon":13.40,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":"OpenWeather","weather_provider":"OpenWeather","icon":"clear-day","temperature":11.0,"temperature_high":null,"temperature_low":null,"wind_speed":2.0,"precip_probability":null,"humidity":0.5,"pressure":1016.0,"base_currency":null,"target_currency":null,"exchange_rate":null,"exchange_provider":null,"http_status":200,"duration_ms":20,"location_source":"cache","weather_source":"cache","exchange_source":"skipped"}' \
    '{"request_id":"t2","request_time":"'"${today_utc}T${cur_hour}"':02:00.000Z","device_id":"dev_ret","app_name":null,"device_name":null,"face_version":null,"framework_version":null,"ciq_version":null,"lat":52.52,"lon":13.40,"location_display_name":"Berlin, Germany","locality_name":"Berlin","country_name":"Germany","country_code":"DEU","weather_provider_requested":null,"weather_provider":null,"icon":null,"temperature":null,"temperature_high":null,"temperature_low":null,"wind_speed":null,"precip_probability":null,"humidity":null,"pressure":null,"base_currency":null,"target_currency":null,"exchange_rate":null,"exchange_provider":null,"http_status":200,"duration_ms":12,"location_source":"cache","weather_source":"skipped","exchange_source":"skipped"}'

  # 01_uniq_devices_month: day_m2 has 0 new, 1 old, 1 total (not dropped!); day_m3 has 2 new (incl "unknown"), 0 old; today excluded
  out_01="$( "$report_sh" 01_uniq_devices_month --local-dir "$data_views" --csv )"
  assert_contains "$out_01" "${day_m3},2,0,2" "01: day_m3 should count dev_new1 + unknown as 2 new"
  assert_contains "$out_01" "${day_m2},0,1,1" "01: zero-new day_m2 must not be dropped"
  assert_contains "$out_01" "${day_m1},1,0,1" "01: day_m1 should have 1 new"
  assert_not_contains "$out_01" "${today_utc}," "01: today UTC must be excluded from closed days"
  assert_not_contains "$out_01" "${old_day}," "01: >30d old day must be excluded"

  # 02_uniq_devices_today: 1 new (dev_today_new), 1 old (dev_ret), 2 total
  out_02="$( "$report_sh" 02_uniq_devices_today --local-dir "$data_views" --csv )"
  assert_contains "$out_02" $'New,Old,Total\n1,1,2' "02: today should have 1 New, 1 Old, 2 Total"

  # 03_uniq_devices_hourly: includes completed hours (day_m3 08:00 has 2 devices), excludes current incomplete UTC hour
  out_03="$( "$report_sh" 03_uniq_devices_hourly --local-dir "$data_views" --from "$day_m3" --to "$today_utc" --csv )"
  assert_contains "$out_03" "${day_m3} 08:00:00,2" "03: day_m3 08:00 UTC should have 2 distinct devices"
  assert_not_contains "$out_03" "${today_utc} ${cur_hour}:00:00" "03: current incomplete UTC hour must be excluded"

  # 04_devices_range vs 05_devices_total: fenix6 only in all-time; null device_name -> nil
  out_04="$( "$report_sh" 04_devices_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_04" "epix2,2" "04: epix2 should have 2 devices in range"
  assert_contains "$out_04" "nil,1" "04: null device_name should map to nil"
  assert_not_contains "$out_04" "fenix6" "04: historical fenix6 must be excluded from range"

  out_05="$( "$report_sh" 05_devices_total --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_05" "fenix6,1" "05: all-time devices must include historical fenix6"
  assert_contains "$out_05" "nil,1" "05: null device_name should map to nil"

  # 06_versions_range vs 07_versions_total: 1.0.0 only in all-time; null face_version -> nil
  out_06="$( "$report_sh" 06_versions_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_06" "3.0.0,2" "06: version 3.0.0 should have 2 devices in range"
  assert_contains "$out_06" "nil,1" "06: null face_version should map to nil"
  assert_not_contains "$out_06" "1.0.0" "06: historical 1.0.0 must be excluded from range"

  out_07="$( "$report_sh" 07_versions_total --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_07" "1.0.0,1" "07: all-time versions must include historical 1.0.0"

  # 08_locations_range: Berlin (2 devices: dev_new1 + dev_ret, avg_lat=52.52, avg_lon=13.41), London (1 device)
  out_08="$( "$report_sh" 08_locations_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_08" '"Berlin, Germany",DEU,2,52.52,13.41' "08: Berlin should aggregate 2 devices with avg lat/lon"
  assert_contains "$out_08" '"London, United Kingdom",GBR,1,51.51,-0.13' "08: London should have 1 device"

  # 09_countries_range: DEU=2, GBR=1
  out_09="$( "$report_sh" 09_countries_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_09" "DEU,Germany,2" "09: DEU should have 2 devices in range"
  assert_contains "$out_09" "GBR,United Kingdom,1" "09: GBR should have 1 device in range"

  # 10_apps_and_sources: NULL app_name -> ya-watchface, range vs total devices, providers & sources
  out_10="$( "$report_sh" 10_apps_and_sources --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_10" "app,ya-watchface,ya-watchface,2,2,4" "10: ya-watchface should have 2 range reqs/devices and 4 total devices"
  assert_contains "$out_10" "app,twf,twf,2,2,2" "10: twf should have 2 range/total devices"
  assert_contains "$out_10" "weather_provider,twf,AppleDarkSky,1,1,1" "10: twf AppleDarkSky weather provider breakdown"
  assert_contains "$out_10" "exchange_provider,twf,TwelveData,1,1,1" "10: twf TwelveData exchange provider breakdown"
  assert_contains "$out_10" "weather_source,twf,stale,1,1,1" "10: weather_source stale provenance breakdown"

  # --app twf filtering excludes ya-watchface rows
  out_twf="$( "$report_sh" 04_devices_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --app twf --csv )"
  assert_contains "$out_twf" "epix2,2" "--app twf should keep epix2"
  assert_not_contains "$out_twf" "fenix7" "--app twf must exclude ya-watchface fenix7"
  assert_not_contains "$out_twf" "nil" "--app twf must exclude ya-watchface nil"

  # 11_monthly_history: monthly distinct devices + requests across all-time history
  out_11="$( "$report_sh" 11_monthly_history --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_11" "month_utc,New,Old,Total,requests" "11: header should match"
  assert_contains "$out_11" "${old_day:0:7}," "11: should include historical month"

  # 12_currency_pairs_range: USD/EUR (2 devices: dev_new1 + dev_new2) and GBP/USD (1 device) in range
  out_12="$( "$report_sh" 12_currency_pairs_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_12" "USD/EUR,2,2" "12: USD/EUR should have 2 devices, 2 requests"
  assert_contains "$out_12" "GBP/USD,1,1" "12: GBP/USD should have 1 device, 1 request"

  # 13_daily_traffic_range: requests, devices, errors_5xx, p50_ms, p95_ms
  out_13="$( "$report_sh" 13_daily_traffic_range --local-dir "$data_views" --from "$day_m3" --to "$day_m1" --csv )"
  assert_contains "$out_13" "${day_m3},2,2,0," "13: day_m3 should have 2 requests, 2 devices, 0 5xx"

  # Running `all` 13 views on both populated and empty buckets succeeds cleanly
  out_all="$( "$report_sh" all --local-dir "$data_views" --from "$day_m3" --to "$day_m1" )"
  assert_contains "$out_all" "=== 01_uniq_devices_month ===" "all should render view 01"
  assert_contains "$out_all" "=== 10_apps_and_sources ===" "all should render view 10"
  assert_contains "$out_all" "=== 13_daily_traffic_range ===" "all should render view 13"
  "$report_sh" all --local-dir "$empty_real" --from "$day_m3" --to "$day_m1" >/dev/null

  pass "real duckdb all 13 product analytics SQL views (01..13)"

  # Standalone HTML generation (populated + empty)
  html_out="${tmp_dir}/report.html"
  printed_path="$( "$report_sh" --html "$html_out" --local-dir "$data_views" --from "$day_m3" --to "$day_m1" )"
  [[ "$printed_path" == "$html_out" && -s "$html_out" ]] || fail "--html should write and print output path"

  html_content="$(cat "$html_out")"
  assert_contains "$html_content" "<title>wf-proxy Watch Usage Analytics (${day_m3} to ${day_m1})</title>" "HTML must contain meaningful <title>"
  assert_contains "$html_content" "map-zoom-in" "HTML must contain map zoom controls"
  assert_contains "$html_content" "Berlin, Germany" "HTML must embed location data"
  assert_contains "$html_content" "USD/EUR" "HTML must embed currency pair data"
  assert_not_contains "$html_content" "https://" "HTML must not reference external https:// assets"
  assert_not_contains "$html_content" "http://" "HTML must not reference external http:// assets"
  assert_not_contains "$html_content" "dev_hist" "HTML must never leak device_id (dev_hist)"
  assert_not_contains "$html_content" "dev_ret" "HTML must never leak device_id (dev_ret)"
  assert_not_contains "$html_content" "dev_new1" "HTML must never leak device_id (dev_new1)"
  assert_not_contains "$html_content" "dev_today_new" "HTML must never leak device_id (dev_today_new)"

  python3 -c '
import json, re, sys
txt = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r"<script id=\"report-data\" type=\"application/json\">(.*?)</script>", txt, re.S)
assert m, "missing embedded JSON script"
data = json.loads(m.group(1))
assert set(data["slices"].keys()) == {"all", "ya-watchface", "twf"}
assert len(data["slices"]["all"]["08_locations_range"]) >= 2
assert len(data["slices"]["twf"]["04_devices_range"]) >= 1
' "$html_out"

  # The same placeholder counts once per app in 01/02/11, once across apps in ID counts.
  pair_data="${tmp_dir}/pair_data"
  write_gz_fixture "${pair_data}/raw/dt=${old_day}/1.ndjson.gz" \
    "$(make_event_json p1 "${old_day}T08:00:00.000Z" unknown null)"
  write_gz_fixture "${pair_data}/raw/dt=${day_m1}/1.ndjson.gz" \
    "$(make_event_json p2 "${day_m1}T08:00:00.000Z" unknown '"ya-watchface"')"
  write_gz_fixture "${pair_data}/raw/dt=${today_utc}/1.ndjson.gz" \
    "$(make_event_json p3 "${today_utc}T00:00:00.000Z" unknown null)" \
    "$(make_event_json p4 "${today_utc}T00:01:00.000Z" unknown '"twf"')" \
    "$(make_event_json p5 "${today_utc}T00:02:00.000Z" unknown '"twf"')"
  python3 - "$report_sh" "$pair_data" "$today_utc" "$day_m1" <<'PY'
import csv, json, re, subprocess, sys
from pathlib import Path

report, root, today, yesterday = sys.argv[1:]
args = [report, "--local-dir", root, "--from", today, "--to", today]
page = Path(root) / "pairs.html"
subprocess.check_call(args + ["--app", "twf", "--html", page], stdout=subprocess.DEVNULL)
html = page.read_text(encoding="utf-8")
slices = json.loads(re.search(r'<script id="report-data" type="application/json">(.*?)</script>', html, re.S)[1])["slices"]
for app, data in slices.items():
    for view in ("01_uniq_devices_month", "02_uniq_devices_today", "11_monthly_history"):
        out = subprocess.check_output(args + [view, "--csv", "--app", app], text=True)
        expected = [{k: str(v) for k, v in row.items()} for row in data[view]]
        assert list(csv.DictReader(out.splitlines())) == expected, (app, view, out, expected)

all_apps = slices["all"]
assert all_apps["01_uniq_devices_month"] == [dict(dt=yesterday, New=0, Old=1, Total=1)]
assert all_apps["02_uniq_devices_today"] == [dict(New=1, Old=1, Total=2)]
assert slices["twf"]["02_uniq_devices_today"] == [dict(New=1, Old=0, Total=1)]
assert slices["ya-watchface"]["02_uniq_devices_today"] == [dict(New=0, Old=1, Total=1)]
assert all_apps["11_monthly_history"][-1] == dict(month_utc=today[:7], New=1, Old=1, Total=2,
                                               requests=3 + (yesterday[:7] == today[:7]))
assert all_apps["summary"]["range_devices"] == all_apps["summary"]["total_devices"] == 1
assert all_apps["13_daily_traffic_range"][0]["devices"] == 1
for label in ("App/Device Pairs Today (UTC)", "Device IDs in Range", "All-Time Device IDs",
              "Daily App/Device Pairs", "Hourly Distinct Device IDs", "App Name", "shared placeholders"):
    assert label in html, label
assert "All-Time Watches" not in html
PY
  pass "app/device pairs vs distinct Device IDs across days, months and HTML app slices"

  # Empty bucket HTML must also succeed cleanly
  html_empty="${tmp_dir}/empty.html"
  "$report_sh" --html "$html_empty" --local-dir "$empty_real" --from "$day_m3" --to "$day_m1" >/dev/null
  [[ -s "$html_empty" ]] || fail "--html on empty bucket should still produce valid HTML"

  # Publish safety guard & fake pubhub + compact integration
  fake_pubhub="${fake_bin}/pubhub"
  pubhub_log="${tmp_dir}/pubhub.log"
  cat > "$fake_pubhub" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'PUBHUB: %s\n' "$*" >> "${FAKE_PUBHUB_LOG:?}"
if [[ "${1:-}" == "publish" ]]; then
  [[ -f "${2:-}" && "${2:-}" == *.html ]] || { echo "missing html file" >&2; exit 2; }
  echo "https://pubhub.example/${3}.html"
fi
EOF
  chmod +x "$fake_pubhub"

  fake_compact="${fake_bin}/compact.sh"
  compact_log="${tmp_dir}/compact.log"
  cat > "$fake_compact" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'COMPACT: %s\n' "$*" >> "${FAKE_COMPACT_LOG:?}"
EOF
  chmod +x "$fake_compact"

  # Guard: local-dir without explicit --publish-path must be refused
  if FAKE_PUBHUB_LOG="$pubhub_log" PUBHUB_BIN="$fake_pubhub" \
     "$report_sh" --publish --local-dir "$data_views" >/dev/null 2>&1; then
    fail "--publish with --local-dir and default prod path must fail"
  fi

  # Guard: --html + --csv and single-view + --html must be refused
  if "$report_sh" --html "$html_out" --csv --local-dir "$data_views" >/dev/null 2>&1; then
    fail "--html + --csv must fail"
  fi
  if "$report_sh" 01_uniq_devices_month --html "$html_out" --local-dir "$data_views" >/dev/null 2>&1; then
    fail "single view + --html must fail"
  fi
  if "$report_sh" --publish --publish-path "wf-proxy/index" --local-dir "$data_views" >/dev/null 2>&1; then
    fail "reserved publish-path segment must fail"
  fi

  # Valid publish with --compact and --no-overwrite
  pub_url="$(FAKE_PUBHUB_LOG="$pubhub_log" PUBHUB_BIN="$fake_pubhub" \
    FAKE_COMPACT_LOG="$compact_log" COMPACT_SH="$fake_compact" \
    "$report_sh" --publish --publish-path "wf-proxy/analytics/test-snapshot" --no-overwrite --compact --local-dir "$data_views" --from "$day_m3" --to "$day_m1" 2>/dev/null)"
  assert_contains "$pub_url" "https://pubhub.example/wf-proxy/analytics/test-snapshot.html" "--publish should print returned URL"
  pub_logged="$(cat "$pubhub_log")"
  assert_contains "$pub_logged" "PUBHUB: publish " "pubhub publish should be invoked"
  assert_contains "$pub_logged" "wf-proxy/analytics/test-snapshot" "pubhub should receive explicit publish path"
  assert_contains "$pub_logged" "--no-overwrite" "pubhub should receive --no-overwrite when requested"
  assert_contains "$pub_logged" "PUBHUB: describe-project wf-proxy " "pubhub describe-project should be called"
  assert_contains "$(cat "$compact_log")" "COMPACT: --local-dir ${data_views}" "--compact should run compact.sh first"

  pass "real duckdb standalone HTML report, privacy checks, and pubhub publish contract"
else
  echo "SKIP: duckdb CLI not installed; ran offline contract tests only"
fi

echo "All ${passed} analytics tests passed."
