# 属性测试（property tests）清单

目标：把仓库历史上修过的每个 bug 变成一个能概括该类 bug 的属性测试。本文列出 `origin/main` 上的全部修复、对应的属性测试或不可测的原因，以及是否做过“回退验证”。

## 约定

- **Go**：使用 `pgregory.net/rapid`（`go.mod` 新增的唯一依赖）。测试文件为 `*_prop_test.go`，测试函数为 `TestProp_<Thing>`，与被测代码放在同一目录。
  - `internal/api` 的延迟测试使用 `testing/quick`，因为每个用例都要等一次真实的慢上传。
  - `plugins/astrlink-detector` 是独立的 Go 模块，同样使用 `testing/quick`，所以该模块的 `go.mod` 没有改动。
- **JS**：仓库没有 `package.json`，也没有 JS 测试运行器，所以 JS 测试不引入 `fast-check`，而是用 `node:test` 加自带的种子随机数生成器（mulberry32）。文件名为 `*.prop.test.mjs`。
  - 种子和用例数可用环境变量 `PROP_SEED`（默认 20261205）、`PROP_CASES`（默认 2000）指定。被测模块用绝对路径导入浏览器模块，测试读入源码、把这些 import 换成小桩后用 data: URL 加载。
- **需要外部进程或网络的属性**：都在测试内部搭桩，不改生产代码。
  - provider 插件：测试二进制在 `TestMain` 里检查 `GATEHOUSE_PROP_PLUGIN`，作为 go-plugin 子进程提供服务，宿主走真实握手、超时和重启。
  - SQLite 交错：包装 SQLite 驱动，在指定语句前后暂停或插入写入，按确定顺序驱动竞争（L02、R19）。
  - DNS：本地 UDP DNS 桩，只对测试生成的 `.invalid` 主机名回答 127.0.0.1（M04）。
  - keepalive 和 failover：httptest 上游按受控延迟应答或失败，`Pipeline.SSEKeepaliveInitDelay`、`SSEKeepaliveInterval` 调到毫秒级（P07）。
- **回退验证**：把修复的代码块改回修复前的写法（或等价的仿写），确认属性测试失败并记录反例；再恢复代码，确认测试通过。测试提交里只有测试文件改动，外加 `go.mod`/`go.sum` 中的 rapid 一行；四个新 bug 的修复是单独的提交。
  - “是（仿写）”表示原始修复是 squash 合并或改动较大，验证时按修复前的语义写了等价代码，没有逐字回退。
- **NEW BUG**：在未修改的 main 上就失败的属性。测试保留在文件中，先用 `t.Skip("NEW BUG: …")` 跳过并写明反例；四条随后都已修复（见文末），测试去掉了 Skip。
- **squash 合并说明**：#1、#2、#3、#5、#40、#41 是 squash 合并的，分支上的单个提交（例如 `0924490`、`98ca1f0`）不是 main 的祖先，但它们的代码都在 main 上，所以都计入“在 main 上”。核对方法：在 main 的代码里逐条找到修复内容，并在 main 上做回退验证。
- **分支独有的修复**：没有。`origin/audit/doc-pruning`、`origin/claude/project-thread-pot25s`、`origin/feat/keys-compat-admin`、`origin/fix/redact-placeholder-hint` 上的提交分别已作为 #40、#1–#3、#5、#41 squash 进 main。

## 运行

```
go test -race -run 'TestProp_' ./internal/...
(cd plugins/astrlink-detector && go test -race -run 'TestProp_' ./astrlink/)
node --test internal/admin/ui/js/pages/logs.prop.test.mjs internal/admin/ui/js/pages/keys.prop.test.mjs \
  internal/admin/ui/js/store.prop.test.mjs internal/admin/ui/js/template.prop.test.mjs
```

`internal/admin` 的统计页属性较慢（约 90 秒），`internal/plugin` 的属性会启动真实的插件子进程（约 30 秒）。

rapid 失败时会在 `testdata/rapid/` 下写入 failfile，这些文件不应提交。

## 清单

下表中“验证”一列即“回退验证”：

- **是**：已回退并确认测试失败。
- **部分是**：修复包含多处，其中一部分回退后测试失败，其余部分在该行说明。
- **否**：回退后测试仍通过，或该属性不针对任何回退。
- **—**：没有对应的属性测试。

