package charts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// sampleChart is two series over a month, like a stock comparison.
func sampleChart() string {
	type pt struct {
		Date  string  `json:"date"`
		Value float64 `json:"value"`
	}
	var a, b []pt
	day := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	av, bv := 180.0, 40.0
	for i := range 21 {
		d := day.AddDate(0, 0, i*4/3)
		a = append(a, pt{d.Format("2006-01-02"), av})
		b = append(b, pt{d.Format("2006-01-02"), bv})
		av *= 1 + 0.03*float64((i*7)%5-2)/2
		bv *= 1 - 0.02*float64((i*3)%4)
	}
	args, _ := json.Marshal(map[string]any{
		"title": "NVDA vs ACMR", "subtitle": "% change over the past month, 30 Sep - 28 Oct 2026",
		"axes":   map[string]any{"left": map[string]any{"mode": "change"}},
		"series": []any{map[string]any{"name": "NVDA", "points": a}, map[string]any{"name": "ACMR", "points": b}},
	})
	return string(args)
}

func TestRenderChart(t *testing.T) {
	t.Parallel()
	s, err := parseChart(dualAxisTool, true, sampleChart())
	if err != nil {
		t.Fatal(err)
	}
	out, err := renderChart(s, lightTheme)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 1280 || b.Dy() != 800 {
		t.Fatalf("size %v", b)
	}
	if r, g, b, _ := img.At(5, 5).RGBA(); r>>8 != 0xff || g>>8 != 0xff || b>>8 != 0xff {
		t.Fatalf("background %x %x %x", r>>8, g>>8, b>>8)
	}
	if p := os.Getenv("CHART_SAMPLE"); p != "" { // write it out to look at
		os.WriteFile(p, out, 0o644)
	}
}

