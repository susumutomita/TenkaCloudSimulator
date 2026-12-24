package catalog

import (
	"encoding/binary"
	"fmt"
	"slices"
)

// MediaConvertFailure ends a job with status ERROR. Code is one that the
// MediaConvert user guide documents for the cause.
type MediaConvertFailure struct {
	Code    int
	Message string
}

func (f *MediaConvertFailure) Error() string { return f.Message }

func mjFail(code int, format string, args ...any) error {
	return &MediaConvertFailure{Code: code, Message: fmt.Sprintf(format, args...)}
}

const (
	wavPCM        = 1
	wavExtensible = 0xFFFE
)

// wavGUID is what follows the format tag in the SubFormat of a
// WAVE_FORMAT_EXTENSIBLE file (KSDATAFORMAT_SUBTYPE_*).
var wavGUID = []byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71}

// wavAudio is the PCM audio of a WAV file: data holds whole frames.
type wavAudio struct {
	channels, bytes, rate int
	data                  []byte
}

func (a wavAudio) frames() int { return len(a.data) / (a.channels * a.bytes) }

// parseWAV finds the audio of a RIFF/WAVE file. A chunk that declares more
// bytes than the file holds is a truncated file, never shorter audio. The size
// in the RIFF header is not used, because recorders often leave it wrong.
func parseWAV(file []byte) (a wavAudio, err error) {
	if len(file) < 12 || string(file[:4]) != "RIFF" || string(file[8:12]) != "WAVE" {
		return a, mjFail(1010, "Failed probe/open: [No parser found for container]. The simulator opens RIFF/WAVE files only.")
	}
	for rest := file[12:]; len(rest) > 0; {
		if len(rest) < 8 {
			return a, mjFail(1076, "Demuxer: [End of file hit inside a chunk header]. Is file truncated?")
		}
		id, size := string(rest[:4]), uint64(binary.LittleEndian.Uint32(rest[4:]))
		rest = rest[8:]
		if size > uint64(len(rest)) {
			return a, mjFail(1076, "Demuxer: [Chunk %q declares %d bytes and %d follow]. Is file truncated?", id, size, len(rest))
		}
		chunk := rest[:size]
		switch id {
		case "fmt ":
			if a, err = wavFormat(chunk); err != nil {
				return a, err
			}
		case "data":
			switch {
			case a.channels == 0:
				return a, mjFail(1075, "Demuxer: [The data chunk has no fmt chunk before it].")
			case len(chunk)%(a.channels*a.bytes) != 0:
				return a, mjFail(1075, "Demuxer: [The data chunk ends inside a sample frame].")
			case len(chunk) > 0:
				a.data = chunk
				return a, nil
			}
		}
		// A chunk of an odd size is followed by a pad byte that size leaves out.
		rest = rest[min(size+size&1, uint64(len(rest))):]
	}
	return a, mjFail(1040, "Invalid audio track specified for audio_selector [1]. Audio track [1] not found in input container.")
}

// wavFormat reads a fmt chunk. Only integer PCM in whole bytes is audio the
// simulator decodes. The valid bits of an extensible format are the high bits
// of each sample, so the size of the container is the bit depth.
func wavFormat(chunk []byte) (a wavAudio, err error) {
	if len(chunk) < 16 {
		return a, mjFail(1075, "Demuxer: [The fmt chunk has %d bytes, fewer than 16].", len(chunk))
	}
	word := func(at int) int { return int(binary.LittleEndian.Uint16(chunk[at:])) }
	tag, bits := word(0), word(14)
	if tag == wavExtensible {
		if len(chunk) < 40 {
			return a, mjFail(1075, "Demuxer: [The extensible fmt chunk has %d bytes, fewer than 40].", len(chunk))
		}
		if tag = word(24); !slices.Equal(chunk[26:40], wavGUID) {
			tag = 0
		}
	}
	if tag != wavPCM || !slices.Contains([]int{8, 16, 24, 32}, bits) {
		return a, mjFail(1030, "Audio codec [WAVE format 0x%04X, %d bits] for track [1] is not a supported input audio codec. The simulator decodes integer PCM of 8, 16, 24 or 32 bits.", tag, bits)
	}
	a = wavAudio{channels: word(2), bytes: bits / 8, rate: int(binary.LittleEndian.Uint32(chunk[4:]))}
	if a.channels == 0 || a.rate == 0 || word(12) != a.channels*a.bytes {
		return wavAudio{}, mjFail(1075, "Demuxer: [The fmt chunk declares %d channels, %d Hz and blocks of %d bytes, which do not agree].", a.channels, a.rate, word(12))
	}
	return a, nil
}

