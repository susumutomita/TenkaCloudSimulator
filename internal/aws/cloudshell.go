package aws

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

const (
	// AWS stops an environment after 20 to 30 minutes without input.
	// https://docs.aws.amazon.com/cloudshell/latest/userguide/limits.html
	cloudShellIdleTime = 20 * time.Minute
	// How long a start may take. It is about a minute where the machine is emulated.
	cloudShellStartTime = 5 * time.Minute
	cloudShellStopTime  = 30 * time.Second
	cloudShellRetryTime = 5 * time.Second
	cloudShellOpenTime  = 15 * time.Second
	// The person may come back at once, for example after a page reload. After this
	// time somebody else may have the machine.
	cloudShellReturnTime = 10 * time.Second
)

// The states of an environment. AWS has the same names, but no state for a start
// that failed: it shows an error on the page.
const (
	CloudShellCreating   = "CREATING"
	CloudShellRunning    = "RUNNING"
	CloudShellSuspending = "SUSPENDING"
	CloudShellSuspended  = "SUSPENDED"
	CloudShellFailed     = "FAILED"
)

var (
	// ErrCloudShellBusy refuses a second person while the machine is in use.
	ErrCloudShellBusy = errors.New("CloudShell is open with another role or in another region")
	// ErrCloudShellNotRunning refuses a terminal of an environment that is not up.
	ErrCloudShellNotRunning = errors.New("CloudShell is not running")
	// ErrCloudShellVisit refuses everybody but a participant in the console.
	ErrCloudShellVisit = errors.New("a console sign-in of a participant is required")
)

// CloudShellDenied says which action the role lacks.
type CloudShellDenied string

func (e CloudShellDenied) Error() string { return string(e) }

// CloudShellMachines starts the machine of an environment.
type CloudShellMachines interface {
	// LaunchShell returns once the machine is ready for a terminal. A machine that
	// comes with an error is still to be stopped.
	LaunchShell(ctx context.Context, region string, role MetadataRole) (CloudShellMachine, error)
}

type CloudShellMachine interface {
	// Open starts a shell. The machine has one at a time.
	Open(ctx context.Context, rows, cols uint16) (*guestsession.Driver, error)
	// Ended is closed when the machine has lost its network or its process.
	Ended() <-chan struct{}
	// Stop returns nil when no process, connection or file of the machine is left. It
	// can be repeated after an error.
	Stop(ctx context.Context) error
}

// CloudShell is AWS CloudShell: a shell in the browser with an AWS CLI that is
// signed in as the person who opened it. AWS publishes no API of it, so what the
// page calls is of this simulator only.
//
// A simulator belongs to one team and has one machine for it. Everybody who opens it
// with the same role session shares the machine and the terminal. The machine keeps
// nothing when it stops; AWS keeps 1 GB of the home directory.
type CloudShell struct {
	machines CloudShellMachines
	lifetime context.Context
	idle     time.Duration
	retry    time.Duration // after a stop that failed
	now      func() time.Time

	mu     sync.Mutex
	env    *cloudShellEnvironment
	closed bool
}

// NewCloudShell keeps machines up to the end of lifetime.
func NewCloudShell(lifetime context.Context, machines CloudShellMachines) *CloudShell {
	return &CloudShell{machines: machines, lifetime: lifetime, idle: cloudShellIdleTime, retry: cloudShellRetryTime, now: time.Now}
}

// CloudShellStatus is what the page shows.
type CloudShellStatus struct {
	EnvironmentID string `json:"EnvironmentId"`
	Region        string
	Status        string
	Reason        string `json:",omitempty"` // Why it stopped: idle, requested, ended or failed.
	SignedIn      bool   // Whether the AWS CLI in it has credentials.
}

type cloudShellVisitKey struct{}

// cloudShellVisit is a console sign-in of a participant. It ends with alive, and
// with the role session that it came from.
type cloudShellVisit struct {
	caller ssmSessionCaller
	region string
	alive  context.Context
}

