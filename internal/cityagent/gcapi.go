package cityagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// gcAPI is the client of the gc supervisor API on the loopback interface. It
// reads three routes, none of which touches the city's store:
//
//	GET /health                         the supervisor answers, and its version
//	GET /v0/cities                      the cities the supervisor manages, with
//	                                    the error of a city that does not load
//	GET /v0/city/<name>/health          404 until the city is open, then 200
type gcAPI struct {
	base   string
	client *http.Client
}

func newGCAPI(addr string) *gcAPI {
	return &gcAPI{base: "http://" + addr, client: &http.Client{Timeout: 3 * time.Second}}
}

// cityInfo is the part of a /v0/cities item the agent reads.
type cityInfo struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
	// Error is why the city does not load (a configuration gc refuses, for
	// instance a provider the city.toml does not declare). gc keeps it for as
	// long as it has not managed to start the city. It is free text from gc:
	// the agent bounds it before it publishes any of it.
	Error string `json:"error,omitempty"`
}

func (g *gcAPI) get(ctx context.Context, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, err
}

// Health reports whether the supervisor answers, and the version it reports.
func (g *gcAPI) Health(ctx context.Context) (string, error) {
	code, body, err := g.get(ctx, "/health")
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("supervisor /health answered %d", code)
	}
	var h struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &h); err != nil {
		return "", fmt.Errorf("supervisor /health: not JSON")
	}
	return h.Version, nil
}

// Cities lists the cities the supervisor manages.
func (g *gcAPI) Cities(ctx context.Context) ([]cityInfo, error) {
	code, body, err := g.get(ctx, "/v0/cities")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("supervisor /v0/cities answered %d", code)
	}
	var out struct {
		Items []cityInfo `json:"items"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("supervisor /v0/cities: not JSON")
	}
	return out.Items, nil
}

// CityOpen is true when the city's route answers 200 and false when it
// answers 404 (the city is not open yet). Anything else is an error.
func (g *gcAPI) CityOpen(ctx context.Context, name string) (bool, error) {
	code, _, err := g.get(ctx, "/v0/city/"+url.PathEscape(name)+"/health")
	if err != nil {
		return false, err
	}
	switch code {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("city health answered %d", code)
	}
}
