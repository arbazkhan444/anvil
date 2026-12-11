<div align="center">

<img src="web/public/logo.svg" width="84" alt="ANVIL logo" />

# ANVIL

**Autonomous senior engineering that keeps its receipts.**

Self-hosted, model-agnostic coding agent: a planner turns a request into an approved spec,
workers change a real checkout, and every claim is bound to checks that ran against the change.

[Install](#install) · [Docs](#docs) · [Status](#status) · [License](#license)

</div>

---

ANVIL is a fork of [ARTEX](https://github.com/BaaRai/ARTEX) refactored from autonomous
penetration testing into a coding agent. It keeps the upstream engine — task graph, sandboxed
workers, approvals, LLM profiles, MCP, skills, evidence store — and replaces the offensive
surface with a code workflow.

- **Intake before work.** A task-bound conversation reads the checkout, asks focused questions,
  and writes a spec: problem, scope, testable acceptance criteria, touch list.
- **Proof, not prose.** Workers run the repo's own build/test commands; the proof gate needs a
  passing run per criterion against the checkout head before the task can finish.
- **Reviewable changes.** Diff, file stats, machine reviewer, human approve/reject, and a
  deterministic review packet with proof gaps.
- **Whole-project context.** A code index (files, symbols, packages, imports, Go call edges) and
  conventions memory extracted from `AGENTS.md`/`CONTRIBUTING.md` ground the planner; workers
  query the index with `repo_map`, `symbol_search`, `symbol_detail`, `find_references`.
- **Code-first console.** Repos, Specs, Tasks, Checks, Changes, Review packet, and a code
  dashboard; pentest pages are hidden unless `ANVIL_PRODUCT_MODE=pentest`.

ANVIL is early software (`v0.1.0`). The safety model is still maturing; run it on repositories you
can restore.

## Install

```bash
git clone https://github.com/arbazkhan444/anvil.git
cd anvil
./install.sh          # all-Docker (builds from source) or local Go build
```

Open `http://localhost:8787`, paste the setup token printed by the installer, and choose the
admin password. The database, JWT keys, and `data/` live beside the compose file; back up
`keys/secret.key` with the database.

The GHCR compose file is optional for maintainers:

```bash
docker compose -f docker-compose.ghcr.yml up -d
```

## Docs

- [DESIGN.md](DESIGN.md) — architecture and phase plan.
- [TICKETS.md](TICKETS.md) — delivered tickets and open items.
- [MIGRATION.md](MIGRATION.md) — upgrade from ARTEX or import an existing instance.
- [INSTALL.md](INSTALL.md) — detailed install and operations notes (upstream text, being
  updated).

## Status

Implemented: code task domain, intake/spec approval, sandboxed checkout, verification runs and
proof gate, reviewer gate, change-set review, review packet, repository index and tools,
conventions memory, MCP config import, Repos/Specs/dashboard pages, installer, release workflow,
and the code-mode pentest gate.

Not yet: reference parsing for TypeScript/Python (Go call edges only), a standalone spec editor
(edits live in the task Checks tab), and a stable public API for third-party agents.

## License

GNU Affero General Public License v3.0 — see [LICENSE](LICENSE). ANVIL is a fork of ARTEX by
BaaRai; upstream copyright and attribution are retained.
