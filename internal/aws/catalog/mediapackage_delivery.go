package catalog

import (
	"cmp"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// Documented quotas and ranges: a live manifest holds at most 5 minutes, a
	// time-shifted one 24 hours, content is kept at most 14 days and a time
	// delay is 5 to 86,400 seconds.
	mpMaxWindow    = 300
	mpMaxShift     = 24 * time.Hour
	mpMaxStartover = 14 * 86400
	mpMinDelay     = 5
	mpMaxDelay     = 86400
	// simulator choice: the API reference states no default window.
	mpDefaultWindow = 60
	mpClock         = "2006-01-02T15:04:05.000Z"
)

// mpEgress is what follows the manifest name: nothing for the multivariant
// playlist, _rendition for a media playlist, _rendition_number for a segment.
var mpEgress = regexp.MustCompile(`^(?:_([1-9][0-9]{0,8})(?:_([1-9][0-9]{0,17}))?)?\.(m3u8|ts)$`)

// mpDelivery is an origin endpoint as its stored settings describe it.
type mpDelivery struct {
	client                                      string
	packaged                                    bool
	manifest, playlistType, order               string
	window, segment, interval, delay, startover float64
	least, most                                 float64
	markers, triggers, audioGroups              bool
	// start and end are the requested period in milliseconds, or 0, and query
	// repeats them on the media playlists of a multivariant playlist.
	start, end int64
	query      string
}

type mpRule func(d *mpDelivery, value any) error

func mpUndelivered(format string, args ...any) error {
	return mpFail(http.StatusNotImplemented, "This endpoint is not delivered: "+format, args...)
}

func mpNoEffect(*mpDelivery, any) error { return nil }

func mpRefused(why string) mpRule {
	return func(*mpDelivery, any) error { return mpUndelivered("%s", why) }
}

func mpRefusedWhen(refused any, why string) mpRule {
	return func(_ *mpDelivery, value any) error {
		if value == refused {
			return mpUndelivered("%s", why)
		}
		return nil
	}
}

func mpBetween(name string, least, most float64, set func(d *mpDelivery, n float64)) mpRule {
	return func(d *mpDelivery, value any) error {
		n, ok := Number(value)
		if !ok || n < least || n > most {
			return mpFail(http.StatusUnprocessableEntity, "This endpoint is not delivered: its %s is outside %.0f to %.0f.", name, least, most)
		}
		set(d, n)
		return nil
	}
}

// Every stored setting has a rule that applies it or says why the endpoint is
// not delivered. apply refuses a setting without one, so none is ignored
// unseen.
var mpEndpointRules = map[string]mpRule{
	"Id": mpNoEffect, "Arn": mpNoEffect, "ChannelId": mpNoEffect, "CreatedAt": mpNoEffect, "Description": mpNoEffect,
	"Authorization": mpRefused("Authorization makes a CDN present a secret of AWS Secrets Manager, which the simulator does not read."),
	"DashPackage":   mpRefused("the simulator packages HLS only, not DASH."),
	"MssPackage":    mpRefused("the simulator packages HLS only, not Microsoft Smooth Streaming."),
	"CmafPackage":   mpRefused("the simulator packages HLS only, not CMAF."),
	"HlsPackage": func(d *mpDelivery, value any) error {
		d.packaged = true
		settings, _ := value.(map[string]any)
		return d.apply(mpHLSRules, settings)
	},
	"ManifestName": func(d *mpDelivery, value any) error {
		d.manifest, _ = value.(string)
		if !mpFile.MatchString(d.manifest) {
			return mpUndelivered("the simulator serves a ManifestName of 1 to 128 letters, digits, dots, hyphens and underscores.")
		}
		return nil
	},
	"Origination": func(_ *mpDelivery, value any) error {
		if value != "ALLOW" {
			return mpFail(http.StatusForbidden, "Origination of this endpoint is DENY.")
		}
		return nil
	},
	"StartoverWindowSeconds": mpBetween("StartoverWindowSeconds", 0, mpMaxStartover, func(d *mpDelivery, n float64) { d.startover = n }),
	"TimeDelaySeconds": func(d *mpDelivery, value any) error {
		if n, ok := Number(value); ok && n == 0 {
			return nil
		}
		return mpBetween("TimeDelaySeconds", mpMinDelay, mpMaxDelay, func(d *mpDelivery, n float64) { d.delay = n })(d, value)
	},
	"Whitelist": func(d *mpDelivery, value any) error {
		ranges, _ := value.([]any)
		client, _ := netip.ParseAddrPort(d.client)
		for _, item := range ranges {
			text, _ := item.(string)
			if prefix, err := netip.ParsePrefix(text); err == nil && prefix.Contains(client.Addr().Unmap()) {
				return nil
			}
		}
		if len(ranges) > 0 {
			return mpFail(http.StatusForbidden, "The Whitelist of this endpoint does not contain the address of the player.")
		}
		return nil
	},
}

