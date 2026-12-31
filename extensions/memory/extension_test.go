package memoryext

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

// --- Wire-level test host driving sdk.ServeFactory over net.Pipe ---

type capturedNotify struct {
	Message string
	Level   string
}

type testWireEnvelope struct {
	Type       string          `json:"type"`
	ID         string          `json:"id,omitempty"`
	Register   json.RawMessage `json:"register,omitempty"`
	Ready      json.RawMessage `json:"ready,omitempty"`
	Request    json.RawMessage `json:"request,omitempty"`
	Response   json.RawMessage `json:"response,omitempty"`
	Call       json.RawMessage `json:"call,omitempty"`
	CallResult json.RawMessage `json:"call_result,omitempty"`
	Shutdown   json.RawMessage `json:"shutdown,omitempty"`
}

type testHostHarness struct {
	t           *testing.T
	conn        net.Conn
	writeMu     sync.Mutex
	mu          sync.Mutex
	nextID      int
	respChans   map[string]chan testWireEnvelope
	notifies    []capturedNotify
	statuses    map[string]string
	activeTools []string
	handlers    map[string]int
	hasCmdCompl bool
	done        chan struct{}
}

func startTestHost(t *testing.T, cwd string, settings map[string]any) *testHostHarness {
	t.Helper()
	hostConn, extConn := net.Pipe()
	h := &testHostHarness{
		t:           t,
		conn:        hostConn,
		respChans:   map[string]chan testWireEnvelope{},
		statuses:    map[string]string{},
		activeTools: []string{"read", "bash"},
		handlers:    map[string]int{},
		done:        make(chan struct{}),
	}

	go func() {
		defer close(h.done)
		_ = sdk.ServeFactory(extConn, Extension)
	}()

	// First frame from extension is register.
	regEnv, err := h.readFrame()
	if err != nil {
		t.Fatalf("read register frame: %v", err)
	}
	if regEnv.Type != "register" {
		t.Fatalf("first frame type = %q, want register", regEnv.Type)
	}
	var reg struct {
		Commands []struct {
			Name                string `json:"name"`
			ArgumentCompletions bool   `json:"argument_completions"`
		} `json:"commands"`
		Handlers []struct {
			Event string `json:"event"`
			ID    int    `json:"handler_id"`
		} `json:"handlers"`
	}
	if err := json.Unmarshal(regEnv.Register, &reg); err != nil {
		t.Fatalf("unmarshal register: %v", err)
	}
	for _, c := range reg.Commands {
		if c.Name == "memory" {
			h.hasCmdCompl = c.ArgumentCompletions
		}
	}
	for _, ev := range reg.Handlers {
		if _, exists := h.handlers[ev.Event]; !exists {
			h.handlers[ev.Event] = ev.ID
		}
	}

	// Send ready frame with optional replicated settings.
	readyMap := map[string]any{
		"cwd":   cwd,
		"mode":  "interactive",
		"width": 100,
	}
	if settings != nil {
		readyMap["state"] = map[string]any{"settings": settings}
	}
	readyRaw, _ := json.Marshal(readyMap)
	if err := h.writeFrame(testWireEnvelope{Type: "ready", Ready: readyRaw}); err != nil {
		t.Fatalf("write ready frame: %v", err)
	}

	go h.readLoop()
	t.Cleanup(func() {
		_ = h.writeFrame(testWireEnvelope{Type: "shutdown", Shutdown: json.RawMessage(`{}`)})
		_ = h.conn.Close()
		select {
		case <-h.done:
		case <-time.After(3 * time.Second):
		}
	})
	return h
}

func (h *testHostHarness) readFrame() (testWireEnvelope, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(h.conn, hdr[:]); err != nil {
		return testWireEnvelope{}, err
	}
	size := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, size)
	if _, err := io.ReadFull(h.conn, buf); err != nil {
		return testWireEnvelope{}, err
	}
	var env testWireEnvelope
	err := json.Unmarshal(buf, &env)
	return env, err
}

func (h *testHostHarness) writeFrame(env testWireEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if _, err := h.conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err = h.conn.Write(data)
	return err
}

