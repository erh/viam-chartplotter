package osmtiler

import (
	"testing"

	"go.viam.com/test"
)

func TestDedupFeaturesAcrossRegions(t *testing.T) {
	ring := func(id string, run int64, minLon float64) Feature {
		return Feature{ID: id, Run: run, MinLon: minLon, MaxLon: minLon + 1}
	}
	out := dedupFeatures([]Feature{
		{ID: "bahamas:way:1", Name: "old"},
		{ID: "bahamas:way:2"},
		{ID: "bahamas:node:1"},
		{ID: "central-america:way:1", Name: "new", Run: 5},
		{ID: "central-america:way:1", Name: "new", Run: 5},
		// The same ring under another index is one ring; another ring isn't.
		ring("bahamas:rel:7:0", 0, -77),
		ring("central-america:rel:7:0", 5, -70),
		ring("central-america:rel:7:1", 5, -77),
	})
	ids := make([]string, 0, len(out))
	for _, f := range out {
		ids = append(ids, f.ID)
	}
	test.That(t, ids, test.ShouldResemble, []string{
		"central-america:way:1", "bahamas:way:2", "bahamas:node:1",
		"central-america:rel:7:1", "central-america:rel:7:0",
	})
}
