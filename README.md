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
- `/memory status` — Show memory store status, project scope, and counts
- `/memory enable` / `/memory disable` — Enable or disable memory tools & auto-recall
- `/memory list [active|pending|stale|archived]` — List entries
- `/memory review` — Interactively approve, reject, or archive pending proposals
- `/memory add <fact>` — Save a verified project memory directly
- `/memory search <query>` — Search verified memories

### FastXiV (`/fastxiv`)
- `/fastxiv enable` / `/fastxiv disable` — Enable or disable local arXiv search tools
- `/fastxiv status` — Show local corpus, citation, and index stats
- `/fastxiv categories <tags>` — Configure arXiv categories (e.g. `cs.AI,cs.SE` or `cs.*`)
- `/fastxiv harvest [--from YYYY-MM-DD]` — Sync arXiv metadata via OAI-PMH
- `/fastxiv citations [--all]` — Sync OpenAlex citation counts
- `/fastxiv index` — Rebuild the local BM25 + entity graph index
- `/fastxiv pull <arxiv-id> [text|html|pdf|source] [dir]` — Download a paper locally
