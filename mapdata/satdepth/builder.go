// Package satdepth estimates shallow-water depth from satellite images and
// boats' own soundings. The estimate itself is satdepth.py, which this runs.
package satdepth

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed" // satdepth.py and what it needs
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.viam.com/rdk/logging"
)

//go:embed satdepth.py
var script []byte

//go:embed requirements.txt
var requirements []byte

// Region is an area to map: a box, or a name satdepth.py knows the tiles of.
type Region struct {
	Name string `json:"name"`
	BBox *Box   `json:"bbox,omitempty"`
	// ChartSoundings also uses soundings from detailed charts in and near it.
	ChartSoundings bool `json:"chart_soundings,omitempty"`
}

// knownRegions are roughly where the named regions are, for finding soundings.
var knownRegions = map[string]Box{"bahamas": {-79.7, 20.5, -70.8, 27.5}}

// Box returns the region's box, or false for a name that isn't known.
func (r *Region) Box() (Box, bool) {
	if r.BBox != nil {
		return *r.BBox, true
	}
	b, ok := knownRegions[strings.ToLower(r.Name)]
	return b, ok
}

// Validate reports a region that can't be mapped.
func (r *Region) Validate() error {
	b, ok := r.Box()
	switch {
	case r.Name == "":
		return errors.New("a region needs a name")
	case !ok:
		return fmt.Errorf("region %q needs a bbox: [west, south, east, north]", r.Name)
	case b[0] < -180 || b[2] > 180 || b[0] >= b[2] || b[1] < 0 || b[3] > 84 || b[1] >= b[3]:
		return fmt.Errorf("region %q: bbox must be [west, south, east, north] in degrees, north of the equator", r.Name)
	}
	return nil
}

// Builder makes depth tiles in Dir, which holds:
//
//	soundings/  the boats' depths, a file a day (see FetchSoundings)
//	charted.csv soundings from detailed charts (see FetchCharted)
//	images/     a combined satellite image per tile, several hundred MB each
//	venv/       Python and its libraries
//	builds/     the finished tiles, newest and the one before
//	current     a link to the build to draw
type Builder struct {
	Dir     string
	Regions []Region
	Boats   []Boat
	Logger  logging.Logger
	// ImagesFor is how long to use an image before downloading newer ones.
	ImagesFor time.Duration
}

// Score is how far off the estimate was in one range of depths, at soundings
// kept out of the fit.
type Score struct {
	FromM         float64 `json:"from_m"`
	ToM           float64 `json:"to_m"`
	Points        int     `json:"points"`
	TypicalErrorM float64 `json:"typical_error_m"`
	TooDeep       float64 `json:"over_1m_too_deep"` // share of them
}

// RegionReport is one region of a Report.
type RegionReport struct {
	Name          string  `json:"name"`
	Tiles         int     `json:"tiles"`
	Soundings     int     `json:"soundings"`
	TideCorrected bool    `json:"tide_corrected"`
	Charted       int     `json:"chart_soundings,omitempty"`
	MarginM       float64 `json:"margin_m,omitempty"` // taken off, to err shallow
	NearSoundings []Score `json:"near_soundings"`
	Unvisited     []Score `json:"unvisited,omitempty"`
}

// Report is what satdepth.py says about a build.
type Report struct {
	Regions []RegionReport `json:"regions"`
}

// A new build has to do at least this well to be drawn. The first Bahamas build
// had 2% over 1 m too deep near the boats and 7% where they hadn't been.
const (
	minScorePoints    = 200
	maxNearTypicalM   = 0.8
	maxNearTooDeep    = 0.05
	maxUnvisitTypical = 1.2
	maxUnvisitTooDeep = 0.15
	scoredToM         = 12
	// Deeper than this, reading shallow is safe, so only too deep counts.
	typicalToM = 8
	// The least satdepth.py takes off, which the limits above allow for.
	usualMarginM = 0.3
)

