# 不变量清单：gatehouse-core

范围：`internal/` 下 redact（含 rules）、token、keys、keystore、limit、route、policy、pipeline、meter、audit、store、
config、plugin、oai、compat、provider、live、logfmt、api，以及 `plugin/`、`plugins/`、`cmd/`。
不含 internal/tiered、internal/updater、internal/admin。

状态说明：
- **已证明**：在完整有限域上穷举或 Z3 证明，或对真实代码逻辑的忠实形式化（模型与代码对应关系写在证明目录）。
- **反例**：在真实代码上复现了违反（`-tags invariants_cex` 的测试稳定失败）。
- **仅测试未证伪**：随机/属性测试或 fuzz 未发现违反。
- **设计如此**：不变量不成立，但注释/文档表明是有意行为。
- **未处理**：识别了但没有验证。
- **已修复（反例测试转正）**：原反例已修复，反例测试从 `invariants_cex` 标签文件移到普通的 `*_invariant_fixed_test.go`，随普通测试运行。

运行：
- 普通（应全绿）：`go test ./internal/redact/... ./internal/api/ ./internal/limit/ ./internal/token/ ./internal/keys/ ./internal/route/ -run 'Inv' -count=1`
- 已修复的反例（普通测试，应全绿）：`go test ./internal/redact/ ./internal/api/ ./internal/limit/ ./internal/token/ ./internal/pipeline/ -run 'Cex|OrgPrincipal|Interleaved' -v`；
  组织隔离在 e2e：`go test ./e2e/ -run TestCexOrgPrincipalIDCollision -v`（会先构建二进制，约 8s）
- 仍需标签的用例（按设计不修，应失败）：`go test -tags invariants_cex ./internal/api/ -run TestCexOutboundImageURLQuery -v`（图片 URL 查询串原样发出，见 INV-P4）
- fuzz：`go test ./internal/redact/rules/ -run '^$' -fuzz FuzzInvScopeEquivalence -fuzztime 90s`；
  `go test ./internal/token/ -run '^$' -fuzz FuzzInvTokenVerify -fuzztime 45s`
- 形式化：见 `invariants/proofs/gatehouse-core/README.md`（TLC 两个配置 + Z3 脚本）

统计：共 54 条。已证明 4，已修复（反例测试转正）13（原反例 12 条 + 原“设计如此”的 INV-R16；对应 13 个反例编号，CEX-R7 并入 CEX-P1），仅测试未证伪 34，未处理 3。

