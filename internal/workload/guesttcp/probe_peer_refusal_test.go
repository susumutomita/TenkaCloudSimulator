package guesttcp

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestnet"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Two real userspace TCP stacks use only bounded memory streams. A normal
// listener exists on port 80, so the peer itself refuses connects to 8080.
func TestPersistentClosedPeerProbeKeepsCancellationProvenance(t *testing.T) {
	previous := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(previous)
	for _, mode := range []string{"refusal", "refusal-again", "refusal-while-sending", "owner-revoked", "request-canceled"} {
		t.Run(mode, func(t *testing.T) { checkPersistentClosedPeerProbe(t, mode) })
	}
}

func checkPersistentClosedPeerProbe(t *testing.T, mode string) {
	t.Helper()
	all, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	cfg := persistentOwnedDescriptor()
	cfg.Config.NIC = persistentConfig()
	cfg.Services = []HTTPProbeService{{Name: "api", Port: 8080, Path: "/healthz"}}
	local, remote := memoryStreams()

	type refusal struct {
		engine  *Engine
		release func()
	}
	seen := make(chan refusal, 1)
	refused := strings.HasPrefix(mode, "refusal")
	var once sync.Once
	var h *OwnedProbeAttachment
	// A slow peer gets a second SYN before its refusal arrives, and refuses twice.
	var probe atomic.Pointer[ProbeExchange]
	var syns, resets atomic.Int32
	resource := &issuedPersistentMemory{&issuedMemoryResource{stream: local}, cfg}
	resource.transaction = func(_ context.Context, a OwnedProbeAcceptance, apply func() error) error {
		if f, err := guestnet.ParseTCPFrame(a.Frame); err == nil && a.Direction == ToGuest && f.DestinationPort == 8080 {
			switch syns.Add(1) {
			case 1:
				h.transport.nic.mu.Lock()
				for p := range h.transport.nic.probes {
					probe.Store(p)
				}
				h.transport.nic.mu.Unlock()
			case 2:
				// The refusal ends the engine while this frame is on its way.
				awaitSignal(t, probe.Load().ctx.Done(), "refused exchange closes")
			}
		}
		if a.Direction == FromGuest && a.Observation == nil {
			if f, err := guestnet.ParseTCPFrame(a.Frame); err == nil && f.SourcePort == 8080 && f.Flags&4 != 0 {
				p := probe.Load()
				switch n := resets.Add(1); {
				case n == 1 && mode == "refusal-while-sending":
					for sent := 0; sent < 2 && all.Err() == nil; time.Sleep(time.Millisecond) {
						p.engine.mu.Lock()
						sent = p.engine.packets
						p.engine.mu.Unlock()
					}
				case n == 2:
					// Its engine has ended, but nobody has closed the exchange yet.
					p.mu.Lock()
					defer p.mu.Unlock()
					awaitSignal(t, p.engine.ctx.Done(), "first refusal")
				}
				once.Do(func() {
					h.transport.nic.mu.Lock()
					defer h.transport.nic.mu.Unlock()
					for p := range h.transport.nic.probes {
						release := func() {}
						if !refused {
							// For the negative controls, hold only the test-owned
							// engine cleanup join so real cancellation can occur
							// after this refusal but before operation settlement.
							p.engine.dial.Add(1)
							release = p.engine.dial.Done
						}
						seen <- refusal{p.engine, release}
						break
					}
				})
			}
		}
		return apply()
	}
	owner, err := NewOwnedPersistentProbeSession(all, resource)
	if err != nil {
		t.Fatal(err)
	}
	passive := persistentFixtureService(t)
	h, err = owner.AttachPersistent(all, passive, time.Now().Add(4*time.Second))
	if err != nil {
		_ = passive.Close()
		owner.Revoke()
		t.Fatal(err)
	}
	pstack, link, listening := gatewayPeer(t, config(), *cfg.ARP)
	var workers sync.WaitGroup
	var stdRefusals atomic.Int32
	workers.Add(2)
	defer func() {
		stop()
		_ = remote.Close()
		_ = listening.Close()
		workers.Wait()
		select {
		case r := <-seen:
			r.release() // a failed witness must not retain the test-owned join
		default:
		}
		link.Close()
		pstack.Destroy()
		_ = h.CloseContext(context.Background())
		awaitSignal(t, owner.closed, "owner cleanup")
		awaitSignal(t, h.transport.nic.base.done, "persistent transport cleanup")
		waitHTTPWorkers(t)
	}()
	go func() {
		defer workers.Done()
		d := guestnet.NewDecoder(remote)
		for {
			frame, err := d.ReadFrame()
			if err != nil {
				return
			}
			packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
			link.InjectInbound(0, packet)
			packet.DecRef()
		}
	}()
	go func() {
		defer workers.Done()
		e := guestnet.NewEncoder(remote)
		for {
			p := link.ReadContext(all)
			if p == nil {
				return
			}
			view := p.ToView()
			frame := append([]byte(nil), view.AsSlice()...)
			view.Release()
			p.DecRef()
			if fields, err := guestnet.ParseTCPFrame(frame); err == nil && fields.SourcePort == 8080 && fields.Flags&4 != 0 {
				stdRefusals.Add(1)
				if mode == "refusal-again" && e.WriteFrame(frame) != nil {
					return
				}
			}
			if e.WriteFrame(frame) != nil {
				return
			}
		}
	}()

	window, expire := context.WithTimeout(all, 2*time.Second)
	defer expire()
	op, err := h.Scope().Start(window, operationKey(1), "api")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-seen:
		func() {
			defer r.release()
			awaitSignal(t, r.engine.ctx.Done(), "engine entered ordinary refused-connect cleanup")
			r.engine.mu.Lock()
			closed := r.engine.closed
			r.engine.mu.Unlock()
			if !closed || r.engine.ctx.Err() != context.Canceled || context.Cause(r.engine.ctx) != errProbePeerRefused {
				t.Fatal("an ordinary peer refusal lost its cause or left the child engine live")
			}
			switch mode {
			case "owner-revoked":
				owner.Revoke()
				awaitSignal(t, h.transport.Lifetime().Done(), "shared NIC revoked")
			case "request-canceled":
				expire()
			}
		}()
	case <-window.Done():
		t.Fatal("ordinary refusal did not reach the simulator")
	}
	s := operationSettled(t, op)
	wire, found, err := h.Scope().WireSnapshot(operationKey(1))
	if err != nil || !found || wire == nil || wire.Route == nil || !wire.Settled || !wire.ResultReady || wire.Result == nil {
		t.Fatal("operation never settled with its owned route", err)
	}
	if stdRefusals.Load() < 1 || wire.Result.Observation != nil {
		t.Fatal("a closed service generated a successful observation or no peer replied")
	}
	if !refused {
		if wire.Result.Error != "canceled" || !errors.Is(s.ResultError, context.Canceled) {
			t.Fatal("true cancellation did not win over the prior peer refusal")
		}
		return
	}
	if owner.ctx.Err() != nil || h.transport.Lifetime().Err() != nil || window.Err() != nil ||
		owner.terminal.Load() || passive.closes.Load() != 0 {
		t.Fatal("ordinary refused connect ended shared NIC or authorization")
	}
	evidence, err := owner.Evidence(context.Background())
	if err != nil || len(evidence) != 0 || wire.Result.Error != "probe_failed" ||
		errors.Is(s.ResultError, context.Canceled) {
		t.Fatal("ordinary peer refusal became apparent cancellation or successful evidence")
	}
}

func TestRefusalPublicationUsesEngineCloseFence(t *testing.T) {
	e, err := New(config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	closing, joined := make(chan struct{}), make(chan struct{})
	e.mu.Lock()
	early := func() bool {
		defer e.mu.Unlock()
		go func() {
			close(closing)
			e.closeWithCause(errProbePeerRefused)
			close(joined)
		}()
		awaitSignal(t, closing, "scheduled close")
		select {
		case <-e.ctx.Done():
			return true
		case <-time.After(20 * time.Millisecond):
			return false
		}
	}()
	awaitSignal(t, joined, "guarded close")
	if early || !e.closed || e.ctx.Err() != context.Canceled || context.Cause(e.ctx) != errProbePeerRefused {
		t.Fatal("observed refusal before guarded close, or cause did not survive actual cleanup")
	}

	explicit, err := New(config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(explicit.Close)
	explicit.Close()
	explicit.closeWithCause(errProbePeerRefused)
	if !explicit.closed || context.Cause(explicit.ctx) != context.Canceled {
		t.Fatal("a later refusal replaced an explicit close")
	}
}