// Check returns an error if the build is too far off to draw.
func (r *Report) Check() error {
	if len(r.Regions) == 0 {
		return errors.New("the build has no regions")
	}
	var problems []error
	for _, region := range r.Regions {
		// A bigger margin makes it read shallow on purpose.
		extra := max(0, region.MarginM-usualMarginM)
		check := func(where string, scores []Score, typical, tooDeep float64) {
			for _, s := range scores {
				if s.Points >= minScorePoints && s.ToM <= scoredToM && (s.TooDeep > tooDeep || (s.ToM <= typicalToM && s.TypicalErrorM > typical+extra)) {
					problems = append(problems, fmt.Errorf("%s: %s, at %g to %g m, typically off by %g m, and %.1f%% over 1 m too deep",
						region.Name, where, s.FromM, s.ToM, s.TypicalErrorM, s.TooDeep*100))
				}
			}
		}
		if !slices.ContainsFunc(region.NearSoundings, func(s Score) bool { return s.Points >= minScorePoints }) {
			problems = append(problems, fmt.Errorf("%s: too few soundings to check it with", region.Name))
		}
		check("near soundings", region.NearSoundings, maxNearTypicalM, maxNearTooDeep)
		check("away from soundings", region.Unvisited, maxUnvisitTypical, maxUnvisitTooDeep)
	}
	return errors.Join(problems...)
}

type job struct {
	Images string `json:"images"`
	Out    string `json:"out"`
	Years  []int  `json:"years"`
	// NewerThan is a Unix time. Images from before it are downloaded again.
	NewerThan int64     `json:"images_newer_than"`
	Regions   []Region  `json:"regions"`
	Boats     []jobBoat `json:"boats"`
	Charted   string    `json:"charted,omitempty"`
}

type jobBoat struct {
	Dir         string  `json:"dir"`
	TransducerM float64 `json:"transducer_m"`
}

// SoundingsDir is where the boats' files go.
func (b *Builder) SoundingsDir() string { return filepath.Join(b.Dir, "soundings") }

// HasSoundings reports whether any soundings have been fetched from a boat.
func (b *Builder) HasSoundings(boat string) bool {
	for i := range b.Boats {
		if b.Boats[i].Name == boat {
			files, _ := filepath.Glob(filepath.Join(b.Boats[i].Dir(b.SoundingsDir()), "*.csv.gz"))
			return len(files) > 0
		}
	}
	return false
}

func (b *Builder) current() string { return filepath.Join(b.Dir, "current") }

// oldImages reports whether any image is from before a time.
func (b *Builder) oldImages(newerThan time.Time) (bool, error) {
	files, err := filepath.Glob(filepath.Join(b.Dir, "images", "*.npz"))
	if err != nil {
		return false, err
	}
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return false, err
		}
		if st.ModTime().Before(newerThan) {
			return true, nil
		}
	}
	return false, nil
}

// inputs identifies everything a build is made from but the images.
func (b *Builder) inputs() (string, error) {
	h := sha256.New()
	h.Write(script)
	h.Write(requirements)
	raw, err := json.Marshal(b.Regions)
	if err != nil {
		return "", err
	}
	h.Write(raw)
	for i := range b.Boats {
		boat := &b.Boats[i]
		files, err := filepath.Glob(filepath.Join(boat.Dir(b.SoundingsDir()), "*.csv.gz"))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "\nboat %g %d", boat.TransducerM, len(files))
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "\n%s %x", filepath.Base(f), sha256.Sum256(data))
		}
	}
	charted, err := os.ReadFile(b.chartedFile())
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	h.Write(charted)
	return hex.EncodeToString(h.Sum(nil)), nil
}

const (
	inputsFile   = "INPUTS"
	rejectedFile = "rejected.json"
)

type rejection struct {
	Inputs string `json:"inputs"`
	Reason string `json:"reason"`
}