### 脱敏（redact）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| R01 | 5228183 | 小写化后字符宽度变化（如 İ、Ⱥ）时用了小写文本的偏移，导致发现项错位或漏检 | `internal/redact/rules/scan_prop_test.go` `TestProp_LowerSameOffsetsKeepsEveryOffset`、`TestProp_ScopedScanMatchesWholeText` | 是 |
| R02 | 0924490（#1） | 工具参数作为 JSON 字符串时没有按 JSON 脱敏 | `internal/redact/redact_prop_test.go` `TestProp_ToolArgumentsRedactedAsJSON` | 是 |
| R03 | dcf96e8（#1） | `password=` 等键名上下文中的值（keyed secrets）漏检 | 同上 `TestProp_ToolArgumentsRedactedAsJSON` | 是 |
| R04 | 68e55e8（#1） | 脱敏 JSON 值时临时加的 “key: ” 上下文前缀被掩码改写，掩码应裁剪到前缀之后（key-prefix masks） | 同上 `TestProp_ToolArgumentsRedactedAsJSON` | 是 |
| R05 | 9347339（#1） | 工具 schema 中的文本（描述、default）没有脱敏 | `TestProp_ToolSchemaTextRedacted` | 是 |
| R06 | 0d4e681（#1） | 重叠发现项丢失了 block，掩码范围不是并集 | `TestProp_OverlappingFindingsKeepBlockAndMaskUnion` | 是 |
| R07 | f7bf16e（#2） | 畸形的 `tool_calls` 条目导致 panic，或被放行 | `TestProp_MalformedToolCallsRejected` | 是 |
| R08 | 0924490（#1） | 字典里的空词条在每个偏移处都会命中 | `TestProp_BlankDictionaryTermsIgnored` | 是 |
| R09 | 0417185 / 77ea398（#12） | 大段 base64 内联图片被正则扫描（卡顿 90s）；修复后图片前后的 PII 仍要能检出 | `TestProp_InlineImageSkippedButSurroundingPIIDetected` | 是 |
| R10 | d710b1b（#41） | 回填时没有容忍单层括号或去掉括号的占位符 | `TestProp_RestoreTextToleratesBraceVariants` | 是 |
| R11 | d710b1b（#41） | 提示模型原样使用占位符（新增功能，不是 bug） | `TestProp_AddHintOnceAtEndOfFirstSystemMessage`（功能不变量） | 否 |
| R12 | fa5b199（#33） | failover 时 rules_only 检测器的降级状态没有保留，每次尝试都重新等待超时 | `TestProp_RulesOnlyDetectorWaitedForOncePerRequest` | 是 |
| R13 | fa5b199（#33） | `redaction.sources` 作用到了内置发现项上，插件的 max_action 可以降级内置的 block | `TestProp_SourcesNeverApplyToBuiltinFindings` | 是 |
| R14 | fa5b199（#33） | 分类器的脱敏没有共享检测器降级状态 | `internal/route/scope_prop_test.go` `TestProp_ClassifierRedactionSharesDetectorDegradation` | 是（回退的是 route 里 Prepare 的作用域；api 中的闭包和 pipeline 里“先定 scope 再 Decide”的顺序在测试中照搬，没有单独回退） |
| R15 | ac5d276（#31） | 持久化写入失败的映射之后不再重试 | `internal/redact/vault_prop_test.go` `TestProp_PersistentVaultRecoversEveryMapping` | 是 |
| R16 | ac5d276（#31） | 存储中的桶已过期或被重置，但内存中的桶仍在使用，映射没有重新持久化 | 同上 | 是 |
| R17 | ac5d276（#31） | 会话仍在使用时，存储中的映射按 vault_ttl 过期；热重载缩短 TTL 后没有考虑旧的节流间隔 | `TestProp_StoredBucketOutlivesItsActivityLag` | 是 |
| R18 | ac5d276（#31） | 并发 Put 时，写透到存储的顺序与内存更新顺序不一致 | `TestProp_ConcurrentPutsLeaveStoreEqualToMemory`（-race） | 是 |
| R19 | ac5d276（#31） | sweep 删除条目和删除桶不是原子操作，会留下孤儿条目 | `internal/redact/vaultstore_prop_test.go` `TestProp_VaultStoreSweepLeavesNoOrphans`（包装 SQLite 驱动，在 sweep 的语句之间插入写入） | 是（去掉孤儿删除、去掉 Touch 的孤儿清理、整体换回修复前的 Sweep 都失败；只去掉事务时仍通过，因为孤儿删除会清掉竞争留下的条目，被掩盖） |
| R20 | 8b712bb（#5） | 热重载的 vault_ttl 要到重启后才生效 | `TestProp_BucketExpiresAfterTheEngineTTL` | 是 |