## 一、脱敏引擎 redact

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-R1 | mask 后再 RestoreText（同一桶）得到原文（往返恒等），包括文本里本来就有大量形似占位符的片段 | redact.go:397 Apply、808 Placeholder、825 RestoreText | 属性测试 5000 次 | 仅测试未证伪 | internal/redact/gatehouse_invariant_test.go `TestInvRedactRestoreRoundTrip` | 生成器限定为内置类别、安全分隔符；超出部分见 R9/R10 |
| INV-R2 | 以安全分隔符插入的规则类敏感值（手机、身份证、银行卡、邮箱、IP、密钥、词典词）不出现在改写后的文本里 | redact.go:397；rules/rules.go:52-69 | 同上 | 仅测试未证伪 | 同上 | 分隔符不安全时见 R11/R12 |
| INV-R3 | 桶内没有命中时，宽松回填不改变文本 | redact.go:825 | 属性测试（随机文本+随机桶） | 仅测试未证伪 | `TestInvRestoreNoHitIsIdentity` | — |
| INV-R4 | 模型的常见改写（单层括号、去括号、大小写、括号内空白）仍能回填为原值 | redact.go:816 placeholderRe、818 canonical | 属性测试 | 仅测试未证伪 | `TestInvRestoreTolerantForms` | — |
| INV-R5 | 注入系统提示的 Hint 中不存在占位符匹配，对任意桶 RestoreText(Hint)=Hint | redact.go:567 Hint、816 | 对固定字符串直接验证正则无匹配（有限域） | 已证明 | `TestInvHintHasNoPlaceholder` | — |
| INV-R6 | 内置类别（规则、词典、astrlink 默认映射）生成的占位符恰为 canonical 形式，能被正则识别 | redact.go:808-823 | 枚举全部内置类别 | 仅测试未证伪 | `TestInvPlaceholderCanonicalBuiltinKinds` | 插件自定义类别不成立，见 R9 |
| INV-R7 | Report（审计记录的脱敏摘要）只含类别、计数、长度、动作，序列化后不含原值 | redact.go Result.Report | 属性测试 | 仅测试未证伪 | `TestInvReportCarriesNoValues` | Alerts 字段不成立，见 R15 |
| INV-R8 | 重叠检测结果的聚类语义：任一成员为 block 则整簇 block；mask 覆盖每个 mask 成员的全部字节；往返恒等 | redact.go:397-535 | 属性测试 4000 次（可编程外部检测器） | 仅测试未证伪 | `TestInvClusterSemantics` | — |
| INV-R9 | 任何检测来源（含插件）产出的占位符都能被回填 | redact.go:808 Placeholder（kind 原样拼入）、816（只认 `[A-Za-z]+(_[A-Za-z]+)*`）、818 canonical（大写化）；plugin/host.go:462（kind 原样透传） | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexPluginKindNotRestorable` | 类别 `person`/`ADDR2`/`人名`/`Person` 的占位符永不回填 → CEX-R1；修复：占位符里的类别统一写成大写 ASCII 规范形（其他字符作分词，全无 ASCII 时写 PII，哈希仍用原类别），回填正则接受类别中的数字 |
| INV-R10 | 不同原值（同类别）得到不同占位符 | redact.go:808；rules/rules.go:185 Normalize | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexPhoneNormalizeCollapsesDistinctValues` | 全角数字手机号 Normalize 为空串，两个号码共享占位符，回填出错值 → CEX-R2；修复：Normalize 把任意文字的十进制数字折成 ASCII、只去掉分隔符、保留其他字符，不再塌缩成空串 |
| INV-R11 | 规则检测对常见 Unicode 等价写法不变（全角数字、NBSP、零宽字符、点分隔） | rules/rules.go:52-69 | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexPhoneUnicodeBypass` | 4 种写法均漏检 → CEX-R3；修复：rules/numbers.go 把全角/其他文字数字、Unicode 空格与连字符、零宽字符、数字间的点折叠成 ASCII 后再跑身份证/手机/银行卡模式，偏移映回原文 |
| INV-R12 | 合法（Luhn 正确）银行卡号无论两侧是什么字符都能检出 | rules/rules.go:52-69 银行卡模式 + Luhn 校验 | 真实代码复现（由 R1 的首轮失败发现） | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexBankCardAdjacentDigits` | 后跟“ 12月”或前接“0001 ”时漏检 → CEX-R4；修复：贪婪匹配失败后按“整组数字窗口”（≤5 组、13–19 位）再试 Luhn |
| INV-R13 | 工具调用参数 JSON 中所有字符串（含对象键）都被扫描 | redact.go:740-803 redactJSONText | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexToolArgumentObjectKeysNotRedacted` | 对象键原样外发 → CEX-R5；修复：redactJSONText 对对象键也脱敏（值仍以原键为上下文前缀检测）；回填本就是对整段 JSON 文本替换 |
| INV-R14 | DetectCache 命中的结果等于当前检测器的结果 | detect_cache.go:46 key（只用插件名+文本） | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexDetectCacheStaleAfterPluginChange` | 同名检测器升级后仍用旧结果 → CEX-R8；修复：缓存键加入检测器身份（插件实现 CacheID=受监管实例号+重启次数；其他实现按值区分），配置不变的热重载仍共享缓存 |
| INV-R15 | 审计中的告警不含请求原文 | redact.go:438（err.Error() 进 Alerts）；pipeline.go:218（rec.Error=code+message）；plugin/host.go:462 | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexDetectorErrorTextInAudit` | 检测器错误文本（可回显请求）原样进入 Report.Alerts → CEX-R9；修复：检测器错误只以 DetectorError 原因（超时/取消/gRPC 状态码/进程不在）进入告警、审计与 503 文本 |
| INV-R16 | 只出现在历史 reasoning/thinking 字段里的敏感值也被替换 | redact.go:542-559（注释：thinking 只替换别处已遮蔽的值） | 真实代码复现 | 已修复（反例测试转正） | internal/redact/gatehouse_invariant_fixed_test.go `TestCexReasoningOnlyValueNotRedacted`；internal/api/gatehouse_outbound_invariant_fixed_test.go `TestCexOutboundUncoveredSlots` 的 3 个 reasoning 用例 | 有意不扫描以免破坏签名；风险高，见报告 CEX-R6；修复：适配器本就丢弃 thinking 签名（redacted_thinking 也丢弃），改写不破坏签名；现先替换别处已遮蔽的值，再对 thinking 字段跑完整检测 |
| INV-V1 | 不同桶键的映射互不可见 | vault.go:124 Bucket、253 Get | 属性测试 | 仅测试未证伪 | `TestInvVaultBucketIsolation` | 桶键本身可碰撞，见 O1 |
| INV-V2 | 并发 Put 同一占位符后，存储中的值与内存一致 | vault.go:223 Put；vault_store.go:95 | 并发测试（-race） | 仅测试未证伪 | `TestInvVaultPersistOrdering` | — |
| INV-V3 | 存储写失败后不丢：下一次同值 Put 重写 | vault.go:223（unsaved 重试） | 故障注入 | 仅测试未证伪 | `TestInvVaultFailedWriteRetried` | — |

## 二、规则扫描 redact/rules

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-S1 | 作用域优化（digitRuns、emailRuns、ipRuns、domainRuns、kvStarts、plateStarts、ifContains*）与对全文 FindAll 的结果完全相同 | rules/scan.go；rules/rules.go Detect | 差分属性测试 20000×4 配置 + fuzz 90s | 仅测试未证伪 | internal/redact/rules/gatehouse_invariant_test.go `TestInvScopeEquivalence`、`FuzzInvScopeEquivalence` | — |
| INV-S2 | Normalize 幂等；同类别规范化相同的值得到同一占位符 | rules/rules.go:185 | 属性测试 | 仅测试未证伪 | `TestInvNormalizeIdempotent` | 不同值规范化相同的情形见 R10 |
| INV-S3 | Detect 输出按偏移有序、区间合法且互不重叠 | rules/rules.go Detect | 属性测试（随 S1 一起检查） | 仅测试未证伪 | `TestInvScopeEquivalence` | — |
| INV-S4 | LowerSameOffsets 返回 ok 时，每个字节偏移不变 | rules/scan.go LowerSameOffsets | 对全部 Unicode 码点穷举 | 已证明 | `TestInvLowerSameOffsetsExhaustive` | — |

## 三、请求管道 pipeline / api / compat（端到端，真实 Server）

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-P1 | 在已覆盖的位置注入敏感值，外部上游收到的请求体不含原值（chat：system、user 字符串、text part、assistant+tool_calls、tool、tool schema；anthropic：system blocks、text、tool_use、tool_result、tools；responses：instructions、input_text、function_call、function_call_output、tools） | pipeline.go:596 serve；redact.go:605 walkRequest；compat/*.go | 属性测试 300 次，httptest 上游抓取请求体 | 仅测试未证伪 | internal/api/gatehouse_outbound_invariant_test.go `TestInvOutboundNoRawValueCoveredSlots` | — |
| INV-P2a | 必需检测器不可用时（fail_closed 默认开），需要 mask 的请求返回 503 且上游零调用 | redact.go:413-440；pipeline.go serve | 端到端测试 | 仅测试未证伪 | `TestInvFailClosedMissingDetector` | `fail_closed: false`、`on_error: rules_only` 是显式降级开关 |
| INV-P3 | 上游回复中的占位符只在本会话桶内回填，换会话不回填 | pipeline.go:652 vaultKey；redact.go:825 | 端到端测试 | 仅测试未证伪 | `TestInvRestoreScopedToSession` | — |
| INV-P4 | 外发请求的任何字符串字段（除设计上放行的 reasoning 与图片外）都不含原值 | redact.go:605-670 walkRequest；compat/anthropic.go（metadata.user_id→user）；compat/responses.go（text.format 原样透传） | 真实 Server 复现 | 已修复（反例测试转正） | internal/api/gatehouse_outbound_invariant_fixed_test.go `TestCexOutboundUncoveredSlots`（engine 层：internal/redact/gatehouse_invariant_fixed_test.go `TestCexUnscannedMessageShapes`） | 7 个非设计位置原值到达外部模型 → CEX-P1（含 CEX-R7）；修复：walkRequest 扫描非对象 message、非对象片段、任意类型片段的 text/refusal、message.name/refusal、顶层 user、response_format.json_schema 的 description 与 schema；图片 URL 查询串仍按设计原样发出，留在 cex 文件 `TestCexOutboundImageURLQuery` |
| INV-P5 | 外部目标的回复在回填前完整缓冲，不会出现占位符被 SSE 分片切开的情况 | pipeline.go:596 serve（upStream 仅在 local 且 mode 为 off/audit 时为真）、838 relayBuffered | 读代码 | 未处理（代码阅读支持成立，无测试） | — | — |
| INV-O1 | org 模式下不同 (tenant, user) 得到不同主体 ID，因而 vault 桶、计量、审计互相隔离 | pipeline.go:428（`"org:"+Tenant+"/"+User`）、652 | 真实二进制 e2e 复现 | 已修复（反例测试转正） | e2e/gatehouse_org_isolation_invariant_fixed_test.go `TestCexOrgPrincipalIDCollision`；internal/pipeline/org_principal_test.go `TestOrgPrincipalIDInjective` | tenant `acme/eng`+user `bob` 与 tenant `acme`+user `eng/bob` 同为 `org:acme/eng/bob`，B 拿到 A 的手机号 → CEX-O1；修复：pipeline.OrgPrincipalID——不含 '/'、NUL 的名字保持 org:T/U 原格式，其余写成 org:esc(T)|esc(U)（不含 '/'，不会等于任何历史 ID）；userKey 在名字含 NUL 时改用主体 ID |
| INV-O2 | org 模式下分类器 Prepare 使用租户隔离的桶和 userKey | api/server.go:260（桶 "classifier"、全局 userKey） | 读代码 | 未处理 | — | 跨租户可关联同值占位符；影响低 |

## 四、计量 meter

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-M1 | 正常 usage 下，令牌累计用量 TokensUsed 单调不减 | meter.go:46 Add、63 TokensUsed | 端到端测试 | 仅测试未证伪 | `TestInvMeterTokensUsedMonotonic` | — |
| INV-M2 | 对任意上游 usage，TokensUsed 单调不减（max_tokens 预算不可回充） | meter.go:46/63；pipeline.go:764-773（usage 原样入账）、369-377（预算检查） | 真实 Server 复现 | 已修复（反例测试转正） | internal/api/gatehouse_outbound_invariant_fixed_test.go `TestCexMeterAcceptsNegativeUsage` | 上游返回 prompt_tokens=-1000000 后用量从 12 变为 -999987 → CEX-M1；修复：oai.UsageOf 把负的用量计数钳到 0（计量、路由用量池、审计、客户端 usage 都从这里取），meter.Add 再兜底钳制 token 与费用 |

## 五、限流 limit

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-L1 | 真并发下在途请求数不超过 Concurrency | limit.go:137 Acquire | 并发测试（-race） | 仅测试未证伪 | internal/limit/gatehouse_invariant_test.go `TestInvLimiterConcurrencyBound` | — |
| INV-L2 | 单调时钟下，任意 60s 窗口内接纳数 ≤ RPM | limit.go:166-177、349 pruneRPM | 随机时间序列 300 次（真实 store） | 仅测试未证伪 | `TestInvLimiterRandomMonotonic` | — |
| INV-L3 | 计数快照非负；release 幂等 | limit.go release | 同上 | 仅测试未证伪 | 同上 | — |
| INV-L4 | 串行且时钟单调时，每日接纳数 ≤ RPD（含跨午夜） | limit.go:79-131 ensureDay、147-200 | TLC（serial 配置，忠实小模型）+ 真实代码随机测试 | 仅测试未证伪 | invariants/proofs/gatehouse-core/limit/LimiterDay_serial.cfg（无错误，353 状态）；`TestInvLimiterRandomMonotonic` | 小模型穷举，不算完整证明 |
| INV-L5 | RPM 拒绝时 Retry-After ∈ [1,60]，且等够 Retry-After 后最老槽位一定被释放 | limit.go:166-176、349-359 | Z3（无界整数，忠实建模 Go 截断除法） | 已证明（前提 t0≤now） | invariants/proofs/gatehouse-core/limit/retry_after_z3.py | 去掉 t0≤now 时可到 61s（低影响） |
| INV-L6 | 锁外取时间、请求交错时，每日接纳数 ≤ RPD | limit.go:79-131（重载时 todayReserved 置 0）、147-157（日期回拨分支） | TLC（concurrent 配置）找反例 → 回到真实代码 | 已修复（反例测试转正） | internal/limit/gatehouse_invariant_fixed_test.go `TestCexRPDOverAdmitAcrossMidnight`、`TestInvLimiterRPDInterleavedMidnight`（随机交错，旧代码 trial 0 即失败） | RPD=1，午夜附近一个晚到请求让第 2 天接纳 2 次 → CEX-L1；修复：keyState 的日期只前进；预留按天记录（reserved[day]），过去日期的晚到请求用 request_log 计数+该日预留判定、不切换状态；非当前日的可计数完成与状态前进时旧日的内存完成数转为该日预留（request_log 行在 release 后才写，偏严）；修复后模型 invariants/proofs/gatehouse-core/limit/LimiterDayFixed.tla 两个配置 TLC 无错误 |

## 六、令牌 token

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-T1 | Issue → Verify 往返，claims 一致 | token.go:104 Issue、137 Verify | 属性测试 | 仅测试未证伪 | internal/token/gatehouse_invariant_test.go `TestInvTokenRoundTripAndExpiryBoundary` | — |
| INV-T2 | 过期边界：now ≥ exp 即过期，exp 前仍有效 | token.go:154 | 边界测试 | 仅测试未证伪 | 同上 | — |
| INV-T3 | 被接受的令牌与某个已签发令牌逐字节相同（签名不可绕过、畸形输入不 panic） | token.go:137-170 | fuzz 45s（约 71 万次）+ 变异测试 | 仅测试未证伪 | `FuzzInvTokenVerify`、`TestInvTokenMutationsRejected` | — |
| INV-T4 | 吊销立即生效 | token.go:172 Revoke | 测试 | 仅测试未证伪 | `TestInvTokenRevocation` | — |
| INV-T5 | 受限 scope 下 AllowsModel 是精确成员判定 | token.go:235 | 属性测试 | 仅测试未证伪 | `TestInvAllowsModelExact` | — |
| INV-T6 | 只有本地个人令牌 exp=0（永不过期）；签发的令牌都有有限寿命 | token.go:52 注释（“0 = never (only the local personal token)”）、116-118（仅 ttl>0 写 exp）；cmd/gatehouse/main.go:534-561 | 真实代码复现 | 已修复（反例测试转正） | internal/token/gatehouse_invariant_fixed_test.go `TestCexNegativeTTLNeverExpires` | `Issue("ops", -1h)` 得到永不过期令牌；CLI `--ttl -1h` 可达 → CEX-T1；修复：Issue 拒绝负 ttl（CLI `--ttl -1h` 报错）；ttl=0 仍是永不过期（本地个人令牌） |

## 七、API key keys

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-K1 | 密钥字符在 62 字母表上均匀（拒绝采样无取模偏差） | keys.go:637 newSecret | 对 [0,248) 穷举，每字符恰 4 个原像 | 已证明 | internal/keys/gatehouse_invariant_test.go `TestInvSecretAlphabetUniformExhaustive` | — |
| INV-K2 | 生命周期：过期边界、禁用、删除后不可用；Reset 后旧密钥立即失效（绕过 10s 缓存） | keys.go:340 Lookup、506、523、565 | 测试 | 仅测试未证伪 | `TestInvKeyLifecycle` | — |
| INV-K3 | 密钥密文绑定 key ID（AAD），换 ID 无法解密 | keys.go:197、219 | 测试 | 仅测试未证伪 | `TestInvSecretEncryptionBoundToKeyID` | — |
| INV-K4 | API key、网关令牌、org 主体的 ID 命名空间互不相交（key_ / tok_ / org:） | keys.go:629；token.go Issue；pipeline.go:428 | 测试 | 仅测试未证伪 | `TestInvPrincipalIDNamespaces` | org 命名空间内部会碰撞，见 O1 |
| INV-K5 | 负的 --ttl 不会生成永不过期的 key | cmd/gatehouse/main.go:877、912、1003（`if *ttl > 0`） | 读代码 | 未处理（与 T6 同源，未单独写测试） | — | — |

## 八、路由 route

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-RT1 | 无分类器时 Decide 对相同输入确定 | route.go:99 Decide | 属性测试 3000 次（tokens_gt、has_image、source、时间窗、用量池规则） | 仅测试未证伪 | internal/route/gatehouse_invariant_test.go `TestInvDecideDeterministicAndWithinMembers` | — |
| INV-RT2 | 候选 ⊆ Members(group)（org 模式 allowed 过滤以此为准，不能越出白名单） | route.go:99、238 Members | 同上 | 仅测试未证伪 | 同上 | — |
| INV-RT3 | 候选无重复，且都是 `<provider>/<model>` | route.go:209、260 expand | 同上 | 仅测试未证伪 | 同上 | — |
| INV-RT4 | 在通过校验的配置上 expand 终止（嵌套至多一层） | route.go:260 | 同上（固定测试配置上的随机请求；未覆盖任意配置） | 仅测试未证伪 | 同上 | — |
| INV-RT5 | 组名与 `<provider>/<model>` 命名空间互斥 | route.go:83 IsGroup；config 校验 | 测试 | 仅测试未证伪 | `TestInvGroupAndModelNamespacesDisjoint` | — |
