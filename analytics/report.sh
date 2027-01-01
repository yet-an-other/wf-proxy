#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat >&2 <<EOF
Usage: $0 [view|all] [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--app twf|ya-watchface|all] [--csv] [--html [out.html]] [--publish] [--publish-path <stem>] [--no-overwrite] [--compact] [--bucket <name>] [--profile <name>] [--local-dir <dir>]
EOF
  exit 1
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
sql_dir="${script_dir}/sql"

view=""
from_date=""
to_date=""
app_filter="all"
csv_mode=false
html_mode=false
html_out=""
publish_mode=false
publish_path="wf-proxy/analytics/watch-usage"
publish_path_explicit=false
no_overwrite=false
compact_first=false
bucket="${S3_BUCKET:-ib.wf-proxy-events}"
aws_profile="${AWS_PROFILE:-}"
local_dir="${ANALYTICS_DATA_ROOT:-}"
duckdb_bin="${DUCKDB_BIN:-duckdb}"
aws_bin="${AWS_BIN:-aws}"
python_bin="${PYTHON_BIN:-python3}"
pubhub_bin="${PUBHUB_BIN:-pubhub}"
compact_sh="${COMPACT_SH:-${script_dir}/compact.sh}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --from)
      [[ $# -ge 2 ]] || usage
      from_date="$2"
      shift 2
      ;;
    --to)
      [[ $# -ge 2 ]] || usage
      to_date="$2"
      shift 2
      ;;
    --app)
      [[ $# -ge 2 ]] || usage
      app_filter="$2"
      shift 2
      ;;
    --csv)
      csv_mode=true
      shift
      ;;
    --html)
      html_mode=true
      if [[ $# -ge 2 && "$2" != -* ]]; then
        html_out="$2"
        shift 2
      else
        html_out="watch-usage-report.html"
        shift
      fi
      ;;
    --publish)
      publish_mode=true
      html_mode=true
      shift
      ;;
    --publish-path)
      [[ $# -ge 2 ]] || usage
      publish_path="$2"
      publish_path_explicit=true
      shift 2
      ;;
    --no-overwrite)
      no_overwrite=true
      shift
      ;;
    --compact)
      compact_first=true
      shift
      ;;
    --bucket)
      [[ $# -ge 2 ]] || usage
      bucket="$2"
      shift 2
      ;;
    --profile)
      [[ $# -ge 2 ]] || usage
      aws_profile="$2"
      shift 2
      ;;
    --local-dir)
      [[ $# -ge 2 ]] || usage
      local_dir="$2"
      shift 2
      ;;
    -h|--help)
      usage
      ;;
    -*)
      echo "error: unknown option: $1" >&2
      usage
      ;;
    *)
      if [[ -n "$view" ]]; then
        echo "error: unexpected extra argument: $1" >&2
        usage
      fi
      view="$1"
      shift
      ;;
  esac
done

if [[ "$html_mode" == true ]]; then
  if [[ "$csv_mode" == true ]]; then
    echo "error: --html/--publish cannot be combined with --csv" >&2
    exit 1
  fi
  if [[ -n "$view" && "$view" != "all" ]]; then
    echo "error: --html/--publish always builds the full report (got view: $view)" >&2
    exit 1
  fi
fi

view="${view:-all}"
if [[ -z "$to_date" ]]; then
  to_date="$(date -u +%Y-%m-%d)"
fi
if [[ ! "$to_date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
  echo "error: --to must be YYYY-MM-DD (got: $to_date)" >&2
  exit 1
fi
if [[ -z "$from_date" ]]; then
  # 30 inclusive UTC days ending on to_date.
  from_date="$(date -u -d "${to_date} - 29 days" +%Y-%m-%d)"
fi
if [[ ! "$from_date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
  echo "error: --from must be YYYY-MM-DD (got: $from_date)" >&2
  exit 1
fi
if [[ "$from_date" > "$to_date" ]]; then
  echo "error: --from (${from_date}) must not be after --to (${to_date})" >&2
  exit 1
fi
case "$app_filter" in
  all|twf|ya-watchface) ;;
  *)
    echo "error: --app must be one of twf, ya-watchface, all (got: $app_filter)" >&2
    exit 1
    ;;
esac

validate_publish_path() {
  local raw="$1"
  local stem="${raw%.html}"
  if [[ ${#raw} -gt 200 || -z "$stem" ]]; then
    echo "error: invalid --publish-path: $raw" >&2
    exit 1
  fi
  IFS='/' read -r -a segs <<< "$stem"
  if [[ ${#segs[@]} -lt 2 ]]; then
    echo "error: --publish-path must include project and artifact name (got: $raw)" >&2
    exit 1
  fi
  local seg
  for seg in "${segs[@]}"; do
    if [[ ! "$seg" =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || [[ ${#seg} -gt 63 ]] || [[ "$seg" == "index" ]] || [[ "$seg" == "cdn-cgi" ]]; then
      echo "error: invalid --publish-path segment '${seg}' in '${raw}'" >&2
      exit 1
    fi
  done
}

if [[ "$publish_mode" == true ]]; then
  validate_publish_path "$publish_path"
  if [[ "$publish_path_explicit" == false ]]; then
    if [[ -n "$local_dir" || "$bucket" != "ib.wf-proxy-events" ]]; then
      echo "error: refusing to publish non-production source (${local_dir:-s3://$bucket}) to default prod path '${publish_path}'; pass --bucket ib.wf-proxy-events or an explicit --publish-path" >&2
      exit 1
    fi
  fi
fi

sql_quote() {
  printf "'%s'" "${1//\'/\'\'}"
}

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "error: required command not found: $1" >&2
    exit 1
  fi
}

run_aws() {
  if [[ -n "$aws_profile" ]]; then
    # Unset ambient write-only AWS_ACCESS_KEY_ID/SECRET (e.g. from .env.local) so the profile wins.
    env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u AWS_SESSION_TOKEN \
      AWS_PROFILE="$aws_profile" "$aws_bin" "$@"
  else
    "$aws_bin" "$@"
  fi
}

build_s3_prelude() {
  local creds key_id="" secret_key="" session_token="" line
  creds="$(run_aws configure export-credentials --format env-no-export)" || {
    echo "error: failed to export AWS credentials (profile=${aws_profile:-default})" >&2
    exit 1
  }
  while IFS= read -r line; do
    case "$line" in
      AWS_ACCESS_KEY_ID=*) key_id="${line#*=}" ;;
      AWS_SECRET_ACCESS_KEY=*) secret_key="${line#*=}" ;;
      AWS_SESSION_TOKEN=*) session_token="${line#*=}" ;;
    esac
  done <<< "$creds"
  if [[ -z "$key_id" || -z "$secret_key" ]]; then
    echo "error: AWS credentials missing KEY_ID or SECRET (profile=${aws_profile:-default})" >&2
    exit 1
  fi
  local token_clause=""
  if [[ -n "$session_token" ]]; then
    token_clause=", SESSION_TOKEN $(sql_quote "$session_token")"
  fi
  printf "LOAD httpfs;\nCREATE SECRET (TYPE s3, PROVIDER config, KEY_ID %s, SECRET %s%s, REGION 'eu-central-1');\n" \
    "$(sql_quote "$key_id")" "$(sql_quote "$secret_key")" "$token_clause"
}

require_cmd "$duckdb_bin"
if [[ "$html_mode" == true ]]; then
  require_cmd "$python_bin"
fi
if [[ "$publish_mode" == true ]]; then
  require_cmd "$pubhub_bin"
fi

if [[ -z "$local_dir" ]]; then
  require_cmd "$aws_bin"
  if [[ ! "$bucket" =~ ^[A-Za-z0-9._-]+$ ]]; then
    echo "error: invalid S3 bucket name: $bucket" >&2
    exit 1
  fi
  if [[ -z "$aws_profile" ]]; then
    if "$aws_bin" configure list-profiles 2>/dev/null | grep -Fxq "wf-proxy-events"; then
      aws_profile="wf-proxy-events"
    fi
  fi
  data_root="s3://${bucket}"
else
  local_dir="${local_dir%/}"
  data_root="$local_dir"
fi

if [[ "$compact_first" == true ]]; then
  compact_args=()
  if [[ -n "$local_dir" ]]; then
    compact_args+=(--local-dir "$local_dir")
  else
    compact_args+=(--bucket "$bucket")
    if [[ -n "$aws_profile" ]]; then
      compact_args+=(--profile "$aws_profile")
    fi
  fi
  "$compact_sh" "${compact_args[@]}" >&2
fi

resolve_sql_files() {
  if [[ "$view" == "all" ]]; then
    if [[ -d "$sql_dir" ]]; then
      local f
      for f in "${sql_dir}"/*.sql; do
        [[ -f "$f" ]] && printf '%s\n' "$f"
      done | LC_ALL=C sort
    fi
    return 0
  fi

  if [[ -f "$view" ]]; then
    printf '%s\n' "$view"
    return 0
  fi

  local candidate
  for candidate in \
    "${sql_dir}/${view}" \
    "${sql_dir}/${view}.sql" \
    "${sql_dir}/${view}"_*.sql \
    "${sql_dir}"/*_"${view}".sql; do
    if [[ -f "$candidate" ]]; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done

  echo "error: SQL view not found: ${view}" >&2
  exit 1
}

sql_files_out="$(resolve_sql_files)"
sql_files=()
if [[ -n "$sql_files_out" ]]; then
  mapfile -t sql_files <<< "$sql_files_out"
fi
if [[ "${#sql_files[@]}" -eq 0 ]]; then
  echo "error: no SQL view files found in ${sql_dir}" >&2
  exit 1
fi

list_partitions() {
  local prefix="$1"
  if [[ -n "$local_dir" ]]; then
    local base="${local_dir}/${prefix}"
    [[ -d "$base" ]] || return 0
    local dir dt
    for dir in "${base}"/dt=*; do
      [[ -d "$dir" ]] || continue
      dt="${dir##*/dt=}"
      [[ "$dt" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || continue
      if [[ "$prefix" == "raw" ]]; then
        compgen -G "${dir}/*.ndjson.gz" >/dev/null || continue
      elif [[ "$prefix" == "daily" ]]; then
        [[ -f "${dir}/events.parquet" ]] || continue
      fi
      printf '%s\n' "$dt"
    done | LC_ALL=C sort -u
  else
    local out
    out="$(run_aws s3api list-objects-v2 \
      --bucket "$bucket" \
      --prefix "${prefix}/" \
      --delimiter "/" \
      --query 'CommonPrefixes[].Prefix' \
      --output text)" || return 1
    [[ -n "$out" && "$out" != "None" ]] || return 0
    local item
    for item in $out; do
      if [[ "$item" =~ ^${prefix}/dt=([0-9]{4}-[0-9]{2}-[0-9]{2})/$ ]]; then
        printf '%s\n' "${BASH_REMATCH[1]}"
      fi
    done | LC_ALL=C sort -u
  fi
}

daily_list="$(list_partitions "daily")"
raw_list="$(list_partitions "raw")"
daily_dts=()
if [[ -n "$daily_list" ]]; then
  mapfile -t daily_dts <<< "$daily_list"
fi
raw_dts=()
if [[ -n "$raw_list" ]]; then
  mapfile -t raw_dts <<< "$raw_list"
fi

declare -A daily_set=()
for dt in "${daily_dts[@]}"; do
  [[ -n "$dt" ]] && daily_set["$dt"]=1
done

uncompacted_raw_globs=()
for dt in "${raw_dts[@]}"; do
  [[ -n "$dt" ]] || continue
  if [[ -z "${daily_set[$dt]:-}" ]]; then
    uncompacted_raw_globs+=("$(sql_quote "${data_root}/raw/dt=${dt}/*.ndjson.gz")")
  fi
done

has_daily=false
if [[ "${#daily_dts[@]}" -gt 0 ]]; then
  has_daily=true
fi
has_uncompacted_raw=false
if [[ "${#uncompacted_raw_globs[@]}" -gt 0 ]]; then
  has_uncompacted_raw=true
fi

build_events_view_sql() {
  local s3_prelude=""
  if [[ -z "$local_dir" ]]; then
    s3_prelude="$(build_s3_prelude)"
  fi

  local daily_sql=""
  if [[ "$has_daily" == true ]]; then
    daily_sql="SELECT * FROM read_parquet($(sql_quote "${data_root}/daily/dt=*/events.parquet"), union_by_name=true, hive_partitioning=true)"
  fi

  local raw_sql=""
  if [[ "$has_uncompacted_raw" == true ]]; then
    local joined_globs
    joined_globs="$(IFS=,; printf '%s' "${uncompacted_raw_globs[*]}")"
    raw_sql="SELECT * FROM read_json_auto([${joined_globs}], format='newline_delimited', union_by_name=true, hive_partitioning=true)"
  fi

  local base_select=""
  if [[ "$has_daily" == true && "$has_uncompacted_raw" == true ]]; then
    base_select="${daily_sql}
UNION ALL BY NAME
${raw_sql}"
  elif [[ "$has_daily" == true ]]; then
    base_select="${daily_sql}"
  elif [[ "$has_uncompacted_raw" == true ]]; then
    base_select="${raw_sql}"
  else
    # Empty-bucket fallback preserving all 33 WatchUsageEvent columns + dt partition.
    base_select="SELECT
  CAST(NULL AS VARCHAR) AS request_id,
  CAST(NULL AS TIMESTAMP) AS request_time,
  CAST(NULL AS VARCHAR) AS device_id,
  CAST(NULL AS VARCHAR) AS app_name,
  CAST(NULL AS VARCHAR) AS device_name,
  CAST(NULL AS VARCHAR) AS face_version,
  CAST(NULL AS VARCHAR) AS framework_version,
  CAST(NULL AS VARCHAR) AS ciq_version,
  CAST(NULL AS DOUBLE) AS lat,
  CAST(NULL AS DOUBLE) AS lon,
  CAST(NULL AS VARCHAR) AS location_display_name,
  CAST(NULL AS VARCHAR) AS locality_name,
  CAST(NULL AS VARCHAR) AS country_name,
  CAST(NULL AS VARCHAR) AS country_code,
  CAST(NULL AS VARCHAR) AS weather_provider_requested,
  CAST(NULL AS VARCHAR) AS weather_provider,
  CAST(NULL AS VARCHAR) AS icon,
  CAST(NULL AS DOUBLE) AS temperature,
  CAST(NULL AS DOUBLE) AS temperature_high,
  CAST(NULL AS DOUBLE) AS temperature_low,
  CAST(NULL AS DOUBLE) AS wind_speed,
  CAST(NULL AS DOUBLE) AS precip_probability,
  CAST(NULL AS DOUBLE) AS humidity,
  CAST(NULL AS DOUBLE) AS pressure,
  CAST(NULL AS VARCHAR) AS base_currency,
  CAST(NULL AS VARCHAR) AS target_currency,
  CAST(NULL AS DOUBLE) AS exchange_rate,
  CAST(NULL AS VARCHAR) AS exchange_provider,
  CAST(NULL AS INTEGER) AS http_status,
  CAST(NULL AS BIGINT) AS duration_ms,
  CAST(NULL AS VARCHAR) AS location_source,
  CAST(NULL AS VARCHAR) AS weather_source,
  CAST(NULL AS VARCHAR) AS exchange_source,
  CAST(NULL AS DATE) AS dt
WHERE FALSE"
  fi

  local app_where=""
  if [[ "$app_filter" != "all" ]]; then
    app_where="WHERE COALESCE(app_name, 'ya-watchface') = $(sql_quote "$app_filter")"
  fi

  cat <<EOF
.output /dev/null
SET TimeZone = 'UTC';
${s3_prelude}
CREATE TEMP VIEW report_params AS
SELECT
  DATE $(sql_quote "$from_date") AS from_date,
  DATE $(sql_quote "$to_date") AS to_date,
  $(sql_quote "$app_filter") AS app_filter;

CREATE TEMP VIEW events_all AS
${base_select};

CREATE TEMP VIEW events AS
SELECT * FROM events_all
${app_where};
.output
EOF
}

prelude_sql="$(build_events_view_sql)"

if [[ "$html_mode" == true ]]; then
  tmp_work="$(mktemp -d "${TMPDIR:-/tmp}/wf-proxy-report.XXXXXX")"
  trap 'rm -rf "$tmp_work"' EXIT

  if [[ -n "$html_out" ]]; then
    target_html="$html_out"
  else
    target_html="${tmp_work}/watch-usage.html"
  fi
  if [[ "$publish_mode" == true && "$target_html" != *.html ]]; then
    echo "error: HTML output file for --publish must end in .html (got: $target_html)" >&2
    exit 1
  fi

  generated_at_utc="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  source_label="${local_dir:-s3://${bucket}}"
  "$python_bin" -c '
import json, sys
meta = {
    "generated_at_utc": sys.argv[1],
    "from_date": sys.argv[2],
    "to_date": sys.argv[3],
    "source_label": sys.argv[4],
    "default_app": sys.argv[5],
}
with open(sys.argv[6], "w", encoding="utf-8") as f:
    json.dump(meta, f)
' "$generated_at_utc" "$from_date" "$to_date" "$source_label" "$app_filter" "${tmp_work}/meta.json"

  # Single-pass DuckDB session: materialize needed columns once, then export all views for all 3 app slices.
  batch_sql="${tmp_work}/export.sql"
  {
    printf '%s\n' "$prelude_sql"
    cat <<'EOF'
.output /dev/null
CREATE TEMP TABLE base_events AS
SELECT
  device_id,
  app_name,
  request_time,
  device_name,
  face_version,
  location_display_name,
  country_code,
  country_name,
  lat,
  lon,
  weather_provider,
  exchange_provider,
  location_source,
  weather_source,
  exchange_source,
  base_currency,
  target_currency,
  http_status,
  duration_ms
FROM events_all;
EOF
    for slice in all ya-watchface twf; do
      mkdir -p "${tmp_work}/${slice}"
      if [[ "$slice" == "all" ]]; then
        printf 'CREATE OR REPLACE TEMP VIEW events AS SELECT * FROM base_events;\n'
      else
        printf "CREATE OR REPLACE TEMP VIEW events AS SELECT * FROM base_events WHERE COALESCE(app_name, 'ya-watchface') = %s;\n" "$(sql_quote "$slice")"
      fi
      cat <<EOF
COPY (
  SELECT
    COUNT(*) AS total_requests,
    COUNT(DISTINCT device_id) AS total_devices,
    COUNT(*) FILTER (WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)) AS range_requests,
    COUNT(DISTINCT device_id) FILTER (WHERE request_time::DATE BETWEEN (SELECT from_date FROM report_params) AND (SELECT to_date FROM report_params)) AS range_devices
  FROM events
) TO $(sql_quote "${tmp_work}/${slice}/summary.json") (FORMAT JSON, ARRAY true);
EOF
      for sql_file in "${sql_files[@]}"; do
        vname="$(basename "$sql_file" .sql)"
        # Strip trailing semicolon and whitespace so COPY (...) wraps cleanly.
        vsql="$(sed -e ':a' -e '/^[[:space:]]*$/{$d;N;ba' -e '}' "$sql_file" | sed '$s/;[[:space:]]*$//')"
        printf 'COPY (\n%s\n) TO %s (FORMAT JSON, ARRAY true);\n' \
          "$vsql" "$(sql_quote "${tmp_work}/${slice}/${vname}.json")"
      done
    done
    printf '.output\n'
  } > "$batch_sql"

  "$duckdb_bin" -batch < "$batch_sql"
  "$python_bin" "${script_dir}/render_html.py" "$tmp_work" "$target_html"

  if [[ "$publish_mode" == true ]]; then
    pub_desc="Standalone watch usage analytics report (${from_date} to ${to_date} UTC, generated ${generated_at_utc}) from wf-proxy S3 Watch Usage Events."
    pub_args=(publish "$target_html" "$publish_path" -d "$pub_desc")
    if [[ "$no_overwrite" == true ]]; then
      pub_args+=(--no-overwrite)
    fi
    pub_url="$("$pubhub_bin" "${pub_args[@]}")"
    project_slug="${publish_path%%/*}"
    "$pubhub_bin" describe-project "$project_slug" \
      "Stateless Go proxy for Garmin watch faces serving weather, location, and exchange rates with S3 usage analytics." \
      >/dev/null 2>&1 || echo "warning: pubhub describe-project skipped or failed for ${project_slug}" >&2
    printf '%s\n' "$pub_url"
    echo "Published (public, unlisted): ${pub_url}" >&2
  else
    printf '%s\n' "$target_html"
  fi
  exit 0
fi

duckdb_args=(-batch)
if [[ "$csv_mode" == true ]]; then
  duckdb_args+=(-csv)
fi

for sql_file in "${sql_files[@]}"; do
  if [[ "${#sql_files[@]}" -gt 1 && "$csv_mode" == false ]]; then
    printf '\n=== %s ===\n' "$(basename "$sql_file" .sql)"
  fi
  { printf '%s\n' "$prelude_sql"; cat "$sql_file"; } | "$duckdb_bin" "${duckdb_args[@]}"
done
