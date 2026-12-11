# ANVIL — Design Document

**Status:** draft for review · **Date:** 2026-12-10 · **Base:** ARTEX `v0.7.1-582-g5967e8f0` + `code-pack` slice 1 (`4f613433`)
**Scope:** turn the ARTEX platform into ANVIL, a self-hosted autonomous senior engineering agent. This document is the source for the ticket backlog in §20.

---

## 1. Summary

ANVIL is a self-hosted coding agent that behaves like a small senior engineering team:

1. **Chat intake** interviews the user until the request is unambiguous and writes a **spec** (scope, acceptance criteria, files likely touched).
2. An **autonomous task loop** plans the work, dispatches work items to **workers**, and writes every observation into a graph.
3. Workers edit a real repository inside a **sandboxed workspace**, on a **dedicated git branch in a local clone**, and run the repository's own **build, typecheck, lint and test commands**.
4. A **verification gate** decides whether the goal is met. It accepts only recorded, evidence-backed checks. A confident claim without a runnable check cannot close a goal.
5. **Chat** reports back with the diff, the checks, and the evidence; the user approves or redirects.

The key finding from the code audit: ARTEX's loop is already domain-neutral. Its pentest identity lives in a **domain pack** — tool sets (`PlannerTools`, `WorkerTools`), prompt bodies, and one proof gate (`prove_goal`). ANVIL keeps the engine and replaces the pack.

> ANVIL keeps its receipts: every "done" is backed by a command output, a test report, a diff, or a screenshot.

---

## 2. Goals and non-goals

### Goals (v1)

- Chat intake that **blocks on ambiguity** and persists answers into a spec.
- Autonomous execution on **one repository** with a local clone and a dedicated branch.
- Tool surface: read, write, edit, multi-edit, glob, grep, bash, plus code-aware tools (`repo_map`, `symbol_search`, `run_checks`, `record_verification`, `diff`).
- **Verification as a first-class object**: build, typecheck, lint, unit/integration tests, e2e, visual, API, DB checks, each with evidence.
- A **proof gate** that refuses to close a goal without green, evidence-backed checks for every acceptance criterion.
- Human review: diff viewer, check reports, approve/reject/redirect in chat.
- Self-hosted, single compose stack, model-agnostic (OpenCode Go, OpenAI-compatible, Anthropic, local Ollama).
- **Security:** sandboxed execution, no network by default, allowlisted registries, no push, full audit trail.

### Non-goals (v1)

- Not an IDE or a code-completion plugin.
- No autonomous merge or push to a protected branch. A human merges.
- Not a multi-repo/monorepo orchestrator in v1 (schema leaves room).
- No support for arbitrary build systems beyond what the repo's own scripts express (`make`, `npm`, `pnpm`, `go test`, `pytest`, `cargo`…).
- Not a replacement for CI: ANVIL's checks are local pre-CI evidence.

### Success metrics

| Metric | Target |
|---|---|
| Accepted changes with all acceptance criteria covered by green checks | ≥ 90 % |
| First-pass check rate (no fix loop) | ≥ 50 % |
| Median diff size for a ticket | ≤ 250 changed lines |
| Review rejection rate after ANVIL reports "done" | ≤ 10 % |
| Cost per merged change on Go DeepSeek V4.1 Flash | ≤ $0.40 |
| Time from spec approval to green checks (small ticket) | ≤ 20 min |

---

## 3. Why this is tractable (audit)

The loop is generic; the domain is a pack. Evidence from the code:

| Area | Finding | Reference |
|---|---|---|
| Loop | Wake → debounce → plan → claim → execute → write-back → settle is all domain-neutral | `server/engine.go:1068-1266`, `:1335-1385`, `:1431-1689`, `:1769-1777` |
| Engine coupling | ~8 pentest references in ~1,850 lines, all at wiring boundaries (asset store, target scope, egress) | `server/engine.go:1207`, `:1492-1513`, `:1065`, `:1455` |
| Graph | Nodes (`goal/intent/fact/finding/hint/digest`), edges (`spawns/derived_from/yields/proves/covers`), JSONB payload — schema-free | `db/schema.sql:157-292` |
| Hard coupling | `exploration_anchors.asset_id → assets(id)` and a validation query | `db/schema.sql:287`, `db/exploration.go:256-288` |
| Tools | Tool registry is a DB seam; domain tools are per-agent bindings | `agent/toolcatalog.go:48-68,128-155`, `server/assembly.go:305-396` |
| Prompts | DB-seeded and editable, pentest bodies | `agent/promptcatalog.go:178-188`, `prompt.go:10-73` |
| Proof | `prove_goal` is the one hard domain rule on the termination path | `agent/tools.go:1607-1760` |
| Chat tools | `Read/Write/Edit/MultiEdit/LS/Glob/Grep/Bash` already granted to chat agents | `agent/chat.go:114-119` |
| Workspace | Retest proves a conversation-scoped sandbox workspace works | `server/finding_retest_sandbox.go:20-63` |
| Sandbox | Per-task worker: read-only rootfs, caps dropped, only `/workspace` bind | `sandbox/docker.go:811-828` |
| Slice 1 | Code agent + conversation sandbox already prototyped | `agent/chat.go` (`CodeAgentKey`), `server/conversations.go` (`codeSandboxContext`), commit `4f613433` |

Conclusion: this is a **domain pack + one proof-gate change + verification plumbing**, not an engine rewrite.

---

## 4. Product model and flows

### 4.1 Core loop

```mermaid
flowchart LR
  U[User] -->|issue / bug / feature| C[Chat intake]
  C -->|clarify questions| U
  C --> S[Spec: scope + acceptance criteria + touch list]
  S -->|human approves| T[Task loop]
  T --> P[Planner]
  P -->|work items| W1[Worker A]
  P --> W2[Worker B]
  W1 --> V[Verification runs]
  W2 --> V
  V -->|green + evidence| G{Proof gate}
  G -->|met| R[Chat report: diff + checks + evidence]
  G -->|not met| P
  R --> H{Human review}
  H -->|approve| M[Merge / apply]
  H -->|redirect| C
```

### 4.2 Roles

