package earthengine

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
)

// maxComputed bounds the bands of an image in a computation, and bandCost is
// what each of them takes of its memory beside the pixels.
const (
	maxComputed = 100
	bandCost    = 512
)

// projection is a reference system without a transform of its own.
type projection string

// argument is an argument of an algorithm.
type argument struct {
	name, kind, description string
	optional                bool
	absent                  any  // what a missing optional argument means
	fixed                   bool // The simulator refuses every other value.
}

// algorithm is a function of the expression graph. Its name, arguments and
// types are those of the official function reference, in its order: a client
// passes arguments by position.
type algorithm struct {
	name, returns, description string
	arguments                  []argument
	run                        func(*computation, map[string]any) (any, error)
}

const imageKind = "Image<unknown bands>"

func is[T any](value any) bool { _, ok := value.(T); return ok }

func listOf[T any](value any) bool {
	list, ok := value.([]any)
	return ok && !slices.ContainsFunc(list, func(element any) bool { return !is[T](element) })
}

// kinds tells whether a value has a type of the reference.
var kinds = map[string]func(any) bool{
	"Boolean": is[bool], "Float": is[float64], "Geometry": is[rectangle], imageKind: is[image], "List<Float>": listOf[float64], "List<Object>": listOf[any], "List<String>": listOf[string],
	"Long": is[float64], "Number": is[float64], "Object": func(any) bool { return true }, "Projection": is[projection], "Reducer": is[reducer], "String": is[string],
}

func (a argument) accepts(value any) bool { return kinds[a.kind](value) }

// algorithms is set by init, because invoke, which they reach, reads it.
var algorithms []algorithm

