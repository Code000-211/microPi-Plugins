package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Code000-211/microPi-Plugins/extensions/memory/internal/memory"
)

const cliUsageText = `upi-memory — standalone human-authority CLI for microPi persistent memory

Global flags (accepted before or after subcommand):
  --json                 Emit machine-readable JSON on stdout (including errors)
  --cwd <dir>            Working directory override (default: current directory)

Setup & config:
  help, -h, --help       Show this help text
  status                 Show enabled state, scope, counts, DB/settings paths, and warnings
  enable, on             Enable persistent memory in memory.json
  disable, off           Disable persistent memory in memory.json
  config [get [key] | set <key> <value> | reset [key]]
                         Inspect, update, or reset memory.json settings

Review queue & curation:
  review                 List pending candidates with similarity and taint hints
  due                    List verified memories due for periodic review
  approve <id> [supersedes_id]
                         Approve a candidate (optionally superseding an existing memory)
  confirm <id> [--drop-missing]
                         Re-confirm a memory and refresh cited file hashes/commit
  diff <id>              Show working-tree git diff for a memory's cited files
  add [project|system] <kind> <subject> | <predicate> | <value> | [evidence]
  add [--scope project|system] --kind <kind> --subject <s> --predicate <p> --value <v>
      [--evidence <e>] [--file <path>]... [--supersedes <id>] [--review-days <n>]
                         Add a verified memory directly as human operator
  edit <id> <new value...>
  edit <id> --value <new value> [--reason <reason>]
                         Edit a memory's value in place
  reject <id> [reason...]
                         Reject a candidate and record a rejected-value tombstone
  retract <id> [reason...]
                         Retract a verified memory, tombstone it, and cascade staleness
  forget <id> [reason...]
                         Permanently delete a memory, its FTS entry, and orphaned evidence
  blocked, tombstones    List active rejected-value tombstones
  unblock <tombstone_id> [reason...]
                         Lift a rejected-value tombstone

Links & portability:
  link <from_id> <ruled_out_by|depends_on> <to_id>
                         Add a typed directed link between two memories
  unlink <from_id> <ruled_out_by|depends_on> <to_id>
                         Remove a typed directed link
  export [--format md|json] [--scope project|system] [--once] <path>
                         Export verified memories (auto-synced unless --once)
  exports [list | remove <id|path>]
                         List or unregister persistent auto-synced exports
  import <project|system> <path>
                         Import JSON or Markdown strictly as candidates for review

Inspection & maintenance:
  list [project|system] [verified|candidate|rejected|stale|superseded|retracted|all]
  list [--scope project|system] [--status <status>]
                         List memories by scope and status (default: both, verified)
  audit [limit]          Show the append-only mutation audit log (default limit: 20)
  rebuild                Rebuild the FTS5 index from verified SQLite rows`

var errDisabled = errors.New("persistent memory is disabled (run `upi-memory enable` or set MICROPI_MEMORY=on)")

type cliError struct {
	code    string
	msg     string
	details map[string]any
}

func (e *cliError) Error() string { return e.msg }

type jsonErrorEnvelope struct {
	OK      bool           `json:"ok"`
	Code    string         `json:"code"`
	Error   string         `json:"error"`
	Details map[string]any `json:"details,omitempty"`
}

type scopeCounts struct {
	Verified   int `json:"verified"`
	Pending    int `json:"pending"`
	Due        int `json:"due"`
	Tombstones int `json:"tombstones"`
}

type statusResponse struct {
	OK            bool         `json:"ok"`
	Enabled       bool         `json:"enabled"`
	Scope         string       `json:"scope"`
	DBPath        string       `json:"db_path"`
	SettingsPath  string       `json:"settings_path"`
	DualDBWarning string       `json:"dual_db_warning,omitempty"`
	Project       *scopeCounts `json:"project,omitempty"`
	System        *scopeCounts `json:"system,omitempty"`
	Tombstones    int          `json:"tombstones,omitempty"`
}

type reviewItem struct {
	Scope             string                  `json:"scope"`
	Memory            memory.Memory           `json:"memory"`
	SimilarVerified   []memory.SimilarMatch   `json:"similar_verified,omitempty"`
	SimilarTombstones []memory.SimilarMatch   `json:"similar_tombstones,omitempty"`
	CandidateTaints   []memory.CandidateTaint `json:"candidate_taints,omitempty"`
}

type scopedMemory struct {
	Scope  string        `json:"scope"`
	Memory memory.Memory `json:"memory"`
}

type scopedTombstone struct {
	Scope string `json:"scope"`
	memory.RejectedValue
}

type scopedExport struct {
	Scope string `json:"scope"`
	memory.ExportCopy
}

type scopedAudit struct {
	Scope string `json:"scope"`
	memory.AuditEntry
}

type cliSession struct {
	ctx         context.Context
	cwd         string
	jsonMode    bool
	stdout      io.Writer
	stderr      io.Writer
	store       *memory.Store
	paths       memory.ResolvedPaths
	dualWarning string
}

func (s *cliSession) close() {
	if s.store != nil {
		_ = s.store.Close()
		s.store = nil
	}
}

func (s *cliSession) openStore() error {
	if s.store != nil {
		return nil
	}
	st, paths, dualWarning, err := memory.OpenResolved()
	if err != nil {
		return err
	}
	s.store = st
	s.paths = paths
	s.dualWarning = dualWarning
	return nil
}

func (s *cliSession) projectHandle() (*memory.ScopedHandle, error) {
	if err := s.openStore(); err != nil {
		return nil, err
	}
	return s.store.ForCWD(s.cwd)
}

func (s *cliSession) systemHandle() (*memory.ScopedHandle, error) {
	if err := s.openStore(); err != nil {
		return nil, err
	}
	return s.store.System(), nil
}

func (s *cliSession) handleForID(id string) (*memory.ScopedHandle, string, error) {
	ph, err := s.projectHandle()
	if err != nil {
		return nil, "", err
	}
	if _, err := ph.Get(s.ctx, id); err == nil {
		return ph, "project", nil
	} else if !errors.Is(err, memory.ErrNotFound) {
		return nil, "", err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return nil, "", err
	}
	if _, err := sh.Get(s.ctx, id); err == nil {
		return sh, "system", nil
	} else if !errors.Is(err, memory.ErrNotFound) {
		return nil, "", err
	}
	return nil, "", fmt.Errorf("%w: %s", memory.ErrNotFound, id)
}

