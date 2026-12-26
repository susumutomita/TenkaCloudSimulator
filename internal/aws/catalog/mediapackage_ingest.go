package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// mpParentFile is the documented name of the parent manifest.
	mpParentFile = "channel.m3u8"
	// mpStreams is the documented quota of ingest streams per channel.
	mpStreams = 20

	// The rest are simulator limits.
	mpSegmentBytes     = 16 << 20
	mpPlaylistBytes    = 256 << 10
	mpPlaylistSegments = 2000
	mpPlaylistEntries  = 200 // variants and renditions of a multivariant playlist
	mpMarkerBytes      = 8 << 10
	mpMaxTarget        = 60
	mpPartBytes        = 256 << 10
	mpParts            = 256 // as in mpStreamSchema
	// mpUnlisted is how long a segment without a playlist stays after the last
	// segment of its channel, or before those that a playlist lists.
	mpUnlisted = 10 * time.Minute
)

// mpLimits are simulator limits that tests lower.
var mpLimits = struct {
	channelBytes, storedBytes, channelSegments int64
	// arriving bounds the bytes of ingest requests in memory at one time, and
	// waiting their playlists. A channel gets half of what the others leave.
	arriving, waiting int64
	// arrival is how long a playlist waits for a segment it lists, because an
	// encoder may send both at once on two connections.
	arrival time.Duration
}{256 << 20, 512 << 20, 5000, 128 << 20, 128, 5 * time.Second}

// mpIngesting is what the ingest requests of one process share.
type mpIngesting struct {
	mu       sync.Mutex
	arriving map[int64]int64 // bytes by channel
	waiting  map[*mpWaiter]bool
}

// mpWaiter is a playlist in progress, which may wait for a segment.
type mpWaiter struct {
	ctx   context.Context
	since time.Time
	owner int64
	name  string        // the segment, or "" for any of the channel
	came  chan struct{} // holds one arrival
	gone  chan struct{} // closed when another playlist took its place
	// turn is held by the one playlist of the channel that is compared with the
	// segments: many at once would fill the queue for the database.
	turn chan struct{}
}

// room takes bytes of memory for arriving requests of a channel, or returns
// them when n is negative. It never waits: an encoder writes its renditions in
// turn, so one that waited for another to end would stop both.
func (m *mpIngesting) room(owner, n int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	left := mpLimits.arriving + m.arriving[owner]
	for _, held := range m.arriving {
		left -= held
	}
	if n > 0 && m.arriving[owner]+n > left/2 {
		return false
	}
	if m.arriving == nil {
		m.arriving = map[int64]int64{}
	}
	if m.arriving[owner] += n; m.arriving[owner] == 0 {
		delete(m.arriving, owner)
	}
	return true
}

// wait finds a place for a playlist. FFmpeg ends its request as soon as it sent
// a playlist, so one whose request ended stays, but gives way when its channel
// has no other place.
func (m *mpIngesting) wait(ctx context.Context, owner int64) *mpWaiter {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := &mpWaiter{ctx: ctx, since: time.Now(), owner: owner, came: make(chan struct{}, 1), gone: make(chan struct{}), turn: make(chan struct{}, 1)}
	var oldest *mpWaiter
	own, left := int64(0), mpLimits.waiting
	for other := range m.waiting {
		if other.owner != owner {
			left--
			continue
		}
		own++
		w.turn = other.turn
		if other.ctx.Err() != nil && (oldest == nil || other.since.Before(oldest.since)) {
			oldest = other
		}
	}
	if own >= left/2 {
		if oldest == nil {
			return nil
		}
		delete(m.waiting, oldest)
		close(oldest.gone)
	}
	if m.waiting == nil {
		m.waiting = map[*mpWaiter]bool{}
	}
	m.waiting[w] = true
	return w
}

func (m *mpIngesting) leave(w *mpWaiter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.waiting, w)
}

func (m *mpIngesting) await(w *mpWaiter, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.name = name
}

func (m *mpIngesting) arrived(owner int64, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for w := range m.waiting {
		if w.owner == owner && (w.name == "" || w.name == name) {
			select {
			case w.came <- struct{}{}:
			default:
			}
		}
	}
}

var (
	mpFile      = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)
	mpInteger   = regexp.MustCompile(`^[0-9]{1,18}$`)
	mpDuration  = regexp.MustCompile(`^([0-9]{1,9}(?:\.[0-9]{1,9})?),`)
	mpAttribute = regexp.MustCompile(`^([A-Z0-9-]+)=("[^"]*"|[^",\s]+)(?:,|$)`)
)

