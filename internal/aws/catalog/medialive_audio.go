package catalog

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
)

// The media of a running MediaLive channel: the Dolby Digital (AC-3) and Dolby
// Digital Plus (E-AC-3) frames of an MPEG transport stream, which the channel
// passes through unchanged, and the packed audio segments it writes them into.
// Times are ticks of the 90 kHz clock that a transport stream and an HLS
// timestamp use.

const (
	mlSecond = 90000

	// Simulator limits of one file, which bound the work and the memory that a
	// source can cost: an AC-3 file of mjMaxFile bytes has fewer frames.
	mlMaxFrames   = 1 << 16
	mlMaxPrograms = 32
	// mlMaxDensity is the bytes for one sample of the largest E-AC-3 substream,
	// 4096 bytes in 256 samples: 6.144 Mbit/s at 48 kHz.
	mlMaxDensity = 16
)

// mlStream is one audio stream of a program. Codec is empty when it is not a
// Dolby stream.
type mlStream struct {
	pid             int
	codec, language string
}

// content is what two entries of a program map table for the same audio share.
func (s mlStream) content() mlStream { return mlStream{pid: s.pid, codec: s.codec} }

// mlUnit is one access unit of a file. pts is -1 when it has no stamp.
type mlUnit struct {
	data               []byte
	samples, rate, pts int64
}

// mlFrame is one access unit that a channel plays. at counts from the first
// audio of its input.
type mlFrame struct {
	at, end int64
	data    []byte
}

// mlProblem is why an input or an output of a channel does not work, with the
// alert type that the MediaLive user guide lists for it.
type mlProblem struct{ alert, message string }

func (p *mlProblem) Error() string { return p.alert + ": " + p.message }

const (
	mlInaccessible = "Input Resource is Inaccessible"
	mlNoAudio      = "Audio Not Detected"
	mlNoPID        = "Audio PID Missing"
	mlNoVideo      = "Video Not Detected"
	mlNoWrite      = "Failed to Write to Output"
	mlNoDelete     = "Failed to Delete Output File"
	mlPaused       = "Output Group is Paused"
	mlNoGet        = "HTTP Get Failed"
	mlNoBuffer     = "Live HLS Input Has No BufferSegments Set"
)

// mlProgram reads the audio streams of the first program with video of a
// transport stream, in the order of its program map table.
func mlProgram(file []byte) (streams []mlStream, err error) {
	if len(file) == 0 || len(file)%188 != 0 {
		return nil, &mlProblem{mlInaccessible, "it is not a file of 188-byte MPEG transport stream packets"}
	}
	for packet := range slices.Chunk(file, 188) {
		if packet[0] != 0x47 {
			return nil, &mlProblem{mlInaccessible, "it is not a file of 188-byte MPEG transport stream packets"}
		}
	}
	association, programs, mapped := mpSection(file, 0, 0x00), 0, false
	for i := 8; i+4 <= len(association)-4 && programs < mlMaxPrograms; i += 4 {
		if association[i] == 0 && association[i+1] == 0 {
			continue // the network information table
		}
		programs++
		program := mpSection(file, int(association[i+2]&0x1f)<<8|int(association[i+3]), 0x02)
		if len(program) < 16 {
			continue
		}
		mapped = true
		if streams, video := mlStreams(program); video {
			return streams, nil
		}
	}
	if !mapped {
		return nil, &mlProblem{mlInaccessible, "it has no program association and program map table"}
	}
	return nil, &mlProblem{mlNoVideo, "MediaLive takes a file or HLS source only when it contains video beside the audio"}
}

// mlStreams reads a program map table.
func mlStreams(program []byte) (streams []mlStream, video bool) {
	end := len(program) - 4
	for i := 12 + (int(program[10]&0x0f)<<8 | int(program[11])); i+5 <= end; {
		kind, stream := program[i], mlStream{pid: int(program[i+1]&0x1f)<<8 | int(program[i+2])}
		next := i + 5 + (int(program[i+3]&0x0f)<<8 | int(program[i+4]))
		audio := false
		switch kind {
		case 0x01, 0x02, 0x1b, 0x24:
			video = true
		case 0x81:
			stream.codec, audio = "ac-3", true
		case 0x87:
			stream.codec, audio = "ec-3", true
		case 0x03, 0x04, 0x0f, 0x11, 0x1c:
			audio = true
		}
		for d := i + 5; d+2 <= min(next, end); d += 2 + int(program[d+1]) {
			value := program[d+2 : max(d+2, min(d+2+int(program[d+1]), next, end))]
			switch {
			case program[d] == 0x0a && len(value) >= 3:
				stream.language = string(value[:3])
			case kind == 0x06 && program[d] == 0x6a:
				stream.codec, audio = "ac-3", true
			case kind == 0x06 && program[d] == 0x7a:
				stream.codec, audio = "ec-3", true
			}
		}
		if audio {
			streams = append(streams, stream)
		}
		i = next
	}
	return streams, video
}

