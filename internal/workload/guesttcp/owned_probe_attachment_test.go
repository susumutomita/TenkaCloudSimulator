package guesttcp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestnet"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type issuedPersistentMemory struct {
	*issuedMemoryResource
	descriptor OwnedProbeDescriptor
}

func (r *issuedPersistentMemory) PersistentDescriptor() OwnedProbeDescriptor { return r.descriptor }
func persistentOwnedDescriptor() OwnedProbeDescriptor {
	c := ownedConfig()
	c.Paths = []string{"/", "/healthz"}
	a := arpBinding(config())
	return OwnedProbeDescriptor{Config: c, Binding: scopeBinding(), Services: []HTTPProbeService{{Name: "web", Port: 80, Path: "/healthz"}}, Passive: transportServiceRoute(), ARP: &a}
}
func TestOwnedProbeAttachmentRealMemoryTCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	local, remote := memoryStreams()
	var arpIn, arpOut, passiveIn, passiveOut atomic.Int32
	r := &issuedPersistentMemory{issuedMemoryResource: &issuedMemoryResource{stream: local, transaction: func(_ context.Context, a OwnedProbeAcceptance, f func() error) error {
		if a.Descriptor == nil || a.Descriptor.Binding != scopeBinding() {
			t.Error("lost issuance descriptor")
		}
		if len(a.Frame) >= 14 && binary.BigEndian.Uint16(a.Frame[12:14]) == 0x806 {
			if a.Direction == FromGuest {
				arpIn.Add(1)
			} else {
				arpOut.Add(1)
			}
		}
		if packet, err := guestnet.ParseTCPFrame(a.Frame); err == nil {
			route := transportServiceRoute()
			if a.Direction == FromGuest && packet.DestinationIP == route.LocalIP && packet.DestinationPort == route.LocalPort {
				passiveIn.Add(1)
			}
			if a.Direction == ToGuest && packet.SourceIP == route.LocalIP && packet.SourcePort == route.LocalPort {
				passiveOut.Add(1)
			}
		}
		return f()
	}}, descriptor: persistentOwnedDescriptor()}
	owner, e := NewOwnedPersistentProbeSession(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	passive := passiveHTTPFixtureUntil(t, ctx, time.Now().Add(3*time.Second))
	admission, stopAdmission := context.WithCancel(context.Background())
	h, e := owner.AttachPersistent(admission, passive, time.Now().Add(3*time.Second))
	if e != nil {
		_ = passive.Close()
		if h != nil {
			_ = h.CloseContext(ctx)
		}
		t.Fatal(e)
	}
	stopAdmission() // Must not cancel successful persistent lifetime.
	peerStack, link, ln := gatewayPeer(t, config(), *r.descriptor.ARP)
	subnet, routeErr := tcpip.NewSubnet(tcpip.AddrFrom4(r.descriptor.Passive.LocalIP.As4()), tcpip.MaskFromBytes([]byte{255, 255, 255, 255}))
	if routeErr != nil {
		t.Fatal(routeErr)
	}
	peerStack.SetRouteTable(append(peerStack.GetRouteTable(), tcpip.Route{Destination: subnet, Gateway: tcpip.AddrFrom4(r.descriptor.ARP.GatewayIP.As4()), NIC: 1}))
	var pumps sync.WaitGroup
	pumps.Add(2)
	go func() {
		defer pumps.Done()
		decoder := guestnet.NewDecoder(remote)
		for {
			frame, e := decoder.ReadFrame()
			if e != nil {
				return
			}
			p := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
			link.InjectInbound(0, p)
			p.DecRef()
		}
	}()
	go func() {
		defer pumps.Done()
		encoder := guestnet.NewEncoder(remote)
		for {
			p := link.ReadContext(ctx)
			if p == nil {
				return
			}
			v := p.ToView()
			frame := append([]byte(nil), v.AsSlice()...)
			v.Release()
			p.DecRef()
			if encoder.WriteFrame(frame) != nil {
				return
			}
		}
	}()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(ln) }()
	defer func() {
		_ = server.Close()
		cancel()
		_ = remote.Close()
		wait, done := context.WithTimeout(context.Background(), time.Second)
		defer done()
		if e := h.CloseContext(wait); e != nil {
			t.Error(e)
		}
		pumps.Wait()
		<-served
		link.Close()
		peerStack.Destroy()
	}()
	route := transportServiceRoute()
	conn, err := gonet.DialTCPWithBind(ctx, peerStack, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(route.PeerIP.As4()), Port: 41000}, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(route.LocalIP.As4()), Port: route.LocalPort}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal("passive handshake", err)
	}
	err = memoryRouteHTTPExchange(ctx, conn, "GET /healthz HTTP/1.1\r\nHost: passive.invalid\r\nConnection: close\r\n\r\n", "passive exchange without a probe")
	_ = conn.SetDeadline(time.Time{})
	_ = conn.Close()
	if err != nil {
		t.Fatal("passive exchange", err)
	}
	if passiveIn.Load() == 0 || passiveOut.Load() == 0 {
		t.Fatal("passive route bypassed owner")
	}
	wrong := listenConfig()
	wrong.LocalPort++
	if owner.CommitFrame(ctx, FromGuest, listenFrame(wrong, 41001, 1, 2), func() error { t.Error("wrong passive route entered"); return nil }) == nil {
		t.Fatal("wrong passive route accepted")
	}
	// Mutating supplier storage after capture cannot change named policy/binding.
	r.descriptor.Binding.Owner[0] = 99
	r.descriptor.Config.NIC.ServicePorts[0] = 443
	r.descriptor.Services[0].Port = 443
	r.descriptor.ARP.GuestMAC[5]++
	scope := h.Scope()
	if scope == nil || !h.ServiceTransferred() {
		t.Fatal("unpublished attachment")
	}
	if other, e := owner.AttachPersistent(ctx, passive, time.Now().Add(time.Second)); e == nil || other != nil {
		t.Fatal("duplicate attachment")
	}
	op, e := scope.Start(ctx, operationKey(77), "web")
	if e != nil {
		t.Fatal(e)
	}
	result := operationSettled(t, op)
	if result.ResultError != nil || result.Observation.StatusCode != 204 {
		t.Fatal(result)
	}
	if arpIn.Load() == 0 || arpOut.Load() == 0 {
		t.Fatal("ARP bypassed provider")
	}
	owner.Revoke()
	if h.Scope() != scope {
		t.Fatal("retained scope hidden")
	}
	if _, ok, e := scope.Snapshot(operationKey(77)); e != nil || !ok {
		t.Fatal("retained discovery", e)
	}
	before, _ := owner.Evidence(context.Background())
	if late, e := scope.Start(ctx, operationKey(78), "web"); e == nil {
		if result := operationSettled(t, late); result.ResultError == nil {
			t.Fatal("new execution accepted after revoke")
		}
	}
	after, _ := owner.Evidence(context.Background())
	if len(after) != len(before) {
		t.Fatal("revoked start published evidence")
	}
}
func TestOwnedProbeAttachmentFailureKeepsCleanupAndPassiveOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m := &ownedMemoryStream{closed: make(chan struct{})}
	r := &issuedPersistentMemory{&issuedMemoryResource{stream: m}, persistentOwnedDescriptor()}
	owner, e := NewOwnedPersistentProbeSession(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	passive := persistentFixtureService(t)
	h, e := owner.AttachPersistent(ctx, passive, time.Now().Add(-time.Second))
	if e == nil || h == nil || h.ServiceTransferred() || h.Scope() != nil {
		t.Fatal("failure handoff", h, e)
	}
	if passive.closes.Load() != 0 {
		t.Fatal("untransferred service closed")
	}
	_ = passive.Close()
	if e := h.CloseContext(ctx); e != nil {
		t.Fatal(e)
	}
	if again, e := owner.AttachPersistent(ctx, passive, time.Now().Add(time.Second)); e == nil || again != nil {
		t.Fatal("reused failed attachment")
	}
}

