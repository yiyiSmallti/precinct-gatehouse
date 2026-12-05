# 隐式不变量清单：gatehouse-tiered-admin

范围：`internal/tiered`（重点 starter cache / 自动预热 / 分层选择，提交 7bd8371）、`internal/updater`、`internal/admin`。

状态取值：**已证明**（完整有限域穷举 / Z3 / 忠实形式化的 TLC 模型）、**反例**（真实代码复现）、**仅测试未证伪**、**设计如此**（不变量不成立但为有意行为）、**不适用/未处理**。

运行方式：

```
# 普通（全绿）
go test -race -count=1 ./internal/tiered/ ./internal/updater/ ./internal/admin/
# 反例（修复前预期失败，每个失败即一个反例）
go test -tags invariants_cex -race -run InvariantCEX -count=1 -v ./internal/tiered/ ./internal/updater/ ./internal/admin/
# fix-D 之后：已修复的反例测试移到 *_invariant_fixed_test.go（普通测试）；
# 仅 TestInvariantCEX_TierNotMonotoneUnderValidConfig 留在 cex 文件（它绕过配置校验，修复在校验层，见 INV-T-06'）
# 证明 / 模型：见 invariants/proofs/gatehouse-tiered-admin/README.md
```

## 统计

| 状态 | 数量 |
|---|---|
| 已证明 | 3 |
| 已修复（原反例，fix-D） | 12 |
| 反例 | 0 |
| 仅测试未证伪 | 20 |
| 设计如此 | 2 |
| 不适用/未处理 | 1 |
| **合计** | **38** |