func (s *cliSession) writeJSON(v any) error {
	enc := json.NewEncoder(s.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func run(ctx context.Context, defaultCWD string, rawArgs []string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	jsonMode, cwdOverride, args, parseErr := extractGlobalFlags(rawArgs)
	if parseErr != nil {
		emitError(stdout, stderr, jsonMode, parseErr)
		return 1
	}

	cwd := strings.TrimSpace(cwdOverride)
	if cwd == "" {
		cwd = strings.TrimSpace(defaultCWD)
	}
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			emitError(stdout, stderr, jsonMode, fmt.Errorf("resolve working directory: %w", err))
			return 1
		}
		cwd = wd
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}

	s := &cliSession{
		ctx:      ctx,
		cwd:      cwd,
		jsonMode: jsonMode,
		stdout:   stdout,
		stderr:   stderr,
	}
	defer s.close()

	if err := s.dispatch(args); err != nil {
		emitError(stdout, stderr, jsonMode, err)
		return 1
	}
	return 0
}

func extractGlobalFlags(rawArgs []string) (jsonMode bool, cwdOverride string, rest []string, err error) {
	// Pre-scan for --json (before any -- terminator) so flag-parsing errors
	// also emit valid JSON when --json appears after an invalid flag.
	for _, a := range rawArgs {
		if a == "--" {
			break
		}
		if a == "--json" {
			jsonMode = true
			break
		}
	}

	rest = make([]string, 0, len(rawArgs))
	afterDashDash := false
	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		if afterDashDash {
			rest = append(rest, a)
			continue
		}
		if a == "--" {
			afterDashDash = true
			rest = append(rest, a)
			continue
		}
		switch {
		case a == "--json":
			jsonMode = true
		case a == "--cwd":
			if i+1 >= len(rawArgs) {
				return jsonMode, "", nil, &cliError{code: "invalid_input", msg: "missing value for --cwd"}
			}
			i++
			cwdOverride = rawArgs[i]
			if strings.TrimSpace(cwdOverride) == "" {
				return jsonMode, "", nil, &cliError{code: "invalid_input", msg: "--cwd cannot be empty"}
			}
		case strings.HasPrefix(a, "--cwd="):
			cwdOverride = strings.TrimPrefix(a, "--cwd=")
			if strings.TrimSpace(cwdOverride) == "" {
				return jsonMode, "", nil, &cliError{code: "invalid_input", msg: "--cwd cannot be empty"}
			}
		default:
			rest = append(rest, a)
		}
	}
	return jsonMode, cwdOverride, rest, nil
}

func classifyError(err error) jsonErrorEnvelope {
	env := jsonErrorEnvelope{OK: false, Code: "error", Error: err.Error()}
	var ce *cliError
	if errors.As(err, &ce) {
		env.Code = ce.code
		env.Error = ce.msg
		env.Details = ce.details
		return env
	}
	var se *memory.SecretDetectedError
	if errors.As(err, &se) {
		env.Code = "secret_detected"
		env.Error = se.Error()
		details := map[string]any{}
		if len(se.RuleIDs) > 0 {
			details["rule_ids"] = se.RuleIDs
		} else {
			details["rule_ids"] = []string{}
		}
		if len(se.Fields) > 0 {
			details["fields"] = se.Fields
		} else {
			details["fields"] = []string{}
		}
		env.Details = details
		return env
	}
	var mce *memory.MissingCitedFilesError
	if errors.As(err, &mce) {
		env.Code = "missing_cited_files"
		env.Error = mce.Error()
		paths := mce.Paths
		if paths == nil {
			paths = []string{}
		}
		env.Details = map[string]any{"paths": paths}
		return env
	}
	switch {
	case errors.Is(err, errDisabled):
		env.Code = "disabled"
	case errors.Is(err, memory.ErrSecretDetected):
		env.Code = "secret_detected"
	case errors.Is(err, memory.ErrMissingCitedFiles):
		env.Code = "missing_cited_files"
	case errors.Is(err, memory.ErrTombstoned):
		env.Code = "tombstoned"
	case errors.Is(err, memory.ErrNotFound):
		env.Code = "not_found"
	case errors.Is(err, memory.ErrInvalidInput):
		env.Code = "invalid_input"
	case errors.Is(err, memory.ErrUnauthorizedActor):
		env.Code = "unauthorized_actor"
	case errors.Is(err, memory.ErrSelfCapture):
		env.Code = "self_capture"
	case errors.Is(err, memory.ErrAuditFailed):
		env.Code = "audit_failed"
	}
	return env
}

func emitError(stdout, stderr io.Writer, jsonMode bool, err error) {
	env := classifyError(err)
	if jsonMode {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(env)
		return
	}
	_, _ = fmt.Fprintf(stderr, "error: %s\n", env.Error)
}

func (s *cliSession) dispatch(args []string) error {
	if len(args) == 0 {
		return s.cmdStatus()
	}
	cmd := strings.ToLower(args[0])
	rest := args[1:]

	switch cmd {
	case "help", "-h", "--help":
		return s.cmdHelp()
	case "status":
		if len(rest) > 0 {
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unexpected argument %q for status", rest[0])}
		}
		return s.cmdStatus()
	case "enable", "on":
		if len(rest) > 0 {
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unexpected argument %q for enable", rest[0])}
		}
		return s.cmdSetEnabled(true)
	case "disable", "off":
		if len(rest) > 0 {
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unexpected argument %q for disable", rest[0])}
		}
		return s.cmdSetEnabled(false)
	case "config":
		return s.cmdConfig(rest)
	}

	if !memory.IsEnabled() {
		return errDisabled
	}

	switch cmd {
	case "review":
		return s.cmdReview(rest)
	case "due":
		return s.cmdDue(rest)
	case "approve":
		return s.cmdApprove(rest)
	case "confirm":
		return s.cmdConfirm(rest)
	case "diff":
		return s.cmdDiff(rest)
	case "add":
		return s.cmdAdd(rest)
	case "edit":
		return s.cmdEdit(rest)
	case "reject":
		return s.cmdReject(rest)
	case "retract":
		return s.cmdRetract(rest)
	case "forget":
		return s.cmdForget(rest)
	case "blocked", "tombstones":
		return s.cmdBlocked(rest)
	case "unblock":
		return s.cmdUnblock(rest)
	case "link":
		return s.cmdLink(rest, true)
	case "unlink":
		return s.cmdLink(rest, false)
	case "export":
		return s.cmdExport(rest)
	case "exports":
		return s.cmdExports(rest)
	case "import":
		return s.cmdImport(rest)
	case "list":
		return s.cmdList(rest)
	case "audit":
		return s.cmdAudit(rest)
	case "rebuild":
		return s.cmdRebuild(rest)
	default:
		return &cliError{
			code: "unknown_command",
			msg:  fmt.Sprintf("unknown command %q (run `upi-memory help` for usage)", cmd),
		}
	}
}

