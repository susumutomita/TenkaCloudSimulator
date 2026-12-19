package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"strconv"
)

// BuildProjectReader reads from one authoritative project store, never a
// fallback. A missing project returns sql.ErrNoRows. Only the build snapshot
// is retained, just as for a project in the native catalog.
type BuildProjectReader func(context.Context, string, string) (map[string]any, error)

func (q *request) cbLookupProject(tx *sql.Tx, name string) (row, error) {
	read := q.e.cfg.BuildProject
	if read == nil {
		return findBy(tx, codeBuildModel, q.region, "project", "", name, "name")
	}
	project, err := read(q.ctx, q.region, name)
	if err != nil {
		return row{}, err
	}
	arn := q.cbProjectARN(name)
	created, ok := Number(project["created"])
	if !ok || created <= 0 || dataText(project["arn"]) != arn || dataText(project["name"]) != name {
		return row{}, cbInvalid("The delegated project identity is invalid.")
	}
	// Native SQLite sequence numbers are positive. A recreated project gets
	// its own counter and pages. Updating the project keeps the original ones.
	fingerprint := sha256.Sum256([]byte(arn + "\x00" + strconv.FormatFloat(created, 'g', -1, 64)))
	seq := int64(binary.BigEndian.Uint64(fingerprint[:]) | (1 << 63))
	return row{Seq: seq, Name: name, ARN: arn, Document: project}, nil
}
