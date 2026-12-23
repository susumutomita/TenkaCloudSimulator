package catalog

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // The two formats Amazon Rekognition reads.
	_ "image/png"
	"math"
	"slices"
	"strings"
	"sync"
)

// Amazon Rekognition input images and the image properties of DetectLabels.
// Everything here is computed from the pixels with the simulator's own
// arithmetic. AWS does not publish how it computes these values, so they are
// not comparable to those of the service.

const (
	// Documented in "Guidelines and quotas in Amazon Rekognition".
	rekImageBytes  = 5 << 20 // raw bytes in a request; the ImageBlob shape bounds them too
	rekMinSide     = 80      // both sides, every operation used here
	rekLabelSide   = 10000   // both sides, DetectLabels
	rekDefaultHues = 10      // MaxDominantColors

	// Simulator limits, not Rekognition quotas.
	rekImageBody  = rekImageBytes*4/3 + 64<<10 // one base64 image and the rest of the request
	rekPixels     = 8 << 20                    // decoded by one IMAGE_PROPERTIES analysis
	rekScans      = 50                         // of one JPEG file; each one visits every pixel
	rekStripRows  = 64
	rekObjectSize = 8 << 20 // the largest object of the local S3 store
)

// rekImage is one input image: its bytes, checked header and SHA-256.
type rekImage struct {
	data          []byte
	format        string
	width, height int
	sum           string
}

func rekHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// rekObject reads one local S3 object with the permission of the caller. As the
// message AWS gives for this exception, the answer does not tell a missing
// object from one the caller may not read or one in another Region.
func (q *request) rekObject(at string, object map[string]any) ([]byte, error) {
	bucket, key := dataText(object["Bucket"]), dataText(object["Name"])
	if bucket == "" || key == "" {
		return nil, invalid("%s.S3Object needs Bucket and Name.", at)
	}
	if _, sent := object["Version"]; sent {
		return nil, invalid("%s.S3Object.Version is not supported by the simulator: it reads the current object.", at)
	}
	refused := Failure("InvalidS3ObjectException", "Unable to get object metadata from S3. Check object key, region and/or access permissions.")
	if q.e.cfg.RekognitionObject == nil {
		return nil, refused
	}
	err := q.authorizeAction("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key)
	var denied *fault
	if errors.As(err, &denied) && denied.kind == "denied" {
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	var data []byte
	err = q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		data, err = q.e.cfg.RekognitionObject(q.ctx, tx, q.region, bucket, key, rekObjectSize)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refused
	}
	return data, err
}

// rekInput reads the image of a request member and checks its header. Only the
// image properties decode the pixels.
func (q *request) rekInput(member string) (img rekImage, err error) {
	input, _ := q.input[member].(map[string]any)
	data, inline := input["Bytes"].([]byte)
	object, stored := input["S3Object"].(map[string]any)
	if inline == stored {
		return img, invalid("%s needs exactly one of Bytes and S3Object.", member)
	}
	if stored {
		if data, err = q.rekObject(member, object); err != nil {
			return img, err
		}
	}
	header, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" && format != "jpeg" {
		return img, Failure("InvalidImageFormatException", member+" is not a PNG or JPEG image.")
	}
	if header.Width < rekMinSide || header.Height < rekMinSide {
		return img, invalid("%s must be at least %d pixels wide and high.", member, rekMinSide)
	}
	return rekImage{data: data, format: format, width: header.Width, height: header.Height, sum: rekHash(data)}, nil
}