func (s *cliSession) cmdHelp() error {
	if s.jsonMode {
		return s.writeJSON(map[string]any{
			"ok":    true,
			"usage": cliUsageText,
			"commands": []string{
				"help", "status", "enable", "disable", "config",
				"review", "due", "approve", "confirm", "diff",
				"add", "edit", "reject", "retract", "forget",
				"blocked", "unblock", "link", "unlink",
				"export", "exports", "import", "list", "audit", "rebuild",
			},
		})
	}
	_, err := fmt.Fprintln(s.stdout, cliUsageText)
	return err
}

func (s *cliSession) cmdSetEnabled(enabled bool) error {
	if err := memory.SaveEnabled(enabled); err != nil {
		return err
	}
	settingsPath := memory.SettingsPath()
	if s.jsonMode {
		return s.writeJSON(map[string]any{
			"ok":            true,
			"enabled":       enabled,
			"settings_path": settingsPath,
		})
	}
	if enabled {
		_, err := fmt.Fprintf(s.stdout, "Persistent memory enabled (saved to %s).\n", settingsPath)
		return err
	}
	_, err := fmt.Fprintf(s.stdout, "Persistent memory disabled (saved to %s).\n", settingsPath)
	return err
}

func (s *cliSession) cmdStatus() error {
	enabled := memory.IsEnabled()
	scope := memory.ScopeForCWD(s.cwd)
	paths := memory.ResolvePaths()

	if !enabled {
		dualWarning := detectDualDBReadOnly(paths)
		resp := statusResponse{
			OK:            true,
			Enabled:       false,
			Scope:         scope,
			DBPath:        paths.DBPath,
			SettingsPath:  paths.SettingsPath,
			DualDBWarning: dualWarning,
		}
		if s.jsonMode {
			return s.writeJSON(resp)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Memory: disabled (opt-in)\n")
		fmt.Fprintf(&b, "Scope: %s (+ system)\n", scope)
		fmt.Fprintf(&b, "DB: %s\n", paths.DBPath)
		fmt.Fprintf(&b, "Settings: %s\n", paths.SettingsPath)
		if dualWarning != "" {
			fmt.Fprintf(&b, "Warning: %s\n", dualWarning)
		}
		_, err := io.WriteString(s.stdout, b.String())
		return err
	}

	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	pCounts, err := collectScopeCounts(s.ctx, ph)
	if err != nil {
		return err
	}
	sCounts, err := collectScopeCounts(s.ctx, sh)
	if err != nil {
		return err
	}
	resp := statusResponse{
		OK:            true,
		Enabled:       true,
		Scope:         ph.ScopeKey(),
		DBPath:        s.paths.DBPath,
		SettingsPath:  s.paths.SettingsPath,
		DualDBWarning: s.dualWarning,
		Project:       &pCounts,
		System:        &sCounts,
		Tombstones:    pCounts.Tombstones + sCounts.Tombstones,
	}
	if s.jsonMode {
		return s.writeJSON(resp)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Memory: enabled\n")
	fmt.Fprintf(&b, "Scope: %s (+ system)\n", ph.ScopeKey())
	fmt.Fprintf(&b, "Project: verified=%d pending=%d due=%d tombstones=%d\n", pCounts.Verified, pCounts.Pending, pCounts.Due, pCounts.Tombstones)
	fmt.Fprintf(&b, "System:  verified=%d pending=%d due=%d tombstones=%d\n", sCounts.Verified, sCounts.Pending, sCounts.Due, sCounts.Tombstones)
	fmt.Fprintf(&b, "DB: %s\n", s.paths.DBPath)
	fmt.Fprintf(&b, "Settings: %s\n", s.paths.SettingsPath)
	if s.dualWarning != "" {
		fmt.Fprintf(&b, "Warning: %s\n", s.dualWarning)
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func detectDualDBReadOnly(paths memory.ResolvedPaths) string {
	if paths.LegacyDBPath == "" || filepath.Clean(paths.LegacyDBPath) == filepath.Clean(paths.DBPath) {
		return ""
	}
	if _, err := os.Stat(paths.LegacyDBPath); err != nil {
		return ""
	}
	if _, err := os.Stat(paths.DBPath); err != nil {
		return ""
	}
	return fmt.Sprintf("duplicate memory DB detected at %s (using canonical %s)", paths.LegacyDBPath, paths.DBPath)
}

func collectScopeCounts(ctx context.Context, h *memory.ScopedHandle) (scopeCounts, error) {
	v, err := h.List(ctx, memory.StatusVerified)
	if err != nil {
		return scopeCounts{}, err
	}
	c, err := h.List(ctx, memory.StatusCandidate)
	if err != nil {
		return scopeCounts{}, err
	}
	d, err := h.ListDueForReview(ctx)
	if err != nil {
		return scopeCounts{}, err
	}
	t, err := h.Tombstones(ctx)
	if err != nil {
		return scopeCounts{}, err
	}
	return scopeCounts{
		Verified:   len(v),
		Pending:    len(c),
		Due:        len(d),
		Tombstones: len(t),
	}, nil
}

func (s *cliSession) cmdConfig(args []string) error {
	settingsPath := memory.SettingsPath()
	action := "get"
	if len(args) > 0 {
		action = strings.ToLower(args[0])
	}

	switch action {
	case "get":
		settings := memory.LoadSettings()
		if len(args) <= 1 {
			if s.jsonMode {
				return s.writeJSON(map[string]any{
					"ok":            true,
					"settings_path": settingsPath,
					"settings":      settings,
				})
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Settings: %s\n", settingsPath)
			for _, k := range memory.ConfigKeys() {
				val, _ := memory.GetSettingValue(settings, k)
				fmt.Fprintf(&b, "%s = %s\n", k, val)
			}
			_, err := io.WriteString(s.stdout, b.String())
			return err
		}
		if len(args) > 2 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory config get [key]"}
		}
		key := args[1]
		val, ok := memory.GetSettingValue(settings, key)
		if !ok {
			return fmt.Errorf("%w: unknown memory setting %q (valid: %s)", memory.ErrInvalidInput, key, strings.Join(memory.ConfigKeys(), ", "))
		}
		if s.jsonMode {
			return s.writeJSON(map[string]any{
				"ok":            true,
				"key":           key,
				"value":         val,
				"settings_path": settingsPath,
			})
		}
		_, err := fmt.Fprintln(s.stdout, val)
		return err

	case "set":
		if len(args) < 3 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory config set <key> <value>"}
		}
		key := args[1]
		rawVal := strings.Join(args[2:], " ")
		settings := memory.LoadSettings()
		if err := memory.ApplySettingValue(&settings, key, rawVal); err != nil {
			return fmt.Errorf("%w: %v", memory.ErrInvalidInput, err)
		}
		if err := memory.SaveSettings(settings); err != nil {
			return err
		}
		formatted, _ := memory.GetSettingValue(settings, key)
		if s.jsonMode {
			return s.writeJSON(map[string]any{
				"ok":            true,
				"key":           key,
				"value":         formatted,
				"settings_path": settingsPath,
			})
		}
		_, err := fmt.Fprintf(s.stdout, "Set %s = %s\n", key, formatted)
		return err

	case "reset":
		if len(args) > 2 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory config reset [key]"}
		}
		if len(args) == 1 {
			defs := memory.DefaultSettings()
			if err := memory.SaveSettings(defs); err != nil {
				return err
			}
			if s.jsonMode {
				return s.writeJSON(map[string]any{
					"ok":            true,
					"settings_path": settingsPath,
					"settings":      defs,
				})
			}
			_, err := fmt.Fprintf(s.stdout, "Reset all memory settings to defaults (%s).\n", settingsPath)
			return err
		}
		key := args[1]
		settings := memory.LoadSettings()
		if err := memory.ResetSettingValue(&settings, key); err != nil {
			return fmt.Errorf("%w: %v", memory.ErrInvalidInput, err)
		}
		if err := memory.SaveSettings(settings); err != nil {
			return err
		}
		formatted, _ := memory.GetSettingValue(settings, key)
		if s.jsonMode {
			return s.writeJSON(map[string]any{
				"ok":            true,
				"key":           key,
				"value":         formatted,
				"settings_path": settingsPath,
			})
		}
		_, err := fmt.Fprintf(s.stdout, "Reset %s = %s\n", key, formatted)
		return err

	default:
		return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown config action %q (usage: upi-memory config [get [key] | set <key> <value> | reset [key]])", action)}
	}
}

func (s *cliSession) cmdReview(args []string) error {
	if len(args) > 0 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory review"}
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	settings := memory.LoadSettings()
	pc, err := ph.List(s.ctx, memory.StatusCandidate)
	if err != nil {
		return err
	}
	sc, err := sh.List(s.ctx, memory.StatusCandidate)
	if err != nil {
		return err
	}
	cands := slices.Concat(pc, sc)
	items := make([]reviewItem, 0, len(cands))
	for _, m := range cands {
		scopeTag := "project"
		ch := ph
		if m.ScopeKey == memory.ScopeSystem {
			scopeTag = "system"
			ch = sh
		}
		item := reviewItem{Scope: scopeTag, Memory: m}
		simV, simT, simErr := ch.FindSimilarForMemory(s.ctx, m.ID, settings.IncludeSystemInRecall, settings.SimilarityThreshold)
		if simErr != nil {
			return simErr
		}
		item.SimilarVerified = simV
		item.SimilarTombstones = simT
		taints, taintErr := ch.CandidateTaints(s.ctx, m.ID)
		if taintErr != nil {
			return taintErr
		}
		item.CandidateTaints = taints
		items = append(items, item)
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "candidates": items})
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(s.stdout, "No pending memory candidates to review.")
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Pending memory candidates (%d):\n", len(items))
	for _, it := range items {
		m := it.Memory
		fmt.Fprintf(&b, "- %s [%s|%s] %s (%s): %s\n", m.ID, it.Scope, m.Kind, m.Subject, m.Predicate, m.Value)
		for _, sv := range it.SimilarVerified {
			fmt.Fprintf(&b, "  similar verified: %s (%.2f)\n", sv.ID, sv.Score)
		}
		for _, st := range it.SimilarTombstones {
			fmt.Fprintf(&b, "  similar tombstone: %s (%.2f)\n", st.ID, st.Score)
		}
		for _, t := range it.CandidateTaints {
			fmt.Fprintf(&b, "  taint: %s\n", t.Reason)
		}
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdDue(args []string) error {
	if len(args) > 0 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory due"}
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	pd, err := ph.ListDueForReview(s.ctx)
	if err != nil {
		return err
	}
	sd, err := sh.ListDueForReview(s.ctx)
	if err != nil {
		return err
	}
	items := make([]scopedMemory, 0, len(pd)+len(sd))
	for _, m := range pd {
		items = append(items, scopedMemory{Scope: "project", Memory: m})
	}
	for _, m := range sd {
		items = append(items, scopedMemory{Scope: "system", Memory: m})
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "due": items})
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(s.stdout, "No verified memories are currently due for periodic review.")
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Memories due for periodic review (%d):\n", len(items))
	for _, it := range items {
		m := it.Memory
		fmt.Fprintf(&b, "- %s [%s|%s] %s (%s): %s\n", m.ID, it.Scope, m.Kind, m.Subject, m.Predicate, m.Value)
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdApprove(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory approve <id> [supersedes_id]"}
	}
	id := args[0]
	supersedes := ""
	if len(args) == 2 {
		supersedes = args[1]
	}
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	m, err := targetH.Approve(s.ctx, memory.ActorHuman, id, supersedes)
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "scope": scope, "memory": m})
	}
	_, err = fmt.Fprintf(s.stdout, "Approved %s (%s: %s).\n", m.ID, m.Subject, m.Value)
	return err
}

