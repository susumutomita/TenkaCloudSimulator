package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// The HLS data plane of AWS Elemental MediaPackage. An encoder PUTs MPEG-TS
// segments and playlists to the ingest URL of a channel and a player GETs
// playlists and segments from the URL of an origin endpoint, both under one
// path prefix of the ordinary authenticated listener. Segments are delivered
// as they arrived: only playlists are written anew.

const (
	mpStreamPath = "/_mediapackage/"
	mpIngestKind = "in/v2"
	mpEgressKind = "out/v1"
	// No IAM action exists for ingest or playback. An encoder needs the action
	// that would give it new ingest credentials, and a player the one that
	// tells it the URL.
	mpIngestAction = "mediapackage:RotateIngestEndpointCredentials"
	mpEgressAction = "mediapackage:DescribeOriginEndpoint"
)

// A segment belongs to a rendition once a media playlist lists it; until then
// rendition and what follows are NULL. Its content is in parts of mpPartBytes
// with the ids segment*mpParts and up, so a segment changes without its content
// and a player holds one part of it in memory. The ids of segments and the
// numbers of renditions are never used again: a URL keeps its content. owner is
// the seq of the channel's row.
const mpStreamSchema = `CREATE TABLE IF NOT EXISTS aws_mediapackage_channels(owner INTEGER PRIMARY KEY, renditions INTEGER NOT NULL, received_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_mediapackage_playlists(
	owner INTEGER NOT NULL, name TEXT NOT NULL, number INTEGER NOT NULL, state TEXT NOT NULL,
	PRIMARY KEY(owner,name), UNIQUE(owner,number)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS aws_mediapackage_segments(
	id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, name TEXT NOT NULL, length INTEGER NOT NULL, size INTEGER NOT NULL,
	received_ms INTEGER NOT NULL, digest BLOB NOT NULL, video INTEGER NOT NULL,
	rendition INTEGER, number INTEGER, source INTEGER, duration REAL, at_ms INTEGER, clock REAL, breaks INTEGER, markers TEXT);
CREATE TABLE IF NOT EXISTS aws_mediapackage_parts(id INTEGER PRIMARY KEY, content BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS aws_mediapackage_segment_names ON aws_mediapackage_segments(owner,name);
CREATE INDEX IF NOT EXISTS aws_mediapackage_segment_sizes ON aws_mediapackage_segments(owner,size);
CREATE INDEX IF NOT EXISTS aws_mediapackage_segment_unlisted ON aws_mediapackage_segments(owner,received_ms) WHERE rendition IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS aws_mediapackage_segment_numbers ON aws_mediapackage_segments(owner,rendition,number) WHERE rendition IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS aws_mediapackage_content AFTER DELETE ON aws_mediapackage_segments
BEGIN DELETE FROM aws_mediapackage_parts WHERE id>=OLD.id*256 AND id<OLD.id*256+256; END;
CREATE TRIGGER IF NOT EXISTS aws_mediapackage_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='mediapackage'
BEGIN
	DELETE FROM aws_mediapackage_channels WHERE owner=OLD.seq;
	DELETE FROM aws_mediapackage_playlists WHERE owner=OLD.seq;
	DELETE FROM aws_mediapackage_segments WHERE owner=OLD.seq;
END;`

// mpRendition is what is known of one media playlist of the encoder.
type mpRendition struct {
	Name   string `json:"-"`
	Number int64  `json:"-"`
	// Target is the longest EXT-X-TARGETDURATION it declared.
	Target      int64
	Independent bool
	Ended       bool
	Video       bool
	// Count and Breaks are the segments and discontinuities so far.
	Count, Breaks int64
	// Last, Digest and Source are the name, the SHA-256 digest and the encoder's
	// media sequence number of the last segment, End the time in milliseconds at
	// which it ends, and Clock the seconds of media so far.
	Last        string
	Digest      []byte
	Source, End int64
	Clock       float64
}

