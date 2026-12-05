package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// Property tests for the branding settings (M06 in docs/property-tests.md).

// TestProp_BrandingSaveIsAllOrNothing: a save of the branding settings with
// any mix of display name, public URL and distribution template, each valid
// or not, either stores every field it carries (trimmed as the API trims
// them, an empty value clearing the field) or, when any field is invalid, is
// refused with 400 and changes nothing (#29, 00cbeab: the fields were
// written one by one as they were validated, so a bad public URL or template
// still saved the display name before it).
func TestProp_BrandingSaveIsAllOrNothing(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := &Server{deps: Deps{DB: db}}
	get := func() map[string]string {
		s := srv.loadBrandingSettings()
		return map[string]string{"display_name": s.DisplayName, "public_url": s.PublicURL, "dist_template": s.DistTemplate}
	}
	rapid.Check(t, func(t *rapid.T) {
		// start each case from a known state
		if _, err := db.Exec(`DELETE FROM settings WHERE k IN (?,?,?)`, settingBrandingDisplayName, settingBrandingPublicURL, settingBrandingDistTemplate); err != nil {
			t.Fatal(err)
		}
		model := map[string]string{"display_name": "", "public_url": "", "dist_template": ""}
		for step, n := 0, rapid.IntRange(1, 6).Draw(t, "saves"); step < n; step++ {
			body := map[string]string{}
			next := map[string]string{}
			valid := true
			if rapid.Bool().Draw(t, "hasName") {
				switch rapid.IntRange(0, 3).Draw(t, "name") {
				case 0:
					body["display_name"], next["display_name"] = "", ""
				case 1:
					v := rapid.StringMatching(`[A-Za-z 网关]{1,20}`).Draw(t, "nameText")
					body["display_name"], next["display_name"] = "  "+v+" ", strings.TrimSpace(v)
				default:
					if rapid.Bool().Draw(t, "nameTooLong") {
						body["display_name"], valid = strings.Repeat("名", 81), false
					} else {
						body["display_name"], next["display_name"] = strings.Repeat("名", 80), strings.Repeat("名", 80)
					}
				}
			}
			if rapid.Bool().Draw(t, "hasURL") {
				switch rapid.IntRange(0, 4).Draw(t, "url") {
				case 0:
					body["public_url"], next["public_url"] = " ", ""
				case 1:
					h := rapid.StringMatching(`[a-z]{1,10}\.example`).Draw(t, "host")
					body["public_url"], next["public_url"] = "https://"+h+"//", "https://"+h
				case 2:
					body["public_url"], valid = "ftp://files.example", false
				case 3:
					body["public_url"], valid = "llm.example", false
				default:
					body["public_url"], valid = "https://"+strings.Repeat("a", 520)+".example", false
				}
			}
			if rapid.Bool().Draw(t, "hasTemplate") {
				switch rapid.IntRange(0, 2).Draw(t, "template") {
				case 0:
					body["dist_template"], next["dist_template"] = " \n ", ""
				case 1:
					v := "Key {{API_KEY}} " + rapid.StringMatching(`[a-z]{0,12}`).Draw(t, "tplText")
					body["dist_template"], next["dist_template"] = v, v
				default:
					body["dist_template"], valid = strings.Repeat("x", 16<<10+1), false
				}
			}
			b, _ := json.Marshal(body)
			rec := httptest.NewRecorder()
			srv.putBrandingSettings(rec, httptest.NewRequest(http.MethodPut, "/admin/api/branding/settings", bytes.NewReader(b)), "admin")
			if valid {
				if rec.Code != http.StatusOK {
					t.Fatalf("save %d of %s: HTTP %d %s", step, short(b), rec.Code, rec.Body)
				}
				for k, v := range next {
					model[k] = v
				}
			} else if rec.Code != http.StatusBadRequest {
				t.Fatalf("save %d of %s with an invalid field: HTTP %d", step, short(b), rec.Code)
			}
			if got := get(); fmt.Sprint(got) != fmt.Sprint(model) {
				t.Fatalf("after save %d of %s (HTTP %d): stored %q, want %q", step, short(b), rec.Code, got, model)
			}
		}
	})
}

func short(b []byte) string {
	if len(b) > 160 {
		return string(b[:160]) + "..."
	}
	return string(b)
}
