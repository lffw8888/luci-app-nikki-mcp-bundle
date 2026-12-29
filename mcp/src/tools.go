package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Write       bool           `json:"-"`
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}
func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

var tools = []toolDef{
	{Name: "nikki_status", Description: "Nikki 服务状态：是否运行、mihomo 版本/模式/端口、当前配置文件、插件与内核版本",
		InputSchema: schema(map[string]any{})},
	{Name: "proxy_groups", Description: "列出所有策略组及当前选择、节点数量",
		InputSchema: schema(map[string]any{})},
	{Name: "proxy_nodes", Description: "列出某策略组内的节点及最近延迟历史",
		InputSchema: schema(map[string]any{"group": strProp("策略组名称")}, "group")},
	{Name: "proxy_delay", Description: "测延迟：给 group 测整组，给 name 测单个节点（毫秒，0/超时表示不通）",
		InputSchema: schema(map[string]any{
			"group": strProp("策略组名称（与 name 二选一）"), "name": strProp("节点名称"),
			"url":        strProp("测速 URL，默认 http://www.gstatic.com/generate_204"),
			"timeout_ms": intProp("超时毫秒，默认 5000，范围 500-30000")})},
	{Name: "connections", Description: "当前连接摘要：总数、流量、按规则/链路/目标域名聚合（不返回全部连接原文）",
		InputSchema: schema(map[string]any{"top": intProp("聚合榜单条数，默认 10，上限 50")})},
	{Name: "rules", Description: "规则列表（可 limit 截断）",
		InputSchema: schema(map[string]any{"limit": intProp("最多返回条数，默认 200，上限 2000")})},
	{Name: "providers", Description: "proxy/rule provider 列表与更新时间",
		InputSchema: schema(map[string]any{})},
	{Name: "subscriptions", Description: "Nikki 订阅列表：名称、域名（URL 打码）、更新时间、用量、是否当前使用",
		InputSchema: schema(map[string]any{})},
	{Name: "nikki_config", Description: "Nikki UCI 配置（脱敏：订阅 URL、密码、secret、token 一律打码）",
		InputSchema: schema(map[string]any{})},
	{Name: "nikki_logs", Description: "Nikki 最近日志（app.log + core.log，已脱敏）",
		InputSchema: schema(map[string]any{"lines": intProp("行数，默认 100，上限 500")})},
	{Name: "connections_detail", Description: "连接细查：逐条连接详情（目标/源/规则/链路/流量/时长），可按域名、源 IP、链路过滤",
		InputSchema: schema(map[string]any{
			"host_contains":  strProp("目标域名包含（不区分大小写）"),
			"source_ip":      strProp("源 IP 精确匹配，如 192.168.1.50"),
			"chain_contains": strProp("链路节点名包含（不区分大小写）"),
			"limit":          intProp("最多返回条数，默认 50，上限 200")})},
	{Name: "traffic_stats", Description: "流量统计：核心自启动累计总量 + 当前存活连接累计，按域名/源设备/链路聚合 Top N（字节）",
		InputSchema: schema(map[string]any{"top": intProp("聚合榜单条数，默认 10，上限 50")})},
	{Name: "mixin_get", Description: "读取 /etc/nikki/mixin.yaml（敏感键值打码），并报告 mixin 文件是否已启用合并",
		InputSchema: schema(map[string]any{})},

	{Name: "proxy_select", Description: "【写】为策略组选择节点", Write: true,
		InputSchema: schema(map[string]any{"group": strProp("策略组名称"), "name": strProp("节点名称")}, "group", "name")},
	{Name: "set_mode", Description: "【写】切换运行模式 rule/global/direct（运行时生效，重启后以配置为准）", Write: true,
		InputSchema: schema(map[string]any{"mode": strProp("rule | global | direct")}, "mode")},
	{Name: "provider_update", Description: "【写】更新一个 proxy provider", Write: true,
		InputSchema: schema(map[string]any{"name": strProp("provider 名称")}, "name")},
	{Name: "subscription_update", Description: "【写】触发 Nikki 更新指定订阅（section_id 见 subscriptions 工具）", Write: true,
		InputSchema: schema(map[string]any{"section_id": strProp("订阅的 UCI section 名称")}, "section_id")},
	{Name: "service_control", Description: "【写】控制 Nikki 服务 start/stop/restart/reload", Write: true,
		InputSchema: schema(map[string]any{"action": strProp("start | stop | restart | reload")}, "action")},
	{Name: "config_set", Description: "【写】修改白名单内的 Nikki UCI 配置键；apply=true 时自动重启 Nikki 生效", Write: true,
		InputSchema: schema(map[string]any{
			"key":   strProp("section.option，如 proxy.tcp_mode；白名单见工具说明"),
			"value": map[string]any{"description": "新值（字符串/布尔/数字）"},
			"apply": boolProp("是否立即重启 Nikki 生效，默认 false")}, "key", "value")},
	{Name: "close_connections", Description: "【写】关闭连接：不给 id 关全部，给 id 关单个", Write: true,
		InputSchema: schema(map[string]any{"id": strProp("连接 id（可选）")})},
	{Name: "connection_close", Description: "【写】按 id 关闭单个连接（id 见 connections_detail）", Write: true,
		InputSchema: schema(map[string]any{"id": strProp("连接 id")}, "id")},
	{Name: "subscription_add", Description: "【写】新增订阅：创建 UCI subscription section 并首次下载；URL 不回显。switch=true 时下载后切换为当前 profile", Write: true,
		InputSchema: schema(map[string]any{
			"name":       strProp("订阅名称（1-32 位字母/数字/下划线/连字符，作 section 名）"),
			"url":        strProp("订阅 URL（http/https）"),
			"info_url":   strProp("订阅信息 URL（可选）"),
			"user_agent": strProp("User-Agent，默认 clash（可填 clash.meta/mihomo）"),
			"prefer":     strProp("remote（默认，每次启动重新下载）| local"),
			"update":     boolProp("创建后立即下载，默认 true"),
			"switch":     boolProp("下载后切换为当前 profile 并重启生效，默认 false")}, "name", "url")},
	{Name: "subscription_remove", Description: "【写】删除订阅 section 及其 header 与已下载文件；正被当前 profile 使用的拒绝删除", Write: true,
		InputSchema: schema(map[string]any{"section_id": strProp("订阅的 UCI section 名称")}, "section_id")},
	{Name: "profile_switch", Description: "【写】切换当前 profile（subscription:<名称> 或 file:<文件名>.yaml，也可只给名称）；运行中自动重启验证，失败回滚", Write: true,
		InputSchema: schema(map[string]any{
			"profile": strProp("subscription:<名称> | file:<文件名>.yaml | 订阅名"),
			"force":   boolProp("已是当前 profile 时也强制重启应用")}, "profile")},
	{Name: "mixin_set", Description: "【写】整文件替换 /etc/nikki/mixin.yaml：YAML 校验、自动备份、自动开启 mixin 文件合并、重启验证、失败自动回滚", Write: true,
		InputSchema: schema(map[string]any{
			"content": strProp("mixin.yaml 全文（顶层 YAML 映射，上限 256KB）")}, "content")},
}