func (h *testHostHarness) readLoop() {
	for {
		env, err := h.readFrame()
		if err != nil {
			return
		}
		switch env.Type {
		case "response":
			h.mu.Lock()
			ch := h.respChans[env.ID]
			delete(h.respChans, env.ID)
			h.mu.Unlock()
			if ch != nil {
				ch <- env
			}
		case "call":
			h.handleCall(env.ID, env.Call)
		}
	}
}

func (h *testHostHarness) handleCall(id string, raw json.RawMessage) {
	var call struct {
		Method string          `json:"method"`
		Args   json.RawMessage `json:"args"`
	}
	_ = json.Unmarshal(raw, &call)
	var result json.RawMessage = json.RawMessage(`{}`)
	switch call.Method {
	case "ui.notify":
		var n capturedNotify
		_ = json.Unmarshal(call.Args, &n)
		h.mu.Lock()
		h.notifies = append(h.notifies, n)
		h.mu.Unlock()
	case "ui.setStatus":
		var st struct {
			Key  string  `json:"key"`
			Text *string `json:"text"`
		}
		_ = json.Unmarshal(call.Args, &st)
		h.mu.Lock()
		if st.Text == nil {
			delete(h.statuses, st.Key)
		} else {
			h.statuses[st.Key] = *st.Text
		}
		h.mu.Unlock()
	case "getActiveTools":
		h.mu.Lock()
		tools := append([]string(nil), h.activeTools...)
		h.mu.Unlock()
		result, _ = json.Marshal(map[string]any{"tools": tools})
	case "setActiveTools":
		var req struct {
			Tools []string `json:"tools"`
		}
		_ = json.Unmarshal(call.Args, &req)
		h.mu.Lock()
		h.activeTools = append([]string(nil), req.Tools...)
		h.mu.Unlock()
	}
	_ = h.writeFrame(testWireEnvelope{
		Type:       "call_result",
		ID:         id,
		CallResult: json.RawMessage(fmt.Sprintf(`{"result":%s}`, string(result))),
	})
}

func (h *testHostHarness) request(req map[string]any) (json.RawMessage, error) {
	h.mu.Lock()
	h.nextID++
	id := fmt.Sprintf("req-%d", h.nextID)
	ch := make(chan testWireEnvelope, 1)
	h.respChans[id] = ch
	h.mu.Unlock()

	rawReq, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := h.writeFrame(testWireEnvelope{Type: "request", ID: id, Request: rawReq}); err != nil {
		return nil, err
	}
	select {
	case env := <-ch:
		var resp struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(env.Response, &resp); err != nil {
			return nil, err
		}
		if resp.Error != nil {
			return nil, errors.New(resp.Error.Message)
		}
		return resp.Result, nil
	case <-time.After(10 * time.Second):
		return nil, fmt.Errorf("request %s timed out", id)
	}
}

func (h *testHostHarness) runCommand(args string) ([]capturedNotify, error) {
	h.mu.Lock()
	h.notifies = nil
	h.mu.Unlock()
	_, err := h.request(map[string]any{
		"method": "command",
		"tool":   "memory",
		"args":   args,
	})
	h.mu.Lock()
	out := append([]capturedNotify(nil), h.notifies...)
	h.mu.Unlock()
	return out, err
}

func (h *testHostHarness) completions(prefix string) ([]sdk.AutocompleteItem, error) {
	raw, err := h.request(map[string]any{
		"method": "command_argument_completions",
		"tool":   "memory",
		"args":   prefix,
	})
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var items []sdk.AutocompleteItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (h *testHostHarness) emitBeforeAgentStart(prompt string) error {
	handlerID, ok := h.handlers[sdk.EventBeforeAgentStart]
	if !ok {
		return fmt.Errorf("no %s handler registered", sdk.EventBeforeAgentStart)
	}
	_, err := h.request(map[string]any{
		"method":     "event",
		"event":      sdk.EventBeforeAgentStart,
		"handler_id": handlerID,
		"args":       map[string]any{"prompt": prompt, "systemPromptOptions": map[string]any{}},
	})
	return err
}

func (h *testHostHarness) tools() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.activeTools...)
}

