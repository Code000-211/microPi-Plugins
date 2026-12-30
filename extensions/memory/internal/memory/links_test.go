package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustScope(t *testing.T, s *Store, scopeKey string) *ScopedHandle {
	t.Helper()
	h, err := s.Scope(scopeKey)
	if err != nil {
		t.Fatalf("Scope(%q): %v", scopeKey, err)
	}
	return h
}

func addVerified(t *testing.T, ctx context.Context, h *ScopedHandle, kind Kind, subject, predicate, value string) Memory {
	t.Helper()
	res, err := h.AddHuman(ctx, ProposalInput{
		Kind:         kind,
		Subject:      subject,
		Predicate:    predicate,
		Value:        value,
		SourceKind:   SourceManual,
		EvidenceBody: "test evidence for " + subject,
	})
	if err != nil {
		t.Fatalf("AddHuman(%s/%s): %v", subject, predicate, err)
	}
	return res.Memory
}

func TestLinksScopeRulesAndAuthority(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	projA := mustScope(t, s, "project-a")
	projB := mustScope(t, s, "project-b")
	sys := mustScope(t, s, ScopeSystem)

	aDec := addVerified(t, ctx, projA, KindDecision, "sqlite", "mode", "WAL mode")
	aDead := addVerified(t, ctx, projA, KindDeadEnd, "sqlite", "journal", "DELETE journal caused busy errors")
	aDep := addVerified(t, ctx, projA, KindFact, "backup", "strategy", "Use online backup API")
	bFact := addVerified(t, ctx, projB, KindFact, "other", "key", "other project secret")
	sysFact := addVerified(t, ctx, sys, KindFact, "runtime", "go-version", "Go 1.26")
	sysDep := addVerified(t, ctx, sys, KindLesson, "ci", "toolchain", "Pin Go 1.26 in CI")

	// Non-human actors cannot add or remove links directly.
	if _, err := projA.AddLink(ctx, ActorAgent, aDead.ID, LinkRuledOutBy, aDec.ID); !errors.Is(err, ErrUnauthorizedActor) {
		t.Fatalf("agent AddLink: got %v, want ErrUnauthorizedActor", err)
	}
	if _, err := projA.AddLink(ctx, ActorSystem, aDead.ID, LinkRuledOutBy, aDec.ID); !errors.Is(err, ErrUnauthorizedActor) {
		t.Fatalf("system AddLink: got %v, want ErrUnauthorizedActor", err)
	}

	// Self-link and invalid relation type rejected.
	if _, err := projA.AddLink(ctx, ActorHuman, aDec.ID, LinkDependsOn, aDec.ID); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("self-link: got %v, want ErrInvalidInput", err)
	}
	if _, err := projA.AddLink(ctx, ActorHuman, aDead.ID, LinkType("invalid"), aDec.ID); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid link type: got %v, want ErrInvalidInput", err)
	}

	// Same-scope link succeeds and is idempotent.
	l1, err := projA.AddLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID)
	if err != nil {
		t.Fatalf("same-scope AddLink: %v", err)
	}
	if l1.ScopeKey != "project-a" {
		t.Fatalf("link scope = %q, want project-a", l1.ScopeKey)
	}
	l1Dup, err := projA.AddLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID)
	if err != nil {
		t.Fatalf("duplicate AddLink: %v", err)
	}
	if l1Dup.FromID != l1.FromID || l1Dup.ToID != l1.ToID || l1Dup.RelType != l1.RelType {
		t.Fatalf("duplicate AddLink mismatch: %+v vs %+v", l1Dup, l1)
	}

	// project -> system link allowed (scope_key stays project-a).
	lSys, err := projA.AddLink(ctx, ActorHuman, aDep.ID, LinkDependsOn, sysFact.ID)
	if err != nil {
		t.Fatalf("project -> system AddLink: %v", err)
	}
	if lSys.ScopeKey != "project-a" {
		t.Fatalf("project -> system link scope = %q, want project-a", lSys.ScopeKey)
	}

	// system -> project forbidden.
	if _, err := sys.AddLink(ctx, ActorHuman, sysDep.ID, LinkDependsOn, aDec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("system -> project AddLink: got %v, want ErrNotFound", err)
	}

	// Cross-project link forbidden.
	if _, err := projA.AddLink(ctx, ActorHuman, aDep.ID, LinkDependsOn, bFact.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project AddLink: got %v, want ErrNotFound", err)
	}

	// LinksFor returns scoped outgoing/incoming links without leaking other scopes.
	out, in, err := projA.LinksFor(ctx, aDead.ID)
	if err != nil {
		t.Fatalf("LinksFor(aDead): %v", err)
	}
	if len(out) != 1 || out[0].ToID != aDec.ID || len(in) != 0 {
		t.Fatalf("unexpected LinksFor(aDead): out=%+v in=%+v", out, in)
	}
	outDec, inDec, err := projA.LinksFor(ctx, aDec.ID)
	if err != nil {
		t.Fatalf("LinksFor(aDec): %v", err)
	}
	if len(outDec) != 0 || len(inDec) != 1 || inDec[0].FromID != aDead.ID {
		t.Fatalf("unexpected LinksFor(aDec): out=%+v in=%+v", outDec, inDec)
	}
	// System handle must not see project-a's link pointing to sysFact.
	_, sysIn, err := sys.LinksFor(ctx, sysFact.ID)
	if err != nil {
		t.Fatalf("LinksFor(sysFact): %v", err)
	}
	if len(sysIn) != 0 {
		t.Fatalf("system LinksFor leaked project link: %+v", sysIn)
	}

	// RemoveLink authority and scope isolation.
	if err := projA.RemoveLink(ctx, ActorAgent, aDead.ID, LinkRuledOutBy, aDec.ID); !errors.Is(err, ErrUnauthorizedActor) {
		t.Fatalf("agent RemoveLink: got %v, want ErrUnauthorizedActor", err)
	}
	if err := projB.RemoveLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-scope RemoveLink: got %v, want ErrNotFound", err)
	}
	if err := projA.RemoveLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID); err != nil {
		t.Fatalf("RemoveLink: %v", err)
	}
	if err := projA.RemoveLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second RemoveLink: got %v, want ErrNotFound", err)
	}

	// FK cascade removes memory_links when a referenced memory is forgotten.
	if _, err := projA.AddLink(ctx, ActorHuman, aDead.ID, LinkRuledOutBy, aDec.ID); err != nil {
		t.Fatalf("re-add link: %v", err)
	}
	if err := projA.ForgetMemory(ctx, ActorHuman, aDead.ID, "cleanup"); err != nil {
		t.Fatalf("ForgetMemory: %v", err)
	}
	_, inAfter, err := projA.LinksFor(ctx, aDec.ID)
	if err != nil {
		t.Fatalf("LinksFor after forget: %v", err)
	}
	if len(inAfter) != 0 {
		t.Fatalf("expected link cascade delete, got %+v", inAfter)
	}
}

