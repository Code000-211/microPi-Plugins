package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func openTestSimilarityStore(t *testing.T) (*Store, *ScopedHandle, *ScopedHandle, *ScopedHandle) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "mem.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	projA, err := s.Scope("project:aaaa1111")
	if err != nil {
		t.Fatalf("Scope projA: %v", err)
	}
	projB, err := s.Scope("project:bbbb2222")
	if err != nil {
		t.Fatalf("Scope projB: %v", err)
	}
	return s, projA, projB, s.System()
}

func TestSimilarityComputeTextSimilarity(t *testing.T) {
	if got := ComputeTextSimilarity("", "hello"); got != 0 {
		t.Fatalf("empty input score = %f, want 0", got)
	}
	if got := ComputeTextSimilarity("Hello,   World!", "hello, world!"); got != 1.0 {
		t.Fatalf("normalized equal score = %f, want 1.0", got)
	}
	if got := ComputeTextSimilarity("ab", "ab"); got != 1.0 {
		t.Fatalf("short equal score = %f, want 1.0", got)
	}
	if got := ComputeTextSimilarity("ab", "cd"); got != 0 {
		t.Fatalf("short disjoint score = %f, want 0", got)
	}
	related := ComputeTextSimilarity("use CGO_ENABLED=1 for sqlite builds", "enable CGO_ENABLED=1 for sqlite build")
	unrelated := ComputeTextSimilarity("use CGO_ENABLED=1 for sqlite builds", "rotate TLS certificates every ninety days")
	if related <= unrelated {
		t.Fatalf("expected related (%f) > unrelated (%f)", related, unrelated)
	}
	if unrelated >= 0.3 {
		t.Fatalf("expected unrelated score well below threshold, got %f", unrelated)
	}
}

func TestSimilarityParaphrasedDuplicatesAndTombstones(t *testing.T) {
	ctx := context.Background()
	_, projA, _, _ := openTestSimilarityStore(t)

	// Verified memory: sqlite-build::cgo
	orig, err := projA.AddHuman(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "sqlite-build",
		Predicate:    "cgo",
		Value:        "Use CGO_ENABLED=1 for sqlite builds",
		SourceKind:   SourceManual,
		EvidenceBody: "Build fails without CGO",
	})
	if err != nil {
		t.Fatalf("AddHuman orig: %v", err)
	}

	// Unrelated verified memory (negative control).
	if _, err := projA.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "tls",
		Predicate:    "rotation",
		Value:        "Rotate TLS certificates every ninety days via cert-manager",
		SourceKind:   SourceManual,
		EvidenceBody: "Ops policy",
	}); err != nil {
		t.Fatalf("AddHuman unrelated: %v", err)
	}

	// Rejected candidate creating an active tombstone.
	tombCand, err := projA.Propose(ctx, ProposalInput{
		Kind:         KindDecision,
		Subject:      "deploy-cache",
		Predicate:    "backend",
		Value:        "Store session tokens inside local redis cache",
		SourceKind:   SourceManual,
		EvidenceBody: "Initial proposal",
	})
	if err != nil {
		t.Fatalf("Propose tombCand: %v", err)
	}
	if err := projA.Reject(ctx, ActorHuman, tombCand.Memory.ID, "redis not available in sandbox"); err != nil {
		t.Fatalf("Reject tombCand: %v", err)
	}

	// 1. Paraphrased duplicate of verified memory should meet default threshold (0.55).
	verified, tombstones, err := projA.FindSimilar(
		ctx,
		"build",
		"sqlite_cgo",
		"Enable CGO_ENABLED=1 when building sqlite",
		"",
		false,
		DefaultSimilarityThreshold,
	)
	if err != nil {
		t.Fatalf("FindSimilar paraphrase: %v", err)
	}
	if len(verified) != 1 || verified[0].ID != orig.Memory.ID {
		qFull := "build sqlite_cgo Enable CGO_ENABLED=1 when building sqlite"
		cFull := "sqlite-build cgo Use CGO_ENABLED=1 for sqlite builds"
		t.Fatalf("expected verified hit %s, got %+v (full=%f content=%f combined=%f)",
			orig.Memory.ID, verified,
			ComputeTextSimilarity(qFull, cFull),
			computeContentSimilarity(qFull, cFull),
			similarityScoreForClaim(qFull, "Enable CGO_ENABLED=1 when building sqlite", cFull, "Use CGO_ENABLED=1 for sqlite builds"),
		)
	}
	if verified[0].Score < DefaultSimilarityThreshold {
		t.Fatalf("expected score >= %.2f, got %f", DefaultSimilarityThreshold, verified[0].Score)
	}
	if len(tombstones) != 0 {
		t.Fatalf("expected no tombstone matches, got %+v", tombstones)
	}

	// 2. Paraphrased tombstone warning.
	verified, tombstones, err = projA.FindSimilar(
		ctx,
		"cache",
		"deploy_backend",
		"Store session tokens in local redis cache",
		"",
		false,
		DefaultSimilarityThreshold,
	)
	if err != nil {
		t.Fatalf("FindSimilar tombstone paraphrase: %v", err)
	}
	if len(tombstones) != 1 || tombstones[0].Kind != "tombstone" || tombstones[0].Reason != "redis not available in sandbox" {
		t.Fatalf("expected tombstone warning, got %+v", tombstones)
	}
	if len(verified) != 0 {
		t.Fatalf("expected no verified matches for tombstone query, got %+v", verified)
	}

	// 3. Unrelated query returns nothing.
	verified, tombstones, err = projA.FindSimilar(ctx, "font", "size", "Set terminal font size to 14pt", "", true, 0)
	if err != nil {
		t.Fatalf("FindSimilar unrelated: %v", err)
	}
	if len(verified) != 0 || len(tombstones) != 0 {
		t.Fatalf("expected empty results for unrelated query, got v=%+v t=%+v", verified, tombstones)
	}
}

