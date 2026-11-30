package serve

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

type activityFixture struct {
	counts []int
	live   bool
}

func activityTestServer(t *testing.T) (*Server, map[string]activityFixture) {
	t.Helper()
	global := make([]int, dash.HistMaxDays+2)
	global[0] = 1000 // Outside even the widest window.
	global[len(global)-75] = 40
	for h := range activityMaxHeight + 1 {
		global[len(global)-activityMaxHeight-1+h] = h
	}
	quiet := make([]int, dash.HistMaxDays)
	quiet[len(quiet)-75] = 8
	fixtures := map[string]activityFixture{
		"":      {counts: global, live: true},
		"short": {counts: []int{1, 7, 2}},
		"quiet": {counts: quiet, live: true},
		"empty": {},
	}
	root := t.TempDir()
	for _, project := range []string{"short", "quiet", "empty"} {
		seedProject(t, root, project)
	}
	s := newTestServer(t, Options{Root: root, GatherDash: func(project string) ([]dash.Row, int, int, []int, error) {
		fixture := fixtures[project]
		rows := completedRows(time.Now(), 2)
		for i := range rows {
			if project != "" {
				rows[i].Project = project
			}
		}
		if fixture.live {
			rows = append(rows, dash.Row{Project: project, Run: "live", Bucket: dash.BucketActiveRuns, RunningDoc: "build"})
		}
		return rows, 1, 1, fixture.counts, nil
	}})
	return s, fixtures
}

func TestActivityChart(t *testing.T) {
	s, fixtures := activityTestServer(t)
	for project, fixture := range fixtures {
		path := "/"
		if project != "" {
			path = "/projects/" + project
		}
		t.Run(path, func(t *testing.T) {
			body := getOK(t, s, path)
			_, fallback, _ := strings.Cut(body, `<pre class="banner-art">`)
			fallback, _, _ = strings.Cut(fallback, "</pre>")
			counts := fixture.counts
			wantFallback := dash.BuildActivityHistogram(counts[max(0, len(counts)-dash.HistDays):], fixture.live)
			if got := strings.TrimSuffix(artText(fallback), "\n"); got != strings.Join(wantFallback, "\n") {
				t.Fatalf("fallback = %q, want %q", got, wantFallback)
			}
			fragment := getOK(t, s, path+"?completed=1&fragment=1")
			if strings.Count(fragment, `<li class="row">`) != 1 || !strings.Contains(fragment, `class="completed-chunk"`) ||
				strings.Contains(fragment, "activity-chart") || strings.Contains(fragment, "banner-art") {
				t.Fatalf("expected only the requested COMPLETED row, got %s", fragment)
			}

			const asset = "/static/activity.js"
			_, payload, hasData := strings.Cut(body, `<script type="application/json">`)
			payload, _, _ = strings.Cut(payload, "</script>")
			if len(counts) == 0 {
				if hasData || strings.Contains(body, asset) {
					t.Fatal("an empty series should keep the quiet fallback")
				}
				return
			}
			if !hasData || !strings.Contains(body, `<script defer src="`+asset+`"></script>`) {
				t.Fatal("page is missing the responsive chart data or script")
			}
			var data activityChartVM
			counts = counts[max(0, len(counts)-dash.HistMaxDays):]
			if err := json.Unmarshal([]byte(payload), &data); err != nil || !slices.Equal(data.Counts, counts) || data.Live != fixture.live || data.Columns == nil {
				t.Fatalf("wrong chart snapshot for %s (counts=%d, live=%v, decode=%v)", path, len(data.Counts), data.Live, err)
			}
			t.Run("resize", func(t *testing.T) {
				testActivityResize(t, getOK(t, s, asset), payload, counts, fixture.live)
			})
		})
	}

	t.Run("unconfigured hub", func(t *testing.T) {
		hub := getOK(t, newTestServer(t, Options{Root: s.opts.Root}), "/projects/empty")
		if !strings.Contains(hub, `<pre class="banner-art"></pre>`) || strings.Contains(hub, "/static/activity.js") {
			t.Fatal("unconfigured hub acquired a chart")
		}
	})
}

func testActivityResize(t *testing.T, script, payload string, counts []int, live bool) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is needed to exercise served JavaScript")
	}
	type frame struct {
		Cells   []activityColumn `json:"cells"`
		Caption string           `json:"caption"`
	}
	// Use the same page for widening, narrowing, and revisiting a window.
	widths := []int{27, 120, 64, 64, 500, 5}
	var frames []frame
	for _, width := range widths {
		days := min(len(counts), width-4)
		visible := counts[len(counts)-days:]
		lines := dash.BuildActivityHistogram(visible, live)
		f := frame{Caption: strings.Join(strings.Fields(lines[len(lines)-1]), " ")}
		if len(lines) > 1 {
			f.Cells = make([]activityColumn, days)
			for row, spans := range dash.HistogramSpans(lines)[:dash.HistRows] {
				day := -2 // Skip the terminal renderer's two left gutter cells.
				for _, span := range spans {
					for _, glyph := range span.Text {
						if day >= 0 {
							f.Cells[day][row] = activityCell{Glyph: string(glyph), Class: artClass(span.Band)}
						}
						day++
					}
				}
			}
			f.Caption = strings.Replace(f.Caption, " peak ", " · peak ", 1)
			f.Caption = strings.TrimSuffix(f.Caption, " runs/day") + " runs/day"
		}
		frames = append(frames, f)
	}
	input, err := json.Marshal(map[string]any{
		"script": script, "payload": payload, "widths": widths, "frames": frames,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "testdata/activity_resize.cjs")
	cmd.Stdin = bytes.NewReader(input)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("served activity script: %v\n%s", err, output)
	}
}
