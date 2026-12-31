package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func clearPathEnv(t *testing.T) {
	t.Helper()
	SetAgentDir(nil)
	t.Cleanup(func() { SetAgentDir(nil) })
	for _, key := range []string{
		"HOME",
		"MICROPI_HOME",
		"PIG_HOME",
		"XDG_CONFIG_HOME",
		"MICROPI_USE_PI_DIRS",
		"PIG_USE_PI_DIRS",
		"PI_CODING_AGENT_DIR",
		"MICROPI_CODING_AGENT_DIR",
		"PIG_CODING_AGENT_DIR",
		"MICROPI_MEMORY_DB",
	} {
		t.Setenv(key, "")
	}
}

func TestResolvePathsMatrix(t *testing.T) {
	t.Run("default home layout", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)

		got := ResolvePaths()
		wantRoot := filepath.Join(home, ".micropi")
		wantAgent := filepath.Join(wantRoot, "agent")
		if got.ConfigRoot != wantRoot {
			t.Fatalf("ConfigRoot = %q, want %q", got.ConfigRoot, wantRoot)
		}
		if got.AgentDir != wantAgent {
			t.Fatalf("AgentDir = %q, want %q", got.AgentDir, wantAgent)
		}
		if got.SettingsPath != filepath.Join(wantAgent, "memory.json") {
			t.Fatalf("SettingsPath = %q, want %q", got.SettingsPath, filepath.Join(wantAgent, "memory.json"))
		}
		if SettingsPath() != got.SettingsPath {
			t.Fatalf("SettingsPath() = %q, want %q", SettingsPath(), got.SettingsPath)
		}
		if got.DBPath != filepath.Join(wantRoot, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q, want canonical %q", got.DBPath, filepath.Join(wantRoot, "state", "memory", "memory.db"))
		}
		if got.LegacyDBPath != filepath.Join(wantAgent, "state", "memory", "memory.db") {
			t.Fatalf("LegacyDBPath = %q, want %q", got.LegacyDBPath, filepath.Join(wantAgent, "state", "memory", "memory.db"))
		}
	})

	t.Run("MICROPI_HOME with tilde expansion", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_HOME", "~/custom-micropi")
		t.Setenv("PIG_HOME", "~/ignored-pig")
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		got := ResolvePaths()
		wantRoot := filepath.Join(home, "custom-micropi")
		if got.ConfigRoot != wantRoot {
			t.Fatalf("ConfigRoot = %q, want %q", got.ConfigRoot, wantRoot)
		}
		if got.DBPath != filepath.Join(wantRoot, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
	})

	t.Run("PIG_HOME fallback", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PIG_HOME", filepath.Join(home, "pig-root"))

		got := ResolvePaths()
		if got.ConfigRoot != filepath.Join(home, "pig-root") {
			t.Fatalf("ConfigRoot = %q", got.ConfigRoot)
		}
		if got.DBPath != filepath.Join(home, "pig-root", "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
	})

	t.Run("XDG_CONFIG_HOME", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		xdg := filepath.Join(home, "xdg")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)

		got := ResolvePaths()
		wantRoot := filepath.Join(xdg, "micropi")
		if got.ConfigRoot != wantRoot {
			t.Fatalf("ConfigRoot = %q, want %q", got.ConfigRoot, wantRoot)
		}
		if got.AgentDir != filepath.Join(wantRoot, "agent") {
			t.Fatalf("AgentDir = %q", got.AgentDir)
		}
		if got.DBPath != filepath.Join(wantRoot, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
	})

	t.Run("MICROPI_CODING_AGENT_DIR ending in agent with trailing slash", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		base := filepath.Join(home, "isolated")
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_CODING_AGENT_DIR", filepath.Join(base, "agent")+string(os.PathSeparator))

		got := ResolvePaths()
		if got.AgentDir != filepath.Join(base, "agent") {
			t.Fatalf("AgentDir = %q", got.AgentDir)
		}
		if got.DBPath != filepath.Join(base, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q, want parent state dir", got.DBPath)
		}
		if got.LegacyDBPath != filepath.Join(base, "agent", "state", "memory", "memory.db") {
			t.Fatalf("LegacyDBPath = %q", got.LegacyDBPath)
		}
	})

	t.Run("MICROPI_CODING_AGENT_DIR custom basename", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		custom := filepath.Join(home, "my-agent-dir")
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_CODING_AGENT_DIR", custom)

		got := ResolvePaths()
		if got.DBPath != filepath.Join(custom, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
		if got.LegacyDBPath != "" {
			t.Fatalf("LegacyDBPath = %q, want empty when equal to DBPath", got.LegacyDBPath)
		}
	})

	t.Run("MICROPI_HOME overrides explicit agentDir for DBPath", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		mpHome := filepath.Join(home, "mp")
		agentDir := filepath.Join(home, "other-agent")
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_HOME", mpHome)
		t.Setenv("MICROPI_CODING_AGENT_DIR", agentDir)

		got := ResolvePaths()
		if got.AgentDir != agentDir {
			t.Fatalf("AgentDir = %q", got.AgentDir)
		}
		if got.DBPath != filepath.Join(mpHome, "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
		if got.LegacyDBPath != filepath.Join(agentDir, "state", "memory", "memory.db") {
			t.Fatalf("LegacyDBPath = %q", got.LegacyDBPath)
		}
	})

	t.Run("MICROPI_USE_PI_DIRS=1 default", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_USE_PI_DIRS", "1")
		t.Setenv("MICROPI_CODING_AGENT_DIR", filepath.Join(home, "ignored"))

		got := ResolvePaths()
		wantAgent := filepath.Join(home, ".pi", "agent")
		if got.AgentDir != wantAgent {
			t.Fatalf("AgentDir = %q, want %q", got.AgentDir, wantAgent)
		}
		if got.DBPath != filepath.Join(home, ".micropi", "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
		if got.LegacyDBPath != filepath.Join(wantAgent, "state", "memory", "memory.db") {
			t.Fatalf("LegacyDBPath = %q", got.LegacyDBPath)
		}
	})

	t.Run("MICROPI_USE_PI_DIRS=1 with PI_CODING_AGENT_DIR", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		piAgent := filepath.Join(home, "pi-custom", "agent")
		t.Setenv("HOME", home)
		t.Setenv("PIG_USE_PI_DIRS", "1")
		t.Setenv("PI_CODING_AGENT_DIR", piAgent)

		got := ResolvePaths()
		if got.AgentDir != piAgent {
			t.Fatalf("AgentDir = %q, want %q", got.AgentDir, piAgent)
		}
		if got.DBPath != filepath.Join(home, "pi-custom", "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}
		if got.LegacyDBPath != filepath.Join(piAgent, "state", "memory", "memory.db") {
			t.Fatalf("LegacyDBPath = %q", got.LegacyDBPath)
		}
	})

	t.Run("MICROPI_MEMORY_DB disables LegacyDBPath", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("MICROPI_MEMORY_DB", "~/override.db")

		got := ResolvePaths()
		wantDB := filepath.Join(home, "override.db")
		if got.DBPath != wantDB {
			t.Fatalf("DBPath = %q, want %q", got.DBPath, wantDB)
		}
		if got.LegacyDBPath != "" {
			t.Fatalf("LegacyDBPath = %q, want empty", got.LegacyDBPath)
		}
	})

	t.Run("SetAgentDir callback takes precedence and falls through when empty", func(t *testing.T) {
		clearPathEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		cbAgent := filepath.Join(home, "cb", "agent")
		SetAgentDir(func() (string, error) { return cbAgent, nil })

		got := ResolvePaths()
		if got.AgentDir != cbAgent {
			t.Fatalf("AgentDir = %q, want %q", got.AgentDir, cbAgent)
		}
		if got.DBPath != filepath.Join(home, "cb", "state", "memory", "memory.db") {
			t.Fatalf("DBPath = %q", got.DBPath)
		}

		SetAgentDir(func() (string, error) { return "", nil })
		gotFallback := ResolvePaths()
		if gotFallback.AgentDir != filepath.Join(home, ".micropi", "agent") {
			t.Fatalf("fallback AgentDir = %q", gotFallback.AgentDir)
		}
	})

	t.Run("SetAgentDir returning ~/.pi/agent under MICROPI_USE_PI_DIRS=1 matches standalone", func(t *testing.T) {
		for _, envKey := range []string{"MICROPI_USE_PI_DIRS", "PIG_USE_PI_DIRS"} {
			t.Run(envKey, func(t *testing.T) {
				clearPathEnv(t)
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv(envKey, "1")

				piAgent := filepath.Join(home, ".pi", "agent")
				wantDB := filepath.Join(home, ".micropi", "state", "memory", "memory.db")
				wantLegacy := filepath.Join(piAgent, "state", "memory", "memory.db")

				cliGot := ResolvePaths()
				SetAgentDir(func() (string, error) { return piAgent, nil })
				tuiGot := ResolvePaths()

				if cliGot.DBPath != wantDB || tuiGot.DBPath != wantDB {
					t.Fatalf("DBPath mismatch: cli=%q tui=%q want=%q", cliGot.DBPath, tuiGot.DBPath, wantDB)
				}
				if tuiGot.AgentDir != piAgent {
					t.Fatalf("tui AgentDir = %q, want %q", tuiGot.AgentDir, piAgent)
				}
				if tuiGot.LegacyDBPath != wantLegacy {
					t.Fatalf("tui LegacyDBPath = %q, want %q", tuiGot.LegacyDBPath, wantLegacy)
				}
			})
		}
	})
}

