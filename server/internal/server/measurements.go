// Handles measurement uploads and local storage, including saving failed uploads
// for retry, archiving successful uploads, and storing raw data for debugging.
// Also converts raw MachMo temperature readings into degrees Celsius.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path"
	"sync"
	"time"

	"github.com/jukuly/ss_machmos/server/internal/model"
	"github.com/jukuly/ss_machmos/server/internal/out"
)

// Stores the timestamp supplied when measurements are recorded as unsent.
// This timestamp is not updated after each retry.
type UnsentDataError struct {
	//Reason              string    `json:"reason"`
	LastAttemptedUpload time.Time `json:"last_attempted_upload"`
}

// The HTTP client used for sending measurement uploads to the configured endpoint.
var httpClient = &http.Client{Timeout: 30 * time.Second}

// Tracks unsent upload records in memory for reporting to the client.
// Records are cleared once the unsent_data directory is empty.
var unsentData []UnsentDataError = []UnsentDataError{}

// Only one retry can run at a time, so a file isn't uploaded twice.
var retryLock sync.Mutex

// The leading 0 means these permission values are written in octal.
// Directory execute permission allows traversal into the directory.
const dirPermCode os.FileMode = 0775  // rwxrwxr-x
const filePermCode os.FileMode = 0644 // rw-r--r--

const adcReferenceVolts = 2.048      // 	TI ADS1120 datasheet, internal voltage reference of 2.048 V.
const adcGain = 1                    // 	Gain of 1 selected for the Week 5 conversion per Simon’s recommendation.
const adcCountsPerFullScale = 32768  // 	The ticket’s signed 16-bit ADC conversion uses 2¹⁵ = 32,768 counts per full-scale magnitude.
const fluxAmpsPerMilliTesla = 0.0122 //	TI DRV425 datasheet, nominal sensitivity of 12.2 mA/mT, expressed here as 0.0122 A/mT.
const fluxShuntOhms = 100            // 	TI DRV425EVM User’s Guide, SLOU410B, specifies a 100 Ω shunt at R1 on the evaluation board.
const fluxAmplifierGain = 4          // 	TI DRV425 datasheet, nominal shunt-sense amplifier gain of 4 V/V.

// Returns the directory path for storing application data, creating it if needed.
func dataDir() string {
	// Get the user's cache directory, falling back to the temporary directory
	// if the cache directory cannot be determined.
	userDir, err := os.UserCacheDir()
	if err != nil {
		out.Logger.Println(err.Error())
		out.Logger.Println("defaulting to tmp directory")
		userDir = os.TempDir()
	}

	// Typically ~/.cache/ss_machmos/ on Linux, or /tmp/ss_machmos/ as a fallback.
	dir := path.Join(userDir, "/ss_machmos/")

	// Create the directory and any missing parent directories.
	err = os.MkdirAll(dir, dirPermCode)
	if err != nil {
		out.Logger.Panic(err.Error())
	}
	return dir
}

// Creates the unsent_data directory if needed and returns its path.
// This directory holds measurement files waiting to be uploaded.
func unsentDataDir() string {
	dir := path.Join(dataDir(), "/unsent_data/")
	err := os.MkdirAll(dir, dirPermCode)
	if err != nil {
		out.Logger.Panic(err.Error())
	}
	return dir
}

// Creates the sent_data directory if needed and returns its path.
// This directory holds archived copies of successfully uploaded measurements.
func archivedDataDir() string {
	dir := path.Join(dataDir(), "/sent_data/")
	err := os.MkdirAll(dir, dirPermCode)
	if err != nil {
		out.Logger.Panic(err.Error())
	}
	return dir
}

// Creates the bad_data directory if needed and returns its path.
// This directory holds unsent files that aren't valid JSON, so they stop being retried.
func badDataDir() string {
	dir := path.Join(dataDir(), "/bad_data/")
	err := os.MkdirAll(dir, dirPermCode)
	if err != nil {
		out.Logger.Panic(err.Error())
	}
	return dir
}