### 协议转换（compat）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| C01 | 98ca1f0（#5） | 并行工具调用在 Responses 流中被重复完成，或名字为空 | `internal/compat/compat_prop_test.go` `TestProp_ResponsesStreamReassemblesParallelToolCalls` | 是（仿写） |
| C02 | 98ca1f0（#5） | 并行工具调用在 Anthropic 流中生成了多余的 block | `TestProp_AnthropicStreamReassemblesParallelToolCalls` | 是（仿写） |
| C03 | 64101b5 | 流中工具名晚于参数到达时，Responses 输出的名字为空 | `TestProp_ResponsesStreamLateToolNames` | 是 |
| C04 | 7e0f0c7（#32） | Responses 的 reasoning 项没有回传为 reasoning_content | `TestProp_ResponsesInputKeepsEveryItem` | 是 |
| C05 | 9ea35a4 | 无法识别的工具输出片段（如 resource、非对象）被丢弃，应保留为文本 | 同上 | 是 |
| C06 | 6d1c6cf | base64 图片对象没有转换；无法转换的图片应保留为文本 | 同上 | 是 |
| C07 | 69c4472（#13） | 文档块、Codex 输入项、custom 工具（custom_tool_call 参数为空）、additional_tools 处理有误 | 同上 | 是 |
| C08 | 0417185（#12） | 工具图片留在 tool 消息里，应移到紧随其后的 user 载体消息 | 同上 | 是（仿写） |
| C09 | 904daf6（#5） | Anthropic tool_result 中的图片被丢弃 | `TestProp_AnthropicToolResultKeepsTextAndImages` | 是 |
| C10 | 64101b5 | JSON 编码的工具输出中的文件没有识别 | `internal/compat/toolfile_prop_test.go` `TestProp_JSONEncodedToolOutputFilesBecomeText` | 是 |

### oai 公共函数

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| O01 | 0417185 / 77ea398 | 换行折叠的 base64 图片被拆成多段；下一行的数字被并入图片 span | `internal/oai/oai_prop_test.go` `TestProp_DataImageSpansCoverExactlyTheImage` | 是 |
| O02 | 25381fd（#5） | 估算 prompt token 时没有计入 tools | `TestProp_EstimateTokensCountsTools` | 是 |
| O03 | 77ea398 | LastUserText 取到了工具图片载体消息，而不是用户的问题 | `TestProp_LastUserTextSkipsToolImageCarriers` | 是 |
| O04 | 69c4472（#13） | 二进制工具输出（如 .docx/.pdf 原始字节）没有拦截；同时普通文本和 ANSI 日志不能被误伤 | `TestProp_BinaryGuardOnlyReplacesBinaryToolOutput` | 是 |

### 管道（pipeline / api）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| P01 | 68e55e8（#1） | 不完整的流（没有 [DONE] 或 finish）被当作成功 | `internal/pipeline/pipeline_prop_test.go` `TestProp_RelayStreamOutcome` | 是 |
| P02 | bdefef6（#8） | 流错误分类不对；非 JSON 行或只有 usage 的块被算作首字 | 同上 | 是 |
| P03 | 1046850（#20） | 等待上游和流式阶段客户端主动断连时记为 502，应为 499 | `TestProp_RelayStreamClientCancelIs499`、`TestProp_UpstreamFailureStatus` | 是 |
| P04 | 355aa73 / 1046850 | 请求体读取错误被一律记为 413；客户端取消应记为 499 | `TestProp_BodyReadErrorClassification` | 是（仿写） |
| P05 | 8d95211（#22） | TTFT 从请求开始计时，把上传时间算进去了 | `TestProp_TTFTMeasuredFromEndOfUpload` | 是 |
| P06 | 226c64a（#24） | latency_ms 包含了客户端上传时间 | `internal/api/latency_prop_test.go` `TestProp_LatencyExcludesUpload`（testing/quick） | 是 |
| P07 | 355aa73、e535b7f、f4b39f0、e4aaaf2、3ce1e1c（#8/#9/#17） | 流中 SSE keepalive；慢请求体期间的 keepalive；keepalive 开始后的 failover；禁用 keepalive；取消与关闭的协调 | `internal/api/keepalive_prop_test.go` `TestProp_KeepaliveNeverCostsTheFailover`（httptest 上游按受控延迟失败或应答，keepalive 间隔调到 5–10ms，-race） | 部分是：f4b39f0 的两处（已写 keepalive 后直接结束、全部失败时不发错误事件）回退后失败。e4aaaf2 的禁用开关是 tiered provider 的 `sse_keepalive_sec<0`，pipeline 级的仿写回退仍通过，不算有效回退，未覆盖；355aa73、e535b7f、3ce1e1c 没有单独回退 |
| P08 | a243a08（#1） | 读取响应时失败的 provider 调用没有计量 | `internal/api/meter_prop_test.go` `TestProp_EveryProviderCallIsMeteredAndAuditedWithoutUpstreamBodies` | 是 |
| P09 | 9347339 / dcf96e8 / 0924490（#1） | 预算竞争、已取消调用、流错误文本、audit 错误 | 同上 `TestProp_EveryProviderCallIsMeteredAndAuditedWithoutUpstreamBodies`；预算竞争一项已被 d42785e 有意改写（不再加锁），不测 | 是（dcf96e8、9347339、0924490；9347339 要靠“调用方截止时间到期、上游未应答”这一结果才能触发） |
| P10 | 68e55e8（#1） | provider 跟随重定向，把请求体和 key 带到别的主机 | `internal/provider/provider_prop_test.go` `TestProp_ProviderNeverFollowsRedirects` | 是 |
| P11 | 8d0e94c（#3） | provider 插件超时没有生效；错误文本回显了请求内容 | `internal/plugin/provider_prop_test.go` `TestProp_ProviderPluginHonorsItsTimeoutAndHidesItsErrorText`（测试二进制在 TestMain 中作为 go-plugin 子进程，走真实握手） | 是（超时、DeadlineExceeded 映射、流中错误文本；c3e38e7 的调用错误文本也回退验证） |

