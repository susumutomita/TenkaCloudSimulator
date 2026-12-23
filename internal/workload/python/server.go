package python

import (
	_ "embed"
	"encoding/json"
	"errors"
)

//go:embed run_server.py
var runServer []byte

// Visit is what the one client of a server program does. The sandbox has no
// network: run_server.py hands the program the request where it would accept a
// connection.
type Visit struct {
	// Port is where the program has to listen, on more than the loopback address.
	Port int `json:"port"`
	// Request is the HTTP request that the client sends. A client without one is
	// content when the program accepts connections.
	Request []byte `json:"request,omitempty"`
	// Limit is the most bytes that the program may answer.
	Limit int `json:"limit"`
	// Check, when set, repeats Request until one of its thresholds is reached.
	Check *HealthCheck `json:"check,omitempty"`
}

// HealthCheck decides over a server program: healthy after Healthy answers in a
// row with status 200 within Timeout seconds, unhealthy after Unhealthy others.
type HealthCheck struct {
	Healthy   int `json:"healthy"`
	Unhealthy int `json:"unhealthy"`
	Timeout   int `json:"timeout"`
}

// Served is what came of a visit.
type Served struct {
	// Answer holds the bytes that the program sent for Request without a Check.
	Answer []byte `json:"answer"`
	// Healthy is set when the Check passed or, without a Request, when the
	// program accepts connections.
	Healthy bool `json:"healthy"`
	// Note says why the program gave no answer or is not healthy.
	Note string `json:"note"`
}

// Serve returns the run of a program that serves v. The caller adds the
// environment and the limits, and reads the result with ReadServed.
func (p Program) Serve(v Visit) (Invocation, error) {
	event, err := json.Marshal(struct {
		Visit
		Argv []string `json:"argv"`
	}{v, p.Argv})
	if err != nil {
		return Invocation{}, err
	}
	return p.invocation("run_server.visit", event, programFile{"run_server.py", runServer})
}

// ReadServed reads the result of a run that Serve described.
func ReadServed(r Result) (Served, error) {
	var served Served
	if r.FunctionError || json.Unmarshal(r.Payload, &served) != nil {
		return served, errors.New("the program damaged the interpreter that ran it")
	}
	return served, nil
}