func TestLinksCascadeDependsOnStale(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	projA := mustScope(t, s, "project-a")
	sys := mustScope(t, s, ScopeSystem)

	sysDep := addVerified(t, ctx, sys, KindFact, "proxy", "endpoint", "http://proxy.internal")
	sysChild := addVerified(t, ctx, sys, KindLesson, "curl", "proxy", "Route curl through proxy.internal")
	projChild := addVerified(t, ctx, projA, KindDecision, "fetcher", "network", "Use proxy.internal for outbound HTTP")
	projCand, err := projA.Propose(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "candidate",
		Predicate:    "proxy",
		Value:        "Unverified proxy note",
		SourceKind:   SourceToolResult,
		EvidenceBody: "candidate evidence",
	})
	if err != nil {
		t.Fatalf("Propose candidate: %v", err)
	}
	if _, err := sys.AddLink(ctx, ActorHuman, sysChild.ID, LinkDependsOn, sysDep.ID); err != nil {
		t.Fatalf("sys link: %v", err)
	}
	if _, err := projA.AddLink(ctx, ActorHuman, projChild.ID, LinkDependsOn, sysDep.ID); err != nil {
		t.Fatalf("proj link: %v", err)
	}
	if _, err := projA.AddLink(ctx, ActorHuman, projCand.Memory.ID, LinkDependsOn, sysDep.ID); err != nil {
		t.Fatalf("proj candidate link: %v", err)
	}

	now := s.now()
	conn, err := s.beginImmediate(ctx)
	if err != nil {
		t.Fatalf("beginImmediate: %v", err)
	}
	flagged, err := cascadeDependsOnStaleConn(ctx, conn, sysDep, "retracted", now)
	if err != nil {
		rollbackConn(conn)
		t.Fatalf("cascadeDependsOnStaleConn: %v", err)
	}
	// Running twice must not duplicate the note or flag candidates.
	flaggedAgain, err := cascadeDependsOnStaleConn(ctx, conn, sysDep, "retracted", now)
	if err != nil {
		rollbackConn(conn)
		t.Fatalf("second cascadeDependsOnStaleConn: %v", err)
	}
	if err := commitConn(ctx, conn); err != nil {
		t.Fatalf("commitConn: %v", err)
	}

	if flagged != 2 {
		t.Fatalf("flagged = %d, want 2 (sysChild + projChild, not candidate)", flagged)
	}
	if flaggedAgain != 0 {
		t.Fatalf("flaggedAgain = %d, want 0 (idempotent)", flaggedAgain)
	}

	wantNote := "review: dependency " + sysDep.ID + " retracted"
	gotSys, err := sys.Get(ctx, sysChild.ID)
	if err != nil {
		t.Fatalf("sys.Get: %v", err)
	}
	if gotSys.Status != StatusVerified || !strings.Contains(gotSys.StaleReason, wantNote) {
		t.Fatalf("sysChild unexpected state: status=%s stale=%q", gotSys.Status, gotSys.StaleReason)
	}

	gotProj, err := projA.Get(ctx, projChild.ID)
	if err != nil {
		t.Fatalf("projA.Get: %v", err)
	}
	if gotProj.Status != StatusVerified || !strings.Contains(gotProj.StaleReason, wantNote) {
		t.Fatalf("projChild unexpected state: status=%s stale=%q", gotProj.Status, gotProj.StaleReason)
	}

	gotCand, err := projA.Get(ctx, projCand.Memory.ID)
	if err != nil {
		t.Fatalf("projA.Get candidate: %v", err)
	}
	if gotCand.StaleReason != "" {
		t.Fatalf("candidate should not be flagged stale, got %q", gotCand.StaleReason)
	}

	auditProj, err := projA.AuditLog(ctx, 10)
	if err != nil {
		t.Fatalf("projA.AuditLog: %v", err)
	}
	foundAudit := false
	for _, a := range auditProj {
		if a.Action == "flag_stale_dependent" && a.TargetID == projChild.ID && a.ScopeKey == "project-a" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected flag_stale_dependent audit in project-a, got %+v", auditProj)
	}
}

