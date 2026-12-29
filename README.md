# luci-app-nikki-mcp-bundle

把 [Nikki](https://github.com/nikkinikki-org/OpenWrt-nikki) 官方插件和
**Nikki MCP** 合成一个 OpenWrt `.ipk` 安装包，装一个包全齐，并通过
GitHub Actions 每天检查上游、自动跟随 Nikki 更新重新合成发布。

目标架构：`aarch64_cortex-a53`（如京东云 RE-CS-02 / jdcloud_ipq60xx），
包格式 `.ipk`（opkg）。官方 .ipk 只有 OpenWrt 24.10 构建，25.12 /
SNAPSHOT 官方只有 .apk，本项目只做 .ipk。

## 合成包里有什么

| 组件 | 说明 |
|---|---|
| mihomo-meta | mihomo 内核（官方包原样） |
| nikki | Nikki 核心脚本与配置 |
| luci-app-nikki | LuCI 界面「服务 → Nikki」 |
| luci-i18n-nikki-zh-cn | 中文语言包 |
| luci-app-nikki-mcp | Nikki MCP：让 AI Agent 通过 MCP 直接管理 Nikki，LuCI「服务 → Nikki → MCP」子页 |
| yq | YAML 处理工具（ImmortalWrt feed 版），nikki 运行时依赖；自编译固件源常缺此包，故直接打包进来 |

合成包包名 `luci-app-nikki-mcp-bundle`，`Provides` 上述六个包名，
与分开装的包 `Conflicts`，避免文件冲突。

## Nikki MCP 是什么

一个 Go 静态小二进制（约 2 MB，空闲内存约 6~8 MB），在路由器上提供
MCP over HTTP 接口（端口 7901），AI Agent 可直接管理 Nikki/mihomo：

- 只读工具（13 个）：状态、策略组、节点、延迟、连接摘要/细查、
  流量统计、规则、providers、订阅（脱敏）、配置（脱敏）、
  mixin.yaml（脱敏）、日志（脱敏）
- 写工具（12 个，默认关闭）：切节点、切模式、更新 provider、
  订阅增删/更新、profile 切换（失败回滚）、mixin.yaml 编辑
  （校验+备份+回滚）、服务启停重启、白名单配置修改、关闭连接
- **默认只读**，写操作需在 LuCI「服务 → Nikki → MCP」子页手动打开
  `allow_write`
- Bearer Token 首次启动自动生成，写在 UCI，在 LuCI 页面查看；
  订阅链接、mihomo secret、代理密码不会出现在任何工具返回里
- MCP 地址：`http://192.168.1.1:7901/mcp`（换成你的路由器 IP），
  请求头带 `Authorization: Bearer <Token>`

> MCP 入口等于 root 级权限：只放局域网使用，不要映射到公网。

## 安装

从 [Releases](../../releases) 下载最新的
`luci-app-nikki-mcp-bundle_<版本>-6_aarch64_cortex-a53.ipk`，
传到路由器后：

```bash
opkg update
opkg install /tmp/luci-app-nikki-mcp-bundle_*-6_aarch64_cortex-a53.ipk
```

安装占用约 70 MB（主要是 mihomo 内核与 yq），先看 `df -h /overlay`。

### 已分开装了官方包 / MCP 的迁移

先删分开的包名（配置和 MCP Token 会保留），再装合成包：

```bash
opkg remove luci-app-nikki-mcp luci-i18n-nikki-zh-cn luci-app-nikki nikki mihomo-meta yq
opkg update
opkg install /tmp/luci-app-nikki-mcp-bundle_*-6_aarch64_cortex-a53.ipk
```

没装过的包名 remove 报错可忽略。升级合成包直接覆盖 install 新版即可。

### 卸载

```bash
opkg remove luci-app-nikki-mcp-bundle
```

## 依赖提醒

合成包的 Depends 只保留 `libc, ca-bundle, ip-full, curl, luci-base,
rpcd`（yq 已打包进合成包，不再依赖软件源；已单独装过 yq 的需先
`opkg remove yq`，否则与合成包冲突），**不写 `firewall4` 和 `kmod-*`**：自编译固件的 opkg 源里通常没有
kmod 包（在单独的 kmods 归档里），写进 Depends 会让 opkg 整包拒绝安装。
透明代理需要 nft tproxy/socket/dummy/tun 内核模块，若固件未内置，需从
固件 kmods 归档安装与内核匹配的对应 kmod。检查命令：

```bash
lsmod | grep -E "nft_tproxy|nft_socket|dummy|tun"
```

## 自动更新机制

GitHub Actions 工作流 `.github/workflows/build.yml`：

- 每天 02:00 UTC 定时 + 可手动触发（`workflow_dispatch`，
  带 `force` 选项可强制重发）
- 先跑 `scripts/build-bundle.py --check-only`，从 Nikki 官方 feed
  （nikkinikki.pages.dev）的 Packages 索引解析最新版本组合
  （luci-app-nikki + nikki + mihomo-meta + 中文包 + MCP 版本）
- 版本组合对应的 Release tag（如 `v1.27.0-mcp1.1.0`）已存在则跳过；
  有新版才下载官方包（校验 SHA256）、编译 MCP、合成、验证、
  发布 Release（附 ipk、sha256 与 build-info.json）

本地手动构建：

```bash
python3 scripts/build-bundle.py   # 需要 Go；UPX_BIN=/path/to/upx 可选压缩
```

产物在 `dist/`。

## 仓库结构

```
mcp/                    Nikki MCP 源码（Go）与 OpenWrt 文件
scripts/build-bundle.py 下载官方包 + 编译 MCP + 合成 + 验证流水线
.github/workflows/      自动检查更新与发布
```

## 许可证

- 本仓库的脚本与 MCP 代码：MIT，见 [LICENSE](LICENSE)
- Nikki、luci-app-nikki、mihomo 为 GPL-3.0 组件，合成包仅重新打包
  官方发布的二进制与文件，未做修改；来源：
  [nikkinikki-org/OpenWrt-nikki](https://github.com/nikkinikki-org/OpenWrt-nikki)、
  [MetaCubeX/mihomo](https://github.com/MetaCubeX/mihomo)。
  详见 [NOTICE](NOTICE)。
