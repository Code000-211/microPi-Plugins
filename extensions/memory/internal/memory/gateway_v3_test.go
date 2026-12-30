package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setTempAgentDirForTest(t *testing.T, s Settings) {
	t.Helper()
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
	if err := SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
}

func TestGatewaySecretGuardBlockAndRedact(t *testing.T) {
	ctx := context.Background()
	fakeKey := "sk-proj-1234567890abcdefghijklmnop"

	t.Run("block leaves zero rows in db and never leaks secret", func(t *testing.T) {
		s := DefaultSettings()
		s.SecretGuard = SecretGuardBlock
		setTempAgentDirForTest(t, s)

		st, _ := openTestStore(t)
		h, _ := st.Scope("project:sec")

		// Seed one clean verified memory for Edit and FlagStale tests.
		clean, err := h.AddHuman(ctx, ProposalInput{
			Kind:         KindFact,
			Subject:      "build",
			Predicate:    "tool",
			Value:        "go build",
			SourceKind:   SourceManual,
			EvidenceBody: "clean evidence",
		})
		if err != nil {
			t.Fatalf("AddHuman clean: %v", err)
		}

		// Capture baseline row counts after the single clean memory.
		countRows := func(table string) int {
			t.Helper()
			var n int
			if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			return n
		}
		baseEv := countRows("evidence")
		baseMem := countRows("memories")
		baseAudit := countRows("mutation_audit")

		assertBlocked := func(name string, err error) {
			t.Helper()
			var secErr *SecretDetectedError
			if !errors.As(err, &secErr) || !errors.Is(err, ErrSecretDetected) {
				t.Fatalf("%s: expected *SecretDetectedError, got %v", name, err)
			}
			if len(secErr.RuleIDs) == 0 {
				t.Errorf("%s: expected non-empty RuleIDs", name)
			}
			if strings.Contains(err.Error(), fakeKey) {
				t.Errorf("%s: error leaked secret text: %s", name, err.Error())
			}
		}

		_, err = h.Propose(ctx, ProposalInput{
			Kind:         KindFact,
			Subject:      "openai",
			Predicate:    "key",
			Value:        fakeKey,
			SourceKind:   SourceManual,
			EvidenceBody: "found key",
		})
		assertBlocked("Propose", err)

		_, err = h.AddHuman(ctx, ProposalInput{
			Kind:         KindFact,
			Subject:      "openai",
			Predicate:    "key",
			Value:        "configured",
			SourceKind:   SourceManual,
			EvidenceBody: "token is " + fakeKey,
		})
		assertBlocked("AddHuman", err)

		_, err = h.Edit(ctx, ActorHuman, clean.Memory.ID, "use "+fakeKey, "update")
		assertBlocked("Edit", err)

		err = h.FlagStale(ctx, ActorAgent, clean.Memory.ID, "rotated "+fakeKey)
		assertBlocked("FlagStale", err)

		_, err = h.Propose(ctx, ProposalInput{
			Kind:         KindFact,
			Subject:      "config",
			Predicate:    "path",
			Value:        "tracked env file",
			SourceKind:   SourceFileQuote,
			EvidenceBody: "referenced file hash",
			FileHashes:   map[string]string{"config/" + fakeKey + ".env": "deadbeef"},
		})
		assertBlocked("FileHashes key", err)

		if countRows("evidence") != baseEv || countRows("memories") != baseMem || countRows("mutation_audit") != baseAudit {
			t.Errorf("blocked secret writes mutated DB: ev %d->%d mem %d->%d audit %d->%d",
				baseEv, countRows("evidence"), baseMem, countRows("memories"), baseAudit, countRows("mutation_audit"))
		}
	})

	t.Run("redact rewrites secret before persisting", func(t *testing.T) {
		s := DefaultSettings()
		s.SecretGuard = SecretGuardRedact
		setTempAgentDirForTest(t, s)

		st, _ := openTestStore(t)
		h, _ := st.Scope("project:sec")

		taintedKey := "keys/" + fakeKey + ".txt"
		origHashes := map[string]string{
			"clean.go": "hash-clean",
			taintedKey: "hash-secret",
		}
		res, err := h.AddHuman(ctx, ProposalInput{
			Kind:         KindFact,
			Subject:      "api",
			Predicate:    "auth",
			Value:        "key=" + fakeKey,
			SourceKind:   SourceManual,
			EvidenceBody: "saw " + fakeKey,
			FileHashes:   origHashes,
		})
		if err != nil {
			t.Fatalf("AddHuman redact: %v", err)
		}
		if strings.Contains(res.Memory.Value, fakeKey) || !strings.Contains(res.Memory.Value, "[REDACTED:") {
			t.Errorf("memory value not redacted: %q", res.Memory.Value)
		}
		if strings.Contains(res.Evidence.Body, fakeKey) || !strings.Contains(res.Evidence.Body, "[REDACTED:") {
			t.Errorf("evidence body not redacted: %q", res.Evidence.Body)
		}
		if len(origHashes) != 2 || origHashes[taintedKey] != "hash-secret" {
			t.Errorf("caller FileHashes map was mutated: %v", origHashes)
		}
		if len(res.Evidence.FileHashes) != 1 || res.Evidence.FileHashes["clean.go"] != "hash-clean" {
			t.Errorf("result FileHashes = %v, want only clean.go", res.Evidence.FileHashes)
		}
		ev, err := h.GetEvidence(ctx, res.Evidence.ID)
		if err != nil {
			t.Fatalf("GetEvidence: %v", err)
		}
		if strings.Contains(ev.Body, fakeKey) {
			t.Errorf("stored evidence leaked secret: %q", ev.Body)
		}
		if len(ev.FileHashes) != 1 || ev.FileHashes["clean.go"] != "hash-clean" {
			t.Errorf("stored evidence FileHashes = %v, want only clean.go", ev.FileHashes)
		}
		for k := range ev.FileHashes {
			if strings.Contains(k, fakeKey) || strings.Contains(k, "[REDACTED:") {
				t.Errorf("stored evidence FileHashes contains bogus/secret key: %q", k)
			}
		}
		logs, err := h.AuditLog(ctx, 10)
		if err != nil {
			t.Fatalf("AuditLog: %v", err)
		}
		for _, entry := range logs {
			if strings.Contains(entry.AfterJSON, fakeKey) || strings.Contains(entry.Reason, fakeKey) {
				t.Errorf("audit log leaked secret: %+v", entry)
			}
		}
	})
}

