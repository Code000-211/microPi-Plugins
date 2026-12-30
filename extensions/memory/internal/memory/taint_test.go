package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func insertRetrievalEventForTest(t *testing.T, s *Store, id, scopeKey, sessionID string, ts time.Time, injectedIDs []string) {
	t.Helper()
	injectedJSON, err := json.Marshal(injectedIDs)
	if err != nil {
		t.Fatalf("marshal injectedIDs: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO retrieval_events(id, ts, scope_key, session_id, query, candidate_ids_json, injected_ids_json, dropped_count)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
		id, formatTime(ts), scopeKey, sessionID, "test query", string(injectedJSON), string(injectedJSON),
	); err != nil {
		t.Fatalf("insert retrieval_events: %v", err)
	}
}

func markMemoryRetractedForTest(t *testing.T, s *Store, memID string) Memory {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE memories SET status = ? WHERE id = ?`, string(StatusRetracted), memID); err != nil {
		t.Fatalf("update status retracted: %v", err)
	}
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	var scopeKey string
	if err := conn.QueryRowContext(context.Background(), `SELECT scope_key FROM memories WHERE id = ?`, memID).Scan(&scopeKey); err != nil {
		t.Fatalf("scan scopeKey: %v", err)
	}
	m, err := getMemoryConn(context.Background(), conn, scopeKey, memID)
	if err != nil {
		t.Fatalf("getMemoryConn: %v", err)
	}
	return m
}

func runTaintDownstreamForTest(t *testing.T, s *Store, retracted Memory, now time.Time) int {
	t.Helper()
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	flagged, err := taintDownstreamConn(ctx, conn, retracted, now)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("taintDownstreamConn: %v", err)
	}
	return flagged
}

func TestTaintDownstreamAndNegativeControls(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "taint.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	proj, err := s.Scope("project:taint1")
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return t0 }

	retractedRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "rate-limit",
		Predicate:    "throttle_cap",
		Value:        "API gateway rate limit is 100 req/s",
		SourceKind:   SourceManual,
		SessionID:    "sess-origin",
		FilePaths:    []string{"./config/limits.yaml"},
		EvidenceBody: "Initial limit doc",
	})
	if err != nil {
		t.Fatalf("AddHuman retracted source: %v", err)
	}

	// Negative control 1: same session, overlapping topic, but created BEFORE recall.
	s.now = func() time.Time { return t0.Add(5 * time.Minute) }
	beforeRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "rate-limit",
		Predicate:    "client_backoff",
		Value:        "Client retry uses rate limit backoff",
		SourceKind:   SourceManual,
		SessionID:    "sess-a",
		EvidenceBody: "Written before recall",
	})
	if err != nil {
		t.Fatalf("AddHuman beforeRes: %v", err)
	}

	// Session "sess-a" recalls the retracted memory at t0+10m.
	insertRetrievalEventForTest(t, s, "ret_1", proj.ScopeKey(), "sess-a", t0.Add(10*time.Minute), []string{retractedRes.Memory.ID})

	// Positive 1: same session, AFTER recall, lexical overlap.
	s.now = func() time.Time { return t0.Add(15 * time.Minute) }
	lexicalRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "rate-limit",
		Predicate:    "retry_budget",
		Value:        "Cap client bursts under the gateway rate limit",
		SourceKind:   SourceManual,
		SessionID:    "sess-a",
		EvidenceBody: "Derived after recall",
	})
	if err != nil {
		t.Fatalf("AddHuman lexicalRes: %v", err)
	}

	// Positive 2: same session, AFTER recall, NO lexical overlap, ONLY file-path overlap.
	s.now = func() time.Time { return t0.Add(16 * time.Minute) }
	fileOverlapRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "yaml-schema",
		Predicate:    "indentation",
		Value:        "Keep two spaces in YAML manifests",
		SourceKind:   SourceManual,
		SessionID:    "sess-a",
		FilePaths:    []string{"config/limits.yaml"},
		EvidenceBody: "Observed while editing limits.yaml",
	})
	if err != nil {
		t.Fatalf("AddHuman fileOverlapRes: %v", err)
	}

	// Negative control 2: same session, AFTER recall, unrelated topic and file.
	s.now = func() time.Time { return t0.Add(17 * time.Minute) }
	unrelatedRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "editor",
		Predicate:    "tab_width",
		Value:        "Use tabs for Go source formatting",
		SourceKind:   SourceManual,
		SessionID:    "sess-a",
		FilePaths:    []string{"cmd/main.go"},
		EvidenceBody: "Unrelated note",
	})
	if err != nil {
		t.Fatalf("AddHuman unrelatedRes: %v", err)
	}

	// Negative control 3: DIFFERENT session, AFTER recall, overlapping topic.
	s.now = func() time.Time { return t0.Add(18 * time.Minute) }
	otherSessRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "rate-limit",
		Predicate:    "queue_size",
		Value:        "Size worker queue for API gateway rate limit",
		SourceKind:   SourceManual,
		SessionID:    "sess-b",
		EvidenceBody: "Different session",
	})
	if err != nil {
		t.Fatalf("AddHuman otherSessRes: %v", err)
	}

	retracted := markMemoryRetractedForTest(t, s, retractedRes.Memory.ID)
	flagged := runTaintDownstreamForTest(t, s, retracted, t0.Add(20*time.Minute))
	if flagged != 2 {
		t.Fatalf("flagged = %d, want 2", flagged)
	}

	wantNote := fmt.Sprintf("review: session recalled retracted %s", retracted.ID)
	for _, id := range []string{lexicalRes.Memory.ID, fileOverlapRes.Memory.ID} {
		m, err := proj.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if m.Status != StatusVerified {
			t.Fatalf("tainted memory %s status = %s, want verified", id, m.Status)
		}
		if !strings.Contains(m.StaleReason, wantNote) {
			t.Fatalf("tainted memory %s stale_reason = %q, want substring %q", id, m.StaleReason, wantNote)
		}
	}

	for _, id := range []string{beforeRes.Memory.ID, unrelatedRes.Memory.ID, otherSessRes.Memory.ID} {
		m, err := proj.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if m.StaleReason != "" {
			t.Fatalf("negative control %s unexpectedly tainted: %q", id, m.StaleReason)
		}
	}

	// Re-running must be idempotent (no duplicate reason, 0 newly flagged).
	flaggedAgain := runTaintDownstreamForTest(t, s, retracted, t0.Add(21*time.Minute))
	if flaggedAgain != 0 {
		t.Fatalf("second run flagged = %d, want 0", flaggedAgain)
	}

	// Verify audit entries were written for flag_tainted.
	audits, err := proj.AuditLog(ctx, 20)
	if err != nil {
		t.Fatalf("AuditLog: %v", err)
	}
	taintAudits := 0
	for _, a := range audits {
		if a.Action == "flag_tainted" {
			taintAudits++
		}
	}
	if taintAudits != 2 {
		t.Fatalf("flag_tainted audit count = %d, want 2", taintAudits)
	}
}

func TestTaintSystemRetractionAcrossProjectSession(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "taint-sys.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	sys := s.System()
	proj, err := s.Scope("project:downstream")
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}

	t0 := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return t0 }

	sysRes, err := sys.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "docker-registry",
		Predicate:    "mirror",
		Value:        "Pull base images from registry.internal mirror",
		SourceKind:   SourceManual,
		SessionID:    "sess-sys",
		EvidenceBody: "Infra doc",
	})
	if err != nil {
		t.Fatalf("AddHuman sys: %v", err)
	}

	// Project session recalls the system memory.
	insertRetrievalEventForTest(t, s, "ret_sys_1", proj.ScopeKey(), "sess-proj", t0.Add(5*time.Minute), []string{sysRes.Memory.ID})

	// Project memory written later in that session overlapping on docker-registry / mirror.
	s.now = func() time.Time { return t0.Add(10 * time.Minute) }
	projRes, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "docker-registry",
		Predicate:    "ci_pull",
		Value:        "Configure CI mirror authentication for registry.internal",
		SourceKind:   SourceManual,
		SessionID:    "sess-proj",
		EvidenceBody: "CI setup",
	})
	if err != nil {
		t.Fatalf("AddHuman proj: %v", err)
	}

	retracted := markMemoryRetractedForTest(t, s, sysRes.Memory.ID)
	flagged := runTaintDownstreamForTest(t, s, retracted, t0.Add(15*time.Minute))
	if flagged != 1 {
		t.Fatalf("flagged = %d, want 1", flagged)
	}

	got, err := proj.Get(ctx, projRes.Memory.ID)
	if err != nil {
		t.Fatalf("Get proj: %v", err)
	}
	wantNote := fmt.Sprintf("review: session recalled retracted %s", sysRes.Memory.ID)
	if !strings.Contains(got.StaleReason, wantNote) {
		t.Fatalf("project memory stale_reason = %q, want %q", got.StaleReason, wantNote)
	}
}

func TestCandidateTaints(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "cand-taint.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	proj, err := s.Scope("project:cand")
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	sys := s.System()

	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return t0 }

	sysRet, err := sys.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "auth-token",
		Predicate:    "ttl",
		Value:        "Auth token lifetime is 24 hours",
		SourceKind:   SourceManual,
		SessionID:    "sess-sys",
		EvidenceBody: "Policy",
	})
	if err != nil {
		t.Fatalf("AddHuman sysRet: %v", err)
	}
	insertRetrievalEventForTest(t, s, "ret_cand_1", proj.ScopeKey(), "sess-review", t0.Add(2*time.Minute), []string{sysRet.Memory.ID})

	// Candidate created after recall with overlapping topic.
	s.now = func() time.Time { return t0.Add(5 * time.Minute) }
	cand, err := proj.Propose(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "auth-token",
		Predicate:    "refresh_window",
		Value:        "Refresh auth token after 20 hours",
		SourceKind:   SourceManual,
		SessionID:    "sess-review",
		EvidenceBody: "Candidate derived in tainted session",
	})
	if err != nil {
		t.Fatalf("Propose cand: %v", err)
	}

	// Unrelated candidate in same session.
	unrelatedCand, err := proj.Propose(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "formatter",
		Predicate:    "tool",
		Value:        "Use gofmt for Go code",
		SourceKind:   SourceManual,
		SessionID:    "sess-review",
		EvidenceBody: "Unrelated",
	})
	if err != nil {
		t.Fatalf("Propose unrelatedCand: %v", err)
	}

	// Before retraction: no taint badges.
	taints, err := proj.CandidateTaints(ctx, cand.Memory.ID)
	if err != nil {
		t.Fatalf("CandidateTaints before retract: %v", err)
	}
	if len(taints) != 0 {
		t.Fatalf("expected no taints before retraction, got %+v", taints)
	}

	markMemoryRetractedForTest(t, s, sysRet.Memory.ID)

	taints, err = proj.CandidateTaints(ctx, cand.Memory.ID)
	if err != nil {
		t.Fatalf("CandidateTaints after retract: %v", err)
	}
	if len(taints) != 1 {
		t.Fatalf("expected 1 taint, got %+v", taints)
	}
	if taints[0].MemoryID != cand.Memory.ID || taints[0].SourceID != sysRet.Memory.ID || taints[0].SessionID != "sess-review" {
		t.Fatalf("unexpected taint record: %+v", taints[0])
	}
	wantReason := fmt.Sprintf("session recalled retracted %s", sysRet.Memory.ID)
	if taints[0].Reason != wantReason {
		t.Fatalf("reason = %q, want %q", taints[0].Reason, wantReason)
	}

	// Unrelated candidate should have no taint badge.
	taints, err = proj.CandidateTaints(ctx, unrelatedCand.Memory.ID)
	if err != nil {
		t.Fatalf("CandidateTaints unrelated: %v", err)
	}
	if len(taints) != 0 {
		t.Fatalf("expected 0 taints for unrelated candidate, got %+v", taints)
	}
}

func TestCandidateTaintsSystemFromProjectSession(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "cand-taint-sys.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	sys := s.System()
	proj, err := s.Scope("project:leak-check")
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}

	t0 := time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)
	s.now = func() time.Time { return t0 }

	sysRet, err := sys.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "tls-config",
		Predicate:    "min_version",
		Value:        "Enforce TLS 1.3 minimum version",
		SourceKind:   SourceManual,
		SessionID:    "sess-sys-origin",
		EvidenceBody: "System policy",
	})
	if err != nil {
		t.Fatalf("AddHuman sysRet: %v", err)
	}
	projRet, err := proj.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "tls-config",
		Predicate:    "cert_path",
		Value:        "Project TLS certificate stored in /etc/tls/proj.pem",
		SourceKind:   SourceManual,
		SessionID:    "sess-proj-origin",
		EvidenceBody: "Project detail",
	})
	if err != nil {
		t.Fatalf("AddHuman projRet: %v", err)
	}

	// Project session recalls both the system memory and the project memory.
	insertRetrievalEventForTest(t, s, "ret_cross_1", proj.ScopeKey(), "sess-cross", t0.Add(2*time.Minute), []string{sysRet.Memory.ID, projRet.Memory.ID})

	// System candidate proposed later in that same project session, overlapping on tls-config.
	s.now = func() time.Time { return t0.Add(5 * time.Minute) }
	sysCand, err := sys.Propose(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "tls-config",
		Predicate:    "cipher_policy",
		Value:        "Restrict TLS 1.3 cipher suites globally",
		SourceKind:   SourceManual,
		SessionID:    "sess-cross",
		EvidenceBody: "Proposed from project session",
	})
	if err != nil {
		t.Fatalf("Propose sysCand: %v", err)
	}

	markMemoryRetractedForTest(t, s, sysRet.Memory.ID)
	markMemoryRetractedForTest(t, s, projRet.Memory.ID)

	taints, err := sys.CandidateTaints(ctx, sysCand.Memory.ID)
	if err != nil {
		t.Fatalf("sys.CandidateTaints: %v", err)
	}
	if len(taints) != 1 {
		t.Fatalf("expected 1 taint (system source only), got %+v", taints)
	}
	if taints[0].MemoryID != sysCand.Memory.ID || taints[0].SourceID != sysRet.Memory.ID || taints[0].SessionID != "sess-cross" {
		t.Fatalf("unexpected taint record: %+v", taints[0])
	}
	if taints[0].SourceID == projRet.Memory.ID {
		t.Fatalf("retracted project memory ID %s leaked into system CandidateTaints", projRet.Memory.ID)
	}
}
