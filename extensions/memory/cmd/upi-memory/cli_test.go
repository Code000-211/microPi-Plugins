package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Code000-211/microPi-Plugins/extensions/memory/internal/memory"
)

type cliEnv struct {
	t        *testing.T
	home     string
	repo     string
	dbPath   string
	settings string
}

func newCLIEnv(t *testing.T) *cliEnv {
	t.Helper()
	// Clear ambient directory/memory env vars so tests stay isolated.
	for _, k := range []string{
		"MICROPI_HOME", "PIG_HOME", "XDG_CONFIG_HOME",
		"MICROPI_CODING_AGENT_DIR", "PIG_CODING_AGENT_DIR",
		"MICROPI_USE_PI_DIRS", "PIG_USE_PI_DIRS", "PI_CODING_AGENT_DIR",
		"MICROPI_MEMORY_DB", "MICROPI_MEMORY",
	} {
		t.Setenv(k, "")
	}
	memory.SetAgentDir(nil)
	t.Cleanup(func() { memory.SetAgentDir(nil) })

	root := t.TempDir()
	home := filepath.Join(root, "micropi-home")
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	t.Setenv("MICROPI_HOME", home)

	initGitRepo(t, repo)

	paths := memory.ResolvePaths()
	return &cliEnv{
		t:        t,
		home:     home,
		repo:     repo,
		dbPath:   paths.DBPath,
		settings: paths.SettingsPath,
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "initial")
}

func (e *cliEnv) exec(args ...string) (int, string, string) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), e.repo, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func (e *cliEnv) execJSON(args ...string) (int, map[string]any, string) {
	e.t.Helper()
	code, out, errOut := e.exec(args...)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		e.t.Fatalf("expected valid JSON stdout for %v (exit %d), got error %v\nstdout: %q\nstderr: %q", args, code, err, out, errOut)
	}
	return code, parsed, errOut
}

func mustOK(t *testing.T, code int, env map[string]any, ctx string) {
	t.Helper()
	if code != 0 {
		t.Fatalf("%s: expected exit 0, got %d (env=%v)", ctx, code, env)
	}
	if ok, _ := env["ok"].(bool); !ok {
		t.Fatalf("%s: expected ok=true, got %v", ctx, env)
	}
}

func mustErrCode(t *testing.T, code int, env map[string]any, wantCode string, ctx string) {
	t.Helper()
	if code != 1 {
		t.Fatalf("%s: expected exit 1, got %d (env=%v)", ctx, code, env)
	}
	if ok, exists := env["ok"].(bool); !exists || ok {
		t.Fatalf("%s: expected ok=false, got %v", ctx, env)
	}
	if got, _ := env["code"].(string); got != wantCode {
		t.Fatalf("%s: expected code=%q, got %q (env=%v)", ctx, wantCode, got, env)
	}
}