| Role | Runs in | Responsibility |
|---|---|---|
| **Intake** (chat) | Chat page | Interview, detect ambiguity, write/update the spec, request approval |
| **Planner** | Task loop | Read the graph + spec, dispatch work items, judge progress, call `prove_goal` |
| **Worker** | Task loop | Claim one work item, edit code, run checks, record facts/verification |
| **Reviewer** | Task loop (triggered) | Read the diff and check evidence, reject weak work, request a fix work item |
| **Verifier** | Worker tool | Execute `run_checks`, parse results, store evidence |
| **Reporter** | Triggered | Produce the change summary and review packet |

### 4.3 User journeys

**Journey A — small fix**
`"button label is wrong on the settings page"` → intake reads the component and finds the i18n key → spec (1 criterion: rendered label matches) → work item → worker edits → `pnpm typecheck`, `pnpm lint`, component test, screenshot check → green → chat shows diff + screenshot → merge.

**Journey B — cross-stack feature**
`"add a per-user rate limit to the export endpoint"` → intake asks: limit value? error shape? UI feedback? → spec with 4 criteria → planner splits: DB migration, handler+middleware, tests, UI state, e2e → workers run in parallel on non-overlapping files (file leases) → verification covers unit + API + e2e + UI → reviewer rejects a missing 429 UI state → fix item → green → report.

**Journey C — bug with unclear cause**
`"sometimes the websocket reconnects twice"` → intake asks for repro; spec includes a failing test as the first criterion → planner makes "write the failing test" the first intent → it fails as expected (recorded as a baseline fact) → fix → test green → no regression in the suite.

---

### 5.1a Code index (ANV-060..061)

`code_entities` (file/symbol/package/test/route/component/module; repo, path, symbol, language, line, digest) and `code_edges` (imports/calls/tests/extends). The indexer walks the repo host path (skips vendor/build trees, hidden dirs, binaries, >1 MiB; cap 50k files), hashes files for incremental re-parse, and parses Go with `go/ast` plus TS/JS and Python with a regex pass; imports become edges, packages derive from go.mod/package.json. `repos.index_status/indexed_at/index_stats` hold the last run. API: `POST /api/repos/{id}/index` (202 job), `GET /api/repos/{id}/index`.

`project_memory` (convention/decision/gotcha/ownership; repo, text, source, confidence) is filled from AGENTS.md, CLAUDE.md, CONTRIBUTING.md, README.md and bounded `docs/**.md`, extracting headings/bullets with rule keywords; `POST /api/repos/{id}/memory/refresh` and `GET /api/repos/{id}/memory`. Code tools read the index (`repo_map`, `symbol_search`); the planner prefetch folds the index summary and top conventions into `graph_overview`.

MCP configs import from the common `mcpServers` and OpenCode `mcp` shapes (`POST /api/mcp/import`); stdio entries still need a runner profile.

## 5. Domain model mapping

| ARTEX concept | ANVIL concept | Notes |
|---|---|---|
| Task | Task (same table) | Add `domain`, `repo_id`, `spec_id` |
| Goal | Goal = acceptance criterion group | Payload gains `criterion_ids` |
| Intent | Work item | Same claim/lease machinery |
| Fact | Observation (code fact) | Payload kinds: `file`, `symbol`, `call_edge`, `test_result`, `convention` |
| Finding | Defect / risk | Reported by reviewer or verifier, not by exploitation |
| Hint | Hint | Unchanged |
| Asset (`root_domain`…`endpoint`) | Code entity (`repo`, `package`, `file`, `symbol`, `test`, `route`, `component`) | New table; legacy `assets` remains for pentest pack |
| Traffic evidence | Verification evidence (`test_report`, `build_log`, `screenshot`, `http_exchange`, `diff`) | Generalize the evidence store |
| `prove_goal` traffic rule | Verification gate | Policy per task domain |
| Company / scope | Repo root allowlist / paths allowlist | Scope = repo + path globs |
| Interception rules | Same, plus file/diff rules | Keep |
| Coverage ledger | Check coverage per acceptance criterion | New table |

---

## 6. Architecture

### 6.1 Components

| Component | Role | Change |
|---|---|---|
| Panel (Go) | API, engine, chat, sandbox orchestration | Moderate: domain pack, verification, repo import |
| Postgres 16 | Graph, tasks, specs, verifications, profiles | New tables + migrations |
| Runner | Creates per-task worker containers | Optional validated read-only repo reference bind |
| Worker image | Execution sandbox | New coding image |
| Egress proxy | Network policy | Registry allowlist mode |
| Next.js UI | Pages | New Repos/Specs/Checks/Diff; hide pentest pages |
| MCP bridge | Stdio MCPs | Reuse; add repo index MCPs |

### 6.2 Sequence: one work item

```mermaid
sequenceDiagram
  autonumber
  participant P as Planner
  participant DB as Graph
  participant W as Worker
  participant S as Sandbox
  participant V as Checks
  participant G as Proof gate
  P->>DB: add_intent(file_scope, acceptance, checkout)
  W->>DB: claim intent (fenced token)
  W->>S: Read/Grep/Edit on /workspace
  W->>S: run_checks(build|typecheck|lint|test)
  S-->>W: parsed results + raw logs
  W->>DB: record_verification(run, evidence)
  W->>DB: record_fact(observation)
  W->>DB: settle intent
  P->>G: prove_goal(goal, verification ids)
  G-->>P: met only if every criterion has green evidence
```

### 6.3 Task domains

Add `tasks.domain` with `pentest | code` (default `code` in ANVIL). The engine keeps one loop but selects:

- agent keys: `planner/worker` for pentest, `code_planner/code_worker` for code;
- tool sets and prompts per key;
- proof policy per domain;
- prefetch keys (coverage vs repo map).

This keeps the pentest pack intact behind the flag while code is the default, and lets us delete pentest later without touching the loop.

---

## 7. Data model

All new tables are additive. One existing table changes (`exploration_anchors`), one existing table gains columns (`tasks`). Migrations start at `0030`.

### 7.1 New tables

