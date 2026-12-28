package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

// shellFake has machines whose shell repeats its input, and ends at "exit".
type shellFake struct {
	mu       sync.Mutex
	alive    int
	most     int
	fail     error
	hold     chan struct{} // a launch waits for it
	stubborn int           // how many stops fail
	role     MetadataRole
	machine  *shellFakeMachine
}

type shellFakeMachine struct {
	fake  *shellFake
	ended chan struct{}
	gone  bool
}

func (f *shellFake) LaunchShell(ctx context.Context, _ string, role MetadataRole) (CloudShellMachine, error) {
	f.mu.Lock()
	f.alive++
	f.most = max(f.most, f.alive)
	f.role, f.machine = role, &shellFakeMachine{fake: f, ended: make(chan struct{})}
	machine, hold, fail := f.machine, f.hold, f.fail
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return machine, ctx.Err()
		}
	}
	return machine, fail
}

func (m *shellFakeMachine) Open(ctx context.Context, rows, cols uint16) (*guestsession.Driver, error) {
	const uuid = "11111111-1111-1111-1111-111111111111"
	host, guest := net.Pipe()
	go func() {
		defer guest.Close()
		codec := guestsession.NewCodec(guest)
		_ = codec.Write(guestsession.Frame{Kind: guestsession.Hello, Payload: []byte(uuid)})
		for {
			f, err := codec.Read()
			if err != nil {
				return
			}
			answer := guestsession.Frame{Kind: guestsession.Output, Session: f.Session, Payload: f.Payload}
			switch {
			case f.Kind == guestsession.Start:
				answer.Kind, answer.Payload = guestsession.Ready, nil
			case f.Kind == guestsession.Close || string(f.Payload) == "exit":
				answer.Kind, answer.Payload = guestsession.Exit, []byte{0, 0, 0, 0}
			case f.Kind == guestsession.Resize:
				answer.Payload = []byte("resized\n")
			}
			if codec.Write(answer) != nil || answer.Kind == guestsession.Exit {
				return
			}
		}
	}()
	driver, err := guestsession.New(ctx, host, uuid)
	if err != nil {
		return nil, err
	}
	return driver, driver.Open(ctx, guestsession.ID{1}, rows, cols)
}

func (m *shellFakeMachine) Ended() <-chan struct{} { return m.ended }

func (m *shellFakeMachine) Stop(context.Context) error {
	m.fake.mu.Lock()
	defer m.fake.mu.Unlock()
	if m.fake.stubborn > 0 {
		m.fake.stubborn--
		return errors.New("still there")
	}
	if !m.gone {
		m.gone = true
		m.fake.alive--
	}
	return nil
}

// shellVisitor is a participant whose console sign-in ends with leave.
func shellVisitor(t *testing.T, a *STSAuthority, name string, actions ...string) (ctx context.Context, leave func(), policy *core.Policy) {
	t.Helper()
	policy = new(core.Policy)
	allow := func(actions []string) core.Policy {
		p, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["` + strings.Join(actions, `","`) + `"],"Resource":"*"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	*policy = allow(actions)
	id := SDKIdentity{Principal: name, ARN: "arn:aws:sts::000000000000:assumed-role/" + name + "/team", Account: "000000000000", UserID: name + "ID:team", Expires: time.Now().Add(time.Hour)}
	key := "TCSIM-" + name
	a.mu.Lock()
	a.sessions[key] = sdkSession{STSCredentials{AccessKeyID: key, Expiration: id.Expires}, id, func(context.Context) error { return nil }, func(context.Context) (core.Policy, error) { return *policy, nil }}
	a.mu.Unlock()
	r, _, _, _ := sessionAuthFixture(t)
	base := context.WithValue(context.WithValue(context.WithValue(r.Context(), stsAuthorityContextKey{}, a), sdkIdentityContextKey{}, id), sdkSessionKeyContextKey{}, key)
	bind, err := a.CloudShellBinding(r.WithContext(base), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	alive, leave := context.WithCancel(context.Background())
	t.Cleanup(leave)
	return bind(r.WithContext(t.Context()), alive).Context(), leave, policy
}

func shellFixture(t *testing.T) (*CloudShell, *shellFake, *STSAuthority) {
	fake := &shellFake{}
	lifetime, end := context.WithCancel(context.Background())
	s := NewCloudShell(lifetime, fake)
	s.retry = time.Millisecond
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil || fake.alive != 0 || fake.most > 1 {
			t.Error("shutdown", err, "machines", fake.alive, "at most", fake.most)
		}
		end()
	})
	return s, fake, NewSTSAuthority("")
}