var mpHLSRules = map[string]mpRule{
	"AdMarkers": func(d *mpDelivery, value any) error {
		if d.markers = value == "PASSTHROUGH"; !d.markers && value != "NONE" {
			return mpUndelivered("AdMarkers %v needs ad markers made from SCTE-35 messages; the simulator delivers NONE and PASSTHROUGH.", value)
		}
		return nil
	},
	"AdTriggers":                func(d *mpDelivery, _ any) error { d.triggers = true; return nil },
	"AdsOnDeliveryRestrictions": func(d *mpDelivery, _ any) error { d.triggers = true; return nil },
	"Encryption":                mpRefused("the simulator contacts no SPEKE key server."),
	"IncludeDvbSubtitles":       mpRefusedWhen(true, "the simulator ingests no DVB subtitles."),
	"IncludeIframeOnlyStream":   mpRefusedWhen(true, "the simulator makes no I-frame only stream."),
	"PlaylistType": func(d *mpDelivery, value any) error {
		if value != "NONE" {
			d.playlistType, _ = value.(string)
		}
		return nil
	},
	"PlaylistWindowSeconds":          mpBetween("PlaylistWindowSeconds", 1, mpMaxWindow, func(d *mpDelivery, n float64) { d.window = n }),
	"ProgramDateTimeIntervalSeconds": mpBetween("ProgramDateTimeIntervalSeconds", 0, mpMaxDelay, func(d *mpDelivery, n float64) { d.interval = n }),
	"SegmentDurationSeconds":         mpBetween("SegmentDurationSeconds", 1, mpMaxWindow, func(d *mpDelivery, n float64) { d.segment = n }),
	"StreamSelection": func(d *mpDelivery, value any) error {
		settings, _ := value.(map[string]any)
		return d.apply(mpSelectionRules, settings)
	},
	"UseAudioRenditionGroup": func(d *mpDelivery, value any) error { d.audioGroups = value == true; return nil },
}

var mpSelectionRules = map[string]mpRule{
	"MaxVideoBitsPerSecond": mpBetween("MaxVideoBitsPerSecond", 0, math.MaxInt32, func(d *mpDelivery, n float64) { d.most = n }),
	"MinVideoBitsPerSecond": mpBetween("MinVideoBitsPerSecond", 0, math.MaxInt32, func(d *mpDelivery, n float64) { d.least = n }),
	"StreamOrder":           func(d *mpDelivery, value any) error { d.order, _ = value.(string); return nil },
}

func (d *mpDelivery) apply(rules map[string]mpRule, settings map[string]any) error {
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		rule := rules[name]
		if rule == nil {
			return mpUndelivered("the simulator does not apply its %s.", name)
		}
		if err := rule(d, settings[name]); err != nil {
			return err
		}
	}
	return nil
}

func mpDeliveryOf(endpoint row, client string) (*mpDelivery, error) {
	d := &mpDelivery{client: client, window: mpDefaultWindow, most: math.Inf(1)}
	if err := d.apply(mpEndpointRules, endpoint.Document); err != nil {
		return nil, err
	}
	switch {
	case !d.packaged:
		return nil, mpUndelivered("it has no HlsPackage.")
	case d.markers && d.triggers:
		return nil, mpUndelivered("AdTriggers and AdsOnDeliveryRestrictions select SCTE-35 messages, and the simulator copies ad markers without reading any.")
	case d.startover > 0 && d.delay >= d.startover:
		return nil, mpFail(http.StatusUnprocessableEntity, "This endpoint is not delivered: TimeDelaySeconds must be less than StartoverWindowSeconds.")
	}
	return d, nil
}

// mpEndpointView adds the playback URL of an endpoint that packages HLS. It
// answers with the stream or with the reason there is none.
func (q *request) mpEndpointView(r row) map[string]any {
	view := mpView(r)
	name, _ := r.Document["ManifestName"].(string)
	if _, packaged := r.Document["HlsPackage"]; packaged {
		if address, ok := q.mpStreamURL(r, mpEgressKind, url.PathEscape(name)+".m3u8"); ok {
			view["Url"] = address
		}
	}
	return view
}