func init() {
	planar := []argument{
		{name: "crs", kind: "Projection", description: "The reference system of the coordinates, EPSG:4326 by default.", optional: true},
		{name: "geodesic", kind: "Boolean", description: "Must be false: the edges are straight in the reference system. The reference has true as the default for numbers.", optional: true},
		{name: "evenOdd", kind: "Boolean", description: "Changes nothing for a rectangle.", optional: true, absent: true},
	}
	inputs := argument{name: "numInputs", kind: "Integer", description: "The number of inputs. The simulator has only 1.", optional: true, absent: 1.0, fixed: true}
	algorithms = []algorithm{
		{"Image.load", imageKind, "Returns a stored image of the project.", []argument{{name: "id", kind: "String", description: "The name of the asset."},
			{name: "version", kind: "Long", description: "The version. The simulator keeps only the latest, -1.", optional: true, absent: -1.0, fixed: true}}, loadImage},
		{"Image.constant", imageKind, "Makes an image that has the same value everywhere.", []argument{{name: "value", kind: "Object", description: "A number, or a list with a number for each band."}}, constantImage},
		{"Image.select", imageKind, "Selects bands and renames them on request.", []argument{
			{name: "input", kind: imageKind, description: "The image."},
			{name: "bandSelectors", kind: "List<Object>", description: "Names, RE2 expressions or indices of bands."},
			{name: "newNames", kind: "List<String>", description: "A name for each selected band.", optional: true}}, selectImage},
		{"Image.normalizedDifference", imageKind, "Computes (first - second) / (first + second) of two bands. Pixels with a negative input are masked.", []argument{
			{name: "input", kind: imageKind, description: "The image."},
			{name: "bandNames", kind: "List<String>", description: "The names of the two bands, by default the first two.", optional: true}}, normalize},
		{"Image.reduceRegion", "Dictionary<Object>", "Reduces the pixels of each band in a rectangle, in the pixel grid of the image.", []argument{
			{name: "image", kind: imageKind, description: "The image."},
			{name: "reducer", kind: "Reducer", description: "The reducer."},
			{name: "geometry", kind: "Geometry", description: "The rectangle, by default the whole image.", optional: true},
			{name: "scale", kind: "Float", description: "The scale in metres. It must be that of the image.", optional: true},
			{name: "crs", kind: "Projection", description: "The reference system. It must be that of the image.", optional: true},
			{name: "crsTransform", kind: "List<Float>", description: "The transform of the pixel grid. It must lie on the pixels of the image.", optional: true},
			{name: "bestEffort", kind: "Boolean", description: "Whether to use a larger scale for too many pixels, which the simulator does not.", optional: true, absent: false, fixed: true},
			{name: "maxPixels", kind: "Long", description: "The most pixels to reduce.", optional: true, absent: 1e7},
			{name: "tileScale", kind: "Float", description: "The size of tiles, which the simulator does not have.", optional: true, absent: 1.0, fixed: true}}, reduceRegion},
		{"GeometryConstructors.Rectangle", "Geometry", "Makes a rectangle from its low and high corners.", append([]argument{{name: "coordinates", kind: "List<Object>", description: "The corners."}}, planar...), makeRectangle},
		{"GeometryConstructors.Polygon", "Geometry", "Makes a polygon, which must be a rectangle along the axes.", append([]argument{{name: "coordinates", kind: "List<Object>", description: "One ring."}},
			planar[0], planar[1], argument{name: "maxError", kind: "ErrorMargin", description: "Not supported: nothing is reprojected.", optional: true, fixed: true}, planar[2]), makePolygon},
		{"GeometryConstructors.BBox", "Geometry", "Makes a rectangle in EPSG:4326 with straight edges.", []argument{
			{name: "west", kind: "Float", description: "The western longitude."}, {name: "south", kind: "Float", description: "The southern latitude."},
			{name: "east", kind: "Float", description: "The eastern longitude."}, {name: "north", kind: "Float", description: "The northern latitude."}}, makeBBox},
		{"Projection", "Projection", "Names a reference system.", []argument{{name: "crs", kind: "Object", description: "Its EPSG code."},
			{name: "transform", kind: "List<Object>", description: "Not supported.", optional: true, fixed: true}, {name: "transformWkt", kind: "String", description: "Not supported.", optional: true, fixed: true}}, func(_ *computation, a map[string]any) (any, error) {
			code, _ := a["crs"].(string)
			if _, known := metresPerUnit(code); !known {
				return nil, invalid("Projection: The simulator knows the systems " + knownSystems + ".")
			}
			return projection(code), nil
		}},
	}
	for _, operator := range []string{"add", "subtract", "multiply", "divide"} {
		does := "Computes " + operator + " of two values. "
		if operator == "divide" {
			does += "Division by 0 gives 0. "
		}
		algorithms = append(algorithms, algorithm{"Number." + operator, "Number", does, []argument{{name: "left", kind: "Number", description: "The left value."}, {name: "right", kind: "Number", description: "The right value."}},
			func(_ *computation, a map[string]any) (any, error) {
				value := arithmetic[operator](a["left"].(float64), a["right"].(float64))
				if math.IsInf(value, 0) {
					return nil, invalid("Number." + operator + ": The result is too large for a double.")
				}
				return value, nil
			}}, algorithm{"Image." + operator, imageKind, does + "The bands are matched by name, else in their order. An image of one band is used for every band of the other.",
			[]argument{{name: "image1", kind: imageKind, description: "The left image."}, {name: "image2", kind: imageKind, description: "The right image."}},
			func(c *computation, a map[string]any) (any, error) {
				return some(c.operate("Image."+operator, operator, a["image1"].(image), a["image2"].(image)))
			}})
	}
	for _, name := range []string{"mean", "sum", "min", "max", "count"} {
		arguments := []argument{}
		if name == "min" || name == "max" {
			arguments = append(arguments, inputs)
		}
		algorithms = append(algorithms, algorithm{"Reducer." + name, "Reducer", "Returns the reducer " + name + ". It has one input.", arguments, func(*computation, map[string]any) (any, error) { return reducer(name), nil }})
	}
}

// some passes an image on. Without it an error would come with an empty image.
func some(bands image, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return bands, nil
}