```sql
-- 0030_repos.sql
CREATE TABLE repos (
  id            BIGSERIAL PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  host_path     TEXT NOT NULL,              -- absolute path under an allowlisted root
  default_branch TEXT NOT NULL DEFAULT 'main',
  language      TEXT,                        -- optional hint: go|ts|python|rust|mixed
  setup_cmd     TEXT,                        -- optional bootstrap (install deps)
  check_cmds    JSONB NOT NULL DEFAULT '{}', -- {"build":..., "typecheck":..., "lint":..., "test":...}
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE task_checkouts (
  id         BIGSERIAL PRIMARY KEY,
  repo_id    BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  task_id    TEXT NOT NULL UNIQUE,
  path       TEXT NOT NULL,                 -- <data>/tasks/<task id>
  branch     TEXT NOT NULL,                 -- anvil/<task id>
  base_sha   TEXT NOT NULL,
  head_sha   TEXT NOT NULL,
  status     TEXT NOT NULL DEFAULT 'active', -- active|abandoned
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE code_entities (
  id          BIGSERIAL PRIMARY KEY,
  repo_id     BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  kind        TEXT NOT NULL CHECK (kind IN ('file','symbol','package','test','route','component','module')),
  path        TEXT,                          -- file path for file/symbol/test
  symbol      TEXT,                          -- qualified name
  language    TEXT,
  digest      TEXT,                          -- content hash for incremental index
  props       JSONB NOT NULL DEFAULT '{}',
  UNIQUE (repo_id, kind, path, symbol)
);

CREATE TABLE specs (
  id          BIGSERIAL PRIMARY KEY,
  task_id     BIGINT,
  conversation_id BIGINT,
  repo_id     BIGINT REFERENCES repos(id),
  problem     TEXT NOT NULL,
  scope       TEXT NOT NULL DEFAULT '',
  acceptance  JSONB NOT NULL DEFAULT '[]',   -- [{id, text, test_hint}]
  touch_list  JSONB NOT NULL DEFAULT '[]',
  risks       TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL DEFAULT 'draft', -- draft|approved|superseded
  approved_by TEXT,
  approved_at TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX specs_one_open_per_task ON specs(task_id) WHERE status <> 'superseded';

CREATE TABLE verification_evidence (
  id          BIGSERIAL PRIMARY KEY,
  task_id     BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind        TEXT NOT NULL,                 -- check_log|junit|screenshot|...
  sha256      TEXT NOT NULL,                 -- content-addressed blob
  size        BIGINT NOT NULL,
  media_type  TEXT NOT NULL DEFAULT '',
  meta        JSONB NOT NULL DEFAULT '{}',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (task_id, sha256, kind)
);

CREATE TABLE verification_runs (
  id          BIGSERIAL PRIMARY KEY,
  task_id     BIGINT NOT NULL,
  intent_id   BIGINT,
  criterion_id TEXT,                         -- spec acceptance criterion id
  kind        TEXT NOT NULL CHECK (kind IN
              ('build','typecheck','lint','unit','integration','e2e','visual','api','db','manual')),
  target      TEXT NOT NULL DEFAULT '',      -- package/test path/url selector
  command     TEXT NOT NULL,                 -- exact argv or script
  status      TEXT NOT NULL CHECK (status IN ('pass','fail','error','skipped')),
  exit_code   INT,
  duration_ms INT,
  summary     JSONB NOT NULL DEFAULT '{}',   -- parsed counts, failed test names
  evidence_id BIGINT,                        -- FK added after evidence table
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON verification_runs (task_id, criterion_id);

CREATE TABLE change_sets (
  id          BIGSERIAL PRIMARY KEY,
  task_id     BIGINT NOT NULL,
  checkout_id BIGINT REFERENCES task_checkouts(id),
  base_sha    TEXT NOT NULL,
  head_sha    TEXT NOT NULL,
  diff_stat   JSONB NOT NULL DEFAULT '{}',   -- {files, insertions, deletions}
  diff_text   TEXT,                          -- optional snapshot
  status      TEXT NOT NULL DEFAULT 'open',  -- open|approved|rejected|merged
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE project_memory (
  id          BIGSERIAL PRIMARY KEY,
  repo_id     BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  kind        TEXT NOT NULL,                 -- convention|decision|gotcha|ownership
  text        TEXT NOT NULL,
  source      TEXT NOT NULL DEFAULT '',      -- file:line, ADR path, chat message
  confidence  TEXT NOT NULL DEFAULT 'inferred',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

### 7.2 Generalized evidence

`evidence/store.go` today takes `*traffic.Traffic` and verifies traffic bodies. Generalize:

```go
type Kind string // traffic | test_report | build_log | screenshot | diff | dom | http

type Object struct {
    Kind Kind
    SHA256 string          // of the stored bytes
    MediaType string
    Meta map[string]string // command, exit code, url, viewport, ...
}
```

Store rules stay: content-addressed, verify-on-write, GC, never rewritten.

### 7.3 Anchors

Replace the asset-only anchor with a generic reference while keeping legacy rows:

```sql
-- 0031_generic_anchors.sql
ALTER TABLE exploration_anchors
  ADD COLUMN entity_kind TEXT,
  ADD COLUMN entity_id BIGINT;
ALTER TABLE exploration_anchors ALTER COLUMN asset_id DROP NOT NULL;
-- asset_id FK stays for legacy rows; new code writes entity_kind/entity_id.
```

Validation moves from `checkFactAnchorAssets` (`db/exploration.go:256-288`) to `checkFactAnchors` that accepts either `asset_id` or `(entity_kind, entity_id)`.

### 7.4 Tasks

```sql
-- 0032_task_domain.sql
ALTER TABLE tasks
  ADD COLUMN domain TEXT NOT NULL DEFAULT 'pentest'
    CHECK (domain IN ('pentest','code')),
  ADD COLUMN repo_id BIGINT REFERENCES repos(id);