### 路由（route）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| T01 | 0924490 / dcf96e8 / 9347339 / f7bf16e（#1/#2） | turn 缓存的键没有区分 source、reasoning、image、data class；没有 TTL；命中时重新计算候选 | `internal/route/route_prop_test.go` `TestProp_TurnCacheReusesOnlyTheSameTurn` | 是 |
| T02 | dcf96e8（#1） | usage 组的计量：成员重复或嵌套时重复计入，或者漏计 | `TestProp_UsageCreditsEachGroupOnce` | 是 |
| T03 | 6fc14e8（#3） | Members 没有包含规则目标，组织策略放行一个组后，该组的规则路由失效 | `TestProp_DecisionsStayWithinGroupMembers` | 是 |
| T04 | 0924490 / 9347339 / 68e55e8（#1） | confidential 请求被发给外部分类器；分类器看到了不满足条件的规则；未调用分类器也被计量 | `TestProp_ClassifierSeesOnlyEligibleRulesAndNoConfidentialText` | 是 |

### 分层路由（tiered）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| D01 | bdefef6（#8） | commonPrefixClean 反复缩短前缀，导致每次都 LCP-shrunk 和 NeedsWarm | `internal/tiered/tiered_prop_test.go` `TestProp_CommonPrefixCleanIsAFixedPoint`、`TestProp_ShrinkSystemMessagesIdempotent` | 是 |
| D02 | 25381fd（#5） | 目标 URL 拼接成 /v1/v1，并且丢掉了 query | `TestProp_TargetChatURLJoinsPathsOnce` | 是 |
| D03 | 775c993（#9） | 摘要器接受了 finish_reason 不是 stop 的结果 | `TestProp_SummarizerAcceptsOnlyFinishedCompletions` | 是 |
| D04 | 226c64a（#24） | 同一 tier 有多个节点时，所有请求都落到第一个节点 | `TestProp_SameTierPicksLeastLoaded` | 是（仿写） |
| D05 | 7d937b3 / 775c993（#9） | checkpoint 的机密性可以被降级；机密 checkpoint 被写入磁盘 | `TestProp_CheckpointConfidentialityIsMonotonic` | 是 |
| D06 | 7bd8371（#39） | 路由的 tools 哈希和消息前缀哈希没有按规范 JSON 键序计算，预热的前缀匹配不上客户端请求 | `internal/tiered/prefix_prop_test.go` `TestProp_WarmedPrefixMatchesClientKeyOrder` | 是 |
| D07 | 7bd8371（#39） | 规范化后保留的 tools 数组、starter 重新计算键、direct-hit 兼容性校验 | `internal/tiered/starter_prop_test.go` `TestProp_StarterEntriesFollowTheToolCanonicalization` | 部分是：规范化和重新计算键回退后失败；direct-hit 兼容性校验回退后 100 和 2000 个用例都通过：规范化和重新计算键之后没有可达状态能触发它，属于防御性检查，不改生产代码无法单独验证 |
| D08 | bdefef6（#8） | 长 prefill 期间探针误判节点不健康；499 误触发切换；Mooncake L3 写入竞态；X-Context 头透传 | 不可做属性：依赖真实时序、外部 KV 缓存和后端行为；e2e G12 覆盖 | — |
| D09 | 904daf6（#5） | 不健康节点 failover 时选中被排除的节点；健康探针没有带 provider key；控制台保存覆盖了尚未加载的 config.yaml 手工修改（磁盘哈希保护） | `internal/tiered/select_prop_test.go` `TestProp_SelectionNeverPicksAnExcludedBackend`、`TestProp_HealthProbesCarryTheProviderKey`；`internal/live/live_prop_test.go` `TestProp_ApplyNeverOverwritesAnUnseenDiskEdit` | 是 |
| D10 | 775c993、8b712bb、48b9c6f、904daf6（#5/#9） | context_compress 的 reload 中止和磁盘序列化、快照路由隔离、starter 信任边界和预热鉴权、key 写入保护 | 未写（可测，但需要搭起 tiered hub、真实后端预热和摘要器编排；现有单测覆盖） | — |