// Build makes new tiles and points current at them, unless they'd be the same as
// last time or don't pass Report.Check. It returns whether it did. It downloads
// new images first if the ones it has are too old.
func (b *Builder) Build(ctx context.Context, now time.Time) (bool, error) {
	inputs, err := b.inputs()
	if err != nil {
		return false, err
	}
	newerThan := now.Add(-b.ImagesFor)
	refresh, err := b.oldImages(newerThan)
	if err != nil {
		return false, err
	}
	if old, err := os.ReadFile(filepath.Join(b.current(), inputsFile)); err == nil && string(old) == inputs && !refresh {
		return false, nil
	}
	rejected := filepath.Join(b.Dir, rejectedFile)
	if raw, err := os.ReadFile(rejected); err == nil && !refresh {
		var r rejection
		if json.Unmarshal(raw, &r) == nil && r.Inputs == inputs {
			return false, errors.New(r.Reason)
		}
	}

	python, err := b.python(ctx)
	if err != nil {
		return false, err
	}
	builds := filepath.Join(b.Dir, "builds")
	name := now.UTC().Format("20060102T150405Z")
	tmp := filepath.Join(builds, name+".tmp")
	if left, _ := filepath.Glob(filepath.Join(builds, "*.tmp")); len(left) > 0 {
		for _, d := range left {
			if err := os.RemoveAll(d); err != nil {
				return false, err
			}
		}
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // it has been renamed if all went well

	j := job{
		Images: filepath.Join(b.Dir, "images"), Out: tmp, Regions: b.Regions,
		Years: []int{now.Year() - 1, now.Year()}, NewerThan: newerThan.Unix(),
	}
	if _, err := os.Stat(b.chartedFile()); err == nil {
		j.Charted = b.chartedFile()
	}
	for i := range b.Boats {
		j.Boats = append(j.Boats, jobBoat{b.Boats[i].Dir(b.SoundingsDir()), b.Boats[i].TransducerM})
	}
	raw, err := json.MarshalIndent(j, "", " ")
	if err != nil {
		return false, err
	}
	jobFile, scriptFile := filepath.Join(b.Dir, "job.json"), filepath.Join(b.Dir, "satdepth.py")
	if err := errors.Join(writeFile(jobFile, raw), writeFile(scriptFile, script)); err != nil {
		return false, err
	}
	if err := b.run(ctx, "nice", "-n", "10", python, scriptFile, jobFile); err != nil {
		return false, err
	}

	report, err := readReport(tmp)
	if err != nil {
		return false, err
	}
	if err := report.Check(); err != nil {
		err = fmt.Errorf("kept the old depths, as the new ones are too far off: %w", err)
		raw, jsonErr := json.Marshal(rejection{inputs, err.Error()})
		if jsonErr == nil {
			jsonErr = writeFile(rejected, raw)
		}
		return false, errors.Join(err, jsonErr)
	}
	if err := writeFile(filepath.Join(tmp, inputsFile), []byte(inputs)); err != nil {
		return false, err
	}
	previous, _ := os.Readlink(b.current())
	if err := os.Rename(tmp, filepath.Join(builds, name)); err != nil {
		return false, err
	}
	link := b.current() + ".tmp"
	_ = os.Remove(link)
	if err := os.Symlink(filepath.Join("builds", name), link); err != nil {
		return false, err
	}
	if err := os.Rename(link, b.current()); err != nil {
		return false, err
	}
	// Chart servers may still be drawing the last one.
	all, err := os.ReadDir(builds)
	if err != nil {
		return true, err
	}
	for _, d := range all {
		if d.Name() != name && d.Name() != filepath.Base(previous) {
			if err := os.RemoveAll(filepath.Join(builds, d.Name())); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}

// Report describes the build being drawn, or is nil if there isn't one.
func (b *Builder) Report() *Report {
	r, err := readReport(b.current())
	if err != nil {
		return nil
	}
	return r
}

func readReport(dir string) (*Report, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		return nil, err
	}
	var r Report
	return &r, json.Unmarshal(raw, &r)
}

// python returns a Python that has the libraries, making it the first time.
func (b *Builder) python(ctx context.Context) (string, error) {
	venv := filepath.Join(b.Dir, "venv")
	bin, marker := filepath.Join(venv, "bin", "python"), filepath.Join(venv, "requirements.txt")
	if have, err := os.ReadFile(marker); err == nil && string(have) == string(requirements) {
		return bin, nil
	}
	b.Logger.Infof("setting up Python in %s", venv)
	if err := os.RemoveAll(venv); err != nil {
		return "", err
	}
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return "", err
	}
	if err := b.run(ctx, "python3", "-m", "venv", venv); err != nil {
		return "", fmt.Errorf("making a Python environment (on Debian and Ubuntu it needs the python3-venv package): %w", err)
	}
	list := filepath.Join(b.Dir, "requirements.txt")
	if err := writeFile(list, requirements); err != nil {
		return "", err
	}
	if err := b.run(ctx, bin, "-m", "pip", "install", "--quiet", "--disable-pip-version-check", "-r", list); err != nil {
		return "", err
	}
	return bin, writeFile(marker, requirements)
}

// run logs a command's output as it comes, and puts the end of it in the error.
func (b *Builder) run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "OMP_NUM_THREADS=4", "PYTHONUNBUFFERED=1")
	// It starts processes of its own, so stop the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	var tail []string
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		b.Logger.Info(lines.Text())
		if tail = append(tail, lines.Text()); len(tail) > 5 {
			tail = tail[1:]
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w: %s", filepath.Base(name), err, strings.Join(tail, " | "))
	}
	return nil
}
