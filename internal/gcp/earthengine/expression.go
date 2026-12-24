package earthengine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Bounds of one computation.
const (
	maxExpression = 256 << 10 // bytes of the request
	maxDepth      = 200       // nesting of the JSON and of the graph
	maxMemory     = 64 << 20  // bytes of pixels that are read or computed
	maxPixels     = 4 << 20   // bytes of pixels in a reply
	maxResult     = 1 << 20   // bytes of a value in a reply
	timeLimit     = 10 * time.Second
)

var errJSON = errors.New("one JSON value without repeated keys is required")

// parseJSON reads one JSON value. It refuses a repeated key, deep nesting and a
// number beyond a double, which encoding/json would accept or cut.
func parseJSON(raw []byte) (any, error) {
	if !jsonwire.ValidUnicode(raw) {
		return nil, errJSON
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	value, err := parseValue(d, 0)
	if err == nil {
		if _, err := d.Token(); err != io.EOF {
			return nil, errJSON
		}
	}
	return value, err
}

func parseValue(d *json.Decoder, depth int) (any, error) {
	token, err := d.Token()
	if err != nil || depth > 2*maxDepth {
		return nil, errJSON
	}
	switch token {
	case json.Delim('{'):
		o := map[string]any{}
		for d.More() {
			key, err := d.Token()
			name, _ := key.(string)
			if _, twice := o[name]; err != nil || twice {
				return nil, errJSON
			}
			if o[name], err = parseValue(d, depth+1); err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return o, err
	case json.Delim('['):
		list := []any{}
		for d.More() {
			value, err := parseValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err = d.Token()
		return list, err
	}
	return token, nil
}

// expression is the graph of an Expression.
type expression struct {
	values map[string]any
	result string
}

func (x *expression) UnmarshalJSON(raw []byte) error {
	value, err := parseJSON(raw)
	given, _ := value.(map[string]any)
	values, isMap := given["values"].(map[string]any)
	result, isText := given["result"].(string)
	if err != nil || len(given) != 2 || !isMap || !isText {
		return jsonwire.Refusal("The expression must be an object with values and result, without repeated keys.")
	}
	*x = expression{values, result}
	return nil
}

// computation evaluates one expression. No transaction is open while it works.
type computation struct {
	ctx    context.Context
	engine *Engine
	graph  expression
	done   map[string]any
	open   map[string]bool // the values that wait for one of their inputs
	images map[string]image
	left   int64 // of maxMemory
}

// compute waits for its turn, gives work a computation and names its errors.
func (e *Engine) compute(ctx context.Context, work func(*computation) (any, error)) (any, error) {
	ctx, stop := context.WithTimeout(ctx, timeLimit)
	defer stop()
	select {
	case e.turn <- struct{}{}:
		defer func() { <-e.turn }()
	case <-ctx.Done():
		return nil, &apiError{503, "UNAVAILABLE", "The simulator runs one computation at a time, and another one took too long."}
	}
	reply, err := work(&computation{ctx: ctx, engine: e, done: map[string]any{}, open: map[string]bool{}, images: map[string]image{}, left: maxMemory})
	if ctx.Err() != nil {
		return nil, invalid("Computation timed out.")
	}
	return reply, err
}

func (c *computation) spend(size int64) error {
	if c.left -= size; c.left < 0 {
		return invalid(fmt.Sprintf("User memory limit exceeded. A computation of the simulator can read and compute %d MiB of pixels.", maxMemory>>20))
	}
	return nil
}

// image reads a stored image, once for the whole computation.
func (c *computation) image(path string) (image, error) {
	if found, read := c.images[path]; read {
		return found, nil
	}
	var a asset
	var pixels []byte
	err := c.engine.transact(c.ctx, func(tx *sql.Tx) error {
		var err error
		if a, err = c.engine.load(tx, path, nil); err != nil {
			return err
		}
		if a.kind != raster {
			return invalid("The asset " + strconv.Quote(clip(path)) + " is not an image.")
		}
		if err = c.spend(a.size); err == nil {
			_, err = c.engine.load(tx, path, &pixels)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	c.images[path] = c.stored(&a, pixels)
	return c.images[path], nil
}

// evaluate computes a ValueNode.
func (c *computation) evaluate(node any, depth int) (any, error) {
	members, _ := node.(map[string]any)
	if len(members) != 1 || depth > maxDepth {
		return nil, invalid(fmt.Sprintf("A value of the expression must have exactly one member, and the graph at most %d levels.", maxDepth))
	}
	for kind, content := range members {
		switch kind {
		case "constantValue":
			return content, nil
		case "integerValue":
			text, _ := content.(string)
			n, err := strconv.ParseInt(text, 10, 64)
			if err != nil || n > maxExact || n < -maxExact {
				return nil, invalid("integerValue must be an integer of at most 2^53 in a text. The simulator computes with doubles.")
			}
			return float64(n), nil
		case "valueReference":
			name, _ := content.(string)
			return c.refer(name, depth)
		case "arrayValue":
			list, err := wrapped[[]any](content)
			if err != nil {
				return nil, err
			}
			out := make([]any, len(list))
			for i, element := range list {
				if out[i], err = c.evaluate(element, depth+1); err != nil {
					return nil, err
				}
			}
			return out, nil
		case "dictionaryValue":
			dictionary, err := wrapped[map[string]any](content)
			if err != nil {
				return nil, err
			}
			return c.each(dictionary, depth)
		case "functionInvocationValue":
			return c.invoke(content, depth)
		case "functionDefinitionValue", "argumentReference", "bytesValue":
			return nil, unserved("The simulator does not evaluate " + kind + " in an expression.")
		default:
			return nil, invalid(strconv.Quote(clip(kind)) + " is not a member of a ValueNode.")
		}
	}
	return nil, nil
}

// wrapped reads the member values of an ArrayValue or a DictionaryValue.
func wrapped[T any](content any) (T, error) {
	message, _ := content.(map[string]any)
	values, ok := message["values"].(T)
	if len(message) == 0 && message != nil {
		return values, nil // protobuf JSON leaves an empty list out.
	}
	if len(message) != 1 || !ok {
		return values, invalid("An arrayValue and a dictionaryValue have the member values.")
	}
	return values, nil
}

func (c *computation) each(nodes map[string]any, depth int) (map[string]any, error) {
	out := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(nodes)) {
		value, err := c.evaluate(nodes[key], depth+1)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

func (c *computation) refer(name string, depth int) (any, error) {
	if value, done := c.done[name]; done {
		return value, nil
	}
	node, exists := c.graph.values[name]
	if !exists || c.open[name] {
		return nil, invalid("The value " + strconv.Quote(clip(name)) + " of the expression does not exist or refers to itself.")
	}
	c.open[name] = true
	value, err := c.evaluate(node, depth+1)
	if err != nil {
		return nil, err
	}
	delete(c.open, name)
	c.done[name] = value
	return value, nil
}

func (c *computation) invoke(content any, depth int) (any, error) {
	call, _ := content.(map[string]any)
	name, named := call["functionName"].(string)
	nodes, given := call["arguments"].(map[string]any)
	expected := 1
	if given {
		expected = 2
	}
	if !named || len(call) != expected {
		return nil, invalid("A functionInvocationValue has functionName and an object arguments. The simulator does not evaluate functionReference.")
	}
	at := slices.IndexFunc(algorithms, func(a algorithm) bool { return a.name == name })
	if at < 0 {
		names := []string{}
		for _, a := range algorithms {
			names = append(names, a.name)
		}
		return nil, unserved("The simulator does not implement the algorithm " + strconv.Quote(clip(name)) + ". It has " + strings.Join(names, ", ") + ".")
	}
	arguments, err := c.each(nodes, depth)
	if err != nil {
		return nil, err
	}
	for key := range arguments {
		if !slices.ContainsFunc(algorithms[at].arguments, func(a argument) bool { return a.name == key }) {
			return nil, invalid(name + " has no argument " + strconv.Quote(clip(key)) + ".")
		}
	}
	for _, a := range algorithms[at].arguments {
		value := arguments[a.name]
		if value == nil && !a.optional {
			return nil, invalid(name + ": Parameter '" + a.name + "' is required and may not be null.")
		}
		if a.fixed && value != nil && value != a.absent {
			return nil, unserved("The simulator does not support this value of the argument " + a.name + " of " + name + ".")
		}
		if value != nil && !a.fixed && !a.accepts(value) {
			return nil, invalid(name + ", argument '" + a.name + "': Invalid type. Expected type: " + a.kind + ".")
		}
	}
	return algorithms[at].run(c, arguments)
}

// computeValue answers value:compute.
func (e *Engine) computeValue(q *request) (any, error) {
	var given struct {
		Expression *expression `json:"expression"`
	}
	if err := decode(q.body, "ComputeValueRequest", &given); err != nil {
		return nil, err
	}
	if given.Expression == nil {
		return nil, invalid("expression is required.")
	}
	return e.compute(q.ctx, func(c *computation) (any, error) {
		c.graph = *given.Expression
		value, err := c.refer(c.graph.result, 0)
		if err != nil {
			return nil, err
		}
		left := maxResult
		if err := measure(value, &left); err != nil {
			return nil, err
		}
		return object{"result": value}, nil
	})
}

// measure checks that a value is JSON of a bounded size. Values can share
// parts, so the reply can be far larger than the graph.
func measure(value any, left *int) error {
	*left -= 8
	switch v := value.(type) {
	case string:
		*left -= 6 * len(v) // An escaped byte takes up to six.
	case float64:
		*left -= 24
	case []any:
		for _, element := range v {
			if err := measure(element, left); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, element := range v {
			*left -= 6 * len(key)
			if err := measure(element, left); err != nil {
				return err
			}
		}
	case nil, bool:
	default:
		return invalid("The result of value:compute must be a number, text, list or dictionary. Use image:computePixels for an image.")
	}
	if *left < 0 {
		return invalid(fmt.Sprintf("Computed value too large. The simulator returns at most %d bytes.", maxResult))
	}
	return nil
}

// pixelRequest is ComputePixelsRequest and GetPixelsRequest.
type pixelRequest struct {
	Expression *expression `json:"expression"` // of ComputePixelsRequest
	FileFormat string      `json:"fileFormat"`
	BandIDs    []string    `json:"bandIds"`
	Grid       *struct {
		CRSCode         *string `json:"crsCode"`
		AffineTransform *struct {
			ScaleX     float64 `json:"scaleX"`
			ShearX     float64 `json:"shearX"`
			TranslateX float64 `json:"translateX"`
			ShearY     float64 `json:"shearY"`
			ScaleY     float64 `json:"scaleY"`
			TranslateY float64 `json:"translateY"`
		} `json:"affineTransform"`
		Dimensions *struct {
			Width  int32 `json:"width"`
			Height int32 `json:"height"`
		} `json:"dimensions"`
	} `json:"grid"`
}

func (e *Engine) computePixels(q *request) (any, error) {
	var given pixelRequest
	if err := decode(q.body, "ComputePixelsRequest", &given); err != nil {
		return nil, err
	}
	if given.Expression == nil {
		return nil, invalid("expression is required.")
	}
	return e.render(q, &given, func(c *computation) (image, error) {
		c.graph = *given.Expression
		value, err := c.refer(c.graph.result, 0)
		if err != nil {
			return nil, err
		}
		bands, ok := value.(image)
		if !ok {
			return nil, invalid("The result of the expression is not an image. Use value:compute.")
		}
		return bands, nil
	})
}

func (e *Engine) getPixels(q *request) (any, error) {
	var given pixelRequest
	if err := decode(q.body, "GetPixelsRequest", &given); err != nil {
		return nil, err
	}
	if given.Expression != nil {
		return nil, invalid("GetPixelsRequest has no member expression.")
	}
	return e.render(q, &given, func(c *computation) (image, error) { return c.image(q.path) })
}

// render answers with the pixels of an image in the requested part of its grid.
func (e *Engine) render(q *request, given *pixelRequest, find func(*computation) (image, error)) (any, error) {
	if given.FileFormat != "NPY" {
		return nil, unserved("fileFormat must be NPY. The simulator writes no other format; without a fileFormat, Earth Engine makes a PNG picture.")
	}
	return e.compute(q.ctx, func(c *computation) (any, error) {
		bands, err := find(c)
		if err != nil {
			return nil, err
		}
		if len(given.BandIDs) > 0 {
			chosen := []any{}
			for _, id := range given.BandIDs {
				chosen = append(chosen, id)
			}
			if bands, err = c.selectBands("bandIds", bands, chosen, nil, false); err != nil {
				return nil, err
			}
		}
		native := bands[0].grid // All bands of an image have the same.
		if given.Grid == nil {
			if native == nil {
				return nil, invalid("An image of constants has no size of its own. The request needs a grid.")
			}
			data, err := c.encodeNPY(bands, *native, 0, 0)
			return array(data), err
		}
		if given.Grid.CRSCode == nil || given.Grid.AffineTransform == nil || given.Grid.Dimensions == nil {
			return nil, invalid("A grid needs crsCode, affineTransform and dimensions.")
		}
		at, size := given.Grid.AffineTransform, given.Grid.Dimensions
		window := grid{*given.Grid.CRSCode, int(size.Width), int(size.Height), at.ScaleX, at.ScaleY, at.TranslateX, at.TranslateY}
		if _, known := metresPerUnit(window.CRS); !known || size.Width < 1 || size.Height < 1 || size.Width > 32768 || size.Height > 32768 || at.ScaleX == 0 || at.ScaleY == 0 || at.ShearX != 0 || at.ShearY != 0 {
			return nil, invalid("A grid needs 1 to 32768 pixels on each side, a scale, no shear, and one of the systems " + knownSystems + ".")
		}
		column, row := 0.0, 0.0
		if native != nil {
			column, row = (window.TranslateX-native.TranslateX)/native.ScaleX, (window.TranslateY-native.TranslateY)/native.ScaleY
			if window.CRS != native.CRS || !near(window.ScaleX, native.ScaleX) || !near(window.ScaleY, native.ScaleY) || !whole(column) || !whole(row) {
				return nil, invalid("The grid must lie on the pixels of the image, " + native.String() + ". The simulator does not reproject or rescale.")
			}
		}
		data, err := c.encodeNPY(bands, window, int(math.Round(column)), int(math.Round(row)))
		return array(data), err
	})
}

func (g *grid) String() string {
	return fmt.Sprintf("%s with the transform [%s, 0, %s, 0, %s, %s]", g.CRS, plain(g.ScaleX), plain(g.TranslateX), plain(g.ScaleY), plain(g.TranslateY))
}

// plain writes a number without an exponent.
func plain(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

// near compares lengths that clients compute, whole offsets in pixels.
func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Abs(b) }
func whole(n float64) bool   { return math.Abs(n) < 1<<31 && math.Abs(n-math.Round(n)) < 1e-6 }