func (q *request) mpDeliver(w http.ResponseWriter, r *http.Request, endpoint row, file string) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		return mpFail(http.StatusMethodNotAllowed, "An origin endpoint answers only GET and HEAD.")
	}
	d, err := mpDeliveryOf(endpoint, r.RemoteAddr)
	if err != nil {
		return err
	}
	rest, ok := strings.CutPrefix(file, d.manifest)
	name := mpEgress.FindStringSubmatch(rest)
	if !ok || name == nil || (name[2] != "") != (name[3] == "ts") {
		return mpFail(http.StatusNotFound, "This endpoint has %s.m3u8 and the playlists and segments it leads to. Give a period as ?start= and ?end=, not in the path.", d.manifest)
	}
	if err := d.period(r.URL.Query()); err != nil {
		return err
	}
	channelID, _ := endpoint.Document["ChannelId"].(string)
	channel, err := q.mpRead(q.e.store.db, "channel", channelID, "Channel")
	if err != nil {
		return err
	}
	master, renditions, err := mpRenditions(q.e.store.db, channel)
	if err != nil {
		return err
	}
	variants, err := d.presentation(master, renditions)
	if err != nil {
		return err
	}
	if name[1] == "" {
		text := d.multivariant(master, variants, renditions)
		return mpWritePlaylist(w, text)
	}
	number, _ := strconv.ParseInt(name[1], 10, 64)
	for _, entry := range slices.Concat(variants, master.Media) {
		rendition := renditions[entry.Name]
		if rendition == nil || rendition.Number != number {
			continue
		}
		visible := q.now().Add(-time.Duration(d.delay * float64(time.Second))).UnixMilli()
		if name[2] != "" {
			return q.mpSendSegment(w, r, channel, number, name[2], visible)
		}
		held, err := q.mpHeld(channel, number, visible)
		if err != nil {
			return err
		}
		return d.media(w, *rendition, mpTarget(renditions), held)
	}
	return mpFail(http.StatusNotFound, "This endpoint has no rendition %d.", number)
}

// period reads the start and end of a time-shifted request.
func (d *mpDelivery) period(query url.Values) error {
	moment := func(name string) (int64, error) {
		text := query.Get(name)
		if text == "" {
			return 0, nil
		}
		if seconds, ok := mpNumber(text); ok && seconds > 0 && seconds < 1<<40 {
			return seconds * 1000, nil
		}
		// A client that leaves the plus sign of a time zone bare sends a space.
		at, err := time.Parse(time.RFC3339, strings.ReplaceAll(text, " ", "+"))
		if err != nil || at.UnixMilli() <= 0 {
			return 0, mpFail(http.StatusBadRequest, "%s must be an ISO 8601 date and time with a time zone or seconds since 1970.", name)
		}
		return at.UnixMilli(), nil
	}
	for name := range query {
		if name != "start" && name != "end" {
			return mpFail(http.StatusBadRequest, "The simulator does not support the query parameter %s; it takes start and end.", name)
		}
	}
	var err error
	if d.start, err = moment("start"); err != nil {
		return err
	}
	if d.end, err = moment("end"); err != nil {
		return err
	}
	if d.start == 0 {
		d.end = 0 // Documented: end alone gives the standard manifest.
		return nil
	}
	if d.end != 0 && (d.end <= d.start || d.end-d.start > mpMaxShift.Milliseconds()) {
		return mpFail(http.StatusBadRequest, "end must be after start by at most 24 hours.")
	}
	d.query = "?" + query.Encode()
	return nil
}

// presentation selects and orders the variants of an endpoint. Each has at
// least one segment, or there is no presentation.
func (d *mpDelivery) presentation(master *mpMaster, renditions map[string]*mpRendition) ([]mpEntry, error) {
	if master == nil {
		return nil, mpFail(http.StatusNotFound, "The channel has not received its multivariant playlist, %s.", mpParentFile)
	}
	for _, name := range master.names() {
		if renditions[name] == nil {
			return nil, mpFail(http.StatusNotFound, "The channel has not received the media playlist %s that %s lists.", name, mpParentFile)
		}
	}
	separate := slices.ContainsFunc(master.Media, func(m mpEntry) bool { return m.get("TYPE") == "AUDIO" })
	if separate != d.audioGroups {
		return nil, mpUndelivered("UseAudioRenditionGroup is %t and the encoder sent audio the other way; the simulator does not separate or combine tracks.", d.audioGroups)
	}
	if target := mpTarget(renditions); d.segment >= 1.5*float64(target) {
		return nil, mpUndelivered("SegmentDurationSeconds %v would join segments of %d seconds; the simulator delivers segments as they arrived.", d.segment, target)
	}
	bandwidth := func(e mpEntry) float64 { n, _ := mpNumber(e.get("BANDWIDTH")); return float64(n) }
	variants := slices.DeleteFunc(slices.Clone(master.Variants), func(e mpEntry) bool {
		return renditions[e.Name].Video && (bandwidth(e) < d.least || bandwidth(e) > d.most)
	})
	if len(variants) == 0 {
		return nil, mpFail(http.StatusNotFound, "The StreamSelection of this endpoint leaves no variant.")
	}
	switch d.order {
	case "VIDEO_BITRATE_ASCENDING":
		slices.SortStableFunc(variants, func(a, b mpEntry) int { return cmp.Compare(bandwidth(a), bandwidth(b)) })
	case "VIDEO_BITRATE_DESCENDING":
		slices.SortStableFunc(variants, func(a, b mpEntry) int { return cmp.Compare(bandwidth(b), bandwidth(a)) })
	}
	return variants, nil
}

