package memory

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	// SecretGuardBlock rejects writes containing detected secrets or opt-in PII.
	SecretGuardBlock = "block"
	// SecretGuardRedact replaces detected secrets or opt-in PII with redaction placeholders.
	SecretGuardRedact = "redact"
	// SecretGuardOff disables secret and PII scanning on the write gateway.
	SecretGuardOff = "off"

	// DefaultAutoRecallMinScore is the default weighted BM25 floor for turn-start auto-recall.
	// Set to 0.0 so small corpora (N < 21, where FTS5 IDF yields low/zero BM25 scores even on
	// exact subject matches) still recall cleanly; users with large corpora can raise it.
	DefaultAutoRecallMinScore = 0.0
	// DefaultSimilarityThreshold is the default near-duplicate/paraphrased-tombstone score threshold.
	DefaultSimilarityThreshold = 0.55

	// Schema-aligned bounds shared with extensions/memory/settings.schema.json.
	minAutoRecallLimit     = 1
	maxAutoRecallLimit     = 50
	minAutoRecallMaxChars  = 200
	maxAutoRecallMaxChars  = 32000
	minAutoRecallMinScore  = 0.0
	maxAutoRecallMinScore  = 100.0
	minReviewIntervalDays  = 0
	maxReviewIntervalDays  = 3650
	minSimilarityThreshold = 0.1
	maxSimilarityThreshold = 1.0

	maxSettingsBytes = 1 << 20 // 1 MiB
)

// Settings holds persistent memory configuration in ~/.micropi/agent/memory.json.
// Memory is strictly opt-in: Enabled defaults to false.
type Settings struct {
	// Enabled turns the memory subsystem on. Defaults to false (opt-in).
	Enabled bool `json:"enabled"`
	// AutoRecall injects bounded verified memories at turn start when Enabled is true.
	AutoRecall bool `json:"autoRecall"`
	// AutoRecallLimit caps the number of memories injected on auto-recall.
	AutoRecallLimit int `json:"autoRecallLimit"`
	// AutoRecallMaxChars caps the total characters injected on auto-recall.
	AutoRecallMaxChars int `json:"autoRecallMaxChars"`
	// AutoRecallMinScore sets the minimum weighted BM25 score required for turn-start auto-recall hits.
	AutoRecallMinScore float64 `json:"autoRecallMinScore"`
	// ReviewIntervalDays controls after how many days a verified memory becomes due for human re-review (0 disables periodic review).
	ReviewIntervalDays int `json:"reviewIntervalDays"`
	// IncludeSystemInRecall fans project recall out to include system-wide facts (ScopeSystem).
	IncludeSystemInRecall bool `json:"includeSystemInRecall"`
	// CheckFileStaleness checks stored evidence file hashes against the repo on recall.
	CheckFileStaleness bool `json:"checkFileStaleness"`
	// SecretGuard selects secret/PII handling on writes: "block", "redact", or "off".
	SecretGuard string `json:"secretGuard"`
	// SecretGuardPII enables opt-in PII patterns (emails, private IPs, SSH hostnames) in the secret guard.
	SecretGuardPII bool `json:"secretGuardPII"`
	// SecretGuardAllowlist lists secret-guard rule IDs exempt from enforcement.
	SecretGuardAllowlist []string `json:"secretGuardAllowlist,omitempty"`
	// SimilarityThreshold sets the dynamic overlap score threshold for near-duplicate and tombstone warnings.
	SimilarityThreshold float64 `json:"similarityThreshold"`
}

// DefaultSettings returns the opt-in defaults (memory disabled until explicitly enabled).
func DefaultSettings() Settings {
	return Settings{
		Enabled:               false,
		AutoRecall:            true,
		AutoRecallLimit:       5,
		AutoRecallMaxChars:    2000,
		AutoRecallMinScore:    DefaultAutoRecallMinScore,
		ReviewIntervalDays:    DefaultReviewIntervalDays,
		IncludeSystemInRecall: true,
		CheckFileStaleness:    true,
		SecretGuard:           SecretGuardBlock,
		SecretGuardPII:        false,
		SecretGuardAllowlist:  nil,
		SimilarityThreshold:   DefaultSimilarityThreshold,
	}
}