func (s *cliSession) cmdConfirm(args []string) error {
	var (
		id          string
		dropMissing bool
	)
	for _, a := range args {
		switch a {
		case "--drop-missing":
			dropMissing = true
		default:
			if strings.HasPrefix(a, "-") || id != "" {
				return &cliError{code: "invalid_input", msg: "usage: upi-memory confirm <id> [--drop-missing]"}
			}
			id = a
		}
	}
	if id == "" {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory confirm <id> [--drop-missing]"}
	}
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	opts := memory.ConfirmOptions{DropMissing: dropMissing}
	if scope != "system" {
		opts.RepoRoot = s.cwd
	}
	m, err := targetH.ConfirmReviewedWithOptions(s.ctx, memory.ActorHuman, id, opts)
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "scope": scope, "memory": m})
	}
	_, err = fmt.Fprintf(s.stdout, "Confirmed %s (%s: %s) still valid.\n", m.ID, m.Subject, m.Value)
	return err
}

func (s *cliSession) cmdDiff(args []string) error {
	if len(args) != 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory diff <id>"}
	}
	id := args[0]
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	diff, err := targetH.DiffMemory(s.ctx, id, s.cwd)
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "id": id, "scope": scope, "diff": diff})
	}
	if strings.TrimSpace(diff) == "" {
		_, err := fmt.Fprintln(s.stdout, "No changes since recorded commit.")
		return err
	}
	if !strings.HasSuffix(diff, "\n") {
		diff += "\n"
	}
	_, err = io.WriteString(s.stdout, diff)
	return err
}

