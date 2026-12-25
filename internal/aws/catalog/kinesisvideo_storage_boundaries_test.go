package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/kinesisvideo"
)

const videoFragmentTable = "aws_kinesisvideo_fragments"

type videoStorageFixture struct {
	owner, peer     *harness
	stream, sibling row
	first, last     kinesisReceipt
	clip            []byte
}

func newVideoStorageFixture(t *testing.T) videoStorageFixture {
	t.Helper()
	h, peer := newHarness(t, kinesisVideo), newHarness(t, kinesisVideo)
	clip := videoClip(t)
	stream := videoStream(t, h, "camera", 2)
	sibling := videoStream(t, h, "sibling", 24)
	first := videoSaved(t, h, stream, clip, 100)
	videoSaved(t, h, sibling, clip, 200)
	videoSaved(t, peer, videoStream(t, peer, "camera", 2), clip, 300)
	h.now = h.now.Add(time.Hour)
	last := videoSaved(t, h, stream, clip, 400)
	return videoStorageFixture{h, peer, stream, sibling, first, last, clip}
}

func (f videoStorageFixture) checkCursor(t *testing.T) {
	t.Helper()
	all := videoBlocks(t, f.owner, f.stream, "")
	next := videoBlocks(t, f.owner, f.stream, f.first.cursor)
	clip, err := kinesisvideo.ParseFragment(f.clip)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range []kinesisReceipt{f.first, f.last} {
		expected, err := clip.MediaChunk(strconv.FormatInt(r.number, 10), kinesisSeconds(r.producerMS), kinesisSeconds(r.serverMS), r.cursor, strconv.FormatInt(f.last.serverMS-r.serverMS, 10))
		if err != nil || len(all) != 2 || !bytes.Equal(all[i], expected) {
			t.Fatalf("saved fragment %d did not preserve its bytes and receipt", i)
		}
	}
	if !bytes.Contains(all[0], []byte(f.first.cursor)) ||
		len(next) != 1 || !bytes.Equal(all[1], next[0]) || !bytes.Contains(next[0], []byte(f.last.cursor)) ||
		len(videoBlocks(t, f.owner, f.stream, f.last.cursor)) != 0 {
		t.Fatal("repaired stream did not return its two original ordered chunks and exclusive continuation")
	}
}

func videoStorageAuthorizer(t *testing.T, db *sql.DB, fn func(sqlite3.AuthorizerActionCode, string, string, string, string) sqlite3.AuthorizerReturnCode) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(c any) error { return c.(driver.Conn).Raw().SetAuthorizer(fn) }); err != nil {
		t.Fatal(err)
	}
}

