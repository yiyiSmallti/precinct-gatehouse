# Gatehouse 首期执行 Spec

> **版本**：`0.1` · **对应 PRD**：`0.1`

**目录**：[1. 技术栈](#1-技术栈) · [2. 模块划分](#2-模块) · [3. 关键设计](#3-关键设计) · [4. 里程碑](#4-里程碑与任务) · [5. 测试策略](#5-测试策略) · [6. 风险与对策](#6-风险与对策)

---

## 1. 技术栈

- **语言与 HTTP**：Go 1.26+（受 gRPC / OTel 依赖版本要求），标准库 `net/http` + 轻量路由；SQLite（`modernc.org/sqlite`，无 CGO）负责计量与 Vault 落盘；YAML 配置。
- **插件系统**：`hashicorp/go-plugin` 模式（子进程 + gRPC，含握手魔数与协议版本协商）。接口按其形态定义，是否直接引入该库在实现期决定（MPL-2.0 许可兼容）。
- **可观测性**：使用 `go.opentelemetry.io/otel` 导出 OTLP 计量指标。
- **构建交付**：单二进制，支持 Windows / Linux / macOS 三平台交叉编译；Windows 版面向 Alcove 个人用户。

---

## 2. 模块

```text
cmd/gatehouse              CLI：serve / token issue|revoke / config check / redact try / report
internal/api               OpenAI 兼容入口：请求解析、流式/非流式、错误映射
internal/pipeline          每请求流水线：auth → policy → route → redact → provider → restore → meter → audit
internal/policy            租户上下文解析（personal 内置单用户；org 委托策略插件）、允许路由组、数据分级硬约束、自带 API 判定
internal/route             路由组（order/usage）、意图路由（规则、分类器调用、useEffort）、同回合决策缓存（按 session 标签）
internal/redact            detect（规则包、词典、Never-mask、检测器插件、NER 可选）→ decide → mask（键控哈希占位）→ vault → restore
internal/redact/rules      中国手机号、身份证（校验）、银行卡（Luhn）、统一社会信用代码、车牌、邮箱、内网 IP/域名、密钥形态、上下文例外
internal/provider          OpenAI 兼容出站、超时与重试、健康状态供 order 组使用
internal/token             网关令牌：签发（HMAC 或 Ed25519）、校验、范围（groups/models/tokens/data_class/ttl）
internal/meter             按令牌归因、SQLite 汇总、OTLP 导出、预算与优先级队列的钩子位
internal/audit             审计记录（脱敏后）、本地文件/插件接收器
internal/keystore          个人模式：OS 钥匙串；org 模式：加密文件，KMS 走插件
internal/plugin            五类扩展点接口与子进程宿主：Auth/Policy、AuditSink、Detector、Provider、Hooks
internal/config            YAML 结构、校验、热重载（规则与词典可热重载，监听地址不可）
e2e/                       假提供方、假策略插件、报告模板
```

---

## 3. 关键设计

### 3.1 流水线顺序与模式判定

1. `route` 先确定最终目标（本地组 / 外部 / 自带 API）；
2. `redact` 据此查询 `redaction.mode_by_target` 与数据分级交叉表，决定 `off / audit / mask / warn / block`；
3. `confidential` 且目标为外部时直接 `block`（第二道闸）；
4. 外部目标一律整条缓冲，向提供方以非流式请求；本地目标且模式为 `off / audit` 时允许流式透传。

### 3.2 占位符与 Vault

- **占位符格式**：`{{<KIND>_<8 位哈希>}}`，哈希 = `HMAC(user_key, normalized_value)` 截断；`user_key` 由租户与用户 ID 派生，`personal` 模式为本机随机密钥。
- **Vault 存储**：内存 map（key: `tenant + user + session`），TTL 跟随会话标签，默认 24 h 无活动清除；`redaction.vault_persist: true` 时同时加密写入 SQLite，重启和 FD 热切换之后仍能回填（见 3.7）。
- **告诉模型**：请求被改写（有占位符）时，在第一条系统消息末尾附一段说明（没有系统消息就加一条），请模型在回复和工具调用里原样使用占位符、不要求核实、不换成示例值；说明在脱敏之后加入，不会被脱敏。
- **脱敏范围**：消息正文（字符串、任意类型内容片段的 `text`/`refusal`、内容数组里的裸字符串、非对象的 message 元素）、message 的 `name` 与 `refusal`、历史 `tool_calls` 参数（JSON 的值与对象键）、历史 thinking（`reasoning_content` 等，先替换别处已遮蔽的值再完整检测；适配器转换时本就丢弃 thinking 签名）、工具描述与参数 schema 的说明文字、顶层 `user`（含 Anthropic `metadata.user_id`）、`response_format.json_schema` 的说明与 schema（含 Responses `text.format`）。图片数据与图片 URL 原样发出（审计告警）。
- **回填范围**：按占位符正则扫描，容忍花括号内空白、大小写，以及模型写成单层括号、括号不成对或去掉括号（去掉括号时须是独立的词）；只回填本轮对照表里有的哈希，其余原样返回；覆盖 `choices[].message.content`、`tool_calls[].function.arguments`（JSON 字符串内替换后校验仍为合法 JSON）与 `thinking` 字段。
- **增量检测**：检测器插件的结果按（插件名 + 插件实例与进程代次, 文本）的加盐哈希缓存在进程内（LRU，至多 65,536 段文本），多轮请求重发的历史消息不再调用插件，只扫描新增文本；规则与词典本身很快，不缓存。缓存只存类别、偏移与置信度，不存文本；`min_confidence`、`never_mask` 与动作在取出缓存后才应用，所以热重载这些设置无需清缓存；调用失败不缓存。热重载生成的新快照沿用同一缓存（配置未变、仍是同一进程的插件继续命中；插件被换掉或重启后重新调用），`/healthz` 的 `detect_cache{hits, misses, entries}` 报告命中情况。
- **按来源调整（`redaction.sources.<检测器插件名>`）**：模型类检测器（NER）给的是概率判断，不能像格式确定的规则那样直接拦截，所以可以按插件单独设置（`rules`、`dictionary` 是内置检测器的来源名，检测器插件不能用这两个名字）：
  - `min_confidence`：按类别（小写 kind）的置信度阈值，`default` 作用于其他类别；低于阈值的结果丢弃。置信度为 0 视为插件未打分，不受阈值影响；插件返回 NaN/Inf 时宿主按 0 处理，超出 [0, 1] 的截到边界。比较按插件给出的 float32 精度进行，置信度恰好等于阈值时保留。
  - `max_action`：该来源结果的动作上限（`audit | warn | mask | block`）。如设为 `mask`，目标模式为 `warn/block` 或类别配置为 `block` 时，该来源的结果最多也只脱敏；与规则结果重叠时仍取较强动作，所以规则命中的密钥照样拦截。设为 `audit` 即影子运行：只计数、写审计样本，原样发出，同时规则照常脱敏。
  - `timeout`：单次 `Detect` 的超时，默认 5 s。
  - `on_error`：`fail_closed`（默认，按 `redaction.fail_closed` 处理，即返回 `503`）或 `rules_only`：插件出错、超时、进程不在（含自动重启窗口）或被禁用时，请求继续用规则与词典脱敏，并在审计 `alerts` 记一条告警；同一请求中该插件第一次失败后，剩余文本、意图分类器那次脱敏以及故障转移到的后续候选都不再调用它，整请求最多等一次超时，每个候选的审计记录都带这条告警。代价是退化期间只有规则能识别的类别会被处理（如人名会原样发出）。

### 3.3 插件接口 v1（gRPC，go-plugin 形态）

```text
AuthPolicy    Resolve(request_meta, token) → { tenant, user, department, data_class, allowed_groups, byo_api{enabled,max_class}, budget }
AuditSink     Write(record)                               record 仅含脱敏后字段
Detector      Detect(text, lang, hints) → []Finding{kind, start, end, confidence}
Provider      Chat(request) → response/stream             非 OpenAI 兼容的提供方走此接口
Hooks         OnRequest(ctx, req) → req'（不可改 model/stream/tools）；OnResponse(ctx, resp) 只读
```

插件由配置声明可执行文件路径与版本范围；握手失败不启动。策略类插件不可用时 `org` 模式拒绝服务（fail-closed），`personal` 模式不依赖策略插件。

### 3.4 配置（`personal` 模式样例）

```yaml
listen: 127.0.0.1:7788
mode: personal

providers:
  - name: ds
    base_url: https://api.deepseek.com
    key_ref: keychain:ds
  - name: local
    base_url: http://127.0.0.1:11434/v1

routing_groups:
  default:
    classifier: local/small
    rules:
      - intent: "闲聊、问候、简单问答"
        use: local/small
        useEffort: low
      - intent: "多步推理或长文"
        use: ds/strong
        useEffort: medium
      - tokens > 20000
        use: ds/strong-long
    fallback:
      order: [ds/strong, local/small]

redaction:
  mode_by_target:
    local: audit
    external: mask
  categories:
    phone: mask
    id_card: mask
    bank_card: mask
    secret: block
    person: mask
  dictionary: ~/.gatehouse/words.txt
  never_mask: ["team@example.com"]
  ner:
    enabled: false
  fail_closed: true
```

### 3.5 请求约定与 dsh 接入

> 2026-11-01 与 Alcove 线约定

- **入口协议**：首期入口仅提供 OpenAI Chat Completions。`dsh` 自带的 DeepSeek 适配器使用 Anthropic Messages，不直接指向 Gatehouse；Alcove 在 profile 中使用 `@deepseek-ai/dsh-llm-pi-ai` 配置 `api: openai-completions` 路由，`baseURL` 指向 `http://127.0.0.1:7788/v1`，`apiKey` 为网关令牌。`/v1/messages` 不在首期范围内（见 PRD 3）。
- **`model` 字段**：支持 `auto`（映射 `default_group`）、路由组名或 `<provider>/<model>`。
- **可选请求头**：
  - `X-Gatehouse-Session`：会话标识（同回合路由固定与 Vault 范围；缺失时回退至请求体 `user` 字段，再缺失则 Vault 按令牌、回合按对话哈希）。
  - `X-Gatehouse-Source`：路由规则 `source`。
  - `X-Gatehouse-Data-Class`：`public | internal | confidential`（默认 `internal`，不得高于令牌上限）。
- **响应头（F1）**：`X-Gatehouse-Request-Id`、`X-Gatehouse-Group`、`X-Gatehouse-Rule`、`X-Gatehouse-Effort`、`X-Gatehouse-Model`、`X-Gatehouse-Redaction`（`<模式>; <类别>=<计数>…`）。
- **字段剥离**：请求体顶层字段 `dsh_session_log` 一律在入口删除（含完整明文会话日志，会绕过脱敏）；可通过 `redaction.strip_fields` 追加字段。
- **思考强度映射**：`useEffort` 下发为 `reasoning_effort`（`xhigh`、`max` 降级为 `high`）。

#### 错误码约定

| HTTP 状态码 | 错误码 |
| --- | --- |
| `400` | `redaction_blocked` · `invalid_request` |
| `401` | `missing_token` · `invalid_token` · `token_expired` · `token_revoked` |
| `403` | `model_not_allowed` · `data_class_not_allowed` · `token_budget_exceeded` · `department_budget_exceeded` · `no_allowed_target` · `policy_denied` |
| `500` | `hook_invalid` |
| `502` | `upstream_unavailable` · `upstream_redirect` · `upstream_stream_interrupted` |
| `503` | `redaction_unavailable` · `policy_unavailable` · `policy_invalid` · `hook_unavailable` · `hook_failed` · `local_targets_unavailable` |

### 3.6 插件接口 v1

`plugin/proto/gatehousev1/` 包含五个 proto 文件，同一包名 `gatehouse.plugin.v1`。握手使用 `GATEHOUSE_PLUGIN` 魔数 + 协议版本 `1`，仅允许 gRPC。Go SDK 为同仓库 `plugin` 包：`plugin.Serve(plugin.Set{...})`（单可执行文件可服务一种或多种扩展点，保留 `ServeDetector`）。`plugins[]` 声明 `name`、`kind`（`detector | auth_policy | audit_sink | provider | hooks`）、`path`、`args`、`enabled`。

| 扩展点 | RPC | 宿主行为 |
| --- | --- | --- |
| **Detector**<br>(`detector.proto`) | `Detect(text, lang, hints) → findings{kind, start, end, confidence}`（偏移为 Unicode 码点，`end` 不含） | `redaction.detectors` 列出必需检测器：禁用时，或启动失败、进程退出后自动重启完成前，需要脱敏（`mask/warn/block`）的请求返回 `503`，`audit` 模式仅记告警；`redaction.sources.<名字>.on_error: rules_only` 时改为继续发送并告警（见 3.2）。宿主保留 `confidence`，单次调用超时由 `redaction.sources.<名字>.timeout` 决定（默认 5 s） |
| **AuthPolicy**<br>(`policy.proto`) | `Resolve(token, request_meta{model, route_group, client_ip, request_id, source}) → GatewayContext` | 仅 `org` 模式使用且必须恰好一个。字段与 Cloister `gateway-context.schema.json` 一一对应（`expires_at` 改为 `expires_at_unix`，预算用 `has_*` 区分 `0` 与不限）。gRPC `UNAUTHENTICATED` → `401 invalid_token`，`PERMISSION_DENIED` → `403 policy_denied`，其余错误、超时（`org.policy_timeout`，默认 3 s）或进程不在（含自动重启窗口）→ `503 policy_unavailable`。上下文按 `(令牌, 请求模型, 路由组)` 缓存，至多 `org.policy_cache`（默认 5 s）且不超过 `expires_at`；插件进程不在时不用缓存（fail-closed） |
| **AuditSink**<br>(`audit.proto`) | `Write(records_json[]) → accepted` | 每条审计记录先写本地 JSONL 文件（内置始终开启），再入队异步批量发往各 AuditSink 插件（每批至多 200 条）；失败指数退避重试，队列上限 10,000 条，溢出丢最旧并告警。记录以 `request_id` 唯一去重 |
| **Provider**<br>(`provider.proto`) | `Chat(model, body) → stream {status, content_type, data}` | `providers[].plugin: <名字>` 代替 `base_url`。首条消息带状态码与类型；JSON 一次返回，SSE 分多条。插件不在或 gRPC 失败按可重试上游错误处理（触发故障转移），错误信息仅记状态码 |
| **Hooks**<br>(`hooks.proto`) | `OnRequest(ctx, body) → body'`<br>`OnResponse(ctx, body, status)` | `OnRequest` 在策略之后、路由之前按序执行，可改写请求但不可改 `model`、`stream`、`tools`（违规返回 `500 hook_invalid`）；插件不在或报错返回 `503`。`OnResponse` 只读，在缓冲响应回填后异步调用。钩子在脱敏前运行、可见明文，仅安装可信钩子 |

**审计记录字段**（JSONL 与 AuditSink 共用格式）：`time, request_id, token_id, token_name, tenant, user, department, on_behalf_of, instance_id, workspace_id, policy_version, source, requested_model, data_class, group, rule, rule_reason, effort, attempts[{model,status,error}], model, target, redaction{mode, counts, masked, warned, blocked, restored, samples[{kind,length,action,source,confidence}], alerts}, status, error, prompt_tokens, completion_tokens, latency_ms`（`org` 模式相关字段仅在 `org` 模式出现）。

#### 3.6.1 `org` 模式约束

`mode: org` 时不签发、不接受本机 `ght1.` 令牌，Bearer 令牌整体交由 `AuthPolicy` 插件解析：

- 路由组必须在 `allowed_groups` 内；直连模型必须在 `models` 或某个允许组（含嵌套）成员中；规则选出的候选按同一集合过滤。`org` 模式下空 `allowed_groups` 表示禁止所有组。
- `data_class` 为请求分级下限：`X-Gatehouse-Data-Class` 仅可调高，不可调低。`confidential` 仅走本地目标，本地候选全部失败时返回 `503 local_targets_unavailable`，不降级至外部。
- `budget.tokens_remaining`、`department_tokens_remaining` 为 `0` 时返回 `403`；预算扣减由策略端负责（Gatehouse 仅经 `AuditSink` 上报用量）。
- 占位符键 = `HMAC(本机密钥, 租户 + 用户)`；计量按 `org:<tenant>/<user>` 归因（租户或用户名含 `/` 或 NUL 时为 `org:<tenant>|<user>`，其中 `%`、`/`、`|`、NUL 按百分号转义，避免不同租户/用户拼出同一个 ID）。
- `/v1/models` 按策略列出允许的组与模型；`/healthz` 附带 `policy{plugin, available}`，插件不可用时 `status: unavailable`。

### 3.7 实现与本 Spec 的差异

#### 首期之后补充实现的能力

- **持久化 `sk-` API Key 与次数限额**：基于内存滑窗/计数器的并发、RPM、每日 RPD 限流（重启后每日计数从 `request_log` 恢复）；新增 `gatehouse apikey` CLI。
- **多入口协议适配**：支持 Anthropic Messages（`POST /v1/messages`、`POST /v1/messages/count_tokens`）与 OpenAI Responses（`POST /v1/responses`），含流式/非流式、`thinking` 与 `tool_calls` 互转。Responses 入口在多轮回传时，把输入中的 `reasoning` 项（优先取 `content[]` 的 `reasoning_text`，否则取 `summary[]` 文本；`encrypted_content` 不透明，忽略）写成紧随其后的 assistant 消息（`role: assistant` 消息或合并后的 `function_call` 等工具调用）的 `reasoning_content`，连续多项按序直接拼接；`reasoning` 之后若先出现 user/system/tool 消息或 `compaction`，则丢弃，不计入 `X-Gatehouse-Dropped-Items`。行为与 Anthropic 入口的 `thinking` 块一致：网关只负责回传，是否渲染由上游模板决定。上游 usage 含 `completion_tokens_details.reasoning_tokens` 时透传到 `output_tokens_details.reasoning_tokens`，否则为 `0`。
- **路由与请求增强**：支持 `max_body_mb` 配置（`0` 为不限）、移除 `ght1.` 令牌 `MaxTokens` 整请求串行锁、支持 `model_aliases` 别名映射、provider 级 `system_prompt` 拼接与 `extra_body` 合并、`cached_tokens` 与 `ttft_ms` 统计。
- **内嵌 Web 控制面板与管理 API**：`admin.listen`，提供 PBKDF2 密码哈希、Cookie 会话、`X-Gatehouse-Admin` CSRF 校验与密码修改。
- **配置热重载与全量在线配置管理**：基于快照句柄的原子切换（`internal/live`，在途请求绑定进入时快照不受影响），支持渠道/路由与别名/脱敏/常规参数分节保存（带 `base_hash` 乐观锁冲突检测）、原始 YAML 编辑与语法校验、外部文件监听与 `SIGHUP` 自动重载、`<data_dir>/config-history/` 最多 30 份历史备份与逐行 Diff 回滚、`db:<name>` 上游密钥数据库存储、`providers/test` 连通探测及 `/admin/api/flow` 门禁流统计；其中 `listen`、`mode`、`data_dir`、`admin.*`、`meter.*`、`audit.*`、`org.*`、`plugins.*` 等启动基础设施字段修改后返回 `restart_required` 提示需重启生效，且 Web 写回 YAML 会剥离手写注释。
- **Vault 加密落盘（`redaction.vault_persist`，默认 `false`）**：开启后占位符对照表写穿（write-through）到 `<data_dir>/gatehouse.db` 的 `vault_buckets` / `vault_entries` 表，内存未命中时回查磁盘，因此重启后、以及 FD 热切换期间新旧两个进程共用同一库时，都能回填对方或重启前写入的占位符。
  - **加密**：值为 AES-256-GCM 密文（随机 nonce，AAD 绑定桶与占位符）；桶 id 为会话键的 HMAC，库里不存用户、会话或任何明文。两把密钥都由 `<data_dir>/user.key`（本机 32 字节随机密钥，0600）经 HMAC 域分离派生，不新增密钥文件。占位符哈希同样用 `user.key`，它跨重启不变，所以同一值在重启前后得到同一占位符。
  - **过期**：沿用 `redaction.vault_ttl`（默认 24 h 无活动）。活动时间写入 `vault_buckets.seen_at`（至多每 `min(1 min, ttl/4)` 更新一次），后台清扫和桶重新打开时都按磁盘上的活动时间删除过期行，两个进程看到同一份时间。由于活动时间按上述间隔节流写盘，磁盘上的过期阈值为 `vault_ttl` 加上进程启动以来用过的最大节流间隔（只增不减，热重载把 `vault_ttl` 改短后仍按旧的较长间隔留余量），保证 `vault_ttl` 内仍在使用的会话不会因写盘滞后被提前删除；代价是磁盘上的对照最多比内存多保留这一个间隔（不超过 1 min）。活动时间写入失败时下一个请求立即重试；若写入时发现磁盘上的桶已不存在或已过期（活动时间写入长时间失败，或另一进程以更短的 `vault_ttl` 清扫），而内存中的桶仍在使用，就把内存中的全部对照重新落盘。
  - **并发**：复用 `store.Open` 的 WAL + `busy_timeout`；写入与活动更新都是单条自动提交语句（不用"先读后写"事务，避免另一进程提交后出现 `SQLITE_BUSY_SNAPSHOT`），并由触发器保证新插入的对照都有桶记录；后台清扫则在一个 `BEGIN IMMEDIATE` 写事务里同时删除过期对照、过期桶和没有桶记录的孤儿对照，避免与并发写入交错留下孤儿；活动更新发现桶记录不存在时，也会先删掉该桶名下的孤儿再建桶，不让过期对照被重新激活。落盘失败只记告警、不影响当次请求（对照仍在内存）。
  - **默认关闭的理由**：开启后敏感值会以密文形式长期留在磁盘上，而解密密钥 `user.key` 与数据库在同一目录，加密主要防的是单独拷走、备份或误传数据库文件，挡不住拿到整个 `data_dir` 的人；是否接受这一点由部署方决定。修改该项返回 `restart_required`。验收见 `e2e/g16_vault_persist_test.go`（`e2e/report/G16-vault-persist.md`）。
- **插件崩溃自动重启**：每个启用的插件由一个 supervisor 监控（含启动即失败的插件），进程退出后按指数退避重启（1 s 起、翻倍、上限 30 s；稳定运行满 30 s 后回到 1 s），成功后原子替换 go-plugin client 与实现。策略解析、检测器、Hooks、Provider 与 AuditSink 每次调用都经 `Started.Impl()` 取当前实例，不缓存旧实例。
  - **重启窗口**：保持 fail-closed。需要脱敏的请求返回 `503 redaction_unavailable`；`org` 模式返回 `503 policy_unavailable`，且不使用策略缓存；Hooks 返回 `503 hook_unavailable`；Provider 按可重试上游错误处理（触发故障转移）；AuditSink 记录留在队列里按退避重试。
  - **状态**：重启事件写日志（`plugin process exited; restarting` / `plugin restarted` / `plugin restart failed`）。`/healthz` 新增 `plugins[]{name, kind, state(running|restarting|stopped), restarts, last_exit, last_error}`；有插件不在运行时 `status` 为 `degraded`，必需检测器同时列入 `detectors_unavailable`。
  - **关停与交接**：网关关停和 FD 热切换交接一开始就停止所有 supervisor（在途请求仍可使用正在运行的插件），随后 `Host.Close` 杀掉全部子进程，并等待正在进行的重启结束后再杀掉，不留孤儿进程。`plugins.*` 修改仍返回 `restart_required`，supervisor 不处理配置变更。验收见 `e2e/g17_plugin_restart_test.go`（`e2e/report/G17-plugin-restart.md`）。
- **NER 检测器插件（`plugins/astrlink-detector`，M5）**：独立 Go module（需 cgo，网关主程序仍无 CGO），用 ONNX Runtime 运行 AstrLink Guard int8 模型，识别中英文人名、地址、账号、日期、电话、邮箱、银行卡与密钥；分词器复刻 HF XLM-R Unigram 流水线（与 HF tokenizers 逐 token 对拍一致；唯一有意的差异是文本开头被规范化删掉的控制字符：HF 不推进偏移，会让后续实体的脱敏范围整体前移，插件按原文位置计入），512 token 窗口、128 重叠。模型的密钥与银行卡判断输出为 `NER_SECRET`、`NER_CARD`，不复用规则的 `SECRET`、`BANK_CARD`；URL 与 IP 交给规则。插件只做标签映射和一个下限（`-min`，默认 0.5），阈值、动作上限与超时退化在 `redaction.sources.<名字>` 设置（见 3.2）。模型文件、构建、配置和评测命令见[插件 README](../plugins/astrlink-detector/README.md)。真实模型的端到端验收见 [G19](../e2e/g19_astrlink_test.go)，需提供模型和 ONNX Runtime。
- **内置智能分层路由（`providers[].tiered`）**：
  - **配置 Schema**：`mode`（`shadow` | `active`）、`heavy_miss_threshold`、`health_interval_sec`、`zh_think_anchor`、`backends[]`（`id`, `url`, `tier`, `max_context_tokens`, `max_safe_input`, `promote_at`, `demote_below`, `speed_score`）、`starter_cache`（`enabled`, `canonicalize_tools`, `min_tokens`, `max_tokens`, `min_hits`, `max_entries`, `keepalive_sec`, `check_interval_sec`, `startup_delay_sec`, `entry_ttl_hours`, `persist_path`）。`shadow` 模式要求保留非空 `base_url`；`active` 模式可省略 `base_url`。
  - **后端健康探针**：可为每个 `backends[]` 设置 `health_path`，例如 vLLM 使用 `/health`。省略时使用 `/get_server_info`。探针会从后端 URL 去掉末尾的 `/v1`，再拼接该路径。
  - **运行模式与热重载**：`internal/tiered.Hub` 按 provider 名称维护常驻 `Router` 实例；`buildSnapshot`（含配置校验/预览）无副作用，`live.Manager.OnSwap` 仅在真实快照切换时调用 `Hub.Activate` 原地更新后端与 Starter 参数，完整保留内存前缀缓存、会话滞回表及后台探测协程；响应传播 `X-Router-*` 头并在 SQLite `request_log` 写入 `route_backend` / `route_reason`。
  - **管理接口**：`GET /admin/api/tiered`、`GET /admin/api/tiered/{provider}/starters`、`POST /admin/api/tiered/{provider}/starters/pin`、`DELETE /admin/api/tiered/{provider}/starters/{hash}`、`POST /admin/api/tiered/{provider}/starters/warm`（`shadow` 模式返回 `409 shadow_mode`）、`POST /admin/api/tiered/{provider}/shadow/reset`；验收覆盖 `e2e/g12_tiered_test.go`（`e2e/report/G12-tiered-router.md`）。

#### 尚未实现或受限项

- NER 插件（`plugins/astrlink-detector`）未进入发布产物：CI 只编译 linux/amd64 并上传为构建产物，模型与 ONNX Runtime 需部署方自备；`Detect` 的 `hints` 尚未传消息角色；插件包（`.tgz` + `gatehouse` 字段）安装命令。
- Gemini 原生协议互转；OpenAI Responses 的 `previous_response_id` 有状态续聊（返回 `400 previous_response_not_supported`）；Responses 中 `web_search`、`custom` 等非 `function` 内置工具会被丢弃并在 `X-Gatehouse-Dropped-Tools` 响应头中列出。
- `org` 模式暂不使用 `byo_api` 与策略下发的 `redaction` 段（脱敏仍按本机配置）；`budget.period` 仅透传不解释；`sk-` API Key 仅限 `personal` 模式使用。
- 外部目标含图请求归类为 `image`，默认动作同其他类别（`mask` 模式下视为 `warn`，原样发出并告警），可配置 `image: block`。
- 审计样本仅记录类别、长度与动作，不记录值前缀字符。
- 路由组 `usage` 分摊按进程内累计 token 计算，重启归零。

---

## 4. 里程碑与任务

| 里程碑 | 周期 | 核心交付 | 对应验收 |
| --- | --- | --- | --- |
| **M1 骨架** | 2 周 | OpenAI 兼容入口、单提供方出站、`personal` 配置、令牌签发校验、计量 SQLite、CLI | G4、G6 部分 |
| **M2 路由** | 1.5 周 | `order/usage` 组、意图规则、分类器调用与超时、同回合固定、健康检查与故障转移 | G1 |
| **M3 脱敏** | 3 周 | 规则包与校验、词典、Never-mask、模式表、键控哈希、Vault、回填（含 `tool_calls` JSON 校验）、整条缓冲、审计记录、`redact try` | G2、G3 |
| **M4 插件接口** | 2 周 | 五类扩展点、子进程宿主、假策略插件、AuditSink 文件实现、`org` 模式与 fail-closed | G5（已完成，报告 `e2e/report/G5-org-mode.md`） |
| **M5 NER 可选模块** | 1 周 | Detector 插件形态接入本地小模型，超时退化（视验证周结论） | — |

> **总计**：8.5–9.5 周

---

## 5. 测试策略

只做端到端验收：`e2e/` 使用 Go 启动真实 `gatehouse serve` + 两个假提供方 HTTP 服务 + 假策略插件，运行 G1–G6，断言捕获到的出站请求体、响应、审计文件与计量报表，并输出 Markdown 报告至 `e2e/report/`。规则包样本集存放于 `e2e/fixtures/redaction/`，报告列出每条样本的检测结果，作为脱敏召回率与误报率的可重复证据。不编写单元测试。

---

## 6. 风险与对策

| 风险 | 对策 |
| --- | --- |
| **回填破坏 `tool_calls.arguments` 的 JSON 结构** | 替换后执行 JSON 校验；若失败则标记该回合并原样返回占位符，同时记录审计告警。 |
| **整条缓冲导致长输出首字节延迟** | 外部目标非流式缓冲属预期安全边界；本地目标仍保留流式透传。 |
| **分类器小模型增加调用开销** | 缓存同会话决策，规则命中时跳过分类器；8 s 超时自动走 fallback。 |
| **插件子进程在 Windows 个人模式的体验** | `personal` 模式默认不加载任何外部插件，所有核心能力均内置。 |
