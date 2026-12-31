package vc

import (
	"encoding/json"
	"testing"

	"go.viam.com/test"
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
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"transducer_m":1.52}]}`:                     true,
		`{"dir":"/d","regions":[{"name":"bvi","bbox":[-64.9,18.2,-64.2,18.8]}],"boats":[` + boat + `}]}`:              true,
		`{"dir":"d","regions":[{"name":"bahamas"}],"boats":[` + boat + `}]}`:                                          false,
		`{"dir":"/d","regions":[{"name":"nowhere"}],"boats":[` + boat + `}]}`:                                         false,
		`{"dir":"/d","regions":[],"boats":[` + boat + `}]}`:                                                           false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[]}`:                                                      false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"api_key":"k"}]}`:                           false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"since":"last year"}]}`:                     false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[` + boat + `,"transducer_m":60}]}`:                       false,
		`{"dir":"/d","regions":[{"name":"bahamas"}],"boats":[{"name":"b","machine_id":"id","depth_sensor":"depth"}]}`: false,
	} {
		if err := check(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
