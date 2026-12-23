package catalog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// miEl is one element of a synthetic DICOM data set built at run time.
type miEl struct {
	tag   uint32
	vr    string
	value []byte
	// undefined writes the value with an undefined length; value then holds
	// the encoded items and the sequence delimitation is appended.
	undefined bool
}

func miStr(tag uint32, vr, s string) miEl {
	if len(s)%2 == 1 {
		s += " "
	}
	return miEl{tag: tag, vr: vr, value: []byte(s)}
}

func miUS(tag uint32, v uint16) miEl {
	b := make([]byte, 2)
	binary.LittleEndian.PutUint16(b, v)
	return miEl{tag: tag, vr: "US", value: b}
}

func miEncode(buf *bytes.Buffer, e miEl, explicit bool) {
	_ = binary.Write(buf, binary.LittleEndian, uint16(e.tag>>16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(e.tag))
	length := uint32(len(e.value))
	if e.undefined {
		length = 0xFFFFFFFF
	}
	switch {
	case !explicit:
		_ = binary.Write(buf, binary.LittleEndian, length)
	case miLongVRs[e.vr]:
		buf.WriteString(e.vr)
		buf.Write([]byte{0, 0})
		_ = binary.Write(buf, binary.LittleEndian, length)
	default:
		buf.WriteString(e.vr)
		_ = binary.Write(buf, binary.LittleEndian, uint16(length))
	}
	buf.Write(e.value)
	if e.undefined {
		buf.Write([]byte{0xFE, 0xFF, 0xDD, 0xE0, 0, 0, 0, 0})
	}
}

// miP10 builds a DICOM P10 object with the transfer syntax ts.
func miP10(ts string, elements ...miEl) []byte {
	var buf bytes.Buffer
	buf.Write(make([]byte, 128))
	buf.WriteString("DICM")
	if ts != "" {
		miEncode(&buf, miStr(0x00020010, "UI", ts), true)
	}
	for _, e := range elements {
		miEncode(&buf, e, ts != miImplicitLE)
	}
	return buf.Bytes()
}

// miItems encodes items for an undefined-length sequence value.
func miItems(explicit bool, undefinedItem bool, nested ...miEl) []byte {
	var body bytes.Buffer
	for _, e := range nested {
		miEncode(&body, e, explicit)
	}
	var buf bytes.Buffer
	buf.Write([]byte{0xFE, 0xFF, 0x00, 0xE0})
	if undefinedItem {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0xFFFFFFFF))
		buf.Write(body.Bytes())
		buf.Write([]byte{0xFE, 0xFF, 0x0D, 0xE0, 0, 0, 0, 0})
	} else {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(body.Len()))
		buf.Write(body.Bytes())
	}
	return buf.Bytes()
}

// miBasic is a minimal instance of one study and series.
func miBasic(study, series, sop string, extra ...miEl) []miEl {
	return append([]miEl{
		miStr(0x00080016, "UI", "1.2.840.10008.5.1.4.1.1.2"),
		miStr(0x00080018, "UI", sop),
		miStr(0x00080060, "CS", "CT"),
		miStr(0x00100010, "PN", "SYNTHETIC^ONE"),
		miStr(0x00100020, "LO", "SYN-001"),
		miStr(0x0020000D, "UI", study),
		miStr(0x0020000E, "UI", series),
		miStr(0x00200011, "IS", "3"),
		miUS(0x00280010, 4),
		miUS(0x00280011, 4),
	}, extra...)
}

func TestMedicalImagingParsesExplicitAndImplicitData(t *testing.T) {
	for _, ts := range []string{miExplicitLE, miImplicitLE, "1.2.840.10008.1.2.4.90"} {
		data := miP10(ts, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
			// An element after the pixel data is never read.
			miEl{tag: miPixelData, vr: "OW", value: []byte{1, 2, 3, 4}},
			miStr(0x00081030, "LO", "AFTER PIXELS"))...)
		got, err := miParse(data)
		if err != nil {
			t.Fatalf("%s: %v", ts, err)
		}
		if got.TransferSyntax != ts || got.text(miPatient, "PatientName") != "SYNTHETIC^ONE" || got.text(miStudy, "StudyInstanceUID") != "1.2.3" ||
			got.text(miSeries, "Modality") != "CT" || got.Levels[miSeries]["SeriesNumber"] != "3" || got.Levels[miInstance]["Rows"] != int64(4) {
			t.Fatalf("%s: %+v", ts, got)
		}
		if _, ok := got.Levels[miStudy]["StudyDescription"]; ok {
			t.Fatalf("%s: an element after the pixel data was read", ts)
		}
	}
}

func TestMedicalImagingSkipsSequencesAndUnknownElements(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		ts := miExplicitLE
		if !explicit {
			ts = miImplicitLE
		}
		deep := miItems(explicit, true, miStr(0x00080100, "SH", "CODE"))
		nested := miItems(explicit, false, miEl{tag: 0x00400275, vr: "SQ", value: deep, undefined: true})
		data := miP10(ts, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
			miEl{tag: 0x00081032, vr: "SQ", value: nested, undefined: true},
			miEl{tag: 0x00081250, vr: "SQ", value: miItems(explicit, true, miStr(0x0020000E, "UI", "9.9"),
				miEl{tag: 0x00400275, vr: "SQ", value: deep, undefined: true}), undefined: true},
			miEl{tag: 0x00081110, vr: "SQ", value: miItems(explicit, false, miStr(0x00081150, "UI", "1.2"))},
			miStr(0x00091001, "LO", "PRIVATE"),
			miStr(0x00081030, "LO", "SYNTHETIC STUDY"))...)
		got, err := miParse(data)
		if err != nil {
			t.Fatalf("explicit=%v: %v", explicit, err)
		}
		if got.text(miStudy, "StudyDescription") != "SYNTHETIC STUDY" || got.text(miSeries, "SeriesInstanceUID") != "1.2.3.4" {
			t.Fatalf("explicit=%v: the element after the sequences was not read: %+v", explicit, got)
		}
	}
}

