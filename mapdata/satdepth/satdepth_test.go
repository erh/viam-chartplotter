package satdepth

import (
	"compress/gzip"
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.viam.com/rdk/app"
	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

func TestCleanDropsFalseDepths(t *testing.T) {
	start := seconds(hourZero)
	var fixes []fix
	var depths []sounding
	for i := range 1300 {
		at := start + float64(i)
		if i%5 == 0 {
			fixes = append(fixes, fix{at, 24, -77 + float64(i)*1e-5})
		}
		d := 5.0
		if i == 300 {
			d = 9 // a spike
		}
		depths = append(depths, sounding{at + 0.5, d})
	}
	n := 0
	for _, c := range clean(fixes, depths) {
		test.That(t, c.depth, test.ShouldEqual, 5)
		test.That(t, c.hour, test.ShouldEqual, 0)
		test.That(t, c.lat, test.ShouldEqual, 240000)
		n += c.n
	}
	test.That(t, n, test.ShouldEqual, 1294) // all but the spike and the ones after the last fix

	// Shallow, steady, and in the middle of deep water.
	depths = nil
	for i := range 1300 {
		d := 90.0
		if i > 500 && i < 700 {
			d = 3
		}
		depths = append(depths, sounding{start + float64(i), d})
	}
	test.That(t, clean(fixes, depths), test.ShouldBeEmpty)

	// No fix near enough, and a fix that jumped.
	depths = []sounding{{start + 20, 5}, {start + 102, 5}}
	test.That(t, clean([]fix{{start, 24, -77}, {start + 40, 24, -77}, {start + 100, 24, -77}, {start + 105, 25, -77}}, depths), test.ShouldBeEmpty)
}

// fakeCloud is a boat that is at 24 N 77 W each day in here, in 5 m of water.
type fakeCloud struct {
	days    map[string]bool
	queries []string
}

func (f *fakeCloud) TabularDataByMQL(
	_ context.Context, orgID string, query []map[string]any, _ *app.TabularDataByMQLOptions,
) ([]map[string]any, error) {
	m := query[0]["$match"].(map[string]any)
	between := m["capture_day"].(map[string]any)
	from, to := between["$gte"].(time.Time), between["$lt"].(time.Time)
	if orgID != "org" || m["robot_id"] != "id" {
		return nil, nil
	}
	if to.Sub(from) > 24*time.Hour {
		f.queries = append(f.queries, "index "+from.Format(dayFormat))
		var out []map[string]any
		for day := range f.days {
			if at, _ := time.Parse(dayFormat, day); !at.Before(from) && at.Before(to) {
				out = append(out, map[string]any{"_id": day, "w": -77.0, "e": -76.9, "s": 24.0, "n": 24.1})
			}
		}
		return out, nil
	}
	f.queries = append(f.queries, m["component_name"].(string)+" "+from.Format(dayFormat))
	if m["method_name"] == "Position" {
		return []map[string]any{{"t": from, "la": 24.0, "lo": -77.0}, {"t": from.Add(5 * time.Second), "la": 24.0, "lo": -77.0}}, nil
	}
	return []map[string]any{{"t": from.Add(2 * time.Second), "d": 5.0}, {"t": from.Add(3 * time.Second)}}, nil
}

func TestFetchSoundings(t *testing.T) {
	cloud := &fakeCloud{days: map[string]bool{"2026-03-10": true, "2026-05-01": true}}
	boat := &Boat{
		Name: "b", OrgID: "org", MachineID: "id", MovementSensor: "gps", DepthSensor: "depth", DepthKey: "Depth",
		Since: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
	}
	root, logger, bahamas := t.TempDir(), logging.NewTestLogger(t), []Box{knownRegions["bahamas"]}
	now := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)

	n, err := FetchSoundings(context.Background(), cloud, boat, []Box{{10, 50, 11, 51}}, root, now, logger)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 0) // never there
	test.That(t, cloud.queries, test.ShouldResemble, []string{"index 2026-03-01", "index 2026-04-01", "index 2026-05-01"})

	// A region added later still gets its old days.
	n, err = FetchSoundings(context.Background(), cloud, boat, bahamas, root, now, logger)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 2)
	f, err := os.Open(filepath.Join(boat.Dir(root), "2026-03-10.csv.gz"))
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	z, err := gzip.NewReader(f)
	test.That(t, err, test.ShouldBeNil)
	text, err := io.ReadAll(z)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(text), test.ShouldEqual, "lat,lon,hour,depth,n\n24.0000,-77.0000,2376,5.00,1\n")

	// Next week only the recent day is asked for again.
	cloud.queries = nil
	n, err = FetchSoundings(context.Background(), cloud, boat, bahamas, root, now.AddDate(0, 0, 7), logger)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 1)
	test.That(t, cloud.queries, test.ShouldResemble, []string{"index 2026-04-21", "gps 2026-05-01", "depth 2026-05-01"})
}

