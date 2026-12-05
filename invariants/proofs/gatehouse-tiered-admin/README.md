# gatehouse-tiered-admin：证明与模型运行说明

本目录的内容都只新增，不改仓库源码。

## 1. StarterWarm.tla：starter 预热状态机（TLA+ / TLC）

对应代码：`internal/tiered/starter_cache.go`

| 模型元素 | 代码 |
|---|---|
| `ver`（条目内容版本，Observe 每次 LCP 收缩 +1） | `Observe` 中的 `mergeEntryIntoLocked` / LCP shrink（约 1057–1213 行） |
| `needs` | `StarterEntry.NeedsWarm` |
| `snap`（预热请求所用的内容快照，0=无） | `WarmDue` 在锁内取出 entry 副本，解锁后 `warmOne` 发 HTTP（1515、1602 行） |
| `runner ∈ {none, loop, admin}` | `warmRunMu`：后台循环用 `TryLock`（1522 行），管理端 force 用 `Lock` |
| `trig`（容量 1 的通道） | `warmTrigger chan struct{}`，`triggerWarm` 非阻塞发送（190–198 行） |
| `LoopWake` | `syncWarmLoop` 收到 trigger → `WarmDue(false)`；TryLock 失败则直接返回、trigger 已被消费 |
| `Tick` | `syncWarmLoop` 的定时器（`CheckIntervalSec`） |
| `Complete` | `warmOne` 成功后按 hash 找到当前条目，写 `NeedsWarm=false`（1706 行）；`FIXED=TRUE` 表示修复后“只有快照仍是当前内容时才清除” |
| `Fail` | 预热 HTTP 失败，保留 `NeedsWarm` |

抽象掉的部分：HTTP 内容、后端选择、多条目（单条目足以复现）、hits/LFU、持久化；`ver` 上限 `MaxVer=3`。

运行（在本目录）：

```
TLC="java -XX:+UseParallelGC -cp /home/user/tools/tla2tools.jar tlc2.TLC -workers 2"
$TLC -config StarterWarm.cfg               StarterWarm.tla   # 期望：NoStaleClear 被违反（CEX-T2 / INV-T-11）
$TLC -config StarterWarmFixed.cfg          StarterWarm.tla   # 期望：No error（修复后 102 个可达状态全部满足）
$TLC -config StarterWarmLiveness.cfg       StarterWarm.tla   # 期望：No error（修复 + 定时兜底下 needs ~> ~needs）
$TLC -config StarterWarmLivenessNoTimer.cfg StarterWarm.tla  # 期望：EventuallyWarm 被违反（CEX-T7 / INV-T-15）
```

TLC 会生成 `states/` 和 `StarterWarm_TTrace_*`，可删除。

反例轨迹（已在真实代码上复现）：

- NoStaleClear：`Tick/LoopWake → Snapshot(ver=2) → Observe(ver=3) → Complete` ⇒ `needs=FALSE, warmedVer=2, ver=3`。
  真实代码：`go test -tags invariants_cex -race -run TestInvariantCEX_StaleWarmCompletionClearsNeedsWarm ./internal/tiered/`
- EventuallyWarm（无定时器）：`Observe → AdminWarm(持锁) → Snapshot → Observe(needs=TRUE, trig=1) → LoopWake(TryLock 失败, trig 被消费) → Complete` 之后无人再唤醒。
  真实代码：`go test -tags invariants_cex -race -run TestInvariantCEX_TriggerLostWhileAdminWarmHoldsLock ./internal/tiered/`

MutualExclusion（同时最多一个预热执行者）在 4 个配置的全部可达状态上成立（有限模型穷举）。

## 2. version_order_z3.py：CompareVersions 全预序（Z3）

对应代码：`internal/updater/version.go:91 CompareVersions`（及 `parseSemver`、`cmpPre`）。

把每个预发布标识符抽象为 `(是否数字, 数值, 字符串秩)`，数字 < 字母数字、数字间按数值、字母数字间按字典序、
前缀较短者小、无预发布 > 有预发布；核心三元组按数值比较。对长度 ≤ K 的预发布列表证明：自反、反对称、传递、
相等的传递、取值域 {-1,0,1}。

```
python3 -I version_order_z3.py 4     # K=2/3/4 均输出 PROVED (unsat)
```

与真实代码的对应另由 `internal/updater/updater_invariant_test.go: TestInvariant_CompareVersionsTotalPreorderExhaustive`
在有限域（2768 个版本串、7,661,824 个有序对，含溢出数字、前导零、v 前缀、+build、空白）上穷举直接验证真实函数。

脚本最后一行的 `semantic note ... sat` 不是证明失败：它说明溢出数字（> uint64）退化为字母数字比较，
这会让顺序仍是全预序、但违背 SemVer 数值语义——即 CEX-U1。

## 3. 其他证据

- admin 路由鉴权覆盖：`internal/admin/admin_invariant_test.go: TestInvariant_AllAdminRoutesGuarded`
  用 go/parser 解析 `admin.go` 的全部 `HandleFunc` 注册（60 条），对完整路由集逐条做静态 + 动态检查。