// CloudShellBinding lets a console sign-in of a participant use CloudShell. The
// returned function marks a request of the browser; alive ends with the sign-in.
func (a *STSAuthority) CloudShellBinding(r *http.Request, region string) (func(r *http.Request, alive context.Context) *http.Request, error) {
	caller, err := bindSSMSessionCaller(r)
	if err != nil || caller.authority != a || region == "" {
		return nil, ErrCloudShellVisit
	}
	return func(r *http.Request, alive context.Context) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), cloudShellVisitKey{}, cloudShellVisit{caller, region, alive}))
	}, nil
}

func cloudShellVisitFrom(ctx context.Context) (cloudShellVisit, error) {
	visit, ok := ctx.Value(cloudShellVisitKey{}).(cloudShellVisit)
	if !ok || visit.caller.authority == nil || visit.alive == nil {
		return visit, ErrCloudShellVisit
	}
	return visit, nil
}

// environment is the ID of the environment that the visitor has in the region. It
// stays the same after a stop, as in AWS.
func (v cloudShellVisit) environment() string {
	h := sha256.Sum256([]byte(v.caller.identity.ARN + "\x00" + v.caller.identity.UserID + "\x00" + v.region))
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// authorize asks the policy that the role has now.
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_awscloudshell.html
func (v cloudShellVisit) authorize(ctx context.Context, actions ...string) error {
	if v.alive.Err() != nil {
		return ErrCloudShellVisit
	}
	policy, err := v.caller.snapshot(ctx)
	if err != nil {
		return err
	}
	values := withCaller(context.WithValue(ctx, sdkIdentityContextKey{}, v.caller.identity), core.PolicyContext{})
	for _, action := range actions {
		resource := "arn:aws:cloudshell:" + v.region + ":000000000000:environment/" + v.environment()
		if action == "cloudshell:CreateEnvironment" {
			resource = "*"
		}
		if core.EvaluateKnown(policy, action, resource, values) != "allowed" {
			return CloudShellDenied("User: " + v.caller.identity.ARN + " is not authorized to perform: " + action + " on resource: " + resource)
		}
	}
	return nil
}

type cloudShellEnvironment struct {
	id, region string
	ctx        context.Context // of the machine
	cancel     context.CancelFunc
	done       chan struct{} // closed when nothing of the machine is left
	opening    sync.Mutex    // held while a shell starts

	// The mutex of CloudShell guards the rest.
	mu       *sync.Mutex
	status   string
	reason   string
	used     time.Time // the last input, or when a terminal was opened or closed
	machine  CloudShellMachine
	terminal *cloudShellTerminal
	grants   []*cloudShellGrant // the newest last
}

// gone reports that the environment has no machine. The caller holds mu.
func (e *cloudShellEnvironment) gone() bool {
	return e == nil || e.status == CloudShellSuspended || e.status == CloudShellFailed
}

// Open starts the environment of the visitor, or signs the visitor in to the one that
// runs. A machine that belongs to somebody else and is not in use is stopped first;
// the answer is then SUSPENDING, and the page asks again.
func (s *CloudShell) Open(ctx context.Context) (CloudShellStatus, error) {
	visit, err := cloudShellVisitFrom(ctx)
	if err != nil {
		return CloudShellStatus{}, err
	}
	if err = visit.authorize(ctx, "cloudshell:CreateEnvironment", "cloudshell:GetEnvironmentStatus", "cloudshell:StartEnvironment", "cloudshell:CreateSession"); err != nil {
		return CloudShellStatus{}, err
	}
	s.mu.Lock()
	if s.closed || s.lifetime.Err() != nil {
		s.mu.Unlock()
		return CloudShellStatus{}, ErrCloudShellNotRunning
	}
	switch e := s.env; {
	case e.gone():
		s.start(visit)
	case e.id == visit.environment():
		e.sign(visit)
	case e.status != CloudShellSuspending && e.inUse(s.now()):
		s.mu.Unlock()
		return CloudShellStatus{}, ErrCloudShellBusy
	default:
		e.stop("requested")
		s.mu.Unlock()
		status := s.status(ctx, visit)
		status.Status = CloudShellSuspending
		return status, nil
	}
	s.mu.Unlock()
	return s.status(ctx, visit), nil
}

// start makes a new environment for the visitor. The caller holds s.mu.
func (s *CloudShell) start(visit cloudShellVisit) {
	// A session of CloudShell ends after 12 hours, which is also the most that the
	// channel of the terminal takes.
	ctx, cancel := context.WithTimeout(s.lifetime, guestsession.MaxLifetime-time.Minute)
	e := &cloudShellEnvironment{id: visit.environment(), region: visit.region, ctx: ctx, cancel: cancel, done: make(chan struct{}), mu: &s.mu, status: CloudShellCreating, used: s.now()}
	e.sign(visit)
	s.env = e
	go s.run(e)
}

// run is the life of one machine, from its launch until nothing of it is left.
func (s *CloudShell) run(e *cloudShellEnvironment) {
	defer close(e.done)
	launch, cancel := context.WithTimeout(e.ctx, cloudShellStartTime)
	machine, err := s.machines.LaunchShell(launch, e.region, e)
	cancel()
	outcome := CloudShellSuspended
	if err == nil {
		s.mu.Lock()
		e.machine = machine
		if e.status == CloudShellCreating {
			e.status, e.used = CloudShellRunning, s.now()
		}
		s.mu.Unlock()
		s.watch(e)
	} else if e.ctx.Err() == nil {
		slog.Error("CloudShell did not start", "environment", e.id, "error", err)
		outcome = CloudShellFailed
	}
	s.mu.Lock()
	reason := "ended" // Its time or that of the simulator is over, or the machine failed.
	if outcome == CloudShellFailed {
		reason = "failed"
	}
	e.stop(reason)
	s.mu.Unlock()
	for machine != nil {
		ctx, cancel := context.WithTimeout(context.Background(), cloudShellStopTime)
		err := machine.Stop(ctx)
		cancel()
		if err == nil {
			break
		}
		// Another machine starts only when this one is gone.
		slog.Error("CloudShell did not stop", "environment", e.id, "error", err)
		select {
		case <-time.After(s.retry):
		case <-s.lifetime.Done():
			return
		}
	}
	s.mu.Lock()
	e.status, e.machine, e.terminal = outcome, nil, nil
	s.mu.Unlock()
}

// watch returns when the machine is to be stopped.
func (s *CloudShell) watch(e *cloudShellEnvironment) {
	for {
		s.mu.Lock()
		rest := e.used.Add(s.idle).Sub(s.now())
		if rest <= 0 {
			e.stop("idle")
		}
		s.mu.Unlock()
		select {
		case <-e.ctx.Done():
			return
		case <-e.machine.Ended():
			return
		case <-time.After(rest):
		}
	}
}

// stop ends the credentials and the terminal at once. The machine follows. The first
// reason stays. The caller holds mu.
func (e *cloudShellEnvironment) stop(reason string) {
	if e.reason != "" {
		return
	}
	e.reason, e.status, e.grants = reason, CloudShellSuspending, nil
	e.cancel()
}

// inUse reports that somebody works with the machine. The caller holds mu.
func (e *cloudShellEnvironment) inUse(now time.Time) bool {
	if e.status == CloudShellCreating {
		return e.grant() != nil
	}
	return e.terminal != nil && e.terminal.readers() > 0 || now.Sub(e.used) < cloudShellReturnTime
}

// Status returns the state of the environment of the visitor.
func (s *CloudShell) Status(ctx context.Context) (CloudShellStatus, error) {
	visit, err := cloudShellVisitFrom(ctx)
	if err == nil {
		err = visit.authorize(ctx, "cloudshell:GetEnvironmentStatus")
	}
	if err != nil {
		return CloudShellStatus{}, err
	}
	return s.status(ctx, visit), nil
}

func (s *CloudShell) status(ctx context.Context, visit cloudShellVisit) CloudShellStatus {
	status := CloudShellStatus{EnvironmentID: visit.environment(), Region: visit.region, Status: CloudShellSuspended}
	s.mu.Lock()
	if e := s.env; e != nil && e.id == status.EnvironmentID {
		status.Status, status.Reason = e.status, e.reason
	}
	s.mu.Unlock()
	status.SignedIn = visit.authorize(ctx, "cloudshell:PutCredentials") == nil
	return status
}

// Stop stops the environment of the visitor. Its files are lost.
func (s *CloudShell) Stop(ctx context.Context) (CloudShellStatus, error) {
	visit, err := cloudShellVisitFrom(ctx)
	if err == nil {
		err = visit.authorize(ctx, "cloudshell:GetEnvironmentStatus", "cloudshell:StopEnvironment")
	}
	if err != nil {
		return CloudShellStatus{}, err
	}
	s.mu.Lock()
	if e := s.env; !e.gone() && e.id == visit.environment() {
		e.stop("requested")
	}
	s.mu.Unlock()
	return s.status(ctx, visit), nil
}

// Shutdown stops the machine and waits until nothing of it is left.
func (s *CloudShell) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	e := s.env
	if !e.gone() {
		e.stop("ended")
	}
	s.mu.Unlock()
	if e == nil {
		return nil
	}
	select {
	case <-e.done:
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !e.gone() {
		return errors.New("the machine of CloudShell did not stop")
	}
	return nil
}

// cloudShellGrant is one sign-in that the machine may use, with the credentials that
// it has for it.
type cloudShellGrant struct {
	visit  cloudShellVisit
	mu     sync.Mutex
	issued STSCredentials
	since  time.Time
}

// sign adds the sign-in of the visitor. The caller holds mu.
func (e *cloudShellEnvironment) sign(visit cloudShellVisit) {
	if !slices.ContainsFunc(e.grants, func(g *cloudShellGrant) bool { return g.visit.alive == visit.alive }) {
		e.grants = append(e.grants, &cloudShellGrant{visit: visit})
	}
}

// grant returns the newest sign-in that has not ended. The caller holds mu.
func (e *cloudShellEnvironment) grant() *cloudShellGrant {
	e.grants = slices.DeleteFunc(e.grants, func(g *cloudShellGrant) bool { return g.visit.alive.Err() != nil })
	if len(e.grants) == 0 {
		return nil
	}
	return e.grants[len(e.grants)-1]
}

// answer gives the machine the credentials of the newest sign-in. AWS CloudShell
// needs cloudshell:PutCredentials for it; without, the AWS CLI finds none.
func (e *cloudShellEnvironment) answer(ctx context.Context, path string) (string, error) {
	name, listed := strings.CutPrefix(path, instanceCredentialPath)
	if !listed {
		return "", errNoInstanceRole
	}
	e.mu.Lock()
	grant := e.grant()
	e.mu.Unlock()
	if grant == nil {
		return "", errNoInstanceRole
	}
	var denied CloudShellDenied
	if err := grant.visit.authorize(ctx, "cloudshell:PutCredentials"); errors.As(err, &denied) || errors.Is(err, ErrCloudShellVisit) {
		return "", errNoInstanceRole
	} else if err != nil {
		return "", err
	}
	role := grant.visit.caller.identity.Principal
	if name == "" || name == "/" {
		return role, nil
	}
	if name != "/"+role {
		return "", errNoInstanceRole
	}
	grant.mu.Lock()
	defer grant.mu.Unlock()
	if grant.issued.AccessKeyID == "" {
		issued, err := grant.visit.caller.lend(ctx, grant.visit.alive, e.ctx)
		if err != nil {
			return "", err
		}
		grant.issued, grant.since = issued, time.Now()
	}
	return grant.issued.metadata(grant.since)
}

// lend issues other credentials for the role session of the caller. They end with the
// sign-in, with the machine, and with the credentials of the caller.
func (c ssmSessionCaller) lend(ctx, signedIn, machine context.Context) (STSCredentials, error) {
	validate := func(ctx context.Context) error {
		if signedIn.Err() != nil || machine.Err() != nil {
			return ssmFailure{"ExpiredTokenException", "The CloudShell session has ended."}
		}
		_, err := c.snapshot(ctx)
		return err
	}
	if err := validate(ctx); err != nil {
		return STSCredentials{}, err
	}
	credentials := newSTSCredentials(c.identity.Expires)
	a := c.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.room(a.now()); err != nil {
		return STSCredentials{}, err
	}
	a.sessions[credentials.AccessKeyID] = sdkSession{credentials, c.identity, validate, c.snapshot}
	for _, end := range []context.Context{signedIn, machine} {
		context.AfterFunc(end, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			delete(a.sessions, credentials.AccessKeyID)
		})
	}
	return credentials, nil
}
