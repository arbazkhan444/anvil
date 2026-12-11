package server

// MCP config import (ANV-063).
//
// One POST /api/mcp/import accepts the two shapes people already have on disk:
// the Claude/VS Code {"mcpServers":{...}} config and the opencode
// {"mcp":{...}} config. Both are normalized into db.MCPServer rows and saved
// through the same DB path as the MCP page, so there is one registry and one
// visibility model. Invalid entries are skipped with a reason; a name that
// already exists fails the whole request (409) rather than overwriting a
// configured secret.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/arbaz-wft/anvil/db"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxMCPImportsPerRequest = 20
	// reservedMCPEnvKey is the secret-envelope key db.sealSecret refuses in any
	// JSONB secret column.
	reservedMCPEnvKey = "__artex_enc"
)

var (
	errMCPImportEmpty     = errors.New("no MCP servers in the request")
	errMCPImportTooMany   = fmt.Errorf("at most %d MCP servers per import", maxMCPImportsPerRequest)
	errMCPImportDuplicate = errors.New("duplicate MCP server name")
)

// mcpImportEntry is one server definition, tolerant of both config shapes.
// Command may be a string (Claude/VS Code) or an array (opencode local);
// Env and Environment are the two spellings of process env; Headers belong to
// remote servers and are stored in the same env map (as the MCP page does).
type mcpImportEntry struct {
	Type        string                     `json:"type"`
	Command     json.RawMessage            `json:"command"`
	Args        []string                   `json:"args"`
	Env         map[string]json.RawMessage `json:"env"`
	Environment map[string]json.RawMessage `json:"environment"`
	URL         string                     `json:"url"`
	Headers     map[string]json.RawMessage `json:"headers"`
	Enabled     *bool                      `json:"enabled"`
}

type mcpImportRequest struct {
	MCPServers map[string]mcpImportEntry `json:"mcpServers"`
	MCP        map[string]mcpImportEntry `json:"mcp"`
}

type mcpImportSkip struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type mcpImportResult struct {
	Imported []string        `json:"imported"`
	Skipped  []mcpImportSkip `json:"skipped"`
}

// mcpImportStore is the slice of *db.DB the import needs, so the normalizer and
// conflict rules are testable without PostgreSQL.
type mcpImportStore interface {
	ListMCP() ([]*db.MCPServer, error)
	SaveMCP(*db.MCPServer) (int64, error)
}