func TestFetchSoundingsWithoutAccess(t *testing.T) {
	cloud := &fakeCloud{}
	boat := &Boat{Name: "b", OrgID: "org", MachineID: "id", MovementSensor: "gps", DepthSensor: "depth", DepthKey: "Depth",
		Since: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)}
	root, now := t.TempDir(), time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	fetch := func() (int, error) {
		return FetchSoundings(context.Background(), cloud, boat, []Box{knownRegions["bahamas"]}, root, now, logging.NewTestLogger(t))
	}
	_, err := fetch()
	test.That(t, err, test.ShouldNotBeNil)

	// With a key that works, it still looks all the way back.
	cloud.days = map[string]bool{"2026-03-10": true, "2026-04-02": true}
	n, err := fetch()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 1)

	// And so it does when asked for days from before the first it looked at.
	boat.Since = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	n, err = fetch()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 1)
}

func TestRegions(t *testing.T) {
	test.That(t, (&Region{Name: "Bahamas"}).Validate(), test.ShouldBeNil)
	test.That(t, (&Region{Name: "here"}).Validate(), test.ShouldNotBeNil)
	test.That(t, (&Region{Name: "bvi", BBox: &Box{-64.9, 18.2, -64.2, 18.8}}).Validate(), test.ShouldBeNil)
	test.That(t, (&Region{Name: "bvi", BBox: &Box{18.2, -64.9, 18.8, -64.2}}).Validate(), test.ShouldNotBeNil)
	for name := range knownRegions {
		test.That(t, strings.Contains(string(script), `"`+name+`":`), test.ShouldBeTrue)
	}
}

func TestReportCheck(t *testing.T) {
	report := func(tooDeep float64, points int) *Report {
		return &Report{Regions: []RegionReport{{Name: "r", NearSoundings: []Score{{0, 3, points, 0.3, tooDeep}, {3, 5, 500, 0.3, 0.01}}}}}
	}
	test.That(t, report(0.02, 500).Check(), test.ShouldBeNil)
	test.That(t, report(0.2, 500).Check(), test.ShouldNotBeNil)
	test.That(t, report(0.2, 20).Check(), test.ShouldBeNil) // too few to say
	test.That(t, (&Report{}).Check(), test.ShouldNotBeNil)
	// Reading shallow is only a fault where the water is shallow.
	r := report(0.02, 500)
	r.Regions[0].NearSoundings = append(r.Regions[0].NearSoundings, Score{8, 12, 500, 1.5, 0.01})
	test.That(t, r.Check(), test.ShouldBeNil)
	r.Regions[0].NearSoundings[2].TooDeep = 0.2
	test.That(t, r.Check(), test.ShouldNotBeNil)
	r.Regions[0].NearSoundings[2] = Score{5, 8, 500, 1.5, 0.01}
	test.That(t, r.Check(), test.ShouldNotBeNil)
	r.Regions[0].MarginM = 1.2 // shallow on purpose
	test.That(t, r.Check(), test.ShouldBeNil)
}

func TestChartedLines(t *testing.T) {
	lines := func(depths []float64, coordinates ...any) []string {
		var d chartedDoc
		d.Geometry.Coordinates, d.Attributes.Depths = coordinates, depths
		return d.lines()
	}
	test.That(t, lines([]float64{2.4}, -64.7, 18.3), test.ShouldResemble, []string{"18.300000,-64.700000,2.40\n"})
	test.That(t, lines([]float64{2.4, 9}, bson.A{-64.7, 18.3}, bson.A{-64.8, 18.4}), test.ShouldResemble,
		[]string{"18.300000,-64.700000,2.40\n", "18.400000,-64.800000,9.00\n"})
	test.That(t, lines([]float64{2.4}, bson.A{-64.7, 18.3}, bson.A{-64.8, 18.4}), test.ShouldBeEmpty) // can't tell whose it is
	test.That(t, lines(nil), test.ShouldBeEmpty)
}