// mpRenditions reads the state of a channel: its multivariant playlist, nil
// before it arrived, and its renditions by name.
func mpRenditions(db querier, channel row) (*mpMaster, map[string]*mpRendition, error) {
	rows, err := db.Query("SELECT name, number, state FROM aws_mediapackage_playlists WHERE owner=?", channel.Seq)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var master *mpMaster
	renditions := map[string]*mpRendition{}
	for rows.Next() {
		var name, state string
		var number int64
		if err := rows.Scan(&name, &number, &state); err != nil {
			return nil, nil, err
		}
		if name == mpParentFile {
			master = &mpMaster{}
			err = json.Unmarshal([]byte(state), master)
		} else {
			renditions[name] = &mpRendition{Name: name, Number: number}
			err = json.Unmarshal([]byte(state), renditions[name])
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return master, renditions, rows.Err()
}

func mpSavePlaylist(tx *sql.Tx, channel row, name string, number int64, state any) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_mediapackage_playlists(owner,name,number,state) VALUES(?,?,?,?) ON CONFLICT(owner,name) DO UPDATE SET state=excluded.state", channel.Seq, name, number, string(encoded))
	return err
}

// mpFail is an answer that stores or delivers nothing.
func mpFail(status int, format string, args ...any) error {
	code := strings.ReplaceAll(http.StatusText(status), " ", "")
	switch status {
	case http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		code += "Exception"
	case http.StatusUnprocessableEntity:
		code = "UnprocessableEntityException"
	case http.StatusNotImplemented:
		code = "UnknownOperationException"
	}
	return mtFail(status, code, format, args...)
}

// mpAddress is the resource and file of one data plane path:
// /_mediapackage/{region}/{in/v2 or out/v1}/{ID}/{generation}/{file}. The ID
// is base64url, because an encoder expands a % in its URL.
type mpAddress struct{ region, kind, id, generation, file string }

func mpAddressOf(path string) (mpAddress, bool) {
	// A ManifestName may have a slash; the endpoint then says why it is not
	// delivered.
	parts := strings.SplitN(strings.TrimPrefix(path, mpStreamPath), "/", 6)
	if len(parts) != 6 {
		return mpAddress{}, false
	}
	id, err := base64.RawURLEncoding.DecodeString(parts[3])
	a := mpAddress{region: parts[0], kind: parts[1] + "/" + parts[2], id: string(id), generation: parts[4], file: parts[5]}
	return a, err == nil && a.id != "" && !strings.Contains(a.id, "/") && (a.kind == mpIngestKind || a.kind == mpEgressKind)
}

// mpGeneration tells a resource from an earlier one with the same ID.
func mpGeneration(r row) string {
	sum := sha256.Sum256([]byte(r.ARN + "\x00" + strconv.FormatInt(r.Seq, 10)))
	return hex.EncodeToString(sum[:16])
}

// mpStreamURL is the address of a file of r, when the listener that accepted
// this request is one the caller can reach again.
func (q *request) mpStreamURL(r row, kind, file string) (string, bool) {
	origin, ok := loopbackOrigin(q.ctx, q.tls)
	return origin + mpStreamPath + r.Region + "/" + kind + "/" + base64.RawURLEncoding.EncodeToString([]byte(r.ID)) + "/" + mpGeneration(r) + "/" + file, ok
}

// mpChannelView adds the ingest endpoint of a channel. Its credentials are the
// simulator's own, so Username and Password are absent.
func (q *request) mpChannelView(r row, doc map[string]any) {
	if url, ok := q.mpStreamURL(r, mpIngestKind, strings.TrimSuffix(mpParentFile, ".m3u8")); ok {
		doc["HlsIngest"] = map[string]any{"IngestEndpoints": []any{map[string]any{"Id": mpGeneration(r), "Url": url}}}
	}
}

func (e *Engine) mpStreamBinding(r *http.Request) *binding {
	if strings.HasPrefix(r.URL.Path, mpStreamPath) && r.Header.Get("X-Amz-Target") == "" {
		for _, b := range e.bySigning[mpModel] {
			if b.spec.Model == mpModel {
				return b
			}
		}
	}
	return nil
}

func (e *Engine) serveMediaPackageStream(w http.ResponseWriter, r *http.Request) bool {
	b := e.mpStreamBinding(r)
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	err := e.mpStream(w, r, b)
	var refused *mtFailure
	var f *fault
	switch {
	case err == nil:
	case errors.As(err, &refused):
		mtWrite(w, refused)
	case errors.As(err, &f) && f.kind == "denied":
		mtWrite(w, mtFail(http.StatusForbidden, "ForbiddenException", "%s", f.message))
	case errors.As(err, &f):
		mtWrite(w, mtFail(http.StatusBadRequest, "BadRequest", "%s", f.message))
	default:
		mtWrite(w, mtFail(http.StatusInternalServerError, "InternalServerErrorException", "Simulator media state operation failed."))
	}
	return true
}

func (e *Engine) mpStream(w http.ResponseWriter, r *http.Request, b *binding) error {
	address, ok := mpAddressOf(r.URL.Path)
	if !ok || !slices.Contains(e.cfg.Regions, address.region) {
		return mpFail(http.StatusNotFound, "This is not an ingest or origin endpoint URL.")
	}
	region, err := e.region(r, b)
	if err != nil {
		return err
	}
	if stated := r.Header.Get("Authorization") + r.Header.Get("X-Simulator-Region"); stated != "" && region != address.region {
		return mpFail(http.StatusBadRequest, "The Region of the request and of the URL disagree.")
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: b, region: address.region, principal: principal, ctx: r.Context(), tls: r.TLS != nil, header: r.Header, w: w}
	// Decided on the ARN alone, so a caller without the permission does not
	// learn whether the resource exists.
	if address.kind == mpIngestKind {
		if err := q.authorizeAction(mpIngestAction, q.mpARN(mpModel, "channels", address.id)); err != nil {
			return err
		}
		channel, err := q.mpAddressed("channel", address)
		if err != nil {
			return err
		}
		return q.mpIngest(w, r, channel, address.file)
	}
	if err := q.authorizeAction(mpEgressAction, q.mpARN(mpModel, "origin_endpoints", address.id)); err != nil {
		return err
	}
	endpoint, err := q.mpAddressed("originEndpoint", address)
	if err != nil {
		return err
	}
	return q.mpDeliver(w, r, endpoint, address.file)
}

func (q *request) mpAddressed(kind string, address mpAddress) (row, error) {
	r, err := findBy(q.e.store.db, mpModel, q.region, kind, "", address.id, "id")
	if errors.Is(err, sql.ErrNoRows) || err == nil && mpGeneration(r) != address.generation {
		return row{}, mpFail(http.StatusNotFound, "The resource of this URL does not exist; read its URL again.")
	}
	return r, err
}