func toolDefs() []toolDef { return tools }

func findTool(name string) *toolDef {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

func (s *Server) callTool(ctx context.Context, name string, args map[string]any) map[string]any {
	def := findTool(name)
	if def == nil {
		return toolError("未知工具: " + name)
	}
	if def.Write && !s.AllowWrite {
		return toolError("写工具已被禁用：请在 LuCI「服务 → Nikki MCP」打开 allow_write（允许写操作）后重试。当前为只读模式。")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var (
		out any
		err error
	)
	switch name {
	case "nikki_status":
		out, err = s.tStatus(ctx)
	case "proxy_groups":
		out, err = s.tProxyGroups(ctx)
	case "proxy_nodes":
		out, err = s.tProxyNodes(ctx, args)
	case "proxy_delay":
		out, err = s.tProxyDelay(ctx, args)
	case "connections":
		out, err = s.tConnections(ctx, args)
	case "rules":
		out, err = s.tRules(ctx, args)
	case "providers":
		out, err = s.tProviders(ctx)
	case "subscriptions":
		out, err = s.tSubscriptions()
	case "nikki_config":
		out, err = s.tNikkiConfig()
	case "nikki_logs":
		out, err = s.tLogs(ctx, args)
	case "proxy_select":
		out, err = s.tProxySelect(ctx, args)
	case "set_mode":
		out, err = s.tSetMode(ctx, args)
	case "provider_update":
		out, err = s.tProviderUpdate(ctx, args)
	case "subscription_update":
		out, err = s.tSubscriptionUpdate(ctx, args)
	case "service_control":
		out, err = s.tServiceControl(ctx, args)
	case "config_set":
		out, err = s.tConfigSet(ctx, args)
	case "close_connections":
		out, err = s.tCloseConnections(ctx, args)
	case "connections_detail":
		out, err = s.tConnectionsDetail(ctx, args)
	case "traffic_stats":
		out, err = s.tTrafficStats(ctx, args)
	case "mixin_get":
		out, err = s.tMixinGet()
	case "connection_close":
		out, err = s.tConnectionClose(ctx, args)
	case "subscription_add":
		out, err = s.tSubscriptionAdd(ctx, args)
	case "subscription_remove":
		out, err = s.tSubscriptionRemove(ctx, args)
	case "profile_switch":
		out, err = s.tProfileSwitch(ctx, args)
	case "mixin_set":
		out, err = s.tMixinSet(ctx, args)
	}
	if err != nil {
		return toolError(redactText(err.Error()))
	}
	return toolResult(out, false)
}

// --- argument helpers ---

func argStr(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func argInt(args map[string]any, key string, def, min, max int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	n := int(v)
	if n < min {
		n = min
	}
	if n > max {
		n = max
	}
	return n
}

func argBool(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

// --- read tools ---

func (s *Server) tStatus(ctx context.Context) (any, error) {
	res := map[string]any{}
	if _, err := os.Stat(s.StartedFlag); err == nil {
		res["nikki_running"] = true
	} else {
		res["nikki_running"] = false
	}
	if sections, err := parseUCIFile(s.NikkiUCIPath); err == nil {
		if cfg := findSection(sections, "config", "config"); cfg != nil {
			res["enabled"] = cfg.get("enabled") == "1"
			res["profile"] = cfg.get("profile")
			res["core_only"] = cfg.get("core_only") == "1"
		}
		if proxy := findSection(sections, "proxy", "proxy"); proxy != nil {
			res["transparent_proxy"] = map[string]any{
				"enabled":  proxy.get("enabled") == "1",
				"tcp_mode": proxy.get("tcp_mode"),
				"udp_mode": proxy.get("udp_mode"),
			}
		}
	} else {
		res["nikki_config_error"] = "未找到 /etc/config/nikki（Nikki 是否已安装？）"
	}
	// luci.nikki version (app + core), best effort
	if out, err := s.Exec(ctx, "ubus", "call", "luci.nikki", "version"); err == nil {
		var v map[string]any
		if json.Unmarshal([]byte(out), &v) == nil {
			res["versions"] = v
		}
	}
	c := s.mihomo()
	var ver map[string]any
	if err := c.get(ctx, "/version", nil, &ver); err == nil {
		res["mihomo"] = ver
		var cfg map[string]any
		if err := c.get(ctx, "/configs", nil, &cfg); err == nil {
			res["runtime"] = map[string]any{
				"mode": cfg["mode"], "mixed_port": cfg["mixed-port"],
				"allow_lan": cfg["allow-lan"], "ipv6": cfg["ipv6"],
				"log_level": cfg["log-level"],
			}
		}
	} else {
		res["mihomo_error"] = err.Error()
	}
	res["allow_write"] = s.AllowWrite
	return res, nil
}

type proxyEntry struct {
	Type    string   `json:"type"`
	Now     string   `json:"now"`
	All     []string `json:"all"`
	History []struct {
		Time  string `json:"time"`
		Delay int    `json:"delay"`
	} `json:"history"`
	UDP bool `json:"udp"`
}

var groupTypes = map[string]bool{
	"Selector": true, "URLTest": true, "Fallback": true,
	"LoadBalance": true, "Relay": true,
}

func (s *Server) allProxies(ctx context.Context) (map[string]proxyEntry, error) {
	var resp struct {
		Proxies map[string]proxyEntry `json:"proxies"`
	}
	err := s.mihomo().get(ctx, "/proxies", nil, &resp)
	return resp.Proxies, err
}

func (s *Server) tProxyGroups(ctx context.Context) (any, error) {
	proxies, err := s.allProxies(ctx)
	if err != nil {
		return nil, err
	}
	var groups []map[string]any
	for name, p := range proxies {
		if groupTypes[p.Type] {
			groups = append(groups, map[string]any{
				"name": name, "type": p.Type, "now": p.Now, "nodes": len(p.All),
			})
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i]["name"].(string) < groups[j]["name"].(string) })
	return map[string]any{"groups": groups}, nil
}

func (s *Server) tProxyNodes(ctx context.Context, args map[string]any) (any, error) {
	group := argStr(args, "group")
	if group == "" {
		return nil, fmt.Errorf("缺少参数 group")
	}
	proxies, err := s.allProxies(ctx)
	if err != nil {
		return nil, err
	}
	g, ok := proxies[group]
	if !ok {
		return nil, fmt.Errorf("策略组不存在: %s", group)
	}
	nodes := make([]map[string]any, 0, len(g.All))
	for _, name := range g.All {
		n := map[string]any{"name": name, "selected": name == g.Now}
		if p, ok := proxies[name]; ok {
			n["type"] = p.Type
			if len(p.History) > 0 {
				last := p.History[len(p.History)-1]
				n["last_delay_ms"] = last.Delay
				n["last_test"] = last.Time
			}
		}
		nodes = append(nodes, n)
	}
	return map[string]any{"group": group, "type": g.Type, "now": g.Now, "nodes": nodes}, nil
}

func (s *Server) tProxyDelay(ctx context.Context, args map[string]any) (any, error) {
	group, name := argStr(args, "group"), argStr(args, "name")
	if group == "" && name == "" {
		return nil, fmt.Errorf("group 与 name 至少给一个")
	}
	testURL := argStr(args, "url")
	if testURL == "" {
		testURL = "http://www.gstatic.com/generate_204"
	}
	if u, err := url.Parse(testURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("测速 URL 不合法")
	}
	timeout := argInt(args, "timeout_ms", 5000, 500, 30000)
	q := url.Values{"url": {testURL}, "timeout": {strconv.Itoa(timeout)}}
	c := s.mihomo()
	if group != "" {
		var res map[string]int
		if err := c.get(ctx, "/group/"+url.PathEscape(group)+"/delay", q, &res); err != nil {
			return nil, err
		}
		return map[string]any{"group": group, "delay_ms": res}, nil
	}
	var res struct {
		Delay int `json:"delay"`
	}
	if err := c.get(ctx, "/proxies/"+url.PathEscape(name)+"/delay", q, &res); err != nil {
		return nil, err
	}
	return map[string]any{"name": name, "delay_ms": res.Delay}, nil
}

func (s *Server) tConnections(ctx context.Context, args map[string]any) (any, error) {
	top := argInt(args, "top", 10, 1, 50)
	upTotal, downTotal, conns, err := s.fetchConnections(ctx)
	if err != nil {
		return nil, err
	}
	byRule, byChain, byHost := map[string]int{}, map[string]int{}, map[string]int{}
	for _, conn := range conns {
		rule := conn.Rule
		if conn.RulePay != "" {
			rule += "(" + conn.RulePay + ")"
		}
		byRule[rule]++
		if len(conn.Chains) > 0 {
			byChain[conn.Chains[len(conn.Chains)-1]]++
		}
		byHost[connHost(conn)]++
	}
	return map[string]any{
		"total": len(conns), "upload_total": upTotal,
		"download_total": downTotal,
		"by_rule":        topN(byRule, top), "by_chain": topN(byChain, top),
		"by_host": topN(byHost, top),
	}, nil
}

func topN(m map[string]int, n int) []map[string]any {
	type kv struct {
		k string
		v int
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
		out = append(out, map[string]any{"name": e.k, "count": e.v})
	}
	return out
}

func (s *Server) tRules(ctx context.Context, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 200, 1, 2000)
	var resp struct {
		Rules []map[string]any `json:"rules"`
	}
	if err := s.mihomo().get(ctx, "/rules", nil, &resp); err != nil {
		return nil, err
	}
	total := len(resp.Rules)
	if total > limit {
		resp.Rules = resp.Rules[:limit]
	}
	return map[string]any{"total": total, "returned": len(resp.Rules), "rules": resp.Rules}, nil
}

func (s *Server) tProviders(ctx context.Context) (any, error) {
	c := s.mihomo()
	out := map[string]any{}
	for _, kind := range []string{"proxies", "rules"} {
		var resp struct {
			Providers map[string]struct {
				Name        string `json:"name"`
				Type        string `json:"type"`
				VehicleType string `json:"vehicleType"`
				UpdatedAt   string `json:"updatedAt"`
				Proxies     []any  `json:"proxies"`
				RuleCount   int    `json:"ruleCount"`
			} `json:"providers"`
		}
		if err := c.get(ctx, "/providers/"+kind, nil, &resp); err != nil {
			out[kind+"_error"] = err.Error()
			continue
		}
		var list []map[string]any
		for _, p := range resp.Providers {
			item := map[string]any{
				"name": p.Name, "type": p.Type, "vehicle": p.VehicleType,
				"updated_at": p.UpdatedAt,
			}
			if kind == "proxies" {
				item["nodes"] = len(p.Proxies)
			} else {
				item["rules"] = p.RuleCount
			}
			list = append(list, item)
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["name"].(string) < list[j]["name"].(string) })
		out[kind] = list
	}
	return out, nil
}

func (s *Server) tSubscriptions() (any, error) {
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	current := ""
	if cfg := findSection(sections, "config", "config"); cfg != nil {
		current = cfg.get("profile")
	}
	var subs []map[string]any
	for _, sec := range sections {
		if sec.Type != "subscription" {
			continue
		}
		subs = append(subs, map[string]any{
			"section_id": sec.Name,
			"url_host":   maskURL(sec.get("url")),
			"update_at":  sec.get("update"),
			"success":    sec.get("success"),
			"used":       sec.get("used"),
			"total":      sec.get("total"),
			"expire":     sec.get("expire"),
			"current":    current == "subscription:"+sec.Name,
		})
	}
	return map[string]any{"profile": current, "subscriptions": subs}, nil
}

func (s *Server) tNikkiConfig() (any, error) {
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	out := make([]map[string]any, 0, len(sections))
	for _, sec := range sections {
		opts := map[string]any{}
		for k, vals := range sec.Options {
			redacted := make([]string, len(vals))
			for i, v := range vals {
				redacted[i] = redactOption(sec.Type, k, v)
			}
			if len(redacted) == 1 {
				opts[k] = redacted[0]
			} else {
				opts[k] = redacted
			}
		}
		out = append(out, map[string]any{"type": sec.Type, "name": sec.Name, "options": opts})
	}
	return map[string]any{"sections": out}, nil
}

func tailLines(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func (s *Server) tLogs(ctx context.Context, args map[string]any) (any, error) {
	n := argInt(args, "lines", 100, 1, 500)
	out := map[string]any{}
	for name, path := range map[string]string{"app": s.AppLogPath, "core": s.CoreLogPath} {
		lines := tailLines(path, n)
		for i := range lines {
			lines[i] = redactText(lines[i])
		}
		out[name] = lines
	}
	if out["app"] == nil && out["core"] == nil {
		if text, err := s.Exec(ctx, "logread", "-e", "nikki"); err == nil {
			lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
			if len(lines) > n {
				lines = lines[len(lines)-n:]
			}
			for i := range lines {
				lines[i] = redactText(lines[i])
			}
			out["logread"] = lines
		}
	}
	return out, nil
}

// --- write tools ---

func (s *Server) tProxySelect(ctx context.Context, args map[string]any) (any, error) {
	group, name := argStr(args, "group"), argStr(args, "name")
	if group == "" || name == "" {
		return nil, fmt.Errorf("缺少参数 group/name")
	}
	_, err := s.mihomo().do(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), nil,
		map[string]any{"name": name})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "group": group, "now": name}, nil
}

