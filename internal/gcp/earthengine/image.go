package earthengine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
)

type precision string

const (
	integer precision = "INT"
	float   precision = "FLOAT"
	double  precision = "DOUBLE"
)

// pixelType is the type of the pixels of a band. An integer type has a range.
type pixelType struct {
	precision precision
	min, max  float64
}

func integers(low, high float64) pixelType { return pixelType{integer, low, high} }

func (t pixelType) describe() object {
	o := object{"precision": t.precision}
	if t.precision == integer {
		o["range"] = object{"min": t.min, "max": t.max}
	}
	return o
}

// npy is the smallest NumPy type that holds every value of the type.
func (t pixelType) npy() (string, int) {
	if t.precision != integer {
		return map[precision]string{float: "<f4", double: "<f8"}[t.precision], map[precision]int{float: 4, double: 8}[t.precision]
	}
	for _, size := range []int{1, 2, 4} {
		order := "<"
		if size == 1 {
			order = "|"
		}
		span := math.Ldexp(1, 8*size)
		if t.min >= 0 && t.max < span {
			return fmt.Sprintf("%su%d", order, size), size
		}
		if t.min >= -span/2 && t.max < span/2 {
			return fmt.Sprintf("%si%d", order, size), size
		}
	}
	return "<i8", 8
}

// plane holds the values of a band from the top left. NaN marks a masked
// pixel. A band of a constant image has no cells and the same value everywhere.
type plane struct {
	cells []float64
	value float64
}

func (p plane) at(i int) float64 {
	if p.cells == nil {
		return p.value
	}
	return p.cells[i]
}

// band is a band of an image in a computation. read computes it at most once.
type band struct {
	id    string
	pixel pixelType
	grid  *grid // nil for a constant, which is everywhere
	read  func() (plane, error)
}

type image []band

func constant(id string, value float64) band {
	pixel := pixelType{precision: double}
	if value == math.Trunc(value) && math.Abs(value) <= maxExact {
		pixel = integers(value, value)
	}
	return band{id: id, pixel: pixel, read: func() (plane, error) { return plane{value: value}, nil }}
}

// maxExact bounds the integers that a double holds exactly.
const maxExact = 1 << 53

// stored returns the bands of a stored image.
func (c *computation) stored(a *asset, pixels []byte) image {
	bands := image{}
	sample, g := sampleTypes[a.document.Type], a.document.Grid
	for i, b := range a.document.Bands {
		raw := pixels[i*g.cells()*sample.size:][:g.cells()*sample.size]
		bands = append(bands, band{b.ID, sample.pixel, g, sync.OnceValues(func() (plane, error) {
			gaps := []float64{}
			for _, n := range b.Missing {
				if a.document.Type == "FLOAT" {
					n = number(float32(n))
				}
				gaps = append(gaps, float64(n))
			}
			return c.fill(g, func(cell int) (float64, error) {
				value := sample.read(raw[cell*sample.size:])
				if slices.Contains(gaps, value) {
					value = math.NaN()
				}
				return value, nil
			})
		})})
	}
	return bands
}

// fill computes the cells of a plane within the bounds of the computation.
func (c *computation) fill(g *grid, value func(int) (float64, error)) (plane, error) {
	if err := c.spend(int64(g.cells()) * 8); err != nil {
		return plane{}, err
	}
	cells := make([]float64, g.cells())
	for i := range cells {
		if i&0xffff == 0 && c.ctx.Err() != nil {
			return plane{}, c.ctx.Err()
		}
		var err error
		if cells[i], err = value(i); err != nil {
			return plane{}, err
		}
	}
	return plane{cells: cells}, nil
}

