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
   FIXED=TRUE 时 Complete 只在 snap = ver 时清 NeedsWarm（建议的修复）。 *)
EXTENDS Naturals
CONSTANTS MaxVer, FIXED, ALLOWFAIL, ALLOWTICK

VARIABLES ver, needs, warmedVer, snap, runner, trig
vars == <<ver, needs, warmedVer, snap, runner, trig>>

Init == /\ ver = 1 /\ needs = TRUE /\ warmedVer = 0 /\ snap = 0
        /\ runner = "none" /\ trig = 1

Observe == /\ ver < MaxVer
           /\ ver' = ver + 1 /\ needs' = TRUE
           /\ trig' = 1                    \* 非阻塞发送：满了就丢弃，结果仍是 1
           /\ UNCHANGED <<warmedVer, snap, runner>>

LoopWake == /\ runner # "loop"     \* 循环 goroutine 只有在 select 里（未在跑 WarmDue）才会收令牌
            /\ trig = 1 /\ trig' = 0
            /\ IF runner = "none" THEN runner' = "loop" ELSE runner' = runner  \* TryLock 失败直接返回
            /\ UNCHANGED <<ver, needs, warmedVer, snap>>

Tick == /\ ALLOWTICK /\ runner = "none" /\ runner' = "loop"      \* CheckIntervalSec 定时器
        /\ UNCHANGED <<ver, needs, warmedVer, snap, trig>>

AdminWarm == /\ runner = "none" /\ runner' = "admin"
             /\ UNCHANGED <<ver, needs, warmedVer, snap, trig>>

Snapshot == /\ runner # "none" /\ snap = 0
            /\ IF needs \/ runner = "admin"
                 THEN snap' = ver /\ UNCHANGED runner
                 ELSE snap' = 0 /\ runner' = "none"   \* 没有 due 条目：WarmDue 返回
            /\ UNCHANGED <<ver, needs, warmedVer, trig>>

Complete == /\ snap # 0
            /\ warmedVer' = snap
            /\ needs' = IF FIXED THEN (snap # ver) ELSE FALSE
            /\ snap' = 0 /\ runner' = "none"
            /\ UNCHANGED <<ver, trig>>

Fail == /\ ALLOWFAIL /\ snap # 0 /\ snap' = 0 /\ runner' = "none"
        /\ UNCHANGED <<ver, needs, warmedVer, trig>>

Next == Observe \/ LoopWake \/ Tick \/ AdminWarm \/ Snapshot \/ Complete \/ Fail

Spec == Init /\ [][Next]_vars
FairSpec == Spec /\ WF_vars(LoopWake) /\ WF_vars(Tick) /\ WF_vars(Snapshot) /\ WF_vars(Complete)

TypeOK == /\ ver \in 1..MaxVer /\ needs \in BOOLEAN /\ warmedVer \in 0..MaxVer
          /\ snap \in 0..MaxVer /\ runner \in {"none", "loop", "admin"} /\ trig \in 0..1

\* INV-T-08：同一时刻最多一个在途预热（由 warmRunMu 保证）
MutualExclusion == snap # 0 => runner # "none"

\* INV-T-11：NeedsWarm=false 且预热过 => 预热的就是当前内容
NoStaleClear == (~needs /\ warmedVer # 0) => warmedVer = ver

\* 无丢失唤醒：需要预热时，最终会被预热（Fail 可无限发生，所以只在 Fail 不发生的公平下检查）
EventuallyWarm == needs ~> ~needs
=============================================================================
