package server

import (
	"testing"

	"github.com/jukuly/ss_machmos/server/internal/model"
)

// TestSavePacketShortHeader checks that a header shorter than 8 bytes
// is rejected instead of crashing the gateway.
func TestSavePacketShortHeader(t *testing.T) {
	mac := [6]byte{1, 2, 3, 4, 5, 6}
	_, ok := savePacket([]byte{1, 2, 3}, mac, "vibration")

	if ok {
		t.Error("expected a 3-byte header to be rejected")
	}
}

// TestSavePacketUnknownSensor checks that a header from a sensor that
// isn't paired is rejected instead of crashing the gateway.
func TestSavePacketUnknownSensor(t *testing.T) {
	old := model.Sensors
	model.Sensors = nil // no paired sensors
	t.Cleanup(func() { model.Sensors = old })

	mac := [6]byte{9, 9, 9, 9, 9, 9}
	_, ok := savePacket(make([]byte, 8), mac, "vibration")

	if ok {
		t.Error("expected a header from an unknown sensor to be rejected")
	}
}
