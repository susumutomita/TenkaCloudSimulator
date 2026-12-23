package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// efsDataPrefix starts the local path to the files of an EFS file system:
// /_efs/{mount-target-id}/{access-point-id}/{path}, where a path that ends
// with / names a directory. It is a control of this simulator. AWS has no such
// API, and no NFS server exists here: EFS clients mount over NFS.
const efsDataPrefix = "/_efs/"

const (
	efsMaxFileBytes = 1 << 20  // one file, a local limit
	efsMaxDataBytes = 16 << 20 // metered size of all file systems of the simulator, a local limit
	efsMaxName      = 255      // bytes of a file name (Amazon EFS quotas)
	efsMaxDepth     = 1000     // directory levels (Amazon EFS quotas)
	efsObjectBytes  = 6 << 10  // metered size of an empty file or directory: 2 KiB of metadata and 4 KiB of data
	efsNobody       = 65534    // identity a squashed root user gets, a simulator choice
)

// efsFileSchema stores files and directories. The root directory of a file
// system is no row: it exists while the file system does and belongs to root
// with mode 0755. Content is NULL for a directory. The keys make an entry
// without its file system or its directory impossible, and metered is derived
// from the content as the EFS guide meters objects, so no size can be stale.
const efsFileSchema = `
CREATE TABLE IF NOT EXISTS aws_efs_files(
 file_system TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 path TEXT NOT NULL, parent TEXT,
 uid INTEGER NOT NULL, gid INTEGER NOT NULL, mode INTEGER NOT NULL, modified TEXT NOT NULL,
 metered INTEGER NOT NULL GENERATED ALWAYS AS (2048 + max(4096, (coalesce(length(content), 0) + 4095) / 4096 * 4096)) STORED,
 content BLOB,
 PRIMARY KEY(file_system, path),
 FOREIGN KEY(file_system, parent) REFERENCES aws_efs_files(file_system, path));
CREATE INDEX IF NOT EXISTS aws_efs_files_parent ON aws_efs_files(file_system, parent, path);
`

// efsMeteredSize is the metered size of a file system: its root directory and
// every stored file and directory.
func efsMeteredSize(db querier, arn string) (int64, error) {
	var size int64
	err := db.QueryRow("SELECT ? + coalesce(sum(metered), 0) FROM aws_efs_files WHERE file_system=?", efsObjectBytes, arn).Scan(&size)
	return size, err
}

// efsRefusal answers a request to a file with the error an NFS client's system
// call would report.
type efsRefusal struct{ errno, message string }

func (r *efsRefusal) Error() string { return r.errno + ": " + r.message }

func efsRefuse(errno, format string, args ...any) error {
	return &efsRefusal{errno: errno, message: fmt.Sprintf(format, args...)}
}

var efsRefusalStatus = map[string]int{
	"EACCES": 403, "EPERM": 403, "ENOENT": 404, "EEXIST": 409, "EISDIR": 409, "ENOTDIR": 409, "ENOTEMPTY": 409, "EBUSY": 409,
	"EINVAL": 400, "ENAMETOOLONG": 400, "ENOTSUP": 405, "EFBIG": 413, "ENOSPC": 507,
}

// efsUser is the POSIX identity one request acts with. groups holds its group
// first, then its secondary groups.
type efsUser struct {
	uid    int64
	groups []int64
	root   bool // passes every permission check
}

// may reports whether the mode bits want (4 read, 2 write, 1 execute) of an
// entry are granted to the user.
func (u efsUser) may(n efsNode, want int64) bool {
	bits := n.mode
	if u.uid == n.uid {
		bits >>= 6
	} else if slices.Contains(u.groups, n.gid) {
		bits >>= 3
	}
	return u.root || bits&want == want
}

// efsNode is one file or directory, without its content.
type efsNode struct {
	path                 string
	uid, gid, mode, size int64
	directory            bool
	modified             string
}

// squash takes the root identity away.
func (u *efsUser) squash() {
	if u.uid == 0 {
		u.uid = efsNobody
	}
	for i, gid := range u.groups {
		if gid == 0 {
			u.groups[i] = efsNobody
		}
	}
}

