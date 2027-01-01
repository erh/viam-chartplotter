package osmingest

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"github.com/erh/viam-chartplotter/mapdata/osmtiler"
)

// geofabrikIndexURL lists every extract Geofabrik publishes, with its download
// address.
const geofabrikIndexURL = "https://download.geofabrik.de/index-v1-nogeom.json"

// DefaultRefresh is how often a region is downloaded again. OSM changes slowly,
// and a country is hundreds of megabytes and many minutes to load.
const DefaultRefresh = 30 * 24 * time.Hour

const downloadTimeout = 6 * time.Hour

// RegionSync keeps a list of regions loaded and current.
type RegionSync struct {
	Colls   *osmtiler.OSMCollections
	Regions []string      // Geofabrik ids or region keys; see resolveRegion
	Dir     string        // where extracts are downloaded
	Refresh time.Duration // 0 = DefaultRefresh
	Logf    func(format string, args ...any)
	// OnStatus, when set, is told about each region as its state changes.
	OnStatus func(RegionStatus)

	indexURL string
}

// RegionStatus is the state of one configured region.
type RegionStatus struct {
	Region string
	// State is "current", "downloading", "loading" or "failed".
	State    string
	Features int64
	Loaded   time.Time // when the data in the database was loaded
	Err      string
}

type extract struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	URLs   struct {
		PBF  string `json:"pbf"`
		Poly string `json:"poly"`
	} `json:"urls"`
}

// key is the region name recorded in the database, which is also what the
// extracts loaded by hand with `mapsync ingest` are called: us-florida,
// canada-ontario, bahamas.
func (e extract) key() string {
	if e.Parent == "canada" {
		return "canada-" + e.ID
	}
	return strings.ReplaceAll(e.ID, "/", "-")
}

// resolveRegion finds a configured region in Geofabrik's list, by its id there
// ("us/florida", "ontario") or by its name in the database ("us-florida",
// "canada-ontario").
func resolveRegion(index []extract, name string) (extract, error) {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, e := range index {
		if e.URLs.PBF != "" && (e.ID == want || e.key() == want) {
			return e, nil
		}
	}
	var near []string
	for _, e := range index {
		if want != "" && strings.Contains(e.ID, want) {
			near = append(near, e.ID)
		}
	}
	sort.Strings(near)
	if len(near) > 5 {
		near = near[:5]
	}
	if len(near) > 0 {
		return extract{}, fmt.Errorf("Geofabrik has no region %q; did you mean %s?", name, strings.Join(near, ", "))
	}
	return extract{}, fmt.Errorf("Geofabrik has no region %q; see https://download.geofabrik.de", name)
}

// Run brings every region up to date: ones never loaded, and ones loaded longer
// than Refresh ago, are downloaded and loaded one at a time. One region failing
// doesn't stop the rest; the errors come back joined.
func (s *RegionSync) Run(ctx context.Context) error {
	refresh := s.Refresh
	if refresh <= 0 {
		refresh = DefaultRefresh
	}
	if err := EnsureIndexes(ctx, s.Colls); err != nil {
		return err
	}
	if err := osmtiler.EnsureSearchIndexes(ctx, s.Colls); err != nil {
		return err
	}
	metas, err := loadedRegions(ctx, s.Colls)
	if err != nil {
		return err
	}

	var index []extract
	var errs []error
	done := map[string]bool{}
	for _, name := range s.Regions {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A region already loaded and recent is known by its key alone, so the
		// usual pass needs no network.
		if m, ok := metas[strings.ReplaceAll(name, "/", "-")]; ok && !m.due(refresh) {
			done[m.Region] = true
			s.status(RegionStatus{Region: name, State: "current", Features: m.DocCount, Loaded: m.IngestedAt})
			continue
		}
		if index == nil {
			if index, err = s.fetchIndex(ctx); err != nil {
				s.status(RegionStatus{Region: name, State: "failed", Err: err.Error()})
				return errors.Join(append(errs, err)...)
			}
		}
		e, err := resolveRegion(index, name)
		if err != nil {
			s.status(RegionStatus{Region: name, State: "failed", Err: err.Error()})
			errs = append(errs, err)
			continue
		}
		key := e.key()
		if done[key] {
			continue
		}
		done[key] = true
		m := metas[key]
		st := RegionStatus{Region: name, State: "current", Features: m.DocCount, Loaded: m.IngestedAt}
		if m.due(refresh) {
			if m, err = s.load(ctx, e, st); err != nil {
				st.State, st.Err = "failed", err.Error()
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			} else {
				st.Features, st.Loaded = m.DocCount, m.IngestedAt
			}
		}
		s.status(st)
	}
	return errors.Join(errs...)
}

func (s *RegionSync) status(st RegionStatus) {
	if s.OnStatus != nil {
		s.OnStatus(st)
	}
}

