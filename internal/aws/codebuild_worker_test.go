package aws

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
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
			status, err := w.Runner()(ctx, catalog.BuildJob{Archive: []byte("tar")})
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
		if _, err := worker.run(ctx, catalog.BuildJob{Archive: []byte("tar")}, nil); err == nil {
			t.Fatal("dispatched to worker")
		}
	}
}

func TestBuildWorkerReadProtocol(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "oversize", "wrong-id", "too-many"} {
		t.Run(mode, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			w := &BuildWorker{conn: client}
			ctx := context.WithValue(context.Background(), routedSignatureKey{}, sdkSignature{key: "TCSIMOPERATOR", service: "codebuild", region: "us-east-1"})
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			var calls int
			const payload = "us-east-1\nssm\nAmazonSSM.GetParameter\ncall"
			read := func(frame workerFrame) (int, []byte) {
				if string(frame.payload) != "call" || frame.service != "ssm" || frame.target != "AmazonSSM.GetParameter" {
					t.Fatal("invalid request")
				}
				calls++
				return 200, []byte("{}")
			}
			if mode == "disabled" {
				read = nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer peer.Close()
				var job [23]byte
				if _, err := io.ReadFull(peer, job[:]); err != nil || (job[16]&0x80 != 0) != (read != nil) {
					t.Error("bad mode")
					return
				}
				if mode == "wrong-id" {
					job[0] ^= 1
				}
				for range 9 {
					binary.BigEndian.PutUint16(job[16:], 257)
					binary.BigEndian.PutUint32(job[18:], uint32(len(payload)))
					if mode == "oversize" {
						binary.BigEndian.PutUint32(job[18:], 16385)
					}
					if _, err := peer.Write(job[:18]); err != nil {
						return
					}
					if _, err := peer.Write(job[18:22]); err != nil {
						return
					}
					if _, err := peer.Write([]byte(payload)); err != nil {
						return
					}
					var response [8]byte
					if _, err := io.ReadFull(peer, response[:]); err != nil || binary.BigEndian.Uint16(response[:]) != 200 || binary.BigEndian.Uint32(response[2:]) != 2 || string(response[6:]) != "{}" {
						t.Error("bad reply")
						return
					}
					if mode == "enabled" {
						binary.BigEndian.PutUint16(job[16:], 0)
						_, _ = peer.Write(job[:18])
						return
					}
				}
			}()
			exit, err := w.run(ctx, catalog.BuildJob{Archive: []byte("tar")}, read)
			<-done
			if mode == "enabled" && (err != nil || exit != 0) || mode != "enabled" && err == nil {
				t.Fatal("unexpected worker outcome")
			}
			if calls != map[string]int{"enabled": 1, "too-many": 8}[mode] {
				t.Fatal("unexpected read count")
			}
		})
	}
}

func TestBuildItemInput(t *testing.T) {
	for _, data := range []string{
		`{"TableName":"demo","Key":{"key":{"S":"id"}}}`,
		`{"TableName":"demo","Key":{"key":{"S":"id"}},"ConsistentRead":true}`,
	} {
		if buildItemTable([]byte(data), "GetItem") != "demo" {
			t.Fatal("refused GetItem")
		}
	}
	for _, data := range []string{
		`{"TableName":"demo","TableName":"other","Key":{"id":{"S":"id"}}}`,
		`{"TableName":"demo","tableName":"other","Key":{"id":{"S":"id"}}}`,
		`{"TableName":"demo","Key":{}}`,
		`{"TableName":"demo","Key":{"id":{"S":"id"}},"Item":{}}`,
		`{"TableName":"demo","Key":{"id":{"S":"id"}},"ConsistentRead":null}`,
		`{"TableName":"demo*","Key":{"id":{"S":"id"}}}`,
		`{"TableName":"demo","Key":{"id":{"S":"id"}}}{}`,
	} {
		if buildItemTable([]byte(data), "GetItem") != "" {
			t.Fatal("accepted ambiguous GetItem")
		}
	}
}

func TestCodeBuildWorkerPutItemFields(t *testing.T) {
	for _, data := range []string{
		`{"TableName":"demo","Item":{"id":{"S":"one"}}}`,
		`{"Item":{"id":{"S":"two"}},"TableName":"demo","ConditionExpression":"#id = :id","ExpressionAttributeNames":{"#id":"id"},"ExpressionAttributeValues":{":id":{"S":"one"}}}`,
	} {
		if buildItemTable([]byte(data), "PutItem") != "demo" || buildItemTable([]byte(data), "GetItem") != "" {
			t.Fatal("incorrect item operation")
		}
	}
	for _, data := range []string{
		`{"TableName":"demo","Item":{}}`,
		`{"TableName":"demo","Key":{"id":{"S":"one"}}}`,
		`{"TableName":"demo","Item":{"id":{"S":"one"}},"ReturnValues":"ALL_OLD"}`,
		`{"TableName":"demo","Item":{"id":{"S":"one"}},"ReturnValuesOnConditionCheckFailure":"ALL_OLD"}`,
		`{"TableName":"demo","Item":{"id":{"S":"one"}},"TableName":"alt"}`,
		`{"TableName":"demo","Item":{"id":{"S":"one"}},"tableName":"alt"}`,
	} {
		if buildItemTable([]byte(data), "PutItem") != "" {
			t.Fatal("accepted ambiguous or unsupported write")
		}
	}
}
