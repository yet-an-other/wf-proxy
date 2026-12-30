#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 [--bucket <name>] [--profile <name>] [--local-dir <dir>]" >&2
  exit 1
}

bucket="${S3_BUCKET:-ib.wf-proxy-events}"
aws_profile="${AWS_PROFILE:-}"
local_dir="${ANALYTICS_DATA_ROOT:-}"
duckdb_bin="${DUCKDB_BIN:-duckdb}"
aws_bin="${AWS_BIN:-aws}"

while [[ $# -gt 0 ]]; do
  case "$1" in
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
    *)
      echo "error: unknown argument: $1" >&2
      usage
      ;;
  esac
done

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
else
  local_dir="${local_dir%/}"
fi

# Eligible UTC partitions are strictly older than (now_utc - 30m)::date.
cutoff_date="$(date -u -d '30 minutes ago' +%Y-%m-%d)"

s3_prelude=""
if [[ -z "$local_dir" ]]; then
  s3_prelude="$(build_s3_prelude)"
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

run_duckdb() {
  local sql="$1"
  # Pipe SQL via stdin so S3 credentials never appear in process argv.
  printf '%s\n' "$sql" | "$duckdb_bin" -batch -noheader -list
}

raw_list="$(list_partitions "raw")"
daily_list="$(list_partitions "daily")"
mapfile -t raw_dts <<< "$raw_list"
mapfile -t daily_dts <<< "$daily_list"

declare -A daily_set=()
for dt in "${daily_dts[@]}"; do
  [[ -n "$dt" ]] && daily_set["$dt"]=1
done

compacted=0
skipped=0
failed=0

for dt in "${raw_dts[@]}"; do
  [[ -n "$dt" ]] || continue
  if [[ ! "$dt" < "$cutoff_date" ]]; then
    skipped=$((skipped + 1))
    continue
  fi
  if [[ -n "${daily_set[$dt]:-}" ]]; then
    skipped=$((skipped + 1))
    continue
  fi

  if [[ -n "$local_dir" ]]; then
    raw_glob="${local_dir}/raw/dt=${dt}/*.ndjson.gz"
    daily_dir="${local_dir}/daily/dt=${dt}"
    daily_parquet="${daily_dir}/events.parquet"
    mkdir -p "$daily_dir"
  else
    raw_glob="s3://${bucket}/raw/dt=${dt}/*.ndjson.gz"
    daily_parquet="s3://${bucket}/daily/dt=${dt}/events.parquet"
  fi

  raw_glob_sql="$(sql_quote "$raw_glob")"
  daily_parquet_sql="$(sql_quote "$daily_parquet")"

  echo "compacting dt=${dt}: ${raw_glob} -> ${daily_parquet}"

  copy_sql="${s3_prelude}
COPY (
  SELECT * FROM read_json_auto(${raw_glob_sql}, format='newline_delimited', union_by_name=true, hive_partitioning=false)
) TO ${daily_parquet_sql} (FORMAT PARQUET, COMPRESSION ZSTD);"

  if ! run_duckdb "$copy_sql" >/dev/null; then
    echo "error: failed to write ${daily_parquet}; leaving raw/dt=${dt}/ untouched" >&2
    failed=$((failed + 1))
    continue
  fi

  verify_sql="${s3_prelude}
SELECT
  (SELECT COUNT(*) FROM read_json_auto(${raw_glob_sql}, format='newline_delimited', union_by_name=true, hive_partitioning=false)) AS raw_count,
  (SELECT COUNT(*) FROM read_parquet(${daily_parquet_sql})) AS parquet_count;"

  cleanup_unverified_parquet() {
    if [[ -n "$local_dir" ]]; then
      rm -f "$daily_parquet"
    else
      run_aws s3 rm "$daily_parquet" >/dev/null 2>&1 || true
    fi
  }

  counts="$(run_duckdb "$verify_sql" | tail -n 1)" || {
    echo "error: count verification query failed for dt=${dt}; removing unverified parquet and leaving raw/dt=${dt}/ untouched" >&2
    cleanup_unverified_parquet
    failed=$((failed + 1))
    continue
  }

  raw_count="${counts%%|*}"
  parquet_count="${counts#*|}"
  if [[ "$counts" != *"|"* || ! "$raw_count" =~ ^[0-9]+$ || ! "$parquet_count" =~ ^[0-9]+$ ]]; then
    echo "error: unexpected count verification output for dt=${dt}: '${counts}'; removing unverified parquet and leaving raw/dt=${dt}/ untouched" >&2
    cleanup_unverified_parquet
    failed=$((failed + 1))
    continue
  fi

  if [[ "$raw_count" != "$parquet_count" ]]; then
    echo "error: count mismatch for dt=${dt} (raw=${raw_count}, parquet=${parquet_count}); removing unverified parquet and leaving raw/dt=${dt}/ untouched" >&2
    cleanup_unverified_parquet
    failed=$((failed + 1))
    continue
  fi

  if [[ -n "$local_dir" ]]; then
    rm -rf "${local_dir}/raw/dt=${dt}"
  else
    run_aws s3 rm "s3://${bucket}/raw/dt=${dt}/" --recursive >/dev/null
  fi

  echo "compacted dt=${dt}: ${parquet_count} events verified, raw/dt=${dt}/ removed"
  compacted=$((compacted + 1))
done

echo "done: compacted=${compacted} skipped=${skipped} failed=${failed} (cutoff<${cutoff_date})"
if [[ "$failed" -gt 0 ]]; then
  exit 1
fi
