package pwmfan

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"

	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	viam_utils "go.viam.com/utils"

	"github.com/rinzlerlabs/viam-sbc-hwmonitor/internal/sensors"
	"github.com/rinzlerlabs/viam-sbc-hwmonitor/utils"
)

var (
	Model       = resource.NewModel(utils.Namespace, "hwmonitor", "pwm_fan")
	API         = sensor.API
	PrettyName  = "SBC PWM Fan Speed Controller"
	Description = "A module to control the speed of a PWM fan connected to the SBC based on a temperature table"
	Version     = utils.Version
)

var (
	ErrNilCPUTemperature = errors.New("CPU temperature is nil")
)

type Config struct {
	resource.Named
	mu               sync.RWMutex
	logger           logging.Logger
	cancelCtx        context.Context
	cancelFunc       func()
	fan              *fan
	temperatureTable map[float64]float64
	temps            []float64
	temperatureFunc  func(ctx context.Context) (*sensors.SystemTemperatures, error)
	worker           *viam_utils.StoppableWorkers
}

func init() {
	resource.RegisterComponent(
		API,
		Model,
		resource.Registration[sensor.Sensor, *CloudConfig]{Constructor: NewSensor})
}

func NewSensor(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (sensor.Sensor, error) {
	logger.Infof("Starting %s %s", PrettyName, Version)
	cancelCtx, cancelFunc := context.WithCancel(context.Background())

	b := Config{
		Named:      conf.ResourceName().AsNamed(),
		logger:     logger,
		cancelCtx:  cancelCtx,
		cancelFunc: cancelFunc,
		mu:         sync.RWMutex{},
	}

	if err := b.Reconfigure(ctx, deps, conf); err != nil {
		return nil, err
	}
	return &b, nil
}

func (c *Config) Reconfigure(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logger.Infof("Reconfiguring %s", PrettyName)
	if c.worker != nil {
		c.logger.Debug("Stopping background worker")
		c.worker.Stop()
		c.logger.Debugf("Background worker stopped")
	}

	newConf, err := resource.NativeConfig[*CloudConfig](conf)
	if err != nil {
		return err
	}

	// In case the module has changed name
	c.Named = conf.ResourceName().AsNamed()
	fan, err := newFan(deps, newConf.BoardName, newConf.FanPin, newConf.UseInternalFan)
	if err != nil {
		return err
	}
	// Release the previous fan, so a changed fan_pin does not leave the old pin's PWM running.
	// If the pin is unchanged, the worker started below sets the speed again right away.
	if c.fan != nil {
		if err := c.fan.Close(ctx); err != nil {
			c.logger.Warnf("Error releasing previous fan: %s", err)
		}
	}
	c.fan = fan

	tempTable := make(map[float64]float64)
	temps := make([]float64, 0, len(newConf.TemperatureTable))
	for ts, speed := range newConf.TemperatureTable {
		temp, err := strconv.ParseFloat(ts, 64)
		if err != nil {
			c.logger.Errorf("Error parsing temperature: %s", err)
			return err
		}
		if speed > 1 {
			speed = speed / float64(100)
		}
		tempTable[temp] = speed
		temps = append(temps, temp)
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(temps)))

	c.temps = temps
	c.temperatureTable = tempTable
	tempFunc, err := GetTemperatureFunc(ctx)
	if err != nil {
		return err
	}
	c.temperatureFunc = tempFunc
	c.worker = viam_utils.NewBackgroundStoppableWorkers(c.startUpdating)

	return nil
}

func (c *Config) Readings(ctx context.Context, extra map[string]any) (map[string]any, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	temperatures, err := c.temperatureFunc(ctx)
	if err != nil {
		c.logger.Errorf("Error getting board temperatures: %s", err)
		return nil, err
	}

	if temperatures.CPU == nil {
		c.logger.Errorf("Error getting CPU temperature")
		return nil, ErrNilCPUTemperature
	}
	currentTemp := *temperatures.CPU

	fan_speed, err := c.fan.GetSpeed(ctx)
	if err != nil {
		c.logger.Errorf("Error getting fan speed: %s", err)
		return nil, err
	}

	return map[string]any{
		"temperature":   currentTemp,
		"fan_speed_pct": fan_speed * 100,
	}, nil
}

func (c *Config) Close(ctx context.Context) error {
	c.logger.Infof("Shutting down %s", PrettyName)
	c.mu.Lock()
	defer c.mu.Unlock()
	// Stop the worker before releasing the fan, so it cannot set the speed again afterwards.
	if c.worker != nil {
		c.logger.Debugf("Notifying monitor to shut down")
		c.worker.Stop()
		c.logger.Info("Monitor shut down")
	}
	if c.fan != nil {
		if err := c.fan.Close(ctx); err != nil {
			c.logger.Errorf("Error releasing fan: %s", err)
			return err
		}
	}
	return nil
}

func (c *Config) Ready(ctx context.Context, extra map[string]any) (bool, error) {
	return false, nil
}

func (c *Config) startUpdating(ctx context.Context) {
	seepTime := 100 * time.Millisecond
	// Only send SetPWM when the desired speed changes; the temperature table is a step
	// function, so most iterations would otherwise send the same value to the board again.
	lastSpeed := -1.0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(seepTime):
			temperatures, err := c.temperatureFunc(ctx)
			if err != nil {
				c.logger.Errorf("Error getting SoC temperature: %s", err)
				break
			}
			if temperatures.CPU == nil {
				c.logger.Errorf("Error getting CPU temperature")
				break
			}
			currentTemp := *temperatures.CPU
			var desiredSpeed float64
			for _, targetTemp := range c.temps {
				if currentTemp >= targetTemp {
					desiredSpeed = c.temperatureTable[targetTemp]
					break
				}
			}

			if desiredSpeed == lastSpeed {
				break
			}
			c.logger.Debugf("Current temperature: %f, desired speed: %f", currentTemp, desiredSpeed)
			err = c.fan.SetSpeed(ctx, desiredSpeed)
			if err != nil {
				c.logger.Errorf("Error setting fan speed: %s", err)
				break
			}
			lastSpeed = desiredSpeed
		}
	}
}
