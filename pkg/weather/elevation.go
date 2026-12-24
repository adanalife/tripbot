package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// elevationURL is the Open-Meteo elevation endpoint: free, keyless, and backed
// by a 90 m digital elevation model. A var so tests can point it at an
// httptest server.
var elevationURL = "https://api.open-meteo.com/v1/elevation"

// Elevation returns the ground height above sea level, in meters, at the given
// coordinates.
func (Archive) Elevation(ctx context.Context, lat, lng float64) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	u := fmt.Sprintf("%s?latitude=%.4f&longitude=%.4f", elevationURL, lat, lng)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("open-meteo elevation: status %d", resp.StatusCode)
	}

	var body struct {
		Elevation []float64 `json:"elevation"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	if len(body.Elevation) == 0 {
		return 0, fmt.Errorf("open-meteo elevation: no data for %.4f,%.4f", lat, lng)
	}
	return body.Elevation[0], nil
}
