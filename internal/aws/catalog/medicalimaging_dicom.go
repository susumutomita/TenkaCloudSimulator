package catalog

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A bounded DICOM P10 reader for HealthImaging imports. It reads the file
// meta information and the data set up to the pixel data, and keeps the
// elements of miElements. Pixel data is never read, decoded or stored.

// miLevel is the HealthImaging metadata level an element is normalized to.
type miLevel int

const (
	miPatient miLevel = iota
	miStudy
	miSeries
	miInstance
)

// miElement is one data element the simulator keeps: its keyword, the level
// of the normalized metadata, its value representation (used for implicit VR
// data sets) and the import length limit from the developer guide's "DICOM
// element constraints" page (0 when the page lists none).
type miElement struct {
	keyword string
	level   miLevel
	vr      string
	max     int
}

// miElements are the elements an import keeps, keyed by group<<16|element.
// Patient, study and series elements come from the developer guide's
// "Metadata normalization" page; instance elements are the SOP identity and
// the image pixel description. Every other element is dropped.
var miElements = map[uint32]miElement{
	0x00100010: {"PatientName", miPatient, "PN", 256},
	0x00100020: {"PatientID", miPatient, "LO", 256},
	0x00100030: {"PatientBirthDate", miPatient, "DA", 18},
	0x00100040: {"PatientSex", miPatient, "CS", 16},
	0x0020000D: {"StudyInstanceUID", miStudy, "UI", 256},
	0x00080020: {"StudyDate", miStudy, "DA", 18},
	0x00080030: {"StudyTime", miStudy, "TM", 28},
	0x00200010: {"StudyID", miStudy, "SH", 256},
	0x00080050: {"AccessionNumber", miStudy, "SH", 256},
	0x00081030: {"StudyDescription", miStudy, "LO", 256},
	0x00080090: {"ReferringPhysicianName", miStudy, "PN", 0},
	0x0020000E: {"SeriesInstanceUID", miSeries, "UI", 256},
	0x00200011: {"SeriesNumber", miSeries, "IS", 0},
	0x00080060: {"Modality", miSeries, "CS", 0},
	0x0008103E: {"SeriesDescription", miSeries, "LO", 0},
	0x00180015: {"BodyPartExamined", miSeries, "CS", 0},
	0x00080016: {"SOPClassUID", miInstance, "UI", 0},
	0x00080018: {"SOPInstanceUID", miInstance, "UI", 256},
	0x00200013: {"InstanceNumber", miInstance, "IS", 0},
	0x00280002: {"SamplesPerPixel", miInstance, "US", 0},
	0x00280004: {"PhotometricInterpretation", miInstance, "CS", 0},
	0x00280008: {"NumberOfFrames", miInstance, "IS", 0},
	0x00280010: {"Rows", miInstance, "US", 0},
	0x00280011: {"Columns", miInstance, "US", 0},
	0x00280100: {"BitsAllocated", miInstance, "US", 0},
	0x00280101: {"BitsStored", miInstance, "US", 0},
	0x00280102: {"HighBit", miInstance, "US", 0},
	0x00280103: {"PixelRepresentation", miInstance, "US", 0},
}

const (
	miImplicitLE = "1.2.840.10008.1.2"
	miExplicitLE = "1.2.840.10008.1.2.1"
	miPixelData  = 0x7FE00010
	miMaxDepth   = 8
)

// miExplicitSyntaxes are the transfer syntaxes of the developer guide's
// "Supported transfer syntaxes" table whose data set is explicit VR little
// endian. Deflated explicit VR little endian (1.2.840.10008.1.2.1.99) and
// explicit VR big endian (1.2.840.10008.1.2.2) are supported by AWS but not
// read by the simulator.
var miExplicitSyntaxes = map[string]bool{miExplicitLE: true,
	"1.2.840.10008.1.2.4.50": true, "1.2.840.10008.1.2.4.51": true, "1.2.840.10008.1.2.4.57": true, "1.2.840.10008.1.2.4.70": true,
	"1.2.840.10008.1.2.4.80": true, "1.2.840.10008.1.2.4.81": true, "1.2.840.10008.1.2.4.90": true, "1.2.840.10008.1.2.4.91": true,
	"1.2.840.10008.1.2.4.92": true, "1.2.840.10008.1.2.4.93": true, "1.2.840.10008.1.2.4.112": true, "1.2.840.10008.1.2.4.201": true,
	"1.2.840.10008.1.2.4.202": true, "1.2.840.10008.1.2.4.203": true, "1.2.840.10008.1.2.5": true,
	"1.2.840.10008.1.2.4.100": true, "1.2.840.10008.1.2.4.100.1": true, "1.2.840.10008.1.2.4.101": true, "1.2.840.10008.1.2.4.101.1": true,
	"1.2.840.10008.1.2.4.102": true, "1.2.840.10008.1.2.4.102.1": true, "1.2.840.10008.1.2.4.103": true, "1.2.840.10008.1.2.4.103.1": true,
	"1.2.840.10008.1.2.4.104": true, "1.2.840.10008.1.2.4.104.1": true, "1.2.840.10008.1.2.4.105": true, "1.2.840.10008.1.2.4.105.1": true,
	"1.2.840.10008.1.2.4.106": true, "1.2.840.10008.1.2.4.106.1": true, "1.2.840.10008.1.2.4.107": true, "1.2.840.10008.1.2.4.108": true}

