#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 [--dry-run]" >&2
  echo "Optional: OBSERVABILITY_SOPS_FILE=<path> $0 [--dry-run]" >&2
  exit 1
}

dry_run=false
if [[ $# -eq 1 && "$1" == "--dry-run" ]]; then
  dry_run=true
elif [[ $# -ne 0 ]]; then
  usage
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
sops_file="${OBSERVABILITY_SOPS_FILE:-${script_dir}/observability.sops.env}"
folder_file="${script_dir}/folder.json"
dashboard_file="${script_dir}/dashboard-operations.json"

required_cmds=(jq)
if [[ "$dry_run" == false ]]; then
  required_cmds+=(sops curl)
fi
for cmd in "${required_cmds[@]}"; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required command not found: $cmd" >&2
    exit 1
  fi
done

load_dotenv() {
  local file="$1"
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    [[ -z "$line" || "$line" =~ ^[[:space:]]*# ]] && continue
    [[ "$line" != *=* ]] && continue
    local key="${line%%=*}"
    local val="${line#*=}"
    key="${key#"${key%%[![:space:]]*}"}"
    key="${key%"${key##*[![:space:]]}"}"
    [[ "$key" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    if [[ "$val" =~ ^\".*\"$ || "$val" =~ ^\'.*\'$ ]]; then
      val="${val:1:${#val}-2}"
    fi
    printf -v "$key" '%s' "$val"
  done < "$file"
}

tmp_env=""
cleanup() {
  if [[ -n "$tmp_env" && -f "$tmp_env" ]]; then
    rm -f "$tmp_env"
  fi
}
trap cleanup EXIT INT TERM

if [[ -f "$sops_file" ]]; then
  if ! command -v sops >/dev/null 2>&1; then
    echo "error: required command not found: sops" >&2
    exit 1
  fi
  tmp_env="$(umask 077 && mktemp "${TMPDIR:-/tmp}/wf-proxy-observability.XXXXXX")"
  sops --decrypt --input-type dotenv --output-type dotenv "$sops_file" > "$tmp_env"
  load_dotenv "$tmp_env"
elif [[ "$dry_run" == true ]]; then
  load_dotenv "${script_dir}/observability.sops.env.example"
else
  echo "error: encrypted env file not found: $sops_file" >&2
  echo "hint: copy ${script_dir}/observability.sops.env.example to ${sops_file}, populate values, and encrypt with sops" >&2
  exit 1
fi

require_var() {
  local name="$1"
  local val="${!name:-}"
  if [[ -z "$val" || "$val" == *REPLACE_ME* ]]; then
    echo "error: ${name} must be set (and not contain REPLACE_ME) in ${sops_file}" >&2
    exit 1
  fi
}

if [[ "$dry_run" == false ]]; then
  require_var GRAFANA_URL
  require_var GRAFANA_SERVICE_ACCOUNT_TOKEN
fi
require_var PROMETHEUS_DATASOURCE_UID
require_var LOKI_DATASOURCE_UID

GRAFANA_URL="${GRAFANA_URL%/}"

grafana_api() {
  local method="$1"
  local path="$2"
  local payload="${3:-}"
  shift 3 || true

  local curl_args=(
    --silent --show-error
    --request "$method"
    --header "Authorization: Bearer ${GRAFANA_SERVICE_ACCOUNT_TOKEN}"
    --header "Content-Type: application/json"
    --write-out $'\n%{http_code}'
  )
  while [[ $# -gt 0 ]]; do
    curl_args+=(--header "$1")
    shift
  done
  if [[ -n "$payload" ]]; then
    curl_args+=(--data "$payload")
  fi

  curl "${curl_args[@]}" "${GRAFANA_URL}${path}"
}

render_dashboard_payload() {
  local folder_uid="$1"
  jq --arg prom_uid "$PROMETHEUS_DATASOURCE_UID" \
     --arg loki_uid "$LOKI_DATASOURCE_UID" \
     --arg folder_uid "$folder_uid" \
     '
     walk(
       if type == "object" and (.uid? == "__PROMETHEUS_UID__") then
         .uid = $prom_uid
       elif type == "object" and (.uid? == "__LOKI_UID__") then
         .uid = $loki_uid
       else
         .
       end
     )
     | {dashboard: ., folderUid: $folder_uid, overwrite: true}
     ' "$dashboard_file"
}

sync_folder() {
  local payload folder_uid folder_title
  payload="$(jq -c . "$folder_file")"
  folder_uid="$(jq -er '.uid' <<< "$payload")"
  folder_title="$(jq -er '.title' <<< "$payload")"

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: folder ${folder_uid} (${folder_title}) validated"
    return 0
  fi

  local resp status body
  resp="$(grafana_api GET "/api/folders/${folder_uid}" "")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"

  if [[ "$status" == "200" ]]; then
    local update_payload
    update_payload="$(jq -cn --arg title "$folder_title" '{title: $title, overwrite: true}')"
    resp="$(grafana_api PUT "/api/folders/${folder_uid}" "$update_payload")"
  elif [[ "$status" == "404" ]]; then
    resp="$(grafana_api POST "/api/folders" "$payload")"
  else
    echo "error: GET /api/folders/${folder_uid} returned HTTP ${status}: ${body}" >&2
    exit 1
  fi

  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: syncing folder ${folder_uid} returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced folder: ${folder_uid} (${folder_title})"
}

sync_dashboard() {
  local folder_uid payload dash_uid dash_title
  folder_uid="$(jq -er '.uid' "$folder_file")"
  payload="$(render_dashboard_payload "$folder_uid")"

  if grep -qE '__PROMETHEUS_UID__|__LOKI_UID__' <<< "$payload"; then
    echo "error: unsubstituted datasource UID placeholder remains in dashboard payload" >&2
    exit 1
  fi

  dash_uid="$(jq -er '.dashboard.uid' <<< "$payload")"
  dash_title="$(jq -er '.dashboard.title' <<< "$payload")"

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: dashboard ${dash_uid} (${dash_title}) in folder ${folder_uid} validated"
    return 0
  fi

  local resp status body
  resp="$(grafana_api POST "/api/dashboards/db" "$payload")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: POST /api/dashboards/db returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced dashboard: ${dash_uid} (${dash_title}) -> $(jq -r '.url // "ok"' <<< "$body")"
}

sync_folder
sync_dashboard