// Creates the debug_data directory under the temporary directory if needed
// and returns its path.
func debugDataDir() string {
	dir := path.Join(os.TempDir(), "/ss_machmos/debug_data/")
	err := os.MkdirAll(dir, dirPermCode)
	if err != nil {
		out.Logger.Panic(err.Error())
	}
	return dir
}

// FIXME: this should be the only entry point to gateway uploading. Server
// should NOT handle saving unsent measurements.

// Uploads measurements with the gateway credentials to the configured HTTP endpoint.
// Archives measurements after a successful upload and broadcasts upload or
// authentication status.
// Returns the HTTP response and any JSON decoding, encoding, or HTTP request error.
// Archive errors are logged but are not returned to the caller.
func sendMeasurements(jsonData []byte, gateway *model.Gateway) (*http.Response, error) {
	//gateway.AuthError = false

	// Start the request body with the gateway credentials.
	body := model.RequestBody{
		GatewayId:       gateway.Id,
		GatewayPassword: gateway.Password,
	}

	// Decode the supplied measurement JSON into the request body's Measurements field.
	err := json.Unmarshal(jsonData, &body.Measurements)
	if err != nil {
		return nil, err
	}

	// Encode the complete request body, including credentials and measurements.
	json, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	// Send the JSON request body to the gateway's configured HTTP endpoint.
	resp, err := httpClient.Post(gateway.HTTPEndpoint, "application/json", bytes.NewBuffer([]byte(json)))

	if err != nil {
		return nil, err
	}

	// After a successful upload, archive the measurements and notify the client.
	if resp.StatusCode == http.StatusOK {
		err := archiveMeasurements(jsonData, time.Now())
		if err != nil {
			out.Logger.Println(err.Error())
		}

		// The upload succeeded even if saving the archived copy failed.
		out.Broadcast("UPLOAD-SUCCESS")
	}

	// Notify the client if the endpoint rejects the gateway credentials.
	if resp.StatusCode == http.StatusUnauthorized {
		out.Broadcast("GATEWAY-INVALID")
	}

	return resp, err
}

// Saves the measurement JSON for a later retry, then records the unsent upload
// and notifies the GUI. Uses the supplied timestamp to name the file.
// If the file can't be written (e.g. disk full), returns the error and records nothing.
func saveUnsentMeasurements(data []byte, timestamp time.Time) error {
	retryLock.Lock()
	defer retryLock.Unlock()
	err := os.WriteFile(path.Join(unsentDataDir(), timestamp.String()+".json"), data, filePermCode)

	if err != nil {

		return err
	}

	unsentData = append(unsentData, UnsentDataError{
		//Reason: "",
		LastAttemptedUpload: timestamp,
	})

	// Notify the GUI that measurements could not be uploaded.
	out.Broadcast("UPLOAD-FAILED")

	return nil

}

// Saves an archived copy of the measurements in sent_data,
// using the supplied timestamp to name the JSON file.
func archiveMeasurements(data []byte, timestamp time.Time) error {
	return os.WriteFile(path.Join(archivedDataDir(), timestamp.String()+".json"), data, filePermCode)
}

// Saves a transmission's raw bytes to a binary file for debugging.
// The filename includes the sensor model, data type, and current time.
func saveDebugMeasurements(transmission Transmission) error {
	err := os.WriteFile(path.Join(debugDataDir(), transmission.sensorModel+"_"+transmission.dataType+"_"+time.Now().String()+".bin"), transmission.packets, filePermCode)
	if err != nil {
		out.Logger.Println(err)
	}
	return err
}

// Returns the in-memory records of uploads saved as unsent.
// These records contain timestamps rather than measurement data and are not
// reconstructed from disk here. They are cleared once unsent_data is empty.
func PendingUploads() []UnsentDataError {
	retryLock.Lock()
	defer retryLock.Unlock()
	return unsentData
}