func (q *request) mpIngest(w http.ResponseWriter, r *http.Request, channel row, file string) error {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		return mpFail(http.StatusMethodNotAllowed, "An ingest URL accepts only PUT. The simulator removes old segments by itself, so an encoder deletes none.")
	}
	playlist := strings.HasSuffix(file, ".m3u8")
	if !mpFile.MatchString(file) || !playlist && !strings.HasSuffix(file, ".ts") || r.URL.RawQuery != "" {
		return mpFail(http.StatusBadRequest, "Send playlists (.m3u8) and MPEG-TS segments (.ts) beside each other, named with letters, digits, dots, hyphens and underscores. Fragmented MP4, packed audio, WebVTT, DASH and CMAF input is not ingested.")
	}
	limit := int64(mpSegmentBytes)
	if playlist {
		limit = mpPlaylistBytes
	}
	var held int64
	defer func() { q.e.mediaPackage.room(channel.Seq, -held) }()
	body, err := q.mpReadBody(channel, http.MaxBytesReader(w, r.Body, limit), limit, &held)
	if err != nil {
		return err
	}
	switch {
	case file == mpParentFile:
		err = q.mpReceiveMaster(channel, body)
	case playlist:
		err = q.mpReceivePlaylist(channel, file, body)
	default:
		err = q.mpReceiveSegment(channel, file, body)
	}
	if errors.Is(err, errPortGone) {
		return mpFail(http.StatusNotFound, "The channel was deleted.")
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusCreated)
	return nil
}

// mpReadBody reads a request body of at most limit bytes and counts the memory
// it takes in held. A slow encoder holds no more than twice what it sent.
func (q *request) mpReadBody(channel row, body io.Reader, limit int64, held *int64) ([]byte, error) {
	var read []byte
	for {
		if len(read) == cap(read) {
			more := min(max(*held, 4<<10), limit+1-*held)
			if !q.e.mediaPackage.room(channel.Seq, more) {
				return nil, mpFail(http.StatusServiceUnavailable, "The channel has reached its share of the %d MiB that the ingest requests of all channels may hold in memory. Send this one again.", mpLimits.arriving>>20)
			}
			*held += more
			read = append(make([]byte, 0, *held), read...)
		}
		n, err := body.Read(read[len(read):cap(read)])
		read = read[:len(read)+n]
		var tooLarge *http.MaxBytesError
		switch {
		case err == io.EOF:
			return read, nil
		case errors.As(err, &tooLarge):
			return nil, mpFail(http.StatusRequestEntityTooLarge, "The simulator takes at most %d KiB here.", limit>>10)
		case err != nil:
			return nil, mpFail(http.StatusBadRequest, "The request body did not arrive completely.")
		}
	}
}

// mpNeed is how many seconds of each rendition the endpoints of a channel can
// still deliver: live for the standard manifests and kept with the startover
// windows. A segment that left a playlist stays for its own duration and the
// longest playlist that listed it (RFC 8216, 6.2.2).
func mpNeed(tx *sql.Tx, channel row, target int64) (live, kept float64, err error) {
	endpoints, err := listWhere(tx, "service=? AND region=? AND kind='originEndpoint' AND json_extract(document,'$.ChannelId')=?", mpModel, channel.Region, channel.ID)
	if err != nil {
		return 0, 0, err
	}
	longest := func(path string, least, most float64) float64 {
		for _, endpoint := range endpoints {
			if n, ok := Number(lookupPath(endpoint.Document, path)); ok {
				least = max(least, min(n, most))
			}
		}
		return least
	}
	window := longest("HlsPackage.PlaylistWindowSeconds", max(mpDefaultWindow, 3*float64(target)), mpMaxWindow)
	live = longest("TimeDelaySeconds", 0, mpMaxDelay) + 2*window + float64(target)
	return live, live + longest("StartoverWindowSeconds", 0, mpMaxStartover), nil
}

// mpReceiveSegment stores a segment until a playlist lists it, in place of one
// of the same name that no playlist listed.
func (q *request) mpReceiveSegment(channel row, name string, body []byte) error {
	video, err := mpTransportStream(body)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	now := q.now().UnixMilli()
	err = q.e.owned(channel, func(tx *sql.Tx, _ row) error {
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE rendition IS NULL AND owner IN (SELECT owner FROM aws_mediapackage_channels WHERE received_ms<?)", now-mpUnlisted.Milliseconds()); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_mediapackage_channels(owner,renditions,received_ms) VALUES(?,0,?) ON CONFLICT(owner) DO UPDATE SET received_ms=excluded.received_ms", channel.Seq, now); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND name=? AND rendition IS NULL", channel.Seq, name); err != nil {
			return err
		}
		if err := mpMakeRoom(tx, channel, int64(len(body))); err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRow("INSERT INTO aws_mediapackage_segments(owner,name,length,size,received_ms,digest,video) VALUES(?,?,?,?,?,?,?) RETURNING id",
			channel.Seq, name, len(body), len(body), now, digest[:], video).Scan(&id); err != nil {
			return err
		}
		part := id * mpParts
		for content := range slices.Chunk(body, mpPartBytes) {
			if _, err := tx.Exec("INSERT INTO aws_mediapackage_parts(id,content) VALUES(?,?)", part, content); err != nil {
				return err
			}
			part++
		}
		return nil
	})
	if err == nil {
		q.e.mediaPackage.arrived(channel.Seq, name)
	}
	return err
}