// importMCPConfig handles POST /api/mcp/import.
func (s *Server) importMCPConfig(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req mcpImportRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := applyMCPImport(pg, req)
	if err != nil {
		switch {
		case errors.Is(err, errMCPImportDuplicate):
			writeErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, errMCPImportEmpty), errors.Is(err, errMCPImportTooMany):
			writeErr(w, http.StatusBadRequest, err.Error())
		default:
			if isUniqueViolation(err) {
				writeErr(w, http.StatusConflict, "an MCP server with this name already exists")
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// applyMCPImport normalizes, rejects existing names, and saves each server.
func applyMCPImport(store mcpImportStore, req mcpImportRequest) (mcpImportResult, error) {
	out := mcpImportResult{Imported: []string{}, Skipped: []mcpImportSkip{}}
	servers, skips, err := normalizeMCPImport(req)
	if err != nil {
		return out, err
	}
	out.Skipped = append(out.Skipped, skips...)
	if len(servers) == 0 {
		return out, nil
	}
	existing, err := store.ListMCP()
	if err != nil {
		return out, err
	}
	taken := make(map[string]bool, len(existing))
	for _, m := range existing {
		if m != nil {
			taken[m.Name] = true
		}
	}
	for _, m := range servers {
		if taken[m.Name] {
			return out, fmt.Errorf("%w: %q already exists", errMCPImportDuplicate, m.Name)
		}
	}
	for i := range servers {
		m := &servers[i]
		if _, err := store.SaveMCP(m); err != nil {
			return out, fmt.Errorf("import %q: %w", m.Name, err)
		}
		out.Imported = append(out.Imported, m.Name)
	}
	return out, nil
}

// normalizeMCPImport validates and converts every entry. Request-level
// problems (too many, a name in both shapes) are errors; per-entry problems
// are skips.
func normalizeMCPImport(req mcpImportRequest) ([]db.MCPServer, []mcpImportSkip, error) {
	type named struct {
		name  string
		entry mcpImportEntry
	}
	var entries []named
	seen := make(map[string]bool)
	for _, set := range []map[string]mcpImportEntry{req.MCPServers, req.MCP} {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, raw := range names {
			name := strings.TrimSpace(raw)
			if name != "" {
				if seen[name] {
					return nil, nil, fmt.Errorf("%w: %q appears more than once", errMCPImportDuplicate, name)
				}
				seen[name] = true
			}
			entries = append(entries, named{name: name, entry: set[raw]})
		}
	}
	if len(entries) == 0 {
		return nil, nil, errMCPImportEmpty
	}
	if len(entries) > maxMCPImportsPerRequest {
		return nil, nil, errMCPImportTooMany
	}
	servers := make([]db.MCPServer, 0, len(entries))
	skips := make([]mcpImportSkip, 0)
	for _, e := range entries {
		m, reason := normalizeMCPEntry(e.name, e.entry)
		if reason != "" {
			skips = append(skips, mcpImportSkip{Name: e.name, Reason: reason})
			continue
		}
		servers = append(servers, *m)
	}
	return servers, skips, nil
}

// normalizeMCPEntry converts one definition. An empty reason means it is
// usable; otherwise the entry is skipped.
func normalizeMCPEntry(name string, in mcpImportEntry) (*db.MCPServer, string) {
	if name == "" {
		return nil, "name is required"
	}
	env, reason := normalizeMCPImportEnv(in)
	if reason != "" {
		return nil, reason
	}
	command, args, reason := normalizeMCPCommand(in)
	if reason != "" {
		return nil, reason
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	kind := strings.ToLower(strings.TrimSpace(in.Type))
	m := &db.MCPServer{Name: name, Env: env, Enabled: enabled}
	switch kind {
	case "", "local", "stdio":
		if command != "" {
			m.Transport = "stdio"
			m.Command = command
			m.Args = marshalMCPArgs(args)
			return m, ""
		}
		if kind != "" {
			return nil, "local server requires a command"
		}
		if strings.TrimSpace(in.URL) == "" {
			return nil, "server requires a command or url"
		}
		// No type and no command, but a url: fall through to the remote checks.
	case "remote", "http", "sse":
		// handled below
	default:
		return nil, fmt.Sprintf("unsupported type %q", in.Type)
	}
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" {
		return nil, "remote server requires a url"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, "invalid url"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, "url must use http or https"
	}
	if u.Host == "" {
		return nil, "invalid url: missing host"
	}
	m.URL = rawURL
	m.Transport = "http"
	if kind == "sse" {
		m.Transport = "sse"
	}
	return m, ""
}

// normalizeMCPCommand merges the string/array command spellings with args.
func normalizeMCPCommand(in mcpImportEntry) (string, []string, string) {
	command := ""
	args := append([]string(nil), in.Args...)
	raw := strings.TrimSpace(string(in.Command))
	if raw != "" && raw != "null" {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			command = strings.TrimSpace(s)
		} else {
			var parts []string
			if err := json.Unmarshal([]byte(raw), &parts); err != nil {
				return "", nil, "command must be a string or an array of strings"
			}
			if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
				return "", nil, "command is empty"
			}
			command = strings.TrimSpace(parts[0])
			args = append(append([]string(nil), parts[1:]...), args...)
		}
	}
	if raw != "" && raw != "null" && command == "" {
		return "", nil, "command is empty"
	}
	return command, args, ""
}

// normalizeMCPImportEnv merges env/environment/headers into one validated
// object. Keys must be usable as process environment names (or HTTP headers)
// and values must be strings; the secret envelope key is reserved by the DB.
func normalizeMCPImportEnv(in mcpImportEntry) (json.RawMessage, string) {
	merged := make(map[string]string)
	for _, group := range []map[string]json.RawMessage{in.Env, in.Environment, in.Headers} {
		for k, raw := range group {
			if strings.TrimSpace(k) != k || k == "" {
				return nil, fmt.Sprintf("env key %q is invalid", k)
			}
			if k == reservedMCPEnvKey {
				return nil, fmt.Sprintf("env key %q is reserved", k)
			}
			if strings.ContainsAny(k, "=\x00") || strings.ContainsAny(k, " \t\r\n") {
				return nil, fmt.Sprintf("env key %q is invalid", k)
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, fmt.Sprintf("env %q must be a string", k)
			}
			merged[k] = value
		}
	}
	if len(merged) == 0 {
		return json.RawMessage(`{}`), ""
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return nil, "env is invalid"
	}
	return b, ""
}

func marshalMCPArgs(args []string) json.RawMessage {
	if len(args) == 0 {
		return json.RawMessage(`[]`)
	}
	b, _ := json.Marshal(args)
	return b
}

// isUniqueViolation reports a PostgreSQL primary/unique conflict.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
