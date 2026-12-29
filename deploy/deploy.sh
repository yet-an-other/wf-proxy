#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 <staging|prod>" >&2
  echo "Optional: KUBE_CONTEXT=<ctx> SSH_HOST=<host|''> TUNNEL_LOCAL_PORT=<port> $0 <staging|prod>" >&2
  exit 1
}

if [[ $# -ne 1 ]]; then
  usage
fi

env_name="$1"
case "$env_name" in
  staging)
    KUBE_CONTEXT="${KUBE_CONTEXT:-watch-staging}"
    SSH_HOST="${SSH_HOST-watch-staging}"
    TUNNEL_LOCAL_PORT="${TUNNEL_LOCAL_PORT:-16443}"
    ;;
  prod)
    KUBE_CONTEXT="${KUBE_CONTEXT:-watch-prod}"
    SSH_HOST="${SSH_HOST-watch-prod}"
    TUNNEL_LOCAL_PORT="${TUNNEL_LOCAL_PORT:-26443}"
    ;;
  *) usage ;;
esac

required_cmds=(sops kubectl)
if [[ -n "$SSH_HOST" ]]; then
  required_cmds+=(ssh)
fi
for cmd in "${required_cmds[@]}"; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required command not found: $cmd" >&2
    exit 1
  fi
done

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
overlay_dir="${script_dir}/overlays/${env_name}"
sops_file="${overlay_dir}/${env_name}.sops.env"

if [[ ! -d "$overlay_dir" ]]; then
  echo "error: overlay directory not found: $overlay_dir" >&2
  exit 1
fi

if [[ ! -f "$sops_file" ]]; then
  echo "error: encrypted env file not found: $sops_file" >&2
  echo "hint: copy ${sops_file}.example, populate values, and encrypt with sops" >&2
  exit 1
fi

kubectl_args=()
if [[ -n "${KUBE_CONTEXT:-}" ]]; then
  kubectl_args+=(--context "$KUBE_CONTEXT")
fi

# Decrypt into a mode-0600 temp file outside the git repo and remove it on exit or signal.
tmp_env=""
tunnel_ctl=""
cleanup() {
  if [[ -n "$tunnel_ctl" && -S "$tunnel_ctl" ]]; then
    ssh -S "$tunnel_ctl" -O exit "$SSH_HOST" >/dev/null 2>&1 || true
    rm -f "$tunnel_ctl"
  fi
  if [[ -n "$tmp_env" && -f "$tmp_env" ]]; then
    rm -f "$tmp_env"
  fi
}
trap cleanup EXIT INT TERM

if [[ -n "$SSH_HOST" ]]; then
  # ControlMaster -f backgrounds only after auth and port-forward succeed.
  tunnel_ctl="$(umask 077 && mktemp -u "${TMPDIR:-/tmp}/wf-proxy-ssh-${env_name}.XXXXXX")"
  ssh -M -S "$tunnel_ctl" -f -N \
    -o ExitOnForwardFailure=yes \
    -o ServerAliveInterval=15 \
    -o ServerAliveCountMax=3 \
    -L "127.0.0.1:${TUNNEL_LOCAL_PORT}:127.0.0.1:6443" \
    "$SSH_HOST"
fi

tmp_env="$(umask 077 && mktemp "${TMPDIR:-/tmp}/wf-proxy-${env_name}.XXXXXX")"
sops --decrypt --input-type dotenv --output-type dotenv "$sops_file" > "$tmp_env"

kubectl "${kubectl_args[@]}" apply -f "${script_dir}/base/namespace.yaml"
kubectl "${kubectl_args[@]}" create secret generic wf-proxy-env \
  --namespace wf-proxy \
  --from-env-file="$tmp_env" \
  --dry-run=client -o yaml | kubectl "${kubectl_args[@]}" apply --server-side -f -

kubectl "${kubectl_args[@]}" apply -k "$overlay_dir"
kubectl "${kubectl_args[@]}" -n wf-proxy rollout status deployment/wf-proxy --timeout=120s