```

ANVIL ships with the default flipped to `code` for new tasks (config `ANVIL_DEFAULT_DOMAIN=code`).

---

## 8. Tools

### 8.1 Per-role matrix

| Tool | Intake | Planner | Worker | Reviewer | Existing |
|---|---|---|---|---|---|
| Read / MultiEdit / LS / Glob / Grep | ✓ | ✓ | ✓ | ✓ | yes (`agent/filetools.go`) |
| Write / Edit | ✓ | ✓ | ✓ | – | yes |
| Bash | ✓ | ✓ | ✓ | ✓ | yes (sandboxed) |
| `repo_map` | ✓ | ✓ | ✓ | ✓ | new |
| `symbol_search` | ✓ | ✓ | ✓ | ✓ | new |
| `read_diff` | – | ✓ | ✓ | ✓ | new |
| `run_checks` | – | – | ✓ | ✓ | new |
| `record_verification` | – | – | ✓ | ✓ | new |
| `request_clarification` | ✓ | – | – | – | new |
| `write_spec` | ✓ | – | – | – | new |
| `add_intent` (with `file_scope`, `criterion_ids`) / `record_fact` / `prove_goal` | – | ✓ | ✓ | – | yes, code-aware |
| `spawn_fix_intent` | – | ✓ | – | ✓ | new |
| `open_change_set` | – | ✓ | – | – | new |
| `report_defect` | – | ✓ | – | ✓ | new |
| `add_comment` (review) | – | – | – | ✓ | new |

### 8.2 Contracts (worker tool examples)

`run_checks`

```json
{
  "name": "run_checks",
  "arguments": {
    "kinds": ["build", "typecheck", "lint", "unit"],
    "target": "web/src/components",
    "timeout_ms": 600000
  }
}
```

Returns a parsed result per kind:

```json
{
  "runs": [
    {"kind":"typecheck","command":"pnpm -C web typecheck","status":"pass","exit_code":0,"duration_ms":41000,
     "summary":{"errors":0},"evidence_id":123}
  ]
}
```

Rules:

- Commands come from `repos.check_cmds`; the tool refuses to invent a command unless the repo has none, in which case it uses the detected default and records that choice as an inferred fact.
- Output is truncated at 1 MiB per run; the full log is stored as evidence.
- Exit code 0 = pass; timeouts and OOM = error (never pass).

`record_verification`

```json
{"criterion_id":"ac-2","run_ids":[12,13],"note":"429 path covered by handler test"}
```

It fails if a criterion has no passing run of an appropriate kind.

`request_clarification`

```json
{"questions":[{"id":"q1","text":"Rate limit per user or per IP?","options":["user","ip"]}],
 "blocking":true}
