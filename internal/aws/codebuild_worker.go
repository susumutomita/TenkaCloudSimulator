package aws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The operator owns the isolated runner. The simulator never opens a listener
// for workers, starts a host shell, or resolves an executable from project data.
type BuildWorker struct {
	conn net.Conn
	mu   sync.Mutex
}

func NewBuildWorker(file *os.File) (*BuildWorker, error) {
	conn, err := net.FileConn(file)
	if err != nil {
		return nil, errors.New("CodeBuild worker requires a connected local socket pair")
	}
	local, ok := conn.(*net.UnixConn)
	if !ok || local.RemoteAddr() == nil || local.LocalAddr().Network() != "unix" {
		conn.Close()
		return nil, errors.New("CodeBuild worker requires a local stream socket")
	}
	return &BuildWorker{conn: conn}, nil
}

func (worker *BuildWorker) Close() error { return worker.conn.Close() }

func (worker *BuildWorker) Runner() catalog.BuildRunner {
	if worker == nil {
		return nil
	}
	return worker.run
}

// Each frame contains a 16-byte request ID and a four-byte big-endian length
// followed by one tar stream. Only a matching ID and an exit status can return.
// Corrupt or late frames permanently close this channel, without a retry.
func (worker *BuildWorker) run(ctx context.Context, archive []byte) (int, error) {
	sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
	if len(archive) == 0 || len(archive) > catalog.MaxBuildJobBytes || !ok || sig.key != "TCSIMOPERATOR" || sig.service != "codebuild" || ctx.Err() != nil || !worker.mu.TryLock() {
		return -1, errors.New("local CodeBuild worker unavailable")
	}
	defer worker.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := worker.conn.SetDeadline(deadline); err != nil {
		return -1, err
	}
	var header [20]byte
	if _, err := rand.Read(header[:16]); err != nil {
		return -1, err
	}
	binary.BigEndian.PutUint32(header[16:], uint32(len(archive)))
	var result [18]byte
	_, err := io.Copy(worker.conn, io.MultiReader(bytes.NewReader(header[:]), bytes.NewReader(archive)))
	if err == nil {
		_, err = io.ReadFull(worker.conn, result[:])
	}
	if err != nil || !bytes.Equal(result[:16], header[:16]) {
		worker.Close()
		return -1, errors.New("local CodeBuild worker response unavailable")
	}
	status := binary.BigEndian.Uint16(result[16:])
	if status > 255 {
		return -1, errors.New("local CodeBuild worker failed")
	}
	return int(status), nil
}