// miLongVRs use a reserved field and a four-byte length in explicit VR.
var miLongVRs = map[string]bool{"OB": true, "OD": true, "OF": true, "OL": true, "OV": true, "OW": true, "SQ": true, "SV": true,
	"UC": true, "UN": true, "UR": true, "UT": true, "UV": true}

// miInstanceData is the normalized metadata of one DICOM instance.
type miInstanceData struct {
	TransferSyntax string
	Levels         [4]map[string]any
}

func (d miInstanceData) text(level miLevel, keyword string) string {
	s, _ := d.Levels[level][keyword].(string)
	return s
}

// miFileError is a problem with one input file. Its message is written to
// failure.ndjson; the job goes on with the other files.
type miFileError struct{ message string }

func (e *miFileError) Error() string { return e.message }

func miFail(format string, args ...any) error { return &miFileError{fmt.Sprintf(format, args...)} }

type miReader struct {
	data     []byte
	explicit bool
}

var errMiTruncated = &miFileError{"The DICOM data set is truncated or malformed."}

// header reads one element header at pos: tag, VR (explicit data sets only),
// value length and the position of the value.
func (r miReader) header(pos int, explicit bool) (tag uint32, vr string, length uint32, value int, err error) {
	if pos+8 > len(r.data) {
		return 0, "", 0, 0, errMiTruncated
	}
	tag = uint32(binary.LittleEndian.Uint16(r.data[pos:]))<<16 | uint32(binary.LittleEndian.Uint16(r.data[pos+2:]))
	// Item and delimitation tags carry no VR in any transfer syntax.
	if !explicit || tag>>16 == 0xFFFE {
		return tag, "", binary.LittleEndian.Uint32(r.data[pos+4:]), pos + 8, nil
	}
	vr = string(r.data[pos+4 : pos+6])
	if vr[0] < 'A' || vr[0] > 'Z' || vr[1] < 'A' || vr[1] > 'Z' {
		return 0, "", 0, 0, errMiTruncated
	}
	if !miLongVRs[vr] {
		return tag, vr, uint32(binary.LittleEndian.Uint16(r.data[pos+6:])), pos + 8, nil
	}
	if pos+12 > len(r.data) {
		return 0, "", 0, 0, errMiTruncated
	}
	return tag, vr, binary.LittleEndian.Uint32(r.data[pos+8:]), pos + 12, nil
}

// skip returns the position after the value at pos of the given length,
// walking items of an undefined-length sequence.
func (r miReader) skip(pos int, length uint32, depth int) (int, error) {
	if length != 0xFFFFFFFF {
		if uint64(pos)+uint64(length) > uint64(len(r.data)) {
			return 0, errMiTruncated
		}
		return pos + int(length), nil
	}
	if depth >= miMaxDepth {
		return 0, miFail("The DICOM data set nests sequences deeper than %d levels.", miMaxDepth)
	}
	for {
		tag, _, itemLength, value, err := r.header(pos, false)
		if err != nil {
			return 0, err
		}
		switch tag {
		case 0xFFFEE0DD: // sequence delimitation
			return value, nil
		case 0xFFFEE000: // item
			if itemLength != 0xFFFFFFFF {
				if pos, err = r.skip(value, itemLength, depth+1); err != nil {
					return 0, err
				}
				continue
			}
			// An undefined-length item holds elements up to its delimitation.
			pos = value
			for {
				t, _, _, v, err := r.header(pos, r.explicit)
				if err != nil {
					return 0, err
				}
				if t == 0xFFFEE00D {
					pos = v
					break
				}
				if pos, err = r.element(pos, depth+1, nil); err != nil {
					return 0, err
				}
			}
		default:
			return 0, errMiTruncated
		}
	}
}

