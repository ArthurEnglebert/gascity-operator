// Package agentstate holds the document the city agent serves on /state and
// the operator reads. It is shared so that both sides agree on one shape.
//
// The document carries names, booleans, counters, a version and one message
// that the agent composed itself. It never carries the output of a command (a
// git error can quote a URL with a token) or the body of a gc response. The two
// outside texts in the message are the reason gc gives for a city it cannot open
// (the "error" of that city on /v0/cities) and the last useful line of a failed
// gc register: the agent puts each on one line, removes the credentials of any
// URL and cuts it to a few hundred characters.
package agentstate

import "time"

// Phases the agent reports.
const (
	// PhaseInitializing: identities are being set and the Dolt server is awaited.
	PhaseInitializing = "Initializing"
	// PhaseSeeding: the city directory is being created.
	PhaseSeeding = "Seeding"
	// PhaseStarting: gc supervisor run is up or starting, the city is not open yet.
	PhaseStarting = "Starting"
	// PhaseOpen: the supervisor routes the city.
	PhaseOpen = "Open"
)

// Where a LastError comes from: the step of the agent that set it.
const (
	ErrorSourceStore    = "store"    // waiting for the Dolt server
	ErrorSourceIdentity = "identity" // setting the git and Dolt identities
	ErrorSourceSeed     = "seed"     // creating the city directory
	ErrorSourceRegister = "register" // gc register
	ErrorSourceGC       = "gc"       // gc supervisor run could not start, or exited
	ErrorSourceCity     = "city"     // gc lists the city but cannot open it
	ErrorSourceForeign  = "foreign"  // another gc supervisor run holds the place
)

// State is the document served on /state.
type State struct {
	// Phase is one of the Phase constants.
	Phase string `json:"phase"`
	// GCVersion is the version gc reports on its /health route; empty until read.
	GCVersion string `json:"gcVersion,omitempty"`
	// Seeded is true once the city directory exists and the marker is written.
	Seeded bool `json:"seeded"`
	// Registered is true when the supervisor lists the city on /v0/cities.
	Registered bool `json:"registered"`
	// SupervisorRunning is true when the gc supervisor process is alive.
	SupervisorRunning bool `json:"supervisorRunning"`
	// SupervisorRestarts counts how many times the agent started gc again after
	// it exited. A start that fails only because another gc supervisor run holds
	// the place is not a restart.
	SupervisorRestarts int32 `json:"supervisorRestarts"`
	// SupervisorPID is the PID of the gc supervisor run the agent started and
	// waits for, 0 when none runs. It tells that child from any other gc
	// supervisor run of the Pod, which the agent stops.
	SupervisorPID int32 `json:"supervisorPid,omitempty"`
	// CityOpen is true when the city's route answers 200.
	CityOpen bool `json:"cityOpen"`
	// LastError is the last error, in words the agent composed (and, for a city
	// that does not open, a bounded excerpt of the reason gc gives).
	LastError string `json:"lastError,omitempty"`
	// LastErrorSource is the step that LastError comes from (one of the
	// ErrorSource constants); empty when there is no error, or from an agent
	// that does not say.
	LastErrorSource string `json:"lastErrorSource,omitempty"`
	// UpdatedAt is when the agent last refreshed the document.
	UpdatedAt time.Time `json:"updatedAt"`
}
