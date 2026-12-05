package updater

// 隐式不变量审查（区域 gatehouse-tiered-admin）——updater 包中会通过的不变量测试。
// 清单：invariants/gatehouse-tiered-admin.md

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/quick"
)

// ---------- INV-U-01：CompareVersions 在有限域上是全预序（穷举证明） ----------
//
// 方法：把域内所有版本用 CompareVersions 排序，按相邻元素 cmp==0 划分等价块，
// 再对**所有有序对** (i,j) 检查 cmp(v_i,v_j) == sign(block_i - block_j)。
// 该条件成立 <=> cmp 在该域上是一个全预序（自反、反对称、传递、完全），且 cmp(a,b) = -cmp(b,a)。

var invPreIDs = []string{"0", "1", "2", "10", "01", "a", "b", "rc", "A", "-", "rc1",
	"9223372036854775807", "9223372036854775808", "99999999999999999999", "100000000000000000000"}

func invVersionDomain() []string {
	var pres [][]string
	pres = append(pres, nil)
	for _, a := range invPreIDs {
		pres = append(pres, []string{a})
		for _, b := range invPreIDs {
			pres = append(pres, []string{a, b})
		}
	}
	var out []string
	cores := []string{"0.0.0", "0.0.1", "0.1.0", "1.0.0", "1.0.1", "1.1.0", "10.0.0", "2.0.0"}
	for ci, c := range cores {
		for pi, p := range pres {
			v := c
			if len(p) > 0 {
				v += "-" + strings.Join(p, ".")
			}
			switch (ci + pi) % 5 {
			case 1:
				v = "v" + v
			case 2:
				v += "+build.7"
			case 3:
				v = " v" + v + "+x "
			}
			out = append(out, v)
			if pi%7 == 0 { // 同一等价类的不同写法（v 前缀 / build 元数据 / 空白），检验 cmp==0 的类是否闭合
				base := c
				if len(p) > 0 {
					base += "-" + strings.Join(p, ".")
				}
				out = append(out, base, "v"+base+"+meta.1", " "+base+"+z ")
			}
		}
	}
	return out
}

func TestInvariant_CompareVersionsTotalPreorderExhaustive(t *testing.T) {
	dom := invVersionDomain()
	for _, v := range dom {
		if _, ok := CompareVersions(v, v); !ok {
			t.Fatalf("domain element %q not parseable", v)
		}
	}
	// 插入排序换成 sort.SliceStable 的前提就是全预序；这里先用一个只依赖 cmp 的稳健归并排序。
	sorted := append([]string(nil), dom...)
	var msort func([]string) []string
	msort = func(a []string) []string {
		if len(a) <= 1 {
			return a
		}
		l, r := msort(append([]string(nil), a[:len(a)/2]...)), msort(append([]string(nil), a[len(a)/2:]...))
		out := make([]string, 0, len(a))
		for len(l) > 0 && len(r) > 0 {
			c, _ := CompareVersions(l[0], r[0])
			if c <= 0 {
				out, l = append(out, l[0]), l[1:]
			} else {
				out, r = append(out, r[0]), r[1:]
			}
		}
		return append(append(out, l...), r...)
	}
	sorted = msort(sorted)
	block := make([]int, len(sorted))
	for i := 1; i < len(sorted); i++ {
		c, _ := CompareVersions(sorted[i-1], sorted[i])
		block[i] = block[i-1]
		if c != 0 {
			block[i]++
		}
	}
	sign := func(x int) int {
		switch {
		case x < 0:
			return -1
		case x > 0:
			return 1
		}
		return 0
	}
	pairs := 0
	for i := range sorted {
		for j := range sorted {
			c, _ := CompareVersions(sorted[i], sorted[j])
			if want := sign(block[i] - block[j]); c != want {
				t.Fatalf("not a total preorder: cmp(%q,%q)=%d, block order says %d", sorted[i], sorted[j], c, want)
			}
			pairs++
		}
	}
	t.Logf("checked %d versions, %d ordered pairs, %d equivalence classes", len(sorted), pairs, block[len(block)-1]+1)
}

// ---------- INV-U-02：IsNewerVersion 在两边都是合法 SemVer 时反对称、非自反（不会来回“升级”） ----------

func TestInvariant_IsNewerAsymmetricOnSemver(t *testing.T) {
	dom := invVersionDomain()
	for i := 0; i < len(dom); i += 3 {
		for j := 0; j < len(dom); j += 3 {
			a, b := dom[i], dom[j]
			if IsNewerVersion(a, b) && IsNewerVersion(b, a) {
				t.Fatalf("both %q > %q and %q > %q", a, b, b, a)
			}
		}
		if IsNewerVersion(dom[i], dom[i]) {
			t.Fatalf("%q newer than itself", dom[i])
		}
	}
}

