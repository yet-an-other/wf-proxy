# Shared by report.sh and compact.sh after parsing storage options.
# shellcheck shell=bash
# shellcheck disable=SC2034,SC2154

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
  [[ -n "$local_dir" ]] || { echo "error: refusing filesystem root" >&2; exit 1; }
  data_root="$local_dir"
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

declare -A daily_set=()
raw_dts=()
load_partitions() {
  local daily_list raw_list dt
  daily_list="$(list_partitions daily)"
  raw_list="$(list_partitions raw)"
  while IFS= read -r dt; do
    [[ -n "$dt" ]] && daily_set["$dt"]=1
  done <<< "$daily_list"
  if [[ -n "$raw_list" ]]; then
    mapfile -t raw_dts <<< "$raw_list"
  fi
}
