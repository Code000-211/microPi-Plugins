# microPi-Plugins

Official optional Go extensions for [microPi](https://github.com/Code000-211/microPi) (`upi`), built on the native Go Extension SDK (`github.com/MichaelKinsy/PiG/extensions/sdk`).

## Included Plugins

| Plugin | Path | Tools | Slash Command | Description |
|---|---|---|---|---|
| **Memory** | `extensions/memory` | `memory_recall`, `memory_propose`, `memory_flag_stale` | `/memory` | Persistent SQLite FTS5 project + system-wide memory with human-approved proposals, cache-preserving auto-recall, and staleness tracking. |
| **FastXiV** | `extensions/fastxiv` | `arxiv_search`, `arxiv_paper`, `arxiv_related`, `arxiv_fetch` | `/fastxiv` | Local arXiv paper harvester & sub-millisecond search (BM25 + entity graph + Personalized PageRank + OpenAlex citation prior) with on-demand Markdown/HTML/PDF/LaTeX download. |

## Included Skills (`skills/`)

- **Lean-Driven Development (`lean-*`)**: `lean-grill`, `lean-arch`, `lean-tickets`, `lean-implement`, `lean-tdd`, `lean-review`, `lean-debug` — full Lean 4 specification, TDD, and phase-gated debugging skill suite (see [skills/README.md](skills/README.md)).

## Installation

Install the full plugin pack directly in `upi`:

```bash
upi install https://github.com/Code000-211/microPi-Plugins
```

Or load an individual plugin for a single session:

```bash
upi -e /path/to/microPi-Plugins/extensions/memory
upi -e /path/to/microPi-Plugins/extensions/fastxiv
```

If you only want one of the two plugins installed permanently, point `upi install` or `settings.json` (`extensions`) at the specific subdirectory (`extensions/memory` or `extensions/fastxiv`).

## Usage

### Memory (`/memory`)
- `/memory` / `/memory help` — Show status summary (bare `/memory`) and grouped command help
- `/memory enable` / `/memory disable` — Enable or disable memory tools and auto-recall
- `/memory status` — Show memory store status, project scope, DB/settings paths, counts, and any duplicate-DB warning
- `/memory config [get [key] | set <key> <value> | reset [key]]` — Inspect, update, or reset `memory.json` settings
- `/memory install-cli [--dir <path>] [--src <path>]` — Build (`CGO_ENABLED=0`) and atomically install the standalone `upi-memory` CLI (defaults to `~/.local/bin`)
- `/memory uninstall-cli [--dir <path>]` — Remove the installed `upi-memory` binary from `~/.local/bin` (or `--dir`)
- `/memory review` — List pending proposals with near-duplicate, paraphrased-tombstone, and session-taint hints
- `/memory due` — List verified memories due for periodic review or flagged stale
- `/memory approve <id> [supersedes_id]` — Approve a pending candidate (optionally superseding an older verified memory)
- `/memory reject <id> [reason]` — Reject a candidate and record a rejected-value tombstone
- `/memory retract <id> [reason]` — Retract a verified memory, record a tombstone, cascade `depends_on` staleness, and taint-flag overlapping session-derived memories
- `/memory blocked` (`tombstones`) / `/memory unblock <tombstone_id> [reason]` — List or lift active rejected-value tombstones
- `/memory confirm <id> [--drop-missing]` — Confirm a verified memory is still valid and refresh its verified file-hash and Git commit baseline (blocks if cited files were deleted unless `--drop-missing` is passed)
- `/memory diff <id>` — Show the working-tree `git diff` for cited files since the recorded or last-confirmed commit
- `/memory edit <id> <new value>` — Edit a memory's value in place (checks secret guard and tombstones)
- `/memory add [--file <path>]... [project|system] <fact|decision|lesson|dead_end> <subject> | <predicate> | <value> | [evidence]` — Save a verified memory directly (with optional `--file` hash capture for project scope)
- `/memory link <from_id> <ruled_out_by|depends_on> <to_id>` / `/memory unlink <from_id> <ruled_out_by|depends_on> <to_id>` — Manage typed memory links (`dead_end` `ruled_out_by` `decision`; dependent `depends_on` dependency)
- `/memory export [--format md|json] [--scope project|system] [--once] <path>` — Export verified memories as OKF v0.3 Markdown or JSON (persistent auto-synced by default; use `--once` for one-shot; quote paths containing spaces)
- `/memory exports [list|remove <id|path>]` — List or unregister persistent auto-synced export copies
- `/memory import <project|system> <path>` — Import exported JSON or Markdown strictly as `candidate` memories for human review (explicit scope required)
- `/memory list [verified|candidate|rejected|stale|superseded|retracted|all]` — List entries by status (default `verified`)
- `/memory forget <id> [reason]` — Permanently delete a memory, its FTS entry, and orphaned evidence
- `/memory audit [limit]` — Show the append-only mutation audit log
- `/memory rebuild` — Rebuild the `porter unicode61` FTS5 index from verified SQLite rows

#### Standalone CLI (`upi-memory`)

Install from inside `upi` with `/memory install-cli`, or build/install manually with pure Go:

```bash
cd extensions/memory
CGO_ENABLED=0 go build -o ~/.local/bin/upi-memory ./cmd/upi-memory
# or:
CGO_ENABLED=0 go install ./cmd/upi-memory
```

`upi-memory` exposes the same human-authority v3 surface (`help`, `status`, `enable`, `disable`, `config`, `review`, `due`, `approve`, `confirm`, `diff`, `add`, `edit`, `reject`, `retract`, `forget`, `blocked`, `unblock`, `link`, `unlink`, `export`, `exports`, `import`, `list`, `audit`, `rebuild`) with global `--json` and `--cwd <dir>` flags accepted before or after the subcommand. In `--json` mode, errors are emitted as structured JSON on stdout (`{"ok":false,"code":"...","error":"...","details":{...}}`) with exit code `1`.

#### Paths & Configuration

- Database: `~/.micropi/state/memory/memory.db` (canonical `<configRoot>/state/memory/memory.db`; override with `MICROPI_MEMORY_DB`). Existing databases at `<agentDir>/state/memory/memory.db` are automatically migrated on open when the canonical DB does not exist; if both exist, canonical is left untouched and `status` prints a warning.
- Configuration: `memory.json` inside the `upi` agent directory (`~/.micropi/agent/memory.json` by default), with keys `enabled`, `autoRecall`, `autoRecallLimit`, `autoRecallMaxChars`, `autoRecallMinScore`, `reviewIntervalDays`, `includeSystemInRecall`, `checkFileStaleness`, `secretGuard` (`"block"|"redact"|"off"`), `secretGuardPII`, `secretGuardAllowlist`, and `similarityThreshold`.

### FastXiV (`/fastxiv`)
- `/fastxiv enable` / `/fastxiv disable` — Enable or disable local arXiv search tools
- `/fastxiv status` — Show local corpus, citation, and index stats
- `/fastxiv categories <tags>` — Configure arXiv categories (e.g. `cs.AI,cs.SE` or `cs.*`)
- `/fastxiv harvest [--from YYYY-MM-DD]` — Sync arXiv metadata via OAI-PMH
- `/fastxiv citations [--all]` — Sync OpenAlex citation counts
- `/fastxiv index` — Rebuild the local BM25 + entity graph index
- `/fastxiv pull <arxiv-id> [text|html|pdf|source] [dir]` — Download a paper locally