func (s *cliSession) cmdAdd(args []string) error {
	if len(args) == 0 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory add [project|system] <kind> <subject> | <predicate> | <value> | [evidence] (or use --kind/--subject/--predicate/--value)"}
	}
	scope := "project"
	var (
		kindStr    string
		subject    string
		predicate  string
		value      string
		evidence   string
		supersedes string
		reviewDays int
		files      []string
		usedFlags  bool
		positional []string
	)
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			afterDashDash = true
			continue
		}
		switch {
		case a == "--scope":
			val, next, err := takeFlagValue(args, i, "--scope")
			if err != nil {
				return err
			}
			i = next
			scope = strings.ToLower(strings.TrimSpace(val))
			usedFlags = true
		case strings.HasPrefix(a, "--scope="):
			scope = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--scope=")))
			usedFlags = true
		case a == "--kind":
			val, next, err := takeFlagValue(args, i, "--kind")
			if err != nil {
				return err
			}
			i = next
			kindStr = strings.ToLower(strings.TrimSpace(val))
			usedFlags = true
		case strings.HasPrefix(a, "--kind="):
			kindStr = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--kind=")))
			usedFlags = true
		case a == "--subject":
			val, next, err := takeFlagValue(args, i, "--subject")
			if err != nil {
				return err
			}
			i = next
			subject = val
			usedFlags = true
		case strings.HasPrefix(a, "--subject="):
			subject = strings.TrimPrefix(a, "--subject=")
			usedFlags = true
		case a == "--predicate":
			val, next, err := takeFlagValue(args, i, "--predicate")
			if err != nil {
				return err
			}
			i = next
			predicate = val
			usedFlags = true
		case strings.HasPrefix(a, "--predicate="):
			predicate = strings.TrimPrefix(a, "--predicate=")
			usedFlags = true
		case a == "--value":
			val, next, err := takeFlagValue(args, i, "--value")
			if err != nil {
				return err
			}
			i = next
			value = val
			usedFlags = true
		case strings.HasPrefix(a, "--value="):
			value = strings.TrimPrefix(a, "--value=")
			usedFlags = true
		case a == "--evidence":
			val, next, err := takeFlagValue(args, i, "--evidence")
			if err != nil {
				return err
			}
			i = next
			evidence = val
			usedFlags = true
		case strings.HasPrefix(a, "--evidence="):
			evidence = strings.TrimPrefix(a, "--evidence=")
			usedFlags = true
		case a == "--file":
			val, next, err := takeFlagValue(args, i, "--file")
			if err != nil {
				return err
			}
			i = next
			files = append(files, val)
		case strings.HasPrefix(a, "--file="):
			files = append(files, strings.TrimPrefix(a, "--file="))
		case a == "--supersedes":
			val, next, err := takeFlagValue(args, i, "--supersedes")
			if err != nil {
				return err
			}
			i = next
			supersedes = strings.TrimSpace(val)
			usedFlags = true
		case strings.HasPrefix(a, "--supersedes="):
			supersedes = strings.TrimSpace(strings.TrimPrefix(a, "--supersedes="))
			usedFlags = true
		case a == "--review-days":
			val, next, err := takeFlagValue(args, i, "--review-days")
			if err != nil {
				return err
			}
			i = next
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n <= 0 {
				return fmt.Errorf("%w: --review-days must be a positive integer", memory.ErrInvalidInput)
			}
			reviewDays = n
			usedFlags = true
		case strings.HasPrefix(a, "--review-days="):
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(a, "--review-days=")))
			if err != nil || n <= 0 {
				return fmt.Errorf("%w: --review-days must be a positive integer", memory.ErrInvalidInput)
			}
			reviewDays = n
			usedFlags = true
		case strings.HasPrefix(a, "-"):
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown flag %q for add", a)}
		default:
			positional = append(positional, a)
		}
	}

	if usedFlags {
		if len(positional) > 0 {
			return &cliError{code: "invalid_input", msg: "cannot mix positional arguments with add flags"}
		}
	} else {
		if len(positional) == 0 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory add [project|system] <kind> <subject> | <predicate> | <value> | [evidence]"}
		}
		if first := strings.ToLower(strings.TrimSpace(positional[0])); first == "project" || first == "system" {
			scope = first
			positional = positional[1:]
		}
		if len(positional) < 2 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory add [project|system] <kind> <subject> | <predicate> | <value> | [evidence]"}
		}
		kindStr = strings.ToLower(strings.TrimSpace(positional[0]))
		joined := strings.Join(positional[1:], " ")
		parts := strings.Split(joined, "|")
		if len(parts) < 3 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory add [project|system] <kind> <subject> | <predicate> | <value> | [evidence]"}
		}
		subject = strings.TrimSpace(parts[0])
		predicate = strings.TrimSpace(parts[1])
		value = strings.TrimSpace(parts[2])
		if len(parts) >= 4 && strings.TrimSpace(parts[3]) != "" {
			evidence = strings.TrimSpace(strings.Join(parts[3:], "|"))
		}
	}

	if scope != "project" && scope != "system" {
		return fmt.Errorf("%w: invalid scope %q (expected project or system)", memory.ErrInvalidInput, scope)
	}
	if strings.TrimSpace(evidence) == "" {
		evidence = value
	}
	if len(files) > 0 && scope == "system" {
		return fmt.Errorf("%w: --file is only supported for project-scoped memories", memory.ErrInvalidInput)
	}

	var (
		filePaths  []string
		fileHashes map[string]string
		gitCommit  string
	)
	if scope == "project" {
		gitCommit = memory.GitHeadCommit(s.ctx, s.cwd)
		if len(files) > 0 {
			fileHashes = make(map[string]string, len(files))
			filePaths = make([]string, 0, len(files))
			seen := make(map[string]bool, len(files))
			for _, raw := range files {
				rel := strings.TrimSpace(raw)
				full, ok := memory.ContainPathInRoot(s.cwd, rel)
				if !ok {
					return fmt.Errorf("%w: cited file path %q escapes or is outside %s", memory.ErrInvalidInput, rel, s.cwd)
				}
				digest, err := memory.HashFile(full)
				if err != nil {
					return fmt.Errorf("%w: hash cited file %q: %v", memory.ErrInvalidInput, rel, err)
				}
				normRel := filepath.ToSlash(filepath.Clean(rel))
				if !seen[normRel] {
					seen[normRel] = true
					filePaths = append(filePaths, normRel)
				}
				fileHashes[normRel] = digest
			}
		}
	}

	var (
		targetH *memory.ScopedHandle
		err     error
	)
	if scope == "system" {
		targetH, err = s.systemHandle()
	} else {
		targetH, err = s.projectHandle()
	}
	if err != nil {
		return err
	}

	res, err := targetH.AddHuman(s.ctx, memory.ProposalInput{
		Kind:               memory.Kind(kindStr),
		Subject:            subject,
		Predicate:          predicate,
		Value:              value,
		SourceKind:         memory.SourceManual,
		EvidenceBody:       evidence,
		FilePaths:          filePaths,
		FileHashes:         fileHashes,
		GitCommit:          gitCommit,
		SupersedesID:       supersedes,
		ReviewIntervalDays: reviewDays,
	})
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{
			"ok":           true,
			"scope":        scope,
			"memory":       res.Memory,
			"evidence":     res.Evidence,
			"conflict_ids": res.ConflictIDs,
		})
	}
	_, err = fmt.Fprintf(s.stdout, "Added verified memory %s (%s).\n", res.Memory.ID, scope)
	return err
}