// mlSelector is the audio that an audio selector extracts: a PID, a language
// or a track number, or the first audio.
type mlSelector struct {
	byPID      bool
	pid, track int
	language   string
}

func (s mlSelector) find(streams []mlStream) (mlStream, error) {
	for i, stream := range streams {
		if s.byPID && stream.pid != s.pid || s.track > 0 && i+1 != s.track || s.language != "" && stream.language != s.language {
			continue
		}
		if stream.codec == "" {
			return stream, &mlProblem{mlNoAudio, "the selected audio is not Dolby Digital or Dolby Digital Plus, which the pass-through codec needs"}
		}
		return stream, nil
	}
	if s.byPID {
		return mlStream{}, &mlProblem{mlNoPID, "the PID of the audio selector carries no audio"}
	}
	return mlStream{}, &mlProblem{mlNoAudio, "no audio matches the audio selector"}
}

// mlClock gives the frames of one stream their times, also across files: the
// 33-bit stamps start again, and a source may jump.
type mlClock struct {
	started, broken bool  // broken: the next stamp goes on from the last frame
	last            int64 // the last stamp as read
	media           int64 // the same without the 33-bit limit, and without jumps
	anchor, samples int64 // the next frame is this many samples after the anchor
	rate            int64 // of these samples
}

func (c *mlClock) next() int64 { return c.anchor + c.samples*mlSecond/max(1, c.rate) }

// play gives the next frame its time.
func (c *mlClock) play(unit mlUnit) mlFrame {
	if unit.rate != c.rate {
		c.anchor, c.samples, c.rate = c.next(), 0, unit.rate
	}
	at := c.next()
	c.samples += unit.samples
	return mlFrame{at: at, end: c.next(), data: unit.data}
}

// stamp takes the time that a PES packet gives its first frame. A frame that
// is a little off follows the one before it; missing audio leaves a gap.
func (c *mlClock) stamp(pts, origin int64) {
	if !c.started {
		c.started, c.media = true, mlSpan(origin, pts)
		c.anchor = c.media
	} else {
		c.media += mlSpan(c.last, pts)
		switch ahead := c.media - c.next(); {
		case c.broken:
			c.media -= ahead
		case ahead > mlSecond/20 && ahead < 10*mlSecond:
			c.anchor, c.samples = c.media, 0
		case ahead >= 10*mlSecond || ahead < -mlSecond/20:
			c.media -= ahead
		}
	}
	c.last, c.broken = pts, false
}

// mlSpan is the time between two 33-bit stamps, the shorter way around.
func mlSpan(from, to int64) int64 { return (to - from) << 31 >> 31 }

// mlElementary is the content of one PID. Each mark is the stamp of the first
// frame that starts at or after an offset.
type mlElementary struct {
	data  []byte
	marks []mlMark
}

type mlMark struct {
	offset int
	pts    int64
}

func mlExtract(file []byte, pid int) (es mlElementary, err error) {
	counter, open := byte(0xff), false
	for packet := range slices.Chunk(file, 188) {
		if int(packet[1]&0x1f)<<8|int(packet[2]) != pid || packet[3]&0x10 == 0 || packet[3]&0x0f == counter {
			continue // another stream, no payload, or a packet that is sent twice
		}
		if packet[3]&0xc0 != 0 {
			return es, &mlProblem{mlNoAudio, "the selected audio is encrypted"}
		}
		counter = packet[3] & 0x0f
		payload := packet[4:]
		if packet[3]&0x20 != 0 {
			payload = payload[min(len(payload), 1+int(payload[0])):]
		}
		if packet[1]&0x40 != 0 {
			open = len(payload) >= 14 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 && 9+int(payload[8]) <= len(payload)
			if !open {
				continue
			}
			if p := payload[9:]; payload[7]&0x80 != 0 {
				es.marks = append(es.marks, mlMark{len(es.data), int64(p[0]>>1&7)<<30 | int64(p[1])<<22 | int64(p[2]>>1)<<15 | int64(p[3])<<7 | int64(p[4]>>1)})
			}
			payload = payload[9+int(payload[8]):]
		}
		if open {
			es.data = append(es.data, payload...)
		}
	}
	return es, nil
}