// ---------- INV-U-03：ValidateVersion 通过的名字作为目录名不会逃逸 releases/ ----------

func TestInvariant_ValidateVersionNoEscape(t *testing.T) {
	f := func(s string) bool {
		if ValidateVersion(s) != nil {
			return true
		}
		p := filepath.Join("/home/releases", s)
		return filepath.Dir(p) == "/home/releases" && filepath.Base(p) == s
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 200000}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"..", ".", "...", "a..b", "-", ".hidden"} {
		if !f(s) {
			t.Fatalf("escape for %q", s)
		}
	}
}

// ---------- INV-U-04：tar 成员名归一化后不含 ..、不以 / 开头、无反斜杠 ----------

func checkTarName(t testing.TB, raw string) {
	rel, err := normalizeTarMemberName(raw)
	if err != nil {
		return
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.Contains(rel, "\x00") {
		t.Fatalf("unsafe normalized name %q from %q", rel, raw)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || (rel != "" && seg == "") || seg == "." {
			t.Fatalf("unsafe segment in %q from %q", rel, raw)
		}
	}
	joined := filepath.Join("/out", rel)
	if joined != "/out" && !strings.HasPrefix(joined, "/out/") {
		t.Fatalf("escape: %q -> %q", raw, joined)
	}
}

func TestInvariant_TarNameNormalization(t *testing.T) {
	alpha := []string{"a", "/", "\\", ".", "..", "gatehouse", "\x00", " "}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 200000; i++ {
		var sb strings.Builder
		for k := rng.Intn(8); k >= 0; k-- {
			sb.WriteString(alpha[rng.Intn(len(alpha))])
		}
		checkTarName(t, sb.String())
	}
}

func FuzzNormalizeTarMemberName(f *testing.F) {
	for _, s := range []string{"../x", "a/../../b", "..\\x", "./gatehouse", "/abs/gatehouse"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkTarName(t, s) })
}

// ---------- INV-U-05：校验不可绕过——二进制 / SHA256SUMS / SIGNATURE 任一字节被改动都会被拒 ----------

type invArtifact struct {
	dir   string
	found map[string]string
	pub   []byte
}

func writeInvArtifact(t testing.TB, bin []byte, metaVer string, sign bool) invArtifact {
	t.Helper()
	dir := t.TempDir()
	pubS, privS, _ := GenerateKeypair()
	pub, _ := ParsePublicKey(pubS)
	priv, _ := ParsePrivateKey(privS)
	sum := sha256.Sum256(bin)
	shaHex := hex.EncodeToString(sum[:])
	sums := []byte(shaHex + "  gatehouse\n")
	found := map[string]string{}
	w := func(name string, b []byte) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		found[name] = p
	}
	w("gatehouse", bin)
	w("SHA256SUMS", sums)
	meta, _ := json.Marshal(ReleaseMeta{Version: metaVer, BinarySHA256: shaHex, Signed: sign})
	w("RELEASE_META", meta)
	if sign {
		w("SIGNATURE", []byte(SignBytes(priv, sums)+"\n"))
	}
	return invArtifact{dir: dir, found: found, pub: pub}
}

func TestInvariant_VerifyRejectsAnyTampering(t *testing.T) {
	rng := rand.New(rand.NewSource(8))
	for iter := 0; iter < 300; iter++ {
		bin := make([]byte, 1+rng.Intn(200))
		rng.Read(bin)
		a := writeInvArtifact(t, bin, "v1.0.0", true)
		if _, err := VerifyExtractedArtifact(a.found, "gatehouse", a.pub, true); err != nil {
			t.Fatalf("pristine artifact rejected: %v", err)
		}
		target := []string{"gatehouse", "SHA256SUMS", "SIGNATURE"}[iter%3]
		b, _ := os.ReadFile(a.found[target])
		mut := append([]byte(nil), b...)
		pos := rng.Intn(len(mut))
		mut[pos] ^= byte(1 + rng.Intn(255))
		_ = os.WriteFile(a.found[target], mut, 0o644)
		res, err := VerifyExtractedArtifact(a.found, "gatehouse", a.pub, true)
		if err == nil {
			// 唯一允许的“改动后仍通过”：对已解析内容无语义影响的改动（例如签名末尾换行、SUMS 里的空白）。
			sumsNow, _ := os.ReadFile(a.found["SHA256SUMS"])
			binNow, _ := os.ReadFile(a.found["gatehouse"])
			h := sha256.Sum256(binNow)
			if ParseSHA256SUMS(sumsNow)["gatehouse"] != hex.EncodeToString(h[:]) || !res.Signed {
				t.Fatalf("tampered %s byte %d accepted", target, pos)
			}
			if target == "SHA256SUMS" {
				t.Fatalf("tampered SHA256SUMS still verified under signature (byte %d)", pos)
			}
		}
	}
	// 缺 SIGNATURE 且 requireSig -> 拒绝
	a := writeInvArtifact(t, []byte("x"), "v1.0.0", false)
	if _, err := VerifyExtractedArtifact(a.found, "gatehouse", a.pub, true); err == nil {
		t.Fatal("missing SIGNATURE accepted with requireSig")
	}
	// requireSig 但没有公钥 -> 拒绝
	b := writeInvArtifact(t, []byte("x"), "v1.0.0", true)
	if _, err := VerifyExtractedArtifact(b.found, "gatehouse", nil, true); err == nil {
		t.Fatal("requireSig without public key accepted")
	}
}