func TestGatewayConfirmReviewedAndDiffMemory(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	h, _ := st.Scope("project:git")

	repo := t.TempDir()
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")

	fileA := filepath.Join(repo, "a.go")
	fileB := filepath.Join(repo, "b.go")
	if err := os.WriteFile(fileA, []byte("package p\nvar A = 1\n"), 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}
	if err := os.WriteFile(fileB, []byte("package p\nvar B = 1\n"), 0o600); err != nil {
		t.Fatalf("write b.go: %v", err)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial")
	head1 := GitHeadCommit(ctx, repo)
	if head1 == "" {
		t.Fatalf("expected non-empty head1")
	}

	hashA1, _ := HashFile(fileA)
	hashB1, _ := HashFile(fileB)
	added, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "vars",
		Predicate:    "values",
		Value:        "A and B tracked",
		SourceKind:   SourceFileQuote,
		EvidenceBody: "cited a.go and b.go",
		FilePaths:    []string{"a.go", "b.go"},
		FileHashes:   map[string]string{"a.go": hashA1, "b.go": hashB1},
		GitCommit:    head1,
	})
	if err != nil {
		t.Fatalf("AddHuman: %v", err)
	}
	if ev, err := h.GetEvidence(ctx, added.Evidence.ID); err != nil || ev.GitCommit != head1 {
		t.Fatalf("GetEvidence git_commit = %q (err=%v), want %q", ev.GitCommit, err, head1)
	}

	// Modify a.go in working tree -> recall flags stale, DiffMemory shows change against head1.
	if err := os.WriteFile(fileA, []byte("package p\nvar A = 2\n"), 0o600); err != nil {
		t.Fatalf("update a.go: %v", err)
	}
	rec1, err := h.Recall(ctx, RecallQuery{Query: "vars", RepoRoot: repo})
	if err != nil {
		t.Fatalf("Recall before confirm: %v", err)
	}
	if len(rec1.Hits) != 1 || len(rec1.Hits[0].ChangedFiles) != 1 || rec1.Hits[0].ChangedFiles[0] != "a.go" {
		t.Fatalf("expected a.go stale before confirm, got %+v", rec1.Hits)
	}
	diff1, err := h.DiffMemory(ctx, added.Memory.ID, repo)
	if err != nil {
		t.Fatalf("DiffMemory head1: %v", err)
	}
	if !strings.Contains(diff1, "var A = 2") {
		t.Errorf("expected diff against head1 to include var A = 2, got:\n%s", diff1)
	}

	// Commit v2 and confirm -> verified_file_hashes_json and verified_git_commit refresh, silencing stale.
	runGit(t, repo, "add", "a.go")
	runGit(t, repo, "commit", "-m", "update A")
	head2 := GitHeadCommit(ctx, repo)
	confirmed, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo})
	if err != nil {
		t.Fatalf("ConfirmReviewedWithOptions: %v", err)
	}
	hashA2, _ := HashFile(fileA)
	if confirmed.VerifiedFileHashes["a.go"] != hashA2 || confirmed.VerifiedGitCommit != head2 {
		t.Fatalf("confirmed baseline mismatch: hashes=%v commit=%q (want %q)", confirmed.VerifiedFileHashes, confirmed.VerifiedGitCommit, head2)
	}
	rec2, err := h.Recall(ctx, RecallQuery{Query: "vars", RepoRoot: repo})
	if err != nil || len(rec2.Hits) != 1 || len(rec2.Hits[0].ChangedFiles) != 0 {
		t.Fatalf("expected stale warning silenced after confirm, err=%v hits=%+v", err, rec2.Hits)
	}

	// Working-tree change after head2 diffs against verified_git_commit (head2), not head1.
	if err := os.WriteFile(fileA, []byte("package p\nvar A = 3\n"), 0o600); err != nil {
		t.Fatalf("update a.go v3: %v", err)
	}
	diff2, err := h.DiffMemory(ctx, added.Memory.ID, repo)
	if err != nil {
		t.Fatalf("DiffMemory head2: %v", err)
	}
	if !strings.Contains(diff2, "-var A = 2") || !strings.Contains(diff2, "+var A = 3") {
		t.Errorf("expected diff against head2 (-A=2/+A=3), got:\n%s", diff2)
	}

	// Delete b.go -> confirm blocks with MissingCitedFilesError; DropMissing drops b.go and succeeds.
	if err := os.Remove(fileB); err != nil {
		t.Fatalf("remove b.go: %v", err)
	}
	_, err = h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo})
	var missErr *MissingCitedFilesError
	if !errors.As(err, &missErr) || !errors.Is(err, ErrMissingCitedFiles) {
		t.Fatalf("expected *MissingCitedFilesError, got %v", err)
	}
	if len(missErr.Paths) != 1 || missErr.Paths[0] != "b.go" {
		t.Errorf("MissingCitedFilesError.Paths = %v, want [b.go]", missErr.Paths)
	}
	dropped, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo, DropMissing: true})
	if err != nil {
		t.Fatalf("ConfirmReviewedWithOptions DropMissing: %v", err)
	}
	if _, stillHasB := dropped.VerifiedFileHashes["b.go"]; stillHasB {
		t.Errorf("expected b.go dropped from VerifiedFileHashes: %v", dropped.VerifiedFileHashes)
	}

	// Confirm audit should contain before/after verified_file_hashes.
	logs, err := h.AuditLog(ctx, 20)
	if err != nil {
		t.Fatalf("AuditLog: %v", err)
	}
	foundConfirmAudit := false
	for _, entry := range logs {
		if entry.Action == "confirm_reviewed" && strings.Contains(entry.AfterJSON, "verified_file_hashes") && strings.Contains(entry.BeforeJSON, "b.go") {
			foundConfirmAudit = true
		}
	}
	if !foundConfirmAudit {
		t.Errorf("expected confirm_reviewed audit entry with before/after verified_file_hashes")
	}
}

