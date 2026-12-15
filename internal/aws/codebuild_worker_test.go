package aws

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestBuildWorkerFrame(t *testing.T) {
	sig := sdkSignature{key: "TCSIMOPERATOR", service: "codebuild", region: "us-east-1"}
	for _, name := range []string{"success", "exit", "unavailable", "mismatch", "closed"} {
		t.Run(name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			w := &BuildWorker{conn: client}
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), routedSignatureKey{}, sig), 3*time.Second)
			defer cancel()
			go func() {
				defer peer.Close()
				var f [23]byte
				if _, err := io.ReadFull(peer, f[:]); err != nil || binary.BigEndian.Uint32(f[16:]) != 3 || string(f[20:]) != "tar" {
					t.Error("bad request")
					return
				}
				if name == "closed" {
					return
				}
				if name == "mismatch" {
					f[0] ^= 1
				}
				binary.BigEndian.PutUint16(f[16:], map[string]uint16{"exit": 7, "unavailable": 256}[name])
				_, _ = peer.Write(f[:18])
			}()
			status, err := w.Runner()(ctx, []byte("tar"))
			if name == "success" || name == "exit" {
				if err != nil || status != map[string]int{"exit": 7}[name] {
					t.Fatalf("status %d: %v", status, err)
				}
			} else if err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}

func TestBuildWorkerRequiresOperatorAndSocket(t *testing.T) {
	var disabled *BuildWorker
	if disabled.Runner() != nil {
		t.Fatal("enabled by default")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := NewBuildWorker(r); err == nil {
		t.Fatal("accepted a pipe")
	}
	worker := &BuildWorker{}
	for _, sig := range []sdkSignature{{}, {key: "participant", service: "codebuild"}, {key: "TCSIMOPERATOR", service: "s3"}} {
		ctx := context.WithValue(context.Background(), routedSignatureKey{}, sig)
		if _, err := worker.run(ctx, []byte("tar")); err == nil {
			t.Fatal("dispatched to worker")
		}
	}
}