func TestKinesisStorageReadAndSaveRollback(t *testing.T) {
	// The first camera fragment expires exactly now. Every operation below
	// must roll back its real DELETE when a later read, INSERT or COMMIT fails.
	for _, tc := range []struct {
		name          string
		save, zero    bool
		action        sqlite3.AuthorizerActionCode
		table, column string
	}{
		{"read-current-cursor", false, false, sqlite3.AUTH_READ, videoFragmentTable, "digest"},
		{"read-page", false, false, sqlite3.AUTH_READ, videoFragmentTable, "media"},
		{"read-commit", false, false, sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
		{"save-budget", true, false, sqlite3.AUTH_READ, videoFragmentTable, "media"},
		{"save-insert", true, false, sqlite3.AUTH_INSERT, videoFragmentTable, ""},
		{"save-stored-receipt", true, false, sqlite3.AUTH_READ, videoFragmentTable, "cursor"},
		{"save-commit", true, false, sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
		{"zero-retention-commit", true, true, sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h, target := f.owner, f.stream
			if tc.zero {
				target = videoStream(t, h, "preview", 0)
			}
			h.now = h.now.Add(time.Hour)
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			var removed, inserted, refused bool
			videoHook(t, h.db, func(op sqlite3.AuthorizerActionCode, _, table string, id int64) {
				if table == videoFragmentTable {
					if op == sqlite3.AUTH_DELETE && id == f.first.number {
						removed = true
					}
					if op == sqlite3.AUTH_INSERT {
						inserted = true
					}
				}
			})
			videoStorageAuthorizer(t, h.db, func(op sqlite3.AuthorizerActionCode, table, col, _, _ string) sqlite3.AuthorizerReturnCode {
				if removed && op == tc.action && table == tc.table && (tc.column == "" || tc.column == col) {
					refused = true
					return sqlite3.AUTH_DENY
				}
				return sqlite3.AUTH_OK
			})
			var err error
			if tc.save {
				var receipt kinesisReceipt
				receipt, err = h.engine.saveVideoFragment(t.Context(), target, 700, f.clip)
				if receipt != (kinesisReceipt{}) {
					t.Fatalf("uncommitted receipt %+v", receipt)
				}
			} else {
				cursor := ""
				if tc.name == "read-current-cursor" {
					cursor = f.last.cursor
				}
				var chunks [][]byte
				chunks, err = h.engine.readVideoFragments(t.Context(), target, cursor)
				if chunks != nil {
					t.Fatal("returned uncommitted read")
				}
			}
			videoStorageAuthorizer(t, h.db, nil)
			videoHook(t, h.db, nil)
			wantInsert := tc.name == "save-stored-receipt" || tc.name == "save-commit"
			if !removed || !refused || inserted != wantInsert || !errors.Is(err, sqlite3.AUTH) {
				t.Fatalf("expired delete=%t, staged insert=%t, refusal=%t, error=%v", removed, inserted, refused, err)
			}
			videoReopen(t, h)
			videoSame(t, "reopened owner and sibling", before, videoFrame(t, h.db))
			videoSame(t, "peer", other, videoFrame(t, f.peer.db))
			if tc.save {
				got, err := h.engine.saveVideoFragment(t.Context(), target, 700, f.clip)
				if err != nil {
					t.Fatal(err)
				}
				if tc.zero {
					if got.cursor != "" || got.number != 0 || len(videoBlocks(t, h, target, "")) != 0 {
						t.Fatal("zero retention persisted media")
					}
				} else {
					later := videoBlocks(t, h, target, f.last.cursor)
					if got.number <= f.last.number || len(later) != 1 || !bytes.Contains(later[0], []byte(got.cursor)) {
						t.Fatal("repaired upload unavailable")
					}
				}
			}
			retained := videoBlocks(t, h, f.stream, "")
			if len(retained) < 1 || !bytes.Contains(retained[0], []byte(f.last.cursor)) || bytes.Contains(retained[0], []byte(f.first.cursor)) {
				t.Fatal("incorrect surviving media after repair")
			}
			_, err = h.engine.readVideoFragments(t.Context(), f.stream, f.first.cursor)
			videoError(t, err, "InvalidArgumentException")
			videoSame(t, "peer after retry", other, videoFrame(t, f.peer.db))
		})
	}
}

func TestKinesisStorageCurrentOwner(t *testing.T) {
	for _, tc := range []struct {
		field  string
		value  any
		reason string
	}{
		{"StreamARN", "different", "stream identity is inconsistent"}, {"StreamName", "different", "stream identity is inconsistent"},
		{"Status", "CREATING", "InvalidArgumentException"}, {"KmsKeyId", "custom-key", "InvalidArgumentException"},
		{"DataRetentionInHours", "2", "invalid persisted media retention"}, {"DataRetentionInHours", -1, "invalid persisted media retention"},
		{"DataRetentionInHours", 1.5, "invalid persisted media retention"}, {"DataRetentionInHours", 87601, "invalid persisted media retention"},
	} {
		t.Run(fmt.Sprintf("%s-%v", tc.field, tc.value), func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h := f.owner
			var original string
			if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", f.stream.ARN).Scan(&original); err != nil {
				t.Fatal(err)
			}
			videoSQL(t, h.db, "UPDATE aws_catalog_resources SET document=json_set(document,?,?) WHERE arn=?", "$."+tc.field, tc.value, f.stream.ARN)
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			got, saveErr := h.engine.saveVideoFragment(t.Context(), f.stream, 500, f.clip)
			page, readErr := h.engine.readVideoFragments(t.Context(), f.stream, "")
			if got != (kinesisReceipt{}) || page != nil {
				t.Fatal("invalid stored owner exposed media")
			}
			for _, err := range []error{saveErr, readErr} {
				if tc.reason == "InvalidArgumentException" {
					videoError(t, err, tc.reason)
				} else if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("unexpected validation result %v", err)
				}
			}
			videoReopen(t, h)
			videoSame(t, "refused owner", before, videoFrame(t, h.db))
			videoSQL(t, h.db, "UPDATE aws_catalog_resources SET document=? WHERE arn=?", original, f.stream.ARN)
			f.checkCursor(t)
			videoSame(t, "private peer", other, videoFrame(t, f.peer.db))
		})
	}
}

