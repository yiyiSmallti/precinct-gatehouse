------------------------- MODULE LimiterDayFixed -------------------------
(***************************************************************************)
(* 修复后（CEX-L1）的 internal/limit/limit.go 按日请求计数模型。          *)
(*                                                                         *)
(* 对应关系（与 LimiterDay.tla 相比的变化）：                              *)
(*   ksDay/todayCount  <-> keyState.day/todayCount；ksDay 只前进            *)
(*   reserved[d]       <-> keyState.reserved[day]（按天的预留）            *)
(*   logCount[d]       <-> request_log 中 day=d、admitted=1、status<500 行数 *)
(*   Start(p)          <-> Acquire 之前求值 time.Now()                      *)
(*   loaded            <-> keyState.loaded（上次重载时的 DB 计数）           *)
(*   Ensure(p)         <-> ensureDay：前进时按 DB 重载，并把旧日在内存里完成 *)
(*                         的数（todayCount-loaded，其 request_log 行可能还没 *)
(*                         写）转成旧日预留；过去日期只返回该日             *)
(*                         DB 计数（past=TRUE），不动状态                   *)
(*   Admit(p)          <-> Acquire 的 l.mu 临界区：非 past 且状态已被他人   *)
(*                         推过该日 → 回到 Ensure 重试；否则按             *)
(*                         used = (past ? pastCnt : todayCount) + reserved[d] *)
(*                         判定 RPD                                         *)
(*   Release(p, c)     <-> release(countable=c)：状态仍在该日 → 预留-1，可计数 *)
(*                         则 todayCount+1；状态已离开该日 → 仅不可计数时预留-1 *)
(*   Log(p)            <-> release 之后 pipeline 才写 request_log（可计数时）*)
(* 抽象掉：RPM、并发上限、令牌配额、DB 错误、ledgerMu、更早日期预留的清理  *)
(* （MaxDay 小，清理只删除比上一状态日更早的日期，不影响本模型可达行为）。  *)
(* 不变量 RPDHolds：任一日期“已接纳且在途或以可计数状态结束”的请求数 ≤ RPD。*)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS Procs, MaxDay, RPD

VARIABLES clock, ksDay, todayCount, loaded, reserved, logCount, pc, pday, ppast, pastCnt, pcount, live

vars == <<clock, ksDay, todayCount, loaded, reserved, logCount, pc, pday, ppast, pastCnt, pcount, live>>
Days == 1..MaxDay

Init == /\ clock = 1
        /\ ksDay = 0
        /\ todayCount = 0
        /\ loaded = 0
        /\ reserved = [d \in Days |-> 0]
        /\ logCount = [d \in Days |-> 0]
        /\ pc = [p \in Procs |-> "idle"]
        /\ pday = [p \in Procs |-> 0]
        /\ ppast = [p \in Procs |-> FALSE]
        /\ pastCnt = [p \in Procs |-> 0]
        /\ pcount = [p \in Procs |-> FALSE]
        /\ live = [d \in Days |-> 0]

Tick == /\ clock < MaxDay
        /\ clock' = clock + 1
        /\ UNCHANGED <<ksDay, todayCount, loaded, reserved, logCount, pc, pday, ppast, pastCnt, pcount, live>>

Start(p) == /\ pc[p] = "idle"
            /\ pc' = [pc EXCEPT ![p] = "started"]
            /\ pday' = [pday EXCEPT ![p] = clock]
            /\ UNCHANGED <<clock, ksDay, todayCount, loaded, reserved, logCount, ppast, pastCnt, pcount, live>>