// Attempts to upload measurement files from unsent_data.
// After a successful upload, attempts to move the original file into sent_data.
// Failed uploads remain in unsent_data for future retries.
func sendUnsentMeasurements() {
	retryLock.Lock()
	defer retryLock.Unlock()

	// List the entries in the unsent_data directory.
	files, err := os.ReadDir(unsentDataDir())
	if err != nil {
		out.Logger.Println("Error:", err)
		return
	}

	// Read and attempt to upload each saved measurement file.
	for _, file := range files { // for each file (the _ throws away the index)
		data, err := os.ReadFile(path.Join(unsentDataDir(), file.Name())) // Reads file's contents
		if err != nil {
			out.Logger.Println("Error:", err) // couldn't read it log and go to the next file
			continue
		}

		if !json.Valid(data) {
			oldPath := path.Join(unsentDataDir(), file.Name())
			newPath := path.Join(badDataDir(), file.Name())
			err := os.Rename(oldPath, newPath)

			if err != nil {
				out.Logger.Println("Error:", err)
			} else {
				out.Logger.Println("Invalid JSON, moved to bad_data:", file.Name())
			}
			continue

		}

		resp, err := sendMeasurements(data, Gateway) // try to upload contents.
		if err != nil {
			out.Logger.Println("Error:", err) // upload failed the file stays for retry
			continue
		}

		resp.Body.Close()

		// Upload worked: move the file from unsent_data to sent_data.
		// (sendMeasurements also saves its own archived copy with a new timestamp.)
		if resp.StatusCode == http.StatusOK {
			oldPath := path.Join(unsentDataDir(), file.Name())   // where the file is now, in unsent data
			newPath := path.Join(archivedDataDir(), file.Name()) // where the file should go, in sent data

			err := os.Rename(oldPath, newPath) // move the file, if that fails err holds the reason
			if err != nil {
				out.Logger.Println("Error:", err) // if there is error write it to the log
			}
		}
	}

	remaining, err := os.ReadDir(unsentDataDir())
	if err != nil {
		out.Logger.Println("Error:", err)
		return
	}

	if len(remaining) == 0 {
		unsentData = []UnsentDataError{}
	}
}

// Converts a raw MachMo temperature reading into degrees Celsius.
// First converts the ADC reading into resistance, then applies the appropriate
// temperature conversion equation.
func parseTemperatureData(data int16) (float64, error) {
	// ADC full-scale value and resistance values used in the conversion.
	adc_fs := math.Pow(2, 15) - 1.0
	const r_ref = 1500.0
	const r_0 = 1000.0

	// Convert the raw ADC reading into the temperature sensor's resistance.
	adc_in := float64(data)
	rtd_resistance := adc_in / adc_fs * r_ref

	if rtd_resistance >= 1000 {
		const A = 3.9083e-3
		const B = -5.775e-7

		// Solve the Callendar-Van Dusen equation for resistance at or above 1000 ohms.
		value := math.Pow(A, 2) - 4*B*(1-rtd_resistance/r_0)

		if value < 0 || math.IsNaN(value) {
			return 0, errors.New("negative or impossible square root")
		}
		sqrt := math.Sqrt(value)

		return (-A + sqrt) / (2 * B), nil
	} else {
		// Use a quadratic approximation for resistance below 1000 ohms.
		const A = -0.00061414
		const B = 3.907359803
		const C = 999.9979

		value := math.Pow(B, 2) - 4*A*(C-rtd_resistance)

		if value < 0 || math.IsNaN(value) {
			return 0, errors.New("negative or impossible square root")
		}
		sqrt := math.Sqrt(value)
		return (-B + sqrt) / (2 * A), nil
	}
}

func parseFluxData(raw int16) float64 {
	volts := float64(raw) * adcReferenceVolts / (adcGain * adcCountsPerFullScale)
	millitesla := volts / (fluxAmpsPerMilliTesla * fluxShuntOhms * fluxAmplifierGain)
	return millitesla
}

// Every 5 minutes, retry uploading files left in unsent_data.
func retryUnsentLoop() {
	ticker := time.NewTicker(5 * time.Minute)

	for range ticker.C {
		sendUnsentMeasurements()
	}
}