func normalizeSettings(s *Settings) {
	defs := DefaultSettings()
	if s.AutoRecallLimit <= 0 {
		s.AutoRecallLimit = defs.AutoRecallLimit
	} else if s.AutoRecallLimit > maxAutoRecallLimit {
		s.AutoRecallLimit = maxAutoRecallLimit
	}
	if s.AutoRecallMaxChars <= 0 {
		s.AutoRecallMaxChars = defs.AutoRecallMaxChars
	} else if s.AutoRecallMaxChars < minAutoRecallMaxChars {
		s.AutoRecallMaxChars = minAutoRecallMaxChars
	} else if s.AutoRecallMaxChars > maxAutoRecallMaxChars {
		s.AutoRecallMaxChars = maxAutoRecallMaxChars
	}
	if s.AutoRecallMinScore < minAutoRecallMinScore || math.IsNaN(s.AutoRecallMinScore) || math.IsInf(s.AutoRecallMinScore, 0) {
		s.AutoRecallMinScore = minAutoRecallMinScore
	} else if s.AutoRecallMinScore > maxAutoRecallMinScore {
		s.AutoRecallMinScore = maxAutoRecallMinScore
	}
	if s.ReviewIntervalDays < minReviewIntervalDays {
		s.ReviewIntervalDays = DefaultReviewIntervalDays
	} else if s.ReviewIntervalDays > maxReviewIntervalDays {
		s.ReviewIntervalDays = maxReviewIntervalDays
	}
	switch strings.ToLower(strings.TrimSpace(s.SecretGuard)) {
	case SecretGuardBlock:
		s.SecretGuard = SecretGuardBlock
	case SecretGuardRedact:
		s.SecretGuard = SecretGuardRedact
	case SecretGuardOff:
		s.SecretGuard = SecretGuardOff
	default:
		s.SecretGuard = SecretGuardBlock
	}
	if s.SimilarityThreshold <= 0 || s.SimilarityThreshold > maxSimilarityThreshold || math.IsNaN(s.SimilarityThreshold) || math.IsInf(s.SimilarityThreshold, 0) {
		s.SimilarityThreshold = DefaultSimilarityThreshold
	} else if s.SimilarityThreshold < minSimilarityThreshold {
		s.SimilarityThreshold = minSimilarityThreshold
	}
}

var agentDirFunc atomic.Pointer[func() (string, error)]

// SetAgentDir configures the callback that resolves the µPi agent config directory.
func SetAgentDir(fn func() (string, error)) {
	if fn == nil {
		agentDirFunc.Store(nil)
		return
	}
	agentDirFunc.Store(&fn)
}

// SettingsPath returns the path to memory.json inside the resolved µPi agent directory.
func SettingsPath() string {
	return ResolvePaths().SettingsPath
}

func readRegularSettingsFile(path string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("settings file %q must not be a symlink", path)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("settings file %q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("settings file %q changed or is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("settings file %q exceeds size limit (%d bytes)", path, maxBytes)
	}
	return data, nil
}

// LoadSettings reads memory.json over DefaultSettings. A missing, non-regular,
// symlinked, oversized, or invalid file returns defaults.
func LoadSettings() Settings {
	s := DefaultSettings()
	data, err := readRegularSettingsFile(SettingsPath(), maxSettingsBytes)
	if err != nil {
		return s
	}
	if json.Unmarshal(data, &s) != nil {
		return DefaultSettings()
	}
	normalizeSettings(&s)
	return s
}

// IsEnabled reports whether persistent memory has been explicitly opted into via MICROPI_MEMORY
// or memory.json. Explicit env values ("off"/"0"/"false" vs "on"/"1"/"true") take precedence.
func IsEnabled() bool {
	if v := strings.TrimSpace(strings.ToLower(os.Getenv("MICROPI_MEMORY"))); v != "" {
		switch v {
		case "1", "on", "true", "yes":
			return true
		case "0", "off", "false", "no":
			return false
		}
	}
	return LoadSettings().Enabled
}