func TestBuildPublishesOnlyGoodBuilds(t *testing.T) {
	dir := t.TempDir()
	b := &Builder{Dir: dir, Regions: []Region{{Name: "bahamas"}}, Boats: []Boat{{MachineID: "id"}}, Logger: logging.NewTestLogger(t), ImagesFor: 365 * 24 * time.Hour}
	// A stand-in for Python that writes the report it is told to.
	bin := filepath.Join(dir, "venv", "bin")
	test.That(t, os.MkdirAll(bin, 0o755), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(dir, "venv", "requirements.txt"), requirements, 0o600), test.ShouldBeNil)
	python := "#!/bin/sh\nout=$(sed -n 's/.*\"out\": \"\\(.*\\)\".*/\\1/p' \"$2\")\ncp \"" + dir + "/report\" \"$out/report.json\"\necho ran >> \"" + dir + "/runs\"\n"
	test.That(t, os.WriteFile(filepath.Join(bin, "python"), []byte(python), 0o700), test.ShouldBeNil) //nolint:gosec
	build := func(tooDeep, sounding string, at time.Time) (bool, error) {
		report := `{"regions":[{"name":"bahamas","near_soundings":[{"to_m":3,"points":900,"typical_error_m":0.3,"over_1m_too_deep":` + tooDeep + `}]}]}`
		test.That(t, os.WriteFile(filepath.Join(dir, "report"), []byte(report), 0o600), test.ShouldBeNil)
		boat := b.Boats[0].Dir(b.SoundingsDir())
		test.That(t, os.MkdirAll(boat, 0o755), test.ShouldBeNil)
		test.That(t, os.WriteFile(filepath.Join(boat, "2026-01-01.csv.gz"), []byte(sounding), 0o600), test.ShouldBeNil)
		return b.Build(context.Background(), at)
	}
	runs := func() int {
		raw, _ := os.ReadFile(filepath.Join(dir, "runs"))
		return strings.Count(string(raw), "ran")
	}
	now := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)

	made, err := build("0.01", "a", now)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, made, test.ShouldBeTrue)
	first, err := os.Readlink(b.current())
	test.That(t, err, test.ShouldBeNil)

	made, err = build("0.01", "a", now.Add(time.Hour)) // nothing new
	test.That(t, err, test.ShouldBeNil)
	test.That(t, made, test.ShouldBeFalse)
	test.That(t, runs(), test.ShouldEqual, 1)

	// Old images make it build again, though nothing else is new.
	image := filepath.Join(dir, "images", "18RTN.npz")
	test.That(t, os.MkdirAll(filepath.Dir(image), 0o755), test.ShouldBeNil)
	test.That(t, os.WriteFile(image, nil, 0o600), test.ShouldBeNil)
	test.That(t, os.Chtimes(image, now, now.AddDate(-2, 0, 0)), test.ShouldBeNil)
	made, err = build("0.01", "a", now.Add(90*time.Minute))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, made, test.ShouldBeTrue)
	test.That(t, os.Chtimes(image, now, now), test.ShouldBeNil)
	first, err = os.Readlink(b.current())
	test.That(t, err, test.ShouldBeNil)

	for range 2 { // the second time it remembers
		_, err = build("0.3", "b", now.Add(2*time.Hour))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, runs(), test.ShouldEqual, 3)
	}
	link, err := os.Readlink(b.current())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, link, test.ShouldEqual, first)

	for i, s := range []string{"c", "d"} {
		made, err = build("0.02", s, now.Add(time.Duration(3+i)*time.Hour))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, made, test.ShouldBeTrue)
	}
	test.That(t, b.Report().Regions[0].NearSoundings[0].TooDeep, test.ShouldEqual, 0.02)
	left, err := os.ReadDir(filepath.Join(dir, "builds"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(left), test.ShouldEqual, 2) // this one and the one before
}

func TestQuantile(t *testing.T) {
	test.That(t, quantile([]float64{1, 2, 3, 4}, 0.5), test.ShouldEqual, 2.5)
	test.That(t, math.Abs(quantile([]float64{0, 10}, 0.9)-9), test.ShouldBeLessThan, 1e-9)
}