func seedOneMemory(t *testing.T, dbPath, subject, value string) {
	t.Helper()
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%s): %v", dbPath, err)
	}
	defer func() { _ = st.Close() }()
	_, err = st.System().AddHuman(context.Background(), ProposalInput{
		Kind:         KindFact,
		Subject:      subject,
		Predicate:    "rule",
		Value:        value,
		SourceKind:   SourceManual,
		EvidenceBody: "unit test",
	})
	if err != nil {
		t.Fatalf("AddHuman: %v", err)
	}
}

func TestMigrateLegacyDBWithSidecarsAndRowReadability(t *testing.T) {
	clearPathEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	paths := ResolvePaths()
	seedOneMemory(t, paths.LegacyDBPath, "migration", "survives canonical move")
	// Add synthetic WAL/SHM sidecars to verify they move together with the DB.
	for _, suf := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(paths.LegacyDBPath+suf, []byte("sidecar"+suf), 0o600); err != nil {
			t.Fatalf("write sidecar %s: %v", suf, err)
		}
	}

	migrated, warn, err := MigrateLegacyDB(paths)
	if err != nil {
		t.Fatalf("MigrateLegacyDB: %v", err)
	}
	if !migrated {
		t.Fatalf("expected migrated=true")
	}
	if warn != "" {
		t.Fatalf("unexpected warning: %q", warn)
	}
	for _, suf := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(paths.LegacyDBPath + suf); !os.IsNotExist(err) {
			t.Errorf("legacy file %s still exists (err=%v)", paths.LegacyDBPath+suf, err)
		}
		if _, err := os.Stat(paths.DBPath + suf); err != nil {
			t.Errorf("canonical file %s missing: %v", paths.DBPath+suf, err)
		}
	}
	// Remove synthetic non-SQLite sidecars before reopening SQLite to read the migrated row.
	_ = os.Remove(paths.DBPath + "-wal")
	_ = os.Remove(paths.DBPath + "-shm")

	st, err := Open(paths.DBPath)
	if err != nil {
		t.Fatalf("Open canonical: %v", err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.System().List(context.Background(), StatusVerified)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 1 || rows[0].Value != "survives canonical move" {
		t.Fatalf("migrated rows = %+v, want 1 row with migrated value", rows)
	}
}

func TestMigrateLegacyDBEXDEVFallback(t *testing.T) {
	clearPathEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	paths := ResolvePaths()
	seedOneMemory(t, paths.LegacyDBPath, "exdev", "copied via fsync fallback")

	origRename := renameFile
	renameFile = func(_, _ string) error { return &os.LinkError{Op: "rename", Err: syscall.EXDEV} }
	defer func() { renameFile = origRename }()

	st, gotPaths, warn, err := OpenResolved()
	if err != nil {
		t.Fatalf("OpenResolved: %v", err)
	}
	defer func() { _ = st.Close() }()
	if warn != "" {
		t.Fatalf("unexpected warning: %q", warn)
	}
	if gotPaths.DBPath != paths.DBPath {
		t.Fatalf("DBPath = %q, want %q", gotPaths.DBPath, paths.DBPath)
	}
	if _, err := os.Stat(paths.LegacyDBPath); !os.IsNotExist(err) {
		t.Fatalf("legacy DB still exists after EXDEV migration")
	}
	rows, err := st.System().List(context.Background(), StatusVerified)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 1 || rows[0].Value != "copied via fsync fallback" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestOpenResolvedDualDBWarningLeavesCanonicalUntouched(t *testing.T) {
	clearPathEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	paths := ResolvePaths()
	seedOneMemory(t, paths.DBPath, "canonical", "canonical wins")
	seedOneMemory(t, paths.LegacyDBPath, "legacy", "legacy ignored")

	st, _, warn, err := OpenResolved()
	if err != nil {
		t.Fatalf("OpenResolved: %v", err)
	}
	defer func() { _ = st.Close() }()

	if !strings.Contains(warn, paths.LegacyDBPath) || !strings.Contains(warn, paths.DBPath) {
		t.Fatalf("dualWarning = %q, want both legacy and canonical paths", warn)
	}
	if _, err := os.Stat(paths.LegacyDBPath); err != nil {
		t.Fatalf("legacy DB should remain untouched: %v", err)
	}
	rows, err := st.System().List(context.Background(), StatusVerified)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 1 || rows[0].Value != "canonical wins" {
		t.Fatalf("rows = %+v, want only canonical row", rows)
	}
}

func TestConfigHelpersValidation(t *testing.T) {
	keys := ConfigKeys()
	if len(keys) != 12 {
		t.Fatalf("len(ConfigKeys()) = %d, want 12", len(keys))
	}
	s := DefaultSettings()
	for _, k := range keys {
		if _, ok := GetSettingValue(s, k); !ok {
			t.Errorf("GetSettingValue missing key %q", k)
		}
	}
	if _, ok := GetSettingValue(s, "doesNotExist"); ok {
		t.Errorf("expected unknown key to return ok=false")
	}

	validUpdates := map[string]string{
		"enabled":               "on",
		"autoRecall":            "false",
		"autoRecallLimit":       "9",
		"autoRecallMaxChars":    "4096",
		"autoRecallMinScore":    "2.5",
		"reviewIntervalDays":    "0",
		"includeSystemInRecall": "no",
		"checkFileStaleness":    "0",
		"secretGuard":           "REDACT",
		"secretGuardPII":        "yes",
		"secretGuardAllowlist":  "rule-a, rule-b, rule-a, ",
		"similarityThreshold":   "0.75",
	}
	for k, v := range validUpdates {
		if err := ApplySettingValue(&s, k, v); err != nil {
			t.Fatalf("ApplySettingValue(%q, %q): %v", k, v, err)
		}
	}
	if !s.Enabled || s.AutoRecall || s.AutoRecallLimit != 9 || s.AutoRecallMaxChars != 4096 ||
		s.AutoRecallMinScore != 2.5 || s.ReviewIntervalDays != 0 || s.IncludeSystemInRecall ||
		s.CheckFileStaleness || s.SecretGuard != SecretGuardRedact || !s.SecretGuardPII ||
		!reflect.DeepEqual(s.SecretGuardAllowlist, []string{"rule-a", "rule-b"}) ||
		s.SimilarityThreshold != 0.75 {
		t.Fatalf("unexpected settings after apply: %+v", s)
	}
	if got, _ := GetSettingValue(s, "secretGuardAllowlist"); got != "rule-a,rule-b" {
		t.Fatalf("secretGuardAllowlist formatted = %q, want rule-a,rule-b", got)
	}

	invalidCases := []struct {
		key, val string
	}{
		{"enabled", "maybe"},
		{"autoRecallLimit", "0"},
		{"autoRecallLimit", "-1"},
		{"autoRecallLimit", "51"},
		{"autoRecallLimit", "abc"},
		{"autoRecallMaxChars", "0"},
		{"autoRecallMaxChars", "199"},
		{"autoRecallMaxChars", "32001"},
		{"autoRecallMinScore", "-0.1"},
		{"autoRecallMinScore", "100.1"},
		{"autoRecallMinScore", "NaN"},
		{"autoRecallMinScore", "Inf"},
		{"reviewIntervalDays", "-1"},
		{"reviewIntervalDays", "3651"},
		{"secretGuard", "ignore"},
		{"similarityThreshold", "0"},
		{"similarityThreshold", "0.05"},
		{"similarityThreshold", "-0.5"},
		{"similarityThreshold", "1.01"},
		{"similarityThreshold", "NaN"},
		{"unknownKey", "1"},
	}
	for _, tc := range invalidCases {
		if err := ApplySettingValue(&s, tc.key, tc.val); err == nil {
			t.Errorf("ApplySettingValue(%q, %q) expected error, got nil", tc.key, tc.val)
		}
	}

	if err := ApplySettingValue(&s, "secretGuardAllowlist", ""); err != nil {
		t.Fatalf("clearing allowlist failed: %v", err)
	}
	if s.SecretGuardAllowlist != nil {
		t.Fatalf("expected nil allowlist after clear, got %+v", s.SecretGuardAllowlist)
	}

	// Reset every key back to defaults.
	if err := ApplySettingValue(&s, "secretGuardAllowlist", "x,y"); err != nil {
		t.Fatalf("re-setting allowlist failed: %v", err)
	}
	for _, k := range keys {
		if err := ResetSettingValue(&s, k); err != nil {
			t.Fatalf("ResetSettingValue(%q): %v", k, err)
		}
	}
	if !reflect.DeepEqual(s, DefaultSettings()) {
		t.Fatalf("settings after reset = %+v, want %+v", s, DefaultSettings())
	}
	if err := ResetSettingValue(&s, "unknownKey"); err == nil {
		t.Errorf("expected error resetting unknown key")
	}

	// Guard: every key and default in settings.schema.json matches ConfigKeys() and DefaultSettings().
	schemaRaw, err := os.ReadFile(filepath.Join("..", "..", "settings.schema.json"))
	if err != nil {
		t.Fatalf("read settings.schema.json: %v", err)
	}
	var schema struct {
		Version  int    `json:"version"`
		Title    string `json:"title"`
		File     string `json:"file"`
		Settings []struct {
			Key     string `json:"key"`
			Type    string `json:"type"`
			Default any    `json:"default"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		t.Fatalf("unmarshal settings.schema.json: %v", err)
	}
	if schema.Version != 1 || schema.Title != "Memory" || schema.File != "memory.json" {
		t.Fatalf("unexpected schema header: %+v", schema)
	}
	gotKeys := make([]string, 0, len(schema.Settings))
	defs := DefaultSettings()
	for _, f := range schema.Settings {
		gotKeys = append(gotKeys, f.Key)
		if f.Key == "autoRecallMinScore" {
			if n, ok := f.Default.(float64); !ok || n != defs.AutoRecallMinScore {
				t.Fatalf("schema autoRecallMinScore default = %v, want %v", f.Default, defs.AutoRecallMinScore)
			}
		}
	}
	if !reflect.DeepEqual(gotKeys, keys) {
		t.Fatalf("schema keys = %v, want %v", gotKeys, keys)
	}
}

func TestSettingsClampingAndHardening(t *testing.T) {
	clearPathEnv(t)
	home := t.TempDir()
	t.Setenv("MICROPI_HOME", home)
	settingsPath := SettingsPath()
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}

	// Out-of-range values on disk clamp to schema bounds on LoadSettings.
	raw := `{
		"enabled": true,
		"autoRecallLimit": 999,
		"autoRecallMaxChars": 50,
		"autoRecallMinScore": 250,
		"reviewIntervalDays": 9999,
		"similarityThreshold": 0.02
	}`
	if err := os.WriteFile(settingsPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got := LoadSettings()
	if !got.Enabled || got.AutoRecallLimit != 50 || got.AutoRecallMaxChars != 200 ||
		got.AutoRecallMinScore != 100 || got.ReviewIntervalDays != 3650 || got.SimilarityThreshold != 0.1 {
		t.Fatalf("clamped LoadSettings = %+v", got)
	}

	// Upper clamping for autoRecallMaxChars and reset-to-default for SimilarityThreshold > 1.
	rawHigh := `{"autoRecallMaxChars": 999999, "similarityThreshold": 5.0}`
	if err := os.WriteFile(settingsPath, []byte(rawHigh), 0o600); err != nil {
		t.Fatal(err)
	}
	gotHigh := LoadSettings()
	if gotHigh.AutoRecallMaxChars != 32000 || gotHigh.SimilarityThreshold != DefaultSimilarityThreshold {
		t.Fatalf("upper-clamped LoadSettings = %+v", gotHigh)
	}

	// Oversized file (> 1 MiB) falls back to defaults.
	big := make([]byte, maxSettingsBytes+16)
	for i := range big {
		big[i] = ' '
	}
	if err := os.WriteFile(settingsPath, big, 0o600); err != nil {
		t.Fatal(err)
	}
	if ov := LoadSettings(); !reflect.DeepEqual(ov, DefaultSettings()) {
		t.Fatalf("oversized LoadSettings = %+v, want defaults", ov)
	}

	// Symlink target must be ignored on LoadSettings (defaults) and rejected on SaveSettings.
	if err := os.Remove(settingsPath); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"enabled": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, settingsPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if symLoaded := LoadSettings(); symLoaded.Enabled {
		t.Fatalf("LoadSettings followed symlink: %+v", symLoaded)
	}
	if err := SaveSettings(DefaultSettings()); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("SaveSettings on symlink = %v, want symlink error", err)
	}
}