func (n efsNode) describe() map[string]any {
	out := map[string]any{"name": n.path[strings.LastIndex(n.path, "/")+1:], "type": "file", "size": n.size,
		"uid": n.uid, "gid": n.gid, "mode": fmt.Sprintf("%04o", n.mode), "modified": n.modified}
	if n.directory {
		out["type"] = "directory"
		delete(out, "size")
	}
	return out
}

// efsFileRequest is one decoded request to the local file path.
type efsFileRequest struct {
	method             string
	mountTarget, point string
	names              []string // path below the access point's root directory
	directory          bool     // the path ends with /
	uid, gid           *int64   // identity the client states
	content            []byte
	tls                bool
}

// efsReply is the answer of a successful request.
type efsReply struct {
	status  int
	entries []any // of a listed directory; nil otherwise
	content []byte
}

// serveEFSFiles reads, writes, lists and deletes files behind the local token
// perimeter. It answers a refusal with the errno name an NFS client would get.
func (e *Engine) serveEFSFiles(w http.ResponseWriter, r *http.Request) bool {
	service := efs.IAMPrefix
	bindings := e.bySigning[service]
	if len(bindings) == 0 || !strings.HasPrefix(r.URL.Path, efsDataPrefix) || restService(r) != service || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: bindings[0], op: bindings[0].ops["DescribeFileSystems"], principal: principal, ctx: r.Context(), header: r.Header, w: w}
	var reply efsReply
	var err error
	if q.region, err = e.region(r, q.b); err == nil {
		var in efsFileRequest
		if in, err = efsReadFileRequest(w, r); err == nil {
			reply, err = q.efsFile(in)
		}
	}
	var refused *efsRefusal
	switch {
	case errors.As(err, &refused):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(efsRefusalStatus[refused.errno])
		_ = json.NewEncoder(w).Encode(map[string]string{"error": refused.errno, "message": refused.message})
	case err != nil:
		e.fail(w, q.b, q.op, err)
	case reply.entries != nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": reply.entries})
	default:
		if reply.status == http.StatusOK {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.WriteHeader(reply.status)
		_, _ = w.Write(reply.content)
	}
	return true
}

func efsReadFileRequest(w http.ResponseWriter, r *http.Request) (efsFileRequest, error) {
	in := efsFileRequest{method: r.Method, tls: r.TLS != nil}
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "GET, PUT, DELETE")
		return in, efsRefuse("ENOTSUP", "Use GET to read or list, PUT to write or make a directory, and DELETE.")
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), efsDataPrefix), "/")
	if len(parts) < 3 {
		return in, efsRefuse("EINVAL", "Use %s{mount-target-id}/{access-point-id}/{path}; a path that ends with / names a directory.", efsDataPrefix)
	}
	in.mountTarget, in.point, in.names = parts[0], parts[1], parts[2:]
	if last := len(in.names) - 1; in.names[last] == "" {
		in.names, in.directory = in.names[:last], true
	}
	if len(in.names) > efsMaxDepth {
		return in, efsRefuse("ENAMETOOLONG", "A path has at most %d levels.", efsMaxDepth)
	}
	for i, escaped := range in.names {
		name, err := url.PathUnescape(escaped)
		if err != nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || !utf8.ValidString(name) {
			return in, efsRefuse("EINVAL", "Every name in the path must be a UTF-8 file name other than . and .., without / and NUL.")
		}
		if len(name) > efsMaxName {
			return in, efsRefuse("ENAMETOOLONG", "A file name has at most %d bytes.", efsMaxName)
		}
		in.names[i] = name
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return in, efsRefuse("EINVAL", "The query is malformed.")
	}
	for key, values := range query {
		id, err := strconv.ParseUint(values[0], 10, 32)
		if key != "uid" && key != "gid" || len(values) != 1 || err != nil {
			return in, efsRefuse("EINVAL", "The query takes only uid and gid, each once, as numeric POSIX IDs.")
		}
		number := int64(id)
		if key == "uid" {
			in.uid = &number
		} else {
			in.gid = &number
		}
	}
	in.content, err = io.ReadAll(MaxBytesReader(w, r.Body, efsMaxFileBytes))
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return in, efsRefuse("EFBIG", "The simulator stores at most %d bytes in one file.", efsMaxFileBytes)
	}
	if err != nil {
		return in, efsRefuse("EINVAL", "The request body could not be read.")
	}
	if len(in.content) > 0 && (in.method != http.MethodPut || in.directory) {
		return in, efsRefuse("EINVAL", "Only PUT of a file takes a body.")
	}
	return in, nil
}