// combine makes a band of two. work gets pixels that are valid in both; where
// one is masked, so is the result.
func (c *computation) combine(function, id string, a, b band, pixel pixelType, work func(x, y float64) float64) (band, error) {
	g := a.grid
	if g == nil {
		g = b.grid
	}
	if a.grid != nil && b.grid != nil && *a.grid != *b.grid {
		return band{}, invalid(function + ": The images have different pixel grids, and the simulator does not reproject.")
	}
	if pixel.precision == integer && max(-pixel.min, pixel.max) > maxExact {
		return band{}, invalid(function + ": The result could be an integer beyond 2^53, which the simulator cannot compute exactly.")
	}
	if err := c.spend(bandCost); err != nil {
		return band{}, err
	}
	return band{id, pixel, g, sync.OnceValues(func() (plane, error) {
		left, err := a.read()
		if err != nil {
			return plane{}, err
		}
		right, err := b.read()
		if err != nil {
			return plane{}, err
		}
		one := func(cell int) (float64, error) {
			x, y := left.at(cell), right.at(cell)
			if math.IsNaN(x) || math.IsNaN(y) {
				return math.NaN(), nil
			}
			value := work(x, y)
			if pixel.precision == float {
				value = float64(float32(value))
			}
			if math.IsInf(value, 0) {
				return 0, invalid(function + ": A pixel is too large for its type.")
			}
			return value, nil
		}
		if g == nil {
			value, err := one(0)
			return plane{value: value}, err
		}
		return c.fill(g, one)
	})}, nil
}

// arithmetic holds the operators that numbers and images share.
var arithmetic = map[string]func(x, y float64) float64{
	"add":      func(x, y float64) float64 { return x + y },
	"subtract": func(x, y float64) float64 { return x - y },
	"multiply": func(x, y float64) float64 { return x * y },
	"divide": func(x, y float64) float64 {
		if y == 0 {
			return 0 // As the function reference says.
		}
		return x / y
	},
}

// result is the type of the pixels of an operator.
func result(operator string, a, b pixelType) pixelType {
	switch {
	case a.precision == double || b.precision == double:
		return pixelType{precision: double}
	case a.precision == float || b.precision == float || operator == "divide":
		return pixelType{precision: float}
	}
	work := arithmetic[operator]
	ends := []float64{work(a.min, b.min), work(a.min, b.max), work(a.max, b.min), work(a.max, b.max)}
	return integers(slices.Min(ends), slices.Max(ends))
}

// operate applies an operator to the matched bands of two images.
func (c *computation) operate(function, operator string, a, b image) (image, error) {
	names := a
	switch {
	case len(a) == len(b):
		index := func(bands image, id string) int {
			return slices.IndexFunc(bands, func(other band) bool { return other.id == id })
		}
		if !slices.ContainsFunc(a, func(x band) bool { return index(b, x.id) < 0 }) {
			matched := image{}
			for _, x := range a {
				matched = append(matched, b[index(b, x.id)])
			}
			b = matched
		}
	case len(b) == 1:
		b = slices.Repeat(b, len(a))
	case len(a) == 1:
		names, a = b, slices.Repeat(a, len(b))
	default:
		return nil, invalid(fmt.Sprintf("%s: One image has %d bands and the other %d. The numbers must be the same, or one image must have a single band.", function, len(a), len(b)))
	}
	out := image{}
	for i := range a {
		one, err := c.combine(function, names[i].id, a[i], b[i], result(operator, a[i].pixel, b[i].pixel), arithmetic[operator])
		if err != nil {
			return nil, err
		}
		out = append(out, one)
	}
	return out, nil
}

// normalizedDifference masks negative input, as the function reference says,
// and two zeros, whose quotient is undefined.
func (c *computation) normalizedDifference(a, b band) (image, error) {
	nd, err := c.combine("Image.normalizedDifference", "nd", a, b, pixelType{precision: float}, func(x, y float64) float64 {
		if x < 0 || y < 0 || x+y == 0 {
			return math.NaN()
		}
		return (x - y) / (x + y)
	})
	return image{nd}, err
}

// rectangle is a region with edges along the axes of its reference system.
type rectangle struct {
	crs                      string
	west, south, east, north float64
}

// reducer computes one value of the pixels of a region. The reference calls
// the mean and the sum weighted: a pixel counts by its part in the region.
type reducer string

func (r reducer) weighted() bool { return r == "mean" || r == "sum" }