// ---------- INV-U-06：Store 在任意 Install/Rollback 序列后保持一致 ----------
// I1 bin 链接指向一个存在的 release 二进制；I2 CurrentVersion() 与 .current_version 一致；
// I3 PreviousVersion（若有且 != 当前）的二进制仍存在（可回滚）；I4 链接处二进制的 sha 等于该 release 的 RELEASE_META.binary_sha256。

func checkStoreConsistent(t testing.TB, st *Store, step string) {
	t.Helper()
	cur := st.CurrentVersion()
	if cur == "" {
		return
	}
	resolved, err := filepath.EvalSymlinks(st.BinLink())
	if err != nil {
		t.Fatalf("%s: bin link dangling: %v", step, err)
	}
	if want := st.releaseBinaryPath(cur); want == "" || filepath.Clean(want) != resolved {
		t.Fatalf("%s: link -> %s, CurrentVersion=%s (%s)", step, resolved, cur, want)
	}
	if f := readTrimmedFile(filepath.Join(st.HomeDir, currentVerFileName)); f != cur {
		t.Fatalf("%s: .current_version=%q but link says %q", step, f, cur)
	}
	if prev := st.PreviousVersion(); prev != "" && prev != cur && st.releaseBinaryPath(prev) == "" {
		t.Fatalf("%s: previous %q has no binary (rollback impossible)", step, prev)
	}
	mb, err := os.ReadFile(filepath.Join(st.ReleasesDir(), cur, "RELEASE_META"))
	if err == nil {
		var m ReleaseMeta
		_ = json.Unmarshal(mb, &m)
		got, _ := SHA256File(resolved)
		if m.BinarySHA256 != "" && !strings.EqualFold(m.BinarySHA256, got) {
			t.Fatalf("%s: binary at link sha %s != meta %s", step, got, m.BinarySHA256)
		}
	}
}

func TestInvariant_StoreRandomInstallRollbackSequences(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for run := 0; run < 25; run++ {
		st := NewStore(t.TempDir())
		st.PreflightFunc = func(context.Context, string, string) error { return nil }
		ctx := context.Background()
		vers := []string{"v1.0.0", "v1.1.0", "v2.0.0", "v1.0.0"}
		for step := 0; step < 14; step++ {
			name := fmt.Sprintf("run%d/step%d", run, step)
			switch rng.Intn(3) {
			case 0, 1:
				v := vers[rng.Intn(len(vers))]
				art := makeStagedArtifactWithData(t, v, fmt.Sprintf("payload-%d-%d", run, step))
				if _, err := st.Install(ctx, InstallRequest{Version: v, Digest: fmt.Sprintf("sha256:%08x", rng.Uint32()), Artifact: art, KeepReleases: 2, RecordPending: rng.Intn(2) == 0}); err != nil {
					t.Fatalf("%s install: %v", name, err)
				}
			case 2:
				before := st.CurrentVersion()
				res, err := st.Rollback(ctx, "", "", rng.Intn(2) == 0)
				if err == nil && res.PreviousVersion != before {
					t.Fatalf("%s rollback reported previous %q, was %q", name, res.PreviousVersion, before)
				}
			}
			checkStoreConsistent(t, st, name)
		}
	}
}

