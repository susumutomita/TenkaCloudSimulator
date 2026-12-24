package earthengine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Bounds of an image. The simulated Cloud Storage holds objects of 1 MiB.
const (
	maxObject = 1 << 20
	maxSide   = 8192
	// Even strips of one sample leave room for no more offsets and lengths.
	maxTagValues = 1 << 18
	maxBands     = 32
)

// grid is a pixel grid without rotation. A pixel (u, v) of it lies at
// (TranslateX+u*ScaleX, TranslateY+v*ScaleY) of the reference system.
type grid struct {
	CRS                                    string
	Width, Height                          int
	ScaleX, ScaleY, TranslateX, TranslateY float64
}

func (g *grid) cells() int { return g.Width * g.Height }

func (g *grid) describe() object {
	return object{"crsCode": g.CRS, "dimensions": object{"width": g.Width, "height": g.Height},
		"affineTransform": object{"scaleX": g.ScaleX, "shearX": 0, "translateX": g.TranslateX, "shearY": 0, "scaleY": g.ScaleY, "translateY": g.TranslateY}}
}

var metric = regexp.MustCompile(`^EPSG:(?:3857|32[67](?:0[1-9]|[1-5][0-9]|60))$`)

// metresPerUnit is the length of a unit of a reference system that the
// simulator knows, at its point of true scale: WGS 84 in degrees, and Web
// Mercator and the UTM zones on WGS 84 in metres.
func metresPerUnit(crs string) (float64, bool) {
	if crs == "EPSG:4326" {
		return math.Pi / 180 * 6378137, true
	}
	return 1, metric.MatchString(crs)
}

const knownSystems = "EPSG:4326, EPSG:3857 and EPSG:32601 to 32660 and 32701 to 32760"

// sampleType is a pixel type of a source file.
type sampleType struct {
	size       int
	pixel      pixelType
	read       func([]byte) float64
	bits, form int // BitsPerSample and SampleFormat of TIFF
}

func (s sampleType) describe() object { return s.pixel.describe() }

var sampleTypes = map[string]sampleType{
	"UINT8":  {1, integers(0, math.MaxUint8), func(b []byte) float64 { return float64(b[0]) }, 8, 1},
	"INT8":   {1, integers(math.MinInt8, math.MaxInt8), func(b []byte) float64 { return float64(int8(b[0])) }, 8, 2},
	"UINT16": {2, integers(0, math.MaxUint16), func(b []byte) float64 { return float64(binary.LittleEndian.Uint16(b)) }, 16, 1},
	"INT16":  {2, integers(math.MinInt16, math.MaxInt16), func(b []byte) float64 { return float64(int16(binary.LittleEndian.Uint16(b))) }, 16, 2},
	"UINT32": {4, integers(0, math.MaxUint32), func(b []byte) float64 { return float64(binary.LittleEndian.Uint32(b)) }, 32, 1},
	"INT32":  {4, integers(math.MinInt32, math.MaxInt32), func(b []byte) float64 { return float64(int32(binary.LittleEndian.Uint32(b))) }, 32, 2},
	"FLOAT":  {4, pixelType{precision: float}, func(b []byte) float64 { return float64(math.Float32frombits(binary.LittleEndian.Uint32(b))) }, 32, 3},
	"DOUBLE": {8, pixelType{precision: double}, func(b []byte) float64 { return math.Float64frombits(binary.LittleEndian.Uint64(b)) }, 64, 3},
}

// source is what a GeoTIFF file holds.
type source struct {
	grid   grid
	kind   string // a key of sampleTypes
	bands  int
	nodata []number
	pixels []byte // in the form of the stored assets
}

// The TIFF tags that are read. The informative ones cannot change a pixel or
// its place; any other tag is refused, because it might.
var (
	tagNames = map[uint16]string{256: "ImageWidth", 257: "ImageLength", 258: "BitsPerSample", 259: "Compression", 266: "FillOrder", 273: "StripOffsets", 274: "Orientation",
		277: "SamplesPerPixel", 278: "RowsPerStrip", 279: "StripByteCounts", 284: "PlanarConfiguration", 317: "Predictor", 338: "ExtraSamples", 339: "SampleFormat",
		33550: "ModelPixelScale", 33922: "ModelTiepoint", 34735: "GeoKeyDirectory", 42113: "GDAL_NODATA"}
	informative = []uint16{254, 262, 269, 270, 271, 272, 280, 281, 282, 283, 285, 296, 305, 306, 315, 316, 340, 341, 33432, 34736, 34737, 42112}
)

type tiff struct {
	data  []byte
	order binary.ByteOrder
	tags  map[uint16][]float64
	text  map[uint16]string
}

