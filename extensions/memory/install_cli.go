package memoryext

import (
	"context"
	"errors"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Code000-211/microPi-Plugins/extensions/memory/internal/memory"
	sdk "github.com/MichaelKinsy/PiG/extensions/sdk"
)

const (
	installCLIBuildTimeout = 60 * time.Second
	goVersionProbeTimeout  = 5 * time.Second
	minGoVersion           = "go1.26"
)

func expandTilde(path string) string {
	path = strings.TrimSpace(path)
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

func defaultCLIBinDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("cannot determine home directory for default install dir: %w", err)
	}
	return filepath.Join(home, ".local", "bin"), nil
}

func cliBinaryName() string {
	if runtime.GOOS == "windows" {
		return "upi-memory.exe"
	}
	return "upi-memory"
}

func isMemoryPluginSourceDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	goModInfo, err := os.Stat(filepath.Join(dir, "go.mod"))
	if err != nil || goModInfo.IsDir() {
		return false
	}
	cmdInfo, err := os.Stat(filepath.Join(dir, "cmd", "upi-memory"))
	return err == nil && cmdInfo.IsDir()
}

func safeGetSettings(ctx sdk.Context) (sdk.Settings, error) {
	var (
		settings sdk.Settings
		err      error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("settings unavailable: %v", r)
			}
		}()
		settings, err = ctx.GetSettings()
	}()
	return settings, err
}

func resolveMemoryPluginSourceDir(ctx sdk.Context, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		dir := filepath.Clean(expandTilde(override))
		if !isMemoryPluginSourceDir(dir) {
			return "", fmt.Errorf("source directory %s does not contain go.mod and cmd/upi-memory", dir)
		}
		return dir, nil
	}

	if settings, err := safeGetSettings(ctx); err == nil {
		if rawExts, ok := settings["extensions"]; ok {
			switch exts := rawExts.(type) {
			case []any:
				for _, entry := range exts {
					s, ok := entry.(string)
					if !ok {
						continue
					}
					dir := filepath.Clean(expandTilde(s))
					if isMemoryPluginSourceDir(dir) {
						return dir, nil
					}
				}
			case []string:
				for _, s := range exts {
					dir := filepath.Clean(expandTilde(s))
					if isMemoryPluginSourceDir(dir) {
						return dir, nil
					}
				}
			}
		}
	}

	paths := memory.ResolvePaths()
	fallback := filepath.Join(paths.AgentDir, "plugins", "microPi-Plugins", "extensions", "memory")
	if isMemoryPluginSourceDir(fallback) {
		return fallback, nil
	}

	return "", fmt.Errorf("could not locate memory plugin source (checked extension settings and %s); pass --src <path>", fallback)
}

func goInstallRemedy() string {
	if runtime.GOOS == "android" {
		return "run 'pkg install golang'"
	}
	return "run 'upi setup go'"
}

func probeGoVersion(binPath, goRoot string) string {
	ctx, cancel := context.WithTimeout(context.Background(), goVersionProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "env", "GOVERSION")
	overrides := map[string]string{"GOTOOLCHAIN": "local"}
	if goRoot != "" {
		overrides["GOROOT"] = goRoot
		cmd.Env = withEnvOverride(os.Environ(), overrides)
	} else {
		// Drop inherited GOROOT so a PATH go reports its own installation version.
		filtered := make([]string, 0, len(os.Environ()))
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "GOROOT=") {
				continue
			}
			filtered = append(filtered, kv)
		}
		cmd.Env = withEnvOverride(filtered, overrides)
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func goVersionMeetsFloor(v string) bool {
	if v == "" || !version.IsValid(v) {
		return false
	}
	return version.Compare(v, minGoVersion) >= 0
}