// SaveSettings atomically persists s to memory.json, refusing symlinks or non-regular targets.
func SaveSettings(s Settings) error {
	normalizeSettings(&s)
	path := SettingsPath()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("settings file %q must not be a symlink", path)
		}
		if info.IsDir() {
			return fmt.Errorf("settings file %q is a directory", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("settings file %q must be a regular file", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(dir, ".memory-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// SaveEnabled updates the enabled flag in memory.json while preserving other settings.
func SaveEnabled(enabled bool) error {
	s := LoadSettings()
	s.Enabled = enabled
	return SaveSettings(s)
}

// ConfigKeys returns all supported memory.json setting keys in display order.
func ConfigKeys() []string {
	return []string{
		"enabled",
		"autoRecall",
		"autoRecallLimit",
		"autoRecallMaxChars",
		"autoRecallMinScore",
		"reviewIntervalDays",
		"includeSystemInRecall",
		"checkFileStaleness",
		"secretGuard",
		"secretGuardPII",
		"secretGuardAllowlist",
		"similarityThreshold",
	}
}

// GetSettingValue returns the formatted string representation of key in s.
func GetSettingValue(s Settings, key string) (string, bool) {
	switch key {
	case "enabled":
		return strconv.FormatBool(s.Enabled), true
	case "autoRecall":
		return strconv.FormatBool(s.AutoRecall), true
	case "autoRecallLimit":
		return strconv.Itoa(s.AutoRecallLimit), true
	case "autoRecallMaxChars":
		return strconv.Itoa(s.AutoRecallMaxChars), true
	case "autoRecallMinScore":
		return strconv.FormatFloat(s.AutoRecallMinScore, 'f', -1, 64), true
	case "reviewIntervalDays":
		return strconv.Itoa(s.ReviewIntervalDays), true
	case "includeSystemInRecall":
		return strconv.FormatBool(s.IncludeSystemInRecall), true
	case "checkFileStaleness":
		return strconv.FormatBool(s.CheckFileStaleness), true
	case "secretGuard":
		return s.SecretGuard, true
	case "secretGuardPII":
		return strconv.FormatBool(s.SecretGuardPII), true
	case "secretGuardAllowlist":
		return strings.Join(s.SecretGuardAllowlist, ","), true
	case "similarityThreshold":
		return strconv.FormatFloat(s.SimilarityThreshold, 'f', -1, 64), true
	default:
		return "", false
	}
}

// ApplySettingValue parses and validates rawVal for key and updates s in place.
func ApplySettingValue(s *Settings, key, rawVal string) error {
	if s == nil {
		return fmt.Errorf("settings pointer is nil")
	}
	v := strings.TrimSpace(rawVal)
	switch key {
	case "enabled":
		b, err := parseConfigBool(key, v)
		if err != nil {
			return err
		}
		s.Enabled = b
	case "autoRecall":
		b, err := parseConfigBool(key, v)
		if err != nil {
			return err
		}
		s.AutoRecall = b
	case "autoRecallLimit":
		n, err := strconv.Atoi(v)
		if err != nil || n < minAutoRecallLimit || n > maxAutoRecallLimit {
			return fmt.Errorf("%s must be an integer in [%d, %d], got %q", key, minAutoRecallLimit, maxAutoRecallLimit, rawVal)
		}
		s.AutoRecallLimit = n
	case "autoRecallMaxChars":
		n, err := strconv.Atoi(v)
		if err != nil || n < minAutoRecallMaxChars || n > maxAutoRecallMaxChars {
			return fmt.Errorf("%s must be an integer in [%d, %d], got %q", key, minAutoRecallMaxChars, maxAutoRecallMaxChars, rawVal)
		}
		s.AutoRecallMaxChars = n
	case "autoRecallMinScore":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < minAutoRecallMinScore || f > maxAutoRecallMinScore {
			return fmt.Errorf("%s must be a finite number in [%g, %g], got %q", key, minAutoRecallMinScore, maxAutoRecallMinScore, rawVal)
		}
		s.AutoRecallMinScore = f
	case "reviewIntervalDays":
		n, err := strconv.Atoi(v)
		if err != nil || n < minReviewIntervalDays || n > maxReviewIntervalDays {
			return fmt.Errorf("%s must be an integer in [%d, %d], got %q", key, minReviewIntervalDays, maxReviewIntervalDays, rawVal)
		}
		s.ReviewIntervalDays = n
	case "includeSystemInRecall":
		b, err := parseConfigBool(key, v)
		if err != nil {
			return err
		}
		s.IncludeSystemInRecall = b
	case "checkFileStaleness":
		b, err := parseConfigBool(key, v)
		if err != nil {
			return err
		}
		s.CheckFileStaleness = b
	case "secretGuard":
		mode := strings.ToLower(v)
		switch mode {
		case SecretGuardBlock, SecretGuardRedact, SecretGuardOff:
			s.SecretGuard = mode
		default:
			return fmt.Errorf("%s must be one of %q, %q, or %q, got %q", key, SecretGuardBlock, SecretGuardRedact, SecretGuardOff, rawVal)
		}
	case "secretGuardPII":
		b, err := parseConfigBool(key, v)
		if err != nil {
			return err
		}
		s.SecretGuardPII = b
	case "secretGuardAllowlist":
		if v == "" {
			s.SecretGuardAllowlist = nil
			return nil
		}
		parts := strings.Split(v, ",")
		seen := make(map[string]struct{}, len(parts))
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
		if len(out) == 0 {
			s.SecretGuardAllowlist = nil
		} else {
			s.SecretGuardAllowlist = out
		}
	case "similarityThreshold":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < minSimilarityThreshold || f > maxSimilarityThreshold {
			return fmt.Errorf("%s must be a number in [%g, %g], got %q", key, minSimilarityThreshold, maxSimilarityThreshold, rawVal)
		}
		s.SimilarityThreshold = f
	default:
		return fmt.Errorf("unknown memory setting %q (valid: %s)", key, strings.Join(ConfigKeys(), ", "))
	}
	return nil
}

// ResetSettingValue restores key in s to its default value from DefaultSettings.
func ResetSettingValue(s *Settings, key string) error {
	if s == nil {
		return fmt.Errorf("settings pointer is nil")
	}
	defs := DefaultSettings()
	switch key {
	case "enabled":
		s.Enabled = defs.Enabled
	case "autoRecall":
		s.AutoRecall = defs.AutoRecall
	case "autoRecallLimit":
		s.AutoRecallLimit = defs.AutoRecallLimit
	case "autoRecallMaxChars":
		s.AutoRecallMaxChars = defs.AutoRecallMaxChars
	case "autoRecallMinScore":
		s.AutoRecallMinScore = defs.AutoRecallMinScore
	case "reviewIntervalDays":
		s.ReviewIntervalDays = defs.ReviewIntervalDays
	case "includeSystemInRecall":
		s.IncludeSystemInRecall = defs.IncludeSystemInRecall
	case "checkFileStaleness":
		s.CheckFileStaleness = defs.CheckFileStaleness
	case "secretGuard":
		s.SecretGuard = defs.SecretGuard
	case "secretGuardPII":
		s.SecretGuardPII = defs.SecretGuardPII
	case "secretGuardAllowlist":
		s.SecretGuardAllowlist = nil
	case "similarityThreshold":
		s.SimilarityThreshold = defs.SimilarityThreshold
	default:
		return fmt.Errorf("unknown memory setting %q (valid: %s)", key, strings.Join(ConfigKeys(), ", "))
	}
	return nil
}

func parseConfigBool(key, raw string) (bool, error) {
	switch strings.ToLower(raw) {
	case "1", "true", "on", "yes":
		return true, nil
	case "0", "false", "off", "no":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be a boolean (true/false/on/off/1/0/yes/no), got %q", key, raw)
	}
}
