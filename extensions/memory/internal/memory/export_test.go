package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenderMarkdownExport(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mems := []Memory{
		{ID: "mem_fact", Kind: KindFact, Subject: "db", Predicate: "engine", Value: "sqlite3", Status: StatusVerified, ValidFrom: ts},
		{ID: "mem_dec", Kind: KindDecision, Subject: "build", Predicate: "cgo", Value: "line one\nline two", Status: StatusVerified, ValidFrom: ts, StaleReason: "needs check"},
		{ID: "mem_dead", Kind: KindDeadEnd, Subject: "build", Predicate: "flags", Value: "avoid -static", Status: StatusVerified, ValidFrom: ts},
		{ID: "mem_les", Kind: KindLesson, Subject: "tests", Predicate: "race", Value: "use -count=1", Status: StatusVerified, ValidFrom: ts},
		{ID: "mem_cand", Kind: KindFact, Subject: "skip", Predicate: "me", Value: "should not render", Status: StatusCandidate, ValidFrom: ts},
	}
	links := []MemoryLink{
		{FromID: "mem_dead", ToID: "mem_dec", ScopeKey: "proj", RelType: LinkRuledOutBy},
		{FromID: "mem_les", ToID: "mem_fact", ScopeKey: "proj", RelType: LinkDependsOn},
	}

	md := RenderMarkdownExport("proj", mems, links, ts)
	for _, want := range []string{
		"---\ntype: Project Guardrails\ngenerated: 2026-12-30T12:00:00Z\nscope: proj\nsource: micropi-memory\n---",
		"# Project Guardrails",
		"## Decisions",
		"## Dead Ends",
		"## Lessons",
		"## Facts",
		"### build — cgo",
		"- **ID:** `mem_dec`",
		"- **Kind:** `decision`",
		"- **Valid from:** `2026-12-30`",
		"- **Value:**\n  line one\n  line two",
		"- **Stale:** needs check",
		"- **Links:** `ruled_out_by` `mem_dec`",
		"- **Links:** `depends_on` `mem_fact`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "should not render") {
		t.Fatalf("candidate memory leaked into markdown export:\n%s", md)
	}
	// Verify section order: Decisions < Dead Ends < Lessons < Facts.
	idxDec := strings.Index(md, "## Decisions")
	idxDead := strings.Index(md, "## Dead Ends")
	idxLes := strings.Index(md, "## Lessons")
	idxFact := strings.Index(md, "## Facts")
	if !(idxDec < idxDead && idxDead < idxLes && idxLes < idxFact) {
		t.Fatalf("wrong section order: dec=%d dead=%d les=%d fact=%d", idxDec, idxDead, idxLes, idxFact)
	}

	sysMD := RenderMarkdownExport(ScopeSystem, nil, nil, ts)
	if !strings.Contains(sysMD, "type: System Guardrails\n") {
		t.Fatalf("system markdown missing System Guardrails frontmatter:\n%s", sysMD)
	}
	if strings.Contains(sysMD, "type: Project Guardrails") {
		t.Fatalf("system markdown unexpectedly contains Project Guardrails frontmatter:\n%s", sysMD)
	}
	if !strings.Contains(sysMD, "# System Guardrails") || !strings.Contains(sysMD, "_No verified memories._") {
		t.Fatalf("unexpected empty system markdown:\n%s", sysMD)
	}
}

