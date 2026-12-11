# ANVIL ticket status

Source of truth for tickets: [DESIGN.md](DESIGN.md) §19. Update this file as work lands.

## P0 — Fork hygiene: done

| Ticket | Status | Evidence |
|---|---|---|
| ANV-001 Rename the fork | Done (account display is still `ARTEX`; follow-up ANV-006) | Module `github.com/arbaz-wft/anvil`, binary `anvil`, UI/README branded, title "ANVIL — Autonomous Engineering Console" |
| ANV-002 Go module rename | Done | `go mod edit -module github.com/arbaz-wft/anvil`, imports updated, build green |
| ANV-003 CI | Done | `.github/workflows/anvil-ci.yml` (build, vet, targeted tests) |
| ANV-004 Slice 1 + test | Done | `agent/chat_code_workspace_test.go` (2 tests, 11 subtests) |
| ANV-005 Product mode | Done | `ANVIL_PRODUCT_MODE`, public `GET /api/product`, nav + chat filters; verified in the browser |

## P2 — Code agent pack

| Ticket | Status | Notes |
|---|---|---|
| ANV-020 Code agents seeded | Done | `code_intake`, `code_planner`, `code_worker`, `code_reviewer`, `code_reporter`; verified in `/api/agents` with roles/limits |
| ANV-021 Prompt pack | Done | Five role prompts seeded; seed tests pin all six keys |
| ANV-022 Tool bindings | Done (chat half) | Intake/reviewer/reporter get Read/LS/Glob/Grep only; live check: intake used LS, never Bash. Loop tool sets land with ANV-041 |
| ANV-023 Repo-aware prefetch | Deferred to P4/P6 | Needs `tasks.domain` (ANV-040) and the repo index (ANV-060); no specs/checks tables yet |
| ANV-024 Chat code path hardening | Done | Network removal retries on active endpoints; delete cleans the conversation sandbox; verified normal turn and delete-while-running leave no worker/network |

## Console pages (DESIGN §15)

| Item | Status | Notes |
|---|---|---|
| Repos page | Done | `/repos`: add/clone (job polling), index status + rebuild, map dialog (packages, files, symbol search), memory dialog; sidebar entry |
| Specs page | Done | `/specs`: list/filter, criteria/touch, approve drafts, task links; `GET /api/specs` + `db.ListSpecs` |
| Repo map + entity search API | Done | `GET /api/repos/{id}/map`, `GET /api/code/entities` |
| Dashboard code widgets | Done | `GET /api/code/stats` (open tasks, specs draft, checks pass/total, indexed repos); code-mode overview row; pentest-only widgets (traffic/findings/asset nodes/status codes) hidden in code mode; sidebar labels Work/Runtime |
| Specs standalone detail | Remaining | List + approve exist; edits still happen in the task Checks tab |
| symbol_detail / find_references tools | Done (Go refs) | `symbol_detail` (exact symbol + file imports + siblings) and `find_references` (Go call edges; TS/Py store imports only) for planner/worker/intake; live: `Hello` referenced at main.go:11 |
| Branding polish | Done | Sidebar groups Work/Runtime; code-mode nav hides pentest pages; hidden legacy pages keep their own strings |

## P7 — Ship it & retire pentest

| Ticket | Status | Notes |
|---|---|---|
| ANV-070 One-command install | Done | `install.sh` ANVIL branding + first-run health wait/setup token/product-mode notice; all-Docker and local modes |
| ANV-071 Release workflow | Done | release.yml: anvil binaries/artifacts, fork GHCR images (anvil, anvil-runner/worker/worker-code/egress), SBOM/checksums/attestations kept; GHCR compose points at fork images |
| ANV-072 Migration path | Done | MIGRATION.md in-place + parallel import; scripts/import_artex.sh export/restore with freshness/keys guards (bash -n + fake-docker E2E) |
| ANV-073 Pentest removal | Done | `ANVIL_PRODUCT_MODE=code` default: UI nav filter (P1), server refuses pentest create/domain/resume; live: 403 on pentest create and domain change, default pack code |

## P6 — Whole-project mind

| Ticket | Status | Notes |
|---|---|---|
| ANV-060 Tree-sitter index | Done | code_entities/code_edges + repo index state (0035); Go AST + TS/Py regex, imports, packages, incremental by sha256; `POST /api/repos/{id}/index` job + GET; live: 4 files, 8 symbols, 3 edges |
| ANV-061 `repo_map`/`symbol_search` tools | Done | Read-only tools (task checkout → repo index), code planner/worker/intake allowlists, prefetch `code_index` + `conventions`; conventions framed as untrusted; live: intake agent called repo_map and got files 4 / symbols 8 / edges 3 |
| ANV-062 Conventions memory | Done | `project_memory` + Markdown extraction (AGENTS/CLAUDE/CONTRIBUTING/README/docs, rule keywords, 80 cap); refresh/list API + index hook; live: 4 conventions from AGENTS.md |
| ANV-063 MCP import | Done | `POST /api/mcp/import` accepts mcpServers + opencode shapes, normalizes into the MCP registry, per-entry skips, 20 cap; live import of a remote server |

## P5 — Intake, spec, review

