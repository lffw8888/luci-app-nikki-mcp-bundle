package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// mihomo external-controller discovery.
//
// Nikki (nikkinikki-org/OpenWrt-nikki) stores the API endpoint in UCI:
//   nikki.mixin.api_listen     e.g. [::]:9090   -> external-controller
//   nikki.mixin.api_tls_listen (optional)       -> external-controller-tls
//   nikki.mixin.api_secret                      -> secret
// (nikki/files/ucode/mixin.uc writes them into the generated profile.)
// Fallback: parse external-controller/secret from the generated runtime
// config /etc/nikki/run/config.yaml. Last resort: 127.0.0.1:9090, no secret.
// The secret is only used as an Authorization header, never returned.

type mihomoClient struct {
	base   string
	secret string
	hc     *http.Client
}

func (s *Server) mihomo() *mihomoClient {
	if s.MihomoURLOver != "" {
		return &mihomoClient{base: strings.TrimRight(s.MihomoURLOver, "/"), secret: s.MihomoSecOver, hc: s.HTTPClient}
	}
	base, secret := "", ""
	if sections, err := parseUCIFile(s.NikkiUCIPath); err == nil {
		if mixin := findSection(sections, "mixin", "mixin"); mixin != nil {
			secret = mixin.get("api_secret")
			if tls := mixin.get("api_tls_listen"); tls != "" {
				base = "https://" + loopbackAddr(tls)
			} else if listen := mixin.get("api_listen"); listen != "" {
				base = "http://" + loopbackAddr(listen)
			}
		}
	}
	if base == "" {
		base, secret = parseRunConfig(s.RunConfigPath)
	}
	if base == "" {
		base = "http://127.0.0.1:9090"
	}
	return &mihomoClient{base: base, secret: secret, hc: s.HTTPClient}
}

// loopbackAddr turns a listen address like [::]:9090 or 0.0.0.0:9090
// into a dialable loopback address.
func loopbackAddr(listen string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return "127.0.0.1:9090"
	}
	switch host {
	case "", "::", "0.0.0.0", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// parseRunConfig extracts external-controller / secret from the generated
// mihomo YAML with a deliberately tiny line parser (top-level keys only).
func parseRunConfig(path string) (base, secret string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var controller, tlsController string
	for _, line := range strings.Split(string(data), "\n") {
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `'"`)
		switch strings.TrimSpace(key) {
		case "external-controller":
			controller = val
		case "external-controller-tls":
			tlsController = val
		case "secret":
			secret = val
		}
	}
	if tlsController != "" {
		return "https://" + loopbackAddr(tlsController), secret
	}
	if controller != "" {
		return "http://" + loopbackAddr(controller), secret
	}
	return "", secret
}

func (c *mihomoClient) do(ctx context.Context, method, path string, query url.Values, payload any) (json.RawMessage, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if c.secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mihomo API 不可达（Nikki 是否在运行？）: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("mihomo API %s %s -> %d %s", method, path, resp.StatusCode, redactText(msg))
	}
	if len(data) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return data, nil
}

func (c *mihomoClient) get(ctx context.Context, path string, query url.Values, out any) error {
	raw, err := c.do(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("解析 mihomo 响应失败: %v", err)
		}
	}
	return nil
}
