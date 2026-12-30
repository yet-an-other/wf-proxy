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
contact_point_file="${script_dir}/contact-point-ntfy.json"
notification_policy_file="${script_dir}/notification-policy.json"
alerts_file="${script_dir}/alerts-prod.json"
synthetic_check_file="${script_dir}/synthetic-check.json"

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
  require_var GRAFANA_SM_API_URL
  require_var GRAFANA_SM_TOKEN
  require_var NTFY_BEARER_TOKEN
fi
require_var PROMETHEUS_DATASOURCE_UID
require_var LOKI_DATASOURCE_UID

GRAFANA_URL="${GRAFANA_URL%/}"
GRAFANA_SM_API_URL="${GRAFANA_SM_API_URL%/}"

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

sm_api() {
  local method="$1"
  local path="$2"
  local payload="${3:-}"

  local curl_args=(
    --silent --show-error
    --request "$method"
    --header "Authorization: Bearer ${GRAFANA_SM_TOKEN}"
    --header "Content-Type: application/json"
    --write-out $'\n%{http_code}'
  )
  if [[ -n "$payload" ]]; then
    curl_args+=(--data "$payload")
  fi

  curl "${curl_args[@]}" "${GRAFANA_SM_API_URL}${path}"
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

sync_contact_point() {
  local token="${NTFY_BEARER_TOKEN:-dry-run-token}"
  local payload cp_uid cp_name
  payload="$(jq -c --arg token "$token" '
    walk(
      if type == "string" and . == "__NTFY_BEARER_TOKEN__" then
        $token
      else
        .
      end
    )
  ' "$contact_point_file")"

  if grep -q '__NTFY_BEARER_TOKEN__' <<< "$payload"; then
    echo "error: unsubstituted __NTFY_BEARER_TOKEN__ placeholder remains in contact point payload" >&2
    exit 1
  fi

  cp_uid="$(jq -er '.uid' <<< "$payload")"
  cp_name="$(jq -er '.name' <<< "$payload")"

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: contact point ${cp_uid} (${cp_name}) validated"
    return 0
  fi

  local resp status body exists
  resp="$(grafana_api GET "/api/v1/provisioning/contact-points" "")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: GET /api/v1/provisioning/contact-points returned HTTP ${status}: ${body}" >&2
    exit 1
  fi

  exists="$(jq -r --arg uid "$cp_uid" 'any(.[]; .uid == $uid)' <<< "$body")"
  if [[ "$exists" == "true" ]]; then
    resp="$(grafana_api PUT "/api/v1/provisioning/contact-points/${cp_uid}" "$payload" "X-Disable-Provenance: true")"
  else
    resp="$(grafana_api POST "/api/v1/provisioning/contact-points" "$payload" "X-Disable-Provenance: true")"
  fi

  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: syncing contact point ${cp_uid} returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced contact point: ${cp_uid} (${cp_name})"
}

sync_notification_policy() {
  local payload receiver cp_name
  payload="$(jq -c . "$notification_policy_file")"
  receiver="$(jq -er '.receiver' <<< "$payload")"
  cp_name="$(jq -er '.name' "$contact_point_file")"
  if [[ "$receiver" != "$cp_name" ]]; then
    echo "error: notification policy receiver (${receiver}) does not match contact point name (${cp_name})" >&2
    exit 1
  fi

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: notification policy (receiver=${receiver}) validated"
    return 0
  fi

  local resp status body
  resp="$(grafana_api PUT "/api/v1/provisioning/policies" "$payload" "X-Disable-Provenance: true")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: PUT /api/v1/provisioning/policies returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced notification policy: receiver=${receiver}"
}

sync_alerts() {
  local folder_uid payload group_title rule_count
  folder_uid="$(jq -er '.uid' "$folder_file")"
  payload="$(jq -c --arg prom_uid "$PROMETHEUS_DATASOURCE_UID" '
    walk(
      if type == "string" and . == "__PROMETHEUS_UID__" then
        $prom_uid
      else
        .
      end
    )
  ' "$alerts_file")"

  if grep -q '__PROMETHEUS_UID__' <<< "$payload"; then
    echo "error: unsubstituted __PROMETHEUS_UID__ placeholder remains in alerts payload" >&2
    exit 1
  fi

  group_title="$(jq -er '.title' <<< "$payload")"
  rule_count="$(jq -er '.rules | length' <<< "$payload")"
  if [[ "$(jq -er '.folderUid' <<< "$payload")" != "$folder_uid" ]]; then
    echo "error: alerts folderUid does not match folder.json uid (${folder_uid})" >&2
    exit 1
  fi

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: alert rule group ${group_title} (${rule_count} rules) in folder ${folder_uid} validated"
    return 0
  fi

  local resp status body
  resp="$(grafana_api PUT "/api/v1/provisioning/folder/${folder_uid}/rule-groups/${group_title}" "$payload" "X-Disable-Provenance: true")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: PUT rule-groups/${group_title} returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced alert rule group: ${group_title} (${rule_count} rules)"
}

sync_synthetic_check() {
  local base_payload job target
  base_payload="$(jq -c . "$synthetic_check_file")"
  job="$(jq -er '.job' <<< "$base_payload")"
  target="$(jq -er '.target' <<< "$base_payload")"

  if [[ "$dry_run" == true ]]; then
    echo "dry-run: synthetic check ${job} (${target}) validated"
    return 0
  fi

  local resp status body probe_id
  resp="$(sm_api GET "/api/v1/probe/list" "")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: GET /api/v1/probe/list returned HTTP ${status}: ${body}" >&2
    exit 1
  fi

  probe_id="$(jq -er '
    ([.[] | select(.online == true and .public == true and .name == "Frankfurt")][0]
      // [.[] | select(.online == true and .public == true and .name == "Amsterdam")][0])
    | .id
  ' <<< "$body")" || {
    echo "error: no online public Frankfurt or Amsterdam probe found in Synthetic Monitoring" >&2
    exit 1
  }

  local payload
  payload="$(jq -c --argjson probe_id "$probe_id" '.probes = [$probe_id]' <<< "$base_payload")"

  resp="$(sm_api GET "/api/v1/check/list" "")"
  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: GET /api/v1/check/list returned HTTP ${status}: ${body}" >&2
    exit 1
  fi

  local existing_id existing_tenant
  existing_id="$(jq -r --arg job "$job" '([.[] | select(.job == $job)][0].id) // empty' <<< "$body")"
  if [[ -n "$existing_id" ]]; then
    existing_tenant="$(jq -r --arg job "$job" '([.[] | select(.job == $job)][0].tenantId) // empty' <<< "$body")"
    if [[ -n "$existing_tenant" ]]; then
      payload="$(jq -c --argjson id "$existing_id" --argjson tenantId "$existing_tenant" '.id = $id | .tenantId = $tenantId' <<< "$payload")"
    else
      payload="$(jq -c --argjson id "$existing_id" '.id = $id' <<< "$payload")"
    fi
    resp="$(sm_api POST "/api/v1/check/update" "$payload")"
  else
    resp="$(sm_api POST "/api/v1/check/add" "$payload")"
  fi

  status="${resp##*$'\n'}"
  body="${resp%$'\n'*}"
  if [[ "$status" -lt 200 || "$status" -ge 300 ]]; then
    echo "error: syncing synthetic check ${job} returned HTTP ${status}: ${body}" >&2
    exit 1
  fi
  echo "synced synthetic check: ${job} (${target}, probe=${probe_id})"
}

sync_folder
sync_dashboard
sync_contact_point
sync_notification_policy
sync_alerts
sync_synthetic_check