func TestKinesisStorageCorruptLaterFragment(t *testing.T) {
	for _, fault := range []string{"digest", "producer-time", "media-with-valid-digest", "cursor", "expiry", "generation"} {
		t.Run(fault, func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h := f.owner
			var media, digest []byte
			var expires int64
			if err := h.db.QueryRow("SELECT media,digest,expires_ms FROM aws_kinesisvideo_fragments WHERE number=?", f.last.number).Scan(&media, &digest, &expires); err != nil {
				t.Fatal(err)
			}
			const prefix = "UPDATE aws_kinesisvideo_fragments SET "
			switch fault {
			case "digest":
				videoSQL(t, h.db, prefix+"digest=zeroblob(32) WHERE number=?", f.last.number)
			case "producer-time":
				videoSQL(t, h.db, prefix+"producer_ms=-1 WHERE number=?", f.last.number)
			case "media-with-valid-digest":
				truncated := media[:10]
				videoSQL(t, h.db, prefix+"media=?,digest=? WHERE number=?", truncated, f.last.digest(f.stream, truncated), f.last.number)
			case "cursor":
				videoSQL(t, h.db, prefix+"cursor='short' WHERE number=?", f.last.number)
			case "expiry":
				videoSQL(t, h.db, prefix+"expires_ms=expires_ms-1 WHERE number=?", f.last.number)
			case "generation":
				videoSQL(t, h.db, prefix+"owner_seq=owner_seq+1 WHERE number=?", f.last.number)
			}
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			for _, cursor := range []string{"", f.first.cursor} {
				got, err := h.engine.readVideoFragments(t.Context(), f.stream, cursor)
				if got != nil || err == nil {
					t.Fatalf("partial or successful read after %s", fault)
				}
			}
			if fault == "digest" || fault == "producer-time" {
				got, err := h.engine.readVideoFragments(t.Context(), f.stream, f.last.cursor)
				if got != nil || err == nil || !strings.Contains(err.Error(), "inconsistent Kinesis continuation fragment") {
					t.Fatalf("corrupt continuation accepted: %v", err)
				}
			}
			if fault == "expiry" || fault == "generation" {
				got, err := h.engine.saveVideoFragment(t.Context(), f.sibling, 600, f.clip)
				if err == nil || !strings.Contains(err.Error(), "inconsistent Kinesis fragment retention") || got != (kinesisReceipt{}) {
					t.Fatalf("invalid retention admitted sibling ingest: %v", err)
				}
				if len(videoBlocks(t, h, f.sibling, "")) != 1 {
					t.Fatal("sibling read consulted another stream")
				}
			}
			videoReopen(t, h)
			videoSame(t, "corrupt row retained without partial effects", before, videoFrame(t, h.db))
			videoSQL(t, h.db, prefix+"media=?,digest=?,cursor=?,producer_ms=?,owner_seq=?,expires_ms=? WHERE number=?", media, digest, f.last.cursor, f.last.producerMS, f.stream.Seq, expires, f.last.number)
			f.checkCursor(t)
			videoSame(t, "peer", other, videoFrame(t, f.peer.db))
		})
	}
}

