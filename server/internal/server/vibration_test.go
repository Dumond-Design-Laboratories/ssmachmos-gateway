package server

import "testing"

func TestHandleVibrationData_InvalidPayload(t *testing.T) {
	transmitData := Transmission{
		dataType: "vibration",
		packets:  []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}, // Invalid length (not a multiple of 6)
	}

	measurements, err := handleVibrationData(transmitData)
	if err == nil {
		t.Fatal("Expected an error, but got nil")
	}
	if len(measurements) != 0 {
		t.Error("Expected 0 measurements, but got:", len(measurements))
	}
}