type admissionCancelService struct {
	*Listener
	cancel context.CancelFunc
}

func (s *admissionCancelService) Lifetime() context.Context { s.cancel(); return s.Listener.Lifetime() }
func TestOwnedProbeAttachmentAdmissionExpiryAfterTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	local, remote := memoryStreams()
	defer remote.Close()
	owner, e := NewOwnedPersistentProbeSession(ctx, &issuedPersistentMemory{&issuedMemoryResource{stream: local}, persistentOwnedDescriptor()})
	if e != nil {
		t.Fatal(e)
	}
	listener, e := NewListenerUntil(ctx, listenConfig(), time.Now().Add(time.Second))
	if e != nil {
		owner.Revoke()
		t.Fatal(e)
	}
	admission, stop := context.WithCancel(context.Background())
	defer stop()
	h, e := owner.AttachPersistent(admission, &admissionCancelService{listener, stop}, time.Now().Add(time.Second))
	if e == nil || h == nil || !h.ServiceTransferred() || h.Scope() != nil {
		t.Fatal("post-transfer failure lost cleanup", h, e)
	}
	if e := h.CloseContext(ctx); e != nil {
		t.Fatal("composed cleanup", e)
	}
}

// More callers than places, callers that leave early, a silent service and answers
// beyond every limit all end in their own exchange. None of them takes the NIC of
// the guest with it, and waiting for a place uses no source port.
func TestAttachmentDialKeepsTheNIC(t *testing.T) {
	f := newProbeHTTPFixture(t, &probeHTTPMemoryOwner{}, t.Context(), persistentConfig(), func(c net.Conn, r probeHTTPRequest) {
		if r.request.URL.Path == "/silent" {
			_, _ = c.Read(make([]byte, 1))
			return
		}
		if head, size := "HTTP/1.1 201 Created\r\n\r\n", 3<<20; r.request.URL.Path != "/" {
			if r.request.URL.Path == "/length" {
				head = fmt.Sprintf("HTTP/1.1 201 Created\r\nContent-Length: %d\r\n\r\n", size)
			}
			if _, err := io.WriteString(c, head); err != nil {
				return
			}
			piece := make([]byte, 32<<10)
			if r.request.URL.Path == "/pieces" {
				size, piece = 16<<10, piece[:16]
			}
			for ; size > 0; size -= len(piece) {
				if _, err := c.Write(piece); err != nil {
					return
				}
			}
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 201 Created\r\nContent-Length: 5\r\n\r\nguest")
	})
	h := &OwnedProbeAttachment{owner: &OwnedProbeSession{admitter: openExchanges{}}, transport: f.transport}
	get := func(path string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		client := http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) { return h.Dial(ctx, 8080, nil) }}
		r, _ := http.NewRequestWithContext(ctx, "POST", "http://guest"+path, strings.NewReader("body"))
		response, err := client.RoundTrip(r)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if response.StatusCode != 201 || (string(body) != "guest" && len(body) != 16<<10) {
			t.Error(response.StatusCode, len(body))
		}
		return nil
	}
	// The metadata service of a real guest holds a place as well.
	workers, err := reserveEngine()
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { releaseEngine(workers) })
	defer release()
	var callers sync.WaitGroup
	for range 2 * guestnet.MaxActiveProbeSessions {
		callers.Go(func() {
			if err := get("/", 5*time.Second); err != nil {
				t.Error(err)
			}
		})
	}
	callers.Wait()
	next := persistentProbe(t, f.transport, t.Context(), 80)
	if used := int(next.session.Route().LocalPort - guestnet.ProbeSourcePort); used != 2*guestnet.MaxActiveProbeSessions {
		t.Error("source ports used:", used)
	}
	if err := next.Close(); err != nil {
		t.Error(err)
	}
	refusal := errors.New("no rule for this client")
	if _, err := h.Dial(t.Context(), 8080, func(uint16) (func(), error) { return nil, refusal }); !errors.Is(err, refusal) || errors.Is(err, ErrClosed) {
		t.Error("a refused exchange:", err)
	}
	for _, path := range []string{"/length", "/end"} {
		if err := get(path, DialLifetime); !errors.Is(err, ErrExchangeBudget) {
			t.Error(path, err)
		}
	}
	// Lost frames cost time, so this answer may come too late, but nothing else.
	if err := get("/pieces", 2*time.Second); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	for _, timeout := range []time.Duration{time.Microsecond, time.Millisecond, 100 * time.Millisecond} {
		if err := get("/silent", timeout); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(timeout, err)
		}
	}
	if _, err := h.Dial(t.Context(), 22, nil); err == nil {
		t.Error("connected to a port that is no service")
	}
	if err := get("/", 5*time.Second); err != nil {
		t.Error(err)
	}
	assertProbeHTTPSharedLive(t, f)
}
