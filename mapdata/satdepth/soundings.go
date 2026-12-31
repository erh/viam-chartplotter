package satdepth

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"go.viam.com/rdk/app"
	"go.viam.com/rdk/logging"
)

// Box is west, south, east, north in degrees.
type Box [4]float64

func (b Box) overlaps(o Box) bool {
	return b[0] <= o[2] && o[0] <= b[2] && b[1] <= o[3] && o[1] <= b[3]
}

// Boat is one boat's position and depth history in Viam's cloud.
type Boat struct {
	Name           string
	OrgID          string
	MachineID      string
	MovementSensor string
	DepthSensor    string
	DepthKey       string  // the reading, in metres below the transducer
	TransducerM    float64 // how far that is below the waterline
	Since          time.Time
}

// Querier is the part of app.DataClient this needs.
type Querier interface {
	TabularDataByMQL(ctx context.Context, orgID string, query []map[string]any, opts *app.TabularDataByMQLOptions) ([]map[string]any, error)
}

const (
	dayFormat = "2006-01-02"
	// Boats upload late when they've been out of range, so days this recent are
	// asked for again.
	settleDays = 14

	positionBin   = 5   // seconds
	maxFixGap     = 12  // seconds from a depth to the fixes around it
	maxSpeed      = 25  // metres a second; faster is a bad fix
	maxDepth      = 40  // metres; well past what the satellite sees
	shallowDepth  = 6   // a depth under this,
	deepAround    = 40  // where a tenth of the ones around it are past this, is false
	spikeWindow   = 60  // seconds either side
	aroundWindow  = 600 // seconds either side
	minSpikeM     = 1.0
	spikeFraction = 0.3
)

// hourZero is where the hour column counts from. Any time would do, as long as
// every file has the same one.
var hourZero = time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

// dayIndex says where a boat was each day, so only days in a region are fetched.
type dayIndex struct {
	Through string                `json:"through"` // the last day looked at
	Days    map[string]*dayRecord `json:"days"`
}

type dayRecord struct {
	Box     Box       `json:"box"`
	Fetched time.Time `json:"fetched,omitzero"`
}

type fix struct{ t, lat, lon float64 }

type sounding struct{ t, depth float64 }

// Dir is where a boat's soundings are kept, one file a day.
func (b *Boat) Dir(root string) string {
	return filepath.Join(root, b.MachineID+"_"+b.MovementSensor+"_"+b.DepthSensor)
}

