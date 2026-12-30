package memoryext

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Code000-211/microPi-Plugins/extensions/memory/internal/memory"
	sdk "github.com/MichaelKinsy/PiG/extensions/sdk"
)

func TestExtensionRegistration(t *testing.T) {
	ext := Extension()
	if ext == nil {
		t.Fatal("Extension() returned nil")
	}
	if ext.Name() != extensionName {
		t.Fatalf("Extension().Name() = %q, want %q", ext.Name(), extensionName)
	}
}

func TestSessionProvenanceZeroContextFallback(t *testing.T) {
	var zero sdk.Context
	sessionID, entryID := sessionProvenance(zero)
	if sessionID != "" || entryID != "" {
		t.Fatalf("expected empty provenance on zero sdk.Context, got session=%q entry=%q", sessionID, entryID)
	}
}

func TestParseConfirmArgs(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantID   string
		wantDrop bool
		wantOK   bool
	}{
		{"id only", []string{"mem_123"}, "mem_123", false, true},
		{"id then drop flag", []string{"mem_123", "--drop-missing"}, "mem_123", true, true},
		{"drop flag then id", []string{"--drop-missing", "mem_123"}, "mem_123", true, true},
		{"missing id", nil, "", false, false},
		{"flag only", []string{"--drop-missing"}, "", false, false},
		{"unknown flag", []string{"mem_123", "--force"}, "", false, false},
		{"extra positional", []string{"mem_123", "mem_456"}, "", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, drop, ok := parseConfirmArgs(tc.args)
			if id != tc.wantID || drop != tc.wantDrop || ok != tc.wantOK {
				t.Fatalf("parseConfirmArgs(%v) = (%q, %v, %v), want (%q, %v, %v)",
					tc.args, id, drop, ok, tc.wantID, tc.wantDrop, tc.wantOK)
			}
		})
	}
}

func TestParseExportArgs(t *testing.T) {
	cwd := "/tmp/project"
	cases := []struct {
		name       string
		args       []string
		wantPath   string
		wantFormat memory.ExportFormat
		wantScope  string
		wantOnce   bool
		wantErr    bool
	}{
		{
			name:       "default json project persistent",
			args:       []string{"out.json"},
			wantPath:   filepath.Join(cwd, "out.json"),
			wantFormat: memory.ExportFormatJSON,
			wantScope:  "project",
		},
		{
			name:       "infer md from extension",
			args:       []string{"docs/guardrails.md"},
			wantPath:   filepath.Join(cwd, "docs/guardrails.md"),
			wantFormat: memory.ExportFormatMD,
			wantScope:  "project",
		},
		{
			name:       "explicit flags with equals and once",
			args:       []string{"--format=md", "--scope=system", "--once", "/abs/out.txt"},
			wantPath:   "/abs/out.txt",
			wantFormat: memory.ExportFormatMD,
			wantScope:  "system",
			wantOnce:   true,
		},
		{
			name:       "explicit separate flags",
			args:       []string{"--scope", "system", "--format", "json", "sys.out"},
			wantPath:   filepath.Join(cwd, "sys.out"),
			wantFormat: memory.ExportFormatJSON,
			wantScope:  "system",
		},
		{
			name:    "missing path",
			args:    []string{"--format", "md", "--once"},
			wantErr: true,
		},
		{
			name:    "invalid scope",
			args:    []string{"--scope", "global", "out.md"},
			wantErr: true,
		},
		{
			name:    "invalid format",
			args:    []string{"--format", "yaml", "out.yaml"},
			wantErr: true,
		},
		{
			name:    "unknown flag",
			args:    []string{"--bogus", "out.md"},
			wantErr: true,
		},
		{
			name:    "missing format value",
			args:    []string{"--format"},
			wantErr: true,
		},
		{
			name:    "extra positional",
			args:    []string{"a.md", "b.md"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, format, scope, once, err := parseExportArgs(tc.args, cwd)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %v, got nil", tc.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseExportArgs(%v) unexpected error: %v", tc.args, err)
			}
			if path != tc.wantPath || format != tc.wantFormat || scope != tc.wantScope || once != tc.wantOnce {
				t.Fatalf("parseExportArgs(%v) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
					tc.args, path, format, scope, once, tc.wantPath, tc.wantFormat, tc.wantScope, tc.wantOnce)
			}
		})
	}
}

