package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const manageUCI = `
config config 'config'
	option enabled '1'
	option profile 'subscription:mysub'

config mixin 'mixin'
	option api_listen '[::]:9090'
	option mixin_file_content '0'

config subscription 'mysub'
	option url 'https://sub.example.com/api?token=abc123'
	option user_agent 'clash'
	option prefer 'remote'

config subscription 'backup'
	option url 'https://backup.example.com/sub?token=def456'
	option user_agent 'clash'
	option prefer 'remote'

config subscription_header
	option subscription 'mysub'
	option name 'Authorization'
	option value 'Bearer headertoken'

config subscription_header
	option subscription 'backup'
	option name 'X-Key'
	option value 'backupkey'
`

type execCall struct {
	name string
	args []string
}

func manageServer(t *testing.T, allowWrite bool) (*Server, *httptest.Server, *[]execCall, *[]string) {
	t.Helper()
	dir := t.TempDir()
	uciPath := filepath.Join(dir, "nikki")
	if err := os.WriteFile(uciPath, []byte(manageUCI), 0644); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"version":"v1.19.35"}`)
	})
	mux.HandleFunc("/connections", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"downloadTotal":1000000,"uploadTotal":500000,"connections":[
			{"id":"conn-1","metadata":{"host":"www.youtube.com","destinationIP":"142.250.0.1","destinationPort":"443","sourceIP":"192.168.1.50","sourcePort":"12345","network":"tcp","type":"HTTPS","inboundName":"mixed-in"},
			 "upload":1000,"download":9000,"start":"2026-12-29T00:00:00Z","chains":["HK-01","节点选择"],"rule":"DomainSuffix","rulePayload":"youtube.com"},
			{"id":"conn-2","metadata":{"host":"example.com","destinationIP":"93.184.0.1","destinationPort":"443","sourceIP":"192.168.1.60","sourcePort":"12346","network":"tcp","type":"HTTPS","inboundName":"mixed-in"},
			 "upload":500,"download":500,"start":"2026-12-29T00:01:00Z","chains":["DIRECT"],"rule":"Match","rulePayload":""}
		]}`)
	})
	mux.HandleFunc("/connections/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/connections/"))
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(405)
	})
	mock := httptest.NewServer(mux)
	t.Cleanup(mock.Close)

	s := defaultServer()
	s.Token = "test-token"
	s.AllowWrite = allowWrite
	s.NikkiUCIPath = uciPath
	s.RunConfigPath = filepath.Join(dir, "config.yaml")
	s.StartedFlag = filepath.Join(dir, "started.flag")
	s.AppLogPath = filepath.Join(dir, "app.log")
	s.CoreLogPath = filepath.Join(dir, "core.log")
	s.NikkiInitPath = "/etc/init.d/nikki"
	s.MixinPath = filepath.Join(dir, "mixin.yaml")
	s.ProfilesDir = filepath.Join(dir, "profiles")
	s.SubscriptionsDir = filepath.Join(dir, "subscriptions")
	os.MkdirAll(s.ProfilesDir, 0755)
	os.MkdirAll(s.SubscriptionsDir, 0755)
	s.MihomoURLOver = mock.URL

	var calls []execCall
	s.Exec = func(ctx context.Context, name string, args ...string) (string, error) {
		calls = append(calls, execCall{name, append([]string{}, args...)})
		switch {
		case name == "ubus" && len(args) >= 3 && args[2] == "update_subscription":
			return `{"success":true}`, nil
		case name == "ubus":
			return `{"app":"1.27.0","core":"1.19.35"}`, nil
		case name == "yq":
			data, _ := os.ReadFile(args[len(args)-1])
			text := string(data)
			if strings.Contains(text, "INVALID") {
				return "Error: bad file: yaml: line 1: mapping values are not allowed", fmt.Errorf("exit 1")
			}
			if strings.HasPrefix(strings.TrimSpace(text), "- ") {
				return "!!seq\n", nil
			}
			if strings.TrimSpace(text) == "" {
				return "!!null\n", nil
			}
			return "!!map\n", nil
		}
		return "", nil
	}
	return s, httptest.NewServer(s.handler()), &calls, &deleted
}

func callToolRPC(t *testing.T, srv *httptest.Server, name, argsJSON string) string {
	t.Helper()
	_, body := rpc(t, srv.URL, "test-token",
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, argsJSON))
	return body
}

func TestToolCountAndGating(t *testing.T) {
	if len(tools) != 25 {
		t.Fatalf("tool count = %d, want 25", len(tools))
	}
	writes := 0
	for _, td := range tools {
		if td.Write {
			writes++
		}
	}
	if writes != 12 {
		t.Fatalf("write tool count = %d, want 12", writes)
	}
	_, srv, _, _ := manageServer(t, false)
	defer srv.Close()
	for _, name := range []string{"subscription_add", "subscription_remove", "profile_switch", "mixin_set", "connection_close"} {
		body := callToolRPC(t, srv, name, `{}`)
		if !strings.Contains(body, "allow_write") {
			t.Fatalf("%s should be gated in read-only mode: %s", name, body)
		}
	}
}

