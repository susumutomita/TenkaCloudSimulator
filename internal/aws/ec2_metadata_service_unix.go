//go:build linux || darwin

package aws

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guesttcp"
)

// This bounded instance metadata subset runs on the actual private userspace TCP
// listener. It issues instance-local IMDSv2 tokens, and behind them temporary
// credentials for the role of the instance profile. The proxy of a guest sends
// requests to AWS endpoint names here too. The signed identity documents remain
// unsupported, not simulated.
type ec2MetadataService struct {
	*guesttcp.Listener
	server *http.Server
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	tokens map[string]time.Time
	issued []string // the same tokens, the oldest first
	owner  EC2GuestOwner
	ip     string
	hops   uint8 // HttpPutResponseHopLimit
	api    *InstanceAPI
	role   MetadataRole
	engine *stackEngine  // of the DB instance of the stack, or nil
	shell  *shellMachine // of AWS CloudShell, or nil
}

const metadataTokens = 4096 // each call of the AWS CLI asks for one, valid for 6 hours

type metadataConnection struct{}

func newEC2MetadataService(parent context.Context, d guesttcp.OwnedProbeDescriptor, o EC2GuestOwner, hops uint8, api *InstanceAPI, db *sql.DB, engine *stackEngine, shell *shellMachine, deadline time.Time) (*ec2MetadataService, error) {
	ctx, cancel := context.WithDeadline(parent, deadline)
	l, e := guesttcp.NewListenerUntil(ctx, guesttcp.ListenConfig{LocalIP: d.Passive.LocalIP, PeerIP: d.Passive.PeerIP, LocalMAC: d.Passive.LocalMAC, PeerMAC: d.Passive.PeerMAC, LocalPort: d.Passive.LocalPort}, deadline)
	if e != nil {
		cancel()
		return nil, e
	}
	s := &ec2MetadataService{Listener: l, ctx: ctx, cancel: cancel, done: make(chan struct{}), tokens: map[string]time.Time{}, owner: o, ip: d.Config.NIC.PeerIP.String(), hops: hops, api: api, engine: engine, shell: shell, role: &instanceRole{api: api, db: db, owner: o}}
	if shell != nil {
		s.role = shell.role
	}
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: 2 * time.Second, MaxHeaderBytes: 8192,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, metadataConnection{}, c)
		}}
	go func() { defer close(s.done); _ = s.server.Serve(l) }()
	return s, nil
}
func (s *ec2MetadataService) Lifetime() context.Context { return s.ctx }
func (s *ec2MetadataService) Close() error {
	s.cancel()
	err := s.server.Close()
	err = errors.Join(err, s.Listener.Close())
	<-s.done
	return err
}
func (s *ec2MetadataService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.ctx.Err() != nil {
		http.Error(w, "instance unavailable", http.StatusServiceUnavailable)
		return
	}
	if s.api.serve(w, r, s.owner.Instance) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/latest/api/token" {
		ttl, e := strconv.Atoi(r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds"))
		if r.Method != "PUT" || r.Header.Get("X-Forwarded-For") != "" || e != nil || ttl < 1 || ttl > 21600 {
			http.Error(w, "invalid token request", http.StatusBadRequest)
			return
		}
		var bytes [32]byte
		_, _ = rand.Read(bytes[:])
		token := hex.EncodeToString(bytes[:])
		expires := time.Now().Add(time.Duration(ttl) * time.Second)
		if d, _ := s.ctx.Deadline(); expires.After(d) {
			expires = d
		}
		s.mu.Lock()
		s.tokens[token], s.issued = expires, append(s.issued, token)
		if len(s.issued) > metadataTokens {
			now := time.Now()
			s.issued = slices.DeleteFunc(s.issued, func(t string) bool {
				ended := !now.Before(s.tokens[t])
				if ended {
					delete(s.tokens, t)
				}
				return ended
			})
		}
		if len(s.issued) > metadataTokens {
			// A client that still has the oldest token gets a 401 and asks again.
			delete(s.tokens, s.issued[0])
			s.issued = s.issued[1:]
		}
		s.mu.Unlock()
		// It stays for the rest of the connection: TCP may have to send the token
		// again after the next request has arrived.
		if limit, ok := r.Context().Value(metadataConnection{}).(interface{ SetHopLimit(uint8) }); ok {
			limit.SetHopLimit(s.hops)
		}
		w.Header().Set("X-aws-ec2-metadata-token-ttl-seconds", strconv.Itoa(ttl))
		_, _ = w.Write([]byte(token))
		return
	}
	s.mu.Lock()
	expires, ok := s.tokens[r.Header.Get("X-aws-ec2-metadata-token")]
	s.mu.Unlock()
	if !ok || !time.Now().Before(expires) {
		http.Error(w, "token required", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == stackEnginePath {
		s.engine.serve(w, r)
		return
	}
	if r.URL.Path == shellReadyPath {
		s.shell.serve(w, r)
		return
	}
	if r.Method != "GET" {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var value string
	switch r.URL.Path {
	case "/latest/meta-data/instance-id":
		value = s.owner.Instance
	case "/latest/meta-data/public-hostname":
		value = EC2InstancePublicDNSName(s.owner.Instance)
	case "/latest/meta-data/local-ipv4":
		value = s.ip
	case "/latest/meta-data/placement/region":
		value = s.owner.Region
	default:
		var err error
		if value, err = s.role.answer(r.Context(), r.URL.Path); errors.Is(err, errNoInstanceRole) {
			http.NotFound(w, r)
			return
		} else if err != nil {
			slog.Error("The credentials of an instance could not be issued", "instance", s.owner.Instance, "error", err)
			http.Error(w, "credentials unavailable", http.StatusInternalServerError)
			return
		}
	}
	_, _ = w.Write([]byte(value))
}
