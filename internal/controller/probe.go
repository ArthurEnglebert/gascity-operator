package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// StoreProber opens a bare TCP connection to the Dolt Service. It never logs
// in and never restarts anything: the answer only feeds a condition.
type StoreProber interface {
	Probe(ctx context.Context, host string, port int) error
}

// AgentStateReader reads /state from the city agent of a City.
type AgentStateReader interface {
	Read(ctx context.Context, city *gascityv1alpha1.City) (*agentstate.State, error)
}

// TCPProber is the real StoreProber.
type TCPProber struct{ Timeout time.Duration }

// Probe dials host:port and closes the connection.
func (p TCPProber) Probe(ctx context.Context, host string, port int) error {
	d := net.Dialer{Timeout: orDefault(p.Timeout, 2*time.Second)}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		return err
	}
	return c.Close()
}

// HTTPAgentReader is the real AgentStateReader. It reads
// http://<city>-0.<city>.<ns>.svc:8080/state through the headless Service of
// the StatefulSet, which publishes the address of a Pod that is not ready: the
// operator needs no right on Pods for this. Outside the cluster the name does
// not resolve and the read fails; the status then says Unknown.
type HTTPAgentReader struct {
	Client *http.Client
	// URLFor overrides the address; used by tests.
	URLFor func(city *gascityv1alpha1.City) string
}

const maxStateBytes = 64 << 10

// Read fetches and decodes /state.
func (r HTTPAgentReader) Read(ctx context.Context, city *gascityv1alpha1.City) (*agentstate.State, error) {
	url := fmt.Sprintf("http://%s-0.%s.%s.svc:%d/state", city.Name, city.Name, city.Namespace, AgentPort)
	if r.URLFor != nil {
		url = r.URLFor(city)
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the city agent answered %d", resp.StatusCode)
	}
	var st agentstate.State
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxStateBytes)).Decode(&st); err != nil {
		return nil, fmt.Errorf("the city agent's state is not readable")
	}
	return &st, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}