// Without a mode, an axis shows the values as given: a population in
// billions is not turned into % change.
func TestParseChartValueByDefault(t *testing.T) {
	t.Parallel()
	s, err := parseChart(dualAxisTool, true, `{"title":"T","axes":{"left":{"title":"Population (billions)"}},"series":[{"name":"India","points":[{"date":"2026-07-01","value":1.46},{"date":"2100-07-01","value":1.5}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Series[0].Points; p[0].Value != 1.46 || p[1].Value != 1.5 || s.left.Mode != "value" {
		t.Fatalf("points %+v, mode %q", p, s.left.Mode)
	}
	// A series that starts at 0 is fine in value mode.
	if _, err := parseChart(dualAxisTool, true, `{"title":"T","series":[{"name":"A","points":[{"date":"2026-01-01","value":0},{"date":"2026-01-02","value":2}]}]}`); err != nil {
		t.Fatal(err)
	}
}

func TestParseChartChangeMode(t *testing.T) {
	t.Parallel()
	s, err := parseChart(dualAxisTool, true, `{"title":"T","axes":{"left":{"mode":"change"}},"series":[{"name":"A","points":[{"date":"2026-01-02","value":120},{"date":"2026-01-01","value":100}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	p := s.Series[0].Points
	if p[0].Date != "2026-01-01" || p[0].Value != 0 || p[1].Value != 20 {
		t.Fatalf("points not sorted or not rebased: %+v", p)
	}
	if got := s.summary(); got != chartNote+"Final values: A 20.0%." {
		t.Fatalf("summary %q", got)
	}
	v, _ := parseChart(dualAxisTool, true, `{"title":"T","axes":{"left":{"mode":"value","unit":"$"}},"series":[{"name":"A","points":[{"date":"2026-01-01","value":-1.5},{"date":"2026-01-02","value":2}]}]}`)
	if v.left.format(-1.5, 2) != "-$1.50" || v.left.format(2, 0) != "$2" {
		t.Fatalf("value format: %q %q", v.left.format(-1.5, 2), v.left.format(2, 0))
	}
}

func TestParseChartErrors(t *testing.T) {
	t.Parallel()
	pts := `[{"date":"2026-01-01","value":1},{"date":"2026-01-02","value":2}]`
	for name, args := range map[string]string{
		"not json":            `{`,
		"no title":            `{"series":[{"name":"A","points":` + pts + `}]}`,
		"no series":           `{"title":"T","series":[]}`,
		"bad mode":            `{"title":"T","axes":{"left":{"mode":"log"}},"series":[{"name":"A","points":` + pts + `}]}`,
		"bad axis":            `{"title":"T","series":[{"name":"A","axis":"middle","points":` + pts + `}]}`,
		"axes key":            `{"title":"T","axes":{"middle":{}},"series":[{"name":"A","points":` + pts + `}]}`,
		"two axes, no titles": `{"title":"T","series":[{"name":"A","points":` + pts + `},{"name":"B","axis":"right","points":` + pts + `}]}`,
		"two axes, one title": `{"title":"T","axes":{"left":{"title":"L"}},"series":[{"name":"A","points":` + pts + `},{"name":"B","axis":"right","points":` + pts + `}]}`,
		"no name":             `{"title":"T","series":[{"points":` + pts + `}]}`,
		"one point":           `{"title":"T","series":[{"name":"A","points":[{"date":"2026-01-01","value":1}]}]}`,
		"bad date":            `{"title":"T","series":[{"name":"A","points":[{"date":"1 Jan","value":1},{"date":"2026-01-02","value":2}]}]}`,
		"starts at 0":         `{"title":"T","axes":{"left":{"mode":"change"}},"series":[{"name":"A","points":[{"date":"2026-01-01","value":0},{"date":"2026-01-02","value":2}]}]}`,
	} {
		if _, err := parseChart(dualAxisTool, true, args); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	seven := `{"title":"T","series":[` + strings.Repeat(`{"name":"A","points":`+pts+`},`, 6) + `{"name":"A","points":` + pts + `}]}`
	if _, err := parseChart(dualAxisTool, true, seven); err == nil {
		t.Error("7 series: want an error")
	}
}

func TestNiceTicks(t *testing.T) {
	t.Parallel()
	ticks, dec := niceTicks(-41.2, 6.1, 5)
	if ticks[0] != -50 || ticks[len(ticks)-1] != 10 || dec != 0 {
		t.Fatalf("ticks %v decimals %d", ticks, dec)
	}
	if _, dec := niceTicks(0.11, 0.19, 5); dec != 2 {
		t.Fatalf("decimals %d, want 2", dec)
	}
}

func TestDateTicks(t *testing.T) {
	t.Parallel()
	d := func(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }
	labels := func(ts []dateTick) string {
		var out []string
		for _, tk := range ts {
			out = append(out, tk.label)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct{ from, to, want string }{
		{"2026-09-30", "2026-10-28", "1 Oct,15 Oct"},
		{"2026-10-01", "2026-10-04", "1 Oct,2 Oct,3 Oct,4 Oct"},
		{"2026-11-15", "2027-03-01", "Dec,Jan 2027,Feb,Mar"},
		{"2020-06-01", "2023-06-01", "2021,2022,2023"},
	} {
		if got := labels(dateTicks(d(tc.from), d(tc.to), false)); got != tc.want {
			t.Errorf("%s..%s: %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
	if n := len(dateTicks(d("2000-01-01"), d("2026-01-01"), false)); n > 8 {
		t.Errorf("%d year ticks, want at most 8", n)
	}
}

func TestSpreadLabels(t *testing.T) {
	t.Parallel()
	got := spreadLabels([]float64{100, 105, 300}, 28, 0, 1000)
	if got[1]-got[0] < 28 || got[2] != 300 {
		t.Fatalf("got %v", got)
	}
	if got := spreadLabels([]float64{995, 999}, 28, 0, 1000); got[1] > 1000 || got[1]-got[0] < 28 {
		t.Fatalf("near the bottom: %v", got)
	}
}

// Each axis has its own mode: % change is computed only for its own series.
func TestChartTwoAxes(t *testing.T) {
	t.Parallel()
	s, err := parseChart(dualAxisTool, true, `{"title":"T","axes":{"left":{"title":"Price","mode":"value","unit":"$"},"right":{"title":"Change","mode":"change"}},"series":[`+
		`{"name":"A","points":[{"date":"2026-01-01","value":100},{"date":"2026-01-02","value":120}]},`+
		`{"name":"B","axis":"right","points":[{"date":"2026-01-01","value":50},{"date":"2026-01-02","value":25}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if !s.right.used || s.Series[0].Points[1].Value != 120 || s.Series[1].Points[1].Value != -50 {
		t.Fatalf("per-axis modes: %+v", s.Series)
	}
	if got := s.summary(); got != chartNote+"Final values: A $120.0 (+20.0% over the period), B -50.0%." {
		t.Fatalf("summary %q", got)
	}
	if _, err := renderChart(s, lightTheme); err != nil {
		t.Fatal(err)
	}
	// One axis needs no title.
	if _, err := parseChart(dualAxisTool, true, `{"title":"T","series":[{"name":"A","points":[{"date":"2026-01-01","value":1},{"date":"2026-01-02","value":2}]}]}`); err != nil {
		t.Fatalf("single axis without a title: %v", err)
	}
	// Series only on the right are drawn on a single axis, so no titles are needed.
	r, err := parseChart(dualAxisTool, true, `{"title":"T","axes":{"right":{"mode":"value","unit":"$"}},"series":[{"name":"A","axis":"right","points":[{"date":"2026-01-01","value":1},{"date":"2026-01-02","value":2}]}]}`)
	if err != nil || r.right.used || r.left.Unit != "$" || r.Series[0].Axis != "left" {
		t.Fatalf("right-only chart: %+v, %v", r, err)
	}
	// A right axis with no series on it is ignored.
	o, err := parseChart(dualAxisTool, true, `{"title":"T","axes":{"right":{"title":"unused"}},"series":[{"name":"A","points":[{"date":"2026-01-01","value":1},{"date":"2026-01-02","value":2}]}]}`)
	if err != nil || o.right.used {
		t.Fatalf("unused right axis: %v, %v", o.right.used, err)
	}
}

// An inverted axis puts its highest value at the bottom, and zero follows.
func TestChartInvertedAxis(t *testing.T) {
	t.Parallel()
	for _, invert := range []bool{false, true} {
		a := &chartAxis{Mode: "value", Invert: invert}
		a.layout([]float64{0, 10}, 100, 500)
		hiY, loY := a.y(a.hi), a.y(a.lo)
		if invert && (hiY != 500 || loY != 100) || !invert && (hiY != 100 || loY != 500) {
			t.Errorf("invert=%v: hi at %v, lo at %v", invert, hiY, loY)
		}
		if mid := a.y(5); mid != 300 {
			t.Errorf("invert=%v: middle at %v", invert, mid)
		}
	}
}

func TestRenderTwoAxisSample(t *testing.T) {
	t.Parallel()
	type pt struct {
		Date  string  `json:"date"`
		Value float64 `json:"value"`
	}
	var a, b, y []pt
	for i := range 30 {
		d := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
		a = append(a, pt{d, 180 + 10*math.Sin(float64(i)/4)})
		b = append(b, pt{d, 120 + float64(i)*0.8})
		y = append(y, pt{d, 4.2 + 0.3*math.Cos(float64(i)/5)})
	}
	args, _ := json.Marshal(map[string]any{
		"title": "Prices vs 10-year yield", "subtitle": "October 2026",
		"axes": map[string]any{"left": map[string]any{"title": "Price ($)", "mode": "value", "unit": "$"},
			"right": map[string]any{"title": "Yield (inverted)", "mode": "value", "invert": true}},
		"series": []any{map[string]any{"name": "NVDA", "points": a}, map[string]any{"name": "AMD", "points": b},
			map[string]any{"name": "10Y", "axis": "right", "points": y}},
	})
	s, err := parseChart(dualAxisTool, true, string(args))
	if err != nil {
		t.Fatal(err)
	}
	out, err := renderChart(s, lightTheme)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	if p := os.Getenv("CHART_SAMPLE2"); p != "" {
		os.WriteFile(p, out, 0o644)
	}
}

// areaSample is one series of n daily points from start, rising or falling.
func areaSample(n int, rising bool) string {
	type pt struct {
		Date  string  `json:"date"`
		Value float64 `json:"value"`
	}
	var pts []pt
	v := 200.0
	for i := range n {
		d := time.Date(2025, 10, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i*365/n).Format("2006-01-02")
		if rising {
			v += 0.15 + 6*math.Sin(float64(i)/7) - 5*math.Sin(float64(i)/3.3)
		} else {
			v = 240 - 1.6*float64(i) + 5*math.Sin(float64(i)/1.7)
		}
		pts = append(pts, pt{d, math.Round(v*100) / 100})
	}
	args, _ := json.Marshal(map[string]any{
		"title": "NVIDIA (NVDA)", "subtitle": "Share price",
		"axes":   map[string]any{"left": map[string]any{"mode": "value"}},
		"series": []any{map[string]any{"name": "NVDA", "points": pts}},
	})
	return string(args)
}

// A single series is drawn as an area: green if it rose, red if it fell, in
// each theme's colours, with its high and low found. The dark theme draws no
// pure white; set CHART_THEMES to a directory to write its samples.
func TestAreaStyle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rising bool
		n      int
		env    string
		name   string
	}{{true, 250, "CHART_UP", "up"}, {false, 22, "CHART_DOWN", "down"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, err := parseChart(dualAxisTool, true, areaSample(tc.n, tc.rising))
			if err != nil {
				t.Fatal(err)
			}
			pts := s.Series[0].Points
			if up := pts[len(pts)-1].Value >= pts[0].Value; up != tc.rising {
				t.Fatalf("sample rising=%v but ends %v from %v", tc.rising, pts[len(pts)-1].Value, pts[0].Value)
			}
			hi, lo := highLow(pts)
			for _, p := range pts {
				if p.Value > pts[hi].Value || p.Value < pts[lo].Value {
					t.Fatalf("high %v / low %v missed %v", pts[hi].Value, pts[lo].Value, p.Value)
				}
			}
			for _, th := range []*theme{lightTheme, darkTheme} {
				cv := drawChart(s, th) // checked as drawn: the theme's colours are exact there
				img := cv.img
				out := func() []byte { data, _ := cv.encode(); return data }
				// Somewhere in the plot is the line's colour: up when rising, down when falling.
				want := th.up
				if !tc.rising {
					want = th.down
				}
				if countColour(img, image.Rect(100, 125, 1220, 700), want) == 0 {
					t.Errorf("rising=%v dark=%v: no line in %v", tc.rising, th == darkTheme, want)
				}
				if th == lightTheme {
					if p := os.Getenv(tc.env); p != "" {
						os.WriteFile(p, out(), 0o644)
					}
					continue
				}
				if n := countColour(img, img.Bounds(), white); n > 0 {
					t.Errorf("rising=%v: %d white pixels in the dark theme", tc.rising, n)
				}
				if dir := os.Getenv("CHART_THEMES"); dir != "" {
					os.WriteFile(filepath.Join(dir, "dark-line-single-"+tc.name+".png"), out(), 0o644)
				}
			}
		})
	}
}

// Argument errors say what to fix, so the model can correct its next call.
func TestChartArgErrors(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		`{"title":"T","series":[{"name":"a","points":[{"date":"2026-10-01","value":"12.3"}]}]}`: "series.0.points.0.value must be a number, got a string: pass it as JSON itself",
		`{"title":"T","axes":{"left":{"invert":"true"}},"series":[]}`:                           "axes.left.invert must be true or false, got a string",
		`{"title":"T","series":[`: "not valid JSON (at character 23)",
		`[1,2]`:                   "must be a JSON object, got array",
		``:                        "title is required",
		`  `:                      "title is required",
	} {
		if _, err := parseChart(dualAxisTool, true, args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", args, err, want)
		}
	}
	if _, err := parsePie(`{"title":"T","slices":[{"label":"a","value":"1"}]}`); err == nil || !strings.Contains(err.Error(), "slices.0.value must be a number") {
		t.Errorf("pie: %v", err)
	}
}

// Some models send an object or array inside the arguments as a string
// holding its JSON: it is taken as meant, at any depth, while a string
// field that merely looks like JSON stays a string.
func TestChartArgsWithStringifiedParts(t *testing.T) {
	t.Parallel()
	args := `{"title":"[draft] NVDA vs MSFT","axes":"{\"left\": {\"mode\": \"change\"}}","series":[` +
		`{"name":"NVDA","points":"[{\"date\":\"2026-10-01\",\"value\":100},{\"date\":\"2026-10-02\",\"value\":110}]"},` +
		`{"name":"[1]","points":[{"date":"2026-10-01","value":50},{"date":"2026-10-02","value":45}]}]}`
	s, err := parseChart(dualAxisTool, true, args)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "[draft] NVDA vs MSFT" || s.left.Mode != "change" || s.Series[0].Points[1].Value != 10 || s.Series[1].Name != "[1]" {
		t.Fatalf("got %+v", s)
	}
	if _, err := parsePie(`{"title":"T","slices":"[{\"label\":\"a\",\"value\":1},{\"label\":\"b\",\"value\":2}]"}`); err != nil {
		t.Fatalf("pie: %v", err)
	}
	// An element of an array, too.
	one := `{"name":"A","points":[{"date":"2026-10-01","value":1},{"date":"2026-10-02","value":2}]}`
	q, _ := json.Marshal(one)
	if s, err := parseChart(dualAxisTool, true, `{"title":"T","series":[`+string(q)+`]}`); err != nil || s.Series[0].Name != "A" {
		t.Fatalf("element: %v", err)
	}
	// A string that isn't JSON still gets the error, with how to fix it.
	if _, err := parseChart(dualAxisTool, true, `{"title":"T","axes":"left","series":[`+one+`]}`); err == nil || !strings.Contains(err.Error(), "axes must be an object, got a string: pass it as JSON itself") {
		t.Fatalf("not JSON: %v", err)
	}
}

// Some models send the arguments as a JSON string holding the JSON.
func TestChartArgsDoubleEncoded(t *testing.T) {
	t.Parallel()
	inner := `{"title":"T","series":[{"name":"a","points":[{"date":"2026-10-01","value":1},{"date":"2026-10-02","value":2}]}]}`
	b, _ := json.Marshal(inner)
	if s, err := parseChart(dualAxisTool, true, string(b)); err != nil || s.Title != "T" {
		t.Fatalf("got %v", err)
	}
}

// The caption keeps to one line: the subtitle only if it fits.
func TestChartCaption(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ title, sub, want string }{
		{"NVDA vs AMD", "", "NVDA vs AMD"},
		{"NVDA vs AMD", "Past month", "NVDA vs AMD — Past month"},
		{"NVDA — 1 month", "Daily close, 30 Sep - 30 Oct 2026", "NVDA — 1 month"},
	} {
		if got := chartCaption(c.title, c.sub); got != c.want {
			t.Errorf("%q, %q: got %q", c.title, c.sub, got)
		}
	}
}

// twelvePie has 12 slices, every wrapEvery-th with a label long enough to
// wrap, so its legend is as tall as a legend gets.
func twelvePie(wrapEvery int) string {
	var sl []string
	for i := range 12 {
		label := "Slice"
		if i%wrapEvery == 0 {
			label = "A slice with a label long enough to wrap onto a second line"
		}
		sl = append(sl, `{"label":"`+label+`","value":`+strconv.Itoa(13-i)+`}`)
	}
	return `{"title":"Twelve parts","subtitle":"Share of total","slices":[` + strings.Join(sl, ",") + `]}`
}

// A source is written small at the bottom left, inside a band nothing else
// reaches, for both chart kinds; without one the band is empty, and the rest
// of the chart is the same either way.
func TestChartSource(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("CHART_THEMES")
	band := image.Rect(0, sourceTop, width, height)
	source := `"source":"Yahoo Finance, finance.yahoo.com/quote/NVDA/history, retrieved 28 Oct 2026",`
	wide := `"source":"` + strings.Repeat("W", 80) + `",`
	for _, tc := range []struct{ name, tool, source, args string }{
		{"line", chartTool, source, sampleChart()},
		{"area", chartTool, source, areaSample(250, true)},
		{"pie", pieTool, source, alphabetPie},
		{"pie-twelve", pieTool, source, twelvePie(3)},
		{"pie-twelve-wrapped", pieTool, source, twelvePie(1)},
		{"line-wide", chartTool, wide, sampleChart()},
		{"pie-wide", pieTool, wide, alphabetPie},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Checked as drawn: the theme's colours are exact on the canvas,
			// and the PNG's palette depends on the whole image.
			drawnWith, drawnWithout := canvasOf(t, tc.tool, "{"+tc.source+tc.args[1:]), canvasOf(t, tc.tool, tc.args)
			img, without := drawnWith.img, drawnWithout.img
			inBand := func(m image.Image, r image.Rectangle) int {
				return r.Dx()*r.Dy() - countColour(m, r, lightTheme.bg)
			}
			if n := inBand(without, band); n != 0 {
				t.Errorf("%s: %d pixels drawn in the source's band without a source", tc.name, n)
			}
			if inBand(img, image.Rect(38, sourceTop, 300, height)) == 0 || countColour(img, band, lightTheme.muted) == 0 {
				t.Errorf("%s: no source drawn", tc.name)
			}
			if inBand(img, image.Rect(width-37, sourceTop, width, height)) != 0 ||
				(tc.source == source && inBand(img, image.Rect(width-200, sourceTop, width, height)) != 0) {
				t.Errorf("%s: source runs to the right edge", tc.name)
			}
			if strings.HasPrefix(tc.name, "pie-twelve") && inBand(without, image.Rect(width/2, 0, width, 100)) != 0 {
				t.Errorf("%s: the legend reaches the title", tc.name)
			}
			if off := img.PixOffset(0, sourceTop); !bytes.Equal(img.Pix[:off], without.Pix[:off]) {
				t.Errorf("%s: the source changed the chart above it", tc.name)
			}
			if dir != "" {
				if with, err := drawnWith.encode(); err == nil {
					os.WriteFile(filepath.Join(dir, "source-"+tc.name+".png"), with, 0o644)
				}
			}
		})
	}
}

// canvasOf is a chart tool's chart as drawn in the light theme, before
// it is encoded.
func canvasOf(t *testing.T, tool, args string) *canvas {
	t.Helper()
	if tool == pieTool {
		s, err := parsePie(args)
		if err != nil {
			t.Fatal(err)
		}
		return drawPie(s, lightTheme)
	}
	s, err := parseChart(dualAxisTool, true, args)
	if err != nil {
		t.Fatal(err)
	}
	return drawChart(s, lightTheme)
}

// A chart is encoded in at most 256 colours: a PNG of the same size, under
// half as big as full colour, with the background and the theme's colours
// exact and every pixel close to how it was drawn.
func TestEncode(t *testing.T) {
	t.Parallel()
	line, err := parseChart(dualAxisTool, true, sixSeries())
	if err != nil {
		t.Fatal(err)
	}
	pie, err := parsePie(alphabetPie)
	if err != nil {
		t.Fatal(err)
	}
	up, err := parseChart(dualAxisTool, true, `{"source":"Yahoo Finance",`+areaSample(250, true)[1:])
	if err != nil {
		t.Fatal(err)
	}
	down, err := parseChart(dualAxisTool, true, areaSample(22, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cv   *canvas
		th   *theme
		also []color.RGBA // colours that must come through exactly too
	}{
		{"light line", drawChart(line, lightTheme), lightTheme, nil},
		{"dark line", drawChart(line, darkTheme), darkTheme, nil},
		{"light pie", drawPie(pie, lightTheme), lightTheme, nil},
		{"dark pie", drawPie(pie, darkTheme), darkTheme, nil},
		{"light area up, with a source", drawChart(up, lightTheme), lightTheme, []color.RGBA{lightTheme.up, lightTheme.muted}},
		{"dark area down", drawChart(down, darkTheme), darkTheme, []color.RGBA{darkTheme.down}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data, err := tc.cv.encode()
			if err != nil {
				t.Fatal(err)
			}
			if tc.also == nil { // the size against full colour, once per kind of chart
				var full bytes.Buffer
				if err := png.Encode(&full, tc.cv.img); err != nil {
					t.Fatal(err)
				}
				if len(data) > full.Len()/2 {
					t.Errorf("%s: %d bytes, against %d in full colour", tc.name, len(data), full.Len())
				}
			}
			img := decode(t, data)
			if img.Bounds() != image.Rect(0, 0, width, height) {
				t.Fatalf("%s: %v", tc.name, img.Bounds())
			}
			if countColour(img, image.Rect(5, 5, 6, 6), tc.th.bg) != 1 || tc.also == nil && countColour(img, img.Bounds(), tc.th.palette[0]) == 0 {
				t.Errorf("%s: the background or the first series colour changed", tc.name)
			}
			for _, c := range tc.also {
				if countColour(img, img.Bounds(), c) == 0 {
					t.Errorf("%s: %v changed in the PNG", tc.name, c)
				}
			}
			if tc.th == darkTheme && countColour(img, img.Bounds(), white) > 0 {
				t.Errorf("%s: white in the dark theme's PNG", tc.name)
			}
			m, ok := img.(*image.Paletted)
			if !ok {
				t.Fatalf("%s: decoded as %T", tc.name, img)
			}
			worst := 0
			for i, pi := range m.Pix { // the canvas and the PNG are both rows of width pixels
				a, b := tc.cv.img.Pix[4*i:4*i+3], color.RGBAModel.Convert(m.Palette[pi]).(color.RGBA)
				worst = max(worst, absDiff(a[0], b.R), absDiff(a[1], b.G), absDiff(a[2], b.B))
			}
			if worst > 48 {
				t.Errorf("%s: a pixel is %d off", tc.name, worst)
			}
		})
	}
}

func absDiff(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }

// The source is trimmed and clamped to 80 runes.
func TestChartSourceClamp(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 100)
	c, err := parseChart(dualAxisTool, true, `{"source":"  `+long+`  ",`+sampleChart()[1:])
	if err != nil {
		t.Fatal(err)
	}
	p, err := parsePie(`{"source":"  ` + long + `  ",` + alphabetPie[1:])
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("é", 80) + "…"
	if c.Source != want || p.Source != want {
		t.Fatalf("source %q, %q", c.Source, p.Source)
	}
	if c, _ := parseChart(dualAxisTool, true, `{"source":"  Yahoo Finance ",`+sampleChart()[1:]); c.Source != "Yahoo Finance" {
		t.Fatalf("source %q", c.Source)
	}
}

// A value chart labels each line's period change unless show_change is
// false; in change mode or from a start of 0 or less, it shows none.
func TestShowChange(t *testing.T) {
	t.Parallel()
	pts := func(a, b float64) []chartPoint { return []chartPoint{{Value: a}, {Value: b}} }
	yes, no := true, false
	on := &chartAxis{Mode: "value"}
	for _, tc := range []struct {
		a     *chartAxis
		first float64
		last  float64
		want  string
	}{
		{on, 229.28, 178.67, "-22.1%"},
		{on, 100, 105, "+5.0%"},
		{on, 100, 99.99, "+0.0%"},
		{on, 0, 5, ""},
		{on, -2, 5, ""},
		{&chartAxis{Mode: "value", ShowChange: &yes}, 100, 105, "+5.0%"},
		{&chartAxis{Mode: "value", ShowChange: &no}, 100, 105, ""},
		{&chartAxis{Mode: "change", ShowChange: &yes}, 0, 5, ""},
	} {
		if got := tc.a.change(pts(tc.first, tc.last)); got != tc.want {
			t.Errorf("%+v %v→%v: %q, want %q", *tc.a, tc.first, tc.last, got, tc.want)
		}
	}

	for _, tool := range []struct {
		name string
		dual bool
		axis string
	}{{chartTool, false, `"y_axis":{"mode":"value"}`}, {dualAxisTool, true, `"axes":{"left":{"title":"Price"}}`}} {
		s, err := parseChart(tool.name, tool.dual, `{"title":"NVDA, 1 month",`+tool.axis+`,"series":[{"name":"NVDA","points":[{"date":"2026-10-09","value":229.28},{"date":"2026-11-09","value":178.67}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.summary(); got != chartNote+"Final values: NVDA 178.7 (-22.1% over the period)." {
			t.Fatalf("%s: summary %q", tool.name, got)
		}
	}
	s, _ := parseChart(chartTool, false, `{"title":"T","y_axis":{"show_change":false},"series":[{"name":"A","points":[{"date":"2026-10-09","value":1},{"date":"2026-11-09","value":2}]}]}`)
	if strings.Contains(s.summary(), "period") {
		t.Fatal("shown when turned off")
	}

	// Drawn, alone and beside another line, in both themes.
	for _, args := range []string{
		areaSample(22, false),
		`{"title":"NVDA vs AMD, 1 month","axes":{"left":{"unit":"$"}},"series":[` +
			`{"name":"NVDA","points":[{"date":"2026-10-09","value":229.28},{"date":"2026-11-09","value":178.67}]},` +
			`{"name":"AMD","points":[{"date":"2026-10-09","value":160.1},{"date":"2026-11-09","value":171.3}]}]}`,
	} {
		s, err := parseChart(dualAxisTool, true, args)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range []*theme{lightTheme, darkTheme} {
			data, err := renderChart(s, th)
			if err != nil {
				t.Fatal(err)
			}
			if dir := os.Getenv("CHART_CHANGE"); dir != "" && th == lightTheme {
				os.WriteFile(filepath.Join(dir, "change-"+fmt.Sprint(len(s.Series))+".png"), data, 0o644)
			}
		}
	}
}

// A single series' change leads its subtitle, with an arrow, and replaces
// the subtitle in the caption; several series, or none to show, keep both
// as given.
func TestHeadline(t *testing.T) {
	t.Parallel()
	one := func(axis, a, b string) string {
		return `{"title":"NVDA, 1 month","subtitle":"Daily close",` + axis + `"series":[{"name":"NVDA","points":[{"date":"2026-10-09","value":` + a + `},{"date":"2026-11-09","value":` + b + `}]}]}`
	}
	for _, c := range []struct {
		args, head, caption string
		up                  bool
	}{
		{one(``, "229.28", "178.67"), "▼ 22.1%", "NVDA, 1 month ▼ 22.1%", false},
		{one(``, "100", "105"), "▲ 5.0%", "NVDA, 1 month ▲ 5.0%", true},
		{one(`"y_axis":{"show_change":false},`, "100", "105"), "", "NVDA, 1 month — Daily close", true},
		{one(`"y_axis":{"mode":"change"},`, "100", "120"), "▲ 20.0%", "NVDA, 1 month ▲ 20.0%", true},
		{`{"title":"A vs B","series":[{"name":"A","points":[{"date":"2026-10-09","value":1},{"date":"2026-11-09","value":2}]},{"name":"B","points":[{"date":"2026-10-09","value":1},{"date":"2026-11-09","value":3}]}]}`, "", "A vs B", true},
	} {
		s, err := parseChart(chartTool, false, c.args)
		if err != nil {
			t.Fatal(err)
		}
		if head, up := s.headline(); head != c.head || up != c.up {
			t.Errorf("%s: headline %q up=%v", c.args, head, up)
		}
		_, pics, err := lineChart(func() darkHours { return never }, chartTool, false)(context.Background(), c.args)
		if err != nil || len(pics) != 1 || pics[0].Caption != c.caption {
			t.Errorf("%s: caption %+v %v", c.args, pics, err)
		}
	}
}

// An axis sent as a string holding its JSON is the axis, not its title.
func TestAxisAsJSONString(t *testing.T) {
	t.Parallel()
	pts := `"series":[{"name":"A","points":[{"date":"2026-10-09","value":1},{"date":"2026-11-09","value":2}]}]`
	s, err := parseChart(chartTool, false, `{"title":"T","y_axis":"{\"mode\": \"value\", \"show_change\": true}",`+pts+`}`)
	if err != nil || s.left.Title != "" || s.left.Mode != "value" {
		t.Fatalf("got %+v, %v", s.left, err)
	}
	if s, _ := parseChart(chartTool, false, `{"title":"T","y_axis":"Price",`+pts+`}`); s.left.Title != "Price" {
		t.Fatalf("a plain title: %+v", s.left)
	}
}

// A point's date may have a time of day, kept as the wall-clock time
// written, whatever its offset; anything else is refused.
func TestWhen(t *testing.T) {
	for _, tc := range []struct {
		in    string
		want  string
		timed bool
	}{
		{"2026-11-24", "2026-11-24 00:00", false},
		{"2026-11-24 15:30", "2026-11-24 15:30", true},
		{"2026-11-24T15:30", "2026-11-24 15:30", true},
		{"2026-11-24 15:30:45", "2026-11-24 15:30", true},
		{"2026-11-24T15:30:00+11:00", "2026-11-24 15:30", true},
		{"2026-11-24T00:00:00Z", "2026-11-24 00:00", true},
	} {
		got, timed, ok := when(tc.in)
		if !ok || got.Format("2006-01-02 15:04") != tc.want || timed != tc.timed {
			t.Errorf("%q: %v %v %v", tc.in, got, timed, ok)
		}
	}
	for _, bad := range []string{"24/11/2026", "2026-11-24 25:00", "2026-11-24 3pm", ""} {
		if _, _, ok := when(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := parseChart(chartTool, false, `{"title":"T","series":[{"name":"A","points":[{"date":"2026-11-24 09:00","value":1},{"date":"2026-11-24 9am","value":2}]}]}`); err == nil || !strings.Contains(err.Error(), "YYYY-MM-DD HH:MM") {
		t.Errorf("a bad time: %v", err)
	}
	s, err := parseChart(chartTool, false, `{"title":"T","series":[{"name":"A","points":[{"date":"2026-11-24","value":1},{"date":"2026-11-24 12:00","value":2}]}]}`)
	if err != nil || !s.timed {
		t.Errorf("dates and times mixed: %+v %v", s, err)
	}
}

// Under 2 days of timed points, ticks are hours, at most 8, midnight
// labelled with its date; dates alone keep their day ticks.
func TestHourTicks(t *testing.T) {
	at := func(s string) time.Time { tm, _, _ := when(s); return tm }
	labels := func(ts []dateTick) string {
		var b []string
		for _, tk := range ts {
			b = append(b, tk.label)
		}
		return strings.Join(b, ",")
	}
	for _, tc := range []struct{ from, to, want string }{
		{"2026-11-24 09:00", "2026-11-24 15:00", "09:00,10:00,11:00,12:00,13:00,14:00,15:00"},
		{"2026-11-24 00:00", "2026-11-24 23:00", "24 Nov,06:00,12:00,18:00"},
		{"2026-11-23 12:00", "2026-11-25 00:00", "12:00,18:00,24 Nov,06:00,12:00,18:00,25 Nov"},
	} {
		ticks := dateTicks(at(tc.from), at(tc.to), true)
		if got := labels(ticks); got != tc.want || len(ticks) > 8 {
			t.Errorf("%s to %s: %s", tc.from, tc.to, got)
		}
	}
	if got := labels(dateTicks(at("2026-11-24"), at("2026-11-25"), false)); got != "24 Nov,25 Nov" {
		t.Errorf("dates alone: %s", got)
	}
}

// A value's label is its date for dates, its date and time with times,
// its time alone within one day.
func TestStamp(t *testing.T) {
	at := func(s string) time.Time { tm, _, _ := when(s); return tm }
	s := &chartSpec{from: at("2026-11-24"), to: at("2026-11-30")}
	if got := s.stamp(at("2026-11-25")); got != "25 Nov 2026" {
		t.Errorf("dates: %q", got)
	}
	s.timed = true
	if got := s.stamp(at("2026-11-25 14:00")); got != "25 Nov 14:00" {
		t.Errorf("times over days: %q", got)
	}
	s.from, s.to = at("2026-11-24 00:00"), at("2026-11-24 23:00")
	if got := s.stamp(at("2026-11-24 14:00")); got != "14:00" {
		t.Errorf("one day: %q", got)
	}
}