func TestSubscriptionAdd(t *testing.T) {
	_, srv, calls, _ := manageServer(t, true)
	defer srv.Close()
	body := callToolRPC(t, srv, "subscription_add",
		`{"name":"newsub","url":"https://new.example.com/sub?token=supersecret"}`)
	if strings.Contains(body, "supersecret") || strings.Contains(body, "token=") {
		t.Fatalf("subscription_add leaks URL: %s", body)
	}
	if !strings.Contains(body, "new.example.com") || !strings.Contains(body, `"update_ok":true`) {
		t.Fatalf("subscription_add result: %s", body)
	}
	foundURLSet := false
	for _, c := range *calls {
		if c.name == "uci" && len(c.args) == 2 &&
			c.args[1] == "nikki.newsub.url=https://new.example.com/sub?token=supersecret" {
			foundURLSet = true
		}
	}
	if !foundURLSet {
		t.Fatalf("uci set for subscription URL not recorded: %+v", *calls)
	}
	// duplicate name refused
	body = callToolRPC(t, srv, "subscription_add",
		`{"name":"mysub","url":"https://x.example.com/sub"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("duplicate subscription must be refused: %s", body)
	}
	// injection-y name refused
	body = callToolRPC(t, srv, "subscription_add",
		`{"name":"a;rm -rf","url":"https://x.example.com/sub"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("bad section name must be refused: %s", body)
	}
}

func TestSubscriptionRemove(t *testing.T) {
	s, srv, calls, _ := manageServer(t, true)
	defer srv.Close()
	// current profile's subscription is protected
	body := callToolRPC(t, srv, "subscription_remove", `{"section_id":"mysub"}`)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "profile") {
		t.Fatalf("removing current subscription must be refused: %s", body)
	}
	// downloaded profile file is removed with the section
	subFile := filepath.Join(s.SubscriptionsDir, "backup.yaml")
	os.WriteFile(subFile, []byte("proxies: []"), 0644)
	body = callToolRPC(t, srv, "subscription_remove", `{"section_id":"backup"}`)
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"headers_removed":1`) {
		t.Fatalf("subscription_remove backup: %s", body)
	}
	if _, err := os.Stat(subFile); !os.IsNotExist(err) {
		t.Fatalf("subscription profile file should be removed")
	}
	// header of backup is @subscription_header[1]
	found := false
	for _, c := range *calls {
		if c.name == "uci" && len(c.args) == 2 && c.args[0] == "delete" &&
			c.args[1] == "nikki.@subscription_header[1]" {
			found = true
		}
	}
	if !found {
		t.Fatalf("header delete by type index not recorded: %+v", *calls)
	}
}

func TestProfileSwitch(t *testing.T) {
	s, srv, calls, _ := manageServer(t, true)
	defer srv.Close()
	os.WriteFile(s.StartedFlag, []byte(""), 0644)
	body := callToolRPC(t, srv, "profile_switch", `{"profile":"backup"}`)
	if !strings.Contains(body, `"profile":"subscription:backup"`) ||
		!strings.Contains(body, `"applied":true`) {
		t.Fatalf("profile_switch: %s", body)
	}
	restarted := false
	for _, c := range *calls {
		if c.name == s.NikkiInitPath && len(c.args) == 1 && c.args[0] == "restart" {
			restarted = true
		}
	}
	if !restarted {
		t.Fatalf("profile_switch should restart Nikki: %+v", *calls)
	}
	// unknown subscription refused
	body = callToolRPC(t, srv, "profile_switch", `{"profile":"subscription:nope"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("unknown profile must be refused: %s", body)
	}
	// missing file profile refused
	body = callToolRPC(t, srv, "profile_switch", `{"profile":"file:missing.yaml"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("missing file profile must be refused: %s", body)
	}
}

func TestProfileSwitchRollback(t *testing.T) {
	s, srv, calls, _ := manageServer(t, true)
	defer srv.Close()
	os.WriteFile(s.StartedFlag, []byte(""), 0644)
	// mihomo API unreachable -> health check fails -> rollback
	s.MihomoURLOver = "http://127.0.0.1:1"
	old := healthTimeout
	healthTimeout = 600 * time.Millisecond
	defer func() { healthTimeout = old }()
	body := callToolRPC(t, srv, "profile_switch", `{"profile":"backup"}`)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "回滚") {
		t.Fatalf("failed switch should roll back: %s", body)
	}
	rolledBack := false
	for _, c := range *calls {
		if c.name == "uci" && len(c.args) == 2 &&
			c.args[1] == "nikki.config.profile=subscription:mysub" {
			rolledBack = true
		}
	}
	if !rolledBack {
		t.Fatalf("rollback uci set not recorded: %+v", *calls)
	}
}

func TestMixinGetRedaction(t *testing.T) {
	s, srv, _, _ := manageServer(t, false)
	defer srv.Close()
	os.WriteFile(s.MixinPath, []byte(
		"secret: mysecretvalue\nauthentication:\n  - alice:wonderland\n"+
			"nikki-proxies:\n  - name: P\n    password: proxypass\n"+
			"external-ui-url: https://example.com/ui.zip?token=abc\n"), 0644)
	body := callToolRPC(t, srv, "mixin_get", `{}`)
	for _, leak := range []string{"mysecretvalue", "wonderland", "proxypass", "token=abc"} {
		if strings.Contains(body, leak) {
			t.Fatalf("mixin_get leaks %q: %s", leak, body)
		}
	}
	if !strings.Contains(body, "mixin_file_enabled") {
		t.Fatalf("mixin_get result: %s", body)
	}
}

func TestMixinSetValidationAndWrite(t *testing.T) {
	s, srv, calls, _ := manageServer(t, true)
	defer srv.Close()
	os.WriteFile(s.MixinPath, []byte("# old\n"), 0644)
	// invalid YAML: nothing written
	body := callToolRPC(t, srv, "mixin_set", `{"content":"INVALID: [unclosed"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("invalid YAML must be refused: %s", body)
	}
	if data, _ := os.ReadFile(s.MixinPath); string(data) != "# old\n" {
		t.Fatalf("mixin.yaml changed despite invalid YAML: %q", data)
	}
	// top-level list refused
	body = callToolRPC(t, srv, "mixin_set", `{"content":"- a\n- b\n"}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("top-level list must be refused: %s", body)
	}
	// valid write while Nikki stopped: backup + enable flag
	body = callToolRPC(t, srv, "mixin_set",
		`{"content":"experimental:\n  dialer-ip4p-convert: false\n"}`)
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"mixin_file_enabled_now":true`) {
		t.Fatalf("mixin_set: %s", body)
	}
	if data, _ := os.ReadFile(s.MixinPath + ".bak-mcp"); string(data) != "# old\n" {
		t.Fatalf("backup content wrong: %q", data)
	}
	enabled := false
	for _, c := range *calls {
		if c.name == "uci" && len(c.args) == 2 &&
			c.args[1] == "nikki.mixin.mixin_file_content=1" {
			enabled = true
		}
	}
	if !enabled {
		t.Fatalf("mixin_file_content should be enabled: %+v", *calls)
	}
}

func TestMixinSetRollbackOnRestartFailure(t *testing.T) {
	s, srv, _, _ := manageServer(t, true)
	defer srv.Close()
	os.WriteFile(s.MixinPath, []byte("# old\n"), 0644)
	os.WriteFile(s.StartedFlag, []byte(""), 0644)
	s.MihomoURLOver = "http://127.0.0.1:1" // health check will fail
	old := healthTimeout
	healthTimeout = 600 * time.Millisecond
	defer func() { healthTimeout = old }()
	body := callToolRPC(t, srv, "mixin_set", `{"content":"mode: global\n"}`)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "回滚") {
		t.Fatalf("mixin_set should roll back on restart failure: %s", body)
	}
	if data, _ := os.ReadFile(s.MixinPath); string(data) != "# old\n" {
		t.Fatalf("mixin.yaml not rolled back: %q", data)
	}
}