func (s *Server) tSetMode(ctx context.Context, args map[string]any) (any, error) {
	mode := argStr(args, "mode")
	if mode != "rule" && mode != "global" && mode != "direct" {
		return nil, fmt.Errorf("mode 只能是 rule/global/direct")
	}
	_, err := s.mihomo().do(ctx, http.MethodPatch, "/configs", nil, map[string]any{"mode": mode})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "mode": mode,
		"note": "运行时生效；Nikki 重启后以 mixin.mode 配置为准"}, nil
}

func (s *Server) tProviderUpdate(ctx context.Context, args map[string]any) (any, error) {
	name := argStr(args, "name")
	if name == "" {
		return nil, fmt.Errorf("缺少参数 name")
	}
	_, err := s.mihomo().do(ctx, http.MethodPut, "/providers/proxies/"+url.PathEscape(name), nil, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "provider": name}, nil
}

// doSubscriptionUpdate triggers Nikki's subscription download via ubus,
// falling back to the init script. Returns (via, success, error).
func (s *Server) doSubscriptionUpdate(ctx context.Context, sectionID string) (string, bool, error) {
	payload, _ := json.Marshal(map[string]string{"section_id": sectionID})
	out, err := s.Exec(ctx, "ubus", "call", "luci.nikki", "update_subscription", string(payload))
	if err == nil {
		var res map[string]any
		if json.Unmarshal([]byte(out), &res) == nil {
			if v, present := res["success"]; present {
				return "ubus luci.nikki", v == true, nil
			}
		}
		return "ubus luci.nikki", true, nil
	}
	if _, err2 := s.Exec(ctx, s.NikkiInitPath, "update_subscription", sectionID); err2 != nil {
		return "", false, fmt.Errorf("更新订阅失败（ubus 与 init 脚本均失败）")
	}
	return "init.d update_subscription", true, nil
}