func TestHelpAndDisabledAndEnableDisable(t *testing.T) {
	e := newCLIEnv(t)

	for _, flag := range []string{"help", "-h", "--help"} {
		code, out, errOut := e.exec(flag)
		if code != 0 || errOut != "" || !strings.Contains(out, "upi-memory") || !strings.Contains(out, "unblock") {
			t.Fatalf("help %q failed: code=%d stdout=%q stderr=%q", flag, code, out, errOut)
		}
	}
	code, env, _ := e.execJSON("--json", "help")
	mustOK(t, code, env, "help --json")

	// Status while disabled (text and JSON), plus DB file must not be created.
	code, out, errOut := e.exec("status")
	if code != 0 || errOut != "" || !strings.Contains(out, "disabled") || !strings.Contains(out, e.dbPath) || !strings.Contains(out, e.settings) {
		t.Fatalf("status disabled text failed: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	code, env, _ = e.execJSON("status", "--json")
	mustOK(t, code, env, "status disabled --json")
	if env["enabled"] != false || env["db_path"] != e.dbPath || env["settings_path"] != e.settings {
		t.Fatalf("unexpected disabled status JSON: %v", env)
	}
	if _, err := os.Stat(e.dbPath); !os.IsNotExist(err) {
		t.Fatalf("expected DB not to be created while disabled, stat err=%v", err)
	}

	// Mutating/query commands fail cleanly with code="disabled".
	code, env, _ = e.execJSON("list", "--json")
	mustErrCode(t, code, env, "disabled", "list while disabled")

	// Missing --cwd value without --json emits error on stderr.
	code, out, errOut = e.exec("--cwd")
	if code != 1 || out != "" || !strings.Contains(errOut, "missing value for --cwd") {
		t.Fatalf("missing --cwd text failed: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	// Global --json after an invalid flag must still emit JSON on stdout.
	code, env, errOut = e.execJSON("--cwd", "", "--json", "status")
	mustErrCode(t, code, env, "invalid_input", "empty --cwd with trailing --json")
	if errOut != "" {
		t.Fatalf("expected empty stderr in --json mode, got %q", errOut)
	}

	// Enable via alias "on", check status, disable via alias "off", enable via "enable".
	code, out, _ = e.exec("on")
	if code != 0 || !strings.Contains(out, "enabled") {
		t.Fatalf("on failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("--json", "status")
	mustOK(t, code, env, "status enabled --json")
	if env["enabled"] != true {
		t.Fatalf("expected enabled=true, got %v", env)
	}
	if _, err := os.Stat(e.dbPath); err != nil {
		t.Fatalf("expected canonical DB at %s: %v", e.dbPath, err)
	}

	code, env, _ = e.execJSON("off", "--json")
	mustOK(t, code, env, "off --json")
	if env["enabled"] != false {
		t.Fatalf("expected enabled=false, got %v", env)
	}
	code, out, _ = e.exec("disable")
	if code != 0 || !strings.Contains(out, "disabled") {
		t.Fatalf("disable failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("enable", "--json")
	mustOK(t, code, env, "enable --json")
	if env["enabled"] != true {
		t.Fatalf("expected enabled=true, got %v", env)
	}

	// Unknown command returns unknown_command in JSON mode.
	code, env, _ = e.execJSON("bogus-cmd", "--json")
	mustErrCode(t, code, env, "unknown_command", "unknown command")
}

func TestConfigCommands(t *testing.T) {
	e := newCLIEnv(t)

	// Bare config works even while disabled.
	code, out, _ := e.exec("config")
	if code != 0 || !strings.Contains(out, "autoRecallLimit = 5") || !strings.Contains(out, e.settings) {
		t.Fatalf("config text failed: code=%d out=%q", code, out)
	}
	code, env, _ := e.execJSON("config", "get", "--json")
	mustOK(t, code, env, "config get --json")
	settingsMap := env["settings"].(map[string]any)
	if settingsMap["autoRecallLimit"] != float64(5) {
		t.Fatalf("expected autoRecallLimit=5, got %v", settingsMap["autoRecallLimit"])
	}

	// Set & get single key (text & JSON).
	code, out, _ = e.exec("config", "set", "autoRecallLimit", "7")
	if code != 0 || !strings.Contains(out, "autoRecallLimit = 7") {
		t.Fatalf("config set text failed: code=%d out=%q", code, out)
	}
	code, out, _ = e.exec("config", "get", "autoRecallLimit")
	if code != 0 || strings.TrimSpace(out) != "7" {
		t.Fatalf("config get key text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("config", "set", "secretGuardAllowlist", "rule_a, rule_b", "--json")
	mustOK(t, code, env, "config set allowlist --json")
	if env["value"] != "rule_a,rule_b" {
		t.Fatalf("unexpected allowlist value: %v", env)
	}
	code, env, _ = e.execJSON("config", "get", "secretGuardAllowlist", "--json")
	mustOK(t, code, env, "config get allowlist --json")
	if env["value"] != "rule_a,rule_b" {
		t.Fatalf("unexpected allowlist get: %v", env)
	}
	// Clearing allowlist with empty string.
	code, env, _ = e.execJSON("config", "set", "secretGuardAllowlist", "", "--json")
	mustOK(t, code, env, "config clear allowlist")
	if env["value"] != "" {
		t.Fatalf("expected empty allowlist, got %v", env)
	}

	// Invalid key & invalid value.
	code, env, _ = e.execJSON("config", "set", "similarityThreshold", "-0.5", "--json")
	mustErrCode(t, code, env, "invalid_input", "negative similarityThreshold")
	code, env, _ = e.execJSON("config", "get", "noSuchKey", "--json")
	mustErrCode(t, code, env, "invalid_input", "unknown config key")

	// Reset single key, then reset all.
	code, env, _ = e.execJSON("config", "reset", "autoRecallLimit", "--json")
	mustOK(t, code, env, "config reset key --json")
	if env["value"] != "5" {
		t.Fatalf("expected reset autoRecallLimit=5, got %v", env)
	}
	code, out, _ = e.exec("config", "set", "autoRecallMaxChars", "4000")
	if code != 0 {
		t.Fatalf("set autoRecallMaxChars failed: %q", out)
	}
	code, out, _ = e.exec("config", "reset")
	if code != 0 || !strings.Contains(out, "Reset all") {
		t.Fatalf("config reset all text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("config", "get", "autoRecallMaxChars", "--json")
	mustOK(t, code, env, "after reset all")
	if env["value"] != "2000" {
		t.Fatalf("expected autoRecallMaxChars=2000 after reset, got %v", env)
	}
}

func TestAddFileHashDiffConfirmDropMissingAndMissingCitedFiles(t *testing.T) {
	e := newCLIEnv(t)
	code, _, errOut := e.exec("enable")
	if code != 0 {
		t.Fatalf("enable failed: %s", errOut)
	}

	// Reject path traversal and --file on system scope.
	code, env, _ := e.execJSON("add", "--json", "--kind", "fact", "--subject", "sec", "--predicate", "p", "--value", "v", "--file", "../outside.txt")
	mustErrCode(t, code, env, "invalid_input", "add --file traversal")

	code, env, _ = e.execJSON("add", "--json", "--scope", "system", "--kind", "fact", "--subject", "sec", "--predicate", "p", "--value", "v", "--file", "main.go")
	mustErrCode(t, code, env, "invalid_input", "add --file system scope")

	// Add via flags with --file (using --cwd override).
	code, env, _ = e.execJSON(
		"--cwd="+e.repo, "--json",
		"add", "--scope", "project", "--kind", "fact",
		"--subject", "entrypoint", "--predicate", "file",
		"--value", "main.go holds the program entrypoint",
		"--evidence", "verified in repo root",
		"--file", "main.go",
		"--review-days", "14",
	)
	mustOK(t, code, env, "add with --file")
	ev := env["evidence"].(map[string]any)
	hashes, ok := ev["file_hashes"].(map[string]any)
	if !ok || hashes["main.go"] == "" {
		t.Fatalf("expected SHA-256 hash for main.go, got %v", ev)
	}
	if commit, _ := ev["git_commit"].(string); len(commit) < 7 {
		t.Fatalf("expected git_commit on project memory evidence, got %q", commit)
	}
	mem := env["memory"].(map[string]any)
	memID := mem["id"].(string)

	// Diff before modification is empty.
	code, out, _ := e.exec("diff", memID)
	if code != 0 || !strings.Contains(out, "No changes") {
		t.Fatalf("diff before edit failed: code=%d out=%q", code, out)
	}

	// Modify main.go and check diff in both text and JSON modes.
	mainPath := filepath.Join(e.repo, "main.go")
	if err := os.WriteFile(mainPath, []byte("package main\n\nfunc main() { println(\"hi\") }\n"), 0o644); err != nil {
		t.Fatalf("modify main.go: %v", err)
	}
	code, out, _ = e.exec("diff", memID)
	if code != 0 || !strings.Contains(out, "+func main() { println(\"hi\") }") {
		t.Fatalf("diff text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("diff", memID, "--json")
	mustOK(t, code, env, "diff --json")
	if diffStr, _ := env["diff"].(string); !strings.Contains(diffStr, "println") {
		t.Fatalf("unexpected diff JSON: %v", env)
	}

	// Add positional project & system memories (testing pipe syntax and supersedes).
	code, out, _ = e.exec("add", "project", "fact", "build", "|", "flags", "|", "CGO_ENABLED=0", "|", "pure Go build")
	if code != 0 || !strings.Contains(out, "Added verified memory") {
		t.Fatalf("positional add project failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("add", "--json", "system", "fact", "os", "|", "bin", "|", "~/.local/bin")
	mustOK(t, code, env, "positional add system")

	// List filtering (positional and flags, invalid status).
	code, out, _ = e.exec("list")
	if code != 0 || !strings.Contains(out, "entrypoint") || !strings.Contains(out, "~/.local/bin") {
		t.Fatalf("list text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("list", "--scope", "system", "--status", "verified", "--json")
	mustOK(t, code, env, "list system verified")
	if len(env["memories"].([]any)) != 1 {
		t.Fatalf("expected 1 system memory, got %v", env["memories"])
	}
	code, env, _ = e.execJSON("list", "project", "all", "--json")
	mustOK(t, code, env, "list project all")
	if len(env["memories"].([]any)) != 2 {
		t.Fatalf("expected 2 project memories, got %v", env["memories"])
	}
	code, env, _ = e.execJSON("list", "bogus", "--json")
	mustErrCode(t, code, env, "invalid_input", "list invalid status")

	// Delete cited file main.go -> confirm fails with missing_cited_files.
	if err := os.Remove(mainPath); err != nil {
		t.Fatalf("remove main.go: %v", err)
	}
	code, env, _ = e.execJSON("confirm", memID, "--json")
	mustErrCode(t, code, env, "missing_cited_files", "confirm missing file")
	details := env["details"].(map[string]any)
	paths := details["paths"].([]any)
	if len(paths) != 1 || paths[0] != "main.go" {
		t.Fatalf("expected missing paths=[main.go], got %v", details)
	}

	// confirm --drop-missing succeeds.
	code, env, _ = e.execJSON("confirm", "--drop-missing", memID, "--json")
	mustOK(t, code, env, "confirm --drop-missing")
	updatedMem := env["memory"].(map[string]any)
	if _, has := updatedMem["verified_file_hashes"]; has {
		// empty map may be omitted or empty; verify main.go isn't retained.
		if m, ok := updatedMem["verified_file_hashes"].(map[string]any); ok {
			if _, still := m["main.go"]; still {
				t.Fatalf("expected main.go dropped from verified_file_hashes, got %v", m)
			}
		}
	}

	// Add superseding memory via --supersedes.
	code, env, _ = e.execJSON(
		"add", "--json", "--kind", "fact",
		"--subject", "entrypoint", "--predicate", "file",
		"--value", "cmd/upi-memory/main.go holds the entrypoint",
		"--supersedes", memID,
	)
	mustOK(t, code, env, "add with --supersedes")
	code, env, _ = e.execJSON("list", "project", "superseded", "--json")
	mustOK(t, code, env, "list superseded")
	if len(env["memories"].([]any)) != 1 {
		t.Fatalf("expected 1 superseded memory, got %v", env)
	}
}

func TestReviewDueApproveEditRejectBlockedUnblockRetractForgetAndLinks(t *testing.T) {
	e := newCLIEnv(t)
	e.exec("enable")

	// Seed a verified memory, a retracted memory recalled in session s1, and candidates
	// directly via Store so we exercise similar_verified, similar_tombstones, and candidate_taints.
	st, _, _, err := memory.OpenResolved()
	if err != nil {
		t.Fatalf("OpenResolved: %v", err)
	}
	ph, err := st.ForCWD(e.repo)
	if err != nil {
		t.Fatalf("ForCWD: %v", err)
	}
	ctx := context.Background()

	verifiedRes, err := ph.AddHuman(ctx, memory.ProposalInput{
		Kind:         memory.KindDecision,
		Subject:      "sqlite driver",
		Predicate:    "choice",
		Value:        "Use modernc.org/sqlite pure Go driver with CGO_ENABLED=0",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "no cgo allowed",
	})
	if err != nil {
		t.Fatalf("AddHuman verified: %v", err)
	}

	// Add and recall a memory in session "sess-taint", then retract it to create taint + tombstone.
	toRetract, err := ph.AddHuman(ctx, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "cache backend",
		Predicate:    "engine",
		Value:        "Use redis cluster on port 6379 for session cache backend",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "old arch note",
	})
	if err != nil {
		t.Fatalf("AddHuman toRetract: %v", err)
	}
	if _, err := ph.Recall(ctx, memory.RecallQuery{
		Query:     "redis cache backend",
		SessionID: "sess-taint",
		MinScore:  0,
	}); err != nil {
		t.Fatalf("Recall: %v", err)
	}
	// Propose a candidate created AFTER the recall in the same session sharing tokens with both
	// the verified memory (similar_verified) and the retracted memory (similar_tombstone + taint).
	time.Sleep(5 * time.Millisecond)
	candRes, err := ph.Propose(ctx, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "cache backend",
		Predicate:    "engine",
		Value:        "Use redis cluster on port 6379 for cache backend storage",
		SourceKind:   memory.SourceToolResult,
		EvidenceBody: "seen in session",
		SessionID:    "sess-taint",
	})
	if err != nil {
		t.Fatalf("Propose cand: %v", err)
	}
	dupCand, err := ph.Propose(ctx, memory.ProposalInput{
		Kind:         memory.KindDecision,
		Subject:      "sqlite driver",
		Predicate:    "choice",
		Value:        "Use modernc.org/sqlite pure Go driver without cgo",
		SourceKind:   memory.SourceToolResult,
		EvidenceBody: "build output",
	})
	if err != nil {
		t.Fatalf("Propose dupCand: %v", err)
	}
	// Flag verified memory stale so it shows up in `due`.
	if err := ph.FlagStale(ctx, memory.ActorHuman, verifiedRes.Memory.ID, "needs review"); err != nil {
		t.Fatalf("FlagStale: %v", err)
	}
	// Add a second verified memory that stays verified & flagged stale by agent? No, FlagStale as
	// human sets status=stale; instead add one and flag stale as ActorAgent so it remains verified & due.
	dueMem, err := ph.AddHuman(ctx, memory.ProposalInput{
		Kind:         memory.KindLesson,
		Subject:      "tests",
		Predicate:    "race",
		Value:        "Run go test -race on concurrent packages",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "caught race",
	})
	if err != nil {
		t.Fatalf("AddHuman dueMem: %v", err)
	}
	if err := ph.FlagStale(ctx, memory.ActorAgent, dueMem.Memory.ID, "check flag"); err != nil {
		t.Fatalf("FlagStale agent: %v", err)
	}
	_ = st.Close()

	// Retract via CLI (text mode).
	code, out, _ := e.exec("retract", toRetract.Memory.ID, "moved to in-memory")
	if code != 0 || !strings.Contains(out, "Retracted") {
		t.Fatalf("retract text failed: code=%d out=%q", code, out)
	}

	// Due (text & JSON).
	code, out, _ = e.exec("due")
	if code != 0 || !strings.Contains(out, dueMem.Memory.ID) {
		t.Fatalf("due text failed: code=%d out=%q", code, out)
	}
	code, env, _ := e.execJSON("due", "--json")
	mustOK(t, code, env, "due --json")
	if len(env["due"].([]any)) != 1 {
		t.Fatalf("expected 1 due item, got %v", env)
	}

	// Review (text & JSON) checks similar_tombstones and candidate_taints (and similar_verified).
	code, out, _ = e.exec("review")
	if code != 0 || !strings.Contains(out, candRes.Memory.ID) || !strings.Contains(out, "taint:") {
		t.Fatalf("review text missing taint/cand: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("review", "--json")
	mustOK(t, code, env, "review --json")
	cands := env["candidates"].([]any)
	foundTaint := false
	foundSimTomb := false
	for _, raw := range cands {
		item := raw.(map[string]any)
		m := item["memory"].(map[string]any)
		if m["id"] == candRes.Memory.ID {
			if ts, ok := item["candidate_taints"].([]any); ok && len(ts) > 0 {
				foundTaint = true
			}
			if st, ok := item["similar_tombstones"].([]any); ok && len(st) > 0 {
				foundSimTomb = true
			}
		}
	}
	if !foundTaint {
		t.Fatalf("expected candidate_taints for %s in review JSON: %v", candRes.Memory.ID, cands)
	}
	if !foundSimTomb {
		t.Fatalf("expected similar_tombstones for %s in review JSON: %v", candRes.Memory.ID, cands)
	}

	// Approve dupCand (superseding verifiedRes).
	code, env, _ = e.execJSON("approve", dupCand.Memory.ID, verifiedRes.Memory.ID, "--json")
	mustOK(t, code, env, "approve --json")
	if env["memory"].(map[string]any)["status"] != "verified" {
		t.Fatalf("expected verified after approve, got %v", env)
	}

	// Edit positional and flag mode.
	code, out, _ = e.exec("edit", dupCand.Memory.ID, "Use", "modernc.org/sqlite", "v1.37+")
	if code != 0 || !strings.Contains(out, "v1.37+") {
		t.Fatalf("edit positional failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("edit", dupCand.Memory.ID, "--value", "Use modernc.org/sqlite pure Go", "--reason", "clarity", "--json")
	mustOK(t, code, env, "edit flags --json")
	if env["memory"].(map[string]any)["value"] != "Use modernc.org/sqlite pure Go" {
		t.Fatalf("unexpected edit JSON: %v", env)
	}

	// Reject candRes -> tombstone created -> listed by blocked -> re-adding returns tombstoned -> unblock lifts it.
	code, env, _ = e.execJSON("reject", candRes.Memory.ID, "bad recommendation", "--json")
	mustOK(t, code, env, "reject --json")

	code, out, _ = e.exec("blocked")
	if code != 0 || !strings.Contains(out, "bad recommendation") {
		t.Fatalf("blocked text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("tombstones", "--json")
	mustOK(t, code, env, "tombstones alias --json")
	tombs := env["tombstones"].([]any)
	if len(tombs) < 2 {
		t.Fatalf("expected >= 2 tombstones (retract + reject), got %v", tombs)
	}
	var rejectTombID string
	for _, raw := range tombs {
		tb := raw.(map[string]any)
		if tb["reason"] == "bad recommendation" {
			rejectTombID = tb["id"].(string)
		}
	}
	if rejectTombID == "" {
		t.Fatalf("could not find rejection tombstone in %v", tombs)
	}

	// Attempting to re-add rejected value fails with code="tombstoned".
	code, env, _ = e.execJSON(
		"add", "--json", "--kind", "fact",
		"--subject", candRes.Memory.Subject,
		"--predicate", candRes.Memory.Predicate,
		"--value", candRes.Memory.Value,
	)
	mustErrCode(t, code, env, "tombstoned", "re-add tombstoned value")

	// Unblock tombstone, then re-add succeeds.
	code, env, _ = e.execJSON("unblock", rejectTombID, "policy changed", "--json")
	mustOK(t, code, env, "unblock --json")
	code, env, _ = e.execJSON(
		"add", "--json", "--kind", "fact",
		"--subject", candRes.Memory.Subject,
		"--predicate", candRes.Memory.Predicate,
		"--value", candRes.Memory.Value,
	)
	mustOK(t, code, env, "re-add after unblock")

	// Links: add & remove, plus invalid link type.
	code, env, _ = e.execJSON("link", dueMem.Memory.ID, "invalid_rel", dupCand.Memory.ID, "--json")
	mustErrCode(t, code, env, "invalid_input", "invalid link rel")
	code, env, _ = e.execJSON("link", dueMem.Memory.ID, "depends_on", dupCand.Memory.ID, "--json")
	mustOK(t, code, env, "link --json")
	code, out, _ = e.exec("unlink", dueMem.Memory.ID, "depends_on", dupCand.Memory.ID)
	if code != 0 || !strings.Contains(out, "Removed link") {
		t.Fatalf("unlink text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("unlink", dueMem.Memory.ID, "depends_on", dupCand.Memory.ID, "--json")
	mustErrCode(t, code, env, "not_found", "unlink missing")

	// Forget, audit, rebuild.
	code, env, _ = e.execJSON("forget", dupCand.Memory.ID, "cleanup", "--json")
	mustOK(t, code, env, "forget --json")
	code, env, _ = e.execJSON("forget", dupCand.Memory.ID, "--json")
	mustErrCode(t, code, env, "not_found", "forget missing")

	code, out, _ = e.exec("audit", "5")
	if code != 0 || !strings.Contains(out, "forget_memory") && !strings.Contains(out, "#1") {
		t.Fatalf("audit text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("audit", "10", "--json")
	mustOK(t, code, env, "audit --json")
	if len(env["entries"].([]any)) == 0 {
		t.Fatalf("expected audit entries, got %v", env)
	}

	code, out, _ = e.exec("rebuild")
	if code != 0 || !strings.Contains(out, "Rebuilt") {
		t.Fatalf("rebuild text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("rebuild", "--json")
	mustOK(t, code, env, "rebuild --json")
}

func TestExportExportsImport(t *testing.T) {
	e := newCLIEnv(t)
	e.exec("enable")

	code, env, _ := e.execJSON("add", "--json", "--kind", "decision", "--subject", "format", "--predicate", "export", "--value", "Use OKF v0.3 markdown")
	mustOK(t, code, env, "seed export memory")

	outDir := t.TempDir()
	mdPath := filepath.Join(outDir, "memory.md")
	jsonPath := filepath.Join(outDir, "memory-export.json")

	// Reserved target filenames such as memory.json must be rejected.
	code, env, _ = e.execJSON("export", "--format", "json", "--once", filepath.Join(outDir, "memory.json"), "--json")
	mustErrCode(t, code, env, "invalid_input", "reserved export filename memory.json")

	// Persistent Markdown export (format inferred from .md).
	code, env, _ = e.execJSON("export", "--scope", "project", mdPath, "--json")
	mustOK(t, code, env, "export md")
	if env["format"] != "md" || env["once"] != false {
		t.Fatalf("unexpected export md env: %v", env)
	}
	data, err := os.ReadFile(mdPath)
	if err != nil || !strings.Contains(string(data), "OKF v0.3") {
		t.Fatalf("unexpected md export content: err=%v data=%q", err, string(data))
	}

	// One-shot JSON export.
	code, out, _ := e.exec("export", "--format", "json", "--once", jsonPath)
	if code != 0 || !strings.Contains(out, "one-shot") {
		t.Fatalf("export json --once failed: code=%d out=%q", code, out)
	}

	// List persistent exports (only mdPath should be registered).
	code, out, _ = e.exec("exports")
	if code != 0 || !strings.Contains(out, mdPath) || strings.Contains(out, jsonPath) {
		t.Fatalf("exports list text failed: code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("exports", "list", "--json")
	mustOK(t, code, env, "exports list --json")
	exports := env["exports"].([]any)
	if len(exports) != 1 {
		t.Fatalf("expected 1 registered export, got %v", exports)
	}
	expID := exports[0].(map[string]any)["id"].(string)

	// Remove export registration.
	code, env, _ = e.execJSON("exports", "remove", expID, "--json")
	mustOK(t, code, env, "exports remove --json")
	code, env, _ = e.execJSON("exports", "list", "--json")
	mustOK(t, code, env, "exports list empty")
	if len(env["exports"].([]any)) != 0 {
		t.Fatalf("expected 0 exports after remove, got %v", env)
	}

	// Import JSON export into system scope -> imported as candidates.
	code, env, _ = e.execJSON("import", "system", jsonPath, "--json")
	mustOK(t, code, env, "import system --json")
	res := env["result"].(map[string]any)
	imported := res["imported"].([]any)
	if len(imported) != 1 {
		t.Fatalf("expected 1 imported candidate, got %v", env)
	}
	if imported[0].(map[string]any)["status"] != "candidate" {
		t.Fatalf("imported entries must be candidate, got %v", imported[0])
	}
	code, out, _ = e.exec("import", "system", mdPath)
	if code != 0 || !strings.Contains(out, "skipped_duplicates=1") {
		t.Fatalf("expected duplicate skip on re-import, code=%d out=%q", code, out)
	}
}

func TestSecretDetectedNeverLeaksSecret(t *testing.T) {
	e := newCLIEnv(t)
	e.exec("enable")

	// Construct synthetic token at runtime to avoid literal triggers in source scanners.
	secret := "sk-" + strings.Repeat("A1b2C3d4", 6)

	code, env, errOut := e.execJSON(
		"add", "--json", "--kind", "fact",
		"--subject", "api", "--predicate", "token",
		"--value", secret,
	)
	mustErrCode(t, code, env, "secret_detected", "secret blocked --json")
	rawJSON, _ := json.Marshal(env)
	if strings.Contains(string(rawJSON), secret) || strings.Contains(errOut, secret) {
		t.Fatalf("secret leaked in JSON output! stdout=%s stderr=%s", string(rawJSON), errOut)
	}
	details := env["details"].(map[string]any)
	ruleIDs := details["rule_ids"].([]any)
	fields := details["fields"].([]any)
	if len(ruleIDs) == 0 || len(fields) == 0 {
		t.Fatalf("expected non-empty rule_ids and fields, got %v", details)
	}

	// Text mode also never prints the secret value.
	code, out, errOut := e.exec("add", "fact", "api", "|", "token", "|", secret)
	if code != 1 {
		t.Fatalf("expected exit 1 in text mode, got %d", code)
	}
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("secret leaked in text output! stdout=%q stderr=%q", out, errOut)
	}
}

func TestDualDBWarningInStatus(t *testing.T) {
	e := newCLIEnv(t)
	e.exec("enable")

	// Create canonical DB with a known memory.
	code, env, _ := e.execJSON("add", "--json", "--kind", "fact", "--subject", "canon", "--predicate", "tag", "--value", "canonical-marker")
	mustOK(t, code, env, "seed canonical")

	// Create stray legacy DB at <agentDir>/state/memory/memory.db.
	paths := memory.ResolvePaths()
	if paths.LegacyDBPath == "" {
		t.Fatalf("expected non-empty LegacyDBPath for MICROPI_HOME=%s", e.home)
	}
	legacyStore, err := memory.Open(paths.LegacyDBPath)
	if err != nil {
		t.Fatalf("open legacy DB: %v", err)
	}
	lh, err := legacyStore.ForCWD(e.repo)
	if err != nil {
		t.Fatalf("legacy ForCWD: %v", err)
	}
	if _, err := lh.AddHuman(context.Background(), memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "legacy",
		Predicate:    "tag",
		Value:        "legacy-marker",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "legacy",
	}); err != nil {
		t.Fatalf("legacy AddHuman: %v", err)
	}
	_ = legacyStore.Close()

	// status (text & JSON) warns and still reads canonical DB untouched.
	code, out, _ := e.exec("status")
	if code != 0 || !strings.Contains(out, "Warning:") || !strings.Contains(out, paths.LegacyDBPath) {
		t.Fatalf("expected dual DB warning in text status, code=%d out=%q", code, out)
	}
	code, env, _ = e.execJSON("status", "--json")
	mustOK(t, code, env, "status dual DB --json")
	if warn, _ := env["dual_db_warning"].(string); !strings.Contains(warn, paths.LegacyDBPath) {
		t.Fatalf("expected dual_db_warning in JSON status, got %v", env)
	}
	code, env, _ = e.execJSON("list", "project", "verified", "--json")
	mustOK(t, code, env, "list canonical after dual DB")
	mems := env["memories"].([]any)
	if len(mems) != 1 || mems[0].(map[string]any)["memory"].(map[string]any)["value"] != "canonical-marker" {
		t.Fatalf("expected canonical DB untouched, got %v", mems)
	}

	// Also verify read-only dual-DB detection while disabled.
	e.exec("disable")
	code, env, _ = e.execJSON("status", "--json")
	mustOK(t, code, env, "status disabled dual DB --json")
	if warn, _ := env["dual_db_warning"].(string); !strings.Contains(warn, paths.LegacyDBPath) {
		t.Fatalf("expected dual_db_warning while disabled, got %v", env)
	}
}