| Ticket | Status | Notes |
|---|---|---|
| ANV-050 Spec schema + API | Done (P3) | specs table, GET/POST/approve, domain control |
| ANV-051 Clarification tool | Done | Task-bound conversation (`conversations.task_id`), `request_clarification` records a question activity and ends the turn; live: agent asked one question, task stayed paused |
| ANV-052 Intake prompt + testable criteria | Done | Prompt uses `request_clarification`/`write_spec`/`read_spec`; intake reads the task checkout (not the session dir); live spec with testable criteria approved |
| ANV-053 Change set diff + review | Done | `/change-set` diff + stat, Changes tab with diff/files, approve/reject records `human_review` runs. UI approve verified (run id 5) |
| ANV-054 Review packet | Done | `GET /review-packet` deterministic Markdown (spec, criteria status, change set, checks, reviews, proof gaps); Packet tab with Copy/Download; live verified on task 9 |

## P4 — Task loop

| Ticket | Status | Notes |
|---|---|---|
| ANV-040 Domain + spec/repo columns | Done | `tasks.domain`, creation accepts `domain`, code goal gate skipped; spec links via task_id |
| ANV-041 Engine domain selection | Done | Domain-aware bundle: code_goals/code_planner/code_worker, code tool sets, checkout as file root; live code task #9 finished done |
| ANV-042 Generic anchors | Done | Migration 0033, entity anchors + nullable asset, legacy asset anchors kept |
| ANV-043 Code planner/worker prompts | Done | Prompts now require file_scope/criterion_ids; spec + checkout are in the planner prefetch |
| ANV-044 File leases | Done | `file_scope` on intents, overlap guard for open/running intents (code only) |
| ANV-045 Reviewer trigger | Done | `DiffStat` + one-shot reviewer inside `prove_goal`; verdict as a `manual/reviewer` run; below-threshold attestation. Live: task 10 reviewer run `required:false` (1 line); threshold path unit-tested |

## P3 — Verification

| Ticket | Status | Notes |
|---|---|---|
| ANV-030 Evidence store | Done | Content-addressed verification evidence (8 MiB cap), GC refs wired into `Collect`; PG tests |
| ANV-031 `run_checks` | Done (tool) | Repo commands only, sandbox exec, JUnit parse, evidence + run row; registration lands with ANV-041 |
| ANV-032 `record_verification` | Done (tool) | Links task-local runs to an approved spec criterion; registration lands with ANV-041 |
| ANV-033 Verification API + UI | Done | `/spec`, `/domain`, `/verifications`, evidence download; Checks tab with spec, criteria, domain, runs, empty state (UI verified) |
| ANV-034 Proof policy seam | Done | Domain branch in `prove_goal`; pentest rules untouched; shared `closeGoal` |
| ANV-035 Code proof policy | Done (policy) | Pure evaluator + PG tests; reviewer flag supported, fed in ANV-045; engine wiring in ANV-041 |

## P1 — Sandbox and repo

| Ticket | Status | Notes |
|---|---|---|
| ANV-010 Coding worker image | Done | `Dockerfile.code`; verified node 22.24, pnpm 12.28, Go 1.26.12, Python 3.11, gcc 12, Chromium 156 inside a real sandbox conversation; runner image selection by `code-` prefix |
| ANV-011 Extra binds in the runner | Done | `ExecRequest.repo_path`, shared `repopath.Validate`, read-only same-path mount, unit tests |
| ANV-012 Repo CRUD + validation | Done (API only, no UI page yet) | `db/migrations/0030_repos.sql`, `/api/repos`, `ValidateRepoPath`; create 201, outside-root 400 verified |
| ANV-013 Checkout lifecycle | Done | Local clone at `tasks/<id>`, branch `anvil/<id>`, `task_checkouts` row; POST 201, duplicate 409, DELETE removes the clone and marks abandoned; clone owned by the executor |
| ANV-014 Repo clone job | Done | https-only URL policy with exact host allowlist, in-memory job registry, 15 min timeout, partial cleanup, repo row; routes `/api/repos/clone` + `/api/clones/{job}` |
| ANV-015 Workspace browser for code tasks | Done | `task_id` root on all workspace calls, `changed` list, executor-owned writes, commit endpoint (`POST /api/tasks/{id}/checkout/commit`), Workspace page banner + changed section + commit dialog. E2E: write → `changed ??` → commit → new head → clean tree; UI commit toast `Committed 22f14e2`, changed count 0 |

## Follow-ups found during the work

- ANV-006: the login account is still `ARTEX` (server constant and the user chip). Rename the account to `ANVIL` and update tests, or map the display name only.
- ANV-024 defect: conversation sandbox cleanup can fail with `network ... has active endpoints` and leak the worker. Reproduced on the dev stack with the official runner.
- `docker-compose.ghcr.yml` points the code image at `ghcr.io/baarai/anvil-worker-code`, which is not published yet.
- The Kubernetes backend ignores `ARTEX_CODE_WORKER_IMAGE` (Docker only for now).
- `ANVIL_REPO_ROOTS` must be mounted read-only into BOTH the panel and the runner at the same paths; the runner revalidates repo binds against it.
- Panel-owned clones (`ANVIL_CLONE_ROOT`, default `<data>/repos`) are trusted without `ANVIL_REPO_ROOTS`; they are for checkouts, not runner repo binds.
- Git clone uses a one-command `GIT_CONFIG_GLOBAL` with `safe.directory=*` and `--no-hardlinks` (source is owned by the operator and lives on another mount).

## How to rebuild locally

```bash
export PATH="$HOME/.local/go/bin:$PATH" GOTOOLCHAIN=local
(cd web && npm ci --ignore-scripts && npm run build:static)
rsync -a --delete web/out/ server/webui/dist/
go build -tags embedui -o /tmp/anvil ./cmd/anvil
docker build -f Dockerfile.code -t anvil-worker-code:local .
docker build -f Dockerfile.runner -t anvil-runner:dev .
```