func TestGatewayConfirmDropMissingAllFiles(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	h, _ := st.Scope("project:dropall")

	repo := t.TempDir()
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")

	onlyFile := filepath.Join(repo, "gone.go")
	if err := os.WriteFile(onlyFile, []byte("package gone\n"), 0o600); err != nil {
		t.Fatalf("write gone.go: %v", err)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add gone.go")
	head := GitHeadCommit(ctx, repo)
	hash, _ := HashFile(onlyFile)

	added, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "ephemeral",
		Predicate:    "file",
		Value:        "originally tracked gone.go",
		SourceKind:   SourceFileQuote,
		EvidenceBody: "only cites gone.go",
		FilePaths:    []string{"gone.go"},
		FileHashes:   map[string]string{"gone.go": hash},
		GitCommit:    head,
	})
	if err != nil {
		t.Fatalf("AddHuman: %v", err)
	}

	// Delete the sole cited file.
	if err := os.Remove(onlyFile); err != nil {
		t.Fatalf("remove gone.go: %v", err)
	}

	// Confirm without DropMissing must fail with MissingCitedFilesError.
	_, err = h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo})
	var missErr *MissingCitedFilesError
	if !errors.As(err, &missErr) || !errors.Is(err, ErrMissingCitedFiles) {
		t.Fatalf("expected *MissingCitedFilesError, got %v", err)
	}
	if len(missErr.Paths) != 1 || missErr.Paths[0] != "gone.go" {
		t.Fatalf("MissingCitedFilesError.Paths = %v, want [gone.go]", missErr.Paths)
	}

	// Confirm with DropMissing succeeds and stores an explicit empty map ("{}").
	confirmed, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo, DropMissing: true})
	if err != nil {
		t.Fatalf("ConfirmReviewedWithOptions DropMissing: %v", err)
	}
	if confirmed.VerifiedFileHashes == nil || len(confirmed.VerifiedFileHashes) != 0 {
		t.Fatalf("expected non-nil empty VerifiedFileHashes after dropping all files, got %#v", confirmed.VerifiedFileHashes)
	}

	// Next Recall must NOT fall back to immutable evidence.file_hashes_json or report stale.
	rec, err := h.Recall(ctx, RecallQuery{Query: "ephemeral", RepoRoot: repo})
	if err != nil {
		t.Fatalf("Recall after DropMissing: %v", err)
	}
	if len(rec.Hits) != 1 || len(rec.Hits[0].ChangedFiles) != 0 {
		t.Fatalf("expected zero ChangedFiles after dropping all cited files, got %+v", rec.Hits)
	}
	if strings.Contains(rec.FencedBlock, "stale: file changed") {
		t.Errorf("unexpected stale warning in fenced block:\n%s", rec.FencedBlock)
	}

	// Subsequent confirm without DropMissing must succeed cleanly.
	if _, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{RepoRoot: repo}); err != nil {
		t.Fatalf("subsequent ConfirmReviewedWithOptions without DropMissing failed: %v", err)
	}

	// DiffMemory must report no cited files instead of falling back to dropped evidence file.
	if _, err := h.DiffMemory(ctx, added.Memory.ID, repo); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput from DiffMemory after dropping all files, got %v", err)
	}
}