```

When `blocking=true`, the intake turn ends and the task does not start until the user answers.

### 8.3 Code loop contract

- Code agents use `code_goals`, `code_planner`, `code_worker`; the pentest keys stay unchanged.
- Planner and worker run with the task checkout (`<data>/tasks/<taskID>`) as their file-tool working root, not the `main`/`i<n>` artifact subdirectories.
- `add_intent` carries a `file_scope` (globs) and `criterion_ids` (spec acceptance ids). The intent guard refuses overlapping file scopes for open/running intents of the same task.
- `run_checks` writes one verification run per configured check; `record_verification` defaults the criterion from the owning intent when the argument is omitted, and a multi-criterion assignment creates one sibling run per criterion.
- `prove_goal` for a code task needs no evidence node: the verification policy decides. The pentest evidence rules are untouched.

---

## 9. Verification and the proof gate (core)

### 9.1 Definition of done

A goal (acceptance criterion) is met only when:

1. Every criterion has ≥ 1 `record_verification` with `status='pass'`.
2. The run kinds cover the criterion type:
   - behavior change → unit/integration test;
   - API change → HTTP check with request/response evidence;
   - UI change → component test and/or screenshot;
   - schema change → migration applied in the test DB and a DB assertion;
   - build/typing → build + typecheck + lint always.
3. No run of the same criterion is `fail` or `error` without a later passing run.
4. The final `head_sha` of the change set matches the SHA the checks ran against.
5. A reviewer pass exists for changes above a size threshold (config, default 150 lines).

### 9.2 `prove_goal` change

`agent/tools.go:1607` currently hard-codes the pentest evidence rule (bound traffic). Refactor to a policy:

```go
type ProofPolicy interface {
    Evaluate(ctx context.Context, goal Node, evidence []Node) (met bool, reason string, err error)
}
```

- `pentestPolicy` = current logic (no behavior change).
- `codePolicy` = query `verification_runs` + `change_sets` and apply §9.1.

This is the only engine-level behavior change that matters. It ships behind `tasks.domain` and is unit-tested with table cases (no DB for the policy itself).

### 9.3 Verification kinds and evidence

| Kind | Command source | Evidence | Parse |
|---|---|---|---|
| build | repo `check_cmds.build` | full log | exit code; compiler errors |
| typecheck | `check_cmds.typecheck` | full log | error count |
| lint | `check_cmds.lint` | full log | warning/error counts |
| unit/integration | `check_cmds.test` | JUnit/JSON if produced, else log | pass/fail/skip counts, failed names |
| e2e | repo's e2e script | JUnit + screenshots + trace | per-test status |
| visual | Playwright screenshot | PNG + diff ratio | pixel delta vs baseline |
| api | project's test harness or `assert_api` | request/response + status/JSON path | assertion result |
| db | project fixtures/migrations | query output + schema hash | assertion result |

### 9.4 Reviewer gate

A code goal above `ANVIL_REVIEW_THRESHOLD` changed lines (default 150) needs a reviewer verdict. The verdict runs inside `prove_goal`: `DiffStat` (base..worktree, including untracked files) feeds a one-shot `code_reviewer` call; the reply must start with `VERDICT: PASS|FAIL`; the raw reply is stored as evidence and the verdict as a `manual`/`reviewer` verification run at the checkout head. `evaluateCodeProof` requires a passing reviewer run only when the diff is at or above the threshold. Below it, a synthetic pass records `required:false`. A failed verdict is visible in the planner prefetch, which includes the last 20 verification runs.

### 9.5 Honest limits

- A green suite proves what the suite asserts, not correctness. The spec's acceptance criteria are the contract; weak criteria produce weak proofs. Intake must write testable criteria, and the reviewer must reject untestable ones.
- Visual diffs need baselines; v1 accepts "no baseline → record as manual evidence", never as pass.
- Flaky tests: a flaky test is a defect. The verifier records a retry with a `flaky=true` flag; policy treats `flaky` as not green.

---

## 10. Agent pack

### 10.1 Keys

| Key | Role | Tools | Prompt focus |
|---|---|---|---|
| `code_intake` | assistant | read-only + `request_clarification`, `write_spec` | interview, spec, acceptance criteria |
| `code_planner` | planner | graph + repo_map + `add_intent` + `prove_goal` | decomposition, file ownership, ordering |
| `code_worker` | worker | full edit + run_checks + record_fact/verification | minimal change, run checks, record evidence |
| `code_reviewer` | assistant (triggered) | read + diff + checks | reject weak proofs, missing UI state, scope creep |
| `code` | assistant (chat) | full edit surface | direct chat coding (already prototyped) |
| `code_reporter` | assistant (triggered) | read + change_sets | review packet |

Prompts are seeded into `agent_prompts` and editable in the UI (`agent/promptcatalog.go`). No prompt is hard-coded in the engine.

### 10.2 Key prompt rules (all roles)

- Read before editing; cite files and functions.
- Minimal coherent diff; delete what your change makes obsolete.
- Backend and frontend change together.
- Every claim needs a command output; "probably" is not a result.
- Never touch secrets; never push; never run destructive commands.
- On an environmental block, stop and ask the operator once with a copy-pastable command.

---

## 11. Workspace, sandbox, repo import, git

### 11.1 Repo import

Three options, in order of preference:

1. **Bind an allowlisted host path** (v1): `ANVIL_REPO_ROOTS=/home/me/code`. The panel validates `repos.host_path` is under a root and resolves symlinks; the source is mounted read-only, and the panel creates a **local clone** for each task (see §11.4). The runner may also mount the source read-only at its own absolute path when a task asks for it (`ExecRequest.repo_path`), validated by the same shared rule.
2. **Clone** into `<data>/repos/<repo>`: `POST /api/repos/clone {url}` starts a background job (host allowlist `ANVIL_CLONE_HOSTS`, https only, 15 min timeout). The clone root is panel-owned (`ANVIL_CLONE_ROOT`), so it is trusted without `ANVIL_REPO_ROOTS`; it is for checkouts and agent edits, not for runner read-only reference mounts (the runner sees host paths).
3. **Upload** an archive: last resort, size-capped.

v1 ships option 1 + 2. Each task gets a **local clone** at `<data>/tasks/<task-id>`: `git clone --local <repo> <target>` then `git checkout -b anvil/<task-id>`. The clone is the task workspace the runner already binds to `/workspace`.

**Why a clone, not a worktree:** a git worktree stores its index and refs in the source repo's `.git/worktrees/<name>`, so committing requires write access to the user's main checkout. A local clone keeps every write inside the task workspace, costs little (hardlinked object store), and can be deleted or diffed without touching the source. The source repo is mounted read-only.

### 11.2 Sandbox changes

The runner always binds `<hostWorkspaceRoot>/<taskID>:/workspace`. `ExecRequest.repo_path` adds one optional read-only bind at the source repo's own absolute path, validated by `repopath.Validate` against `ANVIL_REPO_ROOTS` before the container is created. Keep:

- read-only rootfs, `cap_drop ALL`, `no-new-privileges`;
- uid 10001;
- pids/memory/CPU limits;
- no docker socket.

### 11.3 Coding worker image

New `Dockerfile.code` from `debian:bookworm-slim`, adding: node 22, pnpm, go 1.26, python 3.12 + venv, build-essential, make, ripgrep, jq, git, openssh-client, sqlite3, chromium (for Playwright headless). Size target: ≤ 2.5 GB. It replaces `ARTEX_WORKER_IMAGE` for code tasks; per-domain image selection is a new runner field.

### 11.4 Git policy

- Branch per task: `anvil/<task-id>`.
- Commits: small, one per intent, message from the intent summary.
- No push, no force, no tag, no branch deletion outside the task checkout.
- Patch export: `POST /api/tasks/{id}/change-set/patch` produces a `git diff` and a patch file; merge is done by the user.
- Pre-flight: refuse if the workspace is non-empty or the clone cannot be created.

### 11.5 Egress

Default deny. Code egress allowlist (per repo, editable):

```
registry.npmjs.org, registry.yarnpkg.com
proxy.golang.org, sum.golang.org
pypi.org, files.pythonhosted.org
crates.io, static.crates.io
github.com, codeload.github.com (only if clone is enabled)
```

Everything else is denied and the denial is recorded as an event. Dependency caches live on the host and are reused between tasks.

---

## 12. Whole-project understanding

A senior engineer does not read 2,000 files per turn. ANVIL composes three sources:

1. **Repo index** (new component): tree-sitter parse → files, packages, symbols, imports, call edges, test map. Incremental by file digest. Stored in `code_entities` + a `call_edges` table. Query tools: `repo_map` (ranked overview), `symbol_search`, `symbol_detail`, `find_references`.
2. **Conventions memory**: `project_memory` rows, plus ingested `AGENTS.md`/`CONTRIBUTING.md`/ADRs. The planner prefetch includes the top relevant conventions and the spec.
3. **MCPs** (optional, first-class): `graft`, `repowise`, `engram` for graph/why/memory; `playwright-mcp` for browser verification. HTTP/SSE MCPs work anywhere; stdio MCPs need an admin runner profile in `required` mode (`server/mcp_sandbox.go:26-30`).

Context budget: the planner prefetch is a **repo map + spec + open intents + recent checks**, not the file tree. Workers get intent-scoped context and must fetch with tools.

---

## 13. Concurrency and file leases

Reuse the existing mutation-lease primitive per **file or module**:

- Planner assigns each work item a `file_scope` (globs).
- The worker checks a file lease before editing; conflicting scopes are queued, not run in parallel.
- Two workers never edit the same file in one task.
- Merge order follows the intent graph (`derived_from`), with a rebase step if the base moved.
- A reviewer may run while workers run, but cannot edit.

This avoids the classic multi-agent conflict without inventing a new scheduler.

---

## 14. API surface (deltas)

Reuse: tasks, conversations, agents, prompts, LLM profiles, records, skills, MCP, workspace, logs, settings.

New:

| Method | Path | Purpose |
|---|---|---|
| GET/POST | `/api/repos` | list/create repos (path validated) |
| POST | `/api/repos/clone` | start a clone job (`{url,name?}` → 202 job id) |
| GET | `/api/clones/{job}` | clone job status (`queued/running/done/error`) |
| POST | `/api/repos/{id}/index` | rebuild the code index |
| GET | `/api/repos/{id}/map` | repo map for UI/agents |
| GET/POST | `/api/specs`, `/api/specs/{id}` | read/update spec |
| POST | `/api/specs/{id}/approve` | human approval gate |
| GET | `/api/tasks/{id}/verifications` | checks + evidence |
| GET | `/api/tasks/{id}/change-set` | diff, stat, patch |
| POST | `/api/tasks/{id}/review` | approve/reject with note |
| POST | `/api/tasks/{id}/checkout/commit` | commit the checkout working tree |
| GET | `/api/tasks/{id}/review-packet` | reporter output |
| GET | `/api/code/entities` | search for the UI |

Event additions: `spec.approved`, `verification.recorded`, `change_set.opened`, `review.rejected`.

---

## 15. UI

Keep the shell: Tasks, task detail (overview, sessions, broadcast, graph), Chat, LLM, Agents, Skills, MCP, Tools, Workspace, Settings, Logs.

New pages:

- **Repos**: add repo, index status, check commands, allowlist.
- **Specs**: problem, scope, acceptance criteria, touch list; approve button.
- **Checks** (task tab): table of verification runs with kind, criterion, status, duration, evidence link.
- **Changes** (task tab): diff viewer, file stat, patch download, review approve/reject.
- **Review packet**: reporter summary with embedded evidence.

Repurpose/hide:

- Findings → **Defects** (optional; keep table).
- Assets, Traffic, Coverage, Credentials, Intercept (asset side) → hidden in code mode.
- Dashboard widgets: replace findings/severity/HTTP codes with checks pass rate, open tasks, diff size, cost.

Visualizations:

- Exploration graph component already renders unknown kinds with a fallback (`exploration-graph.tsx`), so code kinds work with a small type table addition.
- Add a **repo map** tree (packages → files → symbols) and a **check timeline**.

Branding: name, logo, color tokens, i18n strings, page titles, binary name (`anvil`), compose project name.

---

## 16. Security model

| Threat | Control |
|---|---|
| Prompt injection from repo/test output | Untrusted-output boundary on by default (`ARTEX_UNTRUSTED_BOUNDARY`); tool output framed as data |
| Malicious test code | Sandbox only; no host writes; network deny by default |
| Exfiltration via npm/pip | Registry allowlist + proxy logging; no raw internet |
| Secrets in repo | Secret scan at intake and before report; never echo secret values; redact logs |
| Destructive commands | Intercept rules (`argv` deny/ask): `rm -rf` outside workspace, `git push`, `DROP`, `mkfs`; existing defaults remain |
| Supply chain | Lockfiles only; `npm ci`; checksums; no `curl | sh` |
| Unauthorized repo access | `ANVIL_REPO_ROOTS` allowlist; canonical path checks; no symlink escape |
| Reviewer rubber-stamping | Reviewer must cite evidence ids; gate fails without them |
| Silent scope creep | Diff vs spec touch list; reviewer flags files outside the spec |

Approval gates (human):

- spec approval before a task starts;
- review approval before a patch is applied/merged;
- any egress allowlist change;
- any repo root change.

---

## 17. Operations

- Compose stack: postgres, panel, runner, egress-proxy. Coding image pulled/built once.
- Backups: Postgres + `data/` (checkouts can be recreated, but keep for audit) + `keys/`.
- Migrations: additive; `0030`–`0032` in phase P1.
- Observability: existing Logs page; add runner health, check durations, token/cost per task.
- Budgets: keep `ARTEX_TASK_BUDGET_*`; code defaults: 400k tokens/task, 40 turns/intent, wall clock 60 min.
- Update path: upstream merges from ARTEX until the fork diverges; then ANVIL releases.

---

## 18. Migration phases

| Phase | Outcome | Duration (est.) |
|---|---|---|
| **P0** | Fork hygiene: rename, CI, module path decision, slice-1 merged | 1–2 days |
| **P1** | Code sandbox: conversation sandbox (done), coding image, repo CRUD, validated repo bind, per-task clone | 3–5 days |
| **P2** | Code agent pack: prompts, tool sets, bindings, chat path | 3–4 days |
| **P3** | Verification: runs, evidence, `run_checks`, `record_verification`, proof policy | 4–6 days |
| **P4** | Task loop: domain field, code planner/worker, anchors generalization, prefetch | 4–6 days |
| **P5** | Intake/spec/review + UI (diffs, checks, approve) | 5–7 days |
| **P6** | Repo index, conventions memory, MCP integration | 5–8 days |
| **P7** | Pentest pack removal, packaging, docs | 2–3 days |

Phases P1–P4 are the critical path to a working autonomous loop. P5 makes it reviewable. P6 makes it feel senior.

---

## 19. Ticket backlog

Ticket format: **ID — title** · scope · acceptance. Sizes: S ≤ 1 day, M ≤ 3 days, L ≤ 1 week.

### P0 — Fork hygiene

**ANV-001 — Rename the fork (S)**
Scope: product name in UI title, logo text, `compose` project, binary `anvil`, README. Keep the Go module path until ANV-002.
Acceptance: `docker compose up` shows ANVIL; `anvil` binary starts; no ARTEX strings on the login page.

**ANV-002 — Go module rename decision (S)**
Scope: decide `github.com/<owner>/anvil` vs keep the upstream path; apply `go mod edit -module`, update imports with a codemod.
Acceptance: `go build ./...` green; no import of the old path.

**ANV-003 — CI: build, vet, targeted tests (S)**
Scope: add a workflow that builds the panel, runs `go vet`, and runs `go test ./agent ./server ./db -run 'Code|Chat|Conversation|Sandbox'`.
Acceptance: green on a clean checkout; runtime `data/` never enters the build context.

**ANV-004 — Merge slice 1 (`code` agent + conversation sandbox) (S)**
Scope: commit `4f613433` is the baseline; add a test that a code conversation gets a sandbox context and a non-code conversation does not.
Acceptance: unit test passes; manual chat in a dev stack runs `pwd` in `/workspace`.

**ANV-005 — Product mode flag (S)**
Scope: `ANVIL_PRODUCT_MODE=code|pentest` (default code) controlling seeded agents and visible pages.
Acceptance: code mode hides Assets/Traffic/Findings; pentest mode unchanged.

### P1 — Sandbox and repo

**ANV-010 — Coding worker image (M)**
Scope: `Dockerfile.code` with node 22, pnpm, go, python, gcc/make, ripgrep, chromium; compose wiring; per-domain image selection in the runner.
Acceptance: a worker container runs `node -v`, `go version`, `pnpm -v`, `pytest --version`; image ≤ 2.5 GB.

**ANV-011 — Extra binds in the runner (M)**
Scope: `ExecRequest.repo_path` validated against `ANVIL_REPO_ROOTS`; mount the source repo read-only at its own path; unit tests for path escape.
Acceptance: a sandboxed run sees the source repo; `../`, symlink and `:` escapes are rejected.

**ANV-012 — Repo CRUD + path validation (M)**
Scope: `repos` table, `/api/repos`, canonical path check, duplicate detection.
Acceptance: invalid paths rejected with 400; valid path listed; no write outside root.

**ANV-013 — Checkout lifecycle (M)**
Scope: create/remove a local clone + branch per task; record `task_checkouts`; refuse a non-empty workspace.
Acceptance: two tasks get isolated clones on `anvil/<task-id>`; deleting a task removes the clone and marks the row abandoned; the source repo is untouched.

**ANV-014 — Repo clone job (M)**
Scope: `POST /api/repos/clone` + `GET /api/clones/{job}`, in-memory job registry, https-only URL policy with an exact host allowlist, 15 min timeout, partial cleanup, repo row on success.
Acceptance: a public repo clones into `ANVIL_CLONE_ROOT`; a rejected URL and a failed clone record the exact error.

**ANV-015 — Workspace file browser for code tasks (S)**
Scope: reuse the Workspace page against the task checkout; show changed files first.
Acceptance: browse/edit a file in the clone; edits persist to the branch.

### P2 — Code agent pack

**ANV-020 — Seed code agents (S)**
Scope: `code`, `code_intake`, `code_planner`, `code_worker`, `code_reviewer`, `code_reporter` with prompts.
Acceptance: keys appear in `/api/agents`; prompts editable; no pentest tools bound.

**ANV-021 — Prompt pack (M)**
Scope: prompts encode read-first, minimal diff, cross-stack sync, evidence rules, stop-on-block.
Acceptance: a scripted conversation asks for a change and the agent reads files before editing.

**ANV-022 — Tool bindings (M)**
Scope: per-key tool sets from §8.1; `ToolResolve` filters.
Acceptance: intake has no Bash write tools; worker has no `add_intent`; reviewer cannot edit.

**ANV-023 — Repo-aware prefetch (M)**
Scope: replace coverage/credentials in `graphOverviewDataFor` with repo map, spec, open intents, last checks when `domain=code`.
Acceptance: prefetch payload contains no pentest keys; size stays under 8k tokens.

**ANV-024 — Chat code path hardening (S)**
Scope: `code` conversation sandbox persists across turns; cleanup on delete; error surface in chat.
Acceptance: two turns share files; deleting the conversation removes the worker container, its network and its proxy (a leaked container or network fails the test); errors are visible.
Known defect (slice 1, dev stack): turn cleanup can fail with `network ... has active endpoints (name:"artex-worker-code-1")` after the worker is removed; the container leaks. Fix in the runner: disconnect/force-remove the worker before removing the task network, and retry the network removal briefly.

### P3 — Verification

**ANV-030 — Evidence store generalization (M)**
Scope: `evidence.Store` accepts kinds beyond traffic; verify-on-write; migration of traffic callers.
Acceptance: store/verify a test report and a PNG; tampered bytes rejected; traffic tests still green.

**ANV-031 — `run_checks` tool (M)**
Scope: discover commands from `repos.check_cmds`, run in the sandbox, parse JUnit/JSON, store evidence, return structured results.
Acceptance: pass/fail/error parsed; timeout → error; output truncation recorded.

**ANV-032 — `record_verification` tool (S)**
Scope: write `verification_runs`, enforce criterion coverage and run kinds.
Acceptance: missing criterion rejected; fail after pass keeps the goal unmet.

**ANV-033 — Verification API + UI tab (M)**
Scope: `/api/tasks/{id}/verifications`, Checks tab with evidence links.
Acceptance: table shows kind, criterion, status, duration; evidence opens.

**ANV-034 — Proof policy abstraction (M)**
Scope: `ProofPolicy` interface; `pentestPolicy` = current logic; wire `prove_goal`.
Acceptance: existing pentest tests unchanged; policy unit tests pass.

**ANV-035 — Code proof policy (M)**
Scope: implement §9.1 (criteria coverage, kinds, head SHA match, reviewer threshold).
Acceptance: table tests for met/unmet; a green build without tests cannot close a behavior goal.

### P4 — Task loop

**ANV-040 — `tasks.domain` + spec/repo columns (S)**
Scope: migration `0032`, DTO, task creation UI/API.
Acceptance: code task defaults; pentest tasks unchanged.

**ANV-041 — Engine domain selection (M)**
Scope: choose agent keys per domain at `engine.go:1053-1061`; keep one loop.
Acceptance: a code task runs `code_planner`/`code_worker`; a pentest task runs the old keys.

**ANV-042 — Generic anchors (M)**
Scope: migration `0031`, `checkFactAnchors`, call sites in `tools.go`/`worker.go`.
Acceptance: code entities anchor facts; legacy assets still validate.

**ANV-043 — Code planner/worker prompts (M)**
Scope: decomposition by file/package, file scopes, check placement, reviewer handoff.
Acceptance: a 3-file change splits into non-overlapping intents.

**ANV-044 — File leases (M)**
Scope: reuse mutation leases per file/module; block conflicting work items.
Acceptance: two intents on the same file never run concurrently.

**ANV-045 — Reviewer trigger (M)**
Scope: run `code_reviewer` on diff size threshold; produce defects/fix intents.
Acceptance: a missing UI state is rejected with a fix intent; a clean diff passes.

### P5 — Intake, spec, review

**ANV-050 — Spec schema + API (M)**
Scope: `specs`, `/api/specs`, approve gate.
Acceptance: a task cannot start without an approved spec in code mode.

**ANV-051 — Clarification tool + blocking turn (M)**
Scope: `request_clarification`; intake waits; answers merge into the spec.
Acceptance: blocking question stops the turn; answer resumes and updates the spec.

**ANV-052 — Intake prompt + testable criteria (M)**
Scope: interview rules; reject vague criteria; test hints.
Acceptance: "make it better" produces questions, not a task.

**ANV-053 — Diff viewer + review actions (M)**
Scope: change set API, unified diff, approve/reject with note.
Acceptance: approve marks the change set; reject spawns a fix intent.

**ANV-054 — Review packet (M)**
Scope: reporter summary with evidence thumbnails and check table.
Acceptance: packet contains diff stat, checks, evidence links.

### P6 — Whole-project mind

**ANV-060 — Tree-sitter index (L)**
Scope: parse files → `code_entities` + edges; incremental by digest; index job + status.
Acceptance: 5k-file repo indexes < 60 s; re-index only changed files.

**ANV-061 — `repo_map` / `symbol_search` tools (M)**
Scope: ranked map, symbol lookup, references.
Acceptance: tools answer on the ANVIL repo; results cite file:line.

**ANV-062 — Conventions memory (M)**
Scope: ingest AGENTS.md/CONTRIBUTING/ADRs; `project_memory`; prefetch top-k.
Acceptance: a convention changes the agent's plan in a scripted test.

**ANV-063 — MCP integration (M)**
Scope: registry + visibility for graft/repowise/engram/playwright; stdio runner profile.
Acceptance: a code agent calls an MCP tool; untrusted framing preserved.

### P7 — Cleanup

**ANV-070 — Hide pentest pages by default (S)**
Scope: product mode gate for routes and nav.
Acceptance: code mode has no Assets/Traffic/Findings nav.

**ANV-071 — Remove the pentest pack (L)**
Scope: delete prompts, tool sets, proof policy, tables (or archive), docs.
Acceptance: build green; migrations reversible; no dead references.

**ANV-072 — Packaging and docs (M)**
Scope: README, install, quickstart, design docs, backup/restore, upgrade.
Acceptance: a new user installs, adds a repo, approves a spec, gets a green change.

---

## 20. Test strategy

| Layer | What | How |
|---|---|---|
| Policy | proof policy, verification rules | table tests, no DB |
| Tools | `run_checks`, `record_verification`, parsers | unit tests with fixtures |
| Sandbox | binds, path escape, image toolchains | integration test with a real runner |
| Loop | domain selection, claim/settle, proof gate | engine tests with a fake provider |
| Chat | sandbox context, workspace sharing | conversation tests + dev-stack smoke |
| UI | checks tab, diff viewer, spec approval | component tests + browser smoke |
| End-to-end | one real repo, one small ticket | scripted run in CI (nightly) |

Every ticket ships with its tests; no ticket is done on manual evidence alone.

---

## 21. Risks and open decisions

| Risk | Impact | Mitigation |
|---|---|---|
| Proof gate is too strict → tasks never finish | High | Start with build+typecheck+lint+unit; add e2e/visual per repo; allow manual criterion with explicit flag |
| Proof gate is too weak → confident wrong code | High | Reviewer + criterion-kind matrix + human merge |
| Repo import UX | Medium | Bind allowlist first; clone job second |
| Test runtime explodes | Medium | Per-intent timeouts, targeted tests, cache deps |
| Model cost | Medium | Budgets, cheaper model for planner, reviewer only on big diffs |
| Upstream drift | Medium | Keep pack boundaries; merge ARTEX infrequently; module fork decision |
| Sandbox escape | High | Existing hardening + no network + no host writes |
| Flaky tests | Medium | Record flaky flag; never treat as green |
| Multi-language repos | Medium | Index only tree-sitter languages; Bash fallback |

**Open decisions (need owner sign-off):**

1. Keep the Go module path or rename? (ANV-002)
2. Repo import: bind-first (v1) vs clone-first?
3. Does ANVIL keep pentest mode at all, or remove after P6?
4. Reviewer model: same model or a stronger one?
5. v1 check kinds: build/typecheck/lint/unit only, or include e2e/visual?
6. Checkout location: `data/tasks/<task id>` (chosen; it is the runner workspace) or a separate `data/checkouts` root?

---

## 22. Appendix

### A. Code reference map

| Concern | File |
|---|---|
| Engine loop | `server/engine.go:940-1015`, `:1068-1266`, `:1335-1385`, `:1431-1689` |
| Claims/leases | `db/exploration.go:1403-1496` |
| Planner | `agent/planner.go:564-766` |
| Worker | `agent/worker.go:624-871` |
| Tools | `agent/tools.go`, `agent/tools_insert.go` |
| Proof gate | `agent/tools.go:1607-1760` |
| Prompts | `agent/promptcatalog.go`, `agent/prompt.go` |
| Tool registry | `agent/toolcatalog.go`, `server/assembly.go:305-396` |
| Chat tools | `agent/chat.go:114-119` |
| Conversation sandbox (new) | `server/conversations.go` (`codeSandboxContext`) |
| Retest sandbox template | `server/finding_retest_sandbox.go:20-63` |
| Sandbox container | `sandbox/docker.go:811-828` |
| Worker image | `Dockerfile.worker` |
| Schema | `db/schema.sql` |
| UI pages | `web/src/app/(main)/...` |

### B. Glossary

- **Spec**: the approved problem statement + acceptance criteria + touch list.
- **Criterion**: one testable acceptance statement; the unit of proof.
- **Verification run**: one executed check with a status, command, and evidence.
- **Change set**: a base/head SHA pair with diff stat, the reviewable unit.
- **Worktree**: a per-task git checkout on its own branch.
- **Pack**: prompts + tool sets + proof policy for a domain.