func (s *Server) tSubscriptionUpdate(ctx context.Context, args map[string]any) (any, error) {
	sectionID := argStr(args, "section_id")
	if sectionID == "" {
		return nil, fmt.Errorf("缺少参数 section_id")
	}
	sections, err := parseUCIFile(s.NikkiUCIPath)
	if err != nil {
		return nil, fmt.Errorf("未找到 /etc/config/nikki（Nikki 是否已安装？）")
	}
	found := false
	for _, sec := range sections {
		if sec.Type == "subscription" && sec.Name == sectionID {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("订阅 section 不存在: %s（用 subscriptions 工具查看）", sectionID)
	}
	via, ok, err := s.doSubscriptionUpdate(ctx, sectionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": ok, "section_id": sectionID, "via": via}, nil
}

func (s *Server) tServiceControl(ctx context.Context, args map[string]any) (any, error) {
	action := argStr(args, "action")
	switch action {
	case "start", "stop", "restart", "reload":
	default:
		return nil, fmt.Errorf("action 只能是 start/stop/restart/reload")
	}
	out, err := s.Exec(ctx, s.NikkiInitPath, action)
	if err != nil {
		return nil, fmt.Errorf("执行 %s 失败: %s", action, strings.TrimSpace(redactText(out)))
	}
	return map[string]any{"ok": true, "action": action}, nil
}

func (s *Server) tCloseConnections(ctx context.Context, args map[string]any) (any, error) {
	id := argStr(args, "id")
	path := "/connections"
	if id != "" {
		path += "/" + url.PathEscape(id)
	}
	_, err := s.mihomo().do(ctx, http.MethodDelete, path, nil, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "closed": map[bool]string{true: "all", false: id}[id == ""]}, nil
}

// config_set whitelist: only keys verified against the upstream
// nikki.conf / LuCI views. Anything else is refused.
var configWhitelist = map[string]func(string) bool{
	"config.enabled":           boolVal,
	"config.profile":           profileVal,
	"config.scheduled_restart": boolVal,
	"proxy.enabled":            boolVal,
	"proxy.tcp_mode":           enumVal("redirect", "tproxy", "tun"),
	"proxy.udp_mode":           enumVal("tproxy", "tun"),
	"proxy.ipv4_proxy":         boolVal,
	"proxy.ipv6_proxy":         boolVal,
	"proxy.router_proxy":       boolVal,
	"proxy.lan_proxy":          boolVal,
	"mixin.mode":               enumVal("rule", "global", "direct"),
	"mixin.ipv6":               boolVal,
	"mixin.tun_enabled":        boolVal,
	"mixin.allow_lan":          boolVal,
	"mixin.log_level":          enumVal("silent", "error", "warning", "info", "debug"),
	"mixin.selection_cache":    boolVal,
}

func boolVal(v string) bool { return v == "0" || v == "1" }
func enumVal(vals ...string) func(string) bool {
	return func(v string) bool {
		for _, x := range vals {
			if v == x {
				return true
			}
		}
		return false
	}
}
func profileVal(v string) bool {
	// file:<name>.yaml or subscription:<section>
	if strings.HasPrefix(v, "file:") {
		name := strings.TrimPrefix(v, "file:")
		return name != "" && !strings.ContainsAny(name, "/\\") &&
			(strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml"))
	}
	if strings.HasPrefix(v, "subscription:") {
		name := strings.TrimPrefix(v, "subscription:")
		return name != "" && !strings.ContainsAny(name, " /\\'\"")
	}
	return false
}

func (s *Server) tConfigSet(ctx context.Context, args map[string]any) (any, error) {
	key := argStr(args, "key")
	validate, ok := configWhitelist[key]
	if !ok {
		keys := make([]string, 0, len(configWhitelist))
		for k := range configWhitelist {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("键 %q 不在白名单内。允许的键: %s", key, strings.Join(keys, ", "))
	}
	raw, present := args["value"]
	if !present {
		return nil, fmt.Errorf("缺少参数 value")
	}
	var value string
	switch v := raw.(type) {
	case string:
		value = strings.TrimSpace(v)
	case bool:
		if v {
			value = "1"
		} else {
			value = "0"
		}
	case float64:
		value = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return nil, fmt.Errorf("value 类型不支持（需字符串/布尔/数字）")
	}
	if !validate(value) {
		return nil, fmt.Errorf("值 %q 对键 %s 不合法", value, key)
	}
	if _, err := s.Exec(ctx, "uci", "set", "nikki."+key+"="+value); err != nil {
		return nil, fmt.Errorf("uci set 失败")
	}
	if _, err := s.Exec(ctx, "uci", "commit", "nikki"); err != nil {
		return nil, fmt.Errorf("uci commit 失败")
	}
	res := map[string]any{"ok": true, "key": key, "value": value, "applied": false}
	if argBool(args, "apply") {
		if _, err := s.Exec(ctx, s.NikkiInitPath, "restart"); err != nil {
			return nil, fmt.Errorf("配置已写入，但重启 Nikki 失败")
		}
		res["applied"] = true
	} else {
		res["note"] = "已写入 UCI，需重启 Nikki 生效（service_control restart，或下次 config_set 带 apply=true）"
	}
	return res, nil
}