## internal/tiered

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-T-01 | `commonPrefixClean(a,b)` 是 a、b 的公共前缀且是合法 UTF-8（不切断多字节字符） | starter_cache.go:624 | 随机 + 原生 fuzz | 仅测试未证伪 | `TestInvariant_CommonPrefixClean`、`FuzzCommonPrefixClean` | — |
| INV-T-02 | `canonicalizeTools` 幂等，只按 name 重排 tools 数组，不改变其他字段及 tools 多重集合 | starter_cache.go:235 | 随机 | 仅测试未证伪 | `TestInvariant_CanonicalizeToolsIdempotentAndSemantic` | — |
| INV-T-03 | 任意 Observe/dedupe/normalize 后 `entries[k].Hash == k` | starter_cache.go:842,946,1057 | 随机序列 | 仅测试未证伪 | `checkEntriesKeyed`（多个测试调用） | 附注：altHash=`newHash+"-"+k[:8]`，若两条旧键前 8 字符相同会互相覆盖，未在真实路径上构造出来 |
| INV-T-04 | 预热后 `seedWarmedPrefix` 写入的前缀 hash 与真实请求 `analyzeChatBody` 计算的 hash 相同（否则预热永远不命中） | router.go:784,921 | 随机请求体 | 仅测试未证伪 | `TestInvariant_SeedPrefixMatchesAnalyze` | — |
| INV-T-05 | `selectResolvedBackend` 确定性；有未排除后端时不返回 nil/被排除者；有健康者不返回不健康者；有容量足够者不返回容量不足者 | router.go:1034 | 随机 5 万组 | 仅测试未证伪 | `TestInvariant_SelectBackendSafetyAndDeterminism` | — |
| INV-T-06 | 当配置按 tier 单调（PromoteAt、MaxSafeInput 随 tier 递增）时，估计 token 越大选中的 tier 不降 | router.go:1034 | 随机 3 万组 | 仅测试未证伪 | `TestInvariant_SelectBackendTierMonotoneWhenConfigOrdered` | — |
| INV-T-06' | 对任意**通过 config 校验**的配置，tier 随输入长度单调 | router.go:1034；config.go:692 | 构造 | 已修复（配置校验拒绝反例配置；原反例测试绕过校验，保留在 cex 文件） | `starter_cache_invariant_fixed_test.go`：`TestInvariant_TierMonotoneUnderValidatedConfig`（反例配置被 `config.Validate` 拒绝 + 随机多后端已校验配置单调）；原 `TestInvariantCEX_TierNotMonotoneUnderValidConfig` 仍在 cex 文件 | CEX-T6：t1(tier1,promote100,safe500)+t2(tier2,promote1000,safe150)：est=120→tier2，est=200→tier1 |
| INV-T-07 | dedupe/normalize 守恒 Σhits，不丢 Pinned | starter_cache.go:842,946 | 随机 | 仅测试未证伪 | `TestInvariant_DedupeConservesHitsAndPins` | 见 T-03 附注 |
| INV-T-08 | 同一时刻至多一个预热执行者（后台循环/管理端互斥）；并发 Observe/WarmDue/Pin/Delete/Summary 无数据竞争 | starter_cache.go:1515（warmRunMu） | TLC 模型 + `-race` 随机交错 | 已证明（模型，MutualExclusion 在全部可达状态成立）；真实代码仅测试 | `StarterWarm.tla`、`TestInvariant_StarterCacheConcurrentRace` | — |
| INV-T-09 | `syncWarmLoop` 启停/重复启动不泄漏 goroutine | starter_cache.go:1359 | 测试 | 仅测试未证伪 | `TestInvariant_WarmLoopNoGoroutineLeak` | — |
| INV-T-10 | 用一个**精确存在**的 hash 调用 Delete/Pin 只作用于该条目 | starter_cache.go:1822,1870 | 真实路径构造 + 40 次 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_DeleteExactHashRemovesSibling`、`TestInvariantCEX_PinExactHashPinsSibling` | CEX-T1：存在 `H` 与 `H-xxxxxxxx` 时，Delete(H) 约 35/40 次删掉兄弟条目 |
| INV-T-11 | 预热完成只在“所预热的内容仍是当前内容”时清除 NeedsWarm | starter_cache.go:1602–1706 | TLC + 真实代码 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_StaleWarmCompletionClearsNeedsWarm`；修复后模型 `StarterWarmFixed.cfg`、`StarterWarmAllFixed.cfg` | CEX-T2：预热进行中 Observe 触发 LCP 收缩，完成后 NeedsWarm=false、EstTokens 仍是旧前缀 |
| INV-T-12 | 缓存满时，新的高频 family 仍能被跟踪并最终达标 | starter_cache.go:1237（trimLocked） | 构造 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_NewFamilyStarvedWhenCacheFull` | CEX-T3：MaxEntries=2，A、B hits≥2；C 观察 50 次仍不在缓存（新条目 hits=1 每次被 LFU 立刻淘汰） |
| INV-T-13 | direct-hit 只把真正共享存储前缀的请求计入该条目 | starter_cache.go:1057–1213 | 构造 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_DirectHitCountsNonPrefixRequest` | CEX-T4：前 512 字节相同、第 1000 字节分叉的 B 被算成 A 的命中，B 永不入缓存 |
| INV-T-14 | 被 Pin 的条目不会因一次来自不同 origin 的观察而丢失 pin/label/hits | starter_cache.go:1057–1213 | 构造 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_OriginChangeOverwritesPinnedEntry` | CEX-T5：pinned external 条目被一次 local 观察覆盖为 pinned=false hits=1 label="" |
| INV-T-15 | 达标条目触发的事件驱动预热最终会执行（不依赖定时器） | starter_cache.go:190,1359,1522 | TLC 活性 + 真实代码 | 已修复（反例测试转正） | `starter_cache_invariant_fixed_test.go`：`TestInvariantCEX_TriggerLostWhileAdminWarmHoldsLock`；修复后模型 `StarterWarmLivenessNoTimerFixed.cfg` | CEX-T7：管理端 force Warm 持锁时 trigger 被 TryLock 失败消费，B 要等 CheckIntervalSec |

## internal/updater

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-U-01 | `CompareVersions` 是全预序（自反、反对称、传递、值域 {-1,0,1}） | version.go:91 | Z3（长度≤4 的预发布列表）+ 有限域穷举真实函数（2768 版本、766 万有序对） | 已证明 | `version_order_z3.py`、`TestInvariant_CompareVersionsTotalPreorderExhaustive` | — |
| INV-U-02 | 两边都是合法 SemVer 时 `IsNewerVersion` 非自反、反对称（不会来回升级） | version.go:156 | 有限域抽样 | 仅测试未证伪 | `TestInvariant_IsNewerAsymmetricOnSemver` | — |
| INV-U-02' | 当前为非 SemVer dev 构建时也不会“升级”到任意版本 | version.go:156 | 测试 | 设计如此 | `TestInvariant_DevBuildsAcceptAnyByDesign` | dev 构建接受任何不同版本（有注释说明） |
| INV-U-03 | 通过 `ValidateVersion` 的名字做目录名不会逃逸 releases/ | version.go:15 | testing/quick 20 万 | 仅测试未证伪 | `TestInvariant_ValidateVersionNoEscape` | — |
| INV-U-04 | tar 成员名归一化后无 `..`、不以 `/` 开头、无反斜杠 | tar.go:20 | 随机 + fuzz | 仅测试未证伪 | `TestInvariant_TarNameNormalization`、`FuzzNormalizeTarMemberName` | — |
| INV-U-05 | require_signature 下二进制 / SHA256SUMS / SIGNATURE 任一字节被改都被拒 | verify.go:179 | 随机 300 次翻转 | 仅测试未证伪 | `TestInvariant_VerifyRejectsAnyTampering` | — |
| INV-U-06 | 任意 Install/Rollback 序列后：bin 链接指向存在的 release 二进制；`CurrentVersion` 与链接、`.current_version` 一致；上一版本二进制仍在（可回滚）；链接处二进制 sha 等于该 release 的 RELEASE_META | store.go:95,248,466 | 随机序列 | 仅测试未证伪 | `TestInvariant_StoreRandomInstallRollbackSequences` | — |
| INV-U-07 | swap 阶段失败时旧版本仍为活动版本、pending 被清 | store.go:248 | 故障注入 | 仅测试未证伪 | `TestInvariant_InstallSwapFailureLeavesOldVersionActive` | 附注：留下一个完整但未激活的 release 目录（孤儿） |
| INV-U-08 | 两个并发 Install 被 flock 串行化，终态一致 | store.go:248 | 30 次 `-race` | 仅测试未证伪 | `TestInvariant_ConcurrentInstallsSerialized` | — |
| INV-U-09 | Manager 同时至多一个 apply/rollback | manager.go:685 | 64 goroutine | 仅测试未证伪 | `TestInvariant_ManagerBeginOpMutualExclusion` | — |
| INV-U-10 | 预发布数字标识符按 SemVer 数值比较（含超出 uint64 的数字） | version.go:91 | 构造 | 已修复（反例测试转正） | `updater_invariant_fixed_test.go`：`TestInvariantCEX_PrereleaseNumericOverflowOrder` | CEX-U1：`rc.100000000000000000000` < `rc.99999999999999999999` |
| INV-U-11 | require_signature=true 时，被接受的更新的**版本号**也受签名保护（不能把旧的合法签名包冒充新版本，即无签名降级/重放） | github.go:331–337；verify.go:253 | 构造（httptest） | 已修复（反例测试转正） | `updater_invariant_fixed_test.go`：`TestInvariantCEX_SignedArtifactVersionNotAuthenticated`；补充 `github_test.go`：`TestGitHubSourceVersionCoveredBySignature` | CEX-U2：旧签名包 + 伪造 RELEASE_META v9.9.9 → Signed=true，被判定为可升级 |
| INV-U-12' | OCI 源不会“升级”到更低版本 | manager.go:389 | 测试 | 设计如此 | `TestInvariant_OCIFollowsDigestNotVersionByDesign` | OCI 按 tag 的 digest 跟随，digest 变就更新 |

## internal/admin

| 编号 | 陈述 | 出处 | 方法 | 状态 | 证据 | 反例摘要 |
|---|---|---|---|---|---|---|
| INV-A-01 | 除 8 条公开路由外，全部 60 条路由中的 52 条都包在 `s.guard` 内；无 cookie/伪造 cookie → 401，有会话但写请求缺 `X-Gatehouse-Admin` → 403 | admin.go:77–147,189 | go/parser 解析完整路由集 + 逐路由动态请求 | 已证明（对完整有限路由集穷举） | `TestInvariant_AllAdminRoutesGuarded` | — |
| INV-A-02 | 多租户隔离：org A 管理员不能读写 org B | — | 读代码 + 测试 | 不适用 | `TestInvariant_SingleAdminPrincipal` | 管理端只有一个账号，没有 org/租户/角色维度；`mode: org` 只影响 auth_policy 插件 |
| INV-A-03 | `Parse → RawCopy → MarshalRaw → Parse` 往返一致且 MarshalRaw 幂等 | config.go:474,526 | 样例（含 YAML 特殊字面量、嵌套 extra_body） | 仅测试未证伪 | `TestInvariant_ConfigMarshalRawRoundTrip` | — |
| INV-A-04 | GET /admin/api/config 的 raw 原样 PUT 回各 section，配置不变 | config_api.go:75,272 | 样例 + 构造 | 已修复（反例测试转正） | `admin_invariant_test.go`：`TestInvariant_ConfigGetPutSectionsIdempotent`；`admin_invariant_fixed_test.go`：`TestInvariantCEX_ExtraBodyBigIntLostOnRoundTrip` | CEX-A3：extra_body 中 9007199254740993 写回成 9.007199254740992e+15 |
| INV-A-05 | `config.Duration` JSON/YAML 往返对边界值成立 | config.go:407,414 | 边界 + 等比抽样 | 仅测试未证伪 | `TestInvariant_DurationRoundTrip` | — |
| INV-A-06 | 同一真实客户端失败 5 次后被锁（经反向代理时也成立） | auth.go:274；admin.go:218 | 构造 | 已修复（反例测试转正） | `admin_invariant_fixed_test.go`：`TestInvariantCEX_LockoutBypassViaForwardedFor` | CEX-A1：追加式 XFF 下 12 次失败全是 401 |
| INV-A-07 | 每 IP 每分钟至多评估 5 次错误口令 | admin.go:218–241；auth.go:144,157 | 24 并发 | 已修复（反例测试转正） | `admin_invariant_fixed_test.go`：`TestInvariantCEX_LockoutCheckThenActRace` | CEX-A2：24 个并发错误登录全部被评估（401） |
| INV-A-08 | 非法 section / 过期 base_hash 被拒且磁盘配置与 hash 不变 | config_api.go:272–311 | 7 类非法输入 + 过期 hash | 仅测试未证伪 | `TestInvariant_InvalidOrStaleConfigWriteRejected` | — |
| INV-A-09 | 首次 setup 恰好成功一次，之后永远 409 | setup.go:57–110 | 8 并发 × 5 轮 `-race` | 仅测试未证伪 | `TestInvariant_SetupExactlyOnce` | — |