// INV-U-07：切换失败（swap 阶段出错）时 bin 链接保持旧版本、.update_pending 被清除，
// 不会留下“半个二进制”；只会多一个完整的孤儿 release 目录。
func TestInvariant_InstallSwapFailureLeavesOldVersionActive(t *testing.T) {
	st := NewStore(t.TempDir())
	st.PreflightFunc = func(context.Context, string, string) error { return nil }
	ctx := context.Background()
	if _, err := st.Install(ctx, InstallRequest{Version: "v1.0.0", Artifact: makeStagedArtifact(t, "v1.0.0")}); err != nil {
		t.Fatal(err)
	}
	// 注入故障：占住 atomicSwapBinary 使用的临时符号链接名（非空目录无法被 os.Remove，Symlink 失败）。
	blocker := filepath.Join(st.BinDir(), fmt.Sprintf(".gatehouse.next.%d", os.Getpid()))
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := st.Install(ctx, InstallRequest{Version: "v2.0.0", Artifact: makeStagedArtifact(t, "v2.0.0"), RecordPending: true})
	if err == nil {
		t.Fatal("expected swap failure")
	}
	if cur := st.CurrentVersion(); cur != "v1.0.0" {
		t.Fatalf("current switched to %q despite failure", cur)
	}
	if p, _ := st.ReadPending(); p != nil {
		t.Fatalf("stale pending left behind: %+v", p)
	}
	checkStoreConsistent(t, st, "after-failed-swap")
	if b := st.releaseBinaryPath("v2.0.0"); b != "" {
		got, _ := SHA256File(b)
		want := sha256.Sum256([]byte("gatehouse-v2.0.0"))
		if got != hex.EncodeToString(want[:]) {
			t.Fatalf("orphan release dir holds a partial binary")
		}
	}
	_ = os.RemoveAll(blocker)
}

// INV-U-08：两个并发 Install 由 flock 串行化（另一方立即失败），结束状态一致；-race 下无数据竞争。
func TestInvariant_ConcurrentInstallsSerialized(t *testing.T) {
	for run := 0; run < 30; run++ {
		st := NewStore(t.TempDir())
		st.PreflightFunc = func(context.Context, string, string) error { return nil }
		arts := []VerifiedArtifact{makeStagedArtifact(t, "v1.0.0"), makeStagedArtifact(t, "v2.0.0")}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				st2 := NewStore(st.HomeDir) // 模拟两个独立的 Store/进程
				st2.PreflightFunc = st.PreflightFunc
				_, errs[i] = st2.Install(context.Background(), InstallRequest{Version: arts[i].Version, Artifact: arts[i], RecordPending: true})
			}(i)
		}
		wg.Wait()
		ok := 0
		for _, e := range errs {
			if e == nil {
				ok++
			} else if !strings.Contains(e.Error(), "another deployment") {
				t.Fatalf("unexpected error: %v", e)
			}
		}
		if ok == 0 {
			t.Fatal("both installs failed")
		}
		checkStoreConsistent(t, st, fmt.Sprintf("concurrent run %d", run))
		if p, _ := st.ReadPending(); p != nil && p.TargetVersion != st.CurrentVersion() {
			t.Fatalf("pending target %q != current %q", p.TargetVersion, st.CurrentVersion())
		}
	}
}

// INV-U-09：Manager.beginOp 互斥——同一时刻只有一个 apply/rollback 在跑。
func TestInvariant_ManagerBeginOpMutualExclusion(t *testing.T) {
	m := &Manager{}
	m.deps.ManualRestartOK = true
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.beginOp(true, StateApplying, "x"); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d concurrent operations admitted", won)
	}
}

// INV-U-02'（不变量不成立，设计如此）：当前版本是非 SemVer 的 dev 构建时，IsNewerVersion 接受任何不相等的远端版本，
// 因此两个 "*-dev" 构建互为“更新”。注释写明 "Dev / unversioned builds always accept a non-empty remote version unless equal"。
func TestInvariant_DevBuildsAcceptAnyByDesign(t *testing.T) {
	if !(IsNewerVersion("foo-dev", "bar-dev") && IsNewerVersion("bar-dev", "foo-dev")) {
		t.Fatal("documented dev-build behaviour changed")
	}
}

// INV-U-12'（不变量不成立，设计如此）：OCI 源按 digest 跟随 tag，只要 digest 变化就视为可更新，
// 不比较版本号，所以 tag 被重新指向更旧的版本时 auto-apply 会“升级”到旧版本。
func TestInvariant_OCIFollowsDigestNotVersionByDesign(t *testing.T) {
	if !isUpdateAvailable("oci", "v0.1.0", "sha256:bbbb", "v2.0.0", "sha256:aaaa") {
		t.Fatal("documented OCI digest-follow behaviour changed")
	}
}