func waitShell(t *testing.T, s *CloudShell, ctx context.Context, want string) CloudShellStatus {
	t.Helper()
	for range 400 {
		if status, err := s.Status(ctx); err != nil {
			t.Fatal(err)
		} else if status.Status == want {
			return status
		}
		time.Sleep(5 * time.Millisecond)
	}
	status, _ := s.Status(ctx)
	t.Fatalf("no %s: %+v", want, status)
	return status
}

func openShell(t *testing.T, s *CloudShell, ctx context.Context) {
	t.Helper()
	if _, err := s.Open(ctx); err != nil {
		t.Fatal(err)
	}
	waitShell(t, s, ctx, CloudShellRunning)
}

// readShell returns once the page has seen want.
func readShell(t *testing.T, c *CloudShellChannel, want string) string {
	t.Helper()
	var all []byte
	for !bytes.Contains(all, []byte(want)) {
		data, err := c.Next()
		if err != nil {
			t.Fatalf("%q before %q: %v", all, want, err)
		}
		all = append(all, data...)
	}
	return string(all)
}

var shellActions = []string{"cloudshell:CreateEnvironment", "cloudshell:GetEnvironmentStatus", "cloudshell:StartEnvironment", "cloudshell:CreateSession"}

// credentials asks for them as the AWS CLI does, and returns the access key.
func (f *shellFake) credentials(name string) string {
	f.mu.Lock()
	role := f.role
	f.mu.Unlock()
	if listed, err := role.answer(context.Background(), instanceCredentialPath+"/"); err != nil || listed != name {
		return ""
	}
	body, err := role.answer(context.Background(), instanceCredentialPath+"/"+name)
	if err != nil {
		return ""
	}
	var issued struct{ AccessKeyId string }
	_ = json.Unmarshal([]byte(body), &issued)
	return issued.AccessKeyId
}

func (a *STSAuthority) knows(key string) bool {
	a.mu.Lock()
	session, ok := a.sessions[key]
	a.mu.Unlock()
	return ok && session.validate(context.Background()) == nil
}

