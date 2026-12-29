// nikki-mcp: MCP (Model Context Protocol) server for Nikki / mihomo on OpenWrt.
//
// Streamable HTTP transport, JSON-RPC 2.0, standard library only.
// Read tools are always available to an authenticated client; write tools
// additionally require allow_write=1 in UCI (default off).
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const version = "1.1.0"

// Server holds runtime configuration and injectable dependencies (for tests).
type Server struct {
	Token      string
	AllowWrite bool

	// Paths on the router; overridable in tests.
	NikkiUCIPath     string // /etc/config/nikki
	RunConfigPath    string // /etc/nikki/run/config.yaml
	StartedFlag      string // /var/run/nikki/started.flag
	AppLogPath       string // /var/log/nikki/app.log
	CoreLogPath      string // /var/log/nikki/core.log
	NikkiInitPath    string // /etc/init.d/nikki
	MixinPath        string // /etc/nikki/mixin.yaml
	ProfilesDir      string // /etc/nikki/profiles
	SubscriptionsDir string // /etc/nikki/subscriptions
	MihomoURLOver    string // env override, tests/local
	MihomoSecOver    string
	HTTPClient       *http.Client
	Exec             func(ctx context.Context, name string, args ...string) (string, error)
}

func defaultServer() *Server {
	return &Server{
		NikkiUCIPath:     envOr("NIKKI_MCP_NIKKI_UCI", "/etc/config/nikki"),
		RunConfigPath:    envOr("NIKKI_MCP_RUN_CONFIG", "/etc/nikki/run/config.yaml"),
		StartedFlag:      envOr("NIKKI_MCP_STARTED_FLAG", "/var/run/nikki/started.flag"),
		AppLogPath:       envOr("NIKKI_MCP_APP_LOG", "/var/log/nikki/app.log"),
		CoreLogPath:      envOr("NIKKI_MCP_CORE_LOG", "/var/log/nikki/core.log"),
		NikkiInitPath:    envOr("NIKKI_MCP_NIKKI_INIT", "/etc/init.d/nikki"),
		MixinPath:        envOr("NIKKI_MCP_MIXIN", "/etc/nikki/mixin.yaml"),
		ProfilesDir:      envOr("NIKKI_MCP_PROFILES_DIR", "/etc/nikki/profiles"),
		SubscriptionsDir: envOr("NIKKI_MCP_SUBSCRIPTIONS_DIR", "/etc/nikki/subscriptions"),
		MihomoURLOver:    os.Getenv("NIKKI_MCP_MIHOMO_URL"),
		MihomoSecOver:    os.Getenv("NIKKI_MCP_MIHOMO_SECRET"),
		HTTPClient:       &http.Client{Timeout: 15 * time.Second},
		Exec:             execRun,
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func execRun(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("nikki-mcp: ")
	s := defaultServer()
	s.Token = os.Getenv("NIKKI_MCP_TOKEN")
	s.AllowWrite = os.Getenv("NIKKI_MCP_ALLOW_WRITE") == "1"
	bind := envOr("NIKKI_MCP_BIND", "0.0.0.0")
	port := envOr("NIKKI_MCP_PORT", "7901")
	if _, err := strconv.Atoi(port); err != nil {
		log.Fatalf("invalid port %q", port)
	}
	if s.Token == "" {
		log.Printf("warning: no token configured, /mcp will reject all requests (fail closed)")
	}
	addr := bind + ":" + port
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("listening on %s (allow_write=%v)", addr, s.AllowWrite)
	log.Fatal(srv.ListenAndServe())
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"name":"nikki-mcp","version":%q}`, version)
	})
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	return mux
}

func (s *Server) authorized(r *http.Request) bool {
	if s.Token == "" {
		return false
	}
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed (no SSE stream; use POST)", http.StatusMethodNotAllowed)
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	trimmed := strings.TrimSpace(string(body))
	w.Header().Set("Content-Type", "application/json")
	if strings.HasPrefix(trimmed, "[") {
		var reqs []rpcRequest
		if err := json.Unmarshal(body, &reqs); err != nil {
			writeRPC(w, rpcResponse{JSONRPC: "2.0", Error: &rpcError{-32700, "parse error"}})
			return
		}
		var resps []rpcResponse
		for _, q := range reqs {
			if resp, ok := s.dispatch(r.Context(), q); ok {
				resps = append(resps, resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		json.NewEncoder(w).Encode(resps)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", Error: &rpcError{-32700, "parse error"}})
		return
	}
	resp, ok := s.dispatch(r.Context(), req)
	if !ok {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, resp)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	json.NewEncoder(w).Encode(resp)
}

// dispatch returns (response, true) or (_, false) for notifications.
func (s *Server) dispatch(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	isNotif := len(req.ID) == 0 || string(req.ID) == "null"
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch {
	case req.Method == "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		pv := p.ProtocolVersion
		if pv == "" {
			pv = "2025-03-26"
		}
		resp.Result = map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "nikki-mcp", "version": version},
			"instructions":    "管理 OpenWrt 上的 Nikki/mihomo。只读工具始终可用；写工具需在 LuCI「服务 → Nikki MCP」开启 allow_write。",
		}
	case strings.HasPrefix(req.Method, "notifications/"):
		return resp, false
	case req.Method == "ping":
		resp.Result = map[string]any{}
	case req.Method == "tools/list":
		resp.Result = map[string]any{"tools": toolDefs()}
	case req.Method == "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{-32602, "invalid params"}
			break
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		resp.Result = s.callTool(ctx, p.Name, p.Arguments)
	default:
		if isNotif {
			return resp, false
		}
		resp.Error = &rpcError{-32601, "method not found: " + req.Method}
	}
	if isNotif {
		return resp, false
	}
	return resp, true
}

// toolResult builds an MCP tools/call result.
func toolResult(payload any, isErr bool) map[string]any {
	b, _ := json.MarshalIndent(payload, "", "  ")
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": payload,
		"isError":           isErr,
	}
}

func toolError(msg string) map[string]any {
	return toolResult(map[string]any{"error": msg}, true)
}