// reduce applies the reducer to a band. left to bottom is the region in pixels
// of the grid of the band.
func (c *computation) reduce(r reducer, b band, left, top, right, bottom float64) (any, error) {
	p, err := b.read()
	if err != nil {
		return nil, err
	}
	count, weights, sum, low, high := 0.0, 0.0, 0.0, math.Inf(1), math.Inf(-1)
	first := func(edge float64, size int) int { return int(min(max(math.Floor(edge), 0), float64(size))) }
	for v := first(top, b.grid.Height); v < b.grid.Height && float64(v) < bottom; v++ {
		if c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
		for u := first(left, b.grid.Width); u < b.grid.Width && float64(u) < right; u++ {
			value := p.at(v*b.grid.Width + u)
			weight := 0.0
			if r.weighted() {
				// The guide: 8-bit weights, 0 below about 1/256 of the pixel.
				part := (min(right, float64(u+1)) - max(left, float64(u))) * (min(bottom, float64(v+1)) - max(top, float64(v)))
				weight = min(math.Floor(part*256), 255) / 255
			} else if x, y := float64(u)+0.5, float64(v)+0.5; x >= left && x < right && y >= top && y < bottom {
				weight = 1 // The centre of the pixel is in the region.
			}
			if math.IsNaN(value) || weight <= 0 {
				continue
			}
			count, weights, sum = count+1, weights+weight, sum+weight*value
			low, high = min(low, value), max(high, value)
		}
	}
	if r == "count" {
		return count, nil
	}
	if count == 0 {
		return nil, nil
	}
	value := map[reducer]float64{"mean": sum / weights, "sum": sum, "min": low, "max": high}[r]
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil, invalid("Image.reduceRegion: The result is too large for a double.")
	}
	return value, nil
}

// encodeNPY writes the part of an image that window covers as a structured
// NumPy array of version 1.0. Masked pixels are zeros.
func (c *computation) encodeNPY(bands image, window grid, column, row int) ([]byte, error) {
	planes, fields, sizes, record := []plane{}, []string{}, []int{}, 0
	for _, b := range bands {
		kind, size := b.pixel.npy()
		fields, sizes = append(fields, fmt.Sprintf("('%s', '%s')", b.id, kind)), append(sizes, size)
		record += size
	}
	total := int64(record) * int64(window.Width) * int64(window.Height)
	if total > maxPixels {
		return nil, invalid(fmt.Sprintf("The pixels take %d bytes, more than the %d of a request to the simulator.", total, maxPixels))
	}
	if err := c.spend(total); err != nil {
		return nil, err
	}
	for _, b := range bands {
		p, err := b.read()
		if err != nil {
			return nil, err
		}
		planes = append(planes, p)
	}
	header := fmt.Sprintf("{'descr': [%s], 'fortran_order': False, 'shape': (%d, %d), }", strings.Join(fields, ", "), window.Height, window.Width)
	header += strings.Repeat(" ", 63-(10+len(header))%64) + "\n"
	out := bytes.NewBuffer(make([]byte, 0, 10+len(header)+int(total)))
	out.WriteString("\x93NUMPY\x01\x00")
	out.Write(binary.LittleEndian.AppendUint16(nil, uint16(len(header))))
	out.WriteString(header)
	for v := range window.Height {
		if c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
		for u := range window.Width {
			for i, b := range bands {
				value := 0.0
				if g := b.grid; g == nil {
					value = planes[i].value
				} else if x, y := column+u, row+v; x >= 0 && y >= 0 && x < g.Width && y < g.Height {
					value = planes[i].at(y*g.Width + x)
				}
				if math.IsNaN(value) {
					value = 0
				}
				switch b.pixel.precision {
				case double:
					out.Write(binary.LittleEndian.AppendUint64(out.AvailableBuffer(), math.Float64bits(value)))
				case float:
					out.Write(binary.LittleEndian.AppendUint32(out.AvailableBuffer(), math.Float32bits(float32(value))))
				default:
					out.Write(binary.LittleEndian.AppendUint64(out.AvailableBuffer(), uint64(int64(value)))[:sizes[i]])
				}
			}
		}
	}
	if out.Len() != 10+len(header)+int(total) {
		return nil, errors.New("the array has another size than its header says")
	}
	return out.Bytes(), nil
}