func TestConnectionsDetailCloseAndTraffic(t *testing.T) {
	_, srv, _, deleted := manageServer(t, true)
	defer srv.Close()
	body := callToolRPC(t, srv, "connections_detail", `{"host_contains":"youtube"}`)
	if !strings.Contains(body, "conn-1") || strings.Contains(body, "conn-2") ||
		!strings.Contains(body, "192.168.1.50") {
		t.Fatalf("connections_detail filter: %s", body)
	}
	body = callToolRPC(t, srv, "connections_detail", `{"source_ip":"192.168.1.60"}`)
	if !strings.Contains(body, "conn-2") || strings.Contains(body, "conn-1") {
		t.Fatalf("connections_detail source filter: %s", body)
	}
	body = callToolRPC(t, srv, "traffic_stats", `{}`)
	if !strings.Contains(body, "1000000") || !strings.Contains(body, "www.youtube.com") ||
		!strings.Contains(body, "192.168.1.50") {
		t.Fatalf("traffic_stats: %s", body)
	}
	body = callToolRPC(t, srv, "connection_close", `{"id":"conn-1"}`)
	if !strings.Contains(body, `"closed":"conn-1"`) {
		t.Fatalf("connection_close: %s", body)
	}
	if len(*deleted) != 1 || (*deleted)[0] != "conn-1" {
		t.Fatalf("DELETE /connections/conn-1 not recorded: %v", *deleted)
	}
	body = callToolRPC(t, srv, "connection_close", `{}`)
	if !strings.Contains(body, `"isError":true`) {
		t.Fatalf("connection_close without id must be refused: %s", body)
	}
}
