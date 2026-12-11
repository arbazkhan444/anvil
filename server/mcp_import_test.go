package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

type fakeMCPImportStore struct {
	existing []*db.MCPServer
	saved    []*db.MCPServer
	listErr  error
	saveErr  error
}

func (f *fakeMCPImportStore) ListMCP() ([]*db.MCPServer, error) {
	return f.existing, f.listErr
}

func (f *fakeMCPImportStore) SaveMCP(m *db.MCPServer) (int64, error) {
	if f.saveErr != nil {
		return 0, f.saveErr
	}
	f.saved = append(f.saved, m)
	m.ID = int64(len(f.saved))
	return m.ID, nil
}

func parseMCPImport(t *testing.T, raw string) mcpImportRequest {
	t.Helper()
	var req mcpImportRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("decode import: %v", err)
	}
	return req
}

func TestMCPImportNormalizesBothShapes(t *testing.T) {
	t.Run("mcpServers", func(t *testing.T) {
		req := parseMCPImport(t, `{
  "mcpServers": {
    "claude-local": {"command":"npx","args":["-y","@scope/pkg"],"env":{"TOKEN":"abc"},"enabled":false},
    "claude-remote": {"url":"https://mcp.example/mcp","headers":{"Authorization":"Bearer t"}}
  }
}`)
		store := &fakeMCPImportStore{}
		res, err := applyMCPImport(store, req)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(res.Imported, ",") != "claude-local,claude-remote" || len(res.Skipped) != 0 {
			t.Fatalf("result = %+v", res)
		}
		if len(store.saved) != 2 {
			t.Fatalf("saved %d servers, want 2", len(store.saved))
		}
		local := store.saved[0]
		if local.Transport != "stdio" || local.Command != "npx" || local.Enabled || local.URL != "" {
			t.Errorf("local = %+v", local)
		}
		if string(local.Args) != `["-y","@scope/pkg"]` {
			t.Errorf("local args = %s", local.Args)
		}
		if !strings.Contains(string(local.Env), `"TOKEN":"abc"`) {
			t.Errorf("local env = %s", local.Env)
		}
		remote := store.saved[1]
		if remote.Transport != "http" || remote.URL != "https://mcp.example/mcp" || !remote.Enabled {
			t.Errorf("remote = %+v", remote)
		}
		if !strings.Contains(string(remote.Env), `"Authorization":"Bearer t"`) {
			t.Errorf("remote headers not stored in env: %s", remote.Env)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		req := parseMCPImport(t, `{
  "mcp": {
    "oc-local": {"type":"local","command":["uvx","tool","--flag"],"environment":{"API_KEY":"k"}},
    "oc-remote": {"type":"remote","url":"http://127.0.0.1:9/sse"}
  }
}`)
		store := &fakeMCPImportStore{}
		res, err := applyMCPImport(store, req)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(res.Imported, ",") != "oc-local,oc-remote" || len(res.Skipped) != 0 {
			t.Fatalf("result = %+v", res)
		}
		local := store.saved[0]
		if local.Transport != "stdio" || local.Command != "uvx" || string(local.Args) != `["tool","--flag"]` {
			t.Errorf("local = %+v args=%s", local, local.Args)
		}
		if !strings.Contains(string(local.Env), `"API_KEY":"k"`) {
			t.Errorf("environment not normalized into env: %s", local.Env)
		}
		if remote := store.saved[1]; remote.Transport != "http" || remote.URL != "http://127.0.0.1:9/sse" {
			t.Errorf("remote = %+v", remote)
		}
	})
}

func TestMCPImportSkipsInvalidEntries(t *testing.T) {
	req := parseMCPImport(t, `{
  "mcpServers": {
    "": {"command":"x"},
    "no-command": {"env":{"A":"b"}},
    "bad-scheme": {"url":"ftp://example.test/mcp"},
    "no-url": {"type":"remote"},
    "reserved": {"command":"x","env":{"__artex_enc":"v"}},
    "non-string": {"command":"x","env":{"N":5}},
    "invalid-key": {"command":"x","env":{"A=B":"v"}},
    "unknown-type": {"type":"carrier-pigeon","command":"x"},
    "ok": {"command":"run"}
  }
}`)
	store := &fakeMCPImportStore{}
	res, err := applyMCPImport(store, req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Imported, ",") != "ok" {
		t.Fatalf("imported = %v, want [ok]", res.Imported)
	}
	if len(store.saved) != 1 || store.saved[0].Command != "run" {
		t.Fatalf("saved = %+v", store.saved)
	}
	reasons := map[string]string{}
	for _, s := range res.Skipped {
		reasons[s.Name] = s.Reason
	}
	if len(reasons) != 8 {
		t.Fatalf("skipped = %+v, want 8 entries", res.Skipped)
	}
	for name, want := range map[string]string{
		"":             "name is required",
		"no-command":   "requires a command",
		"bad-scheme":   "http or https",
		"no-url":       "requires a url",
		"reserved":     "reserved",
		"non-string":   "must be a string",
		"invalid-key":  "invalid",
		"unknown-type": "unsupported type",
	} {
		if !strings.Contains(reasons[name], want) {
			t.Errorf("skip %q reason = %q, want it to contain %q", name, reasons[name], want)
		}
	}
}

func TestMCPImportDuplicateName(t *testing.T) {
	store := &fakeMCPImportStore{existing: []*db.MCPServer{{Name: "taken"}}}
	req := parseMCPImport(t, `{"mcpServers":{"taken":{"command":"x"},"new":{"command":"y"}}}`)
	res, err := applyMCPImport(store, req)
	if !errors.Is(err, errMCPImportDuplicate) {
		t.Fatalf("err = %v, want duplicate", err)
	}
	if len(store.saved) != 0 || len(res.Imported) != 0 {
		t.Fatalf("a refused import wrote rows: saved=%d imported=%v", len(store.saved), res.Imported)
	}

	req = parseMCPImport(t, `{"mcpServers":{"dup":{"command":"x"}},"mcp":{"dup":{"command":"y"}}}`)
	if _, err := applyMCPImport(&fakeMCPImportStore{}, req); !errors.Is(err, errMCPImportDuplicate) {
		t.Fatalf("in-request duplicate err = %v", err)
	}
}

func TestMCPImportLimitsAndErrors(t *testing.T) {
	if _, err := applyMCPImport(&fakeMCPImportStore{}, mcpImportRequest{}); !errors.Is(err, errMCPImportEmpty) {
		t.Errorf("empty request err = %v", err)
	}

	servers := map[string]mcpImportEntry{}
	for i := range maxMCPImportsPerRequest + 1 {
		servers[fmt.Sprintf("s-%02d", i)] = mcpImportEntry{Command: json.RawMessage(`"run"`)}
	}
	if _, err := applyMCPImport(&fakeMCPImportStore{}, mcpImportRequest{MCPServers: servers}); !errors.Is(err, errMCPImportTooMany) {
		t.Errorf("over-limit err = %v", err)
	}

	req := mcpImportRequest{MCPServers: map[string]mcpImportEntry{
		"one": {Command: json.RawMessage(`"run"`)},
	}}
	if _, err := applyMCPImport(&fakeMCPImportStore{listErr: errors.New("list failed")}, req); err == nil {
		t.Error("list error was swallowed")
	}
	if _, err := applyMCPImport(&fakeMCPImportStore{saveErr: errors.New("save failed")}, req); err == nil {
		t.Error("save error was swallowed")
	}
}

func TestMCPImportHandlerWithoutDatabase(t *testing.T) {
	s := &Server{m: &Manager{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/mcp/import", s.importMCPConfig)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/mcp/import", strings.NewReader(`{}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("import without PG = %d, want 503", w.Code)
	}
}
