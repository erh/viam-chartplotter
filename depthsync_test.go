package vc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.viam.com/test"

	"github.com/erh/viam-chartplotter/mapdata/satdepth"
)

func TestDepthSyncConfig(t *testing.T) {
	check := func(raw string) error {
		var c DepthSyncConfig
		test.That(t, json.Unmarshal([]byte(raw), &c), test.ShouldBeNil)
		_, _, err := c.Validate("p")
		return err
	}
	boat := `{"name":"b","machine_id":"id","movement_sensor":"gps","depth_sensor":"depth"`
	for raw, ok := range map[string]bool{
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"transducer_m":1.52}]}`:                              true,
		`{"dir":"/d","regions":[{"name":"bvi","bbox":[-64.9,18.2,-64.2,18.8]}],"boats":[` + boat + `}]}`:                       true,
		`{"dir":"/d","mongo_uri":"mongodb://h","regions":[{"name":"bahamas","chart_soundings":true}],"boats":[` + boat + `}]}`: true,
		`{"dir":"/d","regions":[{"name":"bahamas","chart_soundings":true}],"boats":[` + boat + `}]}`:                           false,
		`{"dir":"d","regions":[{"name":"bahamas"}],"boats":[` + boat + `}]}`:                                                   false,
		`{"dir":"/d","regions":[{"name":"nowhere"}],"boats":[` + boat + `}]}`:                                                  false,
		`{"dir":"/d","regions":[],"boats":[` + boat + `}]}`:                                                                    false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[]}`:                                                               false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"api_key":"k"}]}`:                                    false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"since":"last year"}]}`:                              false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"transducer_m":60}]}`:                                false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[{"name":"b","machine_id":"id","depth_sensor":"depth"}]}`:          false,
	} {
		if err := check(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestDepthSyncWaitsForABoatItHasNothingFrom(t *testing.T) {
	b := &satdepth.Builder{Dir: t.TempDir(), Boats: []satdepth.Boat{{Name: "a", MachineID: "a"}, {Name: "b", MachineID: "b"}}}
	failed := map[string]string{"b": "no access"}
	write := func(path string) {
		test.That(t, os.MkdirAll(filepath.Dir(path), 0o755), test.ShouldBeNil)
		test.That(t, os.WriteFile(path, []byte("{}"), 0o644), test.ShouldBeNil)
	}
	// The first depths are better than none.
	test.That(t, boatToWaitFor(b, failed), test.ShouldEqual, "")
	write(filepath.Join(b.Dir, "current", "report.json"))
	test.That(t, boatToWaitFor(b, failed), test.ShouldEqual, "b")
	test.That(t, boatToWaitFor(b, nil), test.ShouldEqual, "")
	// Soundings from before it failed still count.
	write(filepath.Join(b.Boats[1].Dir(b.SoundingsDir()), "2026-04-01.csv.gz"))
	test.That(t, boatToWaitFor(b, failed), test.ShouldEqual, "")
}