func (e *Engine) listAlgorithms(*request) (any, error) {
	list := []object{}
	for _, a := range algorithms {
		arguments := []object{}
		for _, one := range a.arguments {
			description := object{"argumentName": one.name, "type": one.kind, "description": one.description}
			if one.optional {
				description["optional"] = true
				if one.absent != nil {
					description["defaultValue"] = one.absent
				}
			}
			arguments = append(arguments, description)
		}
		list = append(list, object{"name": "algorithms/" + a.name, "description": strings.TrimSpace(a.description), "arguments": arguments, "returnType": a.returns})
	}
	return object{"algorithms": list}, nil
}

func loadImage(c *computation, a map[string]any) (any, error) {
	id := a["id"].(string)
	path, own := strings.CutPrefix(id, c.engine.assetName(""))
	bands, err := c.image(path)
	var refusal *apiError
	if !own || errors.As(err, &refusal) && refusal.code == 404 {
		return nil, invalid("Image.load: Image asset '" + clip(id) + "' not found (does not exist or caller does not have access). The simulator has the images of its project and no public catalogue.")
	}
	return some(bands, err)
}

func constantImage(c *computation, a map[string]any) (any, error) {
	if value, one := a["value"].(float64); one {
		return image{constant("constant", value)}, c.spend(bandCost)
	}
	if !listOf[float64](a["value"]) {
		return nil, invalid("Image.constant: The value must be a number or a list of numbers. The simulator has no arrays.")
	}
	values := a["value"].([]any)
	if len(values) == 0 || len(values) > maxComputed {
		return nil, invalid(fmt.Sprintf("Image.constant: An image has 1 to %d bands.", maxComputed))
	}
	bands := image{}
	for i, value := range values {
		bands = append(bands, constant("constant_"+strconv.Itoa(i), value.(float64)))
	}
	return bands, c.spend(int64(len(bands)) * bandCost)
}

func selectImage(c *computation, a map[string]any) (any, error) {
	names, _ := a["newNames"].([]any)
	return some(c.selectBands("Image.select", a["input"].(image), a["bandSelectors"].([]any), names, true))
}

// Bounds of an expression for band names: its bytes, and the instructions of
// its program. A repetition multiplies those, and a match can run all of them
// for every byte of a name.
const (
	maxPattern = 200
	maxProgram = 2000
)

// bandPattern compiles an RE2 expression to match a whole name. It returns nil
// for one that is malformed or too large.
func bandPattern(text string) *regexp.Regexp {
	if len(text) > maxPattern {
		return nil
	}
	parsed, err := syntax.Parse(text, syntax.Perl) // Alone: it must not close the group below.
	if err != nil {
		return nil
	}
	if program, err := syntax.Compile(parsed.Simplify()); err != nil || len(program.Inst) > maxProgram {
		return nil
	}
	pattern, err := regexp.Compile(`^(?:` + text + `)$`)
	if err != nil {
		return nil
	}
	return pattern
}

