package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// An inherited, private socket carries a single V1 invocation at a time.
// Never dial a supplied URL, execute host code or print trigger payloads.
func localSAMLTriggerSocket() (net.Conn, error) {
	file := os.NewFile(3, "local-pre-token")
	if file == nil {
		return nil, errLocalTrigger
	}
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		return nil, errLocalTrigger
	}
	if _, ok := conn.(*net.UnixConn); !ok {
		conn.Close()
		return nil, errLocalTrigger
	}
	return conn, nil
}

var errLocalTrigger = errors.New("private pre-token trigger unavailable")

func localSAMLTrigger(conn net.Conn, user string) cognitoidp.PreTokenTrigger {
	var mu sync.Mutex
	in := bufio.NewReaderSize(conn, 32<<10)
	return func(ctx context.Context, event cognitoidp.PreTokenEvent) (map[string]string, error) {
		mu.Lock()
		defer mu.Unlock()
		deadline, ok := ctx.Deadline()
		if !ok || event.User != user || ctx.Err() != nil || conn.SetDeadline(deadline) != nil {
			return nil, errLocalTrigger
		}
		if err := json.NewEncoder(conn).Encode(event); err != nil {
			conn.Close()
			return nil, errLocalTrigger
		}
		line, err := in.ReadSlice('\n')
		if err != nil {
			conn.Close()
			return nil, errLocalTrigger
		}
		var reply cognitoidp.PreTokenEvent
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if dec.Decode(&reply) != nil || dec.Decode(new(any)) != io.EOF || reply.Response.Overrides == nil {
			return nil, errLocalTrigger
		}
		details := reply.Response.Overrides
		reply.Response = event.Response
		if !reflect.DeepEqual(reply, event) || details.Add == nil {
			return nil, errLocalTrigger
		}
		return details.Add, nil
	}
}