// efsFile serves one request as one mount and one file operation in one
// transaction, so a refusal undoes everything, the directory a mount makes
// included.
func (q *request) efsFile(in efsFileRequest) (efsReply, error) {
	var reply efsReply
	// The database has one connection, so the caller's identity policy is
	// read before the transaction.
	identity, err := q.swfPolicyView()
	if err != nil {
		return reply, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		m, err := efsScanMT(tx.QueryRow("SELECT "+efsMTColumns+" FROM aws_efs_mount_targets WHERE region=? AND id=?", q.region, in.mountTarget))
		if errors.Is(err, sql.ErrNoRows) {
			return efsRefuse("ENOENT", "Mount target %s does not exist in %s.", in.mountTarget, q.region)
		}
		if err != nil {
			return err
		}
		r, err := findARN(tx, efsModel, m.FileSystem)
		if err != nil {
			return err
		}
		fs, err := efsDecodeFS(r)
		if err != nil {
			return err
		}
		v := efsVolume{q: q, tx: tx, fs: fs, identity: identity, in: in}
		needed := []string{"ClientMount", "ClientWrite"}
		if in.method == http.MethodGet {
			needed = needed[:1]
		}
		for _, action := range needed {
			decision, err := v.decide(action)
			if err != nil {
				return err
			}
			q.w.Header().Set("X-Simulator-IAM-Decision", decision)
			if decision != "allowed" {
				return efsRefuse("EACCES", "elasticfilesystem:%s on %s: %s.", action, r.ID, decision)
			}
		}
		if err := v.mount(); err != nil {
			return err
		}
		reply, err = v.serve()
		return err
	})
	return reply, err
}

// efsVolume is a file system during one request: mounted through an access
// point, as one user.
type efsVolume struct {
	q        *request
	tx       *sql.Tx
	fs       efsFS
	identity swfPolicy
	in       efsFileRequest
	root     efsNode // the directory the client sees as /
	user     efsUser
}

// decide evaluates a client action on the file system as the EFS guide
// describes: an explicit deny in the caller's identity policy or in the file
// system policy wins, and an allow in either one is enough. An allow for the
// whole account is none, see efsPolicyStatements. The default file system
// policy allows every client everything.
func (v *efsVolume) decide(action string) (string, error) {
	action = v.q.b.spec.IAMPrefix + ":" + action
	identity, err := v.identity(action, v.fs.FileSystemArn)
	if err != nil {
		return "", err
	}
	policy := "allowed"
	if v.fs.Policy != "" {
		statements, err := efsPolicyStatements(v.fs.Policy, v.fs.FileSystemArn)
		if err != nil {
			return "", errors.New("stored Amazon EFS file system policy is invalid")
		}
		policy = latticeDecide(statements, v.q.e.cfg.Account, v.q.principal, action, v.fs.FileSystemArn, map[string]string{
			"aws:securetransport":                           strconv.FormatBool(v.in.tls),
			"elasticfilesystem:accesspointarn":              v.q.efsARN("access-point", v.in.point),
			"elasticfilesystem:accessedviamounttarget":      "true",
			"elasticfilesystem:accessedviaregionalendpoint": "false",
		})
	}
	switch {
	case identity != "allowed" && identity != "implicitDeny":
		return identity, nil
	case policy == "explicitDeny" || identity != "allowed":
		return policy, nil
	}
	return identity, nil
}