// selectBands selects by index, by name or, with patterns, by an RE2
// expression that matches a whole name. Two bands never get the same name.
func (c *computation) selectBands(function string, bands image, selectors, names []any, patterns bool) (image, error) {
	chosen := image{}
	for _, selector := range selectors {
		if c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
		before := len(chosen)
		switch want := selector.(type) {
		case string:
			matches := func(id string) bool { return id == want }
			if patterns && !bandName.MatchString(want) {
				pattern := bandPattern(want)
				if pattern == nil {
					return nil, invalid(fmt.Sprintf("%s: %q is not an RE2 expression of at most %d bytes and %d instructions.", function, clip(want), maxPattern, maxProgram))
				}
				matches = pattern.MatchString
			}
			for _, b := range bands {
				if c.ctx.Err() != nil {
					return nil, c.ctx.Err()
				}
				if matches(b.id) {
					chosen = append(chosen, b)
				}
			}
			if len(chosen) == before {
				return nil, invalid(function + ": Band pattern '" + clip(want) + "' did not match any bands.")
			}
		case float64:
			if want != math.Trunc(want) || want < 0 || want >= float64(len(bands)) {
				return nil, invalid(fmt.Sprintf("%s: The image has no band with the index %s.", function, plain(want)))
			}
			chosen = append(chosen, bands[int(want)])
		default:
			return nil, invalid(function + ": A band is selected by its name or index.")
		}
		if len(chosen) > maxComputed {
			return nil, invalid(fmt.Sprintf("%s: An image has at most %d bands.", function, maxComputed))
		}
	}
	if len(chosen) == 0 || names != nil && len(names) != len(chosen) {
		return nil, invalid(fmt.Sprintf("%s: %d bands are selected and %d new names are given.", function, len(chosen), len(names)))
	}
	seen := map[string]bool{}
	for i := range chosen {
		if names != nil {
			chosen[i].id = names[i].(string)
		}
		if id := chosen[i].id; seen[id] || !bandName.MatchString(id) {
			return nil, invalid(function + ": The band name " + strconv.Quote(clip(id)) + " is used twice, or it does not have 1 to 100 letters, digits, hyphens and underscores.")
		}
		seen[chosen[i].id] = true
	}
	return chosen, c.spend(int64(len(chosen)) * bandCost)
}

func normalize(c *computation, a map[string]any) (any, error) {
	bands := a["input"].(image)
	if names, given := a["bandNames"].([]any); given {
		if len(names) != 2 {
			return nil, invalid("Image.normalizedDifference: bandNames must have two names.")
		}
		var err error
		if bands, err = c.selectBands("Image.normalizedDifference", bands, names, nil, false); err != nil {
			return nil, err
		}
	}
	if len(bands) < 2 {
		return nil, invalid("Image.normalizedDifference: The image needs two bands.")
	}
	return some(c.normalizedDifference(bands[0], bands[1]))
}

func reduceRegion(c *computation, a map[string]any) (any, error) {
	const function = "Image.reduceRegion: "
	bands := a["image"].(image)
	g := bands[0].grid // All bands of an image have the same.
	if g == nil {
		return nil, invalid(function + "An image of constants has no pixel grid to reduce in.")
	}
	metres, _ := metresPerUnit(g.CRS)
	scale, scaled := a["scale"].(float64)
	transform, placed := a["crsTransform"].([]any)
	crs, named := a["crs"].(projection)
	fits := !(scaled && placed) && (!named || string(crs) == g.CRS && (scaled || placed))
	if scaled {
		fits = fits && near(scale, metres*g.ScaleX) && near(scale, -metres*g.ScaleY)
	}
	if placed {
		t := [6]float64{}
		for i := range min(len(transform), 6) {
			t[i] = transform[i].(float64)
		}
		fits = fits && len(transform) == 6 && t[1] == 0 && t[3] == 0 && near(t[0], g.ScaleX) && near(t[4], g.ScaleY) && whole((t[2]-g.TranslateX)/g.ScaleX) && whole((t[5]-g.TranslateY)/g.ScaleY)
	}
	if !fits {
		return nil, invalid(fmt.Sprintf("%sThe simulator reduces only in the pixels of the image, %s, which are %s by %s metres. Leave scale, crs and crsTransform out, or give a crs with one of the other two.", function, g, plain(metres*g.ScaleX), plain(-metres*g.ScaleY)))
	}
	left, top, right, bottom := 0.0, 0.0, float64(g.Width), float64(g.Height)
	if region, given := a["geometry"].(rectangle); given {
		if region.crs != g.CRS {
			return nil, invalid(function + "The geometry is in " + region.crs + " and the image in " + g.CRS + ". The simulator does not reproject.")
		}
		left, right = (region.west-g.TranslateX)/g.ScaleX, (region.east-g.TranslateX)/g.ScaleX
		top, bottom = (region.north-g.TranslateY)/g.ScaleY, (region.south-g.TranslateY)/g.ScaleY
	}
	most := 1e7
	if given, ok := a["maxPixels"].(float64); ok {
		most = given
	}
	if found := (math.Ceil(right) - math.Floor(left)) * (math.Ceil(bottom) - math.Floor(top)); !(found <= most) {
		return nil, invalid(fmt.Sprintf("%sToo many pixels in the region. Found %.0f, but maxPixels allows only %.0f.", function, found, most))
	}
	out := map[string]any{}
	for _, b := range bands {
		value, err := c.reduce(a["reducer"].(reducer), b, left, top, right, bottom)
		if err != nil {
			return nil, err
		}
		out[b.id] = value
	}
	return out, nil
}