func mlTooLong() error {
	return &mlProblem{mlNoAudio, fmt.Sprintf("the selected audio has more than %d frames in one file, the most that the simulator reads", mlMaxFrames)}
}

// units reads at most room access units. They keep nothing else of the file.
func (es mlElementary) units(codec string, room int) (list []mlUnit, err error) {
	marks, begin := es.marks, 0
	for at := 0; at < len(es.data); {
		size, samples, rate, main := mlSyncframe(es.data[at:], codec)
		if size == 0 {
			at++ // look for the next frame after damaged data
			continue
		}
		if at+size > len(es.data) {
			break
		}
		last := len(list) - 1
		switch {
		case main:
			if len(list) == room {
				return nil, mlTooLong()
			}
			unit := mlUnit{samples: samples, rate: rate, pts: -1}
			for ; len(marks) > 0 && marks[0].offset <= at; marks = marks[1:] {
				unit.pts = marks[0].pts
			}
			list, last, begin = append(list, unit), last+1, at
		case last < 0 || begin+len(list[last].data) != at:
			at += size // a dependent substream without the frame it belongs to
			continue
		}
		at += size
		if list[last].data = es.data[begin:at]; int64(at-begin) > mlMaxDensity*list[last].samples {
			return nil, &mlProblem{mlNoAudio, fmt.Sprintf("a frame of the selected audio has more than %d bytes for each sample, the most that the simulator reads", mlMaxDensity)}
		}
	}
	for i := range list {
		list[i].data = bytes.Clone(list[i].data)
	}
	return list, nil
}

// mlSyncframe reads the header of an AC-3 or E-AC-3 syncframe (ETSI TS 102
// 366). size is 0 when data starts with no frame of the codec.
func mlSyncframe(data []byte, codec string) (size int, samples, rate int64, main bool) {
	if len(data) < 8 || data[0] != 0x0b || data[1] != 0x77 {
		return 0, 0, 0, false
	}
	rates, code := []int64{48000, 44100, 32000}, data[4]>>6
	if version := data[5] >> 3; codec == "ac-3" {
		if version > 8 || code == 3 || data[4]&0x3f >= 38 {
			return 0, 0, 0, false
		}
		kilobits := []int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}[data[4]&0x3f>>1]
		words := kilobits * 1000 * 1536 / int(rates[code]) / 16
		if code == 1 {
			words += int(data[4] & 1)
		}
		return 2 * words, 1536, rates[code], true
	} else if version < 11 || version > 16 {
		return 0, 0, 0, false
	}
	blocks := int64(6)
	if code == 3 {
		if code = data[4] >> 4 & 3; code == 3 {
			return 0, 0, 0, false
		}
		rate = rates[code] / 2
	} else {
		rate, blocks = rates[code], []int64{1, 2, 3, 6}[data[4]>>4&3]
	}
	if size = 2 * (int(data[2]&7)<<8 | int(data[3]) + 1); size < 8 {
		return 0, 0, 0, false
	}
	return size, 256 * blocks, rate, data[2]>>6 != 1 && data[2]>>3&7 == 0
}

// mlPackedAudio is a packed audio segment (RFC 8216, section 3.4): the frames
// after an ID3 tag with the time of the first one.
func mlPackedAudio(at int64, frames [][]byte) []byte {
	const owner = "com.apple.streaming.transportStreamTimestamp\x00"
	tag := []byte("ID3\x04\x00\x00\x00\x00\x00")
	tag = append(tag, byte(10+len(owner)+8))
	tag = append(tag, "PRIV\x00\x00\x00"...)
	tag = append(tag, byte(len(owner)+8), 0, 0)
	tag = append(tag, owner...)
	tag = binary.BigEndian.AppendUint64(tag, uint64(at)&(1<<33-1))
	return slices.Concat(tag, slices.Concat(frames...))
}