func (s *cliSession) cmdEdit(args []string) error {
	var (
		id         string
		value      string
		valueSet   bool
		reason     string
		usedFlags  bool
		positional []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--value":
			val, next, err := takeFlagValue(args, i, "--value")
			if err != nil {
				return err
			}
			i = next
			value = val
			valueSet = true
			usedFlags = true
		case strings.HasPrefix(a, "--value="):
			value = strings.TrimPrefix(a, "--value=")
			valueSet = true
			usedFlags = true
		case a == "--reason":
			val, next, err := takeFlagValue(args, i, "--reason")
			if err != nil {
				return err
			}
			i = next
			reason = val
			usedFlags = true
		case strings.HasPrefix(a, "--reason="):
			reason = strings.TrimPrefix(a, "--reason=")
			usedFlags = true
		case strings.HasPrefix(a, "-"):
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown flag %q for edit", a)}
		default:
			positional = append(positional, a)
		}
	}

	if usedFlags {
		if len(positional) != 1 || !valueSet {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory edit <id> --value <new value> [--reason <reason>]"}
		}
		id = positional[0]
	} else {
		if len(positional) < 2 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory edit <id> <new value...>"}
		}
		id = positional[0]
		value = strings.Join(positional[1:], " ")
	}
	if strings.TrimSpace(reason) == "" {
		reason = "human edit via upi-memory edit"
	}

	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	m, err := targetH.Edit(s.ctx, memory.ActorHuman, id, value, reason)
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "scope": scope, "memory": m})
	}
	_, err = fmt.Fprintf(s.stdout, "Updated %s (%s: %s).\n", m.ID, m.Subject, m.Value)
	return err
}

func (s *cliSession) cmdReject(args []string) error {
	if len(args) < 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory reject <id> [reason...]"}
	}
	id := args[0]
	reason := strings.Join(args[1:], " ")
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	if err := targetH.Reject(s.ctx, memory.ActorHuman, id, reason); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "id": id, "scope": scope, "status": string(memory.StatusRejected)})
	}
	_, err = fmt.Fprintf(s.stdout, "Rejected %s and recorded a rejected-value tombstone.\n", id)
	return err
}

func (s *cliSession) cmdRetract(args []string) error {
	if len(args) < 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory retract <id> [reason...]"}
	}
	id := args[0]
	reason := strings.Join(args[1:], " ")
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	if err := targetH.Retract(s.ctx, memory.ActorHuman, id, reason); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "id": id, "scope": scope, "status": string(memory.StatusRetracted)})
	}
	_, err = fmt.Fprintf(s.stdout, "Retracted %s and recorded a rejected-value tombstone.\n", id)
	return err
}

func (s *cliSession) cmdForget(args []string) error {
	if len(args) < 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory forget <id> [reason...]"}
	}
	id := args[0]
	reason := strings.Join(args[1:], " ")
	targetH, scope, err := s.handleForID(id)
	if err != nil {
		return err
	}
	if err := targetH.ForgetMemory(s.ctx, memory.ActorHuman, id, reason); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "id": id, "scope": scope, "deleted": true})
	}
	_, err = fmt.Fprintf(s.stdout, "Deleted %s and cascaded removal to index and exports.\n", id)
	return err
}

func (s *cliSession) cmdBlocked(args []string) error {
	if len(args) > 0 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory blocked"}
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	pt, err := ph.Tombstones(s.ctx)
	if err != nil {
		return err
	}
	st, err := sh.Tombstones(s.ctx)
	if err != nil {
		return err
	}
	items := make([]scopedTombstone, 0, len(pt)+len(st))
	for _, t := range pt {
		items = append(items, scopedTombstone{Scope: "project", RejectedValue: t})
	}
	for _, t := range st {
		items = append(items, scopedTombstone{Scope: "system", RejectedValue: t})
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "tombstones": items})
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(s.stdout, "No active rejected-value tombstones.")
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Rejected-value tombstones (%d):\n", len(items))
	for _, it := range items {
		line := fmt.Sprintf("- %s [%s] %s = %s", it.ID, it.Scope, it.CanonicalKey, it.NormalizedValue)
		if strings.TrimSpace(it.Reason) != "" {
			line += " (" + it.Reason + ")"
		}
		b.WriteString(line + "\n")
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdUnblock(args []string) error {
	if len(args) < 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory unblock <tombstone_id> [reason...]"}
	}
	id := args[0]
	reason := strings.Join(args[1:], " ")
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	liftedScope := ""
	if err := ph.LiftTombstone(s.ctx, memory.ActorHuman, id, reason); err == nil {
		liftedScope = "project"
	} else if !errors.Is(err, memory.ErrNotFound) {
		return err
	} else if err := sh.LiftTombstone(s.ctx, memory.ActorHuman, id, reason); err == nil {
		liftedScope = "system"
	} else {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "id": id, "scope": liftedScope, "unblocked": true})
	}
	_, err = fmt.Fprintf(s.stdout, "Lifted tombstone %s (%s).\n", id, liftedScope)
	return err
}

