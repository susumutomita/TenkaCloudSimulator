package aws

import (
	"bytes"
	"context"
	"io"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

// cloudShellScrollback is the output that a page gets when it opens the terminal again.
const cloudShellScrollback = 256 << 10

// cloudShellTerminal is one shell of the machine. It goes on while no page shows it.
// Every page sees all of its output, and any may type.
type cloudShellTerminal struct {
	driver *guestsession.Driver

	mu      sync.Mutex
	buffer  []byte
	end     int64 // how much the shell has written; buffer holds the last of it
	over    bool
	changed chan struct{} // closed at the next change
	pages   map[*CloudShellChannel]struct{}
}

func newCloudShellTerminal(ctx context.Context, driver *guestsession.Driver) *cloudShellTerminal {
	t := &cloudShellTerminal{driver: driver, changed: make(chan struct{}), pages: map[*CloudShellChannel]struct{}{}}
	go t.pump(ctx)
	return t
}

// change wakes everybody who waits. The caller holds t.mu.
func (t *cloudShellTerminal) change() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// pump keeps the output. Like a terminal, it makes the shell wait for a page that is
// too far behind. Such a page either goes on or is closed by its connection.
func (t *cloudShellTerminal) pump(ctx context.Context) {
	for {
		t.mu.Lock()
		behind := false
		for page := range t.pages {
			behind = behind || t.end-page.next > cloudShellScrollback/2
		}
		changed := t.changed
		t.mu.Unlock()
		if behind {
			select {
			case <-changed:
				continue
			case <-ctx.Done():
			}
		}
		data, err := t.driver.Next(ctx)
		t.mu.Lock()
		if err != nil {
			t.over = true
			t.change()
			t.mu.Unlock()
			t.driver.Revoke()
			return
		}
		t.buffer, t.end = append(t.buffer, data...), t.end+int64(len(data))
		// What a page has not read stays. It is little more than the scrollback,
		// because no more is read from the shell while a page is behind.
		start := t.end - int64(len(t.buffer))
		keep := max(start, t.end-cloudShellScrollback)
		for page := range t.pages {
			keep = min(keep, page.next)
		}
		if keep > start {
			t.buffer = append(t.buffer[:0], t.buffer[keep-start:]...)
		}
		t.change()
		t.mu.Unlock()
	}
}

func (t *cloudShellTerminal) ended() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.over
}

func (t *cloudShellTerminal) readers() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pages)
}

// CloudShellChannel is the terminal on one page. Each use of it checks the sign-in
// of the page and the policy of the role again.
type CloudShellChannel struct {
	shell    *CloudShell
	env      *cloudShellEnvironment
	terminal *cloudShellTerminal
	visit    cloudShellVisit
	ctx      context.Context
	next     int64
}

// Attach shows the terminal of the running environment on a page, and starts a shell
// if none runs.
func (s *CloudShell) Attach(ctx context.Context, rows, cols uint16) (*CloudShellChannel, error) {
	visit, err := cloudShellVisitFrom(ctx)
	if err == nil {
		err = visit.authorize(ctx, "cloudshell:CreateSession")
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	e := s.env
	if e == nil || e.id != visit.environment() || e.status != CloudShellRunning {
		s.mu.Unlock()
		return nil, ErrCloudShellNotRunning
	}
	e.sign(visit)
	e.used = s.now()
	s.mu.Unlock()

	e.opening.Lock()
	defer e.opening.Unlock()
	s.mu.Lock()
	terminal, machine, running := e.terminal, e.machine, e.status == CloudShellRunning
	s.mu.Unlock()
	if !running {
		return nil, ErrCloudShellNotRunning
	}
	if terminal == nil || terminal.ended() {
		driver, err := machine.Open(e.ctx, rows, cols)
		if err != nil {
			return nil, err
		}
		terminal = newCloudShellTerminal(e.ctx, driver)
		s.mu.Lock()
		e.terminal = terminal
		s.mu.Unlock()
	} else if err = terminal.driver.Resize(rows, cols); err != nil {
		return nil, err
	}
	c := &CloudShellChannel{shell: s, env: e, terminal: terminal, visit: visit, ctx: ctx}
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	start := terminal.end - int64(len(terminal.buffer))
	c.next = max(start, terminal.end-cloudShellScrollback)
	if c.next > 0 { // Not in the middle of a character or of a control sequence.
		c.next += int64(bytes.IndexByte(terminal.buffer[c.next-start:], '\n') + 1)
	}
	terminal.pages[c] = struct{}{}
	return c, nil
}

func (c *CloudShellChannel) check() error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	return c.visit.authorize(c.ctx, "cloudshell:CreateSession")
}

func (c *CloudShellChannel) Input(data []byte) error {
	if err := c.check(); err != nil {
		return err
	}
	c.shell.mu.Lock()
	c.env.used = c.shell.now()
	c.shell.mu.Unlock()
	return c.terminal.driver.Input(data)
}

func (c *CloudShellChannel) Resize(rows, cols uint16) error {
	if err := c.check(); err != nil {
		return err
	}
	return c.terminal.driver.Resize(rows, cols)
}

// Shown returns the last output before the page came. It is the page's first call.
func (c *CloudShellChannel) Shown() []byte {
	c.terminal.mu.Lock()
	defer c.terminal.mu.Unlock()
	data := bytes.Clone(c.terminal.buffer[c.next-(c.terminal.end-int64(len(c.terminal.buffer))):])
	c.next = c.terminal.end
	c.terminal.change()
	return data
}

// Next returns the output that follows, or io.EOF after the end of the shell.
func (c *CloudShellChannel) Next() ([]byte, error) {
	t := c.terminal
	for {
		t.mu.Lock()
		start, changed := t.end-int64(len(t.buffer)), t.changed
		if _, open := t.pages[c]; !open {
			t.mu.Unlock()
			return nil, io.ErrClosedPipe
		}
		if c.next < t.end {
			data := bytes.Clone(t.buffer[c.next-start:])
			data = data[:min(len(data), guestsession.MaxPayload)]
			c.next += int64(len(data))
			t.change()
			t.mu.Unlock()
			if err := c.check(); err != nil {
				return nil, err
			}
			return data, nil
		}
		over := t.over
		t.mu.Unlock()
		if over {
			return nil, io.EOF
		}
		select {
		case <-changed:
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		}
	}
}

// Close takes the page away. The shell goes on.
func (c *CloudShellChannel) Close() error {
	c.terminal.mu.Lock()
	_, open := c.terminal.pages[c]
	delete(c.terminal.pages, c)
	c.terminal.change()
	c.terminal.mu.Unlock()
	if open {
		c.shell.mu.Lock()
		c.env.used = c.shell.now()
		c.shell.mu.Unlock()
	}
	return nil
}