func TestMedicalImagingRefusesFilesItCannotRead(t *testing.T) {
	long := strings.Repeat("A", 258)
	cases := map[string][]byte{
		"not P10":            []byte("plain text, not DICOM"),
		"no transfer syntax": miP10("", miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
		"deflated":           miP10("1.2.840.10008.1.2.1.99", miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
		"big endian":         miP10("1.2.840.10008.1.2.2", miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
		"unknown syntax":     miP10("1.2.999", miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
		"no study":           miP10(miExplicitLE, miStr(0x0020000E, "UI", "1.2.3.4"), miStr(0x00080018, "UI", "1.2.3.4.5")),
		"no series":          miP10(miExplicitLE, miStr(0x0020000D, "UI", "1.2.3"), miStr(0x00080018, "UI", "1.2.3.4.5")),
		"no instance":        miP10(miExplicitLE, miStr(0x0020000D, "UI", "1.2.3"), miStr(0x0020000E, "UI", "1.2.3.4")),
		"long patient id":    miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miStr(0x00100020, "LO", long))...),
		"bad US":             miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miEl{tag: 0x00280100, vr: "US", value: []byte{1, 2, 3, 4}})...),
		"bad IS":             miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miStr(0x00200013, "IS", "x1"))...),
		"latin-1":            miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miEl{tag: 0x00100010, vr: "PN", value: []byte{'M', 0xFC, 'L', 'L'}})...),
		"control character":  miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miStr(0x00081030, "LO", "A\tB"))...),
		"truncated":          miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...)[:150],
		"bad VR":             append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...), 0x08, 0x00, 0x30, 0x10, 'l', 'o', 2, 0, 'A', ' '),
		"stray item":         append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...), 0xFE, 0xFF, 0x00, 0xE0, 0, 0, 0, 0),
		"long value":         append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...), 0x08, 0x00, 0x30, 0x10, 'O', 'B', 0, 0, 0xFF, 0, 0, 0),
		"short long header":  append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...), 0x08, 0x00, 0x30, 0x10, 'O', 'B', 0, 0),
		"unterminated sequence": append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
			0x08, 0x00, 0x32, 0x10, 'S', 'Q', 0, 0, 0xFF, 0xFF, 0xFF, 0xFF),
		"unterminated item": append(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5")...),
			0x08, 0x00, 0x32, 0x10, 'S', 'Q', 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFE, 0xFF, 0x00, 0xE0, 0xFF, 0xFF, 0xFF, 0xFF),
		"bad sequence item": miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
			miEl{tag: 0x00081032, vr: "SQ", value: []byte{0x08, 0x00, 0x30, 0x10, 0, 0, 0, 0}, undefined: true})...),
		"oversized item": miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
			miEl{tag: 0x00081032, vr: "SQ", value: []byte{0xFE, 0xFF, 0x00, 0xE0, 0xFF, 0xFF, 0, 0}, undefined: true})...),
		"bad item element": miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
			miEl{tag: 0x00081032, vr: "SQ", value: miItems(true, true, miEl{tag: 0x00081150, vr: "UI", value: make([]byte, 0)})[:12], undefined: true})...),
	}
	// Sequences nested deeper than the limit are refused instead of recursing.
	deep := miItems(true, true, miStr(0x00080100, "SH", "CODE"))
	for i := 0; i < miMaxDepth+1; i++ {
		deep = miItems(true, true, miEl{tag: 0x00400275, vr: "SQ", value: deep, undefined: true})
	}
	cases["too deep"] = miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5", miEl{tag: 0x00081032, vr: "SQ", value: deep, undefined: true})...)
	for name, data := range cases {
		_, err := miParse(data)
		var fe *miFileError
		if !errors.As(err, &fe) || fe.Error() == "" {
			t.Fatalf("%s: want a file error, got %v", name, err)
		}
	}
	if _, err := miParse(cases["no transfer syntax"]); err.Error() != "DICOM attribute TransferSyntaxUID does not exist" {
		t.Fatalf("the documented message for a missing transfer syntax: %v", err)
	}
}

func TestMedicalImagingEmptyValuesAreNull(t *testing.T) {
	got, err := miParse(miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.4", "1.2.3.4.5",
		miEl{tag: 0x00100030, vr: "DA", value: nil}, miStr(0x00100040, "CS", "  "))...))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := got.Levels[miPatient]["PatientBirthDate"]; !ok || v != nil {
		t.Fatalf("an empty element is kept as null: %+v", got.Levels[miPatient])
	}
	if v, ok := got.Levels[miPatient]["PatientSex"]; !ok || v != nil {
		t.Fatalf("a value of padding only is null: %+v", got.Levels[miPatient])
	}
}