// sample reads one sample as a signed integer of its own bit depth.
func (a wavAudio) sample(at int) int64 {
	switch b := a.data[at:]; a.bytes {
	case 1:
		return int64(b[0]) - 128 // 8-bit WAV audio is unsigned
	case 2:
		return int64(int16(binary.LittleEndian.Uint16(b)))
	case 3:
		return int64(b[0]) | int64(b[1])<<8 | int64(int8(b[2]))<<16
	default:
		return int64(int32(binary.LittleEndian.Uint32(b)))
	}
}

// wavRound divides by 2^drop and rounds to the nearest integer, a tie to the
// even one. A negative drop multiplies, which is exact.
func wavRound(v int64, drop int) int64 {
	if drop <= 0 {
		return v << -drop
	}
	quotient, half := v>>drop, int64(1)<<(drop-1)
	if rest := v - quotient<<drop; rest > half || rest == half && quotient&1 == 1 {
		quotient++
	}
	return quotient
}

// wavTarget is the format of an output; zero keeps what the input has.
type wavTarget struct {
	Bits, Channels, Rate int
	Extensible           bool
}

// resolve completes the target for an input, or says why the simulator cannot
// make it. An omitted bit depth is the input's within the 16 to 24 bits that
// WavSettings allows.
func (t wavTarget) resolve(a wavAudio) (wavTarget, error) {
	if a.channels > 2 {
		return t, mjFail(1040, "The input has %d channels. The simulator converts mono and stereo audio only.", a.channels)
	}
	if t.Bits == 0 {
		t.Bits = min(max(a.bytes*8, 16), 24)
	}
	if t.Channels == 0 {
		t.Channels = a.channels
	}
	if t.Rate == 0 {
		t.Rate = a.rate
	}
	if t.Rate != a.rate {
		return t, mjFail(1040, "The input has %d Hz and the output asks for %d Hz. The simulator does not resample audio.", a.rate, t.Rate)
	}
	if t.Rate < 8000 || t.Rate > 192000 {
		return t, mjFail(1040, "The input has %d Hz. WAV outputs have a sample rate from 8000 to 192000 Hz.", a.rate)
	}
	return t, nil
}

// size is the length of the file that write returns.
func (t wavTarget) size(a wavAudio) int64 {
	data := int64(a.frames()) * int64(t.Channels*t.Bits/8)
	return int64(len(t.header(0))) + data + data&1
}

// header is everything before the samples, for data bytes of them.
func (t wavTarget) header(data uint32) []byte {
	block := t.Channels * t.Bits / 8
	le := binary.LittleEndian
	tag, format := uint16(wavPCM), uint32(16)
	if t.Extensible {
		tag, format = wavExtensible, 40
	}
	out := append(make([]byte, 0, 68), "RIFF"...)
	out = le.AppendUint32(out, 4+8+format+8+data+data&1)
	out = append(out, "WAVEfmt "...)
	out = le.AppendUint32(out, format)
	out = le.AppendUint16(le.AppendUint16(out, tag), uint16(t.Channels))
	out = le.AppendUint32(le.AppendUint32(out, uint32(t.Rate)), uint32(t.Rate*block))
	out = le.AppendUint16(le.AppendUint16(out, uint16(block)), uint16(t.Bits))
	if t.Extensible {
		speakers := uint32(0x4) // front center
		if t.Channels == 2 {
			speakers = 0x3 // front left and right
		}
		out = le.AppendUint32(le.AppendUint16(le.AppendUint16(out, 22), uint16(t.Bits)), speakers)
		out = append(le.AppendUint16(out, wavPCM), wavGUID...)
	}
	return le.AppendUint32(append(out, "data"...), data)
}

// write converts the audio. Every output sample is computed exactly and rounded
// once: mono is (left+right)/2, stereo repeats a mono input on both channels.
// No dither is added, so the same input always gives the same bytes.
func (t wavTarget) write(a wavAudio) []byte {
	drop, most := a.bytes*8-t.Bits, int64(1)<<(t.Bits-1)-1
	size := t.size(a)
	head := t.header(uint32(int64(a.frames()) * int64(t.Channels*t.Bits/8)))
	out := append(make([]byte, 0, size), head...)
	put := func(v int64, drop int) {
		v = min(wavRound(v, drop), most) // rounding up can pass the largest sample
		if t.Bits == 24 {
			out = append(out, byte(v), byte(v>>8), byte(v>>16))
		} else {
			out = append(out, byte(v), byte(v>>8))
		}
	}
	for at := 0; at < len(a.data); at += a.channels * a.bytes {
		left := a.sample(at)
		right := left
		if a.channels == 2 {
			right = a.sample(at + a.bytes)
		}
		if t.Channels == 1 {
			put(left+right, drop+1)
			continue
		}
		put(left, drop)
		put(right, drop)
	}
	return append(out, make([]byte, size-int64(len(out)))...)
}