// mpMakeRoom removes the oldest segments of a full channel that only a
// startover window still wants. A live manifest never loses a segment to it.
func mpMakeRoom(tx *sql.Tx, channel row, size int64) error {
	var stored, held, count int64
	if err := tx.QueryRow(`SELECT coalesce(sum(size),0), coalesce(sum(size) FILTER (WHERE owner=?1),0), count(*) FILTER (WHERE owner=?1) FROM aws_mediapackage_segments`, channel.Seq).Scan(&stored, &held, &count); err != nil {
		return err
	}
	excess := max(stored+size-mpLimits.storedBytes, held+size-mpLimits.channelBytes)
	surplus := count + 1 - mpLimits.channelSegments
	if excess <= 0 && surplus <= 0 {
		return nil
	}
	_, renditions, err := mpRenditions(tx, channel)
	if err != nil {
		return err
	}
	live, _, err := mpNeed(tx, channel, mpTarget(renditions))
	if err != nil {
		return err
	}
	past := map[int64]float64{}
	for _, rendition := range renditions {
		past[rendition.Number] = rendition.Clock - live
	}
	rows, err := tx.Query("SELECT rendition, number, size, clock FROM aws_mediapackage_segments WHERE owner=? AND rendition IS NOT NULL ORDER BY id", channel.Seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	removed := map[int64]int64{} // the last number to remove of each rendition
	for (excess > 0 || surplus > 0) && rows.Next() {
		var rendition, number, bytes int64
		var clock float64
		if err := rows.Scan(&rendition, &number, &bytes, &clock); err != nil {
			return err
		}
		if clock <= past[rendition] {
			removed[rendition] = max(removed[rendition], number)
			excess, surplus = excess-bytes, surplus-1
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	switch {
	case excess <= 0 && surplus <= 0:
	case surplus <= 0 && held+size <= mpLimits.channelBytes:
		return mpFail(http.StatusInsufficientStorage, "The simulator keeps at most %d MiB of segments of all channels, and other channels hold %d MiB. Delete a channel that is no longer needed.", mpLimits.storedBytes>>20, (stored-held)>>20)
	default:
		return mpFail(http.StatusInsufficientStorage, "The simulator keeps at most %d MiB and %d segments of a channel, and every segment held is still in a live manifest or waits for a playlist.", mpLimits.channelBytes>>20, mpLimits.channelSegments)
	}
	for rendition, number := range removed {
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition=? AND number<=?", channel.Seq, rendition, number); err != nil {
			return err
		}
	}
	return nil
}

func mpTarget(renditions map[string]*mpRendition) int64 {
	target := int64(1)
	for _, rendition := range renditions {
		target = max(target, rendition.Target)
	}
	return target
}

func (q *request) mpReceiveMaster(channel row, body []byte) error {
	master, err := mpParseMaster(body)
	if err != nil {
		return err
	}
	return q.e.owned(channel, func(tx *sql.Tx, _ row) error {
		if err := mpSavePlaylist(tx, channel, mpParentFile, 0, master); err != nil {
			return err
		}
		_, renditions, err := mpRenditions(tx, channel)
		if err != nil {
			return err
		}
		for name, rendition := range renditions {
			if slices.Contains(master.names(), name) {
				continue
			}
			if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition=?", channel.Seq, rendition.Number); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM aws_mediapackage_playlists WHERE owner=? AND name=?", channel.Seq, name); err != nil {
				return err
			}
		}
		return nil
	})
}

func (q *request) mpReceivePlaylist(channel row, name string, body []byte) error {
	list, err := mpParseMedia(body)
	if err != nil {
		return err
	}
	full := mpFail(http.StatusServiceUnavailable, "The channel has reached its share of the %d playlists that all channels may have in progress. Send this one again.", mpLimits.waiting)
	waiter := q.e.mediaPackage.wait(q.ctx, channel.Seq)
	if waiter == nil {
		return full
	}
	defer q.e.mediaPackage.leave(waiter)
	timer := time.NewTimer(mpLimits.arrival)
	defer timer.Stop()
	for {
		// An arrival during the look counts, whatever the look finds absent.
		q.e.mediaPackage.await(waiter, "")
		select {
		case waiter.turn <- struct{}{}:
		case <-waiter.gone:
			return full
		}
		late := time.Since(waiter.since) >= mpLimits.arrival
		absent, err := q.mpPlace(channel, name, list, late)
		<-waiter.turn
		if err != nil || absent == "" {
			return err
		}
		if late {
			return mpFail(http.StatusConflict, "The playlist lists %s, which did not arrive or is in another playlist. Send each segment before the playlist that lists it.", absent)
		}
		q.e.mediaPackage.await(waiter, absent)
		select {
		case <-waiter.came:
		case <-waiter.gone:
			return full
		case <-timer.C:
		}
	}
}

// mpUpload is a segment as it arrived; rendition is set when a playlist listed
// it.
type mpUpload struct {
	id, received int64
	video        bool
	digest       []byte
	rendition    sql.NullInt64
}

func (u mpUpload) waits() bool { return u.id != 0 && !u.rendition.Valid }

// mpUploads reads the newest upload of each segment; its id is 0 when none came.
func mpUploads(tx *sql.Tx, channel row, segments []mpListed, uploads []mpUpload) error {
	names := make([]string, len(segments))
	for i, segment := range segments {
		names[i] = segment.Name
	}
	encoded, err := json.Marshal(names)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT listed.key, s.id, s.received_ms, s.video, s.digest, s.rendition FROM json_each(?) AS listed CROSS JOIN aws_mediapackage_segments AS s
		WHERE s.id=(SELECT id FROM aws_mediapackage_segments WHERE owner=? AND name=listed.value ORDER BY id DESC LIMIT 1)`, string(encoded), channel.Seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var u mpUpload
		if err := rows.Scan(&i, &u.id, &u.received, &u.video, &u.digest, &u.rendition); err != nil {
			return err
		}
		uploads[i] = u
	}
	return rows.Err()
}

// mpPlace appends to a rendition the segments that a playlist lists after the
// last one so far, which it knows by name, media sequence number and content.
// A playlist without that one, or one whose segments all came again, is of an
// encoder that started again: all its segments are new, whatever their names
// and content. While more than the last one came again, the rest may still come.
// absent is a segment that did not arrive; nothing changed then. late says that
// no more segments are awaited: those that did not arrive are left out when a
// later one did.
func (q *request) mpPlace(channel row, name string, list *mpMediaPlaylist, late bool) (absent string, err error) {
	err = q.e.owned(channel, func(tx *sql.Tx, _ row) error {
		_, renditions, err := mpRenditions(tx, channel)
		if err != nil {
			return err
		}
		rendition := renditions[name]
		if rendition == nil {
			if len(renditions) >= mpStreams {
				return mpFail(http.StatusTooManyRequests, "A channel has at most %d ingest streams.", mpStreams)
			}
			rendition = &mpRendition{Name: name}
			renditions[name] = rendition
		}
		uploads := make([]mpUpload, len(list.Segments))
		first, last := len(uploads), -1 // last is the last segment so far
		read := first
		for ; first > 0; first-- {
			if first == read {
				// In steps, because most playlists go on near their end.
				read = max(0, first-100)
				if err := mpUploads(tx, channel, list.Segments[read:first], uploads[read:first]); err != nil {
					return err
				}
			}
			u, source := uploads[first-1], list.Sequence+int64(first-1)
			if rendition.Count > 0 && source == rendition.Source && list.Segments[first-1].Name == rendition.Last && bytes.Equal(u.digest, rendition.Digest) {
				last = first - 1
			}
			if u.waits() {
				continue
			}
			if last >= 0 && (late || !slices.ContainsFunc(uploads[read:last], mpUpload.waits)) {
				break
			}
			if absent == "" {
				absent = list.Segments[first-1].Name
			}
			placed := u.rendition.Valid && u.rendition.Int64 == rendition.Number
			switch {
			case !late || u.rendition.Valid && !placed:
				return nil
			case first == len(uploads):
				if placed && source <= rendition.Source {
					absent = "" // A playlist that a later one overtook.
				}
				return nil
			}
		}
		absent = ""
		if first == 0 && last > 0 {
			last = -1
		}
		for i := read; i <= last; i++ {
			// The encoder repeated its last requests. No later playlist waits for them.
			if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE id=? AND rendition IS NULL", uploads[i].id); err != nil {
				return err
			}
		}
		if rendition.Count == 0 && len(uploads) == 0 {
			if !list.Ended {
				return nil
			}
			return mpFail(http.StatusConflict, "The playlist ends a stream that has no segment.")
		}
		if rendition.Number == 0 {
			if err := tx.QueryRow("UPDATE aws_mediapackage_channels SET renditions=renditions+1 WHERE owner=? RETURNING renditions", channel.Seq).Scan(&rendition.Number); err != nil {
				return err
			}
		}
		rendition.Target = max(rendition.Target, list.Target)
		rendition.Independent = list.Independent
		var since int64 // when the first of them arrived
		for i := last + 1; i < len(uploads); i++ {
			segment, u, source := list.Segments[i], uploads[i], list.Sequence+int64(i)
			if !u.waits() {
				continue
			}
			if since == 0 {
				since = u.received
			}
			gap := rendition.Count == 0 || rendition.Ended || source != rendition.Source+1
			if rendition.Count > 0 && (gap || segment.Break) {
				rendition.Breaks++
			}
			length := int64(math.Round(segment.Duration * 1000))
			at := segment.At
			if at == 0 && gap {
				// Renditions of one moment get one time: the encoder numbers them alike.
				err := tx.QueryRow("SELECT at_ms FROM aws_mediapackage_segments WHERE owner=? AND rendition<>? AND source=? AND abs(received_ms-?)<=? ORDER BY id DESC LIMIT 1", channel.Seq, rendition.Number, source, u.received, 3000*list.Target).Scan(&at)
				if errors.Is(err, sql.ErrNoRows) {
					at = u.received - length
				} else if err != nil {
					return err
				}
				at = max(at, rendition.End)
			} else if at == 0 {
				at = rendition.End
			}
			rendition.Count++
			rendition.Clock += segment.Duration
			rendition.Last, rendition.Digest, rendition.Source, rendition.End = segment.Name, u.digest, source, at+length
			rendition.Ended, rendition.Video = false, u.video
			markers, err := json.Marshal(segment.Markers)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE aws_mediapackage_segments SET rendition=?, number=?, source=?, duration=?, at_ms=?, clock=?, breaks=?, markers=?, size=size+? WHERE id=?",
				rendition.Number, rendition.Count, source, segment.Duration, at, rendition.Clock, rendition.Breaks, string(markers), len(markers), u.id); err != nil {
				return err
			}
		}
		rendition.Ended = rendition.Ended || list.Ended
		_, kept, err := mpNeed(tx, channel, mpTarget(renditions))
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition=? AND clock<=?", channel.Seq, rendition.Number, rendition.Clock-kept); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition IS NULL AND received_ms<?", channel.Seq, since-mpUnlisted.Milliseconds()); err != nil {
			return err
		}
		return mpSavePlaylist(tx, channel, name, rendition.Number, rendition)
	})
	return absent, err
}

// mpTransportStream checks that a segment is an unencrypted MPEG-TS file of
// one program with codecs that MediaPackage takes, and reports whether it has
// video.
func mpTransportStream(body []byte) (video bool, err error) {
	refuse := func(why string) (bool, error) {
		return false, mpFail(http.StatusUnprocessableEntity, "The segment %s.", why)
	}
	if len(body) == 0 || len(body)%188 != 0 {
		return refuse("is not made of 188-byte MPEG-TS packets")
	}
	for packet := range slices.Chunk(body, 188) {
		if packet[0] != 0x47 {
			return refuse("is not made of 188-byte MPEG-TS packets")
		}
		if packet[3]&0xc0 != 0 {
			return refuse("is encrypted; MediaPackage takes only clear input")
		}
	}
	programs := []int{}
	association := mpSection(body, 0, 0x00)
	for i := 8; i+4 <= len(association)-4; i += 4 {
		if association[i] != 0 || association[i+1] != 0 {
			programs = append(programs, int(association[i+2]&0x1f)<<8|int(association[i+3]))
		}
	}
	if len(programs) != 1 {
		return refuse("does not have a program association table with exactly one program")
	}
	program := mpSection(body, programs[0], 0x02)
	if len(program) < 16 {
		return refuse("does not have a program map table")
	}
	media := false
	for i := 12 + (int(program[10]&0x0f)<<8 | int(program[11])); i+5 <= len(program)-4; i += 5 + (int(program[i+3]&0x0f)<<8 | int(program[i+4])) {
		switch program[i] {
		case 0x1b, 0x24: // H.264, H.265
			video, media = true, true
		case 0x0f, 0x81, 0x87: // AAC, AC-3, E-AC-3
			media = true
		case 0x15, 0x86: // timed metadata, SCTE-35
		default:
			return refuse("has an elementary stream of type 0x" + strconv.FormatInt(int64(program[i]), 16) + "; only H.264, H.265, AAC, AC-3, E-AC-3, timed metadata and SCTE-35 are ingested")
		}
	}
	if !media {
		return refuse("has neither video nor audio")
	}
	return video, nil
}

// mpSection returns the first complete section of a table in one PID.
func mpSection(body []byte, pid int, table byte) []byte {
	var section []byte
	for packet := range slices.Chunk(body, 188) {
		if int(packet[1]&0x1f)<<8|int(packet[2]) != pid || packet[3]&0x10 == 0 {
			continue
		}
		payload := packet[4:]
		if packet[3]&0x20 != 0 {
			payload = payload[min(len(payload), 1+int(payload[0])):]
		}
		if len(payload) > 0 && packet[1]&0x40 != 0 {
			section = append([]byte{}, payload[min(len(payload), 1+int(payload[0])):]...)
		} else if section != nil {
			section = append(section, payload...)
		}
		if len(section) >= 3 {
			if size := 3 + (int(section[1]&0x0f)<<8 | int(section[2])); len(section) >= size {
				if section[0] == table {
					return section[:size]
				}
				section = nil
			}
		}
	}
	return nil
}

// --- Playlists of the encoder --------------------------------------------------

type mpMediaPlaylist struct {
	Target, Sequence   int64
	Independent, Ended bool
	Segments           []mpListed
}

// mpListed is one segment as a playlist describes it. At is its
// EXT-X-PROGRAM-DATE-TIME in milliseconds, or 0.
type mpListed struct {
	Name     string
	Duration float64
	Break    bool
	At       int64
	Markers  []string
}

type mpMaster struct {
	Independent bool
	Variants    []mpEntry
	Media       []mpEntry
}

// mpEntry is an EXT-X-STREAM-INF or EXT-X-MEDIA tag with the playlist it
// names; the attributes keep their order.
type mpEntry struct {
	Name       string
	Attributes [][2]string
}

func (e mpEntry) get(name string) string {
	for _, attribute := range e.Attributes {
		if attribute[0] == name {
			return attribute[1]
		}
	}
	return ""
}

func (m *mpMaster) names() []string {
	names := []string{}
	for _, entry := range slices.Concat(m.Variants, m.Media) {
		if entry.Name != "" && !slices.Contains(names, entry.Name) {
			names = append(names, entry.Name)
		}
	}
	return names
}

// bounded refuses a playlist whose entries would take too long to compare.
func (m *mpMaster) bounded() error {
	if len(m.Variants)+len(m.Media) > mpPlaylistEntries {
		return mpBadPlaylist("the simulator reads at most %d EXT-X-STREAM-INF and EXT-X-MEDIA tags of a playlist.", mpPlaylistEntries)
	}
	return nil
}

func mpBadPlaylist(format string, args ...any) error {
	return mpFail(http.StatusUnprocessableEntity, "The playlist is refused: "+format, args...)
}

// mpReadPlaylist reads a playlist as RFC 8216, section 4.1 asks: each line is a tag, a
// URI, blank or a comment. each gets a tag with its value, or "" and a URI, and
// ignores a tag it does not know, as a client must.
func mpReadPlaylist(body []byte, each func(tag, value string) error) error {
	if !utf8.Valid(body) {
		return mpBadPlaylist("it is not UTF-8.")
	}
	lines := strings.Split(string(body), "\n")
	if strings.TrimSuffix(lines[0], "\r") != "#EXTM3U" {
		return mpBadPlaylist("its first line is not #EXTM3U.")
	}
	seen := map[string]bool{}
	for _, line := range lines[1:] {
		line = strings.TrimSuffix(line, "\r")
		if strings.ContainsFunc(line, unicode.IsControl) {
			return mpBadPlaylist("it has a control character.")
		}
		tag, value, _ := strings.Cut(line, ":")
		if line == "" || line[0] == '#' && !strings.HasPrefix(line, "#EXT") {
			continue
		}
		if line[0] != '#' {
			tag, value = "", line
		}
		switch tag {
		case "#EXT-X-VERSION":
			if version, err := strconv.Atoi(value); err != nil || version < 1 || version > 7 {
				return mpBadPlaylist("EXT-X-VERSION must be 1 to 7.")
			}
			fallthrough
		case "#EXT-X-TARGETDURATION", "#EXT-X-MEDIA-SEQUENCE", "#EXT-X-DISCONTINUITY-SEQUENCE", "#EXT-X-PLAYLIST-TYPE", "#EXT-X-ENDLIST":
			if seen[tag] {
				return mpBadPlaylist("%s appears twice.", tag[1:])
			}
			seen[tag] = true
		}
		if err := each(tag, value); err != nil {
			return err
		}
	}
	return nil
}

// mpMarkers are the ad marker tags AWS Elemental encoders document; they pass
// through when an endpoint asks for it.
var mpMarkers = []string{"#EXT-X-CUE", "#EXT-X-CUE-OUT", "#EXT-X-CUE-OUT-CONT", "#EXT-X-CUE-IN", "#EXT-OATCLS-SCTE35", "#EXT-X-ASSET"}

func mpParseMedia(body []byte) (*mpMediaPlaylist, error) {
	list := &mpMediaPlaylist{}
	next, markers := mpListed{}, 0
	err := mpReadPlaylist(body, func(tag, value string) error {
		switch tag {
		case "":
			if !mpFile.MatchString(value) || !strings.HasSuffix(value, ".ts") {
				return mpBadPlaylist("a segment URI must be the name of an MPEG-TS segment (.ts) beside the playlist, without a directory, query or host.")
			}
			if next.Duration == 0 {
				return mpBadPlaylist("%s has no EXTINF.", value)
			}
			if len(list.Segments) == mpPlaylistSegments {
				return mpBadPlaylist("the simulator reads at most %d segments of a playlist.", mpPlaylistSegments)
			}
			next.Name = value
			list.Segments = append(list.Segments, next)
			next, markers = mpListed{}, 0
		case "#EXTINF":
			match := mpDuration.FindStringSubmatch(value)
			if match == nil {
				return mpBadPlaylist("EXTINF must be a decimal number of seconds and a comma.")
			}
			if next.Duration, _ = strconv.ParseFloat(match[1], 64); next.Duration < 0.001 {
				return mpBadPlaylist("the simulator takes no segment shorter than a millisecond.")
			}
		case "#EXT-X-DISCONTINUITY":
			next.Break = true
		case "#EXT-X-PROGRAM-DATE-TIME":
			at, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				at, err = time.Parse("2006-01-02T15:04:05.999999999Z0700", value)
			}
			if err != nil || at.UnixMilli() <= 0 || at.Year() > 9999 {
				return mpBadPlaylist("EXT-X-PROGRAM-DATE-TIME must be an ISO 8601 date and time with a time zone.")
			}
			next.At = at.UnixMilli()
		case "#EXT-X-TARGETDURATION":
			if list.Target, _ = mpNumber(value); list.Target < 1 || list.Target > mpMaxTarget {
				return mpBadPlaylist("the simulator takes an EXT-X-TARGETDURATION of 1 to %d seconds.", mpMaxTarget)
			}
		case "#EXT-X-MEDIA-SEQUENCE":
			var ok bool
			if list.Sequence, ok = mpNumber(value); !ok {
				return mpBadPlaylist("EXT-X-MEDIA-SEQUENCE must be a decimal integer.")
			}
		case "#EXT-X-ENDLIST":
			list.Ended = true
		case "#EXT-X-INDEPENDENT-SEGMENTS":
			list.Independent = true
		case "#EXT-X-KEY":
			if value != "METHOD=NONE" {
				return mpBadPlaylist("its segments are encrypted; MediaPackage takes only clear input.")
			}
		case "#EXT-X-MAP", "#EXT-X-BYTERANGE", "#EXT-X-I-FRAMES-ONLY", "#EXT-X-GAP", "#EXT-X-DATERANGE", "#EXT-X-PART", "#EXT-X-SKIP":
			return mpBadPlaylist("the simulator does not ingest %s.", tag[1:])
		case "#EXT-X-STREAM-INF", "#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF", "#EXT-X-SESSION-DATA", "#EXT-X-SESSION-KEY":
			return mpBadPlaylist("a multivariant playlist must be named %s.", mpParentFile)
		default:
			if !slices.Contains(mpMarkers, tag) {
				return nil
			}
			line := tag
			if value != "" {
				line += ":" + value
			}
			if markers += len(line); markers > mpMarkerBytes {
				return mpBadPlaylist("the simulator takes at most %d bytes of ad markers for one segment.", mpMarkerBytes)
			}
			next.Markers = append(next.Markers, line)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if list.Target == 0 {
		return nil, mpBadPlaylist("it has no EXT-X-TARGETDURATION.")
	}
	names := map[string]bool{}
	for _, segment := range list.Segments {
		if math.Round(segment.Duration) > float64(list.Target) {
			return nil, mpBadPlaylist("%s lasts longer than the target duration.", segment.Name)
		}
		if names[segment.Name] {
			return nil, mpBadPlaylist("it lists %s twice.", segment.Name)
		}
		names[segment.Name] = true
	}
	return list, nil
}

func mpNumber(text string) (int64, bool) {
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil && mpInteger.MatchString(text)
}

// mpEntryOf reads an attribute list. It keeps the attributes of RFC 8216 named
// in kept, leaves out ones a client must ignore and refuses what the simulator
// would have to act on.
func mpEntryOf(tag, value string, kept, refused []string) (mpEntry, error) {
	var entry mpEntry
	for value != "" {
		match := mpAttribute.FindStringSubmatch(value)
		if match == nil || entry.get(match[1]) != "" {
			return mpEntry{}, mpBadPlaylist("%s has an invalid attribute list.", tag[1:])
		}
		if slices.Contains(refused, match[1]) {
			return mpEntry{}, mpBadPlaylist("the simulator does not ingest %s renditions.", match[1])
		}
		if slices.Contains(kept, match[1]) {
			entry.Attributes = append(entry.Attributes, [2]string{match[1], match[2]})
		}
		value = value[len(match[0]):]
	}
	return entry, nil
}

func mpParseMaster(body []byte) (*mpMaster, error) {
	master := &mpMaster{}
	var variant *mpEntry
	err := mpReadPlaylist(body, func(tag, value string) error {
		if variant != nil && tag != "" {
			return mpBadPlaylist("a URI must follow EXT-X-STREAM-INF.")
		}
		switch tag {
		case "":
			if variant == nil {
				return mpBadPlaylist("%s must be the multivariant playlist, whose URIs follow EXT-X-STREAM-INF. Name a media playlist otherwise (with FFmpeg, -master_pl_name %s).", mpParentFile, mpParentFile)
			}
			variant.Name = value
			master.Variants = append(master.Variants, *variant)
			variant = nil
			return errors.Join(mpChildName(value), master.bounded())
		case "#EXT-X-INDEPENDENT-SEGMENTS":
			master.Independent = true
		case "#EXT-X-STREAM-INF":
			entry, err := mpEntryOf(tag, value, []string{"BANDWIDTH", "AVERAGE-BANDWIDTH", "CODECS", "RESOLUTION", "FRAME-RATE", "HDCP-LEVEL", "AUDIO", "CLOSED-CAPTIONS"}, []string{"SUBTITLES", "VIDEO"})
			if err != nil {
				return err
			}
			if _, ok := mpNumber(entry.get("BANDWIDTH")); !ok {
				return mpBadPlaylist("EXT-X-STREAM-INF needs BANDWIDTH.")
			}
			variant = &entry
		case "#EXT-X-MEDIA":
			entry, err := mpEntryOf(tag, value, []string{"TYPE", "URI", "GROUP-ID", "LANGUAGE", "ASSOC-LANGUAGE", "NAME", "DEFAULT", "AUTOSELECT", "INSTREAM-ID", "CHARACTERISTICS", "CHANNELS"}, nil)
			if err != nil {
				return err
			}
			entry.Name = strings.Trim(entry.get("URI"), `"`)
			entry.Attributes = slices.DeleteFunc(entry.Attributes, func(a [2]string) bool { return a[0] == "URI" })
			kind := entry.get("TYPE")
			if kind != "AUDIO" && kind != "CLOSED-CAPTIONS" || entry.get("GROUP-ID") == "" || entry.get("NAME") == "" || (kind == "AUDIO") != (entry.Name != "") {
				return mpBadPlaylist("the simulator takes EXT-X-MEDIA of TYPE=AUDIO with a URI and TYPE=CLOSED-CAPTIONS without one, each with GROUP-ID and NAME.")
			}
			master.Media = append(master.Media, entry)
			if kind == "AUDIO" {
				return errors.Join(mpChildName(entry.Name), master.bounded())
			}
			return master.bounded()
		case "#EXT-X-I-FRAME-STREAM-INF", "#EXT-X-SESSION-KEY", "#EXT-X-SESSION-DATA", "#EXT-X-CONTENT-STEERING", "#EXT-X-DEFINE":
			return mpBadPlaylist("the simulator does not ingest %s.", tag[1:])
		case "#EXTINF", "#EXT-X-TARGETDURATION":
			return mpBadPlaylist("%s must be the multivariant playlist. Name a media playlist otherwise (with FFmpeg, -master_pl_name %s).", mpParentFile, mpParentFile)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(master.Variants) == 0 || variant != nil || len(master.names()) > mpStreams {
		return nil, mpBadPlaylist("it must list 1 to %d media playlists.", mpStreams)
	}
	for _, entry := range master.Variants {
		for _, kind := range []string{"AUDIO", "CLOSED-CAPTIONS"} {
			group := entry.get(kind)
			if group != "" && group != "NONE" && !slices.ContainsFunc(master.Media, func(m mpEntry) bool { return m.get("TYPE") == kind && m.get("GROUP-ID") == group }) {
				return nil, mpBadPlaylist("no EXT-X-MEDIA has the group %s of a variant.", group)
			}
		}
	}
	return master, nil
}

func mpChildName(name string) error {
	if !mpFile.MatchString(name) || !strings.HasSuffix(name, ".m3u8") || name == mpParentFile {
		return mpBadPlaylist("a URI must be the name of a media playlist (.m3u8) beside it, without a directory, query or host.")
	}
	return nil
}