// slack lets an edge that a client computes from a pixel grid miss the end of
// the world by the rounding of doubles, in degrees.
const slack = 1e-9

// region checks the arguments that the constructors share.
func region(function string, a map[string]any, west, south, east, north float64) (any, error) {
	r := rectangle{"EPSG:4326", west, south, east, north}
	if crs, given := a["crs"].(projection); given {
		r.crs = string(crs)
	}
	if straight, given := a["geodesic"].(bool); !given || straight {
		return nil, invalid(function + ": The simulator has only straight edges. Set geodesic to false; Earth Engine curves the edges when it is left out.")
	}
	if !(west < east) || !(south < north) || r.crs == "EPSG:4326" && (west < -180-slack || east > 180+slack || south < -90-slack || north > 90+slack) {
		return nil, invalid(function + ": The rectangle must have its low corner first and lie between -180 and 180 degrees of longitude and -90 and 90 of latitude.")
	}
	return r, nil
}

// points reads pairs of numbers.
func points(list []any) ([][2]float64, bool) {
	out := [][2]float64{}
	for _, one := range list {
		pair, ok := one.([]any)
		if !ok || len(pair) != 2 || !listOf[float64](one) || len(out) == 5 {
			return nil, false
		}
		out = append(out, [2]float64{pair[0].(float64), pair[1].(float64)})
	}
	return out, true
}

func makeRectangle(_ *computation, a map[string]any) (any, error) {
	const function = "GeometryConstructors.Rectangle"
	list := a["coordinates"].([]any)
	if len(list) == 4 && listOf[float64](a["coordinates"]) {
		list = []any{list[:2], list[2:]}
	}
	corners, ok := points(list)
	if !ok || len(corners) != 2 {
		return nil, invalid(function + ": coordinates must be the low and the high corner as pairs of numbers.")
	}
	return region(function, a, corners[0][0], corners[0][1], corners[1][0], corners[1][1])
}

func makePolygon(_ *computation, a map[string]any) (any, error) {
	const function = "GeometryConstructors.Polygon"
	list := a["coordinates"].([]any)
	if len(list) == 1 {
		list, _ = list[0].([]any)
	}
	ring, ok := points(list)
	if len(ring) == 5 && ring[4] == ring[0] {
		ring = ring[:4]
	}
	if ok = ok && len(ring) == 4; ok {
		first := 0 // the axis along which the first edge runs
		if ring[0][0] == ring[1][0] {
			first = 1
		}
		for i := range ring {
			ok = ok && ring[i][1-(first+i)%2] == ring[(i+1)%4][1-(first+i)%2]
		}
	}
	if !ok {
		return nil, invalid(function + ": The simulator has only polygons of one ring that are rectangles along the axes.")
	}
	return region(function, a, min(ring[0][0], ring[2][0]), min(ring[0][1], ring[2][1]), max(ring[0][0], ring[2][0]), max(ring[0][1], ring[2][1]))
}

func makeBBox(_ *computation, a map[string]any) (any, error) {
	return region("GeometryConstructors.BBox", map[string]any{"geodesic": false}, a["west"].(float64), a["south"].(float64), a["east"].(float64), a["north"].(float64))
}