func (d *mpDelivery) multivariant(master *mpMaster, variants []mpEntry, renditions map[string]*mpRendition) string {
	var text strings.Builder
	text.WriteString("#EXTM3U\n#EXT-X-VERSION:4\n")
	if master.Independent {
		text.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}
	child := func(e mpEntry) string {
		return url.PathEscape(d.manifest) + "_" + strconv.FormatInt(renditions[e.Name].Number, 10) + ".m3u8" + d.query
	}
	groups := map[string]bool{}
	for _, entry := range master.Media {
		// Documented: the first audio and the first captions track are the
		// defaults, whatever the encoder said. A group has one default.
		group := entry.get("TYPE") + entry.get("GROUP-ID")
		attributes := []string{}
		for _, a := range entry.Attributes {
			if a[0] != "DEFAULT" && (a[0] != "AUTOSELECT" || groups[group]) {
				attributes = append(attributes, a[0]+"="+a[1])
			}
		}
		if !groups[group] {
			attributes = append(attributes, "DEFAULT=YES", "AUTOSELECT=YES")
		}
		groups[group] = true
		if entry.Name != "" {
			attributes = append(attributes, `URI="`+child(entry)+`"`)
		}
		fmt.Fprintf(&text, "#EXT-X-MEDIA:%s\n", strings.Join(attributes, ","))
	}
	for _, entry := range variants {
		attributes := []string{}
		for _, a := range entry.Attributes {
			attributes = append(attributes, a[0]+"="+a[1])
		}
		fmt.Fprintf(&text, "#EXT-X-STREAM-INF:%s\n%s\n", strings.Join(attributes, ","), child(entry))
	}
	return text.String()
}

// mpHeldSegment is one segment of a rendition without its content.
type mpHeldSegment struct {
	number, received, at, breaks int64
	duration, clock              float64
	markers                      []string
}

func (s mpHeldSegment) end() int64 { return s.at + int64(math.Round(s.duration*1000)) }

// mpHeld reads the segments of a rendition that arrived by visible, in order.
func (q *request) mpHeld(channel row, rendition, visible int64) ([]mpHeldSegment, error) {
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT number, received_ms, at_ms, breaks, duration, clock, markers FROM aws_mediapackage_segments WHERE owner=? AND rendition=? ORDER BY number", channel.Seq, rendition)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := []mpHeldSegment{}
	for rows.Next() {
		var s mpHeldSegment
		var markers string
		if err := rows.Scan(&s.number, &s.received, &s.at, &s.breaks, &s.duration, &s.clock, &markers); err != nil {
			return nil, err
		}
		if s.received > visible {
			break
		}
		if err := json.Unmarshal([]byte(markers), &s.markers); err != nil {
			return nil, err
		}
		held = append(held, s)
	}
	return held, rows.Err()
}