func resolveGoBinary(configRoot string) (cmdPath, goRoot string, err error) {
	var oldPathBin, oldPathVer string
	if p, lookErr := exec.LookPath("go"); lookErr == nil && p != "" {
		v := probeGoVersion(p, "")
		if goVersionMeetsFloor(v) {
			return p, "", nil
		}
		oldPathBin = p
		oldPathVer = v
	}

	var oldManagedBin, oldManagedVer string
	if strings.TrimSpace(configRoot) != "" {
		managedRoot := filepath.Join(filepath.Clean(expandTilde(configRoot)), "toolchains", "go")
		goName := "go"
		if runtime.GOOS == "windows" {
			goName = "go.exe"
		}
		managedBin := filepath.Join(managedRoot, "bin", goName)
		if info, statErr := os.Stat(managedBin); statErr == nil && !info.IsDir() {
			v := probeGoVersion(managedBin, managedRoot)
			if goVersionMeetsFloor(v) {
				return managedBin, managedRoot, nil
			}
			oldManagedBin = managedBin
			oldManagedVer = v
		}
	}

	remedy := goInstallRemedy()
	if oldPathBin != "" {
		ver := oldPathVer
		if ver == "" {
			ver = "unknown version"
		}
		return "", "", fmt.Errorf("go toolchain %s at %s is older than Go 1.26; %s or install Go 1.26+", ver, oldPathBin, remedy)
	}
	if oldManagedBin != "" {
		ver := oldManagedVer
		if ver == "" {
			ver = "unknown version"
		}
		return "", "", fmt.Errorf("managed go toolchain %s at %s is older than Go 1.26; %s or install Go 1.26+", ver, oldManagedBin, remedy)
	}
	return "", "", fmt.Errorf("go toolchain not found; %s or install Go 1.26+", remedy)
}

func isDirOnPATH(targetDir, pathEnv string) bool {
	want := filepath.Clean(targetDir)
	for _, entry := range filepath.SplitList(pathEnv) {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		if filepath.Clean(entry) == want {
			return true
		}
	}
	return false
}