// FetchSoundings brings a boat's files in root up to date for every day it spent
// in one of the boxes. It returns how many days it fetched.
func FetchSoundings(ctx context.Context, q Querier, b *Boat, boxes []Box, root string, now time.Time, logger logging.Logger) (int, error) {
	dir := b.Dir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	indexFile := filepath.Join(dir, "days.json")
	index := dayIndex{Days: map[string]*dayRecord{}}
	if raw, err := os.ReadFile(indexFile); err == nil {
		if err := json.Unmarshal(raw, &index); err != nil {
			return 0, fmt.Errorf("%s: %w", indexFile, err)
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	save := func() error {
		raw, err := json.Marshal(index)
		if err != nil {
			return err
		}
		return writeFile(indexFile, raw)
	}

	today := now.UTC().Truncate(24 * time.Hour)
	from := b.Since.UTC().Truncate(24 * time.Hour)
	if through, err := time.Parse(dayFormat, index.Through); err == nil && through.AddDate(0, 0, -settleDays).After(from) {
		from = through.AddDate(0, 0, -settleDays)
	}
	// A month at a time, as the query times out over years of readings.
	for from.Before(today.AddDate(0, 0, 1)) {
		to := from.AddDate(0, 1, 0)
		days, err := b.daysBetween(ctx, q, from, to)
		if err != nil {
			return 0, fmt.Errorf("where %s was from %s: %w", b.Name, from.Format(dayFormat), err)
		}
		for day, box := range days {
			if old := index.Days[day]; old != nil {
				old.Box = box
			} else {
				index.Days[day] = &dayRecord{Box: box}
			}
		}
		last := to.AddDate(0, 0, -1)
		if last.After(today) {
			last = today
		}
		index.Through = last.Format(dayFormat)
		if err := save(); err != nil {
			return 0, err
		}
		from = to
	}

	var days []string
	for day, rec := range index.Days {
		start, err := time.Parse(dayFormat, day)
		if err != nil {
			return 0, err
		}
		settled := rec.Fetched.After(start.AddDate(0, 0, settleDays+1))
		if !settled && slices.ContainsFunc(boxes, rec.Box.overlaps) {
			days = append(days, day)
		}
	}
	slices.Sort(days)
	for i, day := range days {
		start, _ := time.Parse(dayFormat, day)
		rows, err := b.fetchDay(ctx, q, start)
		if err != nil {
			return i, fmt.Errorf("%s on %s: %w", b.Name, day, err)
		}
		file := filepath.Join(dir, day+".csv.gz")
		if len(rows) == 0 {
			err = os.Remove(file)
			if os.IsNotExist(err) {
				err = nil
			}
		} else {
			err = writeSoundings(file, rows)
		}
		if err != nil {
			return i, err
		}
		logger.Infof("%s on %s: %d soundings", b.Name, day, len(rows))
		index.Days[day].Fetched = now
		if err := save(); err != nil {
			return i, err
		}
	}
	return len(days), nil
}

// FindOrg returns the organization to ask for the boat's data. A shared
// machine's data can be under more than one, and slow enough to time out under
// all but one of them, so this asks them all at once and takes the first answer.
func (b *Boat) FindOrg(ctx context.Context, q Querier, orgs []string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		org   string
		found bool
		err   error
	}
	answers := make(chan answer, len(orgs))
	for _, org := range orgs {
		go func() {
			rows, err := q.TabularDataByMQL(ctx, org, []map[string]any{
				{"$match": map[string]any{
					"organization_id": org, "robot_id": b.MachineID,
					"component_name": b.MovementSensor, "method_name": "Position",
				}},
				{"$limit": 1}, {"$project": map[string]any{"_id": 0, "robot_id": 1}},
			}, nil)
			answers <- answer{org, len(rows) > 0, err}
		}()
	}
	problems := []error{fmt.Errorf("found no positions from %s's %s in Viam's cloud", b.Name, b.MovementSensor)}
	for range orgs {
		a := <-answers
		if a.found {
			return a.org, nil
		}
		if a.err != nil {
			problems = append(problems, fmt.Errorf("organization %s: %w", a.org, a.err))
		}
	}
	return "", errors.Join(problems...)
}

func (b *Boat) match(api, component, method string, from, to time.Time) map[string]any {
	return map[string]any{"$match": map[string]any{
		"organization_id": b.OrgID,
		"robot_id":        b.MachineID,
		"component_type":  api,
		"component_name":  component,
		"method_name":     method,
		"capture_day":     map[string]any{"$gte": from, "$lt": to},
	}}
}

const (
	latField = "$data.coordinate.latitude"
	lonField = "$data.coordinate.longitude"
)

func (b *Boat) positions(from, to time.Time) []map[string]any {
	return []map[string]any{
		b.match("rdk:component:movement_sensor", b.MovementSensor, "Position", from, to),
		// A sensor without a fix reports 0, 0.
		{"$match": map[string]any{"data.coordinate.latitude": map[string]any{"$ne": 0}}},
	}
}

func (b *Boat) daysBetween(ctx context.Context, q Querier, from, to time.Time) (map[string]Box, error) {
	rows, err := q.TabularDataByMQL(ctx, b.OrgID, append(b.positions(from, to), map[string]any{"$group": map[string]any{
		"_id": map[string]any{"$dateToString": map[string]any{"format": "%Y-%m-%d", "date": "$capture_day"}},
		"w":   map[string]any{"$min": lonField}, "e": map[string]any{"$max": lonField},
		"s": map[string]any{"$min": latField}, "n": map[string]any{"$max": latField},
	}}), nil)
	if err != nil {
		return nil, err
	}
	days := map[string]Box{}
	for _, row := range rows {
		day, ok := row["_id"].(string)
		var box Box
		for i, k := range []string{"w", "s", "e", "n"} {
			v, isNumber := number(row[k])
			box[i], ok = v, ok && isNumber
		}
		if ok {
			days[day] = box
		}
	}
	return days, nil
}

func (b *Boat) fetchDay(ctx context.Context, q Querier, day time.Time) ([]cell, error) {
	next := day.AddDate(0, 0, 1)
	rows, err := q.TabularDataByMQL(ctx, b.OrgID, append(b.positions(day, next),
		map[string]any{"$group": map[string]any{
			"_id": map[string]any{"$dateTrunc": map[string]any{"date": "$time_received", "unit": "second", "binSize": positionBin}},
			"f":   map[string]any{"$min": map[string]any{"t": "$time_received", "la": latField, "lo": lonField}},
		}},
		map[string]any{"$replaceRoot": map[string]any{"newRoot": "$f"}}), nil)
	if err != nil {
		return nil, fmt.Errorf("positions: %w", err)
	}
	var fixes []fix
	for _, row := range rows {
		t, ok := row["t"].(time.Time)
		lat, latOK := number(row["la"])
		lon, lonOK := number(row["lo"])
		if ok && latOK && lonOK {
			fixes = append(fixes, fix{seconds(t), lat, lon})
		}
	}
	rows, err = q.TabularDataByMQL(ctx, b.OrgID, []map[string]any{
		b.match("rdk:component:sensor", b.DepthSensor, "Readings", day, next),
		{"$project": map[string]any{"_id": 0, "t": "$time_received", "d": "$data.readings." + b.DepthKey}},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("depths: %w", err)
	}
	var depths []sounding
	for _, row := range rows {
		t, ok := row["t"].(time.Time)
		if d, isNumber := number(row["d"]); ok && isNumber {
			depths = append(depths, sounding{seconds(t), d})
		}
	}
	return clean(fixes, depths), nil
}

func seconds(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

func number(v any) (float64, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int32:
		f = float64(n)
	case int64:
		f = float64(n)
	default:
		return 0, false
	}
	return f, !math.IsNaN(f) && !math.IsInf(f, 0)
}

// cell is the median of an hour's depths in an 11 m square.
type cell struct {
	hour, lat, lon int // lat and lon in ten-thousandths of a degree
	depth          float64
	n              int
}

// clean puts each depth where the boat was and leaves out what a sounder makes
// up: spikes, and shallow readings in the middle of deep water.
func clean(fixes []fix, depths []sounding) []cell {
	slices.SortFunc(fixes, func(a, b fix) int { return cmp.Compare(a.t, b.t) })
	slices.SortFunc(depths, func(a, b sounding) int { return cmp.Compare(a.t, b.t) })
	near, around := window{half: spikeWindow, all: depths}, window{half: aroundWindow, all: depths}
	type key struct{ hour, lat, lon int }
	cells := map[key][]float64{}
	i := 0
	for _, d := range depths {
		median, deep := quantile(near.at(d.t), 0.5), quantile(around.at(d.t), 0.9)
		if d.depth <= 0 || d.depth > maxDepth || (d.depth < shallowDepth && deep > deepAround) ||
			math.Abs(d.depth-median) > max(minSpikeM, spikeFraction*median) {
			continue
		}
		for i < len(fixes) && fixes[i].t < d.t {
			i++
		}
		if i == len(fixes) {
			break
		}
		b := fixes[i]
		lat, lon := b.lat, b.lon
		if b.t != d.t {
			if i == 0 || d.t-fixes[i-1].t > maxFixGap || b.t-d.t > maxFixGap {
				continue
			}
			a := fixes[i-1]
			if metres(a, b)/(b.t-a.t) > maxSpeed {
				continue
			}
			f := (d.t - a.t) / (b.t - a.t)
			lat, lon = a.lat+f*(b.lat-a.lat), a.lon+f*(b.lon-a.lon)
		}
		k := key{
			int(math.Floor((d.t - seconds(hourZero)) / 3600)),
			int(math.Round(lat * 1e4)), int(math.Round(lon * 1e4)),
		}
		cells[k] = append(cells[k], d.depth)
	}
	out := make([]cell, 0, len(cells))
	for k, v := range cells {
		slices.Sort(v)
		out = append(out, cell{k.hour, k.lat, k.lon, quantile(v, 0.5), len(v)})
	}
	slices.SortFunc(out, func(a, b cell) int {
		return cmp.Or(cmp.Compare(a.hour, b.hour), cmp.Compare(a.lat, b.lat), cmp.Compare(a.lon, b.lon))
	})
	return out
}

func metres(a, b fix) float64 {
	const perDegree = 111195
	return math.Hypot((b.lat-a.lat)*perDegree, (b.lon-a.lon)*perDegree*math.Cos(a.lat*math.Pi/180))
}

// window is the sorted depths within half seconds of a moment that only moves
// forward.
type window struct {
	half   float64
	all    []sounding
	lo, hi int
	sorted []float64
}

func (w *window) at(t float64) []float64 {
	for ; w.hi < len(w.all) && w.all[w.hi].t <= t+w.half; w.hi++ {
		i, _ := slices.BinarySearch(w.sorted, w.all[w.hi].depth)
		w.sorted = slices.Insert(w.sorted, i, w.all[w.hi].depth)
	}
	for ; w.all[w.lo].t < t-w.half; w.lo++ {
		i, _ := slices.BinarySearch(w.sorted, w.all[w.lo].depth)
		w.sorted = slices.Delete(w.sorted, i, i+1)
	}
	return w.sorted
}

func quantile(sorted []float64, q float64) float64 {
	x := q * float64(len(sorted)-1)
	i := int(x)
	return sorted[i] + (sorted[min(i+1, len(sorted)-1)]-sorted[i])*(x-float64(i))
}

func writeSoundings(file string, rows []cell) error {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf) // no name or time in it, so the same rows make the same file
	line := []byte("lat,lon,hour,depth,n\n")
	for _, r := range rows {
		if _, err := z.Write(line); err != nil {
			return err
		}
		line = strconv.AppendFloat(line[:0], float64(r.lat)/1e4, 'f', 4, 64)
		line = strconv.AppendFloat(append(line, ','), float64(r.lon)/1e4, 'f', 4, 64)
		line = strconv.AppendInt(append(line, ','), int64(r.hour), 10)
		line = strconv.AppendFloat(append(line, ','), r.depth, 'f', 2, 64)
		line = append(strconv.AppendInt(append(line, ','), int64(r.n), 10), '\n')
	}
	_, err := z.Write(line)
	if err := errors.Join(err, z.Close()); err != nil {
		return err
	}
	return writeFile(file, buf.Bytes())
}

// writeFile replaces a file in one step.
func writeFile(file string, data []byte) error {
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}