func (s *cliSession) cmdLink(args []string, add bool) error {
	verb := "unlink"
	if add {
		verb = "link"
	}
	if len(args) != 3 {
		return &cliError{code: "invalid_input", msg: fmt.Sprintf("usage: upi-memory %s <from_id> <ruled_out_by|depends_on> <to_id>", verb)}
	}
	fromID := args[0]
	rel := memory.LinkType(strings.ToLower(args[1]))
	toID := args[2]
	if !rel.Valid() {
		return fmt.Errorf("%w: invalid link type %q (expected ruled_out_by or depends_on)", memory.ErrInvalidInput, args[1])
	}
	targetH, scope, err := s.handleForID(fromID)
	if err != nil {
		return err
	}
	if add {
		link, err := targetH.AddLink(s.ctx, memory.ActorHuman, fromID, rel, toID)
		if err != nil {
			return err
		}
		if s.jsonMode {
			return s.writeJSON(map[string]any{"ok": true, "scope": scope, "link": link})
		}
		_, err = fmt.Fprintf(s.stdout, "Linked %s --%s--> %s.\n", link.FromID, link.RelType, link.ToID)
		return err
	}
	if err := targetH.RemoveLink(s.ctx, memory.ActorHuman, fromID, rel, toID); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{
			"ok":       true,
			"scope":    scope,
			"from_id":  fromID,
			"rel_type": string(rel),
			"to_id":    toID,
			"removed":  true,
		})
	}
	_, err = fmt.Fprintf(s.stdout, "Removed link %s --%s--> %s.\n", fromID, rel, toID)
	return err
}

func (s *cliSession) cmdExport(args []string) error {
	scope := "project"
	var (
		format     memory.ExportFormat
		formatSet  bool
		once       bool
		targetPath string
		hasPath    bool
	)
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--once":
			once = true
		case tok == "--format":
			val, next, err := takeFlagValue(args, i, "--format")
			if err != nil {
				return err
			}
			i = next
			format = memory.ExportFormat(strings.ToLower(strings.TrimSpace(val)))
			formatSet = true
		case strings.HasPrefix(tok, "--format="):
			format = memory.ExportFormat(strings.ToLower(strings.TrimSpace(strings.TrimPrefix(tok, "--format="))))
			formatSet = true
		case tok == "--scope":
			val, next, err := takeFlagValue(args, i, "--scope")
			if err != nil {
				return err
			}
			i = next
			scope = strings.ToLower(strings.TrimSpace(val))
		case strings.HasPrefix(tok, "--scope="):
			scope = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(tok, "--scope=")))
		case strings.HasPrefix(tok, "-"):
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown flag %q for export", tok)}
		default:
			if hasPath {
				return &cliError{code: "invalid_input", msg: fmt.Sprintf("unexpected extra argument %q for export", tok)}
			}
			if strings.TrimSpace(tok) == "" {
				return &cliError{code: "invalid_input", msg: "export target path cannot be empty"}
			}
			targetPath = tok
			hasPath = true
		}
	}
	if !hasPath {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory export [--format md|json] [--scope project|system] [--once] <path>"}
	}
	if scope != "project" && scope != "system" {
		return fmt.Errorf("%w: invalid scope %q (expected project or system)", memory.ErrInvalidInput, scope)
	}
	if !formatSet {
		if strings.EqualFold(filepath.Ext(targetPath), ".md") {
			format = memory.ExportFormatMD
		} else {
			format = memory.ExportFormatJSON
		}
	}
	if !format.Valid() {
		return fmt.Errorf("%w: invalid format %q (expected md or json)", memory.ErrInvalidInput, format)
	}
	resolved := resolvePathInCWD(s.cwd, targetPath)
	var (
		targetH *memory.ScopedHandle
		err     error
	)
	if scope == "system" {
		targetH, err = s.systemHandle()
	} else {
		targetH, err = s.projectHandle()
	}
	if err != nil {
		return err
	}
	if err := targetH.ExportScopeWithFormat(s.ctx, resolved, format, once); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{
			"ok":     true,
			"scope":  scope,
			"format": string(format),
			"path":   resolved,
			"once":   once,
		})
	}
	mode := "registered persistent export"
	if once {
		mode = "wrote one-shot export"
	}
	_, err = fmt.Fprintf(s.stdout, "Exported %s (%s) to %s (%s).\n", scope, format, resolved, mode)
	return err
}

func (s *cliSession) cmdExports(args []string) error {
	action := "list"
	if len(args) > 0 {
		action = strings.ToLower(args[0])
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}

	switch action {
	case "list":
		if len(args) > 1 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory exports [list | remove <id|path>]"}
		}
		items := make([]scopedExport, 0)
		for _, pair := range []struct {
			label string
			h     *memory.ScopedHandle
		}{{"project", ph}, {"system", sh}} {
			copies, err := pair.h.ListExportCopies(s.ctx)
			if err != nil {
				return err
			}
			for _, c := range copies {
				items = append(items, scopedExport{Scope: pair.label, ExportCopy: c})
			}
		}
		if s.jsonMode {
			return s.writeJSON(map[string]any{"ok": true, "exports": items})
		}
		if len(items) == 0 {
			_, err := fmt.Fprintln(s.stdout, "No registered persistent exports.")
			return err
		}
		var b strings.Builder
		for _, c := range items {
			fmt.Fprintf(&b, "- %s [%s|%s] %s (%s)\n", c.ID, c.Scope, c.Format, c.TargetPath, c.ExportedAt.Format("2006-01-02T15:04:05Z"))
		}
		_, err = io.WriteString(s.stdout, b.String())
		return err

	case "remove":
		if len(args) < 2 {
			return &cliError{code: "invalid_input", msg: "usage: upi-memory exports remove <id|path>"}
		}
		arg := strings.Join(args[1:], " ")
		resolved := resolvePathInCWD(s.cwd, arg)
		candidates := []string{arg}
		if resolved != arg {
			if strings.HasPrefix(arg, "exp_") {
				candidates = []string{arg, resolved}
			} else {
				candidates = []string{resolved, arg}
			}
		}
		removedScope := ""
		for _, pair := range []struct {
			label string
			h     *memory.ScopedHandle
		}{{"project", ph}, {"system", sh}} {
			for _, cand := range candidates {
				if err := pair.h.RemoveExportCopy(s.ctx, cand); err == nil {
					removedScope = pair.label
					break
				} else if !errors.Is(err, memory.ErrNotFound) {
					return err
				}
			}
			if removedScope != "" {
				break
			}
		}
		if removedScope == "" {
			return fmt.Errorf("%w: export copy %s", memory.ErrNotFound, arg)
		}
		if s.jsonMode {
			return s.writeJSON(map[string]any{"ok": true, "scope": removedScope, "removed": arg})
		}
		_, err = fmt.Fprintf(s.stdout, "Removed export registration %s.\n", arg)
		return err

	default:
		return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown exports action %q (usage: upi-memory exports [list | remove <id|path>])", action)}
	}
}