func TestGatewayProposeLinksAndSimilarityHints(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	h, _ := st.Scope("project:links")

	dec, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "sqlite-build",
		Predicate:    "cgo",
		Value:        "Use CGO_ENABLED=1 for sqlite builds",
		SourceKind:   SourceManual,
		EvidenceBody: "cgo decision",
	})
	if err != nil {
		t.Fatalf("AddHuman dec: %v", err)
	}
	retracted, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "orm-cache",
		Predicate:    "strategy",
		Value:        "Enable global redis cache for orm queries",
		SourceKind:   SourceManual,
		EvidenceBody: "bad idea",
	})
	if err != nil {
		t.Fatalf("AddHuman retracted: %v", err)
	}
	if err := h.Retract(ctx, ActorHuman, retracted.Memory.ID, "stale invalidations"); err != nil {
		t.Fatalf("Retract: %v", err)
	}

	// Propose a candidate dead_end linked to dec, paraphrasing dec and near-matching tombstone.
	prop, err := h.Propose(ctx, ProposalInput{
		Kind:         KindDeadEnd,
		Subject:      "build",
		Predicate:    "sqlite_cgo",
		Value:        "Enable CGO_ENABLED=1 when building sqlite",
		SourceKind:   SourceManual,
		EvidenceBody: "tried pure go driver",
		Links:        []LinkInput{{TargetID: dec.Memory.ID, RelType: LinkRuledOutBy}},
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if len(prop.SimilarVerified) == 0 || prop.SimilarVerified[0].ID != dec.Memory.ID {
		t.Errorf("expected SimilarVerified to include %s, got %+v", dec.Memory.ID, prop.SimilarVerified)
	}

	propTomb, err := h.Propose(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "cache",
		Predicate:    "orm_strategy",
		Value:        "Turn on global redis cache for orm queries",
		SourceKind:   SourceManual,
		EvidenceBody: "paraphrased tombstone",
	})
	if err != nil {
		t.Fatalf("Propose tombstone paraphrase: %v", err)
	}
	if len(propTomb.SimilarTombstones) == 0 {
		t.Errorf("expected SimilarTombstones warning for paraphrased retracted claim, got empty")
	}

	// While candidate, the ruled_out_by link is inert in Recall.
	beforeApprove, err := h.Recall(ctx, RecallQuery{Query: "sqlite-build", Limit: 5})
	if err != nil {
		t.Fatalf("Recall before approve: %v", err)
	}
	if len(beforeApprove.Hits) != 1 || len(beforeApprove.Hits[0].LinkedDeadEnds) != 0 {
		t.Fatalf("candidate link must be inert before approval, got %+v", beforeApprove.Hits)
	}

	// After Approve, the ruled_out_by link becomes active in Recall.
	if _, err := h.Approve(ctx, ActorHuman, prop.Memory.ID, ""); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	afterApprove, err := h.Recall(ctx, RecallQuery{Query: "sqlite-build", Limit: 5})
	if err != nil {
		t.Fatalf("Recall after approve: %v", err)
	}
	if len(afterApprove.Hits) != 1 || len(afterApprove.Hits[0].LinkedDeadEnds) != 1 || afterApprove.Hits[0].LinkedDeadEnds[0].ID != prop.Memory.ID {
		t.Fatalf("expected linked dead_end %s active after approval, got %+v", prop.Memory.ID, afterApprove.Hits)
	}
}

