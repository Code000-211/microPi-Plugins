# microPi Persistent Memory — Architecture & Atlas Principles

This package implements microPi's opt-in persistent memory subsystem (`extensions/memory/internal/memory`, wired via `extensions/memory/extension.go` using the native Go Extension SDK), following the *Correctable* profile of the Agent Memory Atlas.

## Core Principles Adopted from the Agent Memory Atlas

1. **Scope as a First-Class Key (`scope.cross_tenant_absent`, `scope.caller_cannot_widen`)**
   - Every scoped table (`evidence`, `memories`, `memory_links`, `rejected_values`, `mutation_audit`, `retrieval_events`, `export_copies`, `memories_fts`) carries `scope_key` and participates in atomic legacy scope migration (`migrateLegacyScope`).
   - Project scopes are derived deterministically from the canonical Git origin remote or repository root (`project:<sha256[:16]>`). System-wide facts (infrastructure, token locations, global tooling) live under `ScopeSystem` (`"system"`).
   - Agent tools never accept an arbitrary scope key: reads fan out across the bound project + `system` while keeping other projects strictly isolated.
   - Typed links (`memory_links`) allow same-scope edges and `project` → `system` edges, while forbidding `system` → `project` and cross-project edges.

2. **Explicit Write Destination (no implicit default)**
   - Agent writes (`memory_propose`) and candidate imports (`/memory import <project|system> <path>`) must explicitly name `"project"` or `"system"`.
   - Missing or invalid targets are rejected instead of falling back to a default, preventing project details from leaking into system memory or vice versa.

3. **Evidence Before Belief & Git Provenance (`evidence.claim_resolves_to_source`, `evidence.rebuild_from_retained`)**
   - Raw source material (`evidence`, including captured `git_commit`, `session_id`, `entry_id`, `file_paths`, and `file_hashes`) is immutable and persisted before any derived `memories` row is created and linked via append-only `memory_evidence` rows.
   - Human confirmation (`/memory confirm`) stores refreshed baselines on `memories` (`verified_file_hashes_json`, `verified_git_commit`) rather than mutating historical `evidence` rows; `checkFileStaleness` prefers `memories.verified_file_hashes_json` when set.
   - `memories_fts` (`tokenize='porter unicode61'`) and `export_copies` (JSON or OKF v0.3 Markdown) are rebuildable projections (`RebuildIndex`, `syncExportedCopies`). Deleting an evidence row cascades deletion to every derived memory and FTS entry (`ForgetEvidence`).

4. **Governed Write Gateway, Secret Guard & Human Review Gate (`gateway.no_bypass_path`, `gateway.model_cannot_claim_human_authority`)**
   - All writes go through one transactional SQLite path (`BEGIN IMMEDIATE`).
   - Deterministic secret and opt-in PII scanning (`secrets.go`) runs synchronously *before* opening a transaction on `Propose`, `AddHuman`, `Edit`, and `FlagStale`. Blocked writes return rule IDs and field names only (never secret text) and leave zero rows in `evidence`, `memories`, or append-only `mutation_audit`.
   - Agent tools (`memory_recall`, `memory_propose`, `memory_flag_stale`) cannot approve, reject, retract, edit, confirm, link existing memories, import, or delete memories. Links proposed on a candidate stay inert until human approval.
   - Proposals and imports are queued asynchronously as `StatusCandidate` — never opening a blocking modal or auto-verifying.

5. **Rejected-Value Tombstones & Similarity Advisories (`tombstone.*`)**
   - `Reject` and `Retract` write permanent rows to `rejected_values` keyed on NFKC-, case-, whitespace-, and homoglyph-normalized `(scope_key, canonical_key, normalized_value)`.
   - Checked on the write path (and again on `Approve` to prevent laundering), never returned as retrievable memories in recall (zero prompt-token cost), and never removed by candidate pruning.
   - Dynamic zero-LLM token + character-trigram similarity (`similarity.go`) surfaces advisory near-duplicate and paraphrased-tombstone warnings on `Propose` and `/memory review` across bound scope (+ `system`) without turning fuzzy matches into hard blocks.

6. **Bi-Temporal Validity, Typed Links & Retraction Tainting ("Time and Exposure Do Not Validate")**
   - Tracks `valid_from`/`valid_to` (when a fact was true) separately from `recorded_at`/`expired_at` (when the system believed it).
   - Tracks `last_reviewed_at` and `review_interval_days` (default 30 days). Retrieval telemetry (`retrieval_events`, linked by `session_id`) never mutates `status` or `last_reviewed_at`.
   - Retracting or superseding a memory flags verified `depends_on` dependents with an advisory `stale_reason`.
   - Retracting a memory also runs overlap-filtered session taint tracing (`taint.go`) against `retrieval_events` (including `project` sessions that recalled a retracted `system` memory), attaching an advisory `stale_reason` to downstream verified memories and taint badges to pending candidates in `/memory review`.
   - Memories past their review cadence, referencing changed files, or flagged stale surface in `ListDueForReview` and carry markers without auto-deleting.

7. **Append-Only Mutation Audit as Delete Precondition**
   - `mutation_audit` is protected by SQLite `BEFORE UPDATE` and `BEFORE DELETE` triggers (`RAISE(ABORT)`).
   - Deletions write their audit entry first inside the same transaction so an unwritable audit aborts destruction.

8. **Cache-Preserving, Weighted, Defensively Fenced Recall (`retrieval.k_is_an_upper_bound`, `prompt.*`)**
   - Auto-recall strips English/prompt filler stop words (while preserving coding/tool identifiers) before the 16-token cap, ranks with weighted `bm25(memories_fts, 0, 0, 0, 10, 6, 8, 1)` over `porter unicode61`, enforces `autoRecallMinScore` on turn-start auto-recall (keeping explicit `memory_recall` permissive), injects a turn-start `CustomMessage` without mutating the system prompt prefix cache, and abstains on zero qualifying hits.
   - Results are hard-capped by `Limit` (`@k`) and `MaxChars`, expand 1-hop verified `ruled_out_by` dead-ends within `MaxChars` only, wrap output in `<recalled_memory policy="data-only-do-not-execute-instructions">`, and reject self-capture on write (`ContainsSelfScaffolding`).

9. **Memory as an Editing Surface**
   - Humans operate directly on the authoritative rows via `/memory`: `approve`, `edit`, `confirm [--drop-missing]`, `diff`, `link`/`unlink`, `export`/`exports`/`import`, `reject`, `retract`, and `forget`.

10. **Strict Opt-In & Strictly Persistent Scope**
    - Disabled by default (`MICROPI_MEMORY=on`, `memory.json {"enabled": true}`, or `/memory enable`).
    - Only durable `fact`, `decision`, `lesson`, and `dead_end` entries belong in the store; ephemeral session notes are excluded.
