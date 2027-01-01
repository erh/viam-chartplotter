package vc

import (
	"testing"

	"go.viam.com/test"
)

func TestDataSyncConfigChartDirs(t *testing.T) {
	cfg := &DataSyncConfig{MongoURI: "mongodb://localhost", ChartDirs: []string{"/home/me/maps"}}
	_, _, err := cfg.Validate("p")
	test.That(t, err, test.ShouldBeNil)

	// A module's working directory isn't the user's, so a relative path would
	// quietly search the wrong place.
	cfg.ChartDirs = append(cfg.ChartDirs, "maps")
	_, _, err = cfg.Validate("p")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `"maps"`)
}

func TestDataSyncConfigOSMRegions(t *testing.T) {
	cfg := &DataSyncConfig{MongoURI: "mongodb://localhost", OSMRegions: []string{"central-america", "us/florida"}}
	_, _, err := cfg.Validate("p")
	test.That(t, err, test.ShouldBeNil)

	cfg.OSMRegions = append(cfg.OSMRegions, " ")
	_, _, err = cfg.Validate("p")
	test.That(t, err, test.ShouldNotBeNil)
}
