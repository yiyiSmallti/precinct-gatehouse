package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/keys"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/limit"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/meter"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
	"pgregory.net/rapid"
)

// Property tests for the usage statistics (L03 in docs/property-tests.md).

// withLocal runs fn with time.Local set to loc.
func withLocal(loc *time.Location, fn func()) {
	old := time.Local
	time.Local = loc
	defer func() { time.Local = old }()
	fn()
}

// TestProp_LocalHourStartsTheWallClockHour: for any instant and any zone,
// including offsets with 15/30/45 minutes, the hourly buckets start at the
// local wall-clock hour that contains the instant (b04c501: time.Truncate
// rounded absolute time and landed on :30 or :45).
func TestProp_LocalHourStartsTheWallClockHour(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		offMin := rapid.IntRange(-12*60, 14*60).Draw(t, "offsetMinutes")
		if rapid.Bool().Draw(t, "quarterOffset") {
			offMin = offMin / 15 * 15
		}
		loc := time.FixedZone(fmt.Sprintf("UTC%+d:%02d", offMin/60, abs(offMin%60)), offMin*60)
		at := time.Unix(rapid.Int64Range(0, 4102444800).Draw(t, "unix"), int64(rapid.IntRange(0, 999999999).Draw(t, "nanos")))
		withLocal(loc, func() {
			got := localHour(at)
			lt := at.In(loc)
			if got.Minute() != 0 || got.Second() != 0 || got.Nanosecond() != 0 || got.After(at) || at.Sub(got) >= time.Hour || got.Hour() != lt.Hour() {
				t.Fatalf("zone %s: localHour(%s) = %s", loc, lt.Format(time.RFC3339Nano), got.In(loc).Format(time.RFC3339Nano))
			}
		})
	})
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// TestProp_StatsFollowTheLocalHourAndTheRankedModel: in any zone, the 24h
// series of the stats page and of the overview ends at the current local
// hour with buckets on the hour (b04c501); and filtering by a model the
// ranking lists keeps every request ranked under it, including requests
// rejected before routing, which only carry the requested model, and the
// active-model count counts those too (5189cf9).
func TestProp_StatsFollowTheLocalHourAndTheRankedModel(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := meter.New(db)
	ks := keys.NewStore(db)
	defer ks.Close()
	srv := &Server{deps: Deps{DB: db, Keys: ks, Limiter: limit.New(db)}}
	get := func(t *rapid.T, fn func(http.ResponseWriter, *http.Request, string), url string, out any) {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest(http.MethodGet, url, nil), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", url, err)
		}
	}
	type totals struct {
		Requests     int64 `json:"requests"`
		ActiveModels int64 `json:"active_models"`
	}
	type stats struct {
		Totals  totals               `json:"totals"`
		Series  []struct{ T string } `json:"series"`
		ByModel []struct {
			Label    string `json:"label"`
			Requests int64  `json:"requests"`
		} `json:"by_model"`
	}
	seq := 0
	rapid.Check(t, func(t *rapid.T) {
		if _, err := db.Exec(`DELETE FROM request_log`); err != nil {
			t.Fatal(err)
		}
		offMin := rapid.IntRange(-11*60, 13*60).Draw(t, "offsetMinutes")
		loc := time.FixedZone("prop", offMin*60)
		withLocal(loc, func() {
			now := time.Now()
			effective := map[string]bool{}
			n := rapid.IntRange(0, 12).Draw(t, "rows")
			for i := 0; i < n; i++ {
				seq++
				model := rapid.SampledFrom([]string{"", "", "p/m1", "p/m2"}).Draw(t, "model")
				requested := rapid.SampledFrom([]string{"", "p/m1", "alias", "auto"}).Draw(t, "requested")
				status := 200
				if model == "" {
					status = rapid.SampledFrom([]int{200, 403, 429}).Draw(t, "status")
				}
				ago := time.Duration(rapid.IntRange(0, 20*60).Draw(t, "minutesAgo")) * time.Minute
				if err := m.LogRequest(meter.RequestLogEntry{RequestID: fmt.Sprintf("r%d", seq), Time: now.Add(-ago), Model: model, RequestedModel: requested, Status: status, Admitted: status == 200}); err != nil {
					t.Fatal(err)
				}
				if e := model; e != "" {
					effective[e] = true
				} else if requested != "" {
					effective[requested] = true
				}
			}

			var all stats
			get(t, srv.stats, "/admin/api/stats?days=1", &all)
			wantLast := time.Now().Format("2006-01-02 15:00")
			if len(all.Series) != 24 || (all.Series[23].T != wantLast && all.Series[23].T != now.Format("2006-01-02 15:00")) {
				var labels []string
				for _, b := range all.Series {
					labels = append(labels, b.T)
				}
				t.Fatalf("zone %+dmin, now %s: 24h series %v", offMin, now.Format("15:04"), labels)
			}
			if all.Totals.Requests != int64(n) {
				t.Fatalf("24h totals count %d of %d requests", all.Totals.Requests, n)
			}
			if all.Totals.ActiveModels != int64(len(effective)) {
				t.Fatalf("active models %d, want %d (%v)", all.Totals.ActiveModels, len(effective), effective)
			}
			var sum int64
			for _, sl := range all.ByModel {
				sum += sl.Requests
				var one stats
				get(t, srv.stats, "/admin/api/stats?days=1&model="+sl.Label, &one)
				if one.Totals.Requests != sl.Requests {
					t.Fatalf("model %q ranked with %d requests, filtering by it shows %d", sl.Label, sl.Requests, one.Totals.Requests)
				}
			}
			if sum != int64(n) {
				t.Fatalf("ranking covers %d of %d requests", sum, n)
			}

			var ov struct {
				Hourly []struct {
					Hour string `json:"hour"`
				} `json:"hourly"`
			}
			get(t, srv.overview, "/admin/api/overview", &ov)
			if len(ov.Hourly) != 24 {
				t.Fatalf("overview has %d hourly buckets", len(ov.Hourly))
			}
			for _, b := range ov.Hourly {
				if !strings.HasSuffix(b.Hour, ":00") {
					t.Fatalf("zone %+dmin: overview bucket %q is not on the hour", offMin, b.Hour)
				}
			}
			if last := ov.Hourly[23].Hour; last != time.Now().Format("15:00") && last != now.Format("15:00") {
				t.Fatalf("zone %+dmin, now %s: overview ends at %s", offMin, now.Format("15:04"), last)
			}
		})
	})
}
