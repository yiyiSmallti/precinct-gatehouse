package live

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"pgregory.net/rapid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
)

// Property tests for the live config manager (D09 in docs/property-tests.md).

func propConfig(dir string, n int) []byte {
	return []byte(fmt.Sprintf("listen: 127.0.0.1:0\nmode: personal\ndata_dir: %s\nproviders:\n  - name: local\n    base_url: http://127.0.0.1:11434/v1\n    target: local\n    models: [m%d]\n", dir, n))
}

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestProp_ApplyNeverOverwritesAnUnseenDiskEdit: across console saves
// (Apply and ApplySerialized, made against the config the console last
// loaded) and edits of config.yaml made behind the manager's back, a save
// never overwrites an edit the manager has not loaded: it is refused with
// ErrConflict, the file keeps the edit, and the manager loads the edit so
// that a save made against it then succeeds; a save against the config on
// disk always goes through (904daf6: a console save silently overwrote a
// hand edit of config.yaml that the watcher had not picked up yet).
func TestProp_ApplyNeverOverwritesAnUnseenDiskEdit(t *testing.T) {
	root := t.TempDir()
	run := 0
	rapid.Check(t, func(t *rapid.T) {
		run++
		dir := filepath.Join(root, fmt.Sprint(run))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "config.yaml")
		n := 0
		initial := propConfig(dir, n)
		if err := os.WriteFile(path, initial, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse(initial, path)
		if err != nil {
			t.Fatal(err)
		}
		m, err := New(cfg, func(next *config.Config, _ *Snapshot) (*Snapshot, error) {
			return &Snapshot{Cfg: next}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		disk := initial   // what the file holds
		loaded := initial // what the manager has loaded or written
		for step, steps := 0, rapid.IntRange(1, 12).Draw(t, "steps"); step < steps; step++ {
			op := rapid.SampledFrom([]string{"apply", "applySerialized", "edit"}).Draw(t, "op")
			if op == "edit" {
				n++
				disk = propConfig(dir, n)
				if err := os.WriteFile(path, disk, 0o600); err != nil {
					t.Fatal(err)
				}
				continue
			}
			n++
			next := propConfig(dir, n)
			base := m.Status().Hash // the console saves against what it loaded
			if hashOf(loaded) != base {
				t.Fatalf("step %d: manager hash %s, want the hash of what it loaded", step, base)
			}
			var err error
			if op == "apply" {
				_, err = m.Apply(next, "admin", base)
			} else {
				_, err = m.ApplySerialized("admin", "", func(*Snapshot) ([]byte, func(), error) { return next, nil, nil })
			}
			got, rerr := os.ReadFile(path)
			if rerr != nil {
				t.Fatal(rerr)
			}
			unseen := hashOf(disk) != hashOf(loaded)
			if unseen {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("step %d %s over an unseen edit: err %v, file now %q", step, op, err, got)
				}
				if string(got) != string(disk) {
					t.Fatalf("step %d %s: the unseen edit was overwritten: file %q", step, op, got)
				}
				if h := m.Status().Hash; h != hashOf(disk) {
					t.Fatalf("step %d %s: after the conflict the manager did not load the edit (hash %s)", step, op, h)
				}
				loaded = disk
				continue
			}
			if err != nil {
				t.Fatalf("step %d %s against the file on disk: %v", step, op, err)
			}
			if string(got) != string(next) {
				t.Fatalf("step %d %s: file %q, want the saved config", step, op, got)
			}
			disk, loaded = next, next
		}
	})
}
