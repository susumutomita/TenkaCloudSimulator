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
	conn  net.Conn
	child *BuildWorker
	mu    sync.Mutex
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
	return func(ctx context.Context, archive []byte, call catalog.BuildCall) (int, error) {
		if ctx.Value(childBuildKey{}) != nil {
			if worker.child == nil {
				return -1, errors.New("local child worker unavailable")
			}
			return worker.child.run(ctx, archive, call)
		}
		return worker.run(ctx, archive, call)
	}
}

// SetChild attaches a second operator-owned channel before the server starts.
func (worker *BuildWorker) SetChild(child *BuildWorker) { worker.child = child }

const maxWorkerResponse = 512 << 10

// The high length bit opts a single job into bounded SDK requests.
// An SDK frame uses the same request ID as the final exit status.
// Corrupt or late frames permanently close this channel, without a retry.
func (worker *BuildWorker) run(ctx context.Context, archive []byte, call catalog.BuildCall) (int, error) {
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
	if call != nil {
		header[16] |= 0x80
	}
	if catalog.BuildHasInstall(ctx) {
		header[16] |= 0x40
	}
	var result [18]byte
	_, err := io.Copy(worker.conn, io.MultiReader(bytes.NewReader(header[:]), bytes.NewReader(archive)))
	for count := 0; err == nil; count++ {
		_, err = io.ReadFull(worker.conn, result[:])
		if err != nil || !bytes.Equal(result[:16], header[:16]) || binary.BigEndian.Uint16(result[16:]) != 257 {
			break
		}
		if call == nil || count >= 8 {
			err = errors.New("worker SDK unavailable")
			break
		}
		err = worker.respondToCall(call)
	}
	if err != nil || !bytes.Equal(result[:16], header[:16]) {
		worker.Close()
		return -1, errors.New("local CodeBuild worker response unavailable")
	}
	status := binary.BigEndian.Uint16(result[16:])
	if status > 512 && status <= 767 && catalog.BuildHasInstall(ctx) {
		return int(status - 512), catalog.ErrBuildInstall
	}
	if status > 255 {
		return -1, errors.New("local CodeBuild worker failed")
	}
	return int(status), nil
}

func (worker *BuildWorker) respondToCall(call catalog.BuildCall) error {
	var size uint32
	if binary.Read(worker.conn, binary.BigEndian, &size) != nil {
		return errors.New("missing worker request length")
	}
	// Only single-object S3 traffic gets the source ZIP budget. Keep the
	// existing limits for JSON, and verify the tag independently of the guest.
	object := size&0x80000000 != 0
	size &= 0x7fffffff
	requestLimit, responseLimit := 16<<10, maxWorkerResponse
	if object {
		requestLimit, responseLimit = catalog.MaxBuildSourceBytes+2048, catalog.MaxBuildSourceBytes+1
	}
	if size == 0 || size > uint32(requestLimit) {
		return errors.New("bad worker request length")
	}
	input := make([]byte, size)
	if _, err := io.ReadFull(worker.conn, input); err != nil {
		return err
	}
	_, rest, _ := bytes.Cut(input, []byte{'\n'})
	target, _, _ := bytes.Cut(rest, []byte{'\n'})
	if object != (string(target) == "S3.GetObject" || string(target) == "S3.PutObject") {
		return errors.New("mismatched worker request type")
	}
	status, body := call(input)
	if status < 200 || status > 599 || len(body) == 0 || len(body) > responseLimit {
		return errors.New("invalid worker SDK response")
	}
	var reply [6]byte
	binary.BigEndian.PutUint16(reply[:], uint16(status))
	binary.BigEndian.PutUint32(reply[2:], uint32(len(body)))
	_, err := io.Copy(worker.conn, io.MultiReader(bytes.NewReader(reply[:]), bytes.NewReader(body)))
	return err
}
