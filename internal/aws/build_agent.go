package aws

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// A build container has no way to reach the simulator except the standard
// streams of its main process. The agent runs the commands, writes the files
// and carries the connections of the container's loopback listeners over them.

//go:embed build_agent.cjs
var buildAgentSource string

const (
	agentCABundle  = "/codebuild/ca-bundle.pem"
	maxAgentFrame  = 1 << 20
	agentStartTime = time.Minute
)

type agentConfig struct {
	Ports []int  `json:"ports"`
	CA    string `json:"ca"`
	// Browser is the certificate database of browsers, or nothing.
	Browser []byte `json:"browser,omitempty"`
}

type agentCommand struct {
	Shell  string            `json:"shell"`
	Script string            `json:"script"`
	Env    map[string]string `json:"env"`
}

type agentFile struct {
	Path      string `json:"path"`
	Mode      int64  `json:"mode"`
	Directory bool   `json:"directory"`
}

// agentTarget opens the host's side of one connection from the container.
type agentTarget func(context.Context) (net.Conn, error)

type agentConn struct {
	queue chan []byte // a nil element ends the writing side
	ended context.Context
	end   context.CancelFunc
}

type buildAgent struct {
	process *exec.Cmd
	stdin   io.WriteCloser
	errors  *tailWriter
	targets []agentTarget
	log     io.Writer
	done    chan struct{}
	// open ends with close, and with it every connection.
	open context.Context
	end  context.CancelFunc

	writing sync.Mutex
	mu      sync.Mutex
	next    uint32
	replies map[uint32]chan []byte
	capture map[uint32]io.Writer
	conns   map[uint32]*agentConn
}

// tailWriter keeps the end of a stream for an error message.
type tailWriter struct {
	mu   sync.Mutex
	data []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.data = append(w.data, p...)
	w.data = w.data[max(0, len(w.data)-1024):]
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(string(w.data))
}

// startAgent runs the engine process that holds the container.
func startAgent(process *exec.Cmd, log io.Writer, targets []agentTarget) (*buildAgent, error) {
	a := &buildAgent{process: process, errors: &tailWriter{}, log: log, targets: targets, done: make(chan struct{}),
		replies: map[uint32]chan []byte{}, capture: map[uint32]io.Writer{}, conns: map[uint32]*agentConn{}}
	a.open, a.end = context.WithCancel(context.Background())
	process.Stderr = a.errors
	stdin, err := process.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := process.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := process.Start(); err != nil {
		return nil, errors.New("the container engine does not start")
	}
	a.stdin = stdin
	go func() {
		a.receive(stdout)
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, stdout)
		_ = process.Wait()
		a.end()
		close(a.done)
	}()
	return a, nil
}

func (a *buildAgent) send(id uint32, kind byte, parts ...[]byte) error {
	size := 0
	for _, part := range parts {
		size += len(part)
	}
	frame := make([]byte, 9, 9+size)
	binary.BigEndian.PutUint32(frame, id)
	frame[4] = kind
	binary.BigEndian.PutUint32(frame[5:], uint32(size))
	for _, part := range parts {
		frame = append(frame, part...)
	}
	a.writing.Lock()
	defer a.writing.Unlock()
	_, err := a.stdin.Write(frame)
	return err
}

type agentNames struct {
	Names  []string `json:"names"`
	Ports  []int    `json:"ports"`
	Target int      `json:"target"`
}

// serve makes names lead to the container's loopback, and opens one more
// listener there for each address with a port. These lead to a target too.
func (a *buildAgent) serve(addresses []string, target int) {
	places := agentNames{Names: []string{}, Ports: []int{}, Target: target}
	for _, address := range addresses {
		if _, text, err := net.SplitHostPort(address); err != nil {
			places.Names = append(places.Names, address)
		} else if port, err := strconv.Atoi(text); err == nil {
			places.Ports = append(places.Ports, port)
		}
	}
	if data, err := json.Marshal(places); err == nil {
		_ = a.send(0, 'h', data)
	}
}

