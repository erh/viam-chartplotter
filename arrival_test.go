package vc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// arrivalFixture is one decision-tick test case. The shape is identical
// to what checkArrival logs (input + prev_state + decision), with two
// extra fields the user adds when locking in behaviour:
//
//	expected_arrived  — must match the decision the live code makes;
//	expected_reason   — optional; when set, must match decision.Reason.
//
// Workflow:
//  1. Run the boat (or replay a track in the simulator).
//  2. Watch the module log for `arrival decision: {...}` lines.
//  3. Copy the JSON object into testdata/arrival/<descriptive-name>.json
//     and add `"expected_arrived": true|false` (and optionally
//     `"expected_reason": "..."`).
//  4. `go test ./...` — the fixture is now part of the suite.
//
// The `decision` field from the original log line is allowed (and
// ignored) so a verbatim paste-then-add-expected_arrived is a valid
// fixture file.
type arrivalFixture struct {
	Comment         string           `json:"comment,omitempty"`
	Input           ArrivalInput     `json:"input"`
	PrevState       ArrivalState     `json:"prev_state"`
	ExpectedArrived bool             `json:"expected_arrived"`
	ExpectedReason  string           `json:"expected_reason,omitempty"`
	Decision        *ArrivalDecision `json:"decision,omitempty"`
}

// TestArrivalFixtures loads every JSON fixture under testdata/arrival/
// and runs decideArrival against it, asserting the live behaviour
// matches expected_arrived (and expected_reason, if set).
func TestArrivalFixtures(t *testing.T) {
	files, err := filepath.Glob("testdata/arrival/*.json")
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(files) == 0 {
		t.Skip("no fixtures under testdata/arrival/ yet — drop a JSON file in there to add a case")
	}
	for _, path := range files {
		path := path
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			var fx arrivalFixture
			if err := json.Unmarshal(data, &fx); err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			got := decideArrival(fx.Input, fx.PrevState)
			if got.Arrived != fx.ExpectedArrived {
				t.Errorf("arrived = %v (reason=%q), want %v\n  fixture comment: %s",
					got.Arrived, got.Reason, fx.ExpectedArrived, fx.Comment)
			}
			if fx.ExpectedReason != "" && got.Reason != fx.ExpectedReason {
				t.Errorf("reason = %q, want %q", got.Reason, fx.ExpectedReason)
			}
		})
	}
}

// TestArrivalSanity exercises the obvious branches without requiring
// a fixture file. Functions as a smoke test so a build that breaks
// decideArrival is caught even before any fixtures exist.
func TestArrivalSanity(t *testing.T) {
	t.Run("inside arrival distance fires", func(t *testing.T) {
		// Boat 30 m from waypoint — should arrive on this tick alone.
		in := ArrivalInput{
			BoatLat:     40.7000000,
			BoatLng:     -74.0000000,
			WaypointID:  "wp1",
			WaypointLat: 40.7002700, // ≈ 30 m north
			WaypointLng: -74.0000000,
		}
		d := decideArrival(in, ArrivalState{})
		if !d.Arrived {
			t.Fatalf("expected arrival, got %+v", d)
		}
		if d.Reason != "inside arrival distance" {
			t.Errorf("reason = %q", d.Reason)
		}
	})
	t.Run("far away does not fire", func(t *testing.T) {
		in := ArrivalInput{
			BoatLat:     40.0,
			BoatLng:     -74.0,
			WaypointID:  "wp1",
			WaypointLat: 41.0,
			WaypointLng: -74.0,
		}
		d := decideArrival(in, ArrivalState{})
		if d.Arrived {
			t.Fatalf("expected no arrival, got %+v", d)
		}
	})
}

// TestArrivalRadiusScales covers arrival_radius_m: a small radius must not
// fire where the default does, and its pass-by rules work at its own scale.
func TestArrivalRadiusScales(t *testing.T) {
	const mPerDegLat = 111195.0
	north := func(m float64) float64 { return 40.7 + m/mPerDegLat }
	small := arrivalParamsFor(2)

	if got := arrivalParamsFor(arrivalDistanceMeters); got != defaultArrivalParams {
		t.Fatalf("default radius should give the default thresholds, got %+v", got)
	}
	if small.NearMeters != 20 || small.FollowingClosingMeters != 2 {
		t.Fatalf("thresholds should scale with the radius, got %+v", small)
	}

	wp := ArrivalInput{WaypointID: "wp1", WaypointLat: north(0), WaypointLng: -74}

	// 10 m short: arrived at the default 50 m, not at 2 m.
	in := wp
	in.BoatLat, in.BoatLng = north(-10), -74
	if !decideArrival(in, ArrivalState{}).Arrived {
		t.Fatal("default radius should arrive 10 m out")
	}
	d := decideArrivalWith(in, ArrivalState{}, small)
	if d.Arrived {
		t.Fatalf("2 m radius should not arrive 10 m out: %+v", d)
	}

	// 1.5 m short: inside the 2 m radius.
	in.BoatLat = north(-1.5)
	d = decideArrivalWith(in, d.NewState, small)
	if !d.Arrived || d.Reason != "inside arrival distance" {
		t.Fatalf("expected arrival inside 2 m, got %+v", d)
	}

	// Last waypoint, passed 3 m abeam and now 9 m beyond: overshot.
	st := ArrivalState{WaypointID: "wp1", MinDistanceToWaypoint: 3}
	in.BoatLat = north(9)
	d = decideArrivalWith(in, st, small)
	if !d.Arrived || d.Reason != "overshot last waypoint" {
		t.Fatalf("expected overshoot of the last waypoint, got %+v", d)
	}

	// With a following waypoint 40 m on: the boat came within 3 m, is now
	// 6 m past and closing on the next one. That rounds the mark.
	in = wp
	in.HasFollowing = true
	in.FollowingWaypointID = "wp2"
	in.FollowingWaypointLat, in.FollowingWaypointLng = north(40), -74
	in.BoatLat, in.BoatLng = north(6), -74
	st = ArrivalState{
		WaypointID: "wp1", FollowingWaypointID: "wp2",
		MinDistanceToWaypoint:          3,
		MinDistanceToFollowingWaypoint: 40,
		MaxDistanceToFollowingWaypoint: 50,
	}
	d = decideArrivalWith(in, st, small)
	if !d.Arrived {
		t.Fatalf("expected the mark to count as rounded, got %+v", d)
	}
}

func TestArrivalIntervalFor(t *testing.T) {
	if got := arrivalIntervalFor(2); got != fastArrivalCheckInterval {
		t.Errorf("a 2 m radius should poll fast, got %s", got)
	}
	if got := arrivalIntervalFor(arrivalDistanceMeters); got != arrivalCheckInterval {
		t.Errorf("the default radius should keep the normal cadence, got %s", got)
	}
}