func TestExportScopeWithFormatAndRegistry(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	h := mustScope(t, s, "proj-exp")
	dec := addVerified(t, ctx, h, KindDecision, "sqlite", "mode", "WAL")
	dead := addVerified(t, ctx, h, KindDeadEnd, "sqlite", "mode", "rollback journal")
	if _, err := h.AddLink(ctx, ActorHuman, dead.ID, LinkRuledOutBy, dec.ID); err != nil {
		t.Fatalf("AddLink: %v", err)
	}

	dir := t.TempDir()
	mdPath := filepath.Join(dir, "guardrails.md")
	jsonOncePath := filepath.Join(dir, "once.json")

	// Invalid format rejected.
	if err := h.ExportScopeWithFormat(ctx, mdPath, ExportFormat("yaml"), false); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid format: got %v, want ErrInvalidInput", err)
	}

	// Persistent markdown export is registered.
	if err := h.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, false); err != nil {
		t.Fatalf("ExportScopeWithFormat(md): %v", err)
	}
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read mdPath: %v", err)
	}
	if !strings.Contains(string(mdBytes), "`ruled_out_by` `"+dec.ID+"`") {
		t.Fatalf("md export missing link:\n%s", string(mdBytes))
	}

	// One-shot JSON export writes file but does NOT register copy.
	if err := h.ExportScopeWithFormat(ctx, jsonOncePath, ExportFormatJSON, true); err != nil {
		t.Fatalf("ExportScopeWithFormat(once json): %v", err)
	}
	if _, err := os.Stat(jsonOncePath); err != nil {
		t.Fatalf("once json not written: %v", err)
	}

	copies, err := h.ListExportCopies(ctx)
	if err != nil {
		t.Fatalf("ListExportCopies: %v", err)
	}
	if len(copies) != 1 || copies[0].Format != ExportFormatMD || copies[0].TargetPath != mdPath {
		t.Fatalf("unexpected export copies: %+v", copies)
	}

	// Remove by path works; removing again returns ErrNotFound.
	if err := h.RemoveExportCopy(ctx, mdPath); err != nil {
		t.Fatalf("RemoveExportCopy(path): %v", err)
	}
	if err := h.RemoveExportCopy(ctx, copies[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveExportCopy(missing): got %v, want ErrNotFound", err)
	}

	// Re-register and remove by ID.
	if err := h.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, false); err != nil {
		t.Fatalf("re-export md: %v", err)
	}
	copies, err = h.ListExportCopies(ctx)
	if err != nil || len(copies) != 1 {
		t.Fatalf("expected 1 copy, got %+v err=%v", copies, err)
	}
	if err := h.RemoveExportCopy(ctx, copies[0].ID); err != nil {
		t.Fatalf("RemoveExportCopy(id): %v", err)
	}
}

func TestImportFileJSONAndMarkdownAsCandidates(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	src := mustScope(t, s, "proj-src")
	dst := mustScope(t, s, "proj-dst")

	dec := addVerified(t, ctx, src, KindDecision, "build", "cgo", "line1\nline2")
	addVerified(t, ctx, src, KindFact, "repo", "layout", "extensions/memory")
	tomb := addVerified(t, ctx, src, KindDeadEnd, "old", "approach", "do not retry")
	if _, err := src.AddLink(ctx, ActorHuman, tomb.ID, LinkRuledOutBy, dec.ID); err != nil {
		t.Fatalf("AddLink: %v", err)
	}

	// Pre-populate dst with one duplicate and one tombstone.
	addVerified(t, ctx, dst, KindFact, "repo", "layout", "extensions/memory")
	rej, err := dst.Propose(ctx, ProposalInput{
		Kind:         KindDeadEnd,
		Subject:      "old",
		Predicate:    "approach",
		Value:        "do not retry",
		SourceKind:   SourceManual,
		EvidenceBody: "seed tombstone",
	})
	if err != nil {
		t.Fatalf("seed reject candidate: %v", err)
	}
	if err := dst.Reject(ctx, ActorHuman, rej.Memory.ID, "obsolete"); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "export.json")
	mdPath := filepath.Join(dir, "export.md")
	if err := src.ExportScopeWithFormat(ctx, jsonPath, ExportFormatJSON, true); err != nil {
		t.Fatalf("export json: %v", err)
	}
	if err := src.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, true); err != nil {
		t.Fatalf("export md: %v", err)
	}

	// Non-human actor is rejected.
	if _, err := dst.ImportFile(ctx, ActorAgent, jsonPath); !errors.Is(err, ErrUnauthorizedActor) {
		t.Fatalf("agent ImportFile: got %v, want ErrUnauthorizedActor", err)
	}

	// JSON import into dst: 1 new candidate, 1 duplicate skipped, 1 tombstoned skipped.
	jRes, err := dst.ImportFile(ctx, ActorHuman, jsonPath)
	if err != nil {
		t.Fatalf("ImportFile(json): %v", err)
	}
	if len(jRes.Imported) != 1 || jRes.SkippedDuplicates != 1 || jRes.SkippedTombstoned != 1 || len(jRes.Errors) != 0 {
		t.Fatalf("unexpected json ImportResult: %+v", jRes)
	}
	if jRes.Imported[0].Status != StatusCandidate {
		t.Fatalf("imported JSON status = %s, want candidate", jRes.Imported[0].Status)
	}
	if jRes.Imported[0].Value != "line1\nline2" {
		t.Fatalf("imported JSON value = %q, want multiline", jRes.Imported[0].Value)
	}

	// Markdown import into a clean scope verifies round-trip and candidate-only insertion.
	dstMD := mustScope(t, s, "proj-md-dst")
	mRes, err := dstMD.ImportFile(ctx, ActorHuman, mdPath)
	if err != nil {
		t.Fatalf("ImportFile(md): %v", err)
	}
	if len(mRes.Imported) != 3 || len(mRes.Errors) != 0 {
		t.Fatalf("unexpected md ImportResult: %+v", mRes)
	}
	foundMultiline := false
	for _, m := range mRes.Imported {
		if m.Status != StatusCandidate {
			t.Fatalf("imported MD status = %s, want candidate", m.Status)
		}
		if m.Subject == "build" && m.Predicate == "cgo" && m.Value == "line1\nline2" {
			foundMultiline = true
		}
	}
	if !foundMultiline {
		t.Fatalf("markdown round-trip lost multiline value: %+v", mRes.Imported)
	}

	// Re-importing the same markdown file skips all 3 as duplicates.
	mRes2, err := dstMD.ImportFile(ctx, ActorHuman, mdPath)
	if err != nil {
		t.Fatalf("second ImportFile(md): %v", err)
	}
	if len(mRes2.Imported) != 0 || mRes2.SkippedDuplicates != 3 {
		t.Fatalf("expected 3 duplicates skipped, got %+v", mRes2)
	}
}

