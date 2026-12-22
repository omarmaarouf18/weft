package geo

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultRoutesTimeout caps one Routes API call so a booking can never
	// wait on Google longer than this before falling back to an estimate.
	DefaultRoutesTimeout = 2 * time.Second

	// routesFieldMask asks Google for only the two fields pricing and the
	// customer/courier display need. No polyline, legs, or steps: smaller
	// response, lower SKU tier, and nothing extra to retain.
	routesFieldMask = "routes.distanceMeters,routes.duration"
)

// Route is the driving distance and duration returned by Routes API.
type Route struct {
	DistanceMeters  int
	DurationSeconds int
}

// DistanceKM returns the route distance in kilometres.
func (r Route) DistanceKM() float64 {
	return float64(r.DistanceMeters) / 1000
}

// DurationMinutes returns the route duration rounded up to whole minutes so
// a non-zero trip never displays as "0 min".
func (r Route) DurationMinutes() int {
	if r.DurationSeconds <= 0 {
		return 0
	}
	return int(math.Ceil(float64(r.DurationSeconds) / 60))
}

// ComputeRoute asks Google Routes API for the traffic-unaware driving
// distance and duration between two coordinates. The call is capped by the
// configured Routes timeout (2 s by default) and is never cached, per the
// Google Maps Platform Terms of Service.
func (c *Client) ComputeRoute(ctx context.Context, fromLat, fromLng, toLat, toLng float64) (Route, error) {
	if !c.Available() {
		return Route{}, ErrUnavailable
	}
	if !validCoordinate(fromLat, fromLng) || !validCoordinate(toLat, toLng) {
		return Route{}, fmt.Errorf("%w: invalid coordinates", ErrUpstreamError)
	}

	timeout := c.routesTimeout
	if timeout <= 0 {
		timeout = DefaultRoutesTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type latLng struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
	}
	type waypoint struct {
		Location struct {
			LatLng latLng `json:"latLng"`
		} `json:"location"`
	}

	reqBody := struct {
		Origin            waypoint `json:"origin"`
		Destination       waypoint `json:"destination"`
		TravelMode        string   `json:"travelMode"`
		RoutingPreference string   `json:"routingPreference"`
	}{
		TravelMode:        "DRIVE",
		RoutingPreference: "TRAFFIC_UNAWARE",
	}
	reqBody.Origin.Location.LatLng = latLng{Latitude: fromLat, Longitude: fromLng}
	reqBody.Destination.Location.LatLng = latLng{Latitude: toLat, Longitude: toLng}

	headers := map[string]string{
		"Content-Type":     "application/json",
		"X-Goog-Api-Key":   c.apiKey,
		"X-Goog-FieldMask": routesFieldMask,
	}

	var resp struct {
		Routes []struct {
			DistanceMeters *int   `json:"distanceMeters"`
			Duration       string `json:"duration"`
		} `json:"routes"`
	}

	endpoint := c.routesBaseURL + "/directions/v2:computeRoutes"
	if err := c.doJSON(reqCtx, http.MethodPost, endpoint, headers, reqBody, &resp); err != nil {
		return Route{}, err
	}
	if len(resp.Routes) == 0 {
		return Route{}, fmt.Errorf("%w: no route", ErrUpstreamError)
	}
	first := resp.Routes[0]
	if first.DistanceMeters == nil || *first.DistanceMeters < 0 {
		return Route{}, fmt.Errorf("%w: invalid route distance", ErrUpstreamError)
	}
	seconds, err := parseRouteDuration(first.Duration)
	if err != nil {
		return Route{}, fmt.Errorf("%w: invalid route duration", ErrUpstreamError)
	}
	return Route{
		DistanceMeters:  *first.DistanceMeters,
		DurationSeconds: seconds,
	}, nil
}

// parseRouteDuration parses the Routes API duration format, e.g. "1234s".
func parseRouteDuration(s string) (int, error) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, "s") {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	raw := strings.TrimSuffix(trimmed, "s")
	if raw == "" {
		return 0, fmt.Errorf("empty duration")
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return int(math.Round(seconds)), nil
}

func validCoordinate(lat, lng float64) bool {
	return !math.IsNaN(lat) && !math.IsInf(lat, 0) &&
		!math.IsNaN(lng) && !math.IsInf(lng, 0) &&
		lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180
}
