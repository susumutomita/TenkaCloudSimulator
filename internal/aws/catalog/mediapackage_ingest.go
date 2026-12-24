package catalog

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	mpMarkerBytes      = 8 << 10
	mpMaxTarget        = 60
	mpStoredBytes      = 512 << 20
	mpChannelSegments  = 5000
	// mpUnlisted is how long a segment waits for a playlist that lists it.
	mpUnlisted = 10 * time.Minute
)

// Tests lower these two simulator limits.
var (
	// mpChannelBytes bounds the segments of one channel.
	mpChannelBytes int64 = 256 << 20
	// mpArrival is how long a playlist waits for a segment it lists: an encoder
	// may send both at once on two connections.
	mpArrival = 5 * time.Second
)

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
	defer q.e.placeLargeBody(r)()
	body, err := readBody(w, r, limit)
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

func (q *request) mpReceiveSegment(channel row, name string, body []byte) error {
	video, err := mpTransportStream(body)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	now := q.now().UnixMilli()
	return q.e.owned(channel, func(tx *sql.Tx, _ row) error {
		var id int64
		var held []byte
		var listed, ended bool
		err := tx.QueryRow(`SELECT s.id, s.digest, s.rendition IS NOT NULL, coalesce(json_extract(p.state,'$.Ended'),0) FROM aws_mediapackage_segments s
			LEFT JOIN aws_mediapackage_playlists p ON p.owner=s.owner AND p.number=s.rendition WHERE s.owner=? AND s.name=? ORDER BY s.id DESC LIMIT 1`, channel.Seq, name).Scan(&id, &held, &listed, &ended)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case listed && !ended && bytes.Equal(held, digest[:]):
			return nil // The encoder sent a segment again.
		case !listed:
			if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE id=?", id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition IS NULL AND received_ms<?", channel.Seq, now-mpUnlisted.Milliseconds()); err != nil {
			return err
		}
		if err := mpMakeRoom(tx, channel, int64(len(body))); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO aws_mediapackage_segments(owner,name,size,received_ms,digest,video,body) VALUES(?,?,?,?,?,?,?)", channel.Seq, name, len(body), now, digest[:], video, body)
		return err
	})
}

// mpMakeRoom removes the oldest segments of a full channel that only a
// startover window still wants. A live manifest never loses a segment to it.
func mpMakeRoom(tx *sql.Tx, channel row, size int64) error {
	var stored, held, count int64
	if err := tx.QueryRow(`SELECT coalesce(sum(size),0), coalesce(sum(size) FILTER (WHERE owner=?1),0), count(*) FILTER (WHERE owner=?1) FROM aws_mediapackage_segments`, channel.Seq).Scan(&stored, &held, &count); err != nil {
		return err
	}
	full := func() bool {
		return stored+size > mpStoredBytes || held+size > mpChannelBytes || count >= mpChannelSegments
	}
	if !full() {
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
	for full() {
		var freed int64
		err := tx.QueryRow(`DELETE FROM aws_mediapackage_segments WHERE id=(SELECT s.id FROM aws_mediapackage_segments s
			JOIN aws_mediapackage_playlists p ON p.owner=s.owner AND p.number=s.rendition
			WHERE s.owner=? AND s.clock<=json_extract(p.state,'$.Clock')-? ORDER BY s.id LIMIT 1) RETURNING size`, channel.Seq, live).Scan(&freed)
		if errors.Is(err, sql.ErrNoRows) {
			return mpFail(http.StatusInsufficientStorage, "The simulator keeps at most %d MiB and %d segments per channel and %d MiB in all, and every segment held is still in a live manifest.", mpChannelBytes>>20, mpChannelSegments, mpStoredBytes>>20)
		}
		if err != nil {
			return err
		}
		stored, held, count = stored-freed, held-freed, count-1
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
	if err != nil || len(list.Segments) == 0 {
		return err
	}
	for deadline := time.Now().Add(mpArrival); ; {
		absent, err := q.mpPlace(channel, name, list)
		if err != nil || absent == "" {
			return err
		}
		if time.Now().After(deadline) {
			return mpFail(http.StatusConflict, "The playlist lists %s, which did not arrive. Send each segment before the playlist that lists it.", absent)
		}
		// Not until the request ends: FFmpeg closes the connection as soon as it
		// sent a playlist, and the last one ends the stream.
		time.Sleep(100 * time.Millisecond)
	}
}

// mpPlace appends the segments a playlist lists after the last one already in
// the rendition. It changes nothing and names the segment when one of them has
// not arrived.
func (q *request) mpPlace(channel row, name string, list *mpMediaPlaylist) (absent string, err error) {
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
			rendition = &mpRendition{Name: name, Number: 1}
			for _, other := range renditions {
				rendition.Number = max(rendition.Number, other.Number+1)
			}
			renditions[name] = rendition
		}
		type upload struct {
			id, received int64
			video        bool
		}
		uploads := make([]upload, len(list.Segments))
		first, missing := 0, -1
		for i := len(uploads) - 1; i >= 0; i-- {
			var in, number sql.NullInt64
			u := &uploads[i]
			err := tx.QueryRow("SELECT id, received_ms, video, rendition, number FROM aws_mediapackage_segments WHERE owner=? AND name=? ORDER BY id DESC LIMIT 1", channel.Seq, list.Segments[i].Name).Scan(&u.id, &u.received, &u.video, &in, &number)
			if errors.Is(err, sql.ErrNoRows) {
				missing = max(missing, i)
				continue
			}
			if err != nil {
				return err
			}
			if in.Valid && in.Int64 != rendition.Number {
				return mpFail(http.StatusConflict, "Two playlists list %s.", list.Segments[i].Name)
			}
			if in.Valid {
				first = i + 1
				if first == len(uploads) && number.Int64 == rendition.Count {
					rendition.Ended = rendition.Ended || list.Ended
				}
				break
			}
		}
		if missing == len(uploads)-1 || first > 0 && missing >= first {
			absent = list.Segments[missing].Name
			return nil
		}
		// A playlist may begin with segments sent before the channel took part.
		first = max(first, missing+1)
		rendition.Target = max(rendition.Target, list.Target)
		rendition.Independent = list.Independent
		for i := first; i < len(uploads); i++ {
			segment, u, source := list.Segments[i], uploads[i], list.Sequence+int64(i)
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
			rendition.Source, rendition.End, rendition.Ended, rendition.Video = source, at+length, false, u.video
			markers, err := json.Marshal(segment.Markers)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE aws_mediapackage_segments SET rendition=?, number=?, source=?, duration=?, at_ms=?, clock=?, breaks=?, markers=?, size=size+? WHERE id=?",
				rendition.Number, rendition.Count, source, segment.Duration, at, rendition.Clock, rendition.Breaks, string(markers), len(markers), u.id); err != nil {
				return err
			}
		}
		if first < len(uploads) {
			rendition.Ended = list.Ended
		}
		_, kept, err := mpNeed(tx, channel, mpTarget(renditions))
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_mediapackage_segments WHERE owner=? AND rendition=? AND clock<=?", channel.Seq, rendition.Number, rendition.Clock-kept); err != nil {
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
			return mpChildName(value)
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
				return mpChildName(entry.Name)
			}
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
