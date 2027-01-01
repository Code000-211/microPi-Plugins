package memory

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ResolvedPaths holds the canonical and legacy filesystem paths used by both
// the memory extension and the standalone upi-memory CLI.
type ResolvedPaths struct {
	AgentDir     string
	ConfigRoot   string
	SettingsPath string // <AgentDir>/memory.json
	DBPath       string // canonical <ConfigRoot>/state/memory/memory.db (or MICROPI_MEMORY_DB)
	LegacyDBPath string // alternate <AgentDir>/state/memory/memory.db (empty if equal to DBPath)
}

var renameFile = os.Rename

func homeDirOrDot() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "."
	}
	return home
}

func expandTilde(path string) string {
	rest, ok := strings.CutPrefix(path, "~/")
	if path != "~" && !ok {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, rest)
}

// ResolvePaths computes canonical config, settings, and SQLite database paths.
//
// Resolution order:
//  1. ConfigRoot: MICROPI_HOME -> PIG_HOME -> $XDG_CONFIG_HOME/micropi -> ~/.micropi.
//  2. AgentDir: registered SetAgentDir callback (if non-empty) ->
//     (if MICROPI_USE_PI_DIRS=1 or PIG_USE_PI_DIRS=1: PI_CODING_AGENT_DIR -> ~/.pi/agent) ->
//     MICROPI_CODING_AGENT_DIR -> PIG_CODING_AGENT_DIR -> <ConfigRoot>/agent.
//  3. DBPath: MICROPI_MEMORY_DB (disables LegacyDBPath) ->
//     if AgentDir came from an explicit override and MICROPI_HOME/PIG_HOME are unset:
//     parent/state/memory/memory.db when base(AgentDir)=="agent", else AgentDir/state/memory/memory.db ->
//     otherwise <ConfigRoot>/state/memory/memory.db.
//  4. LegacyDBPath: <AgentDir>/state/memory/memory.db when distinct from DBPath, else "".
func ResolvePaths() ResolvedPaths {
	microPiHome := strings.TrimSpace(os.Getenv("MICROPI_HOME"))
	pigHome := strings.TrimSpace(os.Getenv("PIG_HOME"))
	explicitConfigRoot := microPiHome != "" || pigHome != ""

	var configRoot string
	switch {
	case microPiHome != "":
		configRoot = expandTilde(microPiHome)
	case pigHome != "":
		configRoot = expandTilde(pigHome)
	case strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")) != "":
		configRoot = filepath.Join(expandTilde(strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))), "micropi")
	default:
		configRoot = filepath.Join(homeDirOrDot(), ".micropi")
	}
	configRoot = filepath.Clean(configRoot)

	usePiDirs := strings.TrimSpace(os.Getenv("MICROPI_USE_PI_DIRS")) == "1" ||
		strings.TrimSpace(os.Getenv("PIG_USE_PI_DIRS")) == "1"
	piDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))

	var agentDir string
	explicitAgentDir := false
	if fn := agentDirFunc.Load(); fn != nil && *fn != nil {
		if resolved, err := (*fn)(); err == nil {
			if r := strings.TrimSpace(resolved); r != "" {
				agentDir = expandTilde(r)
				explicitAgentDir = true
			}
		}
	}
	if agentDir == "" {
		if usePiDirs {
			if piDir != "" {
				agentDir = expandTilde(piDir)
				explicitAgentDir = true
			} else {
				agentDir = filepath.Join(homeDirOrDot(), ".pi", "agent")
			}
		} else {
			if d := strings.TrimSpace(os.Getenv("MICROPI_CODING_AGENT_DIR")); d != "" {
				agentDir = expandTilde(d)
				explicitAgentDir = true
			} else if d := strings.TrimSpace(os.Getenv("PIG_CODING_AGENT_DIR")); d != "" {
				agentDir = expandTilde(d)
				explicitAgentDir = true
			} else {
				agentDir = filepath.Join(configRoot, "agent")
			}
		}
	}
	agentDir = filepath.Clean(agentDir)
	// Match standalone upi-memory when sdk.AgentDir() returns the default ~/.pi/agent under Pi-dirs mode.
	if usePiDirs && piDir == "" && agentDir == filepath.Clean(filepath.Join(homeDirOrDot(), ".pi", "agent")) {
		explicitAgentDir = false
	}

	var dbPath string
	var legacyDBPath string
	if envDB := strings.TrimSpace(os.Getenv("MICROPI_MEMORY_DB")); envDB != "" {
		dbPath = filepath.Clean(expandTilde(envDB))
	} else {
		if explicitAgentDir && !explicitConfigRoot {
			if filepath.Base(agentDir) == "agent" {
				dbPath = filepath.Join(filepath.Dir(agentDir), "state", "memory", "memory.db")
			} else {
				dbPath = filepath.Join(agentDir, "state", "memory", "memory.db")
			}
		} else {
			dbPath = filepath.Join(configRoot, "state", "memory", "memory.db")
		}
		dbPath = filepath.Clean(dbPath)
		alt := filepath.Clean(filepath.Join(agentDir, "state", "memory", "memory.db"))
		if alt != dbPath {
			legacyDBPath = alt
		}
	}

	return ResolvedPaths{
		AgentDir:     agentDir,
		ConfigRoot:   configRoot,
		SettingsPath: filepath.Join(agentDir, "memory.json"),
		DBPath:       dbPath,
		LegacyDBPath: legacyDBPath,
	}
}

func acquireMigrationLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		// Break stale lockfiles left by a crashed process.
		if info, statErr := os.Lstat(lockPath); statErr == nil && time.Since(info.ModTime()) > 30*time.Second {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for memory migration lock %s", lockPath)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// MigrateLegacyDB moves a pre-alignment database from paths.LegacyDBPath (along with any
// -wal and -shm sidecars) to paths.DBPath when only the legacy DB exists. If both files
// exist, canonical is left untouched and a non-fatal dualWarning is returned.
func MigrateLegacyDB(paths ResolvedPaths) (migrated bool, dualWarning string, err error) {
	if paths.LegacyDBPath == "" || filepath.Clean(paths.LegacyDBPath) == filepath.Clean(paths.DBPath) {
		return false, "", nil
	}
	// Fast unlocked check before creating directories or taking the migration lock.
	if _, err := os.Lstat(paths.LegacyDBPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("stat legacy memory DB %s: %w", paths.LegacyDBPath, err)
	}

	if err := os.MkdirAll(filepath.Dir(paths.DBPath), 0o700); err != nil {
		return false, "", fmt.Errorf("create memory DB directory %s: %w", filepath.Dir(paths.DBPath), err)
	}
	unlock, err := acquireMigrationLock(paths.DBPath + ".migrate.lock")
	if err != nil {
		return false, "", err
	}
	defer unlock()

	// Re-check both paths under the exclusive migration lock to prevent concurrent-startup races.
	legacyInfo, err := os.Lstat(paths.LegacyDBPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("stat legacy memory DB %s: %w", paths.LegacyDBPath, err)
	}
	if !legacyInfo.Mode().IsRegular() {
		return false, "", fmt.Errorf("refusing to migrate non-regular legacy memory DB %s", paths.LegacyDBPath)
	}
	if _, err := os.Lstat(paths.DBPath); err == nil {
		return false, fmt.Sprintf("duplicate memory DB detected at %s (using canonical %s)", paths.LegacyDBPath, paths.DBPath), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, "", fmt.Errorf("stat canonical memory DB %s: %w", paths.DBPath, err)
	}

	// Move sidecars before the main database so paths.DBPath acts as the commit point.
	suffixes := []string{"-wal", "-shm", ""}
	moved := make([]movePair, 0, len(suffixes))
	for _, suffix := range suffixes {
		src := paths.LegacyDBPath + suffix
		dst := paths.DBPath + suffix
		info, err := os.Lstat(src)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && suffix != "" {
				continue
			}
			rollbackMoves(moved)
			return false, "", fmt.Errorf("stat legacy memory file %s: %w", src, err)
		}
		if !info.Mode().IsRegular() {
			rollbackMoves(moved)
			return false, "", fmt.Errorf("refusing to migrate non-regular legacy memory file %s", src)
		}
		if err := moveFileWithFallback(src, dst); err != nil {
			rollbackMoves(moved)
			return false, "", fmt.Errorf("migrate memory file %s to %s: %w", src, dst, err)
		}
		moved = append(moved, movePair{src: src, dst: dst})
	}
	return true, "", nil
}

type movePair struct{ src, dst string }

func rollbackMoves(moved []movePair) {
	for i := len(moved) - 1; i >= 0; i-- {
		_ = moveFileWithFallback(moved[i].dst, moved[i].src)
	}
}

func moveFileWithFallback(src, dst string) error {
	err := renameFile(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyFileFsync(src, dst); err != nil {
		return err
	}
	if err := os.Remove(src); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

func copyFileFsync(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	mode := os.FileMode(0o600)

	dir := filepath.Dir(dst)
	out, err := os.CreateTemp(dir, ".memory-migrate-*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}
	if err := out.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		cleanup()
		return err
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// OpenResolved resolves canonical memory paths, migrates a legacy DB if present
// without a canonical DB, and opens the canonical SQLite store.
func OpenResolved() (*Store, ResolvedPaths, string, error) {
	paths := ResolvePaths()
	_, dualWarning, err := MigrateLegacyDB(paths)
	if err != nil {
		return nil, paths, "", err
	}
	store, err := Open(paths.DBPath)
	if err != nil {
		return nil, paths, dualWarning, err
	}
	return store, paths, dualWarning, nil
}