// element reads the element at pos, stores it in keep when it is one of
// miElements, and returns the position after it.
func (r miReader) element(pos, depth int, keep func(tag uint32, vr string, value []byte) error) (int, error) {
	tag, vr, length, value, err := r.header(pos, r.explicit)
	if err != nil {
		return 0, err
	}
	if tag>>16 == 0xFFFE {
		return 0, errMiTruncated
	}
	end, err := r.skip(value, length, depth)
	if err != nil {
		return 0, err
	}
	if keep != nil && length != 0xFFFFFFFF {
		if err := keep(tag, vr, r.data[value:end]); err != nil {
			return 0, err
		}
	}
	return end, nil
}

// miParse reads one DICOM P10 object.
func miParse(data []byte) (miInstanceData, error) {
	out := miInstanceData{Levels: [4]map[string]any{{}, {}, {}, {}}}
	if len(data) < 132 || string(data[128:132]) != "DICM" {
		return out, miFail("The file is not a DICOM P10 file: the DICM prefix is missing.")
	}
	meta := miReader{data: data, explicit: true}
	pos := 132
	for pos+4 <= len(data) && binary.LittleEndian.Uint16(data[pos:]) == 0x0002 {
		next, err := meta.element(pos, 0, func(tag uint32, _ string, value []byte) error {
			if tag == 0x00020010 {
				out.TransferSyntax = miText(value)
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		pos = next
	}
	switch {
	case out.TransferSyntax == "":
		return out, miFail("DICOM attribute TransferSyntaxUID does not exist")
	case out.TransferSyntax == miImplicitLE:
	case miExplicitSyntaxes[out.TransferSyntax]:
	default:
		return out, miFail("The simulator does not read transfer syntax %s.", out.TransferSyntax)
	}
	r := miReader{data: data, explicit: out.TransferSyntax != miImplicitLE}
	for pos < len(data) {
		if pos+4 <= len(data) && uint32(binary.LittleEndian.Uint16(data[pos:]))<<16|uint32(binary.LittleEndian.Uint16(data[pos+2:])) == miPixelData {
			break
		}
		next, err := r.element(pos, 0, func(tag uint32, vr string, value []byte) error {
			e, ok := miElements[tag]
			if !ok {
				return nil
			}
			if vr == "" {
				vr = e.vr
			}
			v, err := miValue(vr, value)
			if err != nil {
				return miFail("DICOM attribute %s cannot be read: %v", e.keyword, err)
			}
			if s, ok := v.(string); ok && e.max > 0 && len(s) > e.max {
				return miFail("DICOM attribute %s exceeds the maximum length of %d.", e.keyword, e.max)
			}
			out.Levels[e.level][e.keyword] = v
			return nil
		})
		if err != nil {
			return out, err
		}
		pos = next
	}
	for _, required := range []struct {
		level   miLevel
		keyword string
	}{{miStudy, "StudyInstanceUID"}, {miSeries, "SeriesInstanceUID"}, {miInstance, "SOPInstanceUID"}} {
		if out.text(required.level, required.keyword) == "" {
			return out, miFail("DICOM attribute %s does not exist", required.keyword)
		}
	}
	return out, nil
}

// miText decodes a string value: DICOM pads with a space or NUL to an even
// length. miValue refuses control characters left inside the value.
func miText(value []byte) string {
	return strings.TrimRight(string(value), " \x00")
}

// miValue converts a kept element to its JSON form: US values are numbers,
// every other kept value representation is text. An empty value is null.
func miValue(vr string, value []byte) (any, error) {
	if len(value) == 0 {
		return nil, nil
	}
	if vr == "US" {
		if len(value) != 2 {
			return nil, fmt.Errorf("a US value must be 2 bytes, not %d", len(value))
		}
		return int64(binary.LittleEndian.Uint16(value)), nil
	}
	text := miText(value)
	if text == "" {
		return nil, nil
	}
	// The simulator keeps text as UTF-8 JSON and does not convert other
	// Specific Character Sets.
	if !utf8.ValidString(text) {
		return nil, fmt.Errorf("the value is not UTF-8")
	}
	for _, c := range []byte(text) {
		if c < 0x20 || c == 0x7F {
			return nil, fmt.Errorf("control character 0x%02x", c)
		}
	}
	if vr == "IS" {
		if _, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32); err != nil {
			return nil, fmt.Errorf("%q is not an integer string", text)
		}
		return strings.TrimSpace(text), nil
	}
	return text, nil
}