func (a *buildAgent) receive(from io.Reader) {
	var head [9]byte
	for {
		if _, err := io.ReadFull(from, head[:]); err != nil {
			return
		}
		id, size := binary.BigEndian.Uint32(head[:]), binary.BigEndian.Uint32(head[5:])
		if size > maxAgentFrame {
			return
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(from, data); err != nil {
			return
		}
		a.mu.Lock()
		conn, reply, capture := a.conns[id], a.replies[id], a.capture[id]
		a.mu.Unlock()
		switch head[4] {
		case 'c', 'f', 'x':
			select {
			case reply <- data:
			default: // nobody asked, or the answer came twice
			}
		case 'p':
			if capture == nil {
				capture = a.log
			}
			_, _ = capture.Write(data)
		case 'q':
			_, _ = a.log.Write(data)
		case 'o':
			if len(data) != 1 || int(data[0]) >= len(a.targets) {
				return
			}
			a.connect(id, a.targets[data[0]])
		case 'd', 'e':
			if head[4] == 'e' {
				data = nil
			}
			if conn != nil {
				select {
				case conn.queue <- data:
				case <-conn.ended.Done():
				}
			}
		case 'z':
			if conn != nil {
				conn.end()
			}
		default:
			return
		}
	}
}

// connect carries one connection until a side closes it.
func (a *buildAgent) connect(id uint32, target agentTarget) {
	ended, end := context.WithCancel(a.open)
	c := &agentConn{queue: make(chan []byte, 256), ended: ended, end: end}
	a.mu.Lock()
	a.conns[id] = c
	a.mu.Unlock()
	go func() {
		defer func() {
			end()
			a.mu.Lock()
			delete(a.conns, id)
			a.mu.Unlock()
			_ = a.send(id, 'z')
		}()
		conn, err := target(ended)
		if err != nil {
			return
		}
		stop := context.AfterFunc(ended, func() { _ = conn.Close() })
		defer stop()
		defer conn.Close()
		go func() {
			buffer := make([]byte, 32<<10)
			for {
				n, err := conn.Read(buffer)
				if n > 0 && a.send(id, 'd', buffer[:n]) != nil {
					break
				}
				if err != nil {
					break
				}
			}
			if a.send(id, 'e') != nil {
				end()
			}
		}()
		for {
			select {
			case <-ended.Done():
				return
			case data := <-c.queue:
				if data == nil {
					if half, ok := conn.(interface{ CloseWrite() error }); ok {
						_ = half.CloseWrite()
					}
				} else if _, err := conn.Write(data); err != nil {
					return
				}
			}
		}
	}()
}

// ask sends one request and waits for its reply.
func (a *buildAgent) ask(ctx context.Context, kind byte, capture io.Writer, parts ...[]byte) ([]byte, error) {
	reply := make(chan []byte, 1)
	a.mu.Lock()
	a.next++
	id := a.next
	a.replies[id] = reply
	if capture != nil {
		a.capture[id] = capture
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.replies, id)
		delete(a.capture, id)
	}()
	// A failed write means that the container ends.
	_ = a.send(id, kind, parts...)
	select {
	case data := <-reply:
		return data, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-a.done:
		return nil, a.lost()
	}
}

func (a *buildAgent) lost() error {
	reason := a.errors.String()
	if reason == "" {
		reason = "no message"
	}
	return &catalog.BuildFailure{Code: "CLIENT_ERROR", Message: "the build container ended: " + reason}
}

// configure opens the listeners. A zero port is chosen by the container.
func (a *buildAgent) configure(ctx context.Context, ports []int, ca string, browser []byte) ([]int, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, agentStartTime, errors.New("the build container does not start"))
	defer cancel()
	config, err := json.Marshal(agentConfig{ports, ca, browser})
	if err != nil {
		return nil, err
	}
	data, err := a.ask(ctx, 'c', nil, config)
	if err != nil {
		return nil, err
	}
	var open []int
	if json.Unmarshal(data, &open) != nil || len(open) != len(ports) {
		return nil, errors.New("the build container gave an invalid answer")
	}
	return open, nil
}

func (a *buildAgent) place(ctx context.Context, files []catalog.BuildFile) error {
	for i, file := range files {
		head, err := json.Marshal(agentFile{file.Path, file.Mode, file.Directory})
		if err != nil {
			return err
		}
		length := binary.BigEndian.AppendUint32(nil, uint32(len(head)))
		if i < len(files)-1 {
			_ = a.send(0, 'f', length, head, file.Data)
			continue
		}
		if _, err := a.ask(ctx, 'f', nil, length, head, file.Data); err != nil {
			return err
		}
	}
	return nil
}

// run runs a script in a shell of its own.
func (a *buildAgent) run(ctx context.Context, command agentCommand, capture io.Writer) (int, error) {
	return a.execute(ctx, 'x', command, capture)
}

// share runs a script in the shell that all these scripts share. An environment
// starts a new one, and so does the first script after one that ended it.
func (a *buildAgent) share(ctx context.Context, command agentCommand) (int, error) {
	return a.execute(ctx, 's', command, nil)
}

func (a *buildAgent) execute(ctx context.Context, kind byte, command agentCommand, capture io.Writer) (int, error) {
	request, err := json.Marshal(command)
	if err != nil {
		return 0, err
	}
	data, err := a.ask(ctx, kind, capture, request)
	if err != nil {
		return 0, err
	}
	code, err := strconv.Atoi(string(data))
	if err != nil {
		return 0, errors.New("the build container gave an invalid exit status")
	}
	return code, nil
}

// close ends the container's input, which ends its main process.
func (a *buildAgent) close() {
	a.end()
	_ = a.stdin.Close()
}
