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

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=analytics/partitions.sh
source "$script_dir/partitions.sh"
require_cmd "$duckdb_bin"

# Stage on the destination filesystem so readers see only verified Parquet.
s3_prelude=""
if [[ -n "$local_dir" ]]; then
  mkdir -p "$local_dir/daily"
  exec 9< "$local_dir/daily"
  flock -n 9 || { echo "error: another compaction is running" >&2; exit 1; }
  work="$(mktemp -d "$local_dir/daily/.compact.XXXXXXXX")"
else
  s3_prelude="$(build_s3_prelude)"
  work="$(mktemp -d "${TMPDIR:-/tmp}/wf-compact.XXXXXXXX")"
fi
trap 'rm -rf -- "$work"' EXIT
staged="$work/events.parquet"

# The sink never changes a batch under an existing key. Read and retire the
# same keys, even if a delayed retry arrives while DuckDB is running.
snapshot_raw() {
  local prefix="raw/dt=$1/" listing key path
  raw_keys=()
  if [[ -n "$local_dir" ]]; then
    for path in "$local_dir/$prefix"*.ndjson.gz; do
      [[ -f "$path" ]] && raw_keys+=("$prefix${path##*/}")
    done
  else
    listing="$(run_aws s3api list-objects-v2 --bucket "$bucket" --prefix "$prefix" \
      --delimiter / --query 'Contents[].Key' --output text)"
    while IFS= read -r key; do
      [[ "$key" == "$prefix"*.ndjson.gz ]] && raw_keys+=("$key")
    done <<< "${listing//$'\t'/$'\n'}"
  fi
  raw_sql=()
  for key in "${raw_keys[@]}"; do
    # Reject DuckDB glob characters and AWS shorthand delimiters.
    if [[ ! "${key#"$prefix"}" =~ ^[a-zA-Z0-9._-]+\.ndjson\.gz$ ]]; then
      echo "error: invalid raw batch name under $prefix" >&2
      exit 1
    fi
    raw_sql+=("$(sql_quote "$data_root/$key")")
  done
}

delete_snapshot() {
  local key offset objects errors
  if [[ -n "$local_dir" ]]; then
    for key in "${raw_keys[@]}"; do
      rm -- "$local_dir/$key"
    done
    rmdir --ignore-fail-on-non-empty "$local_dir/raw/dt=$1"
  else
    for ((offset=0; offset<${#raw_keys[@]}; offset+=1000)); do
      printf -v objects '{Key=%s},' "${raw_keys[@]:offset:1000}"
      # shellcheck disable=SC2016 # Backticks are JMESPath literals.
      errors="$(run_aws s3api delete-objects --bucket "$bucket" \
        --delete "Objects=[${objects%,}],Quiet=true" --query 'length(Errors || `[]`)' --output text)"
      [[ "$errors" == 0 ]] || { echo "error: failed to delete raw batches for $1" >&2; exit 1; }
    done
  fi
}

load_partitions
cutoff_date="$(date -u -d '30 minutes ago' +%Y-%m-%d)"
compacted=0
skipped=0
failed=0
for dt in "${raw_dts[@]}"; do
  if [[ ! "$dt" < "$cutoff_date" ]]; then
    skipped=$((skipped + 1))
    continue
  fi
  snapshot_raw "$dt"
  [[ ${#raw_keys[@]} -gt 0 ]] || continue

  daily_key="daily/dt=$dt/events.parquet"
  condition=(--if-none-match '*')
  merge="SELECT * FROM incoming"
  if [[ -n "${daily_set[$dt]:-}" ]]; then
    if [[ -z "$local_dir" ]]; then
      etag="$(run_aws s3api head-object --bucket "$bucket" --key "$daily_key" --query ETag --output text)"
      condition=(--if-match "$etag")
    fi
    # A retry after publication can include both new and already copied events.
    merge="WITH prior AS (SELECT * FROM read_parquet($(sql_quote "$data_root/$daily_key"), hive_partitioning=false))
SELECT * FROM prior
UNION ALL BY NAME
SELECT * FROM incoming ANTI JOIN prior USING (request_id, request_time)"
  fi

  echo "compacting dt=$dt: ${#raw_keys[@]} raw batches"
  inputs="$(IFS=,; printf '%s' "${raw_sql[*]}")"
  sql="$s3_prelude
CREATE TEMP VIEW incoming AS
  SELECT * FROM read_json_auto([$inputs], format='newline_delimited', union_by_name=true, hive_partitioning=false);
CREATE TEMP TABLE merged AS $merge;
COPY (SELECT * FROM merged) TO $(sql_quote "$staged") (FORMAT PARQUET, COMPRESSION ZSTD);
SELECT (SELECT COUNT(*) FROM merged) AS raw_count,
       (SELECT COUNT(*) FROM read_parquet($(sql_quote "$staged"), hive_partitioning=false)) AS parquet_count;"

  if ! counts="$(printf '%s\n' "$sql" | "$duckdb_bin" -batch -bail -noheader -list | tail -n 1)" ||
     [[ ! "$counts" =~ ^[0-9]+\|[0-9]+$ || "${counts%%|*}" != "${counts#*|}" ]]; then
    echo "error: failed to write or verify dt=$dt; leaving daily and raw untouched" >&2
    failed=$((failed + 1))
    continue
  fi

  if [[ -n "$local_dir" ]]; then
    mkdir -p "$local_dir/daily/dt=$dt"
    mv -- "$staged" "$local_dir/$daily_key"
  else
    run_aws s3api put-object --bucket "$bucket" --key "$daily_key" --body "$staged" "${condition[@]}" >/dev/null
  fi
  delete_snapshot "$dt"
  echo "compacted dt=$dt: ${counts#*|} events verified"
  compacted=$((compacted + 1))
done

echo "done: compacted=${compacted} skipped=${skipped} failed=${failed} (cutoff<${cutoff_date})"
[[ "$failed" == 0 ]]
