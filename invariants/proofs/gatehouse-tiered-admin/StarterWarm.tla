---------------------------- MODULE StarterWarm ----------------------------
(* 预热状态机模型：internal/tiered/starter_cache.go
   模型 <-> 代码对应：
     ver        : 条目内容版本。Observe 的 LCP 收缩 / dedupe 合并改写 SystemMsgs 时 +1
                  （starter_cache.go Observe 中 existing.SystemMsgs = shrunk 处）。
     needs      : StarterEntry.NeedsWarm
     warmedVer  : 后端真正预热过的内容版本（0 = 从未预热）
     snap       : WarmDue 在 RLock 下拷贝的快照版本（cp := *e），0 = 无在途预热（版本从 1 开始）
     runner     : warmRunMu 的持有者："none" | "loop" | "admin"
     trig       : warmTrigger（容量 1 的 channel）中的令牌数
   动作：
     Observe     <-> Observe(): 改内容 + NeedsWarm=true + triggerWarm()（非阻塞发送，满则丢弃）
     LoopWake    <-> syncWarmLoop 收到 warmTrigger 或 timer -> WarmDue(false) 用 TryLock
     AdminWarm   <-> Warm(hash,force=true) -> WarmDue(true) 用 Lock（阻塞）
     Snapshot    <-> WarmDue 里挑出 due 条目并拷贝
     Complete    <-> warmOne 成功分支：按 hash 找到条目，NeedsWarm=false, LastWarmed=now
     Fail        <-> warmOne 失败分支：只写 LastWarmErr，NeedsWarm 保持
   抽象掉的：多个条目、backend 选择、keepalive/backoff 时间、HTTP 细节。
   FIXED=TRUE 时 Complete 只在 snap = ver 时清 NeedsWarm（已实现的修复，INV-T-11）。
   FIXED_WAKE=TRUE 时建模已实现的“唤醒不丢失”修复（INV-T-15）：
     rerun      : StarterCache.warmRerun。WarmDue(false) TryLock 失败时置 TRUE；
                  持锁者释放 warmRunMu 后若 rerun 为 TRUE 则清除并 triggerWarm()（trig=1）；
                  全量（onlyHash=""）运行取得锁后清除 rerun（其快照覆盖之前的请求），管理端单条目 Warm 不清除。
     另外：内容在预热期间被改写（snap # ver）时 Complete 也会 triggerWarm()。 *)
EXTENDS Naturals
CONSTANTS MaxVer, FIXED, ALLOWFAIL, ALLOWTICK, FIXED_WAKE

VARIABLES ver, needs, warmedVer, snap, runner, trig, rerun
vars == <<ver, needs, warmedVer, snap, runner, trig, rerun>>

Init == /\ ver = 1 /\ needs = TRUE /\ warmedVer = 0 /\ snap = 0
        /\ runner = "none" /\ trig = 1 /\ rerun = FALSE

\* 释放 warmRunMu 时：FIXED_WAKE 下若有被挡回的唤醒请求则重新发出 trigger
Release(extraTrig) == /\ runner' = "none"
                      /\ IF FIXED_WAKE /\ (rerun \/ extraTrig)
                           THEN trig' = 1 /\ rerun' = FALSE
                           ELSE UNCHANGED <<trig, rerun>>

Observe == /\ ver < MaxVer
           /\ ver' = ver + 1 /\ needs' = TRUE
           /\ trig' = 1                    \* 非阻塞发送：满了就丢弃，结果仍是 1
           /\ UNCHANGED <<warmedVer, snap, runner, rerun>>

LoopWake == /\ runner # "loop"     \* 循环 goroutine 只有在 select 里（未在跑 WarmDue）才会收令牌
            /\ trig = 1 /\ trig' = 0
            /\ IF runner = "none"
                 THEN runner' = "loop" /\ rerun' = FALSE           \* 全量运行：清除 rerun
                 ELSE runner' = runner /\ rerun' = (rerun \/ FIXED_WAKE)  \* TryLock 失败：原代码直接返回；修复后登记 rerun
            /\ UNCHANGED <<ver, needs, warmedVer, snap>>

Tick == /\ ALLOWTICK /\ runner = "none" /\ runner' = "loop"      \* CheckIntervalSec 定时器
        /\ rerun' = FALSE
        /\ UNCHANGED <<ver, needs, warmedVer, snap, trig>>

AdminWarm == /\ runner = "none" /\ runner' = "admin"         \* 单条目 Warm：不清除 rerun
             /\ UNCHANGED <<ver, needs, warmedVer, snap, trig, rerun>>

Snapshot == /\ runner # "none" /\ snap = 0
            /\ IF needs \/ runner = "admin"
                 THEN snap' = ver /\ UNCHANGED <<runner, trig, rerun>>
                 ELSE snap' = 0 /\ Release(FALSE)   \* 没有 due 条目：WarmDue 返回
            /\ UNCHANGED <<ver, needs, warmedVer>>

Complete == /\ snap # 0
            /\ warmedVer' = snap
            /\ needs' = IF FIXED THEN (snap # ver) ELSE FALSE
            /\ snap' = 0 /\ Release(FIXED /\ snap # ver)
            /\ UNCHANGED <<ver>>

Fail == /\ ALLOWFAIL /\ snap # 0 /\ snap' = 0 /\ Release(FALSE)
        /\ UNCHANGED <<ver, needs, warmedVer>>

Next == Observe \/ LoopWake \/ Tick \/ AdminWarm \/ Snapshot \/ Complete \/ Fail

Spec == Init /\ [][Next]_vars
FairSpec == Spec /\ WF_vars(LoopWake) /\ WF_vars(Tick) /\ WF_vars(Snapshot) /\ WF_vars(Complete)

TypeOK == /\ ver \in 1..MaxVer /\ needs \in BOOLEAN /\ warmedVer \in 0..MaxVer
          /\ snap \in 0..MaxVer /\ runner \in {"none", "loop", "admin"} /\ trig \in 0..1
          /\ rerun \in BOOLEAN

\* INV-T-08：同一时刻最多一个在途预热（由 warmRunMu 保证）
MutualExclusion == snap # 0 => runner # "none"

\* INV-T-11：NeedsWarm=false 且预热过 => 预热的就是当前内容
NoStaleClear == (~needs /\ warmedVer # 0) => warmedVer = ver

\* 无丢失唤醒：需要预热时，最终会被预热（Fail 可无限发生，所以只在 Fail 不发生的公平下检查）
EventuallyWarm == needs ~> ~needs
=============================================================================
