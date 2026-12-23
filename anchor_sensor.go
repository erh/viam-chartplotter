package vc

import (
	"context"
	"sync/atomic"

	"github.com/pkg/errors"

	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

// AnchorAlarmModel is a sensor whose Readings are the chartplotter's anchor
// alarm status. It is only for cloud alerts: Viam's conditional data triggers
// work on a sensor's Readings but reject DoCommand data, which is all the
// chartplotter (a generic component) can have captured.
var AnchorAlarmModel = resource.ModelNamespace("erh").WithFamily("viam-chartplotter").WithModel("anchor-alarm")

// currentAnchorAlarm is the running chartplotter's anchor alarm; the sensor is
// a separate resource in the same module process.
var currentAnchorAlarm atomic.Pointer[anchorAlarm]

func init() {
	resource.RegisterComponent(
		sensor.API,
		AnchorAlarmModel,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{
			Constructor: func(
				ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
			) (sensor.Sensor, error) {
				return &anchorSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
}

type anchorSensor struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable
}

func (s *anchorSensor) Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
	a := currentAnchorAlarm.Load()
	if a == nil {
		return nil, errors.New("no chartplotter component is running on this machine part")
	}
	return a.readings(), nil
}