// rekProperties decodes the image and measures it. The dimensions, the number
// of pixels and the scans of a JPEG file are bounded before anything is decoded,
// and one image is decoded at a time.
func (q *request) rekProperties(img rekImage, hues int) (map[string]any, error) {
	if img.width*img.height > rekPixels {
		return nil, Failure("ImageTooLargeException", fmt.Sprintf("The simulator decodes images of at most %d pixels for IMAGE_PROPERTIES.", rekPixels))
	}
	if img.format == "jpeg" && bytes.Count(img.data, []byte{0xff, 0xda}) > rekScans {
		return nil, Failure("ImageTooLargeException", fmt.Sprintf("The simulator decodes JPEG images of at most %d scans.", rekScans))
	}
	select {
	case q.e.rekDecoding <- struct{}{}:
		defer func() { <-q.e.rekDecoding }()
	case <-q.ctx.Done():
		return nil, q.ctx.Err()
	}
	decoded, _, err := image.Decode(bytes.NewReader(img.data))
	if err != nil {
		return nil, Failure("InvalidImageFormatException", "The image cannot be decoded.")
	}
	var m rekMeasure
	bounds := decoded.Bounds()
	strip := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), rekStripRows))
	m.above = make([]float64, bounds.Dx())
	for y := 0; y < bounds.Dy(); y += rekStripRows {
		if err := q.ctx.Err(); err != nil {
			return nil, err
		}
		// A transparent pixel shows a white background.
		draw.Draw(strip, strip.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(strip, strip.Bounds(), decoded, bounds.Min.Add(image.Pt(0, y)), draw.Over)
		for row := range min(rekStripRows, bounds.Dy()-y) {
			m.add(strip.Pix[row*strip.Stride:][:4*bounds.Dx()], y+row == 0)
		}
	}
	return m.result(hues), nil
}

// rekMeasure accumulates one image row by row.
type rekMeasure struct {
	pixels       int
	sum, squares float64 // of the luma
	step, steps  float64 // squares and sum of the luma steps between neighbours
	above        []float64
	bins         [512]rekBin
}

// rekBin holds the pixels whose channels share their three highest bits.
type rekBin struct{ count, red, green, blue int }

func (m *rekMeasure) add(row []uint8, first bool) {
	left := 0.0
	for x := range m.above {
		r, g, b := row[4*x], row[4*x+1], row[4*x+2]
		luma := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b) // ITU-R BT.601
		m.pixels++
		m.sum += luma
		m.squares += luma * luma
		if x > 0 {
			d := math.Abs(luma - left)
			m.step, m.steps = m.step+d*d, m.steps+d
		}
		if !first {
			d := math.Abs(luma - m.above[x])
			m.step, m.steps = m.step+d*d, m.steps+d
		}
		left, m.above[x] = luma, luma
		bin := &m.bins[int(r>>5)<<6|int(g>>5)<<3|int(b>>5)]
		bin.count++
		bin.red, bin.green, bin.blue = bin.red+int(r), bin.green+int(g), bin.blue+int(b)
	}
}

func (m *rekMeasure) result(hues int) map[string]any {
	n := float64(m.pixels)
	mean := m.sum / n
	deviation := math.Sqrt(max(0, m.squares/n-mean*mean))
	sharpness := 0.0
	if m.steps > 0 {
		sharpness = m.step / m.steps
	}
	bins := slices.DeleteFunc(m.bins[:], func(b rekBin) bool { return b.count == 0 })
	slices.SortStableFunc(bins, func(a, b rekBin) int { return b.count - a.count })
	colors := []any{}
	for _, bin := range bins[:min(hues, len(bins))] {
		mid := bin.count / 2
		c := color.RGBA{R: uint8((bin.red + mid) / bin.count), G: uint8((bin.green + mid) / bin.count), B: uint8((bin.blue + mid) / bin.count)}
		colors = append(colors, map[string]any{"Red": int64(c.R), "Green": int64(c.G), "Blue": int64(c.B),
			"HexCode": fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B), "CSSColor": rekCSSColor(c), "PixelPercent": rekRound(100 * float64(bin.count) / n)})
	}
	return map[string]any{"DominantColors": colors, "Quality": map[string]any{
		"Brightness": rekRound(100 * mean / 255), "Contrast": rekRound(100 * deviation / 127.5), "Sharpness": rekRound(100 * sharpness / 255)}}
}

// rekRound keeps percentages free of the last bits of binary arithmetic, so
// that equal vectors are 100 similar and a flat image has contrast 0.
func rekRound(value float64) float64 { return min(100, math.Round(value*1e4)/1e4) }

// rekCSSColor names the CSS color nearest to c by the distance of the three
// channels. An alternative spelling (grey, cyan, magenta) is not used.
func rekCSSColor(c color.RGBA) string {
	best, name := math.MaxInt, ""
	for _, named := range rekCSS() {
		r, g, b := int(c.R)-int(named.color.R), int(c.G)-int(named.color.G), int(c.B)-int(named.color.B)
		if d := r*r + g*g + b*b; d < best {
			best, name = d, named.name
		}
	}
	return name
}