// mount applies the access point: its POSIX user replaces the client's, and
// its root directory becomes the client's /. A missing root directory is made
// from CreationInfo, as EFS does when a client mounts.
func (v *efsVolume) mount() error {
	r, found, err := v.q.efsRow(v.tx, "accessPoint", v.in.point)
	if err != nil {
		return err
	}
	if !found || r.Parent != v.fs.FileSystemId {
		return efsRefuse("ENOENT", "File system %s has no access point %s.", v.fs.FileSystemId, v.in.point)
	}
	var point struct {
		PosixUser *struct {
			Uid, Gid      int64
			SecondaryGids []int64
		}
		RootDirectory struct {
			Path         string
			CreationInfo *struct {
				OwnerUid, OwnerGid int64
				Permissions        string
			}
		}
	}
	if err := decodeDoc(r.Document, &point); err != nil {
		return errors.New("stored Amazon EFS access point is invalid")
	}
	switch {
	case point.PosixUser != nil:
		v.user = efsUser{uid: point.PosixUser.Uid, groups: append([]int64{point.PosixUser.Gid}, point.PosixUser.SecondaryGids...)}
	case v.in.uid != nil && v.in.gid != nil:
		v.user = efsUser{uid: *v.in.uid, groups: []int64{*v.in.gid}}
	default:
		return efsRefuse("EINVAL", "Access point %s enforces no POSIX user; state the client's with the query uid={uid}&gid={gid}.", r.ID)
	}
	if v.user.uid == 0 || slices.Contains(v.user.groups, 0) {
		decision, err := v.decide("ClientRootAccess")
		if err != nil {
			return err
		}
		if decision == "allowed" {
			v.user.root = v.user.uid == 0 || v.user.groups[0] == 0
		} else {
			v.user.squash()
		}
	}
	v.root = efsNode{mode: 0o755, directory: true}
	for _, name := range strings.Split(strings.TrimSuffix(point.RootDirectory.Path, "/"), "/")[1:] {
		path := v.root.path + "/" + name
		next, found, err := v.node(path)
		if err != nil {
			return err
		}
		if !found {
			made := point.RootDirectory.CreationInfo
			if made == nil {
				return efsRefuse("ENOENT", "The root directory of access point %s does not exist, and the access point has no CreationInfo to make it with.", r.ID)
			}
			mode, err := strconv.ParseInt(made.Permissions, 8, 64)
			if err != nil {
				return errors.New("stored Amazon EFS access point is invalid")
			}
			next = efsNode{path: path, uid: made.OwnerUid, gid: made.OwnerGid, mode: mode, directory: true}
			if err := v.add(v.root, next, nil); err != nil {
				return err
			}
		}
		if !next.directory {
			return efsRefuse("ENOTDIR", "The root directory of access point %s is a file.", r.ID)
		}
		v.root = next
	}
	if !v.user.may(v.root, 1) {
		return efsRefuse("EACCES", "User %d may not enter the root directory of access point %s.", v.user.uid, r.ID)
	}
	return nil
}

// serve performs the file operation below the mounted directory.
func (v *efsVolume) serve() (efsReply, error) {
	name := "/" + strings.Join(v.in.names, "/")
	missing := efsRefuse("ENOENT", "%s does not exist.", name)
	denied := efsRefuse("EACCES", "User %d may not do this with %s.", v.user.uid, name)
	dir, target, found := v.root, v.root, true
	for _, next := range v.in.names {
		if !found {
			return efsReply{}, missing
		}
		if !target.directory {
			return efsReply{}, efsRefuse("ENOTDIR", "%s leads through a file.", name)
		}
		if !v.user.may(target, 1) {
			return efsReply{}, denied
		}
		dir = target
		path := dir.path + "/" + next
		var err error
		if target, found, err = v.node(path); err != nil {
			return efsReply{}, err
		}
		target.path = path
	}
	if found && target.directory != v.in.directory {
		if target.directory {
			return efsReply{}, efsRefuse("EISDIR", "%s is a directory; name it with a / at the end.", name)
		}
		return efsReply{}, efsRefuse("ENOTDIR", "%s is a file; name it without a / at the end.", name)
	}
	switch {
	case v.in.method == http.MethodPut && !found:
		if !v.user.may(dir, 3) {
			return efsReply{}, denied
		}
		made := efsNode{path: target.path, uid: v.user.uid, gid: v.user.groups[0], mode: 0o644}
		if v.in.directory {
			made.directory, made.mode = true, 0o755
		}
		return efsReply{status: http.StatusCreated}, v.add(dir, made, v.in.content)
	case !found:
		return efsReply{}, missing
	case v.in.method == http.MethodPut && target.directory:
		return efsReply{}, efsRefuse("EEXIST", "%s exists.", name)
	case v.in.method == http.MethodPut:
		if !v.user.may(target, 2) {
			return efsReply{}, denied
		}
		if err := exactlyOne(v.tx.Exec("UPDATE aws_efs_files SET content=?, modified=? WHERE file_system=? AND path=?", v.in.content, v.now(), v.fs.FileSystemArn, target.path)); err != nil {
			return efsReply{}, err
		}
		return efsReply{status: http.StatusNoContent}, v.fits()
	case v.in.method == http.MethodDelete:
		return efsReply{status: http.StatusNoContent}, v.remove(dir, target, name)
	case !v.user.may(target, 4):
		return efsReply{}, denied
	case target.directory:
		entries, err := v.list(target)
		return efsReply{status: http.StatusOK, entries: entries}, err
	}
	reply := efsReply{status: http.StatusOK}
	err := v.tx.QueryRow("SELECT content FROM aws_efs_files WHERE file_system=? AND path=?", v.fs.FileSystemArn, target.path).Scan(&reply.content)
	return reply, err
}