func (s *RegionSync) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// load downloads one extract, loads it, and deletes the file. A file left by a
// failed load is used again if it is still the current one.
func (s *RegionSync) load(ctx context.Context, e extract, st RegionStatus) (regionMeta, error) {
	key := e.key()
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return regionMeta{}, err
	}
	path := filepath.Join(s.Dir, key+".osm.pbf")
	st.State = "downloading"
	s.status(st)
	if err := s.download(ctx, e.URLs.PBF, path); err != nil {
		return regionMeta{}, fmt.Errorf("download: %w", err)
	}
	st.State = "loading"
	s.status(st)
	if err := Ingest(ctx, s.Colls, Options{
		PBFPath: path,
		Region:  key,
		Prune:   true,
		Out:     &lineLogger{prefix: key, logf: s.logf},
	}); err != nil {
		return regionMeta{}, err
	}
	if err := os.Remove(path); err != nil {
		s.logf("osm: %s: %v", key, err)
	}
	metas, err := loadedRegions(ctx, s.Colls)
	return metas[key], err
}

// download fetches url to path and checks it against the .md5 Geofabrik
// publishes beside it, if there is one.
func (s *RegionSync) download(ctx context.Context, url, path string) error {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	want, err := publishedMD5(ctx, url)
	if errors.Is(err, errNotFound) {
		// A download cut short still fails, on its length.
		s.logf("osm: %s has no published checksum; loading it unchecked", filepath.Base(path))
	} else if err != nil {
		return err
	}
	if have, err := fileMD5(path); err == nil && want != "" && have == want {
		s.logf("osm: %s is already downloaded", filepath.Base(path))
		return nil
	}

	body, err := get(ctx, url)
	if err != nil {
		return err
	}
	defer body.Close()
	part := path + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	defer os.Remove(part)
	h := md5.New()
	start := time.Now()
	n, err := io.Copy(io.MultiWriter(f, h), body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); want != "" && got != want {
		return fmt.Errorf("%s: checksum is %s, want %s", url, got, want)
	}
	s.logf("osm: downloaded %s (%s in %s)", filepath.Base(path), HumanBytes(n), time.Since(start).Round(time.Second))
	return os.Rename(part, path)
}

func publishedMD5(ctx context.Context, url string) (string, error) {
	body, err := get(ctx, url+".md5")
	if err != nil {
		return "", err
	}
	defer body.Close()
	b, err := io.ReadAll(io.LimitReader(body, 1024))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 || len(fields[0]) != 2*md5.Size {
		return "", fmt.Errorf("%s.md5 isn't a checksum", url)
	}
	return fields[0], nil
}

func (s *RegionSync) fetchIndex(ctx context.Context) ([]extract, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	url := s.indexURL
	if url == "" {
		url = geofabrikIndexURL
	}
	body, err := get(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("list of regions: %w", err)
	}
	defer body.Close()
	var doc struct {
		Features []struct {
			Properties extract `json:"properties"`
		} `json:"features"`
	}
	if err := json.NewDecoder(body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("list of regions: %w", err)
	}
	if len(doc.Features) == 0 {
		return nil, fmt.Errorf("list of regions at %s is empty", url)
	}
	out := make([]extract, 0, len(doc.Features))
	for _, f := range doc.Features {
		e := f.Properties
		// The list can lack the address of a file that is there (Yukon, in
		// December 2026). Every file sits beside its region's outline.
		if base, ok := strings.CutSuffix(e.URLs.Poly, ".poly"); ok && e.URLs.PBF == "" {
			e.URLs.PBF = base + "-latest.osm.pbf"
		}
		out = append(out, e)
	}
	return out, nil
}

var errNotFound = errors.New("not found")

func get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "viam-chartplotter")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s: %w", url, errNotFound)
		}
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return res.Body, nil
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// regionMeta is the record Ingest keeps of each region it has loaded.
type regionMeta struct {
	Region     string    `bson:"region"`
	DocCount   int64     `bson:"docCount"`
	IngestedAt time.Time `bson:"ingestedAt"`
	CheckedAt  time.Time `bson:"checkedAt"`
}

// due reports whether the region was last loaded, or found unchanged, longer
// than refresh ago. Never loaded counts as due.
func (m regionMeta) due(refresh time.Duration) bool {
	last := m.IngestedAt
	if m.CheckedAt.After(last) {
		last = m.CheckedAt
	}
	return time.Since(last) >= refresh
}

func loadedRegions(ctx context.Context, colls *osmtiler.OSMCollections) (map[string]regionMeta, error) {
	cur, err := colls.Overview.Find(ctx, bson.M{"_id": bson.M{
		"$gte": ingestMetaID(""), "$lt": ingestMetaID("\uffff"),
	}})
	if err != nil {
		return nil, err
	}
	var metas []regionMeta
	if err := cur.All(ctx, &metas); err != nil {
		return nil, err
	}
	out := make(map[string]regionMeta, len(metas))
	for _, m := range metas {
		out[m.Region] = m
	}
	return out, nil
}

// lineLogger turns Ingest's progress lines into log calls.
type lineLogger struct {
	prefix string
	logf   func(format string, args ...any)
	buf    []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		l.logf("osm: %s: %s", l.prefix, bytes.TrimSpace(l.buf[:i]))
		l.buf = l.buf[i+1:]
	}
}
