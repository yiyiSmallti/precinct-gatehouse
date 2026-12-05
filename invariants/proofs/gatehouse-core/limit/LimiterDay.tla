---------------------------- MODULE LimiterDay ----------------------------
(***************************************************************************)
(* internal/limit/limit.go 的按日请求计数（RPD）模型。                    *)
(*                                                                         *)
(* 对应关系：                                                              *)
(*   ksDay/todayCount/todayReserved  <-> keyState.day/todayCount/todayReserved *)
(*   logCount[d]   <-> request_log 中 day=d 且 admitted=1、status<500 的行数   *)
(*                     （请求结束时写入；在途请求不在其中）                *)
(*   Start(p)      <-> pipeline 调用 Acquire 前求值 time.Now()（捕获日期） *)
(*   Ensure(p)     <-> ensureDay(keyID, day)（日期不同则按 DB 重载并把     *)
(*                     todayReserved 置 0）                                *)
(*   Admit(p)      <-> Acquire 的 l.mu 临界区（含“ks.day != day”重置分支  *)
(*                     与 RPD 检查、todayReserved++）                      *)
(*   Finish(p)     <-> release(countable=true, ...) + 写 request_log        *)
(* 抽象掉：RPM、并发上限、令牌配额、DB 错误、ledgerMu（Ensure 视为原子）。 *)
(* 不变量 RPDHolds：任一日期 d 被接纳的请求数不超过 RPD。                 *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Procs, MaxDay, RPD, Concurrent

VARIABLES clock, ksDay, todayCount, todayReserved, logCount, pc, pday, admitted

vars == <<clock, ksDay, todayCount, todayReserved, logCount, pc, pday, admitted>>
Days == 1..MaxDay

Init == /\ clock = 1
        /\ ksDay = 0
        /\ todayCount = 0 /\ todayReserved = 0
        /\ logCount = [d \in Days |-> 0]
        /\ pc = [p \in Procs |-> "idle"]
        /\ pday = [p \in Procs |-> 0]
        /\ admitted = [d \in Days |-> 0]

\* 真实时钟单调前进（跨过午夜）
Tick == /\ clock < MaxDay
        /\ clock' = clock + 1
        /\ UNCHANGED <<ksDay, todayCount, todayReserved, logCount, pc, pday, admitted>>

\* Concurrent=FALSE 时同一时刻只允许一个请求处于 Start..Admit 之间（串行调用 Acquire）
Busy == \E q \in Procs : pc[q] \in {"started", "ensured"}

Start(p) == /\ pc[p] = "idle"
            /\ Concurrent \/ ~Busy
            /\ pc' = [pc EXCEPT ![p] = "started"]
            /\ pday' = [pday EXCEPT ![p] = clock]
            /\ UNCHANGED <<clock, ksDay, todayCount, todayReserved, logCount, admitted>>

Ensure(p) == /\ pc[p] = "started"
             /\ IF ksDay # pday[p]
                  THEN /\ ksDay' = pday[p]
                       /\ todayCount' = logCount[pday[p]]
                       /\ todayReserved' = 0
                  ELSE UNCHANGED <<ksDay, todayCount, todayReserved>>
             /\ pc' = [pc EXCEPT ![p] = "ensured"]
             /\ UNCHANGED <<clock, logCount, pday, admitted>>

Admit(p) == /\ pc[p] = "ensured"
            /\ LET reset == ksDay # pday[p]
                   tc == IF reset THEN 0 ELSE todayCount
                   tr == IF reset THEN 0 ELSE todayReserved
               IN IF tc + tr < RPD
                    THEN /\ ksDay' = pday[p]
                         /\ todayCount' = tc
                         /\ todayReserved' = tr + 1
                         /\ admitted' = [admitted EXCEPT ![pday[p]] = @ + 1]
                         /\ pc' = [pc EXCEPT ![p] = "inflight"]
                    ELSE /\ ksDay' = pday[p]
                         /\ todayCount' = tc
                         /\ todayReserved' = tr
                         /\ UNCHANGED admitted
                         /\ pc' = [pc EXCEPT ![p] = "done"]
            /\ UNCHANGED <<clock, logCount, pday>>

Finish(p) == /\ pc[p] = "inflight"
             /\ IF ksDay = pday[p]
                  THEN /\ todayReserved' = IF todayReserved > 0 THEN todayReserved - 1 ELSE 0
                       /\ todayCount' = todayCount + 1
                  ELSE UNCHANGED <<todayReserved, todayCount>>
             /\ logCount' = [logCount EXCEPT ![pday[p]] = @ + 1]
             /\ pc' = [pc EXCEPT ![p] = "done"]
             /\ UNCHANGED <<clock, ksDay, pday, admitted>>

Next == Tick \/ \E p \in Procs : Start(p) \/ Ensure(p) \/ Admit(p) \/ Finish(p)

Spec == Init /\ [][Next]_vars

RPDHolds == \A d \in Days : admitted[d] <= RPD
TypeOK == todayReserved \in Nat /\ todayCount \in Nat
=============================================================================