// media answers with the media playlist of the held segments: the newest that
// fill the playlist window, or those of the requested period.
func (d *mpDelivery) media(w http.ResponseWriter, rendition mpRendition, target int64, held []mpHeldSegment) error {
	if len(held) == 0 {
		return mpFail(http.StatusNotFound, "No segment is old enough for the time delay of this endpoint.")
	}
	last := held[len(held)-1]
	ended := rendition.Ended && last.number == rendition.Count
	if d.start == 0 {
		// RFC 8216, 6.2.2: a live playlist keeps three target durations.
		window := max(d.window, 3*float64(target))
		held = slices.DeleteFunc(held, func(s mpHeldSegment) bool { return s.clock <= last.clock-window })
	} else {
		oldest := last.end() - int64(d.startover*1000)
		if held[0].number > 1 {
			oldest = max(oldest, held[0].at)
		}
		if d.start < oldest || d.start >= last.end() {
			return mpFail(http.StatusNotFound, "start is outside the startover window, in which this endpoint holds content from %s to %s.", time.UnixMilli(max(oldest, held[0].at)).UTC().Format(mpClock), time.UnixMilli(last.end()).UTC().Format(mpClock))
		}
		end := d.end
		if end == 0 {
			end = d.start + mpMaxShift.Milliseconds()
		}
		ended = ended || last.end() >= end
		// All segments from the first to the last of the period, because the
		// encoder may set its clock back in between.
		inside := func(s mpHeldSegment) bool { return s.end() > d.start && s.at < end }
		first := slices.IndexFunc(held, inside)
		if first < 0 {
			return mpFail(http.StatusNotFound, "The period has no content.")
		}
		held = held[first:]
		for !inside(held[len(held)-1]) {
			held = held[:len(held)-1]
		}
	}
	var text strings.Builder
	text.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	if rendition.Independent {
		text.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}
	fmt.Fprintf(&text, "#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", target, held[0].number, held[0].breaks)
	if d.playlistType != "" {
		fmt.Fprintf(&text, "#EXT-X-PLAYLIST-TYPE:%s\n", d.playlistType)
	}
	var dated int64
	breaks := held[0].breaks
	for i, s := range held {
		if s.breaks != breaks {
			text.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if d.interval > 0 && (i == 0 || s.breaks != breaks || float64(s.at-dated) >= d.interval*1000) {
			fmt.Fprintf(&text, "#EXT-X-PROGRAM-DATE-TIME:%s\n", time.UnixMilli(s.at).UTC().Format(mpClock))
			dated = s.at
		}
		breaks = s.breaks
		if d.markers {
			for _, marker := range s.markers {
				text.WriteString(marker + "\n")
			}
		}
		fmt.Fprintf(&text, "#EXTINF:%s,\n%s_%d_%d.ts\n", strconv.FormatFloat(s.duration, 'f', -1, 64), url.PathEscape(d.manifest), rendition.Number, s.number)
	}
	if ended {
		text.WriteString("#EXT-X-ENDLIST\n")
	}
	newest := held[len(held)-1]
	w.Header().Set("X-MediaPackage-Manifest-Last-Sequence", strconv.FormatInt(newest.number, 10))
	w.Header().Set("X-MediaPackage-Manifest-Last-Updated", strconv.FormatInt(newest.received, 10))
	return mpWritePlaylist(w, text.String())
}

func mpWritePlaylist(w http.ResponseWriter, text string) error {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", strconv.Itoa(len(text)))
	_, _ = w.Write([]byte(text)) // The player is gone; there is nobody to tell.
	return nil
}

func (q *request) mpSendSegment(w http.ResponseWriter, r *http.Request, channel row, rendition int64, number string, visible int64) error {
	content := &mpContent{q: q}
	var digest []byte
	var received int64
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT id, length, received_ms, digest FROM aws_mediapackage_segments WHERE owner=? AND rendition=? AND number=? AND received_ms<=?", channel.Seq, rendition, number, visible).Scan(&content.segment, &content.length, &received, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return mpFail(http.StatusNotFound, "This segment is not available, or no longer.")
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "video/MP2T")
	w.Header().Set("ETag", `"`+hex.EncodeToString(digest)+`"`)
	http.ServeContent(w, r, "", time.UnixMilli(received), content)
	return nil
}

// mpContent reads a stored segment part by part, so that a player that reads
// slowly keeps neither the database nor more than one part.
type mpContent struct {
	q               *request
	segment, length int64
	at, held        int64
	part            []byte
}

func (c *mpContent) Read(p []byte) (int, error) {
	if c.at >= c.length {
		return 0, io.EOF
	}
	if number := c.at / mpPartBytes; c.part == nil || c.held != number {
		if err := c.q.e.store.db.QueryRowContext(c.q.ctx, "SELECT content FROM aws_mediapackage_parts WHERE id=?", c.segment*mpParts+number).Scan(&c.part); err != nil {
			return 0, err // The segment was removed meanwhile.
		}
		c.held = number
	}
	n := copy(p, c.part[c.at%mpPartBytes:])
	c.at += int64(n)
	return n, nil
}

func (c *mpContent) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += c.at
	case io.SeekEnd:
		offset += c.length
	}
	c.at = offset
	return offset, nil
}