// readGeoTIFF reads a classic, uncompressed GeoTIFF of one image in strips.
// Every other form is an error with its reason.
func readGeoTIFF(data []byte) (*source, error) {
	t := tiff{data: data, tags: map[uint16][]float64{}, text: map[uint16]string{}}
	switch {
	case len(data) < 8:
		return nil, errors.New("it is not a TIFF file")
	case string(data[:4]) == "II*\x00":
		t.order = binary.LittleEndian
	case string(data[:4]) == "MM\x00*":
		t.order = binary.BigEndian
	default:
		return nil, errors.New("it is not a classic TIFF file")
	}
	if err := t.directory(); err != nil {
		return nil, err
	}
	s := &source{}
	if err := t.place(&s.grid); err != nil {
		return nil, err
	}
	return s, t.samples(s)
}

var errCut = errors.New("the file ends before its data")

// slice returns n bytes at an offset of the file.
func (t *tiff) slice(at, n uint64) ([]byte, error) {
	size := uint64(len(t.data))
	if at > size || n > size-at {
		return nil, errCut
	}
	return t.data[at : at+n], nil
}

func (t *tiff) directory() error {
	at := uint64(t.order.Uint32(t.data[4:]))
	head, err := t.slice(at, 2)
	if err != nil {
		return err
	}
	count := uint64(t.order.Uint16(head))
	entries, err := t.slice(at+2, count*12+4)
	if err != nil {
		return err
	}
	if t.order.Uint32(entries[count*12:]) != 0 {
		return errors.New("it has more than one image, such as an overview or a mask")
	}
	seen, total := map[uint16]bool{}, uint64(0)
	for ; len(entries) > 4; entries = entries[12:] {
		tag, kind, values := t.order.Uint16(entries), t.order.Uint16(entries[2:]), uint64(t.order.Uint32(entries[4:]))
		if slices.Contains(informative, tag) {
			continue
		}
		if tag >= 322 && tag <= 325 {
			return errors.New("it is stored in tiles, and only strips are supported")
		}
		size := map[uint16]uint64{1: 1, 2: 1, 3: 2, 4: 4, 12: 8}[kind]
		if real, text := tag == 33550 || tag == 33922, tag == 42113; tagNames[tag] == "" || seen[tag] || size == 0 || real != (kind == 12) || text != (kind == 2) {
			return fmt.Errorf("its TIFF tag %d is not supported, appears twice or has another type", tag)
		}
		if total += values; total > maxTagValues {
			return errors.New("its directory holds too many values")
		}
		seen[tag] = true
		raw := entries[8:12]
		if values*size > 4 {
			if raw, err = t.slice(uint64(t.order.Uint32(raw)), values*size); err != nil {
				return err
			}
		}
		raw = raw[:values*size]
		if kind == 2 {
			t.text[tag] = strings.TrimRight(string(raw), "\x00")
			continue
		}
		list := make([]float64, values)
		for i := range list {
			b := raw[uint64(i)*size:]
			switch kind {
			case 1:
				list[i] = float64(b[0])
			case 3:
				list[i] = float64(t.order.Uint16(b))
			case 4:
				list[i] = float64(t.order.Uint32(b))
			case 12:
				list[i] = math.Float64frombits(t.order.Uint64(b))
			}
		}
		t.tags[tag] = list
	}
	return nil
}

// one returns the value of a tag, which must be the same if it has several.
func (t *tiff) one(tag uint16, absent float64) (float64, error) {
	list := t.tags[tag]
	if len(list) == 0 {
		return absent, nil
	}
	for _, value := range list {
		if value != list[0] {
			return 0, errors.New("its bands differ in " + tagNames[tag])
		}
	}
	return list[0], nil
}

// place reads the grid of the image.
func (t *tiff) place(g *grid) error {
	width, _ := t.one(256, 0)
	height, _ := t.one(257, 0)
	if width < 1 || height < 1 || width > maxSide || height > maxSide {
		return fmt.Errorf("its width and height must be 1 to %d pixels", maxSide)
	}
	g.Width, g.Height = int(width), int(height)
	scale, tie := t.tags[33550], t.tags[33922]
	if len(scale) != 3 || len(tie) != 6 || !(scale[0] > 0) || !(scale[1] > 0) {
		return errors.New("it is not placed by one ModelTiepoint and a ModelPixelScale")
	}
	g.ScaleX, g.ScaleY = scale[0], -scale[1]
	g.TranslateX, g.TranslateY = tie[3]-tie[0]*g.ScaleX, tie[4]-tie[1]*g.ScaleY
	for _, value := range []float64{g.TranslateX, g.TranslateY, g.TranslateX + width*g.ScaleX, g.TranslateY + height*g.ScaleY} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return errors.New("its place is not finite")
		}
	}
	keys := map[int]int{}
	directory := t.tags[34735]
	for i := 4; i+3 < len(directory); i += 4 {
		if directory[i+1] == 0 { // The value is in the entry itself.
			keys[int(directory[i])] = int(directory[i+3])
		}
	}
	code := keys[2048] // GeographicTypeGeoKey
	if keys[1024] == 1 {
		code = keys[3072] // ProjectedCSTypeGeoKey
	}
	g.CRS = "EPSG:" + strconv.Itoa(code)
	if _, known := metresPerUnit(g.CRS); !known || keys[1024] != 1 && keys[1024] != 2 {
		return errors.New("its reference system is not one of " + knownSystems)
	}
	// GeogAngularUnits and ProjLinearUnits: degrees and metres, if they are given.
	if angle, length := keys[2054], keys[3076]; angle != 0 && angle != 9102 || length != 0 && length != 9001 {
		return errors.New("its units are not degrees and metres")
	}
	if keys[1025] == 2 {
		return errors.New("its raster type is PixelIsPoint, and only PixelIsArea is supported")
	}
	return nil
}