Ensure(p) == /\ pc[p] = "started"
             /\ IF ksDay # 0 /\ pday[p] < ksDay
                  THEN /\ ppast' = [ppast EXCEPT ![p] = TRUE]
                       /\ pastCnt' = [pastCnt EXCEPT ![p] = logCount[pday[p]]]
                       /\ UNCHANGED <<ksDay, todayCount, loaded, reserved>>
                  ELSE /\ ppast' = [ppast EXCEPT ![p] = FALSE]
                       /\ UNCHANGED pastCnt
                       /\ IF ksDay # pday[p]
                            THEN /\ ksDay' = pday[p]
                                 /\ todayCount' = logCount[pday[p]]
                                 /\ loaded' = logCount[pday[p]]
                                 /\ reserved' = IF ksDay = 0 THEN reserved
                                                ELSE [reserved EXCEPT ![ksDay] = @ + (todayCount - loaded)]
                            ELSE UNCHANGED <<ksDay, todayCount, loaded, reserved>>
             /\ pc' = [pc EXCEPT ![p] = "ensured"]
             /\ UNCHANGED <<clock, logCount, pday, pcount, live>>

Admit(p) == /\ pc[p] = "ensured"
            /\ LET d == pday[p] IN
               IF ~ppast[p] /\ d < ksDay
                 THEN \* 状态在两次加锁之间被推过 d：重新 ensureDay
                      /\ pc' = [pc EXCEPT ![p] = "started"]
                      /\ UNCHANGED <<ksDay, todayCount, loaded, reserved, live>>
                 ELSE LET reset == ~ppast[p] /\ ksDay # d
                          tc == IF reset THEN 0 ELSE todayCount
                          used == IF ppast[p] THEN pastCnt[p] + reserved[d] ELSE tc + reserved[d]
                          \* reset（d > ksDay，按代码不可达）同样把旧日完成数转成预留
                          base == IF reset /\ ksDay # 0 THEN [reserved EXCEPT ![ksDay] = @ + (todayCount - loaded)] ELSE reserved
                      IN /\ ksDay' = IF ppast[p] THEN ksDay ELSE d
                         /\ todayCount' = IF ppast[p] THEN todayCount ELSE tc
                         /\ loaded' = IF reset THEN 0 ELSE loaded
                         /\ IF used < RPD
                              THEN /\ reserved' = [base EXCEPT ![d] = @ + 1]
                                   /\ live' = [live EXCEPT ![d] = @ + 1]
                                   /\ pc' = [pc EXCEPT ![p] = "inflight"]
                              ELSE /\ reserved' = base
                                   /\ UNCHANGED live
                                   /\ pc' = [pc EXCEPT ![p] = "done"]
            /\ UNCHANGED <<clock, logCount, pday, ppast, pastCnt, pcount>>

Release(p, c) == /\ pc[p] = "inflight"
                 /\ LET d == pday[p] IN
                    /\ IF ksDay = d
                         THEN /\ reserved' = [reserved EXCEPT ![d] = IF @ > 0 THEN @ - 1 ELSE 0]
                              /\ todayCount' = IF c THEN todayCount + 1 ELSE todayCount
                         ELSE /\ reserved' = IF ~c /\ reserved[d] > 0 THEN [reserved EXCEPT ![d] = @ - 1] ELSE reserved
                              /\ UNCHANGED todayCount
                    /\ live' = IF c THEN live ELSE [live EXCEPT ![d] = @ - 1]
                 /\ pcount' = [pcount EXCEPT ![p] = c]
                 /\ pc' = [pc EXCEPT ![p] = IF c THEN "logging" ELSE "done"]
                 /\ UNCHANGED <<clock, ksDay, loaded, logCount, pday, ppast, pastCnt>>

Log(p) == /\ pc[p] = "logging"
          /\ logCount' = [logCount EXCEPT ![pday[p]] = @ + 1]
          /\ pc' = [pc EXCEPT ![p] = "done"]
          /\ UNCHANGED <<clock, ksDay, todayCount, loaded, reserved, pday, ppast, pastCnt, pcount, live>>

Next == Tick \/ \E p \in Procs : Start(p) \/ Ensure(p) \/ Admit(p) \/ Release(p, TRUE) \/ Release(p, FALSE) \/ Log(p)

Spec == Init /\ [][Next]_vars

RPDHolds == \A d \in Days : live[d] <= RPD
TypeOK == /\ todayCount \in Nat /\ loaded \in Nat /\ loaded <= todayCount
          /\ \A d \in Days : reserved[d] \in Nat /\ live[d] \in Nat
=============================================================================