func (v *efsVolume) now() string { return v.q.now().Format(time.RFC3339Nano) }

const efsNodeColumns = "path, uid, gid, mode, modified, content IS NULL, coalesce(length(content), 0)"

func efsScanNode(s scanner) (efsNode, error) {
	var n efsNode
	err := s.Scan(&n.path, &n.uid, &n.gid, &n.mode, &n.modified, &n.directory, &n.size)
	return n, err
}

func (v *efsVolume) node(path string) (efsNode, bool, error) {
	n, err := efsScanNode(v.tx.QueryRow("SELECT "+efsNodeColumns+" FROM aws_efs_files WHERE file_system=? AND path=?", v.fs.FileSystemArn, path))
	if errors.Is(err, sql.ErrNoRows) {
		return n, false, nil
	}
	return n, err == nil, err
}

// list describes the entries of a directory by name. The local size limit
// bounds their number.
func (v *efsVolume) list(dir efsNode) ([]any, error) {
	rows, err := v.tx.Query("SELECT "+efsNodeColumns+" FROM aws_efs_files WHERE file_system=? AND parent IS nullif(?, '') ORDER BY path", v.fs.FileSystemArn, dir.path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		n, err := efsScanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n.describe())
	}
	return out, rows.Err()
}

func (v *efsVolume) add(dir, n efsNode, content []byte) error {
	var stored any // NULL marks a directory
	if !n.directory {
		stored = content
	}
	if err := exactlyOne(v.tx.Exec("INSERT INTO aws_efs_files(file_system, path, parent, uid, gid, mode, modified, content) VALUES(?, ?, nullif(?, ''), ?, ?, ?, ?, ?)",
		v.fs.FileSystemArn, n.path, dir.path, n.uid, n.gid, n.mode, v.now(), stored)); err != nil {
		return err
	}
	return v.fits()
}

// fits refuses the write just made when it takes the stored files of all file
// systems beyond the local limit.
func (v *efsVolume) fits() error {
	var size int64
	if err := v.tx.QueryRow("SELECT sum(metered) FROM aws_efs_files").Scan(&size); err != nil {
		return err
	}
	if size > efsMaxDataBytes {
		return efsRefuse("ENOSPC", "The simulator stores at most %d metered bytes in all its file systems.", efsMaxDataBytes)
	}
	return nil
}

func (v *efsVolume) remove(dir, target efsNode, name string) error {
	if len(v.in.names) == 0 {
		return efsRefuse("EBUSY", "The root directory of a mount cannot be deleted through it.")
	}
	if !v.user.may(dir, 3) {
		return efsRefuse("EACCES", "User %d may not delete %s.", v.user.uid, name)
	}
	if dir.mode&0o1000 != 0 && !v.user.root && v.user.uid != target.uid && v.user.uid != dir.uid {
		return efsRefuse("EPERM", "The directory of %s has the sticky bit, so only an owner may delete it.", name)
	}
	if target.directory {
		entries, err := v.list(target)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return efsRefuse("ENOTEMPTY", "%s is not empty.", name)
		}
	}
	return exactlyOne(v.tx.Exec("DELETE FROM aws_efs_files WHERE file_system=? AND path=?", v.fs.FileSystemArn, target.path))
}
