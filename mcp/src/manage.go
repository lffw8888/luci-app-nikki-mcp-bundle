package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Management tools added in 1.1.0: subscription add/remove, profile
// switch, mixin.yaml read/write, connection detail/close, traffic
// stats. Write tools are gated by allow_write in callTool. Subscription
// URLs and other secrets are never echoed back.

var sectionNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func (s *Server) uciExec(ctx context.Context, args ...string) error {
	if _, err := s.Exec(ctx, "uci", args...); err != nil {
		return fmt.Errorf("uci %s 失败", strings.Join(args[:min(2, len(args))], " "))
	}
	return nil
}

func (s *Server) currentProfile() string {
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return ""
	}
	if cfg := findSection(sections, "config", "config"); cfg != nil {
		return cfg.get("profile")
	}
	return ""
}

func (s *Server) nikkiRunning() bool {
	_, err := os.Stat(s.StartedFlag)
	return err == nil
}

// waitHealthy polls until Nikki's started flag exists and the mihomo
// API answers, or the timeout passes.
func (s *Server) waitHealthy(ctx context.Context, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.nikkiRunning() {
			var ver map[string]any
			if err := s.mihomo().get(ctx, "/version", nil, &ver); err == nil {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// healthTimeout bounds restart verification; tests shorten it.
var healthTimeout = 25 * time.Second

func (s *Server) restartAndVerify(ctx context.Context) error {
	if _, err := s.Exec(ctx, s.NikkiInitPath, "restart"); err != nil {
		return fmt.Errorf("重启 Nikki 失败")
	}
	if !s.waitHealthy(ctx, healthTimeout) {
		return fmt.Errorf("重启后 Nikki 未在 %s 内恢复（started flag / mihomo API 无响应）", healthTimeout)
	}
	return nil
}

// --- subscription_add / subscription_remove ---

func validSubURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n\x00") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (s *Server) tSubscriptionAdd(ctx context.Context, args map[string]any) (any, error) {
	name := argStr(args, "name")
	subURL := argStr(args, "url")
	if !sectionNameRe.MatchString(name) {
		return nil, fmt.Errorf("订阅名称只能是 1-32 位字母/数字/下划线/连字符")
	}
	if !validSubURL(subURL) {
		return nil, fmt.Errorf("订阅 URL 不合法（需 http/https 完整链接）")
	}
	infoURL := argStr(args, "info_url")
	if infoURL != "" && !validSubURL(infoURL) {
		return nil, fmt.Errorf("info_url 不合法（需 http/https 完整链接）")
	}
	userAgent := argStr(args, "user_agent")
	if userAgent == "" {
		userAgent = "clash"
	}
	if len(userAgent) > 64 || strings.ContainsAny(userAgent, " \t\r\n\x00'\"") {
		return nil, fmt.Errorf("user_agent 不合法")
	}
	prefer := argStr(args, "prefer")
	if prefer == "" {
		prefer = "remote"
	}
	if prefer != "remote" && prefer != "local" {
		return nil, fmt.Errorf("prefer 只能是 remote/local")
	}
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	for _, sec := range sections {
		if sec.Name == name {
			return nil, fmt.Errorf("已存在同名 section: %s（换个名称，或先 subscription_remove 删除）", name)
		}
	}
	// UCI writes go through exec argument arrays; the URL is a single
	// argv entry, never shell-joined, and is not echoed in results.
	sets := [][2]string{
		{"nikki." + name, "subscription"},
		{"nikki." + name + ".url", subURL},
		{"nikki." + name + ".user_agent", userAgent},
		{"nikki." + name + ".prefer", prefer},
	}
	if infoURL != "" {
		sets = append(sets, [2]string{"nikki." + name + ".info_url", infoURL})
	}
	for _, kv := range sets {
		if err := s.uciExec(ctx, "set", kv[0]+"="+kv[1]); err != nil {
			// Best effort cleanup of a half-created section.
			s.Exec(ctx, "uci", "delete", "nikki."+name)
			s.Exec(ctx, "uci", "commit", "nikki")
			return nil, err
		}
	}
	if err := s.uciExec(ctx, "commit", "nikki"); err != nil {
		return nil, err
	}
	res := map[string]any{
		"ok": true, "section_id": name, "url_host": maskURL(subURL),
		"user_agent": userAgent, "prefer": prefer,
	}
	if argBool(args, "update") || args["update"] == nil {
		via, ok, uerr := s.doSubscriptionUpdate(ctx, name)
		res["update_via"] = via
		res["update_ok"] = ok && uerr == nil
		if uerr != nil || !ok {
			res["note"] = "订阅已创建，但首次下载未成功；检查 URL 后用 subscription_update 重试，或 subscription_remove 删除重加"
		}
	}
	if argBool(args, "switch") {
		sw, err := s.switchProfile(ctx, "subscription:"+name)
		if err != nil {
			res["switch_error"] = redactText(err.Error())
		} else {
			res["switched"] = sw
		}
	}
	return res, nil
}

func (s *Server) tSubscriptionRemove(ctx context.Context, args map[string]any) (any, error) {
	name := argStr(args, "section_id")
	if name == "" {
		name = argStr(args, "name")
	}
	if !sectionNameRe.MatchString(name) {
		return nil, fmt.Errorf("section_id 不合法")
	}
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	found := false
	for _, sec := range sections {
		if sec.Type == "subscription" && sec.Name == name {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("订阅 section 不存在: %s（用 subscriptions 工具查看）", name)
	}
	if s.currentProfile() == "subscription:"+name {
		return nil, fmt.Errorf("订阅 %s 正被当前 profile 使用，拒绝删除；先用 profile_switch 切到其他订阅/配置文件再删", name)
	}
	// Remove attached subscription_header sections first (anonymous
	// sections are addressed by type index; delete descending so
	// indexes do not shift under us).
	var headerIdx []int
	for _, sec := range sections {
		if sec.Type == "subscription_header" && sec.get("subscription") == name {
			headerIdx = append(headerIdx, sec.TypeIndex)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(headerIdx)))
	for _, i := range headerIdx {
		if err := s.uciExec(ctx, "delete", fmt.Sprintf("nikki.@subscription_header[%d]", i)); err != nil {
			return nil, err
		}
	}
	if err := s.uciExec(ctx, "delete", "nikki."+name); err != nil {
		return nil, err
	}
	if err := s.uciExec(ctx, "commit", "nikki"); err != nil {
		return nil, err
	}
	// The downloaded profile file holds node credentials; remove it too.
	fileRemoved := false
	if s.SubscriptionsDir != "" {
		if err := os.Remove(filepath.Join(s.SubscriptionsDir, name+".yaml")); err == nil {
			fileRemoved = true
		}
	}
	return map[string]any{
		"ok": true, "removed": name,
		"headers_removed": len(headerIdx), "profile_file_removed": fileRemoved,
	}, nil
}

// --- profile_switch ---

func (s *Server) switchProfile(ctx context.Context, profile string) (map[string]any, error) {
	prev := s.currentProfile()
	if err := s.uciExec(ctx, "set", "nikki.config.profile="+profile); err != nil {
		return nil, err
	}
	if err := s.uciExec(ctx, "commit", "nikki"); err != nil {
		return nil, err
	}
	res := map[string]any{"ok": true, "profile": profile, "previous": prev, "applied": false}
	if !s.nikkiRunning() {
		res["note"] = "Nikki 当前未运行，已写入配置，下次启动生效"
		return res, nil
	}
	if err := s.restartAndVerify(ctx); err != nil {
		// Roll back to the previous profile and restart again so the
		// router is not left without a working proxy.
		if prev != "" {
			s.Exec(ctx, "uci", "set", "nikki.config.profile="+prev)
			s.Exec(ctx, "uci", "commit", "nikki")
			s.Exec(ctx, s.NikkiInitPath, "restart")
		}
		return nil, fmt.Errorf("切换到 %s 后 Nikki 未恢复，已回滚到 %s: %v", profile, prev, err)
	}
	res["applied"] = true
	return res, nil
}

func (s *Server) tProfileSwitch(ctx context.Context, args map[string]any) (any, error) {
	profile := argStr(args, "profile")
	if profile == "" {
		return nil, fmt.Errorf("缺少参数 profile（subscription:<名称> 或 file:<文件名>.yaml）")
	}
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	// Bare name: resolve to a subscription section if one exists,
	// otherwise treat it as a profile file name.
	if !strings.Contains(profile, ":") {
		resolved := ""
		for _, sec := range sections {
			if sec.Type == "subscription" && sec.Name == profile {
				resolved = "subscription:" + profile
			}
		}
		if resolved == "" {
			resolved = "file:" + profile
		}
		profile = resolved
	}
	if !profileVal(profile) {
		return nil, fmt.Errorf("profile 格式不合法（subscription:<名称> 或 file:<文件名>.yaml）")
	}
	switch {
	case strings.HasPrefix(profile, "subscription:"):
		name := strings.TrimPrefix(profile, "subscription:")
		found := false
		for _, sec := range sections {
			if sec.Type == "subscription" && sec.Name == name {
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("订阅不存在: %s（用 subscriptions 工具查看，或先 subscription_add）", name)
		}
	case strings.HasPrefix(profile, "file:"):
		name := strings.TrimPrefix(profile, "file:")
		if s.ProfilesDir == "" {
			return nil, fmt.Errorf("未配置 profiles 目录")
		}
		if _, err := os.Stat(filepath.Join(s.ProfilesDir, name)); err != nil {
			return nil, fmt.Errorf("配置文件不存在: /etc/nikki/profiles/%s", name)
		}
	}
	if profile == s.currentProfile() && !argBool(args, "force") {
		return map[string]any{"ok": true, "profile": profile, "applied": false,
			"note": "已经是当前 profile，未做切换（force=true 可强制重启应用）"}, nil
	}
	return s.switchProfile(ctx, profile)
}

// --- mixin_get / mixin_set ---

const maxMixinBytes = 256 << 10

var mixinSensitiveLineRe = regexp.MustCompile(
	`(?i)^(\s*-?\s*[A-Za-z0-9_-]*(?:password|passwd|secret|token|api[_-]?key|authorization)[A-Za-z0-9_-]*\s*:\s*).+$`)

func redactMixin(content string) string {
	lines := strings.Split(content, "\n")
	inAuth := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "authentication:") {
			inAuth = true
			lines[i] = redactText(line)
			continue
		}
		if inAuth {
			if strings.HasPrefix(trimmed, "- ") {
				// authentication entries are "user:pass" list items.
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
				lines[i] = indent + "- ***"
				continue
			}
			if trimmed != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
				inAuth = false
			}
		}
		if mixinSensitiveLineRe.MatchString(line) {
			lines[i] = mixinSensitiveLineRe.ReplaceAllString(line, "${1}***")
			continue
		}
		lines[i] = redactText(line)
	}
	return strings.Join(lines, "\n")
}

func (s *Server) tMixinGet() (any, error) {
	data, err := os.ReadFile(s.MixinPath)
	if err != nil {
		return nil, fmt.Errorf("读取 mixin.yaml 失败（文件不存在？）")
	}
	content := redactMixin(string(data))
	truncated := false
	if len(content) > 64<<10 {
		content = content[:64<<10]
		truncated = true
	}
	enabled := false
	if sections, err := parseUCIFile(s.NikkiUCIPath); err == nil {
		if mixin := findSection(sections, "mixin", "mixin"); mixin != nil {
			enabled = mixin.get("mixin_file_content") == "1"
		}
	}
	return map[string]any{
		"path": "/etc/nikki/mixin.yaml", "size": len(data),
		"mixin_file_enabled": enabled,
		"content":            content, "truncated": truncated,
		"note": "敏感键值已打码；mixin_file_enabled=false 时此文件不参与合并，mixin_set 写入时会自动开启",
	}, nil
}

// validateMixinYAML checks syntax and that the top level is a mapping
// (or empty) using yq, which Nikki itself depends on.
func (s *Server) validateMixinYAML(ctx context.Context, content string) error {
	tmp, err := os.CreateTemp("", "nikki-mcp-mixin-*.yaml")
	if err != nil {
		return fmt.Errorf("创建临时文件失败")
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return fmt.Errorf("写临时文件失败")
	}
	tmp.Close()
	out, err := s.Exec(ctx, "yq", "-M", "type", tmp.Name())
	if err != nil {
		return fmt.Errorf("YAML 语法校验失败，未写入: %s",
			strings.TrimSpace(redactText(firstLine(out))))
	}
	switch strings.TrimSpace(out) {
	case "!!map", "!!null":
		return nil
	default:
		return fmt.Errorf("mixin.yaml 顶层必须是 YAML 映射（key: value），当前为 %s，未写入",
			strings.TrimSpace(out))
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".nikki-mcp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (s *Server) tMixinSet(ctx context.Context, args map[string]any) (any, error) {
	content, ok := args["content"].(string)
	if !ok {
		return nil, fmt.Errorf("缺少参数 content（mixin.yaml 全文）")
	}
	if len(content) > maxMixinBytes {
		return nil, fmt.Errorf("content 过大（%d 字节，上限 %d）", len(content), maxMixinBytes)
	}
	if strings.ContainsRune(content, '\x00') {
		return nil, fmt.Errorf("content 含非法字符")
	}
	if err := s.validateMixinYAML(ctx, content); err != nil {
		return nil, err
	}
	// Back up the current file before touching anything.
	var backup []byte
	perm := os.FileMode(0644)
	if old, err := os.ReadFile(s.MixinPath); err == nil {
		backup = old
		if st, err := os.Stat(s.MixinPath); err == nil {
			perm = st.Mode().Perm()
		}
		if err := writeFileAtomic(s.MixinPath+".bak-mcp", old, 0600); err != nil {
			return nil, fmt.Errorf("备份 mixin.yaml 失败，未写入")
		}
	}
	// mixin.yaml only participates when mixin.mixin_file_content=1.
	prevEnabled := ""
	if sections, err := parseUCIFile(s.NikkiUCIPath); err == nil {
		if mixin := findSection(sections, "mixin", "mixin"); mixin != nil {
			prevEnabled = mixin.get("mixin_file_content")
		}
	}
	enabledNow := false
	if prevEnabled != "1" {
		if err := s.uciExec(ctx, "set", "nikki.mixin.mixin_file_content=1"); err != nil {
			return nil, err
		}
		if err := s.uciExec(ctx, "commit", "nikki"); err != nil {
			return nil, err
		}
		enabledNow = true
	}
	if err := writeFileAtomic(s.MixinPath, []byte(content), perm); err != nil {
		return nil, fmt.Errorf("写入 mixin.yaml 失败")
	}
	res := map[string]any{
		"ok": true, "size": len(content), "applied": false,
		"backup": "/etc/nikki/mixin.yaml.bak-mcp", "mixin_file_enabled_now": enabledNow,
	}
	if !s.nikkiRunning() {
		res["note"] = "Nikki 当前未运行，已写入，下次启动生效"
		return res, nil
	}
	if err := s.restartAndVerify(ctx); err != nil {
		// Roll back file and the enable flag, then restart again.
		if backup != nil {
			writeFileAtomic(s.MixinPath, backup, perm)
		}
		if enabledNow {
			prev := prevEnabled
			if prev == "" {
				prev = "0"
			}
			s.Exec(ctx, "uci", "set", "nikki.mixin.mixin_file_content="+prev)
			s.Exec(ctx, "uci", "commit", "nikki")
		}
		s.Exec(ctx, s.NikkiInitPath, "restart")
		return nil, fmt.Errorf("新 mixin 导致 Nikki 未恢复，已回滚备份并重启: %v", err)
	}
	res["applied"] = true
	return res, nil
}

// --- connections_detail / connection_close / traffic_stats ---

type connEntry struct {
	ID       string `json:"id"`
	Metadata struct {
		Host            string `json:"host"`
		DestinationIP   string `json:"destinationIP"`
		DestinationPort string `json:"destinationPort"`
		SourceIP        string `json:"sourceIP"`
		SourcePort      string `json:"sourcePort"`
		Network         string `json:"network"`
		Type            string `json:"type"`
		InboundName     string `json:"inboundName"`
		Process         string `json:"process"`
	} `json:"metadata"`
	Upload   int64    `json:"upload"`
	Download int64    `json:"download"`
	Start    string   `json:"start"`
	Chains   []string `json:"chains"`
	Rule     string   `json:"rule"`
	RulePay  string   `json:"rulePayload"`
}

func (s *Server) fetchConnections(ctx context.Context) (upTotal, downTotal int64, conns []connEntry, err error) {
	var resp struct {
		DownloadTotal int64       `json:"downloadTotal"`
		UploadTotal   int64       `json:"uploadTotal"`
		Connections   []connEntry `json:"connections"`
	}
	if err := s.mihomo().get(ctx, "/connections", nil, &resp); err != nil {
		return 0, 0, nil, err
	}
	return resp.UploadTotal, resp.DownloadTotal, resp.Connections, nil
}

func connHost(c connEntry) string {
	if c.Metadata.Host != "" {
		return c.Metadata.Host
	}
	return c.Metadata.DestinationIP
}

func (s *Server) tConnectionsDetail(ctx context.Context, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 50, 1, 200)
	hostFilter := strings.ToLower(argStr(args, "host_contains"))
	sourceIP := argStr(args, "source_ip")
	chainFilter := strings.ToLower(argStr(args, "chain_contains"))
	_, _, conns, err := s.fetchConnections(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var out []map[string]any
	matched := 0
	for _, c := range conns {
		if hostFilter != "" && !strings.Contains(strings.ToLower(connHost(c)), hostFilter) {
			continue
		}
		if sourceIP != "" && c.Metadata.SourceIP != sourceIP {
			continue
		}
		if chainFilter != "" &&
			!strings.Contains(strings.ToLower(strings.Join(c.Chains, " ")), chainFilter) {
			continue
		}
		matched++
		if len(out) >= limit {
			continue
		}
		item := map[string]any{
			"id": c.ID, "host": connHost(c),
			"destination": c.Metadata.DestinationIP + ":" + c.Metadata.DestinationPort,
			"source":      c.Metadata.SourceIP + ":" + c.Metadata.SourcePort,
			"network":     c.Metadata.Network, "type": c.Metadata.Type,
			"inbound": c.Metadata.InboundName,
			"rule":    c.Rule, "rule_payload": c.RulePay,
			"chains": c.Chains, "upload": c.Upload, "download": c.Download,
			"start": c.Start,
		}
		if t, err := time.Parse(time.RFC3339, c.Start); err == nil {
			item["duration_sec"] = int(now.Sub(t).Seconds())
		}
		out = append(out, item)
	}
	if out == nil {
		out = []map[string]any{}
	}
	return map[string]any{
		"total": len(conns), "matched": matched, "returned": len(out),
		"connections": out,
	}, nil
}

func (s *Server) tConnectionClose(ctx context.Context, args map[string]any) (any, error) {
	id := argStr(args, "id")
	if id == "" {
		return nil, fmt.Errorf("缺少参数 id（用 connections_detail 查看；关全部用 close_connections）")
	}
	if strings.ContainsAny(id, "/\\ \t\r\n") {
		return nil, fmt.Errorf("连接 id 不合法")
	}
	_, err := s.mihomo().do(ctx, http.MethodDelete, "/connections/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "closed": id}, nil
}

func topBytes(m map[string]int64, n int) []map[string]any {
	type kv struct {
		k string
		v int64
	}
	var list []kv
	for k, v := range m {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	if len(list) > n {
		list = list[:n]
	}
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		out = append(out, map[string]any{"name": e.k, "bytes": e.v})
	}
	return out
}

func (s *Server) tTrafficStats(ctx context.Context, args map[string]any) (any, error) {
	top := argInt(args, "top", 10, 1, 50)
	upTotal, downTotal, conns, err := s.fetchConnections(ctx)
	if err != nil {
		return nil, err
	}
	var curUp, curDown int64
	byHost, bySource, byChain := map[string]int64{}, map[string]int64{}, map[string]int64{}
	for _, c := range conns {
		bytes := c.Upload + c.Download
		curUp += c.Upload
		curDown += c.Download
		byHost[connHost(c)] += bytes
		if c.Metadata.SourceIP != "" {
			bySource[c.Metadata.SourceIP] += bytes
		}
		if len(c.Chains) > 0 {
			byChain[c.Chains[len(c.Chains)-1]] += bytes
		}
	}
	return map[string]any{
		"core_total": map[string]any{
			"upload": upTotal, "download": downTotal,
			"note": "mihomo 核心自本次启动以来的累计流量（downloadTotal/uploadTotal）",
		},
		"current_connections": map[string]any{
			"count": len(conns), "upload": curUp, "download": curDown,
			"note": "当前存活连接的累计流量；已关闭连接不在内",
		},
		"by_host_bytes":    topBytes(byHost, top),
		"by_source_bytes":  topBytes(bySource, top),
		"by_chain_bytes":   topBytes(byChain, top),
		"aggregation_note": "by_* 按当前存活连接的 upload+download 聚合",
	}, nil
}