### 配置（config）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| G01 | 98ca1f0（#5） | 没有 backends 的 tiered provider 被判为 local | `internal/config/config_prop_test.go` `TestProp_DefaultTargetLocalOnlyWhenEveryDestinationIsLoopback` | 是 |
| G02 | 226c64a（#24） | 同一 tier 不允许多个节点 | `TestProp_TieredBackendsMaySharePerTierButNotIDs` | 是 |
| G03 | fa5b199（#33） | NaN 的 min_confidence 通过了校验 | `TestProp_MinConfidenceMustBeWithinUnitInterval` | 是 |
| G04 | 8d0e94c / fa5b199（#3/#33） | 检测器引用的插件类型没有校验；插件可以占用保留的内置源名 | `TestProp_DetectorReferencesNeedDetectorPlugins` | 是 |
| G05 | a5ea1a1 | 显式配置为空的 fallback_dns 被替换成默认值 | `TestProp_FallbackDNSExplicitListIsKept` | 是 |
| G06 | 98ca1f0 / 25381fd（#5） | live reload、批量配置、key 别名 | `internal/api/reload_prop_test.go` `TestProp_LiveReloadAppliesDetectorsAndRetention`；`internal/admin/batch_prop_test.go` `TestProp_BatchSectionsApplyTogetherOrNotAtAll`；`internal/admin/ui/js/pages/keys.prop.test.mjs` `TestProp_KeyScopesStoreWhatAliasesResolveTo`、`TestProp_KeyModelSuggestionsAreProviderModels` | 是 |

### 额度和 key（limit / keys）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| L01 | 588a748（#10） | 数据库拒绝的扣费被丢弃；日期翻转时重新加载忘记了待写的积压 | `internal/limit/limit_prop_test.go` `TestProp_TokenUsageSurvivesLedgerFailuresAndReloads` | 是 |
| L02 | 5189cf9（#10） | 重新加载时的旧快照覆盖了期间落下的扣费（应在 ledgerMu 下重新加载） | `internal/limit/reload_prop_test.go` `TestProp_ConcurrentChargesSurviveReloads`（包装 SQLite 驱动，在 reload 读完 SUM 后或扣费写入后暂停，按确定的顺序交错） | 是（第一版靠并发撞窗口，回退后 10×100 个用例仍通过；改为驱动钩子后回退必失败） |
| L03 | 5189cf9 / b04c501（#10） | OTLP 头、模型过滤、统计页丢弃过期响应、小时桶按本地时区对齐 | `internal/admin/stats_prop_test.go` `TestProp_LocalHourStartsTheWallClockHour`、`TestProp_StatsFollowTheLocalHourAndTheRankedModel`；`internal/admin/otlp_prop_test.go` `TestProp_GeneralSaveKeepsOTLPHeaders`；`internal/admin/ui/js/store.prop.test.mjs` `TestProp_GeneralDraftKeepsTheWholeOTLPBlock`。usage.js 丢弃过期响应（loadSeq）和 settings.js 重新启用 OTLP 未写：都在页面渲染闭包里，需要 DOM，仓库没有 DOM 库 | 是（已写的部分） |
| K01 | 25381fd（#5） | 与 Lookup 并发的禁用、删除、重置被缓存了整个 TTL | `internal/keys/keys_prop_test.go` `TestProp_LookupNeverServesAStaleKey` | 是 |

### 审计和插件（audit / plugin）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| A01 | 8d0e94c（#3） | 写入过程中队列溢出，之后把未发送的记录和已发送的批次一起删掉 | `internal/audit/forward_prop_test.go` `TestProp_AuditForwarderNeverLosesQueuedRecords` | 是 |
| A02 | fa5b199（#33） | 插件返回 NaN 或 Inf 的置信度，导致审计记录无法编码 | `internal/plugin/score_prop_test.go` `TestProp_DetectorScoreIsAlwaysAProbability` | 是（只删去 Inf 判断时测试仍通过，因为 Inf 已被 <0 和 >1 两个分支钳住） |
| A03 | ac5d276（#31） | 插件崩溃后自动重启 | `internal/plugin/provider_prop_test.go` `TestProp_ProviderPluginComesBackAfterACrash`（子进程用 `os.Exit` 崩溃） | 是 |

