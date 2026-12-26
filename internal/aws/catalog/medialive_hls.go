package catalog

import (
	"bytes"
	"errors"
	"math"
)

// An HLS input of a running MediaLive channel: the playlist is read again
// while it is live, and its segments a little before they are due.

const (
	mlAhead       = 15 * mlSecond // of the segments that are read before they are due
	mlMaxSegments = 20            // read in one round
	mlMaxHeld     = 16 << 20      // bytes of the frames that wait, after which no further segment is read
)

type mlPull struct {
	playlist   string // the chosen media playlist
	begun      bool
	queue      []mpListed
	next       int64 // the media sequence number after the queue
	again      int64 // when the playlist is read again
	over       bool  // the playlist has its end
	broken     bool  // segments before the queue were not read
	unbuffered bool
}

func (h *mlPull) due(leg *mlLeg, now int64) bool {
	return !h.over && now >= h.again || len(h.queue) > 0 && leg.start+leg.length < now+mlAhead
}

// pull reads the playlist when it is due and then segments.
func (l *mlLeg) pull(fetch func(name string, limit int) ([]byte, error), first string, now int64) error {
	h := &l.hls
	if h.playlist == "" {
		body, err := fetch(first, mpPlaylistBytes)
		if err != nil {
			return err
		}
		h.playlist = first
		if bytes.Contains(body, []byte("#EXT-X-STREAM-INF")) {
			if h.playlist, err = mlVariantOf(body, l.input.bandwidth); err != nil {
				return err
			}
		}
	}
	if !h.over && now >= h.again {
		body, err := fetch(h.playlist, mpPlaylistBytes)
		if err != nil {
			return err
		}
		list, err := mpParseMedia(body)
		if err != nil {
			return mlUnreadable(err)
		}
		end := list.Sequence + int64(len(list.Segments))
		if !h.begun {
			if h.next = list.Sequence; !list.Ended && l.input.buffer > 0 {
				h.next = max(h.next, end-int64(l.input.buffer))
			}
			h.begun, h.unbuffered = len(list.Segments) > 0, !list.Ended && l.input.buffer == 0
		}
		if end < h.next || h.next < list.Sequence {
			// The source counts from the start again, or was faster than the channel.
			h.next, h.broken = list.Sequence, true
		}
		if gone := list.Sequence - (h.next - int64(len(h.queue))); gone > 0 {
			h.queue, h.broken = h.queue[min(gone, int64(len(h.queue))):], true
		}
		h.queue = append(h.queue, list.Segments[h.next-list.Sequence:]...)
		h.next, h.over, h.again = end, list.Ended, now+list.Target*mlSecond/2
	}
	for range mlMaxSegments {
		if len(h.queue) == 0 || l.held() >= mlMaxHeld || l.loaded && l.start+l.length >= now+mlAhead || !l.loaded && l.length >= mlAhead {
			break
		}
		segment := h.queue[0]
		h.queue = h.queue[1:]
		body, err := fetch(segment.Name, mjMaxFile)
		if err == nil {
			err = l.load(body, h.broken || segment.Break)
		}
		if h.broken = err != nil; err != nil {
			return err // a segment that cannot be read is left out
		}
	}
	if l.tracks == nil {
		return &mlProblem{mlNoAudio, "the playlist lists no segment yet"}
	}
	l.complete = h.over && len(h.queue) == 0
	return nil
}

// held is the size of the frames that wait to be played.
func (l *mlLeg) held() (size int) {
	for _, track := range l.tracks {
		for _, frame := range track.frames {
			size += len(frame.data)
		}
	}
	return size
}

func mlUnreadable(err error) error {
	var refused *mtFailure
	if errors.As(err, &refused) {
		return &mlProblem{mlInaccessible, refused.Error()}
	}
	return err
}

// mlVariantOf chooses "the HLS stream with the m3u8 BANDWIDTH that most closely
// matches this value", otherwise the highest.
func mlVariantOf(body []byte, bandwidth int64) (string, error) {
	main, err := mpParseMaster(body)
	if err != nil {
		return "", mlUnreadable(err)
	}
	name, best := "", math.Inf(1)
	for _, variant := range main.Variants {
		stated, _ := mpNumber(variant.get("BANDWIDTH"))
		distance := math.Abs(float64(stated - bandwidth))
		if bandwidth == 0 {
			distance = -float64(stated)
		}
		if distance < best {
			name, best = variant.Name, distance
		}
	}
	return name, nil
}