func TestCloudShellBelongsToThePersonWhoOpenedIt(t *testing.T) {
	s, fake, a := shellFixture(t)
	player, leave, policy := shellVisitor(t, a, "player", append(shellActions, "cloudshell:PutCredentials", "cloudshell:StopEnvironment")...)
	other, _, _ := shellVisitor(t, a, "other", shellActions...)
	nobody, _, _ := shellVisitor(t, a, "nobody", "s3:GetObject", "cloudshell:GetEnvironmentStatus")
	for name, ctx := range map[string]context.Context{"no visit": t.Context(), "no permission": nobody} {
		if _, err := s.Open(ctx); err == nil || s.env != nil {
			t.Fatal(name, "opened CloudShell", err)
		}
	}
	if _, err := s.Attach(player, 24, 80); !errors.Is(err, ErrCloudShellNotRunning) {
		t.Fatal("terminal without a machine", err)
	}
	openShell(t, s, player)
	page, err := s.Attach(player, 24, 80)
	if err != nil {
		t.Fatal(err)
	}
	key := fake.credentials("player")
	if key == "" || !a.knows(key) || fake.credentials("player") != key {
		t.Fatal("the AWS CLI has no lasting credentials of the player", key)
	}
	if _, err = s.Open(other); !errors.Is(err, ErrCloudShellBusy) {
		t.Fatal("another role took a machine that is in use", err)
	}
	if _, err = s.Attach(other, 24, 80); !errors.Is(err, ErrCloudShellNotRunning) {
		t.Fatal("another role got the terminal", err)
	}
	if status, err := s.Status(other); err != nil || status.Status != CloudShellSuspended || status.SignedIn {
		t.Fatal("another role sees the machine", status, err)
	}
	if _, err = s.Stop(other); err == nil {
		t.Fatal("stopped without the permission")
	}
	// The policy that counts is the one of now.
	before := *policy
	if err = page.Input([]byte("secret")); err != nil {
		t.Fatal(err)
	}
	*policy = core.Policy{}
	if err = page.Input([]byte("x")); err == nil || fake.credentials("player") != "" {
		t.Fatal("a revoked role still works", err)
	}
	if data, err := page.Next(); err == nil {
		t.Fatalf("a revoked role still sees %q", data)
	}
	*policy = before
	// The end of the sign-in ends its credentials, and the terminal by its context.
	leave()
	if err = page.Input([]byte("x")); err == nil || fake.credentials("player") != "" || a.knows(key) {
		t.Fatal("CloudShell outlives the sign-in", err)
	}
	_ = page.Close()
	// Then another role gets another machine, after the first is gone.
	s.now = func() time.Time { return time.Now().Add(cloudShellReturnTime) }
	if status, err := s.Open(other); err != nil || status.Status != CloudShellSuspending {
		t.Fatal(status, err)
	}
	<-s.env.done
	openShell(t, s, other)
	if fake.credentials("other") != "" {
		t.Fatal("credentials without cloudshell:PutCredentials")
	}
}

