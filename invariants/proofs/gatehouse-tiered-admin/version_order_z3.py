"""INV-U-01（无界部分）：用 Z3 证明 internal/updater/version.go 的 CompareVersions 是全预序。

模型 <-> 代码对应：
  版本 = (major, minor, patch, pre)，major/minor/patch 为非负整数（parseNonNegInt 成功的值）。
  pre  = 长度 0..K 的标识符序列（strings.Split(prePart, ".")，K 为证明的长度上界）。
  标识符 = (num, n, s)：
     num=True  表示 parseNonNegInt 成功（数字、无前导零、不溢出），n 为其值；
     num=False 表示其他（字母数字、带前导零的数字、溢出的数字），s 为它在 Go 字节序字符串比较下的秩。
     两个标识符字符串相等 <=> 同类且 (n 相等 | s 相等)（无前导零的十进制表示唯一）。
     任意有限个字符串都能按字节序映射到保持顺序的整数秩，所以对 3 个版本的量化不丢失一般性。
  cmpPre/CompareVersions 逐行翻译（见下面函数旁的行号注释）。
抽象掉的：build 元数据（被丢弃）、'v' 前缀与空白（被 Trim）、解析失败（返回 ok=false，不参与比较）。
"""
import sys
from z3 import (Int, Bool, If, And, Or, Not, Implies, Solver, unsat, BoolVal, IntVal, sat)

K = int(sys.argv[1]) if len(sys.argv) > 1 else 3

def mk_version(tag):
    maj, mi, pa = Int(f"{tag}_maj"), Int(f"{tag}_min"), Int(f"{tag}_pat")
    L = Int(f"{tag}_len")
    ids = [(Bool(f"{tag}_num{i}"), Int(f"{tag}_n{i}"), Int(f"{tag}_s{i}")) for i in range(K)]
    wf = And(maj >= 0, mi >= 0, pa >= 0, L >= 0, L <= K, *[Implies(num, n >= 0) for (num, n, s) in ids])
    return (maj, mi, pa, L, ids), wf

def cmp_int(a, b):
    return If(a < b, -1, If(a > b, 1, 0))

def id_eq(x, y):
    (xn, xv, xs), (yn, yv, ys) = x, y
    return And(xn == yn, If(xn, xv == yv, xs == ys))

def id_cmp(x, y):  # version.go cmpPre 循环体（已知 a[i] != b[i]）
    (xn, xv, xs), (yn, yv, ys) = x, y
    return If(And(xn, yn), cmp_int(xv, yv),
           If(xn, -1,                      # numeric < non-numeric
           If(yn, 1,
           If(xs < ys, -1, 1))))           # 字节序比较

def cmp_pre(a, b):
    La, ia = a
    Lb, ib = b
    # case len(a)==0 && len(b)==0 -> 0 ; len(a)==0 -> 1 ; len(b)==0 -> -1
    # 否则逐个比较前 min(La,Lb) 个，若都相等则 cmpInt(len(a), len(b))
    def loop(i):
        if i == K:
            return cmp_int(La, Lb)
        n_ok = And(i < La, i < Lb)
        return If(Not(n_ok), cmp_int(La, Lb),
                  If(id_eq(ia[i], ib[i]), loop(i + 1), id_cmp(ia[i], ib[i])))
    return If(And(La == 0, Lb == 0), 0, If(La == 0, 1, If(Lb == 0, -1, loop(0))))

def cmp_ver(a, b):
    (am, an, ap, aL, aids), (bm, bn, bp, bL, bids) = a, b
    return If(am != bm, cmp_int(am, bm),
           If(an != bn, cmp_int(an, bn),
           If(ap != bp, cmp_int(ap, bp),
              cmp_pre((aL, aids), (bL, bids)))))

def prove(name, claim, *hyps):
    s = Solver()
    s.add(*hyps)
    s.add(Not(claim))
    r = s.check()
    print(f"{name}: {'PROVED' if r == unsat else 'FAILED'} ({r})")
    if r == sat:
        print(s.model())
    return r == unsat

a, wa = mk_version("a")
b, wb = mk_version("b")
c, wc = mk_version("c")
ok = True
ok &= prove("reflexive  cmp(a,a)=0", cmp_ver(a, a) == 0, wa)
ok &= prove("antisym    cmp(a,b)=-cmp(b,a)", cmp_ver(a, b) == -cmp_ver(b, a), wa, wb)
ok &= prove("transitive cmp(a,b)<=0 & cmp(b,c)<=0 -> cmp(a,c)<=0",
            Implies(And(cmp_ver(a, b) <= 0, cmp_ver(b, c) <= 0), cmp_ver(a, c) <= 0), wa, wb, wc)
ok &= prove("eq-transitive cmp(a,b)=0 & cmp(b,c)=0 -> cmp(a,c)=0",
            Implies(And(cmp_ver(a, b) == 0, cmp_ver(b, c) == 0), cmp_ver(a, c) == 0), wa, wb, wc)
ok &= prove("range cmp in {-1,0,1}", Or(cmp_ver(a, b) == -1, cmp_ver(a, b) == 0, cmp_ver(a, b) == 1), wa, wb)
# 语义检查（不是证明目标，而是说明 INV-U-10 的反例来源）：数字段被判为非数字时与 SemVer 数值序冲突
s = Solver()
x = (BoolVal(False), IntVal(0), Int("rank_1e20"))     # "100000000000000000000" 溢出 -> 非数字
y = (BoolVal(False), IntVal(0), Int("rank_99..9"))    # "99999999999999999999"  溢出 -> 非数字
s.add(Int("rank_1e20") < Int("rank_99..9"))           # 字节序 "1..." < "9..."
s.add(id_cmp(x, y) == -1)
print("semantic note: overflowing numeric identifiers compare lexicographically:", s.check())
sys.exit(0 if ok else 1)