### 更新器（updater）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| U01 | 509e5f9 | tag 和 digest 同时出现时，tag 残留在仓库名里 | `internal/updater/updater_prop_test.go` `TestProp_ParseImageRefSplitsEveryForm` | 是 |
| U02 | 509e5f9 | 信任了 registry 返回的 Docker-Content-Digest，没有校验 manifest 内容的哈希 | `TestProp_ManifestMustMatchItsDigest` | 是 |
| U03 | f5d11e5 | manual 构建永远无法更新到 SemVer 版本 | `TestProp_IsNewerVersion` | 是 |
| U04 | ce0fa1b（#28） | supervisor 遇到未知 YAML 字段就退回默认配置 | `TestProp_SupervisorConfigIgnoresUnknownFields` | 是（仿写严格解码） |
| U05a | f4ff4c4 | 相对的 home_dir 没有按配置文件目录解析；忽略 GATEHOUSE_HOME | `internal/updater/rounds_prop_test.go` `TestProp_RelativeHomeDirFollowsTheConfigFile` | 是 |
| U05b | f4ff4c4（f02f555 保留） | 失败更新的匹配用 digest 或 version 任一相同即算，换了 digest 的同版本也被拦下 | `TestProp_FailedUpdateMatchPrefersDigest` | 是 |
| U05c | f5d11e5 | ConfirmBoot 在运行的不是待确认版本时也清掉了 pending | `TestProp_ConfirmBootClearsPendingOnlyForTheRunningRelease` | 是 |
| U05d | 25969dc | 自动回滚失败时 pending 被清掉 | `TestProp_PendingKeptWhileAutoRollbackFails` | 是 |
| U05e | 4beb7e3、f02f555 | 健康检查接受 degraded、接受别的启动的 ack、新版本不要求 boot ack | `TestProp_HealthCheckAcceptsOnlyTheLaunchedHealthyChild` | 是 |
| U05f | f4ff4c4 | GitHub 源忽略固定的 tag | `TestProp_GitHubPinnedTagFetchesThatRelease` | 是 |
| U05g | 4beb7e3 | GitHub 资产没有校验 digest；校验失败的文件留在磁盘；大小上限 | `TestProp_GitHubAssetMustMatchItsDigest` | 是 |
| U05h | f02f555 | OCI blob 没有按 manifest 校验大小；失败的 layer 留在磁盘；没有限制读取长度 | `internal/updater/rounds_prop_test.go` `TestProp_OCIBlobMustMatchItsManifestEntry` | 部分是：大小不符、不删除、不限长三处回退后失败；“声明大小超过上限”的提前检查回退后 2000 个用例仍通过，被大小不符和写入超限两道检查掩盖 |
| U05i | 509e5f9 | OCI 检查信任了未校验的 config；引用用 `:` 而不是 `@` 连接 digest | `TestProp_OCICheckTrustsOnlyVerifiedConfigAndNamesTheRef` | 是 |
| U05j | f4ff4c4、a5ea1a1、25969dc | 无人监督时也会下载应用；失败后没有恢复接收请求；成功应用前没有排空；切换失败后保留 pending | `TestProp_ApplyNeedsARestartPathAndEndsDraining` | 是 |
| U05k | 25969dc、f02f555 | 后台自动应用：检查期间被关闭、源被切换、artifact 漂移时仍然安装 | `TestProp_BackgroundAutoApplyInstallsOnlyTheCheckedRelease` | 部分是：切换前复查、预期 digest/version、源检查回退后失败；单独去掉周期复查仍通过（被下载前检查和切换前复查掩盖），三处一起去掉失败；下载后的失败匹配和“仍然符合条件”两项回退后仍通过（漂移的 artifact 先被 digest/version 检查拒绝，被掩盖） |
| U05l | a5ea1a1 | 排空期间仍接收新请求 | `internal/api/drain_prop_test.go` `TestProp_DrainingAdmitsNothingNew` | 是 |
| U05m | f02f555 | /healthz 对任意探针都回 ack | `TestProp_HealthzAcksOnlyItsOwnBootNonce` | 是 |
| U05n | f4ff4c4、509e5f9、4beb7e3、f02f555、a5ea1a1 | release 目录复用、安装不带 digest 时沿用旧 digest、回滚用了 prevDigest、紧急回退没有 releaseDigest 兜底、签名状态来源、缺少 bin 链接时没有回退基线 | `internal/updater/store_prop_test.go` `TestProp_StoreKeepsReleasesAndDigestsConsistent`（状态机） | 是 |

