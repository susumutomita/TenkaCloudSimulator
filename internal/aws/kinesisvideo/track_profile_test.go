package kinesisvideo

import (
	"bytes"
	"strings"
	"testing"
)

// Rewrite one level of a real Matroska fixture. CRCs cover the original data,
// so edited levels omit their optional CRC. Unchanged subtrees keep their bytes.
func rewriteMatroska(t *testing.T, data []byte, path []uint32, replace func([]byte) [][]byte) []byte {
	t.Helper()
	items, err := children(data, path[0] == ebmlHeader || path[0] == segmentID)
	if err != nil {
		t.Fatal(err)
	}
	var result []byte
	found := false
	for _, item := range items {
		switch {
		case item.id == 0xbf:
			continue
		case item.id != path[0]:
			result = append(result, item.wire...)
		case len(path) > 1:
			found = true
			result = appendElement(result, item.id, rewriteMatroska(t, item.data, path[1:], replace))
		default:
			found = true
			for _, payload := range replace(item.data) {
				result = appendElement(result, item.id, payload)
			}
		}
	}
	if !found {
		t.Fatalf("fixture did not contain Matroska element %x", path[0])
	}
	return result
}

func TestKinesisVideoTrackAndSegmentProfile(t *testing.T) {
	original := clip(t)
	parsed, err := ParseFragment(original)
	if err != nil {
		t.Fatal(err)
	}
	omit := func([]byte) [][]byte { return nil }
	twice := func(value []byte) [][]byte { return [][]byte{value, value} }
	replace := func(value []byte) func([]byte) [][]byte {
		return func([]byte) [][]byte { return [][]byte{value} }
	}
	extend := func(id uint32, value []byte) func([]byte) [][]byte {
		return func(data []byte) [][]byte {
			items, err := children(data, false)
			if err != nil {
				t.Fatal(err)
			}
			var payload []byte
			for _, item := range items {
				if item.id != 0xbf {
					payload = append(payload, item.wire...)
				}
			}
			return [][]byte{appendElement(payload, id, value)}
		}
	}
	cases := []struct {
		name   string
		path   []uint32
		change func([]byte) [][]byte
		reason string
	}{
		{"missing document type", []uint32{ebmlHeader, 0x4282}, omit, "DocType"},
		{"missing segment information", []uint32{segmentID, infoID}, omit, "missing"},
		{"repeated segment information", []uint32{segmentID, infoID}, twice, "duplicate"},
		{"different timestamp scale", []uint32{segmentID, infoID, 0x2ad7b1}, replace([]byte{1}), "TimestampScale"},
		{"duplicate timestamp scale", []uint32{segmentID, infoID, 0x2ad7b1}, twice, "TimestampScale"},
		{"linked segment", []uint32{segmentID, infoID}, extend(0x3cb923, []byte{1}), "linked segment"},
		{"attachments outside profile", []uint32{segmentID}, extend(0x1941a469, nil), "unsupported Matroska segment element"},
		{"track table absent", []uint32{segmentID, tracksID}, omit, "missing"},
		{"multiple tracks", []uint32{segmentID, tracksID, 0xae}, twice, "duplicate"},
		{"track table carries a tag", []uint32{segmentID, tracksID}, extend(tagsID, nil), "unsupported entry"},
		{"unsupported track translate", []uint32{segmentID, tracksID, 0xae}, extend(0x6624, nil), "unsupported video track setting"},
		{"zero UID", []uint32{segmentID, tracksID, 0xae, 0x73c5}, replace([]byte{0}), "track UID"},
		{"audio track", []uint32{segmentID, tracksID, 0xae, 0x83}, replace([]byte{2}), "video track"},
		{"reserved track zero", []uint32{segmentID, tracksID, 0xae, 0xd7}, replace([]byte{0}), "track number"},
		{"non-AVC video", []uint32{segmentID, tracksID, 0xae, 0x86}, replace([]byte("V_VP9")), "AVC video track"},
		{"missing video settings", []uint32{segmentID, tracksID, 0xae, 0xe0}, omit, "missing"},
		{"zero video width", []uint32{segmentID, tracksID, 0xae, 0xe0, 0xb0}, replace([]byte{0}), "dimensions"},
		{"height exceeds local limit", []uint32{segmentID, tracksID, 0xae, 0xe0, 0xba}, replace([]byte{0x10, 1}), "dimensions"},
		{"no AVC configuration", []uint32{segmentID, tracksID, 0xae, 0x63a2}, omit, "missing"},
		{"cluster absent", []uint32{segmentID, clusterID}, omit, "missing"},
		{"cluster timestamp absent", []uint32{segmentID, clusterID, 0xe7}, omit, "cluster timestamp"},
		{"no frame in cluster", []uint32{segmentID, clusterID, 0xa3}, omit, "empty video cluster"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseFragment(rewriteMatroska(t, original, tc.path, tc.change))
			if err == nil || !strings.Contains(err.Error(), tc.reason) || got.Frames != 0 {
				t.Fatalf("expected %q refusal, got %d frames and %v", tc.reason, got.Frames, err)
			}
		})
	}
	t.Run("default scale and stored producer timestamps", func(t *testing.T) {
		source := rewriteMatroska(t, original, []uint32{segmentID, infoID, 0x2ad7b1}, omit)
		source = rewriteMatroska(t, source, []uint32{segmentID, clusterID, 0xe7}, replace([]byte{0x04, 0xd2}))
		result, err := ParseFragment(source)
		if err != nil || result.ClusterMilliseconds != 1234 || result.Frames != parsed.Frames || !bytes.Equal(result.tracks, parsed.tracks) {
			t.Fatalf("relative clock and unchanged video track: %d, %d, %v", result.ClusterMilliseconds, result.Frames, err)
		}
		wire, err := result.MediaChunk("3", "1.234", "1.235", "example-cursor", "0")
		if err != nil {
			t.Fatal(err)
		}
		back, err := ParseFragment(wire)
		if err != nil || back.ClusterMilliseconds != 1234 || !bytes.Equal(back.cluster, result.cluster) || !bytes.Equal(back.tracks, result.tracks) {
			t.Fatalf("stored segment readback: %v", err)
		}
	})
}
