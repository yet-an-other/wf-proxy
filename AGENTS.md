## Agent skills

### Issue tracker

Issues and specs live in GitHub Issues for `yet-an-other/wf-proxy`, managed with the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

The five default triage roles, each label named after its role. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

### Specification and runbook

Read `docs/spec.md` before implementing code, deployment manifests, observability config, or analytics queries. Operational staging checks, DNS cutover, rollback, and old-cluster retirement live in `docs/runbook.md`.

### Go module layout

The Go module (`go.mod`, `cmd/wf-proxy/`, `internal/`) lives under `src/`. Run Go commands from `src/` or with `go -C src ...` (for example `go -C src test -race ./...` and `go -C src run ./cmd/wf-proxy`).
