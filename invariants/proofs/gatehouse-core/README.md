# gatehouse-core 证明与模型

清单见 `invariants/gatehouse-core.md`。本目录只放形式化材料；Go 属性测试/反例测试在各被测包内。

## limit/LimiterDay.tla（TLA+，TLC）

按日请求计数（RPD）的状态机模型，对应 `internal/limit/limit.go` 的 `ensureDay`（79-131）与
`Acquire` 的加锁段（147-200，含 `ks.day != day` 的重置分支）。模型与代码的对应关系、抽象掉的部分写在
规格文件开头注释里。要点：

- `Start(p)` 建模 pipeline 在调用 `Acquire` 前求值 `time.Now()`（日期在锁外确定）；
- `Ensure(p)` 建模 `ensureDay`：日期变化时按 DB（只含已完成请求）重载 `todayCount`，并把 `todayReserved` 置 0；
- `Admit(p)` 建模 RPD 检查与 `todayReserved++`；`Finish(p)` 建模 release 与写 request_log。
- 抽象掉：RPM、并发上限、令牌配额、DB 出错、`ledgerMu`（Ensure 视为原子）。

常量：`Procs={p1,p2,p3}`、`MaxDay=2`、`RPD=1`。不变量 `RPDHolds`（每个日期被接纳数 ≤ RPD）与 `TypeOK`。

| 配置 | Concurrent | 结果 |
|---|---|---|
| `LimiterDay_serial.cfg` | FALSE（同一时刻只有一个请求处于 Start..Admit，且时钟单调） | 无错误；642 生成 / 353 个不同状态，深度 13 |
| `LimiterDay_concurrent.cfg` | TRUE（锁外取时间，晚到请求可与他人交错） | `RPDHolds` 被违反，深度 10：p2 在第 2 天被接纳并在途 → 晚到的 p1（第 1 天）`Ensure` 把 ksDay 拨回 1、`todayReserved` 清零 → p3（第 2 天）`Ensure` 重载 todayCount=0、todayReserved=0 → 被接纳，第 2 天接纳 2 > RPD=1 |

运行（在本目录的 `limit/` 下）：

```sh
java -XX:+UseParallelGC -cp /home/user/tools/tla2tools.jar tlc2.TLC -workers 4 -deadlock \
  -config LimiterDay_serial.cfg LimiterDay.tla        # 期望：No error has been found
java -XX:+UseParallelGC -cp /home/user/tools/tla2tools.jar tlc2.TLC -workers 4 -deadlock \
  -config LimiterDay_concurrent.cfg LimiterDay.tla    # 期望：Invariant RPDHolds is violated
```

（TLC 会在当前目录生成 `states/` 与 `*_TTrace_*` 文件，可删；加 `-metadir <tmp>` 可把 states 放到别处。）

反例已回到真实代码复现：`internal/limit/gatehouse_invariant_cex_test.go` 的
`TestCexRPDOverAdmitAcrossMidnight`（`go test -tags invariants_cex ./internal/limit/ -run TestCexRPD -v`，确定性，每次都失败）。

## limit/retry_after_z3.py（Z3）

RPM 拒绝时 `Retry-After` 的整数算术（`limit.go:166-176` 与 `pruneRPM` 349-359）。用无界整数（纳秒）
忠实建模 Go 的向零截断除法；证明在 `pruneRPM` 后保留条件 `t0 > now-60s` 下：

- (a) 若 `t0 <= now`，则 `1 <= sec <= 60`；(a') 总有 `sec >= 1`；
- (b) 在 `now + sec` 秒重试时 `pruneRPM` 必删掉 `rpm[0]`（等够 Retry-After 一定释放最老槽位）；
- (c) `sec` 是最小的整秒（除 sec=1 的下限钳制外）。

没有 `t0 <= now` 时 Z3 给出 `now=0, t0=1 → sec=61`（晚到请求让时间戳乱序时上界多 1 秒，低影响）。
不覆盖：`rpm` 乱序时 `rpm[0]` 不再是最老的时间戳。

运行：`python3 -I limit/retry_after_z3.py`（四条均 `proved`，退出码 0）。
