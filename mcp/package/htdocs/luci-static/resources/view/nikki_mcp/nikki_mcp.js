'use strict';
'require view';
'require form';
'require rpc';
'require uci';
'require ui';
'require poll';

var callStatus = rpc.declare({
	object: 'luci.nikki_mcp',
	method: 'status',
	expect: { '': {} }
});

var callRegen = rpc.declare({
	object: 'luci.nikki_mcp',
	method: 'regen_token',
	expect: { '': {} }
});

var callControl = rpc.declare({
	object: 'luci.nikki_mcp',
	method: 'control',
	params: [ 'action' ],
	expect: { '': {} }
});

return view.extend({
	load: function () {
		return Promise.all([ uci.load('nikki-mcp'), callStatus() ]);
	},

	render: function (data) {
		var status = data[1] || {};
		var m, s, o;

		m = new form.Map('nikki-mcp', _('Nikki MCP'),
			_('让 AI Agent 通过 MCP 协议管理 Nikki / mihomo。只读工具始终可用；写工具（切节点、改模式、订阅管理、切换配置、编辑 mixin、重启等）需开启「允许写操作」。Token 等同管理入口，请勿泄露、勿将端口映射到公网。'));

		s = m.section(form.NamedSection, 'main', 'nikki-mcp', _('设置'));
		s.addremove = false;

		o = s.option(form.DummyValue, '_status', _('运行状态'));
		o.rawhtml = true;
		o.cfgvalue = function () {
			return status.running
				? '<span style="color:green">' + _('运行中') + '</span>'
				: '<span style="color:red">' + _('未运行') + '</span>';
		};

		o = s.option(form.Flag, 'enabled', _('启用'));
		o.default = '1';
		o.rmempty = false;

		o = s.option(form.Value, 'port', _('监听端口'));
		o.datatype = 'port';
		o.default = '7901';
		o.rmempty = false;

		o = s.option(form.Value, 'bind', _('监听地址'),
			_('默认 0.0.0.0（局域网可达）。只想本机/SSH 隧道访问可填 127.0.0.1。'));
		o.default = '0.0.0.0';
		o.rmempty = false;

		o = s.option(form.Flag, 'allow_write', _('允许写操作'),
			_('关闭时 Agent 只能查看状态、节点、连接、日志（只读）。开启后可切节点、改模式、增删/更新订阅、切换 profile、编辑 mixin.yaml（带备份回滚）、重启 Nikki、改白名单配置。'));
		o.default = '0';
		o.rmempty = false;

		o = s.option(form.Value, 'token', _('访问 Token'),
			_('Agent 连接时用 Authorization: Bearer <token>。首次启动自动生成。'));
		o.readonly = true;
		o.rmempty = true;

		o = s.option(form.Button, '_regen', _('重新生成 Token'));
		o.inputtitle = _('重新生成');
		o.inputstyle = 'negative';
		o.onclick = function () {
			return callRegen().then(function () {
				ui.addNotification(null, E('p', _('Token 已重新生成，服务已重启，旧 Token 立即失效。')));
				window.location.reload();
			});
		};

		o = s.option(form.Button, '_restart', _('重启服务'));
		o.inputtitle = _('重启');
		o.inputstyle = 'apply';
		o.onclick = function () {
			return callControl('restart').then(function () {
				ui.addNotification(null, E('p', _('Nikki MCP 服务已重启。')));
			});
		};

		s = m.section(form.NamedSection, 'main', 'nikki-mcp', _('Agent 连接示例'));
		s.addremove = false;

		o = s.option(form.DummyValue, '_example', _('配置片段'));
		o.rawhtml = true;
		o.cfgvalue = function () {
			var port = uci.get('nikki-mcp', 'main', 'port') || '7901';
			var token = uci.get('nikki-mcp', 'main', 'token') || '<token>';
			var url = 'http://' + window.location.hostname + ':' + port + '/mcp';
			var json = JSON.stringify({
				mcpServers: {
					nikki: {
						type: 'http',
						url: url,
						headers: { Authorization: 'Bearer ' + token }
					}
				}
			}, null, 2);
			var cli = 'claude mcp add --transport http nikki ' + url +
				' --header "Authorization: Bearer ' + token + '"';
			return '<p>' + _('通用 MCP 客户端（JSON）：') + '</p>' +
				'<pre style="white-space:pre-wrap;word-break:break-all">' +
				json.replace(/</g, '&lt;') + '</pre>' +
				'<p>' + _('Claude Code：') + '</p>' +
				'<pre style="white-space:pre-wrap;word-break:break-all">' +
				cli.replace(/</g, '&lt;') + '</pre>';
		};

		return m.render();
	}
});
