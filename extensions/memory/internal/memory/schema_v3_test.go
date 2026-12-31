package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertHasColumns(t *testing.T, db *sql.DB, table string, want ...string) {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		got[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	for _, col := range want {
		if !got[col] {
			t.Errorf("table %s missing column %q (have: %v)", table, col, got)
		}
	}
}

func assertHasIndex(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&count); err != nil {
		t.Fatalf("check index %s: %v", name, err)
	}
	if count != 1 {
		t.Errorf("expected index %q to exist", name)
	}
}

func assertFTSPorterTokenizer(t *testing.T, db *sql.DB) {
	t.Helper()
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'memories_fts'`).Scan(&ddl); err != nil {
		t.Fatalf("read memories_fts ddl: %v", err)
	}
	if !strings.Contains(ddl, "porter unicode61") {
		t.Errorf("expected memories_fts to use porter unicode61 tokenizer, got DDL: %s", ddl)
	}
}

func assertSchemaVersion(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&got); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if got != want {
		t.Errorf("schema version = %d, want %d", got, want)
	}
}

func assertV3Schema(t *testing.T, db *sql.DB) {
	t.Helper()
	assertSchemaVersion(t, db, currentSchemaVersion)
	assertHasColumns(t, db, "evidence", "git_commit")
	assertHasColumns(t, db, "memories", "last_reviewed_at", "review_interval_days", "verified_file_hashes_json", "verified_git_commit")
	assertHasColumns(t, db, "retrieval_events", "session_id")
	assertHasColumns(t, db, "export_copies", "format")
	assertHasColumns(t, db, "memory_links", "from_id", "to_id", "scope_key", "rel_type", "created_at")
	assertHasIndex(t, db, "idx_memory_links_to")
	assertHasIndex(t, db, "idx_memory_links_scope")
	assertHasIndex(t, db, "idx_retrieval_scope_session")
	assertHasIndex(t, db, "idx_retrieval_session")
	assertFTSPorterTokenizer(t, db)
}

func TestFreshSchemaV3(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "memory.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	assertV3Schema(t, st.db)

	// Reopening an existing v3 database should be idempotent.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen v3: %v", err)
	}
	defer func() { _ = st2.Close() }()
	assertV3Schema(t, st2.db)

	// Foreign key ON DELETE CASCADE on memory_links should remove links when either endpoint is deleted.
	const ts = "2026-01-01T00:00:00.000000000Z"
	for _, id := range []string{"m1", "m2"} {
		if _, err := st2.db.Exec(`
			INSERT INTO memories(id, scope_key, kind, subject, predicate, value, canonical_key, status, valid_from, recorded_at, created_by)
			VALUES (?, 'proj', 'fact', 's', 'p', 'v', 'k', 'verified', ?, ?, 'human')`, id, ts, ts); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	if _, err := st2.db.Exec(`
		INSERT INTO memory_links(from_id, to_id, scope_key, rel_type, created_at)
		VALUES ('m1', 'm2', 'proj', 'depends_on', ?)`, ts); err != nil {
		t.Fatalf("insert memory_link: %v", err)
	}
	if _, err := st2.db.Exec(`DELETE FROM memories WHERE id = 'm2'`); err != nil {
		t.Fatalf("delete m2: %v", err)
	}
	var links int
	if err := st2.db.QueryRow(`SELECT COUNT(*) FROM memory_links`).Scan(&links); err != nil {
		t.Fatalf("count links: %v", err)
	}
	if links != 0 {
		t.Errorf("expected ON DELETE CASCADE to remove link, got %d", links)
	}
}

func seedLegacyDB(t *testing.T, dbPath string, version int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer func() { _ = db.Close() }()

	memReviewCols := ""
	if version >= 2 {
		memReviewCols = `
			last_reviewed_at     TEXT,
			review_interval_days INTEGER NOT NULL DEFAULT 30,`
	}

	ddl := `
CREATE TABLE schema_migrations (
	version    INTEGER PRIMARY KEY,
	applied_at TEXT NOT NULL
);
CREATE TABLE evidence (
	id               TEXT PRIMARY KEY,
	scope_key        TEXT NOT NULL,
	source_kind      TEXT NOT NULL,
	body             TEXT NOT NULL,
	session_id       TEXT NOT NULL DEFAULT '',
	entry_id         TEXT NOT NULL DEFAULT '',
	file_paths_json  TEXT NOT NULL DEFAULT '[]',
	file_hashes_json TEXT NOT NULL DEFAULT '{}',
	created_at       TEXT NOT NULL
);
CREATE INDEX idx_evidence_scope ON evidence(scope_key);
CREATE TABLE memories (
	id                   TEXT PRIMARY KEY,
	scope_key            TEXT NOT NULL,
	kind                 TEXT NOT NULL,
	subject              TEXT NOT NULL,
	predicate            TEXT NOT NULL,
	value                TEXT NOT NULL,
	canonical_key        TEXT NOT NULL,
	status               TEXT NOT NULL,
	valid_from           TEXT NOT NULL,
	valid_to             TEXT,
	recorded_at          TEXT NOT NULL,
	expired_at           TEXT,
	created_by           TEXT NOT NULL,
	approved_by          TEXT NOT NULL DEFAULT '',
	approved_at          TEXT,` + memReviewCols + `
	supersedes_id        TEXT NOT NULL DEFAULT '',
	stale_reason         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_memories_scope_status ON memories(scope_key, status);
CREATE INDEX idx_memories_scope_key ON memories(scope_key, canonical_key);
CREATE TABLE memory_evidence (
	memory_id   TEXT NOT NULL,
	evidence_id TEXT NOT NULL,
	linked_at   TEXT NOT NULL,
	PRIMARY KEY (memory_id, evidence_id),
	FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE,
	FOREIGN KEY (evidence_id) REFERENCES evidence(id) ON DELETE CASCADE
);
CREATE INDEX idx_memory_evidence_ev ON memory_evidence(evidence_id);
CREATE TABLE rejected_values (
	id               TEXT PRIMARY KEY,
	scope_key        TEXT NOT NULL,
	canonical_key    TEXT NOT NULL,
	normalized_value TEXT NOT NULL,
	reason           TEXT NOT NULL DEFAULT '',
	rejected_by      TEXT NOT NULL,
	rejected_at      TEXT NOT NULL,
	expires_at       TEXT
);
CREATE INDEX idx_rejected_lookup ON rejected_values(scope_key, canonical_key, normalized_value);
CREATE TABLE mutation_audit (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	ts          TEXT NOT NULL,
	actor       TEXT NOT NULL,
	action      TEXT NOT NULL,
	scope_key   TEXT NOT NULL,
	target_id   TEXT NOT NULL,
	before_json TEXT NOT NULL DEFAULT '',
	after_json  TEXT NOT NULL DEFAULT '',
	reason      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_audit_scope ON mutation_audit(scope_key, seq);
CREATE TRIGGER trg_mutation_audit_no_update BEFORE UPDATE ON mutation_audit BEGIN SELECT RAISE(ABORT, 'mutation_audit is append-only'); END;
CREATE TRIGGER trg_mutation_audit_no_delete BEFORE DELETE ON mutation_audit BEGIN SELECT RAISE(ABORT, 'mutation_audit is append-only'); END;
CREATE TABLE retrieval_events (
	id                 TEXT PRIMARY KEY,
	ts                 TEXT NOT NULL,
	scope_key          TEXT NOT NULL,
	query              TEXT NOT NULL,
	candidate_ids_json TEXT NOT NULL,
	injected_ids_json  TEXT NOT NULL,
	dropped_count      INTEGER NOT NULL
);
CREATE INDEX idx_retrieval_scope ON retrieval_events(scope_key, ts);
CREATE TABLE export_copies (
	id          TEXT PRIMARY KEY,
	scope_key   TEXT NOT NULL,
	target_path TEXT NOT NULL,
	exported_at TEXT NOT NULL
);
CREATE INDEX idx_export_scope ON export_copies(scope_key);
CREATE VIRTUAL TABLE memories_fts USING fts5(
	memory_id UNINDEXED,
	scope_key UNINDEXED,
	kind UNINDEXED,
	subject,
	predicate,
	value,
	evidence_body,
	tokenize='unicode61'
);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("create v%d schema: %v", version, err)
	}
	const ts = "2026-01-10T12:00:00.000000000Z"
	if _, err := db.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version, ts); err != nil {
		t.Fatalf("insert schema version: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO evidence(id, scope_key, source_kind, body, created_at)
		VALUES
			('ev1', 'proj', 'manual', 'Run database migrations before starting', ?),
			('ev2', 'proj', 'manual', 'Second evidence line for verifying concat', ?),
			('ev3', 'proj', 'manual', 'Unverified candidate migrations note', ?)`, ts, ts, ts); err != nil {
		t.Fatalf("insert evidence: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO memories(id, scope_key, kind, subject, predicate, value, canonical_key, status, valid_from, recorded_at, created_by, approved_by, approved_at)
		VALUES
			('m-verified', 'proj', 'lesson', 'database', 'startup', 'apply schema migrations first', 'database:startup', 'verified', ?, ?, 'agent', 'human', ?),
			('m-cand', 'proj', 'fact', 'database', 'draft', 'candidate migrations entry', 'database:draft', 'candidate', ?, ?, 'agent', '', NULL)`,
		ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("insert memories: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO memory_evidence(memory_id, evidence_id, linked_at)
		VALUES
			('m-verified', 'ev1', ?),
			('m-verified', 'ev2', ?),
			('m-cand', 'ev3', ?)`, ts, ts, ts); err != nil {
		t.Fatalf("insert memory_evidence: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO memories_fts(memory_id, scope_key, kind, subject, predicate, value, evidence_body)
		VALUES ('m-verified', 'proj', 'lesson', 'database', 'startup', 'apply schema migrations first', 'Run database migrations before starting')`); err != nil {
		t.Fatalf("insert fts: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO retrieval_events(id, ts, scope_key, query, candidate_ids_json, injected_ids_json, dropped_count)
		VALUES ('re1', ?, 'proj', 'db', '["m-verified"]', '["m-verified"]', 0)`, ts); err != nil {
		t.Fatalf("insert retrieval_events: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO export_copies(id, scope_key, target_path, exported_at)
		VALUES ('ex1', 'proj', '/tmp/mem.json', ?)`, ts); err != nil {
		t.Fatalf("insert export_copies: %v", err)
	}
}

func verifyMigratedDataAndPorter(t *testing.T, st *Store, wantBackfilledReview bool) {
	t.Helper()
	assertV3Schema(t, st.db)

	var (
		status        string
		value         string
		verifiedHash  string
		verifiedSHA   string
		lastReviewed  sql.NullString
		reviewDays    int
		exportFormat  string
		retrievalSess string
		evidenceSHA   string
	)
	if err := st.db.QueryRow(`
		SELECT status, value, verified_file_hashes_json, verified_git_commit, last_reviewed_at, review_interval_days
		FROM memories WHERE id = 'm-verified'`).
		Scan(&status, &value, &verifiedHash, &verifiedSHA, &lastReviewed, &reviewDays); err != nil {
		t.Fatalf("read m-verified: %v", err)
	}
	if status != "verified" || value != "apply schema migrations first" {
		t.Errorf("unexpected m-verified data: status=%q value=%q", status, value)
	}
	if verifiedHash != "" || verifiedSHA != "" {
		t.Errorf("unexpected v3 memory defaults: hashes=%q commit=%q", verifiedHash, verifiedSHA)
	}
	if wantBackfilledReview && !lastReviewed.Valid {
		t.Errorf("expected v1->v2->v3 to backfill last_reviewed_at for verified memory")
	}
	if reviewDays != 30 {
		t.Errorf("review_interval_days = %d, want 30", reviewDays)
	}
	if err := st.db.QueryRow(`SELECT format FROM export_copies WHERE id = 'ex1'`).Scan(&exportFormat); err != nil {
		t.Fatalf("read export_copies: %v", err)
	}
	if exportFormat != "json" {
		t.Errorf("export_copies.format = %q, want json", exportFormat)
	}
	if err := st.db.QueryRow(`SELECT session_id FROM retrieval_events WHERE id = 're1'`).Scan(&retrievalSess); err != nil {
		t.Fatalf("read retrieval_events: %v", err)
	}
	if retrievalSess != "" {
		t.Errorf("retrieval_events.session_id = %q, want empty", retrievalSess)
	}
	if err := st.db.QueryRow(`SELECT git_commit FROM evidence WHERE id = 'ev1'`).Scan(&evidenceSHA); err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	if evidenceSHA != "" {
		t.Errorf("evidence.git_commit = %q, want empty", evidenceSHA)
	}

	// Porter stemming: "migrations" indexed in value/evidence must match query "migrate".
	rows, err := st.db.Query(`SELECT memory_id FROM memories_fts WHERE memories_fts MATCH 'migrate'`)
	if err != nil {
		t.Fatalf("fts MATCH migrate: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan fts id: %v", err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != "m-verified" {
		t.Fatalf("fts MATCH 'migrate' = %v, want [m-verified]", ids)
	}

	// Joined evidence bodies from both ev1 and ev2 should be present in rebuilt FTS row.
	var evBody string
	if err := st.db.QueryRow(`SELECT evidence_body FROM memories_fts WHERE memory_id = 'm-verified'`).Scan(&evBody); err != nil {
		t.Fatalf("read evidence_body: %v", err)
	}
	if !strings.Contains(evBody, "Run database migrations before starting") || !strings.Contains(evBody, "Second evidence line for verifying concat") {
		t.Errorf("rebuilt FTS evidence_body missing joined evidence: %q", evBody)
	}
}

func TestUpgradeV1ToV3(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v1.db")
	seedLegacyDB(t, dbPath, 1)

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open v1->v3: %v", err)
	}
	defer func() { _ = st.Close() }()

	verifyMigratedDataAndPorter(t, st, true)
}

func TestUpgradeV2ToV3(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v2.db")
	seedLegacyDB(t, dbPath, 2)

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open v2->v3: %v", err)
	}
	defer func() { _ = st.Close() }()

	verifyMigratedDataAndPorter(t, st, false)
}

func TestMigrateLegacyScopeIncludesMemoryLinks(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		legacy    = "project:legacy"
		canonical = "project:canonical"
		ts        = "2026-01-01T00:00:00.000000000Z"
	)
	for _, id := range []string{"m-from", "m-to"} {
		if _, err := st.db.Exec(`
			INSERT INTO memories(id, scope_key, kind, subject, predicate, value, canonical_key, status, valid_from, recorded_at, created_by)
			VALUES (?, ?, 'fact', 's', 'p', ?, ?, 'verified', ?, ?, 'human')`,
			id, legacy, id, id, ts, ts); err != nil {
			t.Fatalf("insert memory %s: %v", id, err)
		}
	}
	if _, err := st.db.Exec(`
		INSERT INTO memory_links(from_id, to_id, scope_key, rel_type, created_at)
		VALUES ('m-from', 'm-to', ?, 'depends_on', ?)`, legacy, ts); err != nil {
		t.Fatalf("insert link: %v", err)
	}

	if err := st.migrateLegacyScope(legacy, canonical); err != nil {
		t.Fatalf("migrateLegacyScope: %v", err)
	}

	var gotScope string
	if err := st.db.QueryRow(`SELECT scope_key FROM memory_links WHERE from_id = 'm-from' AND to_id = 'm-to'`).Scan(&gotScope); err != nil {
		t.Fatalf("query migrated link: %v", err)
	}
	if gotScope != canonical {
		t.Errorf("memory_links.scope_key = %q, want %q", gotScope, canonical)
	}

	// Verify EXISTS check also catches a legacy scope present only in memory_links.
	const onlyLinkLegacy = "project:only-link-legacy"
	if _, err := st.db.Exec(`
		INSERT INTO memory_links(from_id, to_id, scope_key, rel_type, created_at)
		VALUES ('m-from', 'm-to', ?, 'ruled_out_by', ?)`, onlyLinkLegacy, ts); err != nil {
		t.Fatalf("insert only-link legacy row: %v", err)
	}
	if err := st.migrateLegacyScope(onlyLinkLegacy, canonical); err != nil {
		t.Fatalf("migrateLegacyScope (only link): %v", err)
	}
	if err := st.db.QueryRow(`SELECT scope_key FROM memory_links WHERE from_id = 'm-from' AND to_id = 'm-to' AND rel_type = 'ruled_out_by'`).Scan(&gotScope); err != nil {
		t.Fatalf("query only-link migrated row: %v", err)
	}
	if gotScope != canonical {
		t.Errorf("only-link memory_links.scope_key = %q, want %q", gotScope, canonical)
	}
}

func TestSettingsV3DefaultsRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	prev := agentDirFunc.Load()
	SetAgentDir(func() (string, error) { return dir, nil })
	t.Cleanup(func() {
		if prev == nil {
			agentDirFunc.Store(nil)
		} else {
			agentDirFunc.Store(prev)
		}
	})

	defs := DefaultSettings()
	if defs.AutoRecallMinScore != DefaultAutoRecallMinScore {
		t.Errorf("AutoRecallMinScore default = %v, want %v", defs.AutoRecallMinScore, DefaultAutoRecallMinScore)
	}
	if defs.SecretGuard != SecretGuardBlock {
		t.Errorf("SecretGuard default = %q, want %q", defs.SecretGuard, SecretGuardBlock)
	}
	if defs.SecretGuardPII {
		t.Errorf("SecretGuardPII default = true, want false")
	}
	if defs.SecretGuardAllowlist != nil {
		t.Errorf("SecretGuardAllowlist default = %v, want nil", defs.SecretGuardAllowlist)
	}
	if defs.SimilarityThreshold != DefaultSimilarityThreshold {
		t.Errorf("SimilarityThreshold default = %v, want %v", defs.SimilarityThreshold, DefaultSimilarityThreshold)
	}

	// Absent fields keep defaults when loading older memory.json.
	if err := os.WriteFile(SettingsPath(), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatalf("write legacy settings: %v", err)
	}
	loaded := LoadSettings()
	if !loaded.Enabled || loaded.AutoRecallMinScore != DefaultAutoRecallMinScore || loaded.SecretGuard != SecretGuardBlock || loaded.SimilarityThreshold != DefaultSimilarityThreshold {
		t.Errorf("absent fields did not inherit defaults: %+v", loaded)
	}

	// Explicit autoRecallMinScore: 0 must stay 0; valid custom values round-trip.
	want := DefaultSettings()
	want.Enabled = true
	want.AutoRecallMinScore = 0
	want.SecretGuard = SecretGuardRedact
	want.SecretGuardPII = true
	want.SecretGuardAllowlist = []string{"pii_email"}
	want.SimilarityThreshold = 0.72
	if err := SaveSettings(want); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	got := LoadSettings()
	if got.AutoRecallMinScore != 0 {
		t.Errorf("explicit AutoRecallMinScore=0 got %v", got.AutoRecallMinScore)
	}
	if got.SecretGuard != SecretGuardRedact || !got.SecretGuardPII || len(got.SecretGuardAllowlist) != 1 || got.SecretGuardAllowlist[0] != "pii_email" || got.SimilarityThreshold != 0.72 {
		t.Errorf("round-trip mismatch: got %+v want %+v", got, want)
	}

	// Negative AutoRecallMinScore clamps to 0; invalid SecretGuard -> "block"; out-of-range SimilarityThreshold -> 0.55.
	bad := DefaultSettings()
	bad.AutoRecallMinScore = -3.5
	bad.SecretGuard = "invalid"
	bad.SimilarityThreshold = 1.5
	if err := SaveSettings(bad); err != nil {
		t.Fatalf("SaveSettings bad: %v", err)
	}
	clamped := LoadSettings()
	if clamped.AutoRecallMinScore != 0 {
		t.Errorf("negative AutoRecallMinScore = %v, want 0", clamped.AutoRecallMinScore)
	}
	if clamped.SecretGuard != SecretGuardBlock {
		t.Errorf("invalid SecretGuard = %q, want %q", clamped.SecretGuard, SecretGuardBlock)
	}
	if clamped.SimilarityThreshold != DefaultSimilarityThreshold {
		t.Errorf("SimilarityThreshold > 1 = %v, want %v", clamped.SimilarityThreshold, DefaultSimilarityThreshold)
	}

	// SimilarityThreshold <= 0 and NaN clamp to default; AutoRecallMinScore NaN/Inf clamp to 0.
	rawJSON, _ := json.Marshal(map[string]any{
		"secretGuard":         "",
		"similarityThreshold": 0,
		"autoRecallMinScore":  -1,
	})
	if err := os.WriteFile(SettingsPath(), rawJSON, 0o600); err != nil {
		t.Fatalf("write raw settings: %v", err)
	}
	clamped2 := LoadSettings()
	if clamped2.SecretGuard != SecretGuardBlock || clamped2.SimilarityThreshold != DefaultSimilarityThreshold || clamped2.AutoRecallMinScore != 0 {
		t.Errorf("load clamping mismatch: %+v", clamped2)
	}

	nanSettings := DefaultSettings()
	nanSettings.AutoRecallMinScore = math.NaN()
	nanSettings.SimilarityThreshold = math.NaN()
	normalizeSettings(&nanSettings)
	if nanSettings.AutoRecallMinScore != 0 || nanSettings.SimilarityThreshold != DefaultSimilarityThreshold {
		t.Errorf("NaN normalization mismatch: %+v", nanSettings)
	}
}

func TestV3TypesAndStructuredErrors(t *testing.T) {
	if !LinkRuledOutBy.Valid() || !LinkDependsOn.Valid() || LinkType("other").Valid() {
		t.Errorf("LinkType.Valid returned unexpected result")
	}
	if !ExportFormatJSON.Valid() || !ExportFormatMD.Valid() || ExportFormat("xml").Valid() {
		t.Errorf("ExportFormat.Valid returned unexpected result")
	}

	secErr := &SecretDetectedError{RuleIDs: []string{"aws_key"}, Fields: []string{"value"}}
	if !errors.Is(secErr, ErrSecretDetected) {
		t.Errorf("SecretDetectedError does not unwrap to ErrSecretDetected")
	}
	if !strings.Contains(secErr.Error(), "aws_key") || !strings.Contains(secErr.Error(), "value") {
		t.Errorf("SecretDetectedError.Error() = %q", secErr.Error())
	}

	missErr := &MissingCitedFilesError{Paths: []string{"a/b.go", "c.go"}}
	if !errors.Is(missErr, ErrMissingCitedFiles) {
		t.Errorf("MissingCitedFilesError does not unwrap to ErrMissingCitedFiles")
	}
	if !strings.Contains(missErr.Error(), "a/b.go") || !strings.Contains(missErr.Error(), "c.go") {
		t.Errorf("MissingCitedFilesError.Error() = %q", missErr.Error())
	}
}