type rekNamedColor struct {
	name  string
	color color.RGBA
}

var rekCSS = sync.OnceValue(func() []rekNamedColor {
	fields := strings.Fields(rekCSSNames)
	out := make([]rekNamedColor, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		rgb, _ := hex.DecodeString(fields[i+1])
		out = append(out, rekNamedColor{fields[i], color.RGBA{R: rgb[0], G: rgb[1], B: rgb[2]}})
	}
	return out
})

// rekCSSNames are the named colors of CSS Color Module Level 4,
// https://www.w3.org/TR/css-color-4/#named-colors.
const rekCSSNames = `aliceblue f0f8ff antiquewhite faebd7 aqua 00ffff aquamarine 7fffd4 azure f0ffff beige f5f5dc bisque ffe4c4 black 000000 blanchedalmond ffebcd
blue 0000ff blueviolet 8a2be2 brown a52a2a burlywood deb887 cadetblue 5f9ea0 chartreuse 7fff00 chocolate d2691e coral ff7f50 cornflowerblue 6495ed
cornsilk fff8dc crimson dc143c darkblue 00008b darkcyan 008b8b darkgoldenrod b8860b darkgray a9a9a9 darkgreen 006400 darkkhaki bdb76b
darkmagenta 8b008b darkolivegreen 556b2f darkorange ff8c00 darkorchid 9932cc darkred 8b0000 darksalmon e9967a darkseagreen 8fbc8f darkslateblue 483d8b
darkslategray 2f4f4f darkturquoise 00ced1 darkviolet 9400d3 deeppink ff1493 deepskyblue 00bfff dimgray 696969 dodgerblue 1e90ff firebrick b22222
floralwhite fffaf0 forestgreen 228b22 fuchsia ff00ff gainsboro dcdcdc ghostwhite f8f8ff gold ffd700 goldenrod daa520 gray 808080 green 008000
greenyellow adff2f honeydew f0fff0 hotpink ff69b4 indianred cd5c5c indigo 4b0082 ivory fffff0 khaki f0e68c lavender e6e6fa lavenderblush fff0f5
lawngreen 7cfc00 lemonchiffon fffacd lightblue add8e6 lightcoral f08080 lightcyan e0ffff lightgoldenrodyellow fafad2 lightgray d3d3d3 lightgreen 90ee90
lightpink ffb6c1 lightsalmon ffa07a lightseagreen 20b2aa lightskyblue 87cefa lightslategray 778899 lightsteelblue b0c4de lightyellow ffffe0 lime 00ff00
limegreen 32cd32 linen faf0e6 maroon 800000 mediumaquamarine 66cdaa mediumblue 0000cd mediumorchid ba55d3 mediumpurple 9370db mediumseagreen 3cb371
mediumslateblue 7b68ee mediumspringgreen 00fa9a mediumturquoise 48d1cc mediumvioletred c71585 midnightblue 191970 mintcream f5fffa mistyrose ffe4e1
moccasin ffe4b5 navajowhite ffdead navy 000080 oldlace fdf5e6 olive 808000 olivedrab 6b8e23 orange ffa500 orangered ff4500 orchid da70d6
palegoldenrod eee8aa palegreen 98fb98 paleturquoise afeeee palevioletred db7093 papayawhip ffefd5 peachpuff ffdab9 peru cd853f pink ffc0cb plum dda0dd
powderblue b0e0e6 purple 800080 rebeccapurple 663399 red ff0000 rosybrown bc8f8f royalblue 4169e1 saddlebrown 8b4513 salmon fa8072 sandybrown f4a460
seagreen 2e8b57 seashell fff5ee sienna a0522d silver c0c0c0 skyblue 87ceeb slateblue 6a5acd slategray 708090 snow fffafa springgreen 00ff7f
steelblue 4682b4 tan d2b48c teal 008080 thistle d8bfd8 tomato ff6347 turquoise 40e0d0 violet ee82ee wheat f5deb3 white ffffff whitesmoke f5f5f5
yellow ffff00 yellowgreen 9acd32`