func withEnvOverride(env []string, overrides map[string]string) []string {
	out := make([]string, 0, len(env)+len(overrides))
	for _, kv := range env {
		key, _, hasEq := strings.Cut(kv, "=")
		if hasEq {
			if _, replace := overrides[key]; replace {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func installCLI(ctx context.Context, srcDir, targetDir, configRoot string) (binPath string, onPATH bool, err error) {
	srcDir = strings.TrimSpace(expandTilde(srcDir))
	if srcDir == "" {
		return "", false, fmt.Errorf("source directory cannot be empty")
	}
	srcDir, err = filepath.Abs(srcDir)
	if err != nil {
		return "", false, fmt.Errorf("resolve source directory %q: %w", srcDir, err)
	}
	if !isMemoryPluginSourceDir(srcDir) {
		return "", false, fmt.Errorf("source directory %s does not contain go.mod and cmd/upi-memory", srcDir)
	}
	targetDir = strings.TrimSpace(expandTilde(targetDir))
	if targetDir == "" {
		return "", false, fmt.Errorf("invalid target install directory %q", targetDir)
	}
	targetDir, err = filepath.Abs(targetDir)
	if err != nil {
		return "", false, fmt.Errorf("resolve target install directory %q: %w", targetDir, err)
	}

	goBin, goRoot, err := resolveGoBinary(configRoot)
	if err != nil {
		return "", false, err
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", false, fmt.Errorf("create install directory %s: %w", targetDir, err)
	}

	tmpFile, err := os.CreateTemp(targetDir, ".upi-memory-*.tmp")
	if err != nil {
		return "", false, fmt.Errorf("create temp binary in %s: %w", targetDir, err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", false, fmt.Errorf("close temp binary %s: %w", tmpPath, err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	buildCtx, cancel := context.WithTimeout(ctx, installCLIBuildTimeout)
	defer cancel()

	cmd := exec.CommandContext(buildCtx, goBin, "build", "-o", tmpPath, "./cmd/upi-memory")
	cmd.Dir = srcDir
	baseEnv := os.Environ()
	overrides := map[string]string{
		"CGO_ENABLED": "0",
		"GOTOOLCHAIN": "local",
		"GOWORK":      "off",
	}
	if goRoot != "" {
		overrides["GOROOT"] = goRoot
	} else {
		filtered := make([]string, 0, len(baseEnv))
		for _, kv := range baseEnv {
			if strings.HasPrefix(kv, "GOROOT=") {
				continue
			}
			filtered = append(filtered, kv)
		}
		baseEnv = filtered
	}
	cmd.Env = withEnvOverride(baseEnv, overrides)

	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return "", false, fmt.Errorf("go build upi-memory failed: %w: %s", err, msg)
		}
		return "", false, fmt.Errorf("go build upi-memory failed: %w", err)
	}

	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return "", false, fmt.Errorf("chmod %s: %w", tmpPath, err)
	}

	binPath = filepath.Join(targetDir, cliBinaryName())
	if err := os.Rename(tmpPath, binPath); err != nil {
		return "", false, fmt.Errorf("install binary to %s: %w", binPath, err)
	}
	renamed = true

	return binPath, isDirOnPATH(targetDir, os.Getenv("PATH")), nil
}

func uninstallCLI(targetDir string) (binPath string, removed bool, err error) {
	targetDir = strings.TrimSpace(expandTilde(targetDir))
	if targetDir == "" {
		return "", false, fmt.Errorf("invalid target install directory %q", targetDir)
	}
	targetDir, err = filepath.Abs(targetDir)
	if err != nil {
		return "", false, fmt.Errorf("resolve target install directory %q: %w", targetDir, err)
	}
	binPath = filepath.Join(targetDir, cliBinaryName())

	info, err := os.Lstat(binPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return binPath, false, nil
		}
		return binPath, false, fmt.Errorf("stat %s: %w", binPath, err)
	}
	if info.IsDir() {
		return binPath, false, fmt.Errorf("refusing to remove directory %s", binPath)
	}
	if err := os.Remove(binPath); err != nil {
		return binPath, false, fmt.Errorf("remove %s: %w", binPath, err)
	}
	return binPath, true, nil
}

func parseInstallCLIArgs(args []string) (dir, src string, err error) {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--dir":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("missing value for --dir")
			}
			i++
			dir = args[i]
			if strings.TrimSpace(dir) == "" {
				return "", "", fmt.Errorf("missing value for --dir")
			}
		case strings.HasPrefix(tok, "--dir="):
			dir = strings.TrimPrefix(tok, "--dir=")
			if strings.TrimSpace(dir) == "" {
				return "", "", fmt.Errorf("missing value for --dir")
			}
		case tok == "--src":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("missing value for --src")
			}
			i++
			src = args[i]
			if strings.TrimSpace(src) == "" {
				return "", "", fmt.Errorf("missing value for --src")
			}
		case strings.HasPrefix(tok, "--src="):
			src = strings.TrimPrefix(tok, "--src=")
			if strings.TrimSpace(src) == "" {
				return "", "", fmt.Errorf("missing value for --src")
			}
		default:
			return "", "", fmt.Errorf("unexpected argument %q", tok)
		}
	}
	return dir, src, nil
}

func parseUninstallCLIArgs(args []string) (dir string, err error) {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--dir":
			if i+1 >= len(args) {
				return "", fmt.Errorf("missing value for --dir")
			}
			i++
			dir = args[i]
			if strings.TrimSpace(dir) == "" {
				return "", fmt.Errorf("missing value for --dir")
			}
		case strings.HasPrefix(tok, "--dir="):
			dir = strings.TrimPrefix(tok, "--dir=")
			if strings.TrimSpace(dir) == "" {
				return "", fmt.Errorf("missing value for --dir")
			}
		default:
			return "", fmt.Errorf("unexpected argument %q", tok)
		}
	}
	return dir, nil
}