func TestSplitExportArgs(t *testing.T) {
	splitCases := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{
			name: "double quoted path with spaces",
			raw:  `"my docs/project guardrails.md"`,
			want: []string{"my docs/project guardrails.md"},
		},
		{
			name: "single quoted path with spaces and literal backslash",
			raw:  `'my docs/a\b guardrails.md'`,
			want: []string{`my docs/a\b guardrails.md`},
		},
		{
			name: "flags before and after quoted path",
			raw:  `--format md "dir with spaces/out.txt" --scope system --once`,
			want: []string{"--format", "md", "dir with spaces/out.txt", "--scope", "system", "--once"},
		},
		{
			name: "mixed quoted segment",
			raw:  `--format="md" foo"bar baz".md`,
			want: []string{"--format=md", "foobar baz.md"},
		},
		{
			name: "escaped quote and backslash inside double quotes",
			raw:  `"a \"quoted\" \\ path\n.md"`,
			want: []string{`a "quoted" \ path\n.md`},
		},
		{
			name: "unquoted backslash escape and unicode whitespace",
			raw:  "--once\u00a0  my\\ dir/out.md\t--format=json",
			want: []string{"--once", "my dir/out.md", "--format=json"},
		},
		{
			name: "empty quoted token",
			raw:  `"" ''`,
			want: []string{"", ""},
		},
		{
			name: "empty and whitespace only",
			raw:  "   \t\n ",
			want: nil,
		},
		{
			name:    "unclosed single quote",
			raw:     `'my docs/out.md`,
			wantErr: true,
		},
		{
			name:    "unclosed double quote",
			raw:     `"my docs/out.md`,
			wantErr: true,
		},
		{
			name:    "trailing backslash inside double quote",
			raw:     `"my docs/out.md\`,
			wantErr: true,
		},
		{
			name:    "trailing backslash outside quotes",
			raw:     `my\ docs\`,
			wantErr: true,
		},
	}

	for _, tc := range splitCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splitExportArgs(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("splitExportArgs(%q) expected error, got %q", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("splitExportArgs(%q) unexpected error: %v", tc.raw, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("splitExportArgs(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("splitExportArgs(%q)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
				}
			}
		})
	}

	cwd := "/tmp/project"
	t.Run("end to end quoted path with once succeeds", func(t *testing.T) {
		tokens, err := splitExportArgs(`"a b.md" --once`)
		if err != nil {
			t.Fatalf("splitExportArgs unexpected error: %v", err)
		}
		path, format, scope, once, err := parseExportArgs(tokens, cwd)
		if err != nil {
			t.Fatalf("parseExportArgs(%q) unexpected error: %v", tokens, err)
		}
		wantPath := filepath.Join(cwd, "a b.md")
		if path != wantPath || format != memory.ExportFormatMD || scope != "project" || !once {
			t.Fatalf("parseExportArgs(%q) = (%q, %q, %q, %v), want (%q, %q, %q, true)",
				tokens, path, format, scope, once, wantPath, memory.ExportFormatMD, "project")
		}
	})

	t.Run("end to end unquoted extra positional still rejected", func(t *testing.T) {
		tokens, err := splitExportArgs(`a.md b.md`)
		if err != nil {
			t.Fatalf("splitExportArgs unexpected error: %v", err)
		}
		if _, _, _, _, err := parseExportArgs(tokens, cwd); err == nil || !strings.Contains(err.Error(), "unexpected extra argument") {
			t.Fatalf("parseExportArgs(%q) expected unexpected extra argument error, got %v", tokens, err)
		}
	})

	for _, tc := range []struct {
		name    string
		raw     string
		wantSub string
	}{
		{name: "empty quoted path before real path", raw: `"" out.md`, wantSub: "cannot be empty"},
		{name: "whitespace quoted path", raw: `"   "`, wantSub: "cannot be empty"},
		{name: "explicit empty format arg", raw: `--format "" out.md`, wantSub: "invalid format"},
		{name: "explicit empty format equals", raw: `--format= out.md`, wantSub: "invalid format"},
		{name: "explicit empty scope arg", raw: `--scope "" out.md`, wantSub: "invalid scope"},
	} {
		t.Run("end to end "+tc.name, func(t *testing.T) {
			tokens, err := splitExportArgs(tc.raw)
			if err != nil {
				t.Fatalf("splitExportArgs(%q) unexpected error: %v", tc.raw, err)
			}
			if _, _, _, _, err := parseExportArgs(tokens, cwd); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("parseExportArgs(%q) error = %v, want substring %q", tokens, err, tc.wantSub)
			}
		})
	}
}

func TestFormatSecretErrorNeverLeaksSecretText(t *testing.T) {
	err := &memory.SecretDetectedError{
		RuleIDs: []string{"github_pat", "openai_api_key"},
		Fields:  []string{"value", "evidence_body"},
	}
	msg, ok := formatSecretError("Proposal", err)
	if !ok {
		t.Fatal("expected SecretDetectedError to match")
	}
	for _, want := range []string{"Proposal blocked", "github_pat", "openai_api_key", "value", "evidence_body"} {
		if !strings.Contains(msg, want) {
			t.Errorf("secret error message missing %q: %q", want, msg)
		}
	}

	msg2, ok := formatSecretError("Edit", memory.ErrSecretDetected)
	if !ok || !strings.Contains(msg2, "Edit blocked") {
		t.Fatalf("expected sentinel ErrSecretDetected match, got ok=%v msg=%q", ok, msg2)
	}

	if _, ok := formatSecretError("Edit", errors.New("unrelated")); ok {
		t.Fatal("unrelated error should not match secret error")
	}
}

func TestFormatSimilarWarnings(t *testing.T) {
	if got := formatSimilarWarnings(nil, nil); got != "" {
		t.Fatalf("expected empty warning string, got %q", got)
	}
	got := formatSimilarWarnings(
		[]memory.SimilarMatch{{ID: "mem_v1", Score: 0.812}},
		[]memory.SimilarMatch{{ID: "tmb_1", Score: 0.675}},
	)
	for _, want := range []string{"Similar verified: mem_v1 (0.81).", "Similar tombstones: tmb_1 (0.68)."} {
		if !strings.Contains(got, want) {
			t.Errorf("warning missing %q: %q", want, got)
		}
	}
}

func TestRestAfterTokensAndResolvePath(t *testing.T) {
	if got := restAfterTokens("  edit   mem_abc   keep   double spaces  ", 2); got != "keep   double spaces" {
		t.Fatalf("restAfterTokens = %q, want %q", got, "keep   double spaces")
	}
	if got := restAfterTokens("import project", 2); got != "" {
		t.Fatalf("restAfterTokens short = %q, want empty", got)
	}
	if got := resolvePathInCWD("/repo", "docs/out.md"); got != "/repo/docs/out.md" {
		t.Fatalf("resolvePathInCWD relative = %q", got)
	}
	if got := resolvePathInCWD("/repo", "/abs/out.md"); got != "/abs/out.md" {
		t.Fatalf("resolvePathInCWD abs = %q", got)
	}
}

func TestPluginStateHandleForIDAndContainFileInCWD(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "memory.db")
	stStore, err := memory.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = stStore.Close() }()

	st := &pluginState{store: stStore}
	cwd := filepath.Join(dir, "proj")
	ph, err := st.handleFor(cwd)
	if err != nil {
		t.Fatalf("handleFor: %v", err)
	}
	sh, err := st.systemHandle()
	if err != nil {
		t.Fatalf("systemHandle: %v", err)
	}

	ctx := context.Background()
	pRes, err := ph.AddHuman(ctx, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "ext",
		Predicate:    "scope",
		Value:        "project entry",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "ev",
	})
	if err != nil {
		t.Fatalf("AddHuman project: %v", err)
	}
	sRes, err := sh.AddHuman(ctx, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "ext",
		Predicate:    "scope",
		Value:        "system entry",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "ev",
	})
	if err != nil {
		t.Fatalf("AddHuman system: %v", err)
	}

	gotPH, err := st.handleForID(ctx, cwd, pRes.Memory.ID)
	if err != nil || gotPH.ScopeKey() != ph.ScopeKey() {
		t.Fatalf("handleForID(project) got %v err=%v", gotPH, err)
	}
	gotSH, err := st.handleForID(ctx, cwd, sRes.Memory.ID)
	if err != nil || gotSH.ScopeKey() != memory.ScopeSystem {
		t.Fatalf("handleForID(system) got %v err=%v", gotSH, err)
	}

	if _, ok := containFileInCWD(dir, "../etc/passwd"); ok {
		t.Fatal("containFileInCWD must reject traversal")
	}
	if _, ok := containFileInCWD(dir, "memory.db"); !ok {
		t.Fatal("containFileInCWD must allow file in cwd")
	}
}