func TestGatewayRetractCascadesAndTaintsButSupersedeOnlyCascades(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return base }

	sysH := st.System()
	projH, _ := st.Scope("project:app")

	// System dependency that a project memory depends on AND a session recalls before deriving a memory.
	sysDep, err := sysH.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "postgres",
		Predicate:    "port",
		Value:        "5432 default",
		SourceKind:   SourceManual,
		EvidenceBody: "postgres runs on 5432",
	})
	if err != nil {
		t.Fatalf("AddHuman sysDep: %v", err)
	}

	// Project session recalls sysDep at base+1m.
	base = base.Add(time.Minute)
	if _, err := projH.Recall(ctx, RecallQuery{Query: "postgres", IncludeSystem: true, SessionID: "sess-taint"}); err != nil {
		t.Fatalf("Recall sysDep: %v", err)
	}

	// At base+2m, dependent memory created in same session with overlapping token ("postgres").
	base = base.Add(time.Minute)
	projDep, err := projH.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "postgres",
		Predicate:    "pool",
		Value:        "connect using port 5432 pool",
		SourceKind:   SourceManual,
		EvidenceBody: "derived after recall",
		SessionID:    "sess-taint",
		Links:        []LinkInput{{TargetID: sysDep.Memory.ID, RelType: LinkDependsOn}},
	})
	if err != nil {
		t.Fatalf("AddHuman projDep: %v", err)
	}

	// Retract sysDep -> triggers BOTH depends_on cascade AND session-linked taint flagging.
	base = base.Add(time.Minute)
	if err := sysH.Retract(ctx, ActorHuman, sysDep.Memory.ID, "migrated port"); err != nil {
		t.Fatalf("Retract sysDep: %v", err)
	}
	gotDep, err := projH.Get(ctx, projDep.Memory.ID)
	if err != nil {
		t.Fatalf("Get projDep: %v", err)
	}
	if gotDep.Status != StatusVerified {
		t.Errorf("dependent status = %s, want verified (advisory only)", gotDep.Status)
	}
	if !strings.Contains(gotDep.StaleReason, "dependency "+sysDep.Memory.ID+" retracted") {
		t.Errorf("expected depends_on stale reason, got %q", gotDep.StaleReason)
	}
	if !strings.Contains(gotDep.StaleReason, "session recalled retracted "+sysDep.Memory.ID) {
		t.Errorf("expected taint stale reason, got %q", gotDep.StaleReason)
	}

	// Supersede test: should trigger depends_on cascade ONLY, not retraction tainting.
	oldM, err := projH.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "redis",
		Predicate:    "endpoint",
		Value:        "localhost:6379",
		SourceKind:   SourceManual,
		EvidenceBody: "old redis",
	})
	if err != nil {
		t.Fatalf("AddHuman oldM: %v", err)
	}
	base = base.Add(time.Minute)
	if _, err := projH.Recall(ctx, RecallQuery{Query: "redis", SessionID: "sess-sup"}); err != nil {
		t.Fatalf("Recall oldM: %v", err)
	}
	base = base.Add(time.Minute)
	depM, err := projH.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "redis",
		Predicate:    "client",
		Value:        "uses redis endpoint config",
		SourceKind:   SourceManual,
		EvidenceBody: "redis client",
		SessionID:    "sess-sup",
		Links:        []LinkInput{{TargetID: oldM.Memory.ID, RelType: LinkDependsOn}},
	})
	if err != nil {
		t.Fatalf("AddHuman depM: %v", err)
	}
	base = base.Add(time.Minute)
	newM, err := projH.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "redis",
		Predicate:    "endpoint",
		Value:        "redis.internal:6379",
		SourceKind:   SourceManual,
		EvidenceBody: "new redis",
		SupersedesID: oldM.Memory.ID,
	})
	if err != nil {
		t.Fatalf("AddHuman newM: %v", err)
	}
	gotDepM, err := projH.Get(ctx, depM.Memory.ID)
	if err != nil {
		t.Fatalf("Get depM: %v", err)
	}
	if !strings.Contains(gotDepM.StaleReason, "superseded by "+newM.Memory.ID) {
		t.Errorf("expected supersede cascade stale reason, got %q", gotDepM.StaleReason)
	}
	if strings.Contains(gotDepM.StaleReason, "recalled retracted") {
		t.Errorf("supersede must not trigger retraction tainting, got %q", gotDepM.StaleReason)
	}
}

