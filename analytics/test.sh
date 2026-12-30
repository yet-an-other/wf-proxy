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
  exit 0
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
printf 'AWS: %s\n' "$*" >> "$log_file"
if [[ "$1" == "s3api" && "$2" == "list-objects-v2" ]]; then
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
  fi
  exit 0
fi
if [[ "$1" == "s3" && "$2" == "rm" ]]; then
  exit 0
fi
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
assert_contains "$sql_1c" "COALESCE(app_name, 'ya-watchface') = 'twf'" "--app twf filter should be applied"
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
assert_contains "$sql_1d" ".output /dev/null" "prelude output must be suppressed before query output"
assert_contains "$sql_1d" "CREATE SECRET (TYPE s3, PROVIDER credential_chain, REGION 'eu-central-1');" "S3 mode must configure httpfs credential_chain secret"
assert_contains "$sql_1d" "s3://ib.wf-proxy-events-staging/daily/dt=*/events.parquet" "S3 mode must use --bucket override"
assert_contains "$sql_1d" "s3://ib.wf-proxy-events-staging/raw/dt=2025-01-02/*.ndjson.gz" "S3 mode must include uncompacted raw/"
assert_not_contains "$sql_1d" "raw/dt=2025-01-01" "S3 mode must exclude compacted raw/ date"
pass "report.sh S3 mode with --bucket override and httpfs secret"

# 1d2. report.sh --to without --from computes 30 inclusive days ending at --to
log_1d2="${tmp_dir}/log_1d2.txt"
FAKE_DUCKDB_LOG="$log_1d2" DUCKDB_BIN="${fake_bin}/duckdb" \
  "$report_sh" "$query_sql" --local-dir "$data_1b" --to 2025-06-30 >/dev/null
sql_1d2="$(cat "$log_1d2")"
assert_contains "$sql_1d2" "DATE '2025-06-01' AS from_date" "--to without --from should default to 30 inclusive days"
assert_contains "$sql_1d2" "DATE '2025-06-30' AS to_date" "--to should be preserved"
pass "report.sh --to without --from defaults to 30 inclusive days"

# 1e. compact.sh happy path + cutoff + already-compacted skip (local)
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
[[ -d "${data_1e}/raw/dt=2025-01-02" ]] || fail "already-in-daily 2025-01-02 raw/ should be skipped untouched"
[[ -d "${data_1e}/raw/dt=${today_utc}" ]] || fail "today UTC raw/ must not be compacted or deleted"
sql_1e="$(cat "$log_1e")"
assert_contains "$sql_1e" "union_by_name=true" "compact.sh must use union_by_name=true"
assert_contains "$sql_1e" "FORMAT PARQUET, COMPRESSION ZSTD" "compact.sh must write zstd Parquet"
pass "compact.sh cutoff, already-compacted skip, and verified delete"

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

# 1g. compact.sh S3 mode calls aws s3 rm --recursive only after verified count
log_1g="${tmp_dir}/log_1g.txt"
aws_1g="${tmp_dir}/aws_1g.txt"
FAKE_DUCKDB_LOG="$log_1g" FAKE_AWS_LOG="$aws_1g" FAKE_VERIFY_COUNTS="5|5" \
  FAKE_S3_RAW_PREFIXES="raw/dt=2025-01-01/ raw/dt=${today_utc}/" \
  FAKE_S3_DAILY_PREFIXES="None" \
  DUCKDB_BIN="${fake_bin}/duckdb" AWS_BIN="${fake_bin}/aws" \
  "$compact_sh" --bucket ib.wf-proxy-events-staging >/dev/null

aws_out_1g="$(cat "$aws_1g")"
assert_contains "$aws_out_1g" "AWS: s3 rm s3://ib.wf-proxy-events-staging/raw/dt=2025-01-01/ --recursive" "S3 mode should delete verified compacted raw/ prefix"
assert_not_contains "$aws_out_1g" "dt=${today_utc}" "S3 mode must not delete today UTC raw/"
pass "compact.sh S3 mode with --bucket override and aws s3 rm --recursive"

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

  # Compact closed day (2025-01-01), leave today_utc in raw/
  "$compact_sh" --local-dir "$data_real" >/dev/null
  [[ -f "${data_real}/daily/dt=2025-01-01/events.parquet" ]] || fail "real duckdb: parquet missing"
  [[ ! -d "${data_real}/raw/dt=2025-01-01" ]] || fail "real duckdb: compacted raw/ not deleted"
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

  # Empty bucket
  empty_real="${tmp_dir}/empty_real"
  mkdir -p "$empty_real"
  out="$( "$report_sh" "$query_sql" --local-dir "$empty_real" --csv )"
  assert_contains "$out" $'cnt\n0' "real duckdb: empty bucket count should be 0"

  pass "real duckdb end-to-end compaction, deduplication, and empty-glob tests"
else
  echo "SKIP: duckdb CLI not installed; ran offline contract tests only"
fi

echo "All ${passed} analytics tests passed."
