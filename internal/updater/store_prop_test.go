package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for the release store (U05 in docs/property-tests.md).

// stageArtifact writes a release payload like a source download would.
// claimSigned only sets the RELEASE_META field; signed marks the artifact as
// verified by the updater.
func stageArtifact(t *rapid.T, dir, ver, payload string, claimSigned, signed bool) VerifiedArtifact {
	binName := binaryFilename()
	binPath := filepath.Join(dir, binName)
	if err := os.WriteFile(binPath, []byte(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(payload))
	shaHex := hex.EncodeToString(sum[:])
	sumsPath := filepath.Join(dir, "SHA256SUMS")
	_ = os.WriteFile(sumsPath, []byte(shaHex+"  "+binName+"\n"), 0o644)
	mb, _ := json.Marshal(ReleaseMeta{Version: ver, BinarySHA256: shaHex, Signed: claimSigned})
	metaPath := filepath.Join(dir, "RELEASE_META")
	_ = os.WriteFile(metaPath, mb, 0o644)
	return VerifiedArtifact{Version: ver, BinaryPath: binPath, BinarySHA256: shaHex, SumsPath: sumsPath, MetaPath: metaPath, Signed: signed}
}

type modelRelease struct {
	data   string
	digest string
	signed bool
}

// TestProp_StoreKeepsReleasesAndDigestsConsistent drives the release store
// through random installs (including reinstalls of the running version,
// with and without a digest, signed or not), rollbacks to the previous or
// any other release, emergency rollbacks and stray SIGNATURE files, and
// checks after every step that
//   - an install never reuses or overwrites an existing release directory
//     (f4ff4c4: reinstalling the running version replaced its directory);
//   - bin/gatehouse runs the current release, and the current digest is the
//     digest that release was installed with, or none (509e5f9: an install
//     without a digest kept the old digest, and a rollback to a release other
//     than the previous one restored the previous digest; 4beb7e3: an
//     emergency rollback without a digest argument kept a stale one);
//   - a pending rollback names the digest of the release it selects (509e5f9);
//   - a release is listed as signed only when its signature was verified at
//     install, not because RELEASE_META claims it or a SIGNATURE file exists
//     (f02f555);
//   - the binary that ran before the first install, a regular file at
//     bin/gatehouse or the running executable when bin/gatehouse is missing,
//     is kept as a rollback target (a5ea1a1: a missing bin/gatehouse left
//     nothing to roll back to).
func TestProp_StoreKeepsReleasesAndDigestsConsistent(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		home, err := os.MkdirTemp("", "gh-store-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		stage, err := os.MkdirTemp("", "gh-stage-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stage)
		st := NewStore(home)
		st.PreflightFunc = func(context.Context, string, string) error { return nil }
		ctx := context.Background()

		model := map[string]modelRelease{}
		cur := ""
		seq := 0
		payload := func() string {
			seq++
			return fmt.Sprintf("binary-%d-%d", seq, rapid.IntRange(0, 1<<20).Draw(t, "salt"))
		}

		// what ran before the updater took over
		fallback := ""
		baselineData := ""
		switch rapid.SampledFrom([]string{"none", "regular", "running"}).Draw(t, "initial") {
		case "regular":
			baselineData = "pre-updater-binary"
			if err := os.MkdirAll(st.BinDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(st.BinLink(), []byte(baselineData), 0o755); err != nil {
				t.Fatal(err)
			}
		case "running":
			baselineData = "running-executable"
			fallback = filepath.Join(stage, "running-gatehouse")
			if err := os.WriteFile(fallback, []byte(baselineData), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		readBin := func(p string) string {
			b, err := os.ReadFile(p)
			if err != nil {
				return "<" + err.Error() + ">"
			}
			return string(b)
		}
		ids := func() []string {
			var out []string
			for id := range model {
				out = append(out, id)
			}
			sort.Strings(out)
			return out
		}
		check := func(step int, what string) {
			if got := st.CurrentVersion(); got != cur {
				t.Fatalf("step %d %s: current version %q, want %q", step, what, got, cur)
			}
			if cur == "" {
				return
			}
			if got, want := st.CurrentDigest(), model[cur].digest; got != want {
				t.Fatalf("step %d %s: current digest %q, want %q (release %s)", step, what, got, want, cur)
			}
			if got := readBin(st.BinLink()); got != model[cur].data {
				t.Fatalf("step %d %s: bin/gatehouse runs %q, want %q of %s", step, what, got, model[cur].data, cur)
			}
			for id, r := range model {
				if got := readBin(filepath.Join(st.ReleasesDir(), id, binaryFilename())); got != r.data {
					t.Fatalf("step %d %s: release %s holds %q, want %q", step, what, id, got, r.data)
				}
			}
			for _, ri := range st.ListReleases() {
				if r, ok := model[ri.Version]; ok && ri.Signed != r.signed {
					t.Fatalf("step %d %s: release %s listed signed=%v, want %v", step, what, ri.Version, ri.Signed, r.signed)
				}
			}
		}

		versions := []string{"v1.0.0", "v1.1.0", "v2.0.0"}
		digest := func() string {
			if rapid.IntRange(0, 2).Draw(t, "noDigest") == 0 {
				return ""
			}
			return "sha256:" + fmt.Sprintf("%064x", rapid.IntRange(1, 1<<30).Draw(t, "digest"))
		}
		steps := rapid.IntRange(1, 10).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			op := "install"
			if len(model) > 1 {
				op = rapid.SampledFrom([]string{"install", "install", "rollbackPrev", "rollbackTo", "emergency", "plantSignature"}).Draw(t, "op")
			}
			switch op {
			case "install":
				ver := versions[rapid.IntRange(0, len(versions)-1).Draw(t, "ver")]
				if cur != "" && rapid.Bool().Draw(t, "reinstallCurrentVersion") {
					ver = strings.SplitN(cur, "-", 2)[0]
					if !strings.HasPrefix(ver, "v") {
						ver = versions[0]
					}
				}
				data := payload()
				dir := filepath.Join(stage, fmt.Sprintf("a%d", i))
				_ = os.MkdirAll(dir, 0o755)
				signed := rapid.Bool().Draw(t, "signed")
				art := stageArtifact(t, dir, ver, data, rapid.Bool().Draw(t, "metaClaimsSigned"), signed)
				d := digest()
				recordPending := rapid.Bool().Draw(t, "recordPending")
				res, err := st.Install(ctx, InstallRequest{Version: ver, Digest: d, Artifact: art, FallbackBinaryPath: fallback, KeepReleases: 100, RecordPending: recordPending})
				if err != nil {
					t.Fatalf("step %d install %s: %v", i, ver, err)
				}
				if cur == "" && baselineData != "" {
					if res.PreviousVersion == "" {
						t.Fatalf("step %d: first install kept no rollback target for the binary that ran before (%q)", i, baselineData)
					}
					model[res.PreviousVersion] = modelRelease{data: baselineData}
				}
				if _, dup := model[res.Version]; dup {
					t.Fatalf("step %d: install of %s reused existing release directory %s", i, ver, res.Version)
				}
				model[res.Version] = modelRelease{data: data, digest: d, signed: signed}
				cur = res.Version
				if recordPending {
					p, err := st.ReadPending()
					if err != nil || p == nil || p.TargetVersion != cur || p.TargetDigest != d {
						t.Fatalf("step %d: pending %+v err %v, want target %s digest %q", i, p, err, cur, d)
					}
				}
				_ = st.ClearPending()
			case "rollbackPrev", "rollbackTo":
				target := ""
				if op == "rollbackTo" {
					var others []string
					for _, id := range ids() {
						if id != cur {
							others = append(others, id)
						}
					}
					target = rapid.SampledFrom(others).Draw(t, "target")
				}
				res, err := st.Rollback(ctx, target, "", true)
				if err != nil {
					t.Fatalf("step %d rollback to %q: %v", i, target, err)
				}
				if _, ok := model[res.Version]; !ok || res.Version == cur {
					t.Fatalf("step %d: rollback chose %q (current %q, known %v)", i, res.Version, cur, ids())
				}
				cur = res.Version
				p, err := st.ReadPending()
				if err != nil || p == nil || p.TargetVersion != cur || p.TargetDigest != model[cur].digest {
					t.Fatalf("step %d: rollback pending %+v err %v, want target %s digest %q", i, p, err, cur, model[cur].digest)
				}
				_ = st.ClearPending()
			case "emergency":
				var others []string
				for _, id := range ids() {
					if id != cur {
						others = append(others, id)
					}
				}
				target := rapid.SampledFrom(others).Draw(t, "target")
				if err := st.EmergencyRollback(target, ""); err != nil {
					t.Fatalf("step %d emergency rollback to %s: %v", i, target, err)
				}
				cur = target
			case "plantSignature":
				id := rapid.SampledFrom(ids()).Draw(t, "release")
				_ = os.WriteFile(filepath.Join(st.ReleasesDir(), id, "SIGNATURE"), []byte("unverified"), 0o644)
			}
			check(i, op)
		}
	})
}