func (s *cliSession) cmdImport(args []string) error {
	if len(args) < 2 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory import <project|system> <path>"}
	}
	scope := strings.ToLower(args[0])
	if scope != "project" && scope != "system" {
		return fmt.Errorf("%w: invalid scope %q (expected project or system)", memory.ErrInvalidInput, args[0])
	}
	importPath := resolvePathInCWD(s.cwd, strings.Join(args[1:], " "))
	var (
		targetH *memory.ScopedHandle
		err     error
	)
	if scope == "system" {
		targetH, err = s.systemHandle()
	} else {
		targetH, err = s.projectHandle()
	}
	if err != nil {
		return err
	}
	res, err := targetH.ImportFile(s.ctx, memory.ActorHuman, importPath)
	if err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "scope": scope, "result": res})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Imported %d candidate(s) into %s (skipped_duplicates=%d, skipped_tombstoned=%d, blocked_secrets=%d).\n",
		len(res.Imported), scope, res.SkippedDuplicates, res.SkippedTombstoned, res.BlockedSecrets)
	for _, e := range res.Errors {
		fmt.Fprintf(&b, "  error: %s\n", e)
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdList(args []string) error {
	var (
		scopeFilter string
		statusStr   string
		positional  []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--scope":
			val, next, err := takeFlagValue(args, i, "--scope")
			if err != nil {
				return err
			}
			i = next
			scopeFilter = strings.ToLower(strings.TrimSpace(val))
		case strings.HasPrefix(a, "--scope="):
			scopeFilter = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--scope=")))
		case a == "--status":
			val, next, err := takeFlagValue(args, i, "--status")
			if err != nil {
				return err
			}
			i = next
			statusStr = strings.ToLower(strings.TrimSpace(val))
		case strings.HasPrefix(a, "--status="):
			statusStr = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--status=")))
		case strings.HasPrefix(a, "-"):
			return &cliError{code: "invalid_input", msg: fmt.Sprintf("unknown flag %q for list", a)}
		default:
			positional = append(positional, strings.ToLower(strings.TrimSpace(a)))
		}
	}

	if len(positional) > 2 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory list [project|system] [verified|candidate|rejected|stale|superseded|retracted|all]"}
	}
	for _, p := range positional {
		if p == "project" || p == "system" {
			if scopeFilter != "" {
				return &cliError{code: "invalid_input", msg: "duplicate scope specified for list"}
			}
			scopeFilter = p
		} else {
			if statusStr != "" {
				return &cliError{code: "invalid_input", msg: fmt.Sprintf("unexpected argument %q for list", p)}
			}
			statusStr = p
		}
	}
	if scopeFilter != "" && scopeFilter != "project" && scopeFilter != "system" {
		return fmt.Errorf("%w: invalid scope %q (expected project or system)", memory.ErrInvalidInput, scopeFilter)
	}
	if statusStr == "" {
		statusStr = string(memory.StatusVerified)
	}
	var statusFilter memory.Status
	switch statusStr {
	case "all":
		statusFilter = ""
	case string(memory.StatusVerified),
		string(memory.StatusCandidate),
		string(memory.StatusRejected),
		string(memory.StatusStale),
		string(memory.StatusSuperseded),
		string(memory.StatusRetracted):
		statusFilter = memory.Status(statusStr)
	default:
		return fmt.Errorf("%w: invalid status %q (expected verified, candidate, rejected, stale, superseded, retracted, or all)", memory.ErrInvalidInput, statusStr)
	}

	type target struct {
		label string
		h     *memory.ScopedHandle
	}
	var targets []target
	if scopeFilter == "" || scopeFilter == "project" {
		ph, err := s.projectHandle()
		if err != nil {
			return err
		}
		targets = append(targets, target{label: "project", h: ph})
	}
	if scopeFilter == "" || scopeFilter == "system" {
		sh, err := s.systemHandle()
		if err != nil {
			return err
		}
		targets = append(targets, target{label: "system", h: sh})
	}

	items := make([]scopedMemory, 0)
	for _, t := range targets {
		mems, err := t.h.List(s.ctx, statusFilter)
		if err != nil {
			return err
		}
		for _, m := range mems {
			items = append(items, scopedMemory{Scope: t.label, Memory: m})
		}
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "memories": items})
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(s.stdout, "No memories found.")
		return err
	}
	var b strings.Builder
	for _, it := range items {
		m := it.Memory
		fmt.Fprintf(&b, "- %s [%s|%s|%s] %s (%s): %s\n", m.ID, it.Scope, m.Kind, m.Status, m.Subject, m.Predicate, m.Value)
	}
	_, err := io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdAudit(args []string) error {
	limit := 20
	if len(args) > 1 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory audit [limit]"}
	}
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n <= 0 {
			return fmt.Errorf("%w: audit limit must be a positive integer", memory.ErrInvalidInput)
		}
		limit = n
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	entries := make([]scopedAudit, 0)
	for _, pair := range []struct {
		label string
		h     *memory.ScopedHandle
	}{{"project", ph}, {"system", sh}} {
		list, err := pair.h.AuditLog(s.ctx, limit)
		if err != nil {
			return err
		}
		for _, e := range list {
			entries = append(entries, scopedAudit{Scope: pair.label, AuditEntry: e})
		}
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "entries": entries})
	}
	if len(entries) == 0 {
		_, err := fmt.Fprintln(s.stdout, "Audit log is empty.")
		return err
	}
	var b strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&b, "#%d %s [%s|%s] %s target=%s %s\n", e.Seq, e.Timestamp.Format("2006-01-02T15:04:05Z"), e.Scope, e.Actor, e.Action, e.TargetID, e.Reason)
	}
	_, err = io.WriteString(s.stdout, b.String())
	return err
}

func (s *cliSession) cmdRebuild(args []string) error {
	if len(args) > 0 {
		return &cliError{code: "invalid_input", msg: "usage: upi-memory rebuild"}
	}
	ph, err := s.projectHandle()
	if err != nil {
		return err
	}
	sh, err := s.systemHandle()
	if err != nil {
		return err
	}
	if err := ph.RebuildIndex(s.ctx); err != nil {
		return err
	}
	if err := sh.RebuildIndex(s.ctx); err != nil {
		return err
	}
	if s.jsonMode {
		return s.writeJSON(map[string]any{"ok": true, "rebuilt": true})
	}
	_, err = fmt.Fprintln(s.stdout, "Rebuilt memory FTS5 index (project + system) from verified SQLite source of truth.")
	return err
}

func takeFlagValue(args []string, idx int, flag string) (string, int, error) {
	if idx+1 >= len(args) {
		return "", idx, &cliError{code: "invalid_input", msg: fmt.Sprintf("missing value for %s", flag)}
	}
	return args[idx+1], idx + 1, nil
}

func resolvePathInCWD(cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) || strings.TrimSpace(cwd) == "" {
		return p
	}
	return filepath.Join(cwd, p)
}