### 管理台（admin / JS）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| M01 | 23ad207（#35） | AstrLink 下载没有自动回退到 GitHub 镜像；镜像列表有重复 | `internal/admin/astrlink_prop_test.go` `TestProp_GitHubDownloadsFallBackThroughMirrors` | 是 |
| M02 | 6dc5e67（#36） | 上游 404 后仍逐个尝试镜像 | 同上 | 是 |
| M03 | 6dc5e67（#36） | GitHub 拿不到 ORT 时没有回退到 PyPI wheel | `internal/admin/astrlink_install_prop_test.go` `TestProp_ORTFallsBackToPyPIWheels`（测试中构造 tgz、zip 和 wheel） | 是（PyPI 回退和 404 即停两处） |
| M04 | 3f1d095 | AstrLink 安装器没有使用更新器的 fallback DNS | `TestProp_AstrlinkInstallResolvesThroughTheFallbackDNS`（真实跑一键安装，下载主机名只有本地 UDP DNS 桩能解析，桩配置为 updater.fallback_dns，前面可插入不可用的 DNS 服务器） | 是 |
| M05 | 226c64a / 8d95211（#22/#24） | 日志页 tok/s 受上传时间影响 | `internal/admin/ui/js/pages/logs.prop.test.mjs` `TestProp_OutputSpeedUsesServiceTime`（node:test，种子生成器） | 是 |
| M06a | 48b9c6f、904daf6 | 修改密码时没有撤销其他会话；session_ttl 热重载只对新登录生效 | `internal/admin/session_prop_test.go` `TestProp_SessionsEndWithThePasswordAndTheLiveTTL` | 是 |
| M06b | #29（976b859，PR 提交 00cbeab） | 品牌设置逐字段校验逐字段写入，非原子；Codex 配置模板把显示名称未转义地写进 TOML 字符串 | `internal/admin/branding_prop_test.go` `TestProp_BrandingSaveIsAllOrNothing`；`internal/admin/ui/js/template.prop.test.mjs` `TestProp_DefaultTemplateCodexBlockIsValidTOML` | 是（修复在 main 上是 squash 提交；修复前的写法取自 PR 提交 00cbeab，用 `gh api` 只读获取） |
| M06c | 904daf6、8b712bb、48b9c6f、588a748、#29 | 日志分页和筛选、保留期默认值、UI 配置默认值和规则谓词、模板保存、复制 key 配置时使用已应用的配置 | 未写：都在页面渲染或事件处理闭包里，需要 DOM，仓库没有 DOM 库，也不允许新装 | — |

### 插件模块（plugins/astrlink-detector）

| id | 来源 | bug | 属性测试 / 不可测原因 | 验证 |
|---|---|---|---|---|
| N01 | c8ea7ea（#34） | 文本开头被 charsmap 删除的字符没有计入偏移，导致实体末尾没有被掩码 | `plugins/astrlink-detector/astrlink/tokenizer_prop_test.go` `TestProp_NormalizeKeepsOriginalOffsets`（testing/quick） | 是 |
| N02 | c8ea7ea（#34） | 窗口归属的计算是二次复杂度 | 不可做属性：属于性能问题，结果相同；需要 ONNX 模型 | — |

### 不可测：文档、CI、部署、e2e

| id | 来源 | 内容 | 原因 |
|---|---|---|---|
| X01 | 66b5608 / 16489c7（#15） | systemd pull timer 改用 OnActiveSec 和 OnUnitInactiveSec 重新触发 | 只有 systemd unit 文件，没有代码 |
| X02 | 8e62cbc（#38） | release 用 zig cc 针对 glibc 2.28 构建 | CI 配置 |
| X03 | 0e3bb5f（#40） | 文档约束接入 CI，裁剪生成的报告 | CI 和文档 |
| X04 | 2ee9960 | 文档地址脱敏 | 文档 |
| X05 | 3790314 | PR 中保持生成的 e2e 报告不变 | 仓库杂务 |
| X06 | 33ae80d | e2e 等待取消前先排空上游请求体 | e2e 不稳定的修复，只改了测试代码 |
| X07 | 8a65aaa（#4） | 策略缓存默认值从 60s 改为 5s | 只是常量默认值；行为需要运行中的 AuthPolicy 插件子进程，且没有可注入的时钟；e2e G5 覆盖 |

## 汇总

- 清单共 107 行：100 行代码修复，7 行文档、CI、部署和 e2e（X01–X07，不可测）。
- 100 行代码修复中：
  - 91 行“是”：已回退验证。
  - 4 行“部分是”：P07、D07、U05h、U05k。
  - 1 行“否”：R11（新增功能，属性是功能不变量，没有对应的回退）。
  - 4 行没有属性测试：D08、N02（不可做属性），D10（需要较大的 tiered hub 搭建），M06c（需要 DOM）。
- 属性测试函数共 102 个（Go 和 JS），其中 4 个是 NEW BUG 的属性，修复后已去掉 Skip。

### 回退后仍通过（被掩盖）的修复

下列修复已按原样回退，但属性测试仍通过。原因都是另一道检查先拦住了同样的输入。不改生产代码就无法单独证明它们。

| 修复 | 回退内容 | 为什么被掩盖 |
|---|---|---|
| D07 7bd8371 | direct-hit 兼容性校验 | 规范化和重新计算键之后，族哈希命中而兼容键不同的状态不可达 |
| U05h f02f555 | 声明大小超过上限的提前检查 | 大小不符检查和写入超限检查拦住同样的输入 |
| U05k 25969dc | 单独去掉周期复查 | 下载前检查和切换前复查拦住同样的输入；三处一起去掉时测试失败 |
| U05k f02f555 | 下载后的失败匹配；“仍然符合条件”检查 | 漂移的 artifact 先被 digest/version 检查拒绝 |
| R19 ac5d276 | 只去掉 sweep 的事务 | 孤儿删除会清掉竞争留下的条目（其余三处回退都失败） |
| P07 e4aaaf2 | pipeline 级的仿写 | 真正的开关在 tiered provider 的 `sse_keepalive_sec`，仿写不等价，不计为回退验证 |
| A02 fa5b199 | 只去掉 Inf 判断 | Inf 已被 <0 和 >1 两个分支钳住（NaN 判断回退后失败） |

