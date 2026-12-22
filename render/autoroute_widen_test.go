package render

import (
	"errors"
	"testing"

	"go.viam.com/test"
)

// planWidening plans the way AutoRouteVia does: the default box first, then
// wider. It reports how many boxes were searched.
func planWidening(feats []*mongoFeature, from, to RoutePoint, opts AutoRouteOptions) (*AutoRouteResult, int, error) {
	points := []RoutePoint{from, to}
	tries := 0
	plan := func(padM float64) (*AutoRouteResult, error) {
		tries++
		return planRouteVia(feats, pointsBBox(points, padM), points, opts)
	}
	res, err := plan(sectionPadM(points, 0))
	if err != nil {
		res, err = widenCorridor(points, opts, err, plan)
	}
	return res, tries, err
}

var (
	southShore = RoutePoint{Lat: 40.98, Lng: -71.45}
	northShore = RoutePoint{Lat: 41.02, Lng: -71.45}
)

// Two points on opposite shores of an island far longer than the hop between
// them, as Charlotte Amalie and Magens Bay are on St Thomas.
func TestAutoRouteGoesRoundALongIsland(t *testing.T) {
	feats := []*mongoFeature{
		deepEverywhere(10),
		areaFeature("island", "LNDARE", 20000, nil, ring(-71.55, 40.99, -71.35, 41.01)),
	}
	res, tries, err := planWidening(feats, southShore, northShore, testOptions(2))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, tries, test.ShouldBeGreaterThan, 1)
	test.That(t, res.DistanceMeters, test.ShouldBeGreaterThan, 3*res.DirectMeters)
	test.That(t, res.Waypoints[0], test.ShouldResemble, southShore)
	test.That(t, res.Waypoints[len(res.Waypoints)-1], test.ShouldResemble, northShore)
}

// A destination in a pond has no way in however wide the search, so there is
// nothing to gain from looking further.
func TestAutoRouteDoesNotWidenForEnclosedWater(t *testing.T) {
	feats := []*mongoFeature{
		deepEverywhere(10),
		areaFeature("n", "LNDARE", 20000, nil, ring(-71.47, 41.03, -71.43, 41.035)),
		areaFeature("s", "LNDARE", 20000, nil, ring(-71.47, 41.005, -71.43, 41.01)),
		areaFeature("w", "LNDARE", 20000, nil, ring(-71.47, 41.005, -71.465, 41.035)),
		areaFeature("e", "LNDARE", 20000, nil, ring(-71.435, 41.005, -71.43, 41.035)),
	}
	_, tries, err := planWidening(feats, southShore, northShore, testOptions(2))
	test.That(t, errors.Is(err, ErrNoRoute), test.ShouldBeTrue)
	test.That(t, tries, test.ShouldEqual, 1)
}

// Land across everything: give up once the grid is too coarse to be useful, and
// say how far it looked.
func TestAutoRouteWideningStops(t *testing.T) {
	feats := []*mongoFeature{
		depare("sea", 80000, 10, ring(-75, 39, -68, 43)),
		areaFeature("wall", "LNDARE", 20000, nil, ring(-75, 40.99, -68, 41.01)),
	}
	opts := testOptions(2)
	opts.MaxCellM = 120
	_, tries, err := planWidening(feats, southShore, northShore, opts)
	test.That(t, errors.Is(err, ErrNoRoute), test.ShouldBeTrue)
	test.That(t, tries, test.ShouldBeGreaterThan, 1)
	test.That(t, err.Error(), test.ShouldContainSubstring, "either side")
}