func setupIsolatedMemoryEnv(t *testing.T) (microPiHome, cwd string) {
	t.Helper()
	tmp := t.TempDir()
	microPiHome = filepath.Join(tmp, "micropi")
	cwd = filepath.Join(tmp, "repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatalf("mkdir cwd: %v", err)
	}
	t.Setenv("MICROPI_HOME", microPiHome)
	t.Setenv("MICROPI_MEMORY", "")
	t.Setenv("MICROPI_MEMORY_DB", "")
	t.Setenv("MICROPI_CODING_AGENT_DIR", "")
	t.Setenv("PIG_CODING_AGENT_DIR", "")
	t.Setenv("PIG_HOME", "")
	t.Setenv("MICROPI_USE_PI_DIRS", "")
	t.Setenv("PIG_USE_PI_DIRS", "")
	t.Setenv("PIG_EXT_HOST_INFO", "")
	return microPiHome, cwd
}

func TestMemoryCommandBareHelpConfigAndLiveSync(t *testing.T) {
	home, cwd := setupIsolatedMemoryEnv(t)
	h := startTestHost(t, cwd, nil)

	if !h.hasCmdCompl {
		t.Fatal("expected /memory to register argument completions")
	}

	// Bare /memory while disabled: 1-line status + grouped help.
	notes, err := h.runCommand("")
	if err != nil || len(notes) != 1 {
		t.Fatalf("bare /memory got notes=%v err=%v", notes, err)
	}
	if !strings.Contains(notes[0].Message, "Memory: disabled") || !strings.Contains(notes[0].Message, "Setup:") || !strings.Contains(notes[0].Message, "install-cli") {
		t.Fatalf("bare /memory missing status or grouped help: %q", notes[0].Message)
	}

	// /memory help (and -h / --help) work when disabled and emit grouped help only.
	for _, flag := range []string{"help", "-h", "--help"} {
		notes, err := h.runCommand(flag)
		if err != nil || len(notes) != 1 {
			t.Fatalf("/memory %s got notes=%v err=%v", flag, notes, err)
		}
		if strings.HasPrefix(notes[0].Message, "Memory: disabled") {
			t.Fatalf("/memory %s should print help only, got: %q", flag, notes[0].Message)
		}
		if !strings.Contains(notes[0].Message, "Review:") || !strings.Contains(notes[0].Message, "Graph:") {
			t.Fatalf("/memory %s missing grouped sections: %q", flag, notes[0].Message)
		}
	}

	// /memory config works while disabled.
	notes, err = h.runCommand("config get")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "autoRecallLimit = 5") {
		t.Fatalf("config get got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("config set autoRecallLimit 9")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "autoRecallLimit = 9") {
		t.Fatalf("config set autoRecallLimit got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("config set secretGuardAllowlist rule_a,rule_b")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "rule_a,rule_b") {
		t.Fatalf("config set allowlist got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand(`config set secretGuardAllowlist ""`)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "Updated secretGuardAllowlist = .") {
		t.Fatalf("config clear allowlist got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("config set autoRecallLimit 0")
	if err != nil || len(notes) != 1 || notes[0].Level != "warning" {
		t.Fatalf("invalid config set should warn, got notes=%v err=%v", notes, err)
	}
	// Setting enabled=true via /memory config re-syncs active tools immediately.
	notes, err = h.runCommand("config set enabled true")
	if err != nil || len(notes) != 1 {
		t.Fatalf("config set enabled true got notes=%v err=%v", notes, err)
	}
	if !slices.Contains(h.tools(), "memory_recall") {
		t.Fatalf("expected memory_recall activated after config set enabled true, got %v", h.tools())
	}

	// External flip of memory.json#enabled to false takes effect on EventBeforeAgentStart.
	settingsPath := filepath.Join(home, "agent", "memory.json")
	if _, err := os.Stat(settingsPath); err != nil {
		t.Fatalf("expected memory.json at %s: %v", settingsPath, err)
	}
	if err := memory.SaveEnabled(false); err != nil {
		t.Fatalf("SaveEnabled(false): %v", err)
	}
	if err := h.emitBeforeAgentStart("hello"); err != nil {
		t.Fatalf("emitBeforeAgentStart(disabled): %v", err)
	}
	if slices.Contains(h.tools(), "memory_recall") {
		t.Fatalf("expected memory_recall removed on EventBeforeAgentStart after external disable, got %v", h.tools())
	}

	// External flip back to true re-adds tools on EventBeforeAgentStart.
	if err := memory.SaveEnabled(true); err != nil {
		t.Fatalf("SaveEnabled(true): %v", err)
	}
	if err := h.emitBeforeAgentStart("hello"); err != nil {
		t.Fatalf("emitBeforeAgentStart(enabled): %v", err)
	}
	if !slices.Contains(h.tools(), "memory_recall") {
		t.Fatalf("expected memory_recall re-added on EventBeforeAgentStart after external enable, got %v", h.tools())
	}

	// config reset <key> and full config reset.
	notes, err = h.runCommand("config reset autoRecallLimit")
	if err != nil || !strings.Contains(notes[0].Message, "Reset autoRecallLimit = 5.") {
		t.Fatalf("config reset key got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("config reset")
	if err != nil || !strings.Contains(notes[0].Message, "Reset all memory settings") {
		t.Fatalf("config reset all got notes=%v err=%v", notes, err)
	}
	if slices.Contains(h.tools(), "memory_recall") {
		t.Fatalf("expected memory_recall deactivated after full config reset, got %v", h.tools())
	}

	// Completions over the wire (command_argument_completions).
	items, err := h.completions("config set auto")
	if err != nil || len(items) == 0 {
		t.Fatalf("completions(config set auto) got items=%v err=%v", items, err)
	}
	if items[0].Value != "config set autoRecall" || items[0].Label != "autoRecall" {
		t.Fatalf("expected full replacement value and short label, got %+v", items[0])
	}
}

func TestMemoryCommandDualWarningBlockedUnblockAddFileAndList(t *testing.T) {
	home, cwd := setupIsolatedMemoryEnv(t)

	// Create both canonical and legacy DB files so OpenResolved returns dualWarning.
	canonicalDB := filepath.Join(home, "state", "memory", "memory.db")
	legacyDB := filepath.Join(home, "agent", "state", "memory", "memory.db")
	for _, p := range []string{canonicalDB, legacyDB} {
		st, err := memory.Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		_ = st.Close()
	}

	// Create cited project files.
	docA := filepath.Join(cwd, "docs", "a.md")
	docB := filepath.Join(cwd, "b.txt")
	if err := os.MkdirAll(filepath.Dir(docA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docA, []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docB, []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantHashA, err := memory.HashFile(docA)
	if err != nil {
		t.Fatal(err)
	}
	wantHashB, err := memory.HashFile(docB)
	if err != nil {
		t.Fatal(err)
	}

	h := startTestHost(t, cwd, nil)
	if _, err := h.runCommand("enable"); err != nil {
		t.Fatalf("enable: %v", err)
	}

	// /memory status surfaces dualWarning.
	notes, err := h.runCommand("status")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "duplicate memory DB detected") {
		t.Fatalf("expected dualWarning in /memory status, got notes=%v err=%v", notes, err)
	}

	// /memory add --file before and after scope/kind (with duplicate uncleaned path normalized and deduped).
	notes, err = h.runCommand(`add --file ./docs/../docs/a.md --file docs/a.md project fact --file=b.txt build | tool | use go build | verified`)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "Added verified memory") {
		t.Fatalf("add --file got notes=%v err=%v", notes, err)
	}
	// Verify hashes and normalized/deduplicated paths stored in DB.
	st, err := memory.Open(canonicalDB)
	if err != nil {
		t.Fatalf("Open canonical: %v", err)
	}
	ph, err := st.ForCWD(cwd)
	if err != nil {
		t.Fatalf("ForCWD: %v", err)
	}
	items, err := ph.List(context.Background(), memory.StatusVerified)
	if err != nil || len(items) != 1 {
		_ = st.Close()
		t.Fatalf("List verified got len=%d err=%v", len(items), err)
	}
	mem, err := ph.Get(context.Background(), items[0].ID)
	if err != nil || len(mem.EvidenceIDs) == 0 {
		_ = st.Close()
		t.Fatalf("Get(%s) got evidenceIDs=%v err=%v", items[0].ID, mem.EvidenceIDs, err)
	}
	ev, err := ph.GetEvidence(context.Background(), mem.EvidenceIDs[0])
	if err != nil {
		_ = st.Close()
		t.Fatalf("GetEvidence(%s): %v", mem.EvidenceIDs[0], err)
	}
	if !slices.Equal(ev.FilePaths, []string{"docs/a.md", "b.txt"}) {
		_ = st.Close()
		t.Fatalf("FilePaths not normalized/deduped: got %v, want [docs/a.md b.txt]", ev.FilePaths)
	}
	if len(ev.FileHashes) != 2 || ev.FileHashes["docs/a.md"] != wantHashA || ev.FileHashes["b.txt"] != wantHashB {
		_ = st.Close()
		t.Fatalf("FileHashes mismatch: got %v, want a=%s b=%s", ev.FileHashes, wantHashA, wantHashB)
	}

	// Reject traversal --file on project scope and any --file on system scope.
	notes, err = h.runCommand(`add project fact --file ../outside.txt sub | pred | val`)
	if err != nil || len(notes) != 1 || notes[0].Level != "warning" || !strings.Contains(notes[0].Message, "project root") {
		_ = st.Close()
		t.Fatalf("expected traversal rejection warning, got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand(`add system fact --file ../etc/passwd sub | pred | val`)
	if err != nil || len(notes) != 1 || notes[0].Level != "warning" || !strings.Contains(notes[0].Message, "project-scoped") {
		_ = st.Close()
		t.Fatalf("expected system-scope --file rejection warning, got notes=%v err=%v", notes, err)
	}

	// /memory add system + /memory list scope filtering.
	if _, err := h.runCommand(`add system fact sys_sub | sys_pred | sys_val`); err != nil {
		_ = st.Close()
		t.Fatalf("add system: %v", err)
	}
	notes, err = h.runCommand("list project verified")
	if err != nil || !strings.Contains(notes[0].Message, "[project|") || strings.Contains(notes[0].Message, "[system|") {
		_ = st.Close()
		t.Fatalf("list project verified got notes=%v err=%v", notes, err)
	}

	// Create a tombstone by proposing and rejecting via /memory reject, then test blocked + unblock.
	prop, err := ph.Propose(context.Background(), memory.ProposalInput{
		Kind:         memory.KindLesson,
		Subject:      "cache",
		Predicate:    "rule",
		Value:        "never cache secrets",
		SourceKind:   memory.SourceToolResult,
		EvidenceBody: "test",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("Propose: %v", err)
	}
	_ = st.Close()

	if _, err := h.runCommand("reject " + prop.Memory.ID + " noisy"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	notes, err = h.runCommand("blocked")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "never cache secrets") {
		t.Fatalf("/memory blocked got notes=%v err=%v", notes, err)
	}

	// Extract tombstone ID and unblock it.
	st2, err := memory.Open(canonicalDB)
	if err != nil {
		t.Fatal(err)
	}
	ph2, err := st2.ForCWD(cwd)
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	tombs, err := ph2.Tombstones(context.Background())
	_ = st2.Close()
	if err != nil || len(tombs) != 1 {
		t.Fatalf("expected 1 tombstone, got %v err=%v", tombs, err)
	}
	notes, err = h.runCommand("unblock " + tombs[0].ID + " reconsider")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "Unblocked tombstone "+tombs[0].ID) {
		t.Fatalf("/memory unblock got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("tombstones")
	if err != nil || !strings.Contains(notes[0].Message, "No blocked") {
		t.Fatalf("expected empty tombstones after unblock, got notes=%v err=%v", notes, err)
	}
}

func TestMemoryArgumentCompletions(t *testing.T) {
	items, err := memoryArgumentCompletions("")
	if err != nil {
		t.Fatalf("completions empty: %v", err)
	}
	if len(items) != len(memorySubcommands) {
		t.Fatalf("got %d subcommands, want %d", len(items), len(memorySubcommands))
	}

	for _, tc := range []struct {
		prefix     string
		wantLabels []string
		wantFirst  string
	}{
		{"con", []string{"config", "confirm"}, "config"},
		{"config ", []string{"get", "set", "reset"}, "config get"},
		{"config get secret", []string{"secretGuard", "secretGuardPII", "secretGuardAllowlist"}, "config get secretGuard"},
		{"config reset ", memory.ConfigKeys(), "config reset enabled"},
		{"exports ", []string{"list", "remove"}, "exports list"},
		{"list ", []string{"project", "system", "verified", "candidate", "stale", "superseded", "retracted", "all"}, "list project"},
		{"list project v", []string{"verified"}, "list project verified"},
		{"import ", []string{"project", "system"}, "import project"},
		{"install-cli ", []string{"--dir", "--src"}, "install-cli --dir"},
		{"install-cli --dir /tmp ", []string{"--src"}, "install-cli --dir /tmp --src"},
		{"install-cli --dir ", nil, ""},
		{"uninstall-cli ", []string{"--dir"}, "uninstall-cli --dir"},
		{"uninstall-cli --dir /tmp ", nil, ""},
		{"link a ", []string{"ruled_out_by", "depends_on"}, "link a ruled_out_by"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			got, err := memoryArgumentCompletions(tc.prefix)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var labels []string
			for _, it := range got {
				labels = append(labels, it.Label)
			}
			if len(labels) != len(tc.wantLabels) {
				t.Fatalf("prefix %q labels = %v, want %v", tc.prefix, labels, tc.wantLabels)
			}
			for i := range tc.wantLabels {
				if labels[i] != tc.wantLabels[i] {
					t.Fatalf("prefix %q labels[%d] = %q, want %q", tc.prefix, i, labels[i], tc.wantLabels[i])
				}
			}
			if len(got) > 0 && got[0].Value != tc.wantFirst {
				t.Fatalf("prefix %q first value = %q, want %q", tc.prefix, got[0].Value, tc.wantFirst)
			}
		})
	}
}

func makeFakeCLIModule(t *testing.T, marker string) string {
	t.Helper()
	dir := t.TempDir()
	cmdDir := filepath.Join(dir, "cmd", "upi-memory")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/fake-upi-memory\n\ngo 1.26\n"
	mainGo := fmt.Sprintf("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(%q) }\n", marker)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInstallAndUninstallCLI(t *testing.T) {
	home, cwd := setupIsolatedMemoryEnv(t)
	t.Setenv("HOME", filepath.Join(home, "userhome"))

	defaultDir, err := defaultCLIBinDir()
	if err != nil {
		t.Fatalf("defaultCLIBinDir: %v", err)
	}
	if filepath.Base(defaultDir) != "bin" || filepath.Base(filepath.Dir(defaultDir)) != ".local" {
		t.Fatalf("unexpected defaultCLIBinDir: %q", defaultDir)
	}
	if got := cliBinaryName(); runtime.GOOS == "windows" && got != "upi-memory.exe" || runtime.GOOS != "windows" && got != "upi-memory" {
		t.Fatalf("unexpected cliBinaryName: %q", got)
	}

	// Source discovery: fallback, settings["extensions"], and --src override.
	srcV1 := makeFakeCLIModule(t, "v1")
	srcV2 := makeFakeCLIModule(t, "v2")
	if _, err := resolveMemoryPluginSourceDir(sdk.Context{}, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error for invalid --src override")
	}
	gotSrc, err := resolveMemoryPluginSourceDir(sdk.Context{}, srcV2)
	if err != nil || gotSrc != filepath.Clean(srcV2) {
		t.Fatalf("resolve override = %q err=%v", gotSrc, err)
	}
	// Fallback under <agentDir>/plugins/microPi-Plugins/extensions/memory.
	fallbackDir := filepath.Join(home, "agent", "plugins", "microPi-Plugins", "extensions", "memory")
	if err := os.MkdirAll(filepath.Join(fallbackDir, "cmd", "upi-memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fallbackDir, "go.mod"), []byte("module example.com/fb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotFB, err := resolveMemoryPluginSourceDir(sdk.Context{}, "")
	if err != nil || gotFB != fallbackDir {
		t.Fatalf("resolve fallback = %q err=%v", gotFB, err)
	}

	// installCLI: build, atomic replace, mode 0755, PATH check.
	binDir := filepath.Join(t.TempDir(), "bin")
	t.Setenv("PATH", os.Getenv("PATH"))
	binPath, onPATH, err := installCLI(context.Background(), srcV1, binDir, home)
	if err != nil {
		t.Fatalf("installCLI v1: %v", err)
	}
	if onPATH {
		t.Fatalf("expected %s not on PATH", binDir)
	}
	info, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %o, want 0755", info.Mode().Perm())
	}
	out, err := exec.Command(binPath).Output()
	if err != nil || strings.TrimSpace(string(out)) != "v1" {
		t.Fatalf("run v1 got %q err=%v", out, err)
	}

	// Atomic replace with v2 + PATH check with trailing slash.
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+binDir+string(os.PathSeparator))
	binPath2, onPATH2, err := installCLI(context.Background(), srcV2, binDir, home)
	if err != nil || binPath2 != binPath || !onPATH2 {
		t.Fatalf("installCLI v2 got path=%q onPATH=%v err=%v", binPath2, onPATH2, err)
	}
	out2, err := exec.Command(binPath2).Output()
	if err != nil || strings.TrimSpace(string(out2)) != "v2" {
		t.Fatalf("run v2 got %q err=%v", out2, err)
	}
	entries, err := os.ReadDir(binDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected no leftover temp files in %s, got %v err=%v", binDir, entries, err)
	}

	// Managed Go fallback, Go 1.26 floor enforcement, and missing-Go error.
	origPath := os.Getenv("PATH")
	oldPathDir := t.TempDir()
	t.Setenv("PATH", oldPathDir)
	if _, _, err := resolveGoBinary(filepath.Join(home, "empty")); err == nil || !strings.Contains(err.Error(), "upi setup go") {
		t.Fatalf("expected 'upi setup go' error when Go missing, got %v", err)
	}
	// Old Go (< 1.26) on PATH without managed Go must be rejected with floor remedy.
	if runtime.GOOS != "windows" {
		oldGo := filepath.Join(oldPathDir, "go")
		if err := os.WriteFile(oldGo, []byte("#!/bin/sh\necho go1.22.5\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, err := resolveGoBinary(filepath.Join(home, "empty")); err == nil || !strings.Contains(err.Error(), "older than Go 1.26") || !strings.Contains(err.Error(), "upi setup go") {
			t.Fatalf("expected Go 1.26 floor error for old PATH go, got %v", err)
		}
	}
	managedGo := filepath.Join(home, "toolchains", "go", "bin", "go")
	if runtime.GOOS == "windows" {
		managedGo += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(managedGo), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(managedGo, []byte("#!/bin/sh\necho go1.26.1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		gotGo, gotRoot, err := resolveGoBinary(home)
		if err != nil || gotGo != managedGo || gotRoot != filepath.Join(home, "toolchains", "go") {
			t.Fatalf("managed resolveGoBinary (overriding old PATH go) got (%q, %q, %v)", gotGo, gotRoot, err)
		}
	}
	t.Setenv("PATH", origPath)

	// /memory install-cli (via ctx.GetSettings()["extensions"]) and /memory uninstall-cli while disabled.
	cmdBinDir := filepath.Join(t.TempDir(), "cmdbin")
	h := startTestHost(t, cwd, map[string]any{"extensions": []string{srcV1}})
	notes, err := h.runCommand(fmt.Sprintf("install-cli --dir %q", cmdBinDir))
	if err != nil || len(notes) < 2 {
		t.Fatalf("/memory install-cli got notes=%v err=%v", notes, err)
	}
	if !strings.Contains(notes[0].Message, "Building upi-memory") || !strings.Contains(notes[1].Message, "Installed upi-memory") || !strings.Contains(notes[1].Message, "export PATH=") {
		t.Fatalf("unexpected install-cli notifications: %+v", notes)
	}
	notes, err = h.runCommand(fmt.Sprintf("uninstall-cli --dir %q", cmdBinDir))
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "Removed upi-memory") {
		t.Fatalf("/memory uninstall-cli got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand(fmt.Sprintf("uninstall-cli --dir %q", cmdBinDir))
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "not installed") {
		t.Fatalf("second /memory uninstall-cli got notes=%v err=%v", notes, err)
	}

	// uninstallCLI edge cases: symlink to directory removed safely; actual directory refused.
	targetDir := filepath.Join(t.TempDir(), "real-dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symBinDir := t.TempDir()
	symPath := filepath.Join(symBinDir, cliBinaryName())
	if err := os.Symlink(targetDir, symPath); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := uninstallCLI(symBinDir); err != nil || !removed {
		t.Fatalf("uninstallCLI symlink got removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(targetDir); err != nil {
		t.Fatalf("symlink target directory should remain intact: %v", err)
	}
	dirBinDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirBinDir, cliBinaryName()), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uninstallCLI(dirBinDir); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected uninstallCLI to refuse directory, got %v", err)
	}

	// Relative targetDir in installCLI/uninstallCLI (cmd.Dir=srcDir must not misplace output) and /memory install-cli --dir relbin.
	relWork := t.TempDir()
	t.Chdir(relWork)
	relBin := filepath.Join("rel", "bin")
	absRelBin := filepath.Join(relWork, relBin)
	t.Setenv("PATH", origPath+string(os.PathListSeparator)+absRelBin)
	gotRelPath, gotRelOnPATH, err := installCLI(context.Background(), srcV1, relBin, home)
	if err != nil || gotRelPath != filepath.Join(absRelBin, cliBinaryName()) || !gotRelOnPATH {
		t.Fatalf("installCLI relative targetDir got path=%q onPATH=%v err=%v", gotRelPath, gotRelOnPATH, err)
	}
	if _, err := os.Stat(gotRelPath); err != nil {
		t.Fatalf("expected binary at %s: %v", gotRelPath, err)
	}
	if _, removed, err := uninstallCLI(relBin); err != nil || !removed {
		t.Fatalf("uninstallCLI relative targetDir got removed=%v err=%v", removed, err)
	}

	notes, err = h.runCommand("install-cli --dir ./cwd-bin")
	if err != nil || len(notes) < 2 || !strings.Contains(notes[1].Message, filepath.Join(cwd, "cwd-bin", cliBinaryName())) {
		t.Fatalf("/memory install-cli relative --dir got notes=%v err=%v", notes, err)
	}
	notes, err = h.runCommand("uninstall-cli --dir ./cwd-bin")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Message, "Removed upi-memory") {
		t.Fatalf("/memory uninstall-cli relative --dir got notes=%v err=%v", notes, err)
	}
}

func TestMemoryCommandReasonSecretGuardFormatting(t *testing.T) {
	_, cwd := setupIsolatedMemoryEnv(t)
	h := startTestHost(t, cwd, nil)
	if _, err := h.runCommand("enable"); err != nil {
		t.Fatal(err)
	}

	st, _, _, err := memory.OpenResolved()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ph, err := st.ForCWD(cwd)
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()

	// Candidate for reject test.
	cand, err := ph.Propose(bg, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "svc",
		Predicate:    "port",
		Value:        "8080",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "port 8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verified memory for retract/forget tests.
	ver, err := ph.AddHuman(bg, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "svc",
		Predicate:    "host",
		Value:        "localhost",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Tombstone for unblock test.
	cand2, err := ph.Propose(bg, memory.ProposalInput{
		Kind:         memory.KindFact,
		Subject:      "svc",
		Predicate:    "mode",
		Value:        "legacy",
		SourceKind:   memory.SourceManual,
		EvidenceBody: "legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ph.Reject(bg, memory.ActorHuman, cand2.Memory.ID, "obsolete"); err != nil {
		t.Fatal(err)
	}
	tombs, err := ph.Tombstones(bg)
	if err != nil || len(tombs) == 0 {
		t.Fatalf("expected tombstone, got len=%d err=%v", len(tombs), err)
	}

	secret := "ghp_" + strings.Repeat("A", 36)
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"reject", "reject " + cand.Memory.ID + " leaked " + secret, "Reject blocked"},
		{"retract", "retract " + ver.Memory.ID + " leaked " + secret, "Retract blocked"},
		{"forget", "forget " + ver.Memory.ID + " leaked " + secret, "Forget blocked"},
		{"unblock", "unblock " + tombs[0].ID + " leaked " + secret, "Unblock blocked"},
	}
	for _, tc := range cases {
		notes, err := h.runCommand(tc.cmd)
		if err != nil {
			t.Fatalf("%s returned error instead of formatted warning: %v", tc.name, err)
		}
		if len(notes) == 0 || notes[0].Level != "warning" || !strings.Contains(notes[0].Message, tc.want) {
			t.Fatalf("%s notes = %+v, want warning containing %q", tc.name, notes, tc.want)
		}
		if strings.Contains(notes[0].Message, secret) {
			t.Fatalf("%s leaked secret text in notification: %q", tc.name, notes[0].Message)
		}
	}
}