func TestSimilarityScopeSymmetryAndExcludeSelf(t *testing.T) {
	ctx := context.Background()
	s, projA, projB, sys := openTestSimilarityStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	sysMem, err := sys.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "proxy",
		Predicate:    "endpoint",
		Value:        "Use internal HTTP proxy at corp-proxy port 3128",
		SourceKind:   SourceManual,
		EvidenceBody: "Workstation layout",
	})
	if err != nil {
		t.Fatalf("AddHuman sys: %v", err)
	}

	if _, err := projB.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "proxy",
		Predicate:    "endpoint",
		Value:        "Use internal HTTP proxy at corp-proxy port 3128",
		SourceKind:   SourceManual,
		EvidenceBody: "Other project",
	}); err != nil {
		t.Fatalf("AddHuman projB: %v", err)
	}

	// With includeSystem=false, projA must not see system or projB.
	v, _, err := projA.FindSimilar(ctx, "proxy", "endpoint", "Use internal HTTP proxy at corp-proxy port 3128", "", false, 0.55)
	if err != nil {
		t.Fatalf("FindSimilar includeSystem=false: %v", err)
	}
	if len(v) != 0 {
		t.Fatalf("expected 0 matches without system scope, got %+v", v)
	}

	// With includeSystem=true, projA sees system but still never sees projB.
	v, _, err = projA.FindSimilar(ctx, "proxy", "endpoint", "Use internal HTTP proxy at corp-proxy port 3128", "", true, 0.55)
	if err != nil {
		t.Fatalf("FindSimilar includeSystem=true: %v", err)
	}
	if len(v) != 1 || v[0].ID != sysMem.Memory.ID || v[0].ScopeKey != ScopeSystem {
		t.Fatalf("expected only system match %s, got %+v", sysMem.Memory.ID, v)
	}

	// FindSimilarForMemory excludes itself and finds system match when includeSystem=true.
	projAMem, err := projA.AddHuman(ctx, ProposalInput{
		Kind:         KindFact,
		Subject:      "proxy",
		Predicate:    "endpoint",
		Value:        "Use internal HTTP proxy at corp-proxy port 3128",
		SourceKind:   SourceManual,
		EvidenceBody: "Project mirror",
	})
	if err != nil {
		t.Fatalf("AddHuman projA: %v", err)
	}
	v, _, err = projA.FindSimilarForMemory(ctx, projAMem.Memory.ID, true, 0.55)
	if err != nil {
		t.Fatalf("FindSimilarForMemory: %v", err)
	}
	if len(v) != 1 || v[0].ID != sysMem.Memory.ID {
		t.Fatalf("expected self excluded and system returned, got %+v", v)
	}

	// High threshold filters out non-exact matches.
	v, _, err = projA.FindSimilar(ctx, "proxy", "url", "Internal HTTP proxy corp-proxy port 3128", "", true, 0.99)
	if err != nil {
		t.Fatalf("FindSimilar high threshold: %v", err)
	}
	if len(v) != 0 {
		t.Fatalf("expected 0 matches at threshold 0.99, got %+v", v)
	}
}
