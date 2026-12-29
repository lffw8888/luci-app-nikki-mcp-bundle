package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleUCI = `
config config 'config'
	option enabled '1'
	option profile 'subscription:mysub'

config mixin 'mixin'
	option api_listen '[::]:9090'
	option api_secret 'topsecretvalue'
	option mode 'rule'
	option mixed_port '7890'

config proxy 'proxy'
	option enabled '1'
	option tcp_mode 'redirect'
	option udp_mode 'tun'

config subscription 'mysub'
	option url 'https://sub.example.com/api/v1/client/subscribe?token=abc123'
	option update '2026-12-29 00:00:00'
	option success '1'

config authentication
	option enabled '1'
	option username 'nikki'
	option password 'proxypass'

config subscription_header
	option subscription 'mysub'
	option name 'Authorization'
	option value 'Bearer headertoken'
`

func mockMihomo(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"version":"v1.19.35"}`)
	})
	mux.HandleFunc("/configs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["mode"] == "" {
				t.Errorf("PATCH /configs missing mode")
			}
			w.WriteHeader(204)
			return
		}
		fmt.Fprint(w, `{"mode":"rule","mixed-port":7890,"allow-lan":true,"ipv6":true,"log-level":"warning"}`)
	})
	mux.HandleFunc("/proxies", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"proxies":{
			"节点选择":{"type":"Selector","now":"HK-01","all":["HK-01","JP-01"]},
			"HK-01":{"type":"Shadowsocks","history":[{"time":"2026-12-29T00:00:00Z","delay":42}]},
			"JP-01":{"type":"Vless","history":[]},
			"DIRECT":{"type":"Direct"}
		}}`)
	})
	mux.HandleFunc("/proxies/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(405)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["name"] == "" {
			t.Errorf("PUT proxy missing name")
		}
		w.WriteHeader(204)
	})
	return httptest.NewServer(mux)
}

func testServer(t *testing.T, allowWrite bool) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	uciPath := filepath.Join(dir, "nikki")
	if err := os.WriteFile(uciPath, []byte(sampleUCI), 0644); err != nil {
		t.Fatal(err)
	}
	mock := mockMihomo(t)
	t.Cleanup(mock.Close)
	s := defaultServer()
	s.Token = "test-token"
	s.AllowWrite = allowWrite
	s.NikkiUCIPath = uciPath
	s.RunConfigPath = filepath.Join(dir, "config.yaml")
	s.StartedFlag = filepath.Join(dir, "started.flag")
	s.AppLogPath = filepath.Join(dir, "app.log")
	s.CoreLogPath = filepath.Join(dir, "core.log")
	s.MihomoURLOver = mock.URL
	s.Exec = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "ubus" {
			return `{"app":"1.27.0","core":"1.19.35"}`, nil
		}
		return "", nil
	}
	return s, httptest.NewServer(s.handler())
}

func rpc(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestInitializeAndToolsList(t *testing.T) {
	_, srv := testServer(t, false)
	defer srv.Close()
	code, body := rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if code != 200 || !strings.Contains(body, `"protocolVersion":"2025-03-26"`) ||
		!strings.Contains(body, `"nikki-mcp"`) {
		t.Fatalf("initialize: %d %s", code, body)
	}
	code, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if code != 200 || !strings.Contains(body, "proxy_groups") ||
		!strings.Contains(body, "config_set") {
		t.Fatalf("tools/list: %d %s", code, body)
	}
	// notification -> 202, no body
	code, _ = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted {
		t.Fatalf("notification status = %d", code)
	}
}

func TestAuthRejected(t *testing.T) {
	_, srv := testServer(t, false)
	defer srv.Close()
	for _, token := range []string{"", "wrong"} {
		code, _ := rpc(t, srv.URL, token,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if code != http.StatusUnauthorized {
			t.Fatalf("token %q: status = %d, want 401", token, code)
		}
	}
	// empty configured token fails closed
	s, srv2 := testServer(t, false)
	defer srv2.Close()
	s.Token = ""
	code, _ := rpc(t, srv2.URL, "anything",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("empty token: status = %d, want 401", code)
	}
}

func TestWriteToolGated(t *testing.T) {
	_, srv := testServer(t, false)
	defer srv.Close()
	_, body := rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_mode","arguments":{"mode":"global"}}}`)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "allow_write") {
		t.Fatalf("write tool should be gated: %s", body)
	}
}

func TestReadAndWriteToolsAgainstMock(t *testing.T) {
	_, srv := testServer(t, true)
	defer srv.Close()
	_, body := rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"proxy_groups","arguments":{}}}`)
	if !strings.Contains(body, "节点选择") || !strings.Contains(body, "HK-01") {
		t.Fatalf("proxy_groups: %s", body)
	}
	_, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"proxy_select","arguments":{"group":"节点选择","name":"JP-01"}}}`)
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("proxy_select: %s", body)
	}
	_, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"set_mode","arguments":{"mode":"global"}}}`)
	if !strings.Contains(body, `"mode":"global"`) {
		t.Fatalf("set_mode: %s", body)
	}
	_, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nikki_status","arguments":{}}}`)
	if !strings.Contains(body, "v1.19.35") || !strings.Contains(body, "subscription:mysub") {
		t.Fatalf("nikki_status: %s", body)
	}
}

func TestRedaction(t *testing.T) {
	_, srv := testServer(t, false)
	defer srv.Close()
	for _, tool := range []string{"nikki_config", "subscriptions"} {
		_, body := rpc(t, srv.URL, "test-token",
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, tool))
		for _, leak := range []string{"topsecretvalue", "proxypass", "abc123", "headertoken", "subscribe?token"} {
			if strings.Contains(body, leak) {
				t.Fatalf("%s leaks %q: %s", tool, leak, body)
			}
		}
		if !strings.Contains(body, "sub.example.com") {
			t.Fatalf("%s should show masked host: %s", tool, body)
		}
	}
	if got := redactText("GET https://sub.example.com/x?token=abc secret: xyz Bearer abc.def");
		strings.Contains(got, "abc123") || strings.Contains(got, "xyz") || strings.Contains(got, "abc.def") {
		t.Fatalf("redactText leak: %s", got)
	}
}

func TestConfigSetWhitelist(t *testing.T) {
	_, srv := testServer(t, true)
	defer srv.Close()
	_, body := rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"config_set","arguments":{"key":"mixin.api_secret","value":"hacked"}}}`)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "白名单") {
		t.Fatalf("non-whitelist key must be refused: %s", body)
	}
	_, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"config_set","arguments":{"key":"proxy.tcp_mode","value":"bogus"}}}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("invalid enum value must be refused: %s", body)
	}
	_, body = rpc(t, srv.URL, "test-token",
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"config_set","arguments":{"key":"proxy.tcp_mode","value":"tproxy"}}}`)
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("whitelist set should pass: %s", body)
	}
}

func TestHealthz(t *testing.T) {
	_, srv := testServer(t, false)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"ok":true`) {
		t.Fatalf("healthz: %d %s", resp.StatusCode, b)
	}
}