func TestExportScopeWithFormatUnwritablePath(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	h := mustScope(t, s, "proj-unwritable")
	addVerified(t, ctx, h, KindFact, "disk", "target", "existing directory")

	existingDir := filepath.Join(t.TempDir(), "existing-dir")
	if err := os.Mkdir(existingDir, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	if err := h.ExportScopeWithFormat(ctx, existingDir, ExportFormatMD, false); err == nil {
		t.Fatalf("expected error exporting to existing directory %s", existingDir)
	}

	copies, err := h.ListExportCopies(ctx)
	if err != nil {
		t.Fatalf("ListExportCopies: %v", err)
	}
	if len(copies) != 0 {
		t.Fatalf("expected 0 export_copies rows after failed export, got %+v", copies)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM export_copies`).Scan(&total); err != nil {
		t.Fatalf("count export_copies: %v", err)
	}
	if total != 0 {
		t.Fatalf("export_copies row count = %d, want 0", total)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(existingDir), ".memory-export-*.tmp"))
	if err != nil {
		t.Fatalf("Glob export leftovers: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("expected 0 leftover temp files after failed rename, got %v", leftovers)
	}

	// Verify SaveSettings also removes its temp file when os.Rename fails.
	agentDir := t.TempDir()
	t.Setenv("MICROPI_CODING_AGENT_DIR", agentDir)
	prevAgentDir := agentDirFunc.Swap(nil)
	t.Cleanup(func() { agentDirFunc.Store(prevAgentDir) })
	if err := os.Mkdir(filepath.Join(agentDir, "memory.json"), 0o700); err != nil {
		t.Fatalf("Mkdir memory.json dir: %v", err)
	}
	if err := SaveSettings(DefaultSettings()); err == nil {
		t.Fatal("expected SaveSettings to fail when memory.json is a directory")
	}
	settingsLeftovers, err := filepath.Glob(filepath.Join(agentDir, ".memory-*.tmp"))
	if err != nil {
		t.Fatalf("Glob settings leftovers: %v", err)
	}
	if len(settingsLeftovers) != 0 {
		t.Fatalf("expected 0 leftover settings temp files after failed rename, got %v", settingsLeftovers)
	}
}