func TestCloudShellTerminalGoesOnWithoutAPage(t *testing.T) {
	s, _, a := shellFixture(t)
	player, _, _ := shellVisitor(t, a, "player", shellActions...)
	openShell(t, s, player)
	attach := func() *CloudShellChannel {
		t.Helper()
		page, err := s.Attach(player, 24, 80)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	first := attach()
	later := time.Now().Add(cloudShellIdleTime / 2)
	s.mu.Lock()
	s.now = func() time.Time { return later }
	s.mu.Unlock()
	if err := first.Input([]byte("one\n")); err != nil || !s.env.used.Equal(later) {
		t.Fatal("input does not keep the machine", err)
	}
	readShell(t, first, "one\n")
	_ = first.Close()
	second, third := attach(), attach()
	readShell(t, second, "one\n")
	_ = third.Input([]byte("two\n"))
	readShell(t, second, "two\n")
	readShell(t, third, "two\n")
	// More than the scrollback: a page that reads loses nothing, a page that
	// comes later starts at a whole line.
	line := strings.Repeat("0123456789", 99) + "\n"
	go func() {
		for range 2 * cloudShellScrollback / len(line) {
			_ = third.Input([]byte(line))
		}
		_ = third.Input([]byte("end"))
	}()
	go func() { _, _ = third.Next(); _ = third.Close() }()
	if n := strings.Count(readShell(t, second, "end"), line); n != 2*cloudShellScrollback/len(line) {
		t.Fatal("lines of the output", n)
	}
	late := attach()
	if text := readShell(t, late, "end"); !strings.HasPrefix(text, line) || len(text) > cloudShellScrollback {
		t.Fatal("the scrollback", len(text), text[:20])
	}
	// What the terminal showed before comes once, and the shell waits until the page has it.
	behind := attach()
	_ = second.Input([]byte("more"))
	time.Sleep(20 * time.Millisecond)
	if text := string(behind.Shown()); !strings.HasPrefix(text, line) || !strings.Contains(text, "end") {
		t.Fatal("the earlier output", len(text))
	}
	_ = second.Input([]byte("again"))
	if text := readShell(t, behind, "again"); strings.Contains(text, "end") {
		t.Fatal("the earlier output came twice", len(text))
	}
	_ = behind.Close()
	readShell(t, second, "again")
	readShell(t, late, "again")
	// A page that opens in the middle of a stream of output loses nothing.
	read := func(page *CloudShellChannel) error {
		for {
			if _, err := page.Next(); err != nil {
				return err
			}
		}
	}
	stop, ends := make(chan struct{}), make(chan error, 2)
	go func() { ends <- read(second) }()
	go func() { ends <- read(late) }()
	go func() {
		for {
			select {
			case <-stop:
				_ = late.Input([]byte("exit"))
				return
			default:
				_ = late.Input([]byte(line))
			}
		}
	}()
	for range 200 {
		page := attach()
		for range 3 {
			if _, err := page.Next(); err != nil {
				t.Fatal("a page that opened during output", err)
			}
		}
		_ = page.Close()
	}
	close(stop)
	for range 2 {
		if err := <-ends; err != io.EOF {
			t.Fatal("the end of the shell", err)
		}
	}
	if err := attach().Input([]byte("new\n")); err != nil {
		t.Fatal("no new shell after the end", err)
	}
}

func TestCloudShellStops(t *testing.T) {
	for name, stop := range map[string]func(*CloudShell, *shellFake, context.Context){
		"requested": func(s *CloudShell, _ *shellFake, ctx context.Context) { _, _ = s.Stop(ctx) },
		"idle":      func(s *CloudShell, _ *shellFake, _ context.Context) {},
		"ended":     func(_ *CloudShell, f *shellFake, _ context.Context) { close(f.machine.ended) },
		"failed":    func(_ *CloudShell, f *shellFake, _ context.Context) { close(f.hold) },
	} {
		t.Run(name, func(t *testing.T) {
			s, fake, a := shellFixture(t)
			player, _, _ := shellVisitor(t, a, "player", append(shellActions, "cloudshell:StopEnvironment", "cloudshell:PutCredentials")...)
			want, key := CloudShellSuspended, ""
			if name == "idle" {
				s.idle = 50 * time.Millisecond
			}
			if name == "failed" {
				fake.hold, fake.fail, want = make(chan struct{}), errors.New("no image"), CloudShellFailed
				if status, err := s.Open(player); err != nil || status.Status != CloudShellCreating {
					t.Fatal(status, err)
				}
			} else {
				openShell(t, s, player)
				key = fake.credentials("player")
			}
			for fake.running() == nil {
				time.Sleep(time.Millisecond)
			}
			fake.mu.Lock()
			fake.stubborn = 3
			fake.mu.Unlock()
			stop(s, fake, player)
			if status := waitShell(t, s, player, want); status.Reason != name {
				t.Fatal("reason", status)
			}
			if fake.running() != nil || key != "" && a.knows(key) || fake.credentials("player") != "" {
				t.Fatal("something of the machine is left")
			}
			fake.hold, fake.fail = nil, nil
			openShell(t, s, player)
		})
	}
}

func (f *shellFake) running() *shellFakeMachine {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alive == 0 {
		return nil
	}
	return f.machine
}

func TestCloudShellShutdownTellsWhatIsLeft(t *testing.T) {
	s, fake, a := shellFixture(t)
	player, _, _ := shellVisitor(t, a, "player", shellActions...)
	openShell(t, s, player)
	set := func(n int) { fake.mu.Lock(); fake.stubborn = n; fake.mu.Unlock() }
	set(1 << 30)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); err == nil {
		t.Fatal("a machine that still runs is not reported")
	}
	set(0)
	if _, err := s.Open(player); !errors.Is(err, ErrCloudShellNotRunning) {
		t.Fatal("opened after the shutdown", err)
	}
}