func TestKinesisStorageClockAndIdentityBoundaries(t *testing.T) {
	f := newVideoStorageFixture(t)
	h := f.owner
	before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
	for _, tc := range []struct {
		now   time.Time
		start int64
		code  string
	}{
		{h.now, -1, "InvalidArgumentException"}, {time.UnixMilli(-1), 0, ""}, {time.UnixMilli(math.MaxInt64), 0, ""},
	} {
		timeBefore := h.now
		h.now = tc.now
		got, err := h.engine.saveVideoFragment(t.Context(), f.stream, tc.start, f.clip)
		h.now = timeBefore
		if got != (kinesisReceipt{}) || err == nil {
			t.Fatal("invalid clock published a receipt")
		}
		if tc.code != "" {
			videoError(t, err, tc.code)
		} else if err.Error() != "invalid local server time" {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, code string
		change     func(*row)
	}{
		{"wrong-region", "ResourceNotFoundException", func(r *row) { r.Region = "ap-northeast-1" }},
		{"wrong-generation", "ResourceNotFoundException", func(r *row) { r.Seq = f.sibling.Seq }},
		{"foreign-service", "", func(r *row) { r.Service = "other" }}, {"foreign-kind", "", func(r *row) { r.Kind = "other" }},
		{"missing-generation", "", func(r *row) { r.Seq = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.stream
			tc.change(&r)
			got, err := h.engine.saveVideoFragment(t.Context(), r, 0, f.clip)
			blocks, readErr := h.engine.readVideoFragments(t.Context(), r, f.first.cursor)
			if got != (kinesisReceipt{}) || blocks != nil {
				t.Fatal("wrong owner returned data")
			}
			for _, e := range []error{err, readErr} {
				if tc.code != "" {
					videoError(t, e, tc.code)
				} else if e == nil || e.Error() != "invalid Kinesis Video Streams owner" {
					t.Fatalf("unexpected owner result: %v", e)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := h.engine.saveVideoFragment(ctx, f.stream, 0, f.clip)
	blocks, readErr := h.engine.readVideoFragments(ctx, f.stream, f.first.cursor)
	if got != (kinesisReceipt{}) || blocks != nil || !errors.Is(err, context.Canceled) || !errors.Is(readErr, context.Canceled) {
		t.Fatal("canceled admission published a result")
	}
	videoReopen(t, h)
	videoSame(t, "owner and sibling", before, videoFrame(t, h.db))
	videoSame(t, "peer", other, videoFrame(t, f.peer.db))
	f.checkCursor(t)
	videoSame(t, "successful read", before, videoFrame(t, h.db))
}

func TestKinesisStorageRetentionWriteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		expired       bool
	}{
		{"expired-delete-refused", "BEFORE DELETE ON aws_kinesisvideo_fragments BEGIN SELECT RAISE(ABORT,'expired delete unavailable'); END", true},
		{"expired-delete-ignored", "BEFORE DELETE ON aws_kinesisvideo_fragments BEGIN SELECT RAISE(IGNORE); END", true},
		{"deadline-update-refused", "BEFORE UPDATE OF expires_ms ON aws_kinesisvideo_fragments BEGIN SELECT RAISE(ABORT,'deadline update unavailable'); END", false},
		{"later-delete-refused", "BEFORE DELETE ON aws_kinesisvideo_fragments BEGIN SELECT RAISE(ABORT,'zero retention cleanup refused'); END", false},
		{"later-delete-ignored", "BEFORE DELETE ON aws_kinesisvideo_fragments BEGIN SELECT RAISE(IGNORE); END", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h := f.owner
			if tc.expired {
				h.now = h.now.Add(time.Hour)
			}
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			videoSQL(t, h.db, "CREATE TEMP TRIGGER refuse_video_retention "+tc.trigger)
			update := func() reply {
				return h.rest("kinesisvideo", "POST", "/updateDataRetention", map[string]any{"StreamARN": f.stream.ARN, "CurrentVersion": f.stream.Document["Version"], "Operation": "DECREASE_DATA_RETENTION", "DataRetentionChangeInHours": 2})
			}
			h.faults = nil // The hook counts the writes of one request.
			var deadlineChanges int
			videoHook(t, h.db, func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
				if op == sqlite3.AUTH_UPDATE && table == videoFragmentTable {
					deadlineChanges++
				}
			})
			out := update()
			videoHook(t, h.db, nil)
			if out.status != 500 || out.raw == "" || strings.Contains(out.raw, f.first.cursor) {
				t.Fatalf("unexpected refusal %d %s", out.status, out.raw)
			}
			if strings.HasPrefix(tc.name, "later-") && deadlineChanges != 2 {
				t.Fatalf("saw %d staged deadline replacements", deadlineChanges)
			}
			videoReopen(t, h)
			videoSame(t, "failed retention change", before, videoFrame(t, h.db))
			expect(t, update(), 200, "")
			if len(videoBlocks(t, h, f.stream, "")) != 0 || len(videoBlocks(t, h, f.sibling, "")) != 1 {
				t.Fatal("repaired zero retention did not remove exactly the selected media")
			}
			_, err := h.engine.readVideoFragments(t.Context(), f.stream, f.last.cursor)
			videoError(t, err, "InvalidArgumentException")
			videoSame(t, "peer", other, videoFrame(t, f.peer.db))
		})
	}
}

func TestKinesisStorageCreationClockRepair(t *testing.T) {
	for _, invalid := range []int64{0, math.MaxInt64} {
		t.Run(strconv.FormatInt(invalid, 10), func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h := f.owner
			var clock int64
			if err := h.db.QueryRow("SELECT last_ms FROM aws_kinesisvideo_creation_clock WHERE singleton=1").Scan(&clock); err != nil {
				t.Fatal(err)
			}
			videoSQL(t, h.db, "UPDATE aws_kinesisvideo_creation_clock SET last_ms=?", invalid)
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			out := h.rest("kinesisvideo", "POST", "/createStream", map[string]any{"StreamName": "new-camera", "DataRetentionInHours": 24})
			if out.status != 500 || out.body["StreamARN"] != nil {
				t.Fatalf("invalid creation clock returned %d %v", out.status, out.body)
			}
			videoReopen(t, h)
			videoSame(t, "failed allocation", before, videoFrame(t, h.db))
			videoSQL(t, h.db, "UPDATE aws_kinesisvideo_creation_clock SET last_ms=?", clock)
			created := videoStream(t, h, "new-camera", 24)
			expected := max(clock+1, h.now.UnixMilli())
			if !strings.HasSuffix(created.ARN, "/"+strconv.FormatInt(expected, 10)) {
				t.Fatalf("unexpected repaired physical ARN %s", created.ARN)
			}
			f.checkCursor(t)
			videoSame(t, "private peer", other, videoFrame(t, f.peer.db))
		})
	}
}

func TestKinesisStorageStartupDependencies(t *testing.T) {
	for _, tc := range []struct {
		name          string
		op            sqlite3.AuthorizerActionCode
		table, column string
	}{
		{"begin", sqlite3.AUTH_TRANSACTION, "BEGIN", ""},
		{"schema", sqlite3.AUTH_INSERT, "sqlite_master", ""},
		{"legacy-selection", sqlite3.AUTH_READ, "aws_catalog_resources", "document"},
		{"commit", sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVideoStorageFixture(t)
			h := f.owner
			before, other := videoFrame(t, h.db), videoFrame(t, f.peer.db)
			var refused bool
			videoStorageAuthorizer(t, h.db, func(op sqlite3.AuthorizerActionCode, table, col, _, _ string) sqlite3.AuthorizerReturnCode {
				if op == tc.op && table == tc.table && (tc.column == "" || tc.column == col) {
					refused = true
					return sqlite3.AUTH_DENY
				}
				return sqlite3.AUTH_OK
			})
			err := h.engine.openKinesisMedia()
			videoStorageAuthorizer(t, h.db, nil)
			if !refused || !errors.Is(err, sqlite3.AUTH) {
				t.Fatalf("startup phase refused=%t error=%v", refused, err)
			}
			videoReopen(t, h)
			videoSame(t, "startup after repair", before, videoFrame(t, h.db))
			f.checkCursor(t)
			videoSame(t, "peer", other, videoFrame(t, f.peer.db))
		})
	}
}