## 新发现的 bug（NEW BUG，已修）

1. **Anthropic 流中工具名晚于参数到达**
   - 位置：`internal/compat/anthropic.go` `AnthropicTranslator.OnChunk`
   - 问题：在工具调用的第一个片段就发送 `content_block_start`。如果 id 和 name 在后续 chunk 才到达，tool_use block 的 id 和 name 都是空的。64101b5 只修了 Responses 翻译器。
   - 反例：chunk1 `{index:0, function:{arguments:"{\"k\":0,\"v\":\"\"}"}}`，chunk2 `{index:0, id:"call_0", function:{name:"tool_a"}}`，结果为 id `""`、name `""`。
   - 测试：`TestProp_AnthropicStreamLateToolNames`
   - 修复：工具调用等 id 和 name 都到齐后才发 `content_block_start`，此前到达的参数先存着随后补发；流结束时还没开始的调用照样发出。

2. **tiered `shrinkSystemMessages` 受存储的键序影响**
   - 位置：`internal/tiered/starter_cache.go` `shrinkSystemMessages`
   - 问题：存储的系统消息仍是客户端的 `{"role","content"}` 键序时，即使内容已经是传入内容的前缀，也会返回 shrunk=true。这会导致重新预热，pinned starter 失配。
   - 反例：存储内容为 `"You are"×293`（2049 字节），传入内容相同但以 `{"content","role"}` 键序编码，结果 ok=true、shrunk=true。
   - 测试：`TestProp_ShrinkSystemMessagesIgnoresStoredKeyOrder`
   - 修复：最后的比较改用 `systemMsgsNormalizedEqual`，按内容而不是按字节比较。

3. **`DataImageSpans` 吞掉下一行**
   - 位置：`internal/oai/dataimage.go` `scanBase64`（`allowWrap=true`，脱敏使用）
   - 问题：图片最后一行是满行且无填充时，如果下一行是长度为 4 的倍数、只含 base64 字符的词，这一行会被并入图片 span，脱敏随之跳过。
   - 反例：
     - `"data:image/png;base64," + base64(300 个零字节) + "\nNote"`：span 为 [0,427)，应为 [0,422)。
     - 在 `redact.detect` 中，`"银行卡号如下 " + 1140 字节、按 76 列折行的图片 + "\n4111111111111111"`：0 个发现项。1141 字节（有填充）时为 1 个。
   - 测试：`TestProp_DataImageSpansNeverSwallowNextLine`
   - 修复：折行后最后一行无填充时，span 不再并入这一行（大小仍按完整载荷计），所以下一行的卡号照样被检出（`TestInlineImageThenCardOnNextLine`）。

4. **limit 日期切换竞争时当日计数被清零**
   - 位置：`internal/limit/limit.go` `Acquire`（约第 148–156 行）
   - 问题：ensureDay 与加锁之间，另一个日期的重新加载切换了 `ks.day`，Acquire 随后把 `tokToday`（跨月时还有 `tokMonth`）清零，但没有重新加载。之后同一天的请求也不会重新加载，与代码注释不符。结果是日额度（以及跨月时的月额度）少计。
   - 反例（依赖竞争）：12-02 的 5 个 worker × 7 次 × 50 token，同时并发查询 11-29、11-30、12-01 的 Snapshot，结果 today=950、total=1750，期望都是 1750。
   - 测试：`TestProp_ConcurrentChargesKeepTodayCounter`
   - 修复：由不变量修复一并解决：键的当前日期只向前移动，读更早的日期按过去的日子查询，不再把 `ks.day` 切回去，所以 Acquire 不会再看到日期被切走后清零的状态。对应的两个属性测试改为日期只向前取。

另有两项观察，没有写成失败的属性：

- 一键安装器（`internal/admin/astrlink_api.go` `runAstrlinkInstall`）把显式的空列表 `updater.fallback_dns: []` 当作“使用默认的 223.5.5.5、119.29.29.29”。而 `config.EffectiveFallbackDNS` 的注释写明显式空列表表示关闭 fallback DNS，更新器也照此执行（G05）。这只是读代码发现的：要在测试里看到差别，就得向真实的公共 DNS 发查询，所以没有写成属性，也不计为 NEW BUG。
- `route.Decide` 第一次（未命中缓存）返回的 `Decision.Candidates` 与缓存条目共用底层数组。目前没有调用方修改它。
