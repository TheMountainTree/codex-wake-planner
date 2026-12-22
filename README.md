# Codex Wake Planner

CLIProxyAPI（CPA）v8 原生 C-ABI 插件（当前版本：`v0.3.1`），用于按自定义每日时间表对 Codex 账号发送极小低风险唤醒请求，以稳定覆盖白天工作时段的 5 小时额度周期。

## 核心特性

- **自定义唤醒排程与错峰兜底预设**：支持按账号独立开关、手动添加/批量覆盖/追加触发时间点；内置「3号错峰三周期+兜底」预设（`05:15/10:30/15:45`、`06:15/11:30/16:45`、`07:15/12:30/17:45`，间隔 5h15m 以避开默认抖动重叠并覆盖 `09:00–18:00`）。
- **原生凭据绑定执行**：通过 CPA 宿主 `host.model.execute` 接口（`forced_provider: "codex"`、`auth_id`、`entry_protocol: "openai-response"`）精准锁定目标账号发起请求，避免路由串号。
- **防风控与安全保护**：
  - `only_when_lazy`：仅在 5 小时窗口未激活（已用 0% 且重置时间贴近 `当前+5h`）时触发。
  - 随机抖动（默认 `1~12` 分钟）、账号间最小间隔（默认 `2` 分钟）、生效星期筛选与周额度下限阈值。
  - 启动及修改配置后不补发当天已过期的时间槽；执行前原子持久化槽位预留，避免重复触发。
- **按账号模型覆盖**：支持从 `/v8/management/credentials/models` 与 `/v1/models` 拉取可用模型，并可按账号单独指定唤醒模型。
- **内嵌中文 Web UI**：访问路径 `/v0/resource/plugins/codex-wake-planner/ui`，提供 24 小时周期覆盖时间轴（区分已配置实线周期与推算虚线周期）、账号管理与隐藏恢复、参数配置及执行日志（记录真实 `auth_id`、模型、HTTP 状态与说明，不落盘密钥及上游原始错误体）。
- **原子持久化**：配置、已执行槽位与最近 200 条执行日志原子写入 `CLIProxyAPI/codex-wake-planner/state.json`。

## 管理接口

基础路径：`/v0/management/plugins/codex-wake-planner`

| 方法 | 路径 | 说明 |
| :--- | :--- | :--- |
| `GET` | `/state` | 获取脱敏配置、下次预计触发时间、账号额度/模型与执行日志 |
| `PUT` | `/settings` | 保存调度配置（密钥字段留空时保留原有值） |
| `POST` | `/test` | 测试管理接口与 API 连通性，并拉取账号和模型列表 |
| `POST` | `/trigger` | 对单个账号执行干跑（`dry_run: true`）或立即唤醒 |
| `POST` | `/logs/clear` | 清空执行日志 |

## 目录结构

- `main.go`：C-ABI 导出入口、路由注册与内嵌前端资源
- `binding.go`：`host.model.execute` 请求构造、响应分类与近 2 分钟防重检查
- `client.go`：管理接口与额度/模型拉取客户端
- `config.go`：插件版本号、配置结构、校验脱敏与 `state.json` 原子读写
- `scheduler.go`：抖动排程器、懒窗口判定与执行日志记录
- `ui.html`：内嵌中文管理界面
- `binding_test.go` / `scheduler_test.go`：单元测试
- `build.sh`：基于 `golang:1.24-bookworm` 的测试与原子构建脚本

## 构建与热重载

在部署了 CLIProxyAPI 与 Docker 的 Linux 环境中执行：

```bash
chmod +x build.sh
./build.sh
```

脚本会先运行 `go test -v ./...`，再以 `CGO_ENABLED=1 go build -buildmode=c-shared -ldflags='-s -w'` 编译至临时文件并原子重命名。默认输出路径为 `./dist/codex-wake-planner-v<version>.so`；也可通过 `SRC` / `OUT` 环境变量指定部署目录：

```bash
OUT=/path/to/cliproxy/plugins/linux/amd64 ./build.sh
```

CPA 检测到 `config.yaml` 内容变化并执行配置重载时，会自动加载更高版本的 `.so` 插件并退役旧版本。

## 开源协议 / License

本项目采用 **MIT + NO CLAUDE License (MITNC-1.0)**（`LicenseRef-MITNC-1.0`），详见 [LICENSE](./LICENSE)。

## 安全说明

- 仓库仅包含源码与文档，运行时 `state.json`、编译产物（`*.so`、`*.h`）与环境文件（`.env`）均已通过 `.gitignore` 排除。
- 请勿将管理密钥、API Key 或真实账号凭证文件提交至 Git。
