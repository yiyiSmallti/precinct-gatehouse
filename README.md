# Gatehouse

<p align="center">
  <img src="docs/assets/icon.png" alt="Gatehouse 图标" width="112">
</p>

<p align="center">
  <strong>Precinct 系列 · 自研模型网关</strong><br>
  路由组 · 意图路由 · 隐私脱敏 · 计量限流 · 短时效令牌
</p>

<p align="center">
  <code>Go 1.26+</code> · <code>无 CGO 单二进制</code> · <code>OpenAI / Anthropic / Responses 兼容</code> · <code>MIT</code>
</p>

---

**导航**：[定位与能力](#定位与核心能力) · [快速开始](#快速开始个人模式) · [团队网关](#作为团队网关替代-new-api) · [内置智能路由](#内置智能分层路由providerstiered) · [org 模式](#org-模式) · [相关文档](#文档)

---

## 定位与核心能力

**门房（Gatehouse）** 是模型调用的唯一出口。两种用法，同一份代码：

| 使用模式 | 适用场景 | 说明 |
| --- | --- | --- |
| **`personal`（单用户本机网关）** | 个人开发者本机运行 | 为任意 OpenAI / Anthropic / Responses 兼容客户端提供路由、脱敏、多 Key 限额与用量统计 |
| **`org`（组织多租户服务）** | 组织内部统一模型出口 | 配合策略与令牌插件，实施允许的路由组、数据分级硬约束、脱敏与集中审计（预算限额取决于策略插件，接 Cloister 时首期不限额，见 [org 模式](#org-模式)） |

### 核心能力

- **路由组与意图路由**：支持 `order`（故障转移）与 `usage`（用量分摊）路由组；结合小模型意图分类与规则匹配指定模型和思考强度（`reasoning_effort`），同一回合决策固定。
- **隐私脱敏层**：位于路由之后、出站之前的独立阶段。内置规则检测器（手机号、身份证、银行卡、统一社会信用代码、密钥与令牌形态等）+ 词典 + 可选本地 NER；采用带键哈希占位符（跨回合一致）、响应与工具参数自动回填，支持 `fail-closed`（参考 magpie 的 Privacy masking 设计）。
- **令牌与计量**：支持短时效、限范围的网关令牌，以及持久化 `sk-` API Key；提供按令牌/密钥归因的用量统计、限流与 OTLP 指标导出。
- **插件扩展面**：提供鉴权与策略（`auth_policy`）、审计接收（`audit_sink`）、脱敏检测器（`detector`）、提供方适配（`provider`）与请求/响应钩子（`hooks`）五类 gRPC 扩展点。Gatehouse 自身不绑定任何组织平台，Cloister 适配实现 `gatehouse-cloister` 位于 `precinct-dovetail`。

> **项目边界**：Gatehouse 与 Precinct 系列其他项目仅通过插件与线协议关联，不共享代码库。系列总览与架构设计请参阅 `precinct-charter`。

---

## 文档

| 文档 | 说明 |
| --- | --- |
| [开发与集成参考](docs/SPEC.md) | 请求约定、插件接口、流水线与实现限制 |
| [持续交付指南（CD）](docs/CD.md) | GitHub Actions 自动构建、镜像中转同步、原子发布与回滚 |
| [AstrLink 检测器](plugins/astrlink-detector/README.md) | 模型与运行库、插件配置、构建和验收 |

---

## 快速开始（个人模式）

### 1. 编译与启动

```sh
go build -o gatehouse ./cmd/gatehouse   # Go 1.26+，无 CGO，单二进制
./gatehouse serve                       # 默认监听 127.0.0.1:7788，控制台 127.0.0.1:7789
```

首次运行若不存在配置文件，网关会自动生成可直接启动的默认配置（`~/.gatehouse/config.yaml`，含控制台地址与脱敏默认值）并继续运行，无需手工编辑。启动日志会打印一次性管理员初始化链接：

```text
Open the console to create the admin account (one-time setup code XXXXXXXXXX): http://127.0.0.1:7789/admin/#/setup?code=XXXXXXXXXX
```

### 2. 初始化与接入

1. 打开上述链接创建管理员账号，按控制台概览页三步引导完成：**添加模型渠道 → 建立路由组 → 签发访问密钥**。
   > 设置码仅在尚未设置管理员密码时有效，且与登录共用错误锁定计数。
2. 也可通过 CLI 完成初始化：
   - `gatehouse key set ds`：将上游密钥存入系统钥匙串
   - `gatehouse admin set-password`：设置控制台管理员密码
   - `gatehouse config check`：校验配置文件合法性
3. 本机默认令牌保存在 `~/.gatehouse/local.token`。任意 OpenAI 兼容客户端将 Base URL 设为 `http://127.0.0.1:7788/v1`，API Key 填写 `local.token` 内容，`model` 填 `auto`（默认路由组）、路由组名或 `<provider>/<model>`。`dsh` 经 `dsh-llm-pi-ai` 的 `openai-completions` 路由接入（详见 [SPEC 3.5](docs/SPEC.md#35-请求约定与-dsh-接入)）。

### 3. 常用 CLI 与验收

- **常用命令**：`gatehouse token issue|revoke|list`、`gatehouse redact try`、`gatehouse report`
- **决策可观测性**：响应头附带 `X-Gatehouse-Model`、`X-Gatehouse-Rule`、`X-Gatehouse-Redaction` 等字段；审计日志记录在 `~/.gatehouse/audit/`（仅含脱敏类别计数，不含明文）。
- **端到端验收**：运行 `go test -count=1 -v ./e2e/`，报告生成到 `e2e/report/`。CI 将这些报告上传为 `e2e-report` 构建产物。

### 4. 内网自建模型部署提示

- **非回环地址必须显式标注本地目标**：指向内网 vLLM / SGLang（如内网 IP 或内网域名）的 provider 必须配置 `target: local`；否则网关默认按 `external` 处理，触发出站脱敏并整条缓冲响应，导致客户端失去流式输出。
- **大上下文与长生成超时**：provider 默认 `timeout: 300s`（覆盖请求体读取到响应完成的全程），长上下文推理建议配置 `timeout: 3600s`；如有数十 MB 含图请求，可设置顶层 `max_body_mb: 0`（默认 `32` MiB）。
- **本地目标关闭脱敏扫描**：对纯内网自建模型，建议设置 `redaction.mode_by_target.local: off`，避免对大请求体做正则扫描。

---

## 在自托管组织网关中绑定自己的 ChatGPT 订阅

通过安全端口转发，用 `http://127.0.0.1:<本机端口>/admin/` 打开管理台。选择「模型渠道 → 添加渠道 → 使用 ChatGPT 登录」，指定订阅本人的 `org:租户/成员ID`，由本人在发起登录的浏览器中授权。回调复用该端口，无需另外开放公网端口。组织模式使用本机 `user.key` 派生的独立密钥对订阅凭据加密，保存在网关数据库中。备份与恢复须同时保护这两项数据。

个人订阅须用 `渠道名/模型名` 显式调用。工作区须允许个人模型和 `external-strong`，并满足组织的数据分级规则。其他成员无法发现或调用该渠道。解除绑定后，网关会删除本地凭据，厂商授权可在 ChatGPT 设置中撤销。

个人审查自动化默认关闭。启用时须在服务环境配置 `GATEHOUSE_REVIEW_PUBLIC_KEY`（Ed25519 原始公钥的标准 Base64），并在授权前指定本人 Gitea 登录名。受信任的审查服务须核实 PR 归属，使用独立的短期签名身份。审查只允许通过 Responses 调用所选首个模型。审查服务不接收 ChatGPT 登录凭据。不要向多个成员分发同一个人的订阅。

## 作为团队网关（替代 New-API）

除个人本机网关外，Gatehouse 内置面向小团队与内部集群的多 Key 管理、用量限额、多协议适配与 Web 控制面板。

> **注意**：多 `sk-` API Key 功能仅在 `personal` 模式可用；`org` 模式不支持 `sk-` Key（会返回 `401`）。

### 多 API Key 与用量限额

通过 CLI 或 Web 控制台签发持久化 `sk-` 密钥（SQLite 仅存储 SHA-256 哈希与前缀）：

```sh
gatehouse apikey create --name alice --models ds/deepseek-chat --rpm 30 --rpd 1000 --concurrency 4 --json
gatehouse apikey create --name bob --tokens-daily 1000000 --tokens-monthly 20000000 --json
gatehouse apikey list                              # TOKENS 列显示 今日 / 本月 / 累计 用量与配额
gatehouse apikey update <id> --rpm 60 --rpd 2000   # 在线更新，无需重发密钥
gatehouse apikey update <id> --tokens-total 0      # 0 表示不限
gatehouse apikey disable <id>
gatehouse apikey enable <id>
gatehouse apikey reset <id> --json                 # 轮换生成新密钥，旧密钥立即失效
gatehouse apikey delete <id>
```

**限额检查顺序**：**并发 → RPM → 每日次数（RPD）→ Token 配额**

- 上游 5xx 或网关自身失败（`status >= 500`）不占用每日额度；RPM 滑窗在准入时计数。
- 限额状态驻留内存；进程重启后每日已用次数会从 `request_log` 自动恢复，RPM 滑窗与实时并发计数重置。
- 默认保留最近 `90` 天 `request_log`（可通过顶层 `request_log_days` 配置，`0` 表示永久保留）。
- **按 Token 量限额**：支持为每把 Key 分别设置每日、每月、累计 Token 配额（输入 + 输出，含流式），`0` 为不限。用量在请求完成后记账，越过配额的当次请求正常完成，**下一次**请求返回 `429 token_quota_exceeded`（每日/每月配额附带 `Retry-After`）。Token 账本独立存储在 `key_token_usage` 表中，不随 `request_log` 清理；控制台「清零用量」仅清零账本，不换密钥。

### 入口协议与客户端配置

| 客户端 / 协议 | 网关端点 | 客户端配置要点 |
| --- | --- | --- |
| OpenAI Chat Completions | `POST /v1/chat/completions` | `base_url` 设为 `http://<host>:<port>/v1`，Bearer 填 `sk-...` |
| Claude Code（Anthropic Messages） | `POST /v1/messages`、`POST /v1/messages/count_tokens` | `ANTHROPIC_BASE_URL=http://<host>:<port>`、`ANTHROPIC_API_KEY=<sk-...>` |
| Codex（OpenAI Responses） | `POST /v1/responses` | 配置 `wire_api = "responses"`，`base_url` 指向 `http://<host>:<port>/v1` |

- `model_aliases` 可将外部客户端请求的名称按顺序映射为网关路由组或 `<provider>/<model>`（支持精确匹配或 `path.Match` 通配），响应中的 `model` 字段保留客户端原始请求名。
- provider 支持 `system_prompt`（向首条 system 消息前拼接，行为对齐 New-API）与 `extra_body`（顶层合并到出站 JSON）。

### Web 控制面板（admin）

默认配置已开启控制台（`admin.listen: 127.0.0.1:7789`），首次访问可使用启动日志中的设置码创建管理员，或通过 CLI 设置密码：

```sh
echo 'your-strong-password' | gatehouse admin set-password --user admin
```

随 `gatehouse serve` 启动后访问 `http://<admin_listen>/admin/`：

- **概览与门禁流**：实时查看「密钥鉴权 → 策略与限流 → 隐私脱敏 → 上游调度」四级关卡分流（`1h` / `24h`）、今日 KPI、24 小时柱状节奏图与实时并发/RPM。
- **访问密钥**：团队 `sk-` 密钥增删改/启停/轮换（一次性展示明文）、RPM/RPD/并发及 Token 配额（今日/本月/累计）用量条与「清零用量」。
- **统计分析**：支持 `24h` / `7d` / `14d` / `30d` / `90d` 时间范围与密钥/模型筛选（筛选条件写入 URL 可分享）；提供 Token 用量趋势堆叠图、模型与密钥排行、请求量与异常、耗时与首字延迟、状态/耗时分布、星期×小时热力图及明细表，支持导出 CSV（数据源 `GET /admin/api/stats`）。
- **请求日志**：多条件检索与详情抽屉，展示路由后端与路由原因。
- **在线配置编辑与热重载**：支持在面板直接编辑 **模型渠道**（含连通探测与 `db:<name>` 密钥直写）、**路由组与模型别名**、**智能路由**、**隐私脱敏规则**（含右侧实时演练）、**常规参数**、**服务与端口**及底部折叠的 **直接编辑 YAML**。所有修改通过 `base_hash` 乐观锁校验后原子生效。
- **深浅色主题与响应式**：奶油色/陶土色配色体系与深色侧栏，支持浅/深色切换，适配桌面与窄屏抽屉导航。

<details>
<summary>热重载语义与运维说明（点击展开）</summary>

1. **无损在途请求**：所有请求在进入门禁流水线时绑定当前配置快照；热重载通过原子切换快照立即对新请求生效，正在执行的流式或长耗时请求不会被打断。
2. **字段生效范围**：
   - **支持热重载即时生效**：`providers`、`routing_groups`、`default_group`、`model_aliases`、`redaction`、`max_body_mb`、`request_log_days`、`tokens.default_ttl`。
   - **需重启进程生效**：`listen`、`mode`、`data_dir`、`admin.*`、`meter.*`、`audit.*`、`org.*`、`plugins.*` 等启动基础设施字段（修改后接口与控制台会返回 `restart_required` 提示）。
3. **外部监听与信号**：`gatehouse serve` 自动轮询 `config.yaml` 变更（约 1.5s 内校验加载），也支持发送 `SIGHUP` 触发立即重载；若新配置不合法，网关保留上一有效快照运行并在控制台暴露 `last_error`。
4. **配置写回与自动备份**：Web 面板保存或回滚会以结构化 YAML 原子写回 `config.yaml`（权限 `0600`，**手写 YAML 注释将被移除**）；改写前自动备份至 `<data_dir>/config-history/`（最多保留 30 份），支持逐行 Diff 查看与一键回滚。
5. **上游密钥安全存储**：可通过控制台或 `PUT /admin/api/providers/<name>/key` 将上游密钥写入 SQLite 密钥库并引用 `db:<name>`，避免明文密钥落入 `config.yaml` 或备份历史。
6. **安全建议**：`admin.listen` 建议仅绑定 `127.0.0.1` 或内网地址，再通过 SSH 端口转发或带 IP 白名单/HTTPS 的反向代理暴露，切勿直接对公网裸露管理端口。

</details>

### 反向代理链路参考配置示例

若将 Gatehouse 串入 `Nginx -> Gatehouse -> smart-router -> SGLang` 等内网链路，可参考如下最小配置：

```yaml
listen: 127.0.0.1:7788
mode: personal
max_body_mb: 0                    # 不限制大上下文/多图请求体大小
request_log_days: 90

admin:
  listen: 127.0.0.1:7789          # 仅监听本机，配合 SSH 隧道或反向代理白名单访问
  session_ttl: 12h

providers:
  - name: ds
    base_url: http://127.0.0.1:8080/v1
    target: local                 # 必须标为 local，保留流式且不触发外部缓冲
    timeout: 3600s                # 长上下文生成超时
    models: [deepseek-chat]
    system_prompt: |
      每次在 <think>...</think> 块中进行内部推理思考时，请使用简体中文撰写。

default_group: main
routing_groups:
  main:
    type: order
    members: [ds/deepseek-chat]

model_aliases:
  - match: "claude-*"
    use: main
  - match: "gpt-*"
    use: main

redaction:
  mode_by_target:
    local: off                    # 纯内网自建模型关闭脱敏扫描
    external: mask
  # vault_persist: true           # 可选：占位符对照表加密（AES-256-GCM）落盘到 gatehouse.db，重启 / 热升级后仍可回填；默认关闭
  # sources:                      # 可选：按检测器插件调整（NER 插件见 plugins/astrlink-detector/README.md）
  #   ner:
  #     min_confidence: { default: 0.8, person: 0.9, date: 0.9, account: 0.7 }
  #     max_action: mask            # NER 结果最多脱敏、不拦截；先用 audit 影子运行观察误报
  #     timeout: 3s
  #     on_error: rules_only        # 插件超时 / 出错 / 重启中时只用规则继续，不返回 503
```

---

## 内置智能分层路由（`providers[].tiered`）

将原本独立的 `smart-router` 能力内嵌进单个 provider，支持 `shadow` 与 `active` 两种模式无缝切换（热重载自动保留同一 `Router` 的前缀估算校准缓存与实时健康探测器）：

- **`mode: shadow`**：请求仍透传至 `providers[].base_url`（如现网独立路由服务），Gatehouse 后台运行相同前缀估算与调度决策，读取响应头 `X-Router-Backend` 统计 Shadow 预测一致率与偏差样本，不改变任何线上路由行为；此模式下拒绝触发 `/starters/warm`（返回 HTTP `409 shadow_mode`）。
- **`mode: active`**：Gatehouse 直接通过分级后端列表调度（可省去独立路由进程，`base_url` 可留空），支持短/长请求自动升降级、同会话粘性滞回（`promote_at` / `demote_below`）、Heavy Miss 空闲调度与 400 超长上下文自动故障转移、`max_tokens` 安全钳制、Tools 确定性规范化排序、中文思考锚点注入，以及高命中 Starter 前缀自动观察与空闲 KV Cache 预热。

控制台路径 `#/tiered` 提供模式切换、节点健康与并发总览、Shadow 一致率与偏差样本重置、近期路由决策流及 Starter 钉选/预热/删除操作；`#/logs` 请求日志同步展示「路由后端」与「路由原因」。

---

## `org` 模式

`mode: org` 时令牌交给 `auth_policy` 插件解析（租户、用户、部门、数据分级、允许的路由组、预算），插件不可用时对所有请求返回 `503`。插件进程崩溃后由 supervisor 按 1 s 起、上限 30 s 的指数退避自动重启，窗口内仍返回 `503`；各插件状态与重启次数见 `/healthz` 的 `plugins`。

### 接 Cloister（`gatehouse-cloister` 插件）

插件的下载、校验、参数与行为以 [插件 README](https://github.com/yiyiSmallti/precinct-dovetail/blob/main/plugins/gatehouse/cloister/README.md) 为准，下面是能直接跑起来的最小配置：

```yaml
mode: org
org:
  policy_timeout: 6s              # 默认 3s；要大于插件的 --timeout（默认 5s）
  # policy_cache: 5s              # 解析结果最多复用多久（默认 5s），也是吊销令牌后还能用的最长时间
plugins:
  - name: cloister
    kind: auth_policy
    path: /opt/gatehouse/plugins/gatehouse-cloister/bin/gatehouse-cloister
    args: [--url, https://cloister.example.com]   # Cloister 地址，不带 /v1
  - name: cloister-audit          # 可选：审计记录同时送往组织平台
    kind: audit_sink
    path: /opt/gatehouse/plugins/gatehouse-cloister/bin/gatehouse-cloister
    args: [--url, https://cloister.example.com]

providers:
  - name: local
    base_url: http://127.0.0.1:8080/v1
    target: local
    models: [qwen3]
  - name: cloud
    base_url: https://api.example.com/v1
    key_ref: env:CLOUD_API_KEY
    target: external
    models: [strong-model]

default_group: local-daily        # 客户端请求 model: auto 时用这个组，必须在每个成员的 allowed_groups 里
routing_groups:                   # 组名要和 Cloister 策略里的组名一模一样
  local-daily:
    type: order
    members: [local/qwen3]
  local-general:
    type: order
    members: [local/qwen3]
  external-strong:
    type: order
    members: [cloud/strong-model]
```

几点必须做到，否则请求会一直失败：

1. **服务密钥**：插件调用 Cloister `/v1/gateway/*` 用的服务密钥从 Gatehouse 进程的环境变量 `GATEHOUSE_CLOISTER_SECRET` 读取（插件继承网关的环境变量），也可以在 `args` 里用 `--secret-file <文件>` 指定文件；不要把密钥直接写进 `args`。
2. **路径和 `--url`**：`path` 指向插件可执行文件本身（`.../bin/gatehouse-cloister`）。缺 `--url` 或缺服务密钥时插件启动即退出，网关反复重启它，所有请求都是 `503 policy_unavailable`，`/healthz` 的 `plugins[].restarts` 会一直增长。
3. **路由组名两边一致**：Cloister 策略的 `rules.models.allowed_groups` 写的是 Gatehouse 的路由组名。Cloister 示例策略用的是 `local-daily`、`local-general`、`external-strong`；Gatehouse 的 `routing_groups` 要有同名的组。不对齐时请求会被拒：请求的组只在一边有，都返回 `403 model_not_allowed`；策略允许、但网关里没有的组不提供任何模型。另外，Cloister 会按数据分级收窄允许的组（示例策略里 `confidential` 只保留 `local-*`），所以机密工作区只能用 `local-` 开头的组。
4. **`model: auto` 与 `default_group`**：客户端请求 `auto`（或不填模型）时，Gatehouse 用 `default_group` 当作请求的组再做策略检查；这个组不在该成员的 `allowed_groups` 里时，**每个** `auto` 请求都会 `403 model_not_allowed`。没配 `default_group` 时 `auto` 也会被拒。因此 `default_group` 要选一个所有成员、所有数据分级都允许的组（按 Cloister 示例策略，就是某个 `local-` 组，例如 `local-daily`）。

### 首期接 Cloister 时的限制

- **不限额**：Gatehouse 会在策略返回预算且余额为 `0` 时拒绝请求，但预算扣减由策略端负责（见 [SPEC 3.6.1](docs/SPEC.md#361-org-模式约束)）。Cloister 首期的策略里没有模型 token 预算，解析结果也不返回预算，所以接 Cloister 时不按用户或部门限额，用量只通过审计上报。
- **脱敏按网关本机配置**：`org` 模式下脱敏仍按本机 `redaction` 配置执行；Cloister 策略下发的 `redaction` 段和 `byo_api` 暂不生效（见 [SPEC 3.7](docs/SPEC.md#37-实现与本-spec-的差异)）。要改脱敏规则，改网关自己的配置。

### 自己写策略插件

插件使用同仓库 `plugin` 包开发：`plugin.Serve(plugin.Set{AuthPolicy: impl})`。五类扩展点与宿主行为详见 [SPEC 3.6](docs/SPEC.md#36-插件接口-v1)。

---

## 状态

| 阶段 | 已实现能力 |
| --- | --- |
| **首期（MVP）** | `G1` 路由组与意图路由 · `G2` 脱敏与回填 · `G3` fail-closed · `G4` 短时效令牌 · `G5` `org` 模式与五类插件扩展点 · `G6` 计量与 OTLP 导出 |
| **扩展能力** | `G7` 多 `sk-` API Key 与次数限额 · `G8` Anthropic / Responses 协议适配 · `G9` Web 控制面板 · `G10` 在线配置热重载 · `G11` New-API 密钥/用量兼容迁移 · `G12` 内置智能分层路由 · `G16` Vault 加密落盘 · `G17` 插件崩溃自动重启 |

参考实现：magpie（路由组、意图路由、Privacy masking） · 许可：MIT