func TestGatewayApproveAndAddHumanSyncExports(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	h, _ := st.Scope("project:exp")

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "mem.json")
	mdPath := filepath.Join(dir, "mem.md")

	if err := h.ExportScope(ctx, jsonPath); err != nil {
		t.Fatalf("ExportScope json: %v", err)
	}
	if err := h.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, false); err != nil {
		t.Fatalf("ExportScopeWithFormat md: %v", err)
	}

	// AddHuman immediately syncs both persistent JSON and Markdown exports.
	added, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "compiler",
		Predicate:    "version",
		Value:        "go 1.26",
		SourceKind:   SourceManual,
		EvidenceBody: "toolchain pin",
	})
	if err != nil {
		t.Fatalf("AddHuman: %v", err)
	}
	checkContains := func(label, path, needle string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s (%s): %v", path, label, err)
		}
		if !strings.Contains(string(raw), needle) {
			t.Errorf("%s export missing %q:\n%s", label, needle, string(raw))
		}
	}
	checkContains("AddHuman json", jsonPath, added.Memory.ID)
	checkContains("AddHuman md", mdPath, added.Memory.ID)
	checkContains("AddHuman md frontmatter", mdPath, "source: micropi-memory")

	// Approve immediately syncs both persistent JSON and Markdown exports.
	cand, err := h.Propose(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "router",
		Predicate:    "lib",
		Value:        "stdlib net/http",
		SourceKind:   SourceManual,
		EvidenceBody: "no extra deps",
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if _, err := h.Approve(ctx, ActorHuman, cand.Memory.ID, ""); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	checkContains("Approve json", jsonPath, cand.Memory.ID)
	checkContains("Approve md", mdPath, cand.Memory.ID)

	// Confirm JSON parses cleanly as []Memory with both entries.
	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read json: %v", err)
	}
	var exported []Memory
	if err := json.Unmarshal(rawJSON, &exported); err != nil {
		t.Fatalf("unmarshal json export: %v", err)
	}
	if len(exported) != 2 {
		t.Errorf("expected 2 exported JSON memories, got %d", len(exported))
	}
}

