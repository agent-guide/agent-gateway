# Agent Gateway

[English](README.md) | [简体中文](README.zh-CN.md)

> 通过一个自托管网关，统一运行和治理 Codex、OpenCode、A2A Agent、LLM 和
> MCP 工具。

Agent Gateway 让团队可以把兼容的现有 Agent 暴露为带鉴权的内部 API，并让它们
访问模型和工具的流量经过同一个控制点，统一处理路由、凭证、限流、配置和遥测。
你可以通过 ACP 运行 Codex 或 OpenCode，连接远程 A2A Protocol 1.0 Agent，在
进程内托管由配置定义的 builtin Agent，并提供兼容 OpenAI、Anthropic、Claude
Code 和 MCP 的入口。

`agent-gateway` 是 [AgentGuide](https://agentguide.online) 背后采用 Apache-2.0
许可证的网关引擎。它从 Agent 外部实施治理；它不是 Agent 框架，也不是持久化
工作流引擎。

[官网](https://agentguide.online) · [文档](docs/README.md) ·
[安装](docs/guides/install-release.md) ·
[已验证能力](docs/reference/capabilities.md) ·
[版本发布](https://github.com/agent-guide/agent-gateway/releases) ·
[支持](https://github.com/agent-guide/agent-gateway/issues)

[预览版 v0.8.0-preview.5](https://github.com/agent-guide/agent-gateway/releases/tag/v0.8.0-preview.5)
仅提供源码包。试用前请阅读
[发布说明](docs/releases/v0.8.0-preview.5.md)和
[升级步骤](docs/guides/upgrade.md)。
下方下载示例使用正式版 v0.7.3。预览版不会更新 `latest`。

无需启动 Admin 的离线配置检查与显式修复流程，参见
[配置恢复指南](docs/guides/architecture-config-recovery.md)。

Go 调用方可使用 Admin HTTP 客户端 `github.com/agent-guide/agent-gateway/pkg/admin/client`
（包名为 `client`，通常使用导入别名 `adminclient`）。

LLM Route 使用 `model_targets` 显式暴露上游模型绑定和 LogicalModel。配置 Provider 后，可以直接引用上游模型。
已移除的 Provider 直连目标需要通过离线工具，指定允许的模型列表后转换。

Agent 尚未执行预算限制，因此拒绝非 null 的 `policy.budget`；加载配置前必须
显式移除已有预算配置。

删除 Provider 前必须移除其 LLM 路由引用，并删除或重新绑定其凭证；所属
ProviderModel 会在同一个 SQLite 事务中清理。

在线写入结果未确认时，通过 `GET .../{id}/mutation` 检查，并使用
`POST .../{id}/recover` 恢复，参见[写入恢复指南](docs/guides/configuration-mutation-recovery.md)。

`GET /v1/models` 仅返回当前路由显式暴露的模型名称，无需默认模型，也不查询上游。

## 无需模型 Provider Key 即可试用

最短的受支持验证路径只需要安装带 Compose v2 的 Docker Engine、`curl` 和
`tar`。它会下载经过校验的 Compose 项目，启动网关和确定性开发 Fixture，应用
Bundle，并发送受治理的 Agent 请求。整个过程不需要克隆仓库、本地 Go 工具链或
LLM Provider 凭证。

```sh
curl -LO https://github.com/agent-guide/agent-gateway/releases/download/v0.7.3/agent-gateway-first-run-v0.7.3.tar.gz
curl -LO https://github.com/agent-guide/agent-gateway/releases/download/v0.7.3/SHA256SUMS
```

在 Linux 上校验压缩包：

```sh
grep 'agent-gateway-first-run-v0.7.3.tar.gz' SHA256SUMS | sha256sum -c -
```

在 macOS 上把 `sha256sum -c -` 替换为 `shasum -a 256 -c -`。然后启动项目并
运行冒烟测试：

```sh
tar -xzf agent-gateway-first-run-v0.7.3.tar.gz
cd agent-gateway-first-run-v0.7.3
./setup.sh
./run-smoke.sh
```

成功运行后，最后会看到：

```text
Common Agent turn, native A2A ingress, VirtualKey enforcement, interaction persistence, and request metrics passed.
```

这会验证：

- 没有 VirtualKey 的 Agent Turn 会被拒绝；
- 受保护的通用 Agent Turn 可以通过 SSE 完成；
- 公开的原生 A2A Agent Card 发现和受治理的 JSON-RPC 入口可以工作；
- 可以查询持久化的 Interaction；
- Prometheus 请求计数器发生递增。

运行 `./start-observability.sh` 可以增加仅用于验证的 Prometheus、Tempo、
OpenTelemetry Collector 和 Grafana。Fixture 和允许本地匿名访问的 Grafana
均不属于生产部署方案。前置条件、重置命令和准确能力边界见
[首次运行指南](docs/getting-started/first-run.md)。

## 为什么选择 Agent Gateway

团队通常能够启动一个 Agent。更难的运维问题是如何为更多用户和 Agent 建立
共享边界，同时在流量经过 Agent、模型和工具协议时保留身份、策略与运行证据。

| 需求 | 网关提供的边界 |
| --- | --- |
| 把现有 Agent 暴露为内部服务 | 统一的 AgentRoute、VirtualKey 鉴权、流式 Turn、取消、权限，以及 Runtime 支持时的 Session 和 Transcript |
| 治理模型和工具访问 | 兼容 OpenAI、Anthropic 和 Claude Code 的 LLM 路由，以及统一管理的 MCP／HTTP API Connector 和 MCP 发布路由 |
| 连接远程 Agent | 通用 Turn 转换和受治理的原生 A2A Protocol 1.0 JSON-RPC 入口 |
| 使用一个配置入口运维 | SQLite 支撑的 Admin API、声明式 Bundle validate/apply/export 和幂等更新 |
| 查看实际发生了什么 | 持久化 Interaction、分协议指标、Prometheus 计数器和可选 OpenTelemetry Trace |
| 将控制点保留在私有环境 | 自托管的 Caddy 或独立守护进程 Runtime，存储和部署鉴权均由运维方控制 |

这个定位有意比通用 Agent SDK 或托管 AI 平台更窄。Agent Gateway 提供 Runtime
边界；你的应用、Agent、Provider、MCP Server，以及任何持久化业务工作流引擎，
仍然是独立系统。

## Agent 接入路径

| 路径 | 适用场景 | 需要自行提供 |
| --- | --- | --- |
| **ACP** | 把 Codex 或 OpenCode 作为受保护的内部 Agent API 驱动 | Workspace 和上游鉴权。仓库构建的容器镜像包含两个 Adapter。 |
| **HTTP/A2A** | 连接由任意技术栈实现的 Agent | 远程 A2A Protocol 1.0 Agent Card 和服务 |
| **Builtin** | 在进程内实例化由配置定义的 Agent | Gateway LLM Route、可选的统一管理 MCP 工具，以及受支持的 eino ADK Topology |

三种运行时都支持 **Agent Turn Protocol**（`protocol: at`），这是 AgentRoute
的默认入口。客户端向 `POST /<路由前缀>/turn` 发送 JSON，并接收 SSE 事件。
HTTP Agent 也可以开放原生 A2A 入口。已有 SQLite 数据库和配置客户端请参阅
[升级指南](docs/guides/upgrade.md#upgrading-agent-route-protocols-and-http-apis)。

Claude Code 的使用方式不同：它是专用 `cc` Anthropic Messages 入口 Profile 的
客户端，而不是 ACP Agent Runtime。该 Profile 可以把 Claude Code 流量路由到
兼容的国内或国际模型 Provider。

## 架构

两种服务模式均发布经过校验的完整路由代际；请求匹配读取内存表，无需加载配置存储。

![Agent Gateway 架构概览](docs/architecture/assets/agent-gateway-overview.svg)

网关处理两个方向的流量：

- **Agent Control API（Agent Turn Protocol / A2A）**——调用方通过受保护的路由
  启动和驱动 Agent。
- **Resource Access API（LLM / MCP）**——应用和 Agent 通过受治理的路由访问
  模型和工具。

请求可以从 AgentRoute 进入，通过选定的 ACP、builtin 或 HTTP Runtime 执行，
并通过 LLM 或 MCP Route 回调网关。VirtualKey、路由、配置和遥测会作用于相应
边界。完整 Runtime 流程和依赖边界见
[架构概览](docs/architecture/architecture-overview.md)。

## 选择起点

| 目标 | 从这里开始 | 额外要求 |
| --- | --- | --- |
| 验证一次受治理的 Agent 请求 | [无需 Provider Key 的首次运行](docs/getting-started/first-run.md) | 只需要 Docker Compose |
| 验证 Codex 或 OpenCode | [Coding Agent 验证指南](docs/guides/evaluate-coding-agent.md) | Workspace 和上游鉴权，Adapter 的安装方式见指南。 |
| 连接远程 A2A Agent | [HTTP Agent 快速开始](docs/getting-started/quickstart-http-agent.md) | A2A Protocol 1.0 服务或本地 Fixture |
| 路由 OpenAI、Anthropic 或 Claude Code 流量 | [LLM 快速开始](docs/getting-started/quickstart-llm.md) | 兼容的 Provider 和凭证 |
| 治理 MCP 工具 | [MCP 快速开始](docs/getting-started/quickstart-mcp.md) | Streamable HTTP、stdio 或旧版 SSE MCP Connector |

MCP 协议类型与上游连接使用官方 Go SDK。Streamable HTTP 和 stdio 可以连接
`2026-07-28` 上游，MCP 发布路由提供握手式 HTTP POST/JSON 入口。
参见 [MCP 架构](docs/architecture/mcp-architecture.md)。

## 已包含的能力

- **Agent Runtime：**原生 ACP Pool 和生命周期管理、托管 builtin Agent 的进程内
  eino ADK Host，以及 HTTP/A2A 转换和原生入口。
- **资源网关：**具体模型与逻辑模型的显式暴露、MCP 发现和执行、
  Credential、VirtualKey，以及按领域区分的准入限流。
- **运维：**SQLite 持久化、Admin API、声明式 Bundle、持久化 Usage Event、
  Interaction 视图、Prometheus 指标和可选 OTLP 导出。
  ACP 指标支持按 `launcher_id` 筛选和分组。使用新二进制打开现有
  SQLite 数据库时，请参阅[升级指南](docs/guides/upgrade.md#upgrading-the-sqlite-usage-schema)。
- **入口 Profile：**OpenAI 兼容、Anthropic Messages、独立的 Claude Code 兼容
  `cc` Profile、MCP、通用 Agent Turn 和 A2A Protocol 1.0 JSON-RPC。
- **分发模式：**用于 Caddy Runtime 的 `agw`、独立守护进程 `agwd`，以及负责
  管理和校验的 `agwctl`。

LLM Route 通过对外模型名称，显式暴露 ProviderModel（具体上游绑定）和独立的
LogicalModel（共享候选选择与 fallback）。同一路由不能混用两类目标；ProviderModel
路由只允许一个 Provider，并使用真实模型名。别名与跨 Provider 选择由 LogicalModel
承担。上游模型能力来自发现，LogicalModel 可按候选覆盖能力。
通过 `/admin/llm/models/logical` 或 Bundle 的 `logicalModels` 管理逻辑模型。
现有的 `providerModels` 配置仍可提供模型级策略。参见
[模型路由指南](docs/guides/logical-model-routing.md)与
[完整示例](examples/gateway.bundle.llm.logical-model.yaml)。

删除 LLM、MCP 或 Agent 路由时，网关在同一事务中从所有 VirtualKey
移除该路由 ID。其他授权和原本不限路由的密钥保持不变。失去最后一条授权的
密钥会保留并禁用。重新启用前，需在 `allowed_route_ids` 中指定已有路由。
通过 Admin API 创建或替换 VirtualKey 时，请提交 JSON 对象。请求体为
`null` 或含未知、重复字段时，接口返回 HTTP 400 并保留原有授权。
Admin 和 Bundle 均将仅大小写不同的 VirtualKey 字段视为重复字段。
这条规则也适用于 `virtualKeys` 等 Bundle 顶层字段。

Admin 写入、Bundle 和存储加载都会拒绝 Agent 定义中的未知字段和重复字段，
仅大小写不同的字段名也算重复。更新 Agent 时，请移除 `runtime_status`、
`capabilities` 等仅在响应中提供的字段。
`PUT /admin/agents/{id}/resources` 同时替换 `routes` 和 `resources`。
要保留已有引用，请一并提交这两个字段。请求体为 `null` 或包含未知、重复字段时，
接口返回 HTTP 400 并保留原配置。仅大小写不同的字段名也算重复。

Agent Turn Protocol 的 `/turn` 和 `/permission` 请求体超过 4 MiB 时返回 HTTP 413。

Builtin 会话绑定 Agent 运行时、入口路由和 VirtualKey。删除后使用相同 ID 重建的
密钥无法接续原有会话或审批。不同调用方应使用各自的
VirtualKey。无密钥路由上的调用方共享同一身份。选择连接器工具时，省略内部
`tools` 字段或使用空列表会开放整个工具目录，列表中的工具名不能为空白。
`runtime.builtin` 不接受未知字段或重复字段，字段名仅大小写不同也算重复。
外层的 `runtime` 和 `builtin` 字段也只能各写一次。
工具审批默认使用 `auto_approve`。
如需交互式审批，将 `permissions.mode` 设为 `interactive`，从最新的
`permission` 事件读取 `request_id` 和 `data.calls[].action_id`，再向原来的
`POST /<agent-route>/turn` 提交 `permission.request_id` 和
`permission.decisions[].action_id`。模型生成的调用 ID 可能重复。Admin 和 Agent 路由拒绝含未知或
重复字段的审批决定，Admin 也会拒绝 `null` 请求体。更正后可重新提交。管理员已完成
审批时，恢复请求的 `permission` 中只需提供 `request_id`。会话和审批保存在进程内。
拓扑最多四层，根节点和省略拓扑的叶节点都占一层。子节点或角色省略模型配置时
继承父节点模型，覆盖模型时需指定 `llm_route_id`。
普通 `loop` 默认最多运行 10 轮。启用重试的执行图会在当前消息生成成功后再发送增量。
Builtin 轮次和审批超时均按整秒配置，范围为 0 至 9223372036，0 表示使用默认值。
模型调用期间超过 `turn_timeout_seconds` 时，SSE 流以 `backend_timeout` 错误结束。
终止错误事件保留会话事件中的 `session_id` 和恢复审批时的 `request_id`。
详见 [Builtin 运行时指南](docs/design/builtin-agent-runtime.md#9-interrupt-and-human-in-the-loop-tool-permissions)。

Responses 函数工具的 namespace 会保留完整身份，不同分组可以包含同名函数。
Responses 转 Chat 时自动使用可逆别名展开工具；原生 Responses 默认保留 namespace。
对于要求扁平工具的原生端点，可在 `openai`、`grok`、`codex` Provider 上设置
`options.responses_tool_namespaces: "flatten"`。
支持的转换和明确拒绝的语义见[namespace 兼容契约](docs/design/provider-compatibility.md#responses-tool-namespaces)。

不同上游的 Provider 实现和协议保真能力并不相同。选择生产路径前，请查阅
[Provider 指南](docs/guides/providers.md)、
[Provider 选项参考](docs/reference/provider-option-reference.md)和
[已验证能力矩阵](docs/reference/capabilities.md)。

## 当前边界

- Community 限流器在单进程内工作；不包含生产级分布式限流器和多节点 HA 协调。
- Memory、持久化 Workflow、Schedule、持久化 Human Task、企业 IAM/SSO、组织
  Role、成本预算和持久化合规审计账本尚未实现。
- 交互式 Agent 工具权限决策已经实现，但它不是通用 Human Task 工作流系统。
- ACP 执行需要 Workspace 和上游鉴权。可选用内置的 `codex` 或 `opencode`，
  也可以通过 `agwctl apply` 注册 GatewayBundle 的 `acpLaunchers` 中声明的
  ACP v1 stdio adapter。Launcher 定义可执行文件、固定启动参数和可选的工作目录参数名
  `cwd_flag`。每个 Agent 通过 `runtime.acp.cwd` 设置默认工作目录，也可以通过
  `runtime.acp.args` 追加自己的参数。
  参见[部署级 Launcher](docs/reference/acp-technical-spec.md#deployment-launchers)。
- ACP 进程池默认在空闲 60 秒后回收实例，每个 Agent 最多 12 个常驻实例，
  整个网关最多 32 个，包括启动中的进程和读取会话的临时进程。在唯一的全局
  `agent_gateway` 块或 `agwd --acp-*` 参数中修改[进程池设置](docs/reference/acp-technical-spec.md#acp-process-pool)。
  已有 Agent 未设置 `idle_ttl` 时会继承新的回收时间。ACP 字段名不区分大小写，
  重复声明会被拒绝。实例回收后，使用
  支持 `session/load` 的适配器和原 `session_id` 恢复会话。
- 独立服务的启动配置加载 Provider、模型声明和 LLM 路由。通过
  `agwctl apply` 应用 Agent 定义以及 Agent/MCP 路由。
- OAuth 刷新需要单独安装 `agw-auth` 命令或兼容的外部刷新程序。
- 运维 Event 和 Trace 提供遥测证据，但不构成合规记录。

[已验证能力矩阵](docs/reference/capabilities.md)区分了已实现、依赖外部组件和路线图
能力。路线图能力不会被描述为已经交付。

## 安装和运行

已发布的 Release 压缩包支持 Linux 和 macOS 的 amd64 与 arm64。
[Release 安装指南](docs/guides/install-release.md)说明了校验和、容器镜像、Runtime
身份、持久化和停止行为。

在本地构建网关镜像时，可以用 `ALPINE_MIRROR` 指定 Alpine APK 镜像站的基础 URL。
该 URL 不含版本和仓库路径。省略此参数时，构建使用基础镜像的默认仓库。

```sh
docker build \
  --build-arg ALPINE_MIRROR=https://mirrors.tuna.tsinghua.edu.cn/alpine \
  -t agent-gateway:local .
```

从源码构建全部三个二进制：

```sh
make build
```

三个二进制职责不同：

| 二进制 | 职责 |
| --- | --- |
| `agw` | 基于 Caddy 的 Gateway Runtime；保留 `run`、`reload`、`validate` 和 `hash-password` 等标准 Caddy 命令 |
| `agwd` | 使用共享 ConfigStore 的独立 Gateway Daemon |
| `agwctl` | 用于 Bundle validate/apply/export 和 Admin 操作的管理 CLI |

共享的 Go Bundle 模型、YAML 编解码和本地校验位于
[`pkg/gateway/bundle`](pkg/gateway/bundle)，apply/export 执行逻辑位于
`pkg/distribution/ctlcmd`。

Bundle 支持直接用 YAML 数值配置 Provider 支持的 `context_window`，
以及 DeepSeek 的 `max_tokens` 和 `temperature`。保存和导出 Bundle 时，
Provider 选项中的大整数和小数会保留原有精度。

动态配置见 [Bundle 指南](docs/guides/bundle-yaml.md)，Caddy Runtime 配置见
[Caddyfile 参考](docs/reference/caddyfile-reference.md)，如何在 `agw` 和 `agwd`
之间选择见 [Runtime 模式参考](docs/reference/runtime-modes.md)。

LLM 请求体默认上限为 16 MiB。较长会话或内嵌附件需要更大空间时，可在 Caddy 的
`agent_route_dispatcher` 块中设置 `max_llm_request_body_bytes 67108864`，或使用
`agwd --max-llm-request-body-bytes 67108864`，将上限调整为 64 MiB。
`0` 使用默认值，负数会被拒绝。详见[请求体大小配置](docs/guides/routes.md#llm-request-body-size)。

## 文档

- [文档索引](docs/README.md)
- [快速开始](docs/getting-started/README.md)
- [任务指南](docs/guides/README.md)
- [API 和配置参考](docs/reference/README.md)
- [当前架构](docs/architecture/README.md)
- [设计决策和契约](docs/design/README.md)
- [版本发布说明](docs/releases/README.md)
- [贡献者验证流程](docs/development/README.md)

## 升级

v0.7.3 收紧了配置校验。替换二进制前，请使用[离线修复工具](docs/guides/architecture-config-recovery.md)
检查旧版直接 Provider 目标、非空 Agent budget 和歧义路由。受影响的配置需要显式
修复，否则可能无法启动。可以用 `--export-repairs ./repairs.json` 从旧 SQLite 库生成
经过校验的修复操作。请阅读[升级指南](docs/guides/upgrade.md)中的备份、修复
和回滚步骤；更早版本的 Store 还需检查外部 CLI 鉴权切换要求。

## 社区与许可证

请通过 [GitHub Issues](https://github.com/agent-guide/agent-gateway/issues)提交可复现
缺陷、Provider 兼容性报告、功能建议和文档问题。不要提交 Credential、私有
Prompt 或私有配置。疑似安全漏洞请使用 [SECURITY.md](SECURITY.md)说明的私密
报告流程。

欢迎参与贡献，请先阅读 [CONTRIBUTING.md](CONTRIBUTING.md)。Agent Gateway 使用
[Apache License 2.0](LICENSE)。

已认证的通用 HTTP Agent 会话绑定创建它的 VirtualKey、路由和运行配置。仅持有
会话 ID 不授予续接权限；重启后归属不可证明的会话需要重新开启。

ACP 线程、会话记录和审批绑定已认证的 VirtualKey、路由及运行配置。流式回复、
元数据缓存和历史记录只接收当前会话的更新。网关重启或归属缓存淘汰后，需要新建会话。

- 续聊时把流中返回的 `session_id` 放在请求顶层。同一线程想重新开始时，设置
  `options.runtime.fresh_session` 为 `true`，后续使用新 ID，旧 ID 仍指向原会话。
  更换线程名后，使用相同路由、密钥、Agent 配置、工作目录和模型即可按会话 ID 续聊。
- 会话列表保留当前用户可见会话的 `cwd`、元数据和分页信息。网关解析符号链接后
  检查 `allowed_roots`，指向同一工作目录的路径可复用同一个进程。进程空闲超时后，
  网关会在续聊或读取记录前释放该进程占用的会话。若进程正在退出，网关返回
  HTTP 429（`session_busy`），请稍后重试。使用临时连接时，初始化和后续的
  会话列表查询或记录读取共用 30 秒超时时间。
- 请在当前轮次结束前处理审批，未处理的请求随本轮结束失效。续聊或读取 Codex
  独占写入的会话记录时，请等待本轮结束。不同线程同时恢复同一会话时，
  网关只接受一个请求，其余请求返回 HTTP 429。
- 运维恢复时，从 `agwctl acp-runtime get` 复制对应的 `THREAD-ID`，执行
  `agwctl acp-runtime close-thread <agent-id> <thread-id>`。
- 达到实例上限时，若适配器支持 `session/load`，重开或恢复会话可以释放同线程、
  同工作目录及同模型下的空闲进程。会话历史由适配器持久化。
- ACP 以 `permission_required` 结束时，该轮审批随流关闭，无法跨流恢复。

HTTP API 工具可以直接配置，无需另行部署 MCP Server。参见
[HTTP API Connector 指南](docs/guides/http-api-connectors.md)和
[Connector 运行架构](docs/architecture/connectors.md)。

Connector 使用不可变的 `id` 作为引用标识，使用可修改的 `name` 作为展示名称；
修改展示名称不会改变 Agent 和路由引用。

修改 Connector 执行配置或删除前，必须先解除 Agent 和 MCP 路由引用，并等待执行、
排队和初始化结束。展示信息修改保留会话，禁用和凭据撤销仍可执行。
Bundle apply 逐个更新资源，
允许部分成功，不提供跨资源原子发布或组恢复。