func TestLinksSyncExports(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	projA := mustScope(t, s, "project-export-links")

	dec := addVerified(t, ctx, projA, KindDecision, "sqlite", "mode", "WAL mode")
	dead := addVerified(t, ctx, projA, KindDeadEnd, "sqlite", "journal", "DELETE journal caused busy errors")

	mdPath := filepath.Join(t.TempDir(), "mem.md")
	if err := projA.ExportScopeWithFormat(ctx, mdPath, ExportFormatMD, false); err != nil {
		t.Fatalf("ExportScopeWithFormat md: %v", err)
	}

	if _, err := projA.AddLink(ctx, ActorHuman, dead.ID, LinkRuledOutBy, dec.ID); err != nil {
		t.Fatalf("AddLink: %v", err)
	}
	afterAdd, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read md after AddLink: %v", err)
	}
	wantLink := "- **Links:** `ruled_out_by` `" + dec.ID + "`"
	if !strings.Contains(string(afterAdd), wantLink) {
		t.Errorf("md export missing link %q after AddLink:\n%s", wantLink, string(afterAdd))
	}

	if err := projA.RemoveLink(ctx, ActorHuman, dead.ID, LinkRuledOutBy, dec.ID); err != nil {
		t.Fatalf("RemoveLink: %v", err)
	}
	afterRemove, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read md after RemoveLink: %v", err)
	}
	if strings.Contains(string(afterRemove), "ruled_out_by") || strings.Contains(string(afterRemove), "**Links:**") {
		t.Errorf("md export still contains removed link after RemoveLink:\n%s", string(afterRemove))
	}
}
