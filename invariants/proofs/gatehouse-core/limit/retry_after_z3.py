"""INV-L5：RPM 拒绝时 Retry-After 的算术（internal/limit/limit.go:166-176, pruneRPM 349-359）。

模型（纳秒为单位的整数，Go int64 在现实时间范围内不溢出，这里用无界整数）：
  pruneRPM 之后 rpm[0] = t0 满足 t0 > now - 60s（!t0.After(cutoff) 的才会被删）。
  wait = t0 + 60s - now；sec = int((wait + 1s - 1) / 1s)，Go 整数除法向零截断；sec<1 则取 1。
证明（对所有满足前提的 t0、now）：
  (a) 1 <= sec <= 60；
  (b) 在 now' = now + sec*1s 再次调用时，pruneRPM 会删掉 t0（t0 <= now' - 60s），
      即按 Retry-After 等待后最老的那个槽位一定被释放。
若去掉 t0 <= now（晚到请求的 now 早于已记录的时间戳），Z3 给出 now=0,t0=1 → sec=61，
即上界 60 不再成立（仅多 1 秒量级，低影响），脚本最后单独演示该情形。
前提“rpm[0] 是最老的时间戳”依赖 rpm 按时间有序；Acquire 的 now 由调用方在加锁前求值，
晚到请求可能让 rpm 乱序（见 CEX-L1 同源问题），此脚本不覆盖乱序情形。
运行：python3 -I retry_after_z3.py
"""
import z3

S = 10**9
MIN = 60 * S

def go_div(a, b):
    # Go 整数除法：向零截断（b > 0）
    return z3.If(a >= 0, a / b, -((-a) / b))

t0, now = z3.Ints("t0 now")
wait = t0 + MIN - now
raw = go_div(wait + S - 1, S)
sec = z3.If(raw < 1, 1, raw)

pre = t0 > now - MIN  # pruneRPM 后的保留条件
# t0 <= now：记录的时间戳不晚于当前 now（rpm 有序、调用方时钟单调时成立）
claims = {
    "(a) 1 <= sec <= 60 (given t0 <= now)": z3.Implies(t0 <= now, z3.And(sec >= 1, sec <= 60)),
    "(a') sec >= 1 always": sec >= 1,
    "(b) retry after sec frees rpm[0]": t0 <= (now + sec * S) - MIN,
    "(c) sec is the minimal whole second (sec-1 would not free unless sec==1)":
        z3.Or(sec == 1, z3.Not(t0 <= (now + (sec - 1) * S) - MIN)),
}
ok = True
for name, c in claims.items():
    s = z3.Solver()
    s.add(pre, z3.Not(c))
    r = s.check()
    print(f"{name}: {'proved' if r == z3.unsat else 'COUNTEREXAMPLE ' + str(s.model())}")
    ok &= r == z3.unsat
s = z3.Solver()
s.add(pre, sec > 60)
print("(note) without t0 <= now, sec > 60 is", "reachable, e.g. " + str(s.model()) if s.check() == z3.sat else "unreachable")
raise SystemExit(0 if ok else 1)