func (t *tiff) samples(s *source) error {
	for _, tag := range []uint16{259, 266, 274, 317} {
		if got, err := t.one(tag, 1); err != nil || got != 1 {
			return fmt.Errorf("its %s is %v. Only an uncompressed file without a predictor, stored from the top left, is supported", tagNames[tag], got)
		}
	}
	bands, _ := t.one(277, 1)
	bits, err := t.one(258, 1)
	if err != nil {
		return err
	}
	form, err := t.one(339, 1)
	if err != nil {
		return err
	}
	for name, sample := range sampleTypes {
		if float64(sample.bits) == bits && float64(sample.form) == form {
			s.kind = name
		}
	}
	if s.kind == "" {
		return fmt.Errorf("its samples have %v bits and the SampleFormat %v, which are not supported", bits, form)
	}
	for _, extra := range t.tags[338] {
		if extra != 0 {
			return errors.New("it has an alpha band")
		}
	}
	if bands < 1 || bands > maxBands {
		return fmt.Errorf("it must have 1 to %d bands", maxBands)
	}
	planar, err := t.one(284, 1)
	if err != nil || planar != 1 && planar != 2 {
		return errors.New("its PlanarConfiguration is not supported")
	}
	s.bands = int(bands)
	size := sampleTypes[s.kind].size
	if total := s.grid.cells() * s.bands * size; total > maxObject { // At most 2^26 * 2^5 * 2^3.
		return fmt.Errorf("its pixels take %d bytes, more than %d", total, maxObject)
	}
	if err := t.strips(s, size, planar == 2); err != nil {
		return err
	}
	if text, given := t.text[42113]; given {
		value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil || math.IsInf(value, 0) {
			return errors.New("its GDAL_NODATA is not a finite number or nan")
		}
		s.nodata = []number{number(value)}
	}
	return nil
}

// strips copies the samples of every strip to their place.
func (t *tiff) strips(s *source, size int, planar bool) error {
	perStrip, _ := t.one(278, float64(s.grid.Height))
	if perStrip < 1 {
		return errors.New("its RowsPerStrip is 0")
	}
	rows := int(min(perStrip, float64(s.grid.Height)))
	planes, together := 1, s.bands // together are the bands of one strip.
	if planar {
		planes, together = s.bands, 1
	}
	perPlane := (s.grid.Height + rows - 1) / rows
	offsets, counts := t.tags[273], t.tags[279]
	if len(offsets) != planes*perPlane || len(counts) != len(offsets) {
		return errors.New("its list of strips does not fit its size")
	}
	s.pixels = make([]byte, s.grid.cells()*s.bands*size)
	for i := range offsets {
		first := i % perPlane * rows
		wide := s.grid.Width * together
		n := min(rows, s.grid.Height-first) * wide
		if counts[i] != float64(n*size) {
			return errors.New("the length of a strip does not fit its size")
		}
		raw, err := t.slice(uint64(offsets[i]), uint64(n*size))
		if err != nil {
			return err
		}
		for j := range n {
			band := i/perPlane + j%together
			cell := first*s.grid.Width + j/together
			to := s.pixels[(band*s.grid.cells()+cell)*size:][:size]
			copy(to, raw[j*size:])
			if t.order == binary.BigEndian {
				slices.Reverse(to)
			}
		}
	}
	return nil
}

// check refuses values that no pixel can have, unless they mark missing data.
func (s *source) check(band int, missing []number) error {
	sample := sampleTypes[s.kind]
	if sample.form != 3 {
		return nil
	}
	allowed := slices.ContainsFunc(missing, func(n number) bool { return math.IsNaN(float64(n)) })
	raw := s.pixels[band*s.grid.cells()*sample.size:][:s.grid.cells()*sample.size]
	for ; len(raw) > 0; raw = raw[sample.size:] {
		if value := sample.read(raw); math.IsInf(value, 0) || math.IsNaN(value) && !allowed {
			return fmt.Errorf("the band at index %d has a pixel that is not a finite number and is not marked as missing data", band)
		}
	}
	return nil
}
