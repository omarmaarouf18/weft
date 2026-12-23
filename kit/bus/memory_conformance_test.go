package bus_test

import (
	"testing"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/bus/bustest"
)

func TestMemoryConformance(t *testing.T) {
	bustest.Run(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		b := bus.NewMemory()
		return b, b
	})
}

func TestMemoryDrainConformance(t *testing.T) {
	bustest.RunDrain(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		b := bus.NewMemory()
		return b, b
	})
}