func TestGatewayConfirmReviewedSyncsExports(t *testing.T) {
	s := DefaultSettings()
	s.SecretGuard = SecretGuardBlock
	setTempAgentDirForTest(t, s)

	ctx := context.Background()
	st, _ := openTestStore(t)
	h, _ := st.Scope("project:confirm-exp")

	added, err := h.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "cache",
		Predicate:    "ttl",
		Value:        "5m default",
		SourceKind:   SourceManual,
		EvidenceBody: "cache ttl note",
	})
	if err != nil {
		t.Fatalf("AddHuman: %v", err)
	}

	// Succeeds cleanly when no exports are registered.
	if _, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{}); err != nil {
		t.Fatalf("ConfirmReviewedWithOptions without exports: %v", err)
	}

	// Flag stale (agent flag keeps StatusVerified with non-empty StaleReason).
	const staleNote = "review: upstream ttl changed"
	if err := h.FlagStale(ctx, ActorAgent, added.Memory.ID, staleNote); err != nil {
		t.Fatalf("FlagStale: %v", err)
	}

	mdPath := filepath.Join(t.TempDir(), "mem.md")
	if err := h.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, false); err != nil {
		t.Fatalf("ExportScopeWithFormat md: %v", err)
	}
	beforeRaw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read md before confirm: %v", err)
	}
	if !strings.Contains(string(beforeRaw), staleNote) {
		t.Fatalf("expected stale note %q in md export before confirm:\n%s", staleNote, string(beforeRaw))
	}

	// Confirm clears stale_reason and refreshes the registered markdown export immediately.
	confirmed, err := h.ConfirmReviewedWithOptions(ctx, ActorHuman, added.Memory.ID, ConfirmOptions{})
	if err != nil {
		t.Fatalf("ConfirmReviewedWithOptions with export: %v", err)
	}
	if confirmed.StaleReason != "" {
		t.Fatalf("expected empty StaleReason after confirm, got %q", confirmed.StaleReason)
	}
	afterRaw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read md after confirm: %v", err)
	}
	if !strings.Contains(string(afterRaw), added.Memory.ID) {
		t.Errorf("md export missing memory ID %s after confirm:\n%s", added.Memory.ID, string(afterRaw))
	}
	if strings.Contains(string(afterRaw), staleNote) || strings.Contains(string(afterRaw), "**Stale:**") {
		t.Errorf("md export still contains stale_reason after confirm:\n%s", string(afterRaw))
	}
}
