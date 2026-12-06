package server

import (
	"bytes"
	"encoding/binary"
	"sync"
	"testing"

	"github.com/jukuly/ss_machmos/server/internal/model"
)

// TestSavePacket_ConcurrentSensors checks that packets from two sensors can
// be assembled concurrently without mixing data or leaving pending entries.
func TestSavePacket_ConcurrentSensors(t *testing.T) {
	type sensorCase struct {
		mac       [6]byte
		model     string
		frequency uint32
		payload   []byte
	}

	sensors := []sensorCase{
		{[6]byte{0xA1, 0, 0, 0, 0, 1}, "machmo", 1000, bytes.Repeat([]byte{0x11, 0x22}, 60)},
		{[6]byte{0xB2, 0, 0, 0, 0, 2}, "machmomini", 2000, bytes.Repeat([]byte{0x33, 0x44}, 90)},
	}

	// Register both sensors before starting the concurrent packet handlers.
	oldSensors := model.Sensors
	model.Sensors = []model.Sensor{
		{Mac: sensors[0].mac, Name: "fake-a", Model: sensors[0].model},
		{Mac: sensors[1].mac, Name: "fake-b", Model: sensors[1].model},
	}
	t.Cleanup(func() {
		model.Sensors = oldSensors
		transmissionMutex.Lock()
		defer transmissionMutex.Unlock()
		for _, sensor := range sensors {
			delete(transmissions, sensor.mac)
		}
	})

	var workers sync.WaitGroup
	start := make(chan struct{})
	headersReady := make(chan struct{}, len(sensors))
	startData := make(chan struct{})

	for _, sensor := range sensors {
		workers.Add(1)
		go func(sensor sensorCase) {
			defer workers.Done()
			<-start

			header := make([]byte, 8)
			binary.LittleEndian.PutUint32(header[0:4], uint32(len(sensor.payload)))
			binary.LittleEndian.PutUint32(header[4:8], sensor.frequency)

			if _, ok := savePacket(header, sensor.mac, "vibration"); ok {
				t.Errorf("sensor %v: header alone completed the transmission", sensor.mac)
			}

			// Both headers must be processed before either sensor sends data.
			headersReady <- struct{}{}
			<-startData

			const chunkSize = 6
			for offset := 0; offset < len(sensor.payload); offset += chunkSize {
				end := offset + chunkSize
				got, ok := savePacket(sensor.payload[offset:end], sensor.mac, "vibration")
				if end != len(sensor.payload) {
					if ok {
						t.Errorf("sensor %v: completed early after %d bytes", sensor.mac, end)
					}
					continue
				}

				if !ok {
					t.Errorf("sensor %v: final packet did not complete transmission", sensor.mac)
					return
				}
				if !bytes.Equal(got.packets, sensor.payload) {
					t.Errorf("sensor %v: assembled payload differs from expected data", sensor.mac)
				}
				if got.macAddress != sensor.mac || got.sensorModel != sensor.model || got.dataType != "vibration" {
					t.Errorf("sensor %v: incorrect transmission identity or measurement type", sensor.mac)
				}
				if got.samplingFrequency != sensor.frequency || got.totalLength != uint32(len(sensor.payload)) || got.currentLength != len(sensor.payload) {
					t.Errorf("sensor %v: incorrect transmission frequency or length", sensor.mac)
				}
			}
		}(sensor)
	}

	// Release both goroutines to send headers, then release them to send data.
	close(start)
	for range sensors {
		<-headersReady
	}
	close(startData)
	workers.Wait()

	// Completed transmissions must be removed from the shared map.
	transmissionMutex.RLock()
	defer transmissionMutex.RUnlock()
	for _, sensor := range sensors {
		if _, exists := transmissions[sensor.mac]; exists {
			t.Errorf("sensor %v: completed transmission remains in the map", sensor.mac)
		}
	}
}
