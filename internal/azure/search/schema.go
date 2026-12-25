package search

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// definition is the definition of an index, as clients write and read it. The
// members of the type any belong to features that do not exist here: they are
// read only to be refused by their name.
type definition struct {
	Context           any               `json:"@odata.context,omitempty"`
	ETag              string            `json:"@odata.etag,omitempty"`
	Name              string            `json:"name"`
	Description       *string           `json:"description,omitempty"`
	DefaultProfile    *string           `json:"defaultScoringProfile,omitempty"`
	Fields            []*field          `json:"fields"`
	Profiles          []*scoringProfile `json:"scoringProfiles"`
	Suggesters        []*suggester      `json:"suggesters"`
	Analyzers         []*component      `json:"analyzers"`
	Tokenizers        []*component      `json:"tokenizers"`
	TokenFilters      []*component      `json:"tokenFilters"`
	Normalizers       []*component      `json:"normalizers"`
	Similarity        *similarity       `json:"similarity,omitempty"`
	CharFilters       any               `json:"charFilters,omitempty"`
	CORS              any               `json:"corsOptions,omitempty"`
	EncryptionKey     any               `json:"encryptionKey,omitempty"`
	Semantic          any               `json:"semantic,omitempty"`
	VectorSearch      any               `json:"vectorSearch,omitempty"`
	PermissionFilters any               `json:"permissionFilterOption,omitempty"`
	SharePoint        any               `json:"sharePointConnectorAppRegistration,omitempty"`
}

type field struct {
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Key            *bool    `json:"key,omitempty"`
	Retrievable    *bool    `json:"retrievable,omitempty"`
	Stored         *bool    `json:"stored,omitempty"`
	Searchable     *bool    `json:"searchable,omitempty"`
	Filterable     *bool    `json:"filterable,omitempty"`
	Sortable       *bool    `json:"sortable,omitempty"`
	Facetable      *bool    `json:"facetable,omitempty"`
	Analyzer       *string  `json:"analyzer,omitempty"`
	SearchAnalyzer *string  `json:"searchAnalyzer,omitempty"`
	IndexAnalyzer  *string  `json:"indexAnalyzer,omitempty"`
	Normalizer     *string  `json:"normalizer,omitempty"`
	SynonymMaps    []string `json:"synonymMaps,omitempty"`
	Fields         []*field `json:"fields,omitempty"`

	Dimensions   any `json:"dimensions,omitempty"`
	Profile      any `json:"vectorSearchProfile,omitempty"`
	Encoding     any `json:"vectorEncoding,omitempty"`
	Permission   any `json:"permissionFilter,omitempty"`
	Organization any `json:"organizationAccessExpiration,omitempty"`
	SharePoint   any `json:"sharepointSiteUrl,omitempty"`

	inner      map[string]*field
	path       string // "Address/City"
	kind       string // the type of one value: "String", "Int32", "ComplexType" and so on
	collection bool   // the field holds a list
	many       bool   // the field or one above it holds a list
	index      *analyzer
	search     *analyzer
	normalize  func(string) string
}

type scoringProfile struct {
	Name string `json:"name"`
	Text *struct {
		Weights map[string]float64 `json:"weights"`
	} `json:"text,omitempty"`
	Functions   []any   `json:"functions"`
	Aggregation *string `json:"functionAggregation,omitempty"`
}

type suggester struct {
	Name   string   `json:"name"`
	Mode   string   `json:"searchMode"`
	Fields []string `json:"sourceFields"`
}

type similarity struct {
	Type string   `json:"@odata.type"`
	K1   *float64 `json:"k1,omitempty"`
	B    *float64 `json:"b,omitempty"`
}

// component is a custom analyzer, tokenizer, token filter or normalizer.
type component struct {
	Type           string   `json:"@odata.type"`
	Name           string   `json:"name"`
	Tokenizer      *string  `json:"tokenizer,omitempty"`
	TokenFilters   []string `json:"tokenFilters,omitempty"`
	CharFilters    []string `json:"charFilters,omitempty"`
	MaxTokenLength *int     `json:"maxTokenLength,omitempty"`
	MinGram        *int     `json:"minGram,omitempty"`
	MaxGram        *int     `json:"maxGram,omitempty"`
	Min            *int     `json:"min,omitempty"`
	Max            *int     `json:"max,omitempty"`
	Side           *string  `json:"side,omitempty"`
	TokenChars     []string `json:"tokenChars,omitempty"`
	Stopwords      []string `json:"stopwords,omitempty"`
	StopwordsList  *string  `json:"stopwordsList,omitempty"`
	IgnoreCase     *bool    `json:"ignoreCase,omitempty"`
}

// index is a definition that was checked, ready for use. Its documents are
// values of the field root, a complex one without a name.
type index struct {
	*definition
	root       *field
	inherits   bool // the definition has no similarity, so that of the index stays
	key        *field
	paths      map[string]*field
	searchable []*field // in the order of the definition
	k1, b      float64
}

// The bounds of a definition are those of Azure for its smallest services.
const (
	maxFields      = 1000
	maxFieldDepth  = 10
	maxComplexes   = 40
	maxProfiles    = 100
	maxComponents  = 50
	maxDescription = 4000
)

var (
	indexName     = regexp.MustCompile(`^[a-z0-9]([-_]?[a-z0-9])*[-_]?$`)
	fieldName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	partName      = regexp.MustCompile(`^[A-Za-z0-9_]{1,128}$`)
	componentName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 _-]{0,126}[A-Za-z0-9])?$`)
)

func readIndex(data []byte) (*index, error) {
	d := &definition{}
	if dataplane.Object(data, d) != nil {
		return nil, bad("The index must be one JSON object. It has an unknown or repeated member, or a value of the wrong type.")
	}
	return d.ready()
}

// refused names the first member that was given for a feature that is not here.
func refused(where string, features map[string]any) error {
	names := []string{}
	for name, value := range features {
		switch v := value.(type) {
		case nil:
			continue
		case []any:
			if len(v) == 0 {
				continue
			}
		case bool:
			if !v {
				continue
			}
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return bad("%s: the simulator does not have the feature of %s.", where, strings.Join(names, ", "))
}

func (d *definition) ready() (*index, error) {
	x := &index{definition: d, root: &field{kind: "ComplexType", Type: "Edm.ComplexType", Fields: d.Fields}, paths: map[string]*field{}, inherits: d.Similarity == nil, k1: 1.2, b: 0.75}
	d.Context, d.ETag = nil, ""
	if len(d.Name) < 2 || len(d.Name) > 128 || !indexName.MatchString(d.Name) {
		return nil, bad("An index name has 2 to 128 lowercase letters, digits, dashes and underscores. It starts with a letter or a digit and has no two dashes or underscores in a row.")
	}
	if d.Description != nil && utf8.RuneCountInString(*d.Description) > maxDescription {
		return nil, bad("The description of an index has at most %d characters.", maxDescription)
	}
	if err := refused("The index", map[string]any{"charFilters": d.CharFilters, "corsOptions": d.CORS, "encryptionKey": d.EncryptionKey, "semantic": d.Semantic,
		"vectorSearch": d.VectorSearch, "permissionFilterOption": d.PermissionFilters, "sharePointConnectorAppRegistration": d.SharePoint}); err != nil {
		return nil, err
	}
	d.CharFilters, d.CORS, d.EncryptionKey, d.Semantic, d.VectorSearch, d.PermissionFilters, d.SharePoint = nil, nil, nil, nil, nil, nil, nil
	if s := d.Similarity; s != nil {
		if s.Type != "#Microsoft.Azure.Search.BM25Similarity" {
			return nil, bad("The similarity must be #Microsoft.Azure.Search.BM25Similarity.")
		}
		if s.K1 != nil {
			x.k1 = *s.K1
		}
		if s.B != nil {
			x.b = *s.B
		}
		if x.k1 < 0 || x.k1 > 1e6 || x.b < 0 || x.b > 1 {
			return nil, bad("k1 must be 0 or more and b must be between 0 and 1.")
		}
	}
	d.Similarity = &similarity{"#Microsoft.Azure.Search.BM25Similarity", &x.k1, &x.b}
	// Clients read these members as lists, so none of them is null.
	if d.Profiles == nil {
		d.Profiles = []*scoringProfile{}
	}
	if d.Suggesters == nil {
		d.Suggesters = []*suggester{}
	}
	for _, list := range []*[]*component{&d.Analyzers, &d.Tokenizers, &d.TokenFilters, &d.Normalizers} {
		if *list == nil {
			*list = []*component{}
		}
	}
	parts, err := d.components()
	if err != nil {
		return nil, err
	}
	complexes := 0
	if err := x.add(parts, x.root, 1, &complexes); err != nil {
		return nil, err
	}
	if x.key == nil {
		return nil, bad("The index needs one key field, of the type Edm.String at the top level.")
	}
	if err := x.checkProfiles(); err != nil {
		return nil, err
	}
	return x, x.checkSuggesters()
}

// kinds are the types of a simple value.
var kinds = []string{"String", "Int32", "Int64", "Double", "Boolean", "DateTimeOffset", "GeographyPoint"}

func (x *index) add(parts *parts, parent *field, depth int, complexes *int) error {
	if len(parent.Fields) == 0 {
		return bad("An index and a field of the type Edm.ComplexType need at least one field.")
	}
	parent.inner = make(map[string]*field, len(parent.Fields))
	for _, f := range parent.Fields {
		if f == nil || !fieldName.MatchString(f.Name) || strings.HasPrefix(f.Name, "azureSearch") {
			return bad("A field name has 1 to 128 letters, digits and underscores. It starts with a letter and not with azureSearch.")
		}
		if f.path = f.Name; parent != x.root {
			f.path = parent.path + "/" + f.Name
		}
		if x.paths[f.path] != nil {
			return bad("The field %s is defined twice.", f.path)
		}
		parent.inner[f.Name] = f
		if x.paths[f.path] = f; len(x.paths) > maxFields {
			return bad("An index has at most %d fields.", maxFields)
		}
		if err := refused("The field "+f.path, map[string]any{"dimensions": f.Dimensions, "vectorSearchProfile": f.Profile, "vectorEncoding": f.Encoding,
			"permissionFilter": f.Permission, "organizationAccessExpiration": f.Organization, "sharepointSiteUrl": f.SharePoint}); err != nil {
			return err
		}
		f.Dimensions, f.Profile, f.Encoding, f.Permission, f.Organization, f.SharePoint = nil, nil, nil, nil, nil, nil
		f.kind = f.Type
		if inner, ok := strings.CutPrefix(f.Type, "Collection("); ok && strings.HasSuffix(inner, ")") {
			f.kind, f.collection = strings.TrimSuffix(inner, ")"), true
		}
		f.kind = strings.TrimPrefix(f.kind, "Edm.")
		f.many = f.collection || parent.many
		if f.kind == "ComplexType" && strings.Contains(f.Type, "Edm.ComplexType") {
			if f.collection {
				*complexes++
			}
			switch {
			case depth == maxFieldDepth || *complexes > maxComplexes:
				return bad("Fields can be nested %d deep, and an index has at most %d fields of the type Collection(Edm.ComplexType).", maxFieldDepth, maxComplexes)
			case f.Key != nil || f.Retrievable != nil || f.Stored != nil || f.Searchable != nil || f.Filterable != nil || f.Sortable != nil || f.Facetable != nil ||
				f.Analyzer != nil || f.SearchAnalyzer != nil || f.IndexAnalyzer != nil || f.Normalizer != nil || len(f.SynonymMaps) > 0:
				return bad("The field %s is complex: only its sub-fields have attributes.", f.path)
			}
			if err := x.add(parts, f, depth+1, complexes); err != nil {
				return err
			}
			continue
		}
		if !slices.Contains(kinds, f.kind) || f.Type != "Edm."+f.kind && f.Type != "Collection(Edm."+f.kind+")" {
			return bad("The type of the field %s is not one of Edm.%s and Edm.ComplexType, or a Collection of them. The simulator has no vectors.", f.path, strings.Join(kinds, ", Edm."))
		}
		if err := x.simple(parts, parent, f); err != nil {
			return err
		}
	}
	return nil
}

// simple checks a field that holds values and writes its defaults down.
func (x *index) simple(parts *parts, parent, f *field) error {
	wrong := func(format string, args ...any) error {
		return bad("The field "+f.path+": "+format, args...)
	}
	set := func(value **bool, preset, allowed bool) bool {
		if *value == nil {
			*value = &preset
		}
		return !**value || allowed
	}
	text, geo := f.kind == "String", f.kind == "GeographyPoint"
	switch {
	case len(f.Fields) > 0:
		return wrong("only a complex field has sub-fields.")
	case f.Stored != nil && !*f.Stored:
		return wrong("stored can be false for a vector only.")
	case !set(&f.Key, false, f.Type == "Edm.String" && parent == x.root && x.key == nil):
		return wrong("the key is one field of the type Edm.String at the top level.")
	case !set(&f.Searchable, text, text):
		return wrong("only a string can be searchable.")
	case !set(&f.Sortable, !f.many, !f.many):
		return wrong("a field with several values in one document cannot be sortable.")
	case !set(&f.Facetable, !geo, !geo):
		return wrong("a geographical point cannot be facetable.")
	}
	set(&f.Retrievable, true, true)
	set(&f.Filterable, true, true)
	f.Stored = nil
	if *f.Key {
		if x.key = f; !*f.Retrievable {
			return wrong("the key must be retrievable.")
		}
	}
	names := []*string{f.Analyzer, f.IndexAnalyzer, f.SearchAnalyzer}
	switch {
	case !*f.Searchable && (f.Analyzer != nil || f.IndexAnalyzer != nil || f.SearchAnalyzer != nil || len(f.SynonymMaps) > 0):
		return wrong("only a searchable field has an analyzer or a synonym map.")
	case f.Analyzer != nil && (f.IndexAnalyzer != nil || f.SearchAnalyzer != nil), (f.IndexAnalyzer == nil) != (f.SearchAnalyzer == nil):
		return wrong("set analyzer, or both indexAnalyzer and searchAnalyzer.")
	case len(f.SynonymMaps) > 1:
		return wrong("a field has at most one synonym map.")
	case f.Normalizer != nil && !(text && (*f.Filterable || *f.Sortable || *f.Facetable)):
		return wrong("only a string that is filterable, sortable or facetable has a normalizer.")
	}
	if *f.Searchable {
		x.searchable = append(x.searchable, f)
		f.index = analyzers["standard.lucene"]
		for i, name := range names {
			if name == nil {
				continue
			}
			a := parts.analyzers[*name]
			if a == nil {
				return wrong("the simulator has no analyzer %.128q. It has %s and custom analyzers, and none for a language.", *name, known(analyzers))
			}
			if i < 2 {
				f.index = a
			} else {
				f.search = a
			}
		}
		if f.search == nil {
			f.search = f.index
		}
	}
	f.normalize = func(s string) string { return s }
	if f.Normalizer != nil {
		if f.normalize = parts.normalizers[*f.Normalizer]; f.normalize == nil {
			return wrong("the simulator has no normalizer %.128q. It has %s and custom ones.", *f.Normalizer, known(normalizers))
		}
	}
	return nil
}

func known[V any](names map[string]V) string {
	list := []string{}
	for name := range names {
		list = append(list, name)
	}
	slices.Sort(list)
	return strings.Join(list, ", ")
}

func (x *index) checkProfiles() error {
	d, names := x.definition, map[string]bool{}
	if len(d.Profiles) > maxProfiles {
		return bad("An index has at most %d scoring profiles.", maxProfiles)
	}
	for _, p := range d.Profiles {
		switch {
		case p == nil || !partName.MatchString(p.Name) || names[p.Name]:
			return bad("A scoring profile needs a name of its own, with 1 to 128 letters, digits and underscores.")
		case len(p.Functions) > 0 || p.Aggregation != nil && !strings.EqualFold(*p.Aggregation, "sum"):
			return bad("The scoring profile %s: the simulator has text weights, but no scoring functions.", p.Name)
		}
		p.Functions = []any{}
		names[p.Name] = true
		if p.Text == nil {
			continue
		}
		for path, weight := range p.Text.Weights {
			if f := x.paths[path]; f == nil || f.Searchable == nil || !*f.Searchable || !(weight > 0) || weight > 1e6 {
				return bad("The scoring profile %s: a weight is a positive number for a searchable field.", p.Name)
			}
		}
	}
	if d.DefaultProfile != nil && *d.DefaultProfile == "" {
		d.DefaultProfile = nil
	}
	if d.DefaultProfile != nil && !names[*d.DefaultProfile] {
		return bad("defaultScoringProfile does not name a scoring profile of the index.")
	}
	return nil
}

func (x *index) checkSuggesters() error {
	if len(x.Suggesters) > 1 {
		return bad("An index has at most one suggester.")
	}
	for _, s := range x.Suggesters {
		if s == nil || !partName.MatchString(s.Name) || s.Mode != "analyzingInfixMatching" || len(s.Fields) == 0 {
			return bad("A suggester needs a name with 1 to 128 letters, digits and underscores, the searchMode analyzingInfixMatching and at least one source field.")
		}
		for i, path := range s.Fields {
			// As in Azure, only the default analyzer works here: the analyzers for
			// a language, which are the other possibility, do not exist.
			f := x.paths[path]
			if f == nil || f.Searchable == nil || !*f.Searchable || f.index != analyzers["standard.lucene"] || slices.Contains(s.Fields[:i], path) {
				return bad("The suggester %s: a source field is a searchable field with the default analyzer, and is named once.", s.Name)
			}
		}
	}
	return nil
}

var normalizers = map[string]func(string) string{"lowercase": strings.ToLower, "uppercase": strings.ToUpper}

// parts are the analyzers and normalizers that the fields can name.
type parts struct {
	analyzers   map[string]*analyzer
	normalizers map[string]func(string) string
}

// members are the members of each type of component besides its name.
var members = map[string][]string{
	"CustomAnalyzer":         {"tokenizer", "tokenFilters", "charFilters"},
	"StandardAnalyzer":       {"maxTokenLength", "stopwords"},
	"StopAnalyzer":           {"stopwords"},
	"StandardTokenizerV2":    {"maxTokenLength"},
	"KeywordTokenizerV2":     {"maxTokenLength"},
	"NGramTokenizer":         {"minGram", "maxGram", "tokenChars"},
	"EdgeNGramTokenizer":     {"minGram", "maxGram", "tokenChars"},
	"NGramTokenFilterV2":     {"minGram", "maxGram"},
	"EdgeNGramTokenFilterV2": {"minGram", "maxGram", "side"},
	"LengthTokenFilter":      {"min", "max"},
	"StopwordsTokenFilter":   {"stopwords", "stopwordsList", "ignoreCase"},
	"CustomNormalizer":       {"tokenFilters", "charFilters"},
}

func (d *definition) components() (*parts, error) {
	out := &parts{map[string]*analyzer{}, map[string]func(string) string{}}
	splits, filters := map[string]func(*budget, string) []token{}, map[string]func(*budget, []token) []token{}
	copyTo(out.analyzers, analyzers)
	copyTo(out.normalizers, normalizers)
	copyTo(splits, tokenizers)
	copyTo(filters, tokenFilters)
	// The order matters: an analyzer names tokenizers and filters.
	for _, list := range []struct {
		what  string
		parts []*component
		add   func(kind string, c *component) error
	}{
		{"tokenizer", d.Tokenizers, func(kind string, c *component) error {
			most := number(c.MaxTokenLength, map[string]int{"StandardTokenizerV2": 255, "KeywordTokenizerV2": 256}[kind])
			least, longest := number(c.MinGram, 1), number(c.MaxGram, 2)
			wanted, known := characters(c.TokenChars)
			if !known || least < 1 || longest > 300 || least >= longest || most > 300 || most < 0 || c.MaxTokenLength != nil && most == 0 {
				return errPart
			}
			split := map[string]func(*budget, string) []token{"StandardTokenizerV2": standard(most), "KeywordTokenizerV2": whole(most),
				"NGramTokenizer": gramTokens(least, longest, false, wanted), "EdgeNGramTokenizer": gramTokens(least, longest, true, wanted)}[kind]
			if split == nil {
				return errPart
			}
			return define(splits, c.Name, split)
		}},
		{"token filter", d.TokenFilters, func(kind string, c *component) error {
			least, longest := number(c.MinGram, 1), number(c.MaxGram, 2)
			shortest, most := number(c.Min, 0), number(c.Max, 300)
			back := c.Side != nil && *c.Side == "back"
			if least < 1 || longest > 300 || least >= longest || shortest < 0 || most > 300 || shortest >= most || c.Side != nil && !back && *c.Side != "front" {
				return errPart
			}
			words := c.Stopwords
			if len(words) == 0 {
				words = englishStopwords
			}
			if c.StopwordsList != nil && (*c.StopwordsList != "english" || len(c.Stopwords) > 0) {
				return bad("The token filter %s: the only list of stopwords is english, and stopwords cannot be set with it.", c.Name)
			}
			filter := map[string]func(*budget, []token) []token{"NGramTokenFilterV2": grams(least, longest), "EdgeNGramTokenFilterV2": edges(least, longest, back),
				"LengthTokenFilter": length(shortest, most), "StopwordsTokenFilter": without(words, c.IgnoreCase != nil && *c.IgnoreCase)}[kind]
			if filter == nil {
				return errPart
			}
			return define(filters, c.Name, filter)
		}},
		{"analyzer", d.Analyzers, func(kind string, c *component) error {
			lower := []func(*budget, []token) []token{change(strings.ToLower)}
			switch kind {
			case "StandardAnalyzer":
				most := number(c.MaxTokenLength, 255)
				if most < 1 || most > 300 {
					return errPart
				}
				return define(out.analyzers, c.Name, &analyzer{standard(most), append(lower, without(c.Stopwords, false))})
			case "StopAnalyzer":
				words := c.Stopwords
				if len(words) == 0 {
					words = englishStopwords
				}
				return define(out.analyzers, c.Name, &analyzer{lowerLetters, append(lower, without(words, false))})
			case "CustomAnalyzer":
				if c.Tokenizer == nil || splits[*c.Tokenizer] == nil {
					return bad("The analyzer %s: the simulator does not have its tokenizer. It has %s and custom ones.", c.Name, known(tokenizers))
				}
				a := &analyzer{split: splits[*c.Tokenizer]}
				for _, name := range c.TokenFilters {
					if filters[name] == nil {
						return bad("The analyzer %s: the simulator has no token filter %.128q. It has %s and custom ones.", c.Name, name, known(tokenFilters))
					}
					a.filters = append(a.filters, filters[name])
				}
				return define(out.analyzers, c.Name, a)
			}
			return errPart
		}},
		{"normalizer", d.Normalizers, func(kind string, c *component) error {
			var steps []func(string) string
			for _, name := range c.TokenFilters {
				step := map[string]func(string) string{"lowercase": strings.ToLower, "uppercase": strings.ToUpper, "cjk_width": foldWidth}[name]
				if step == nil {
					return bad("The normalizer %s: the simulator does not have the token filter %.128q in a normalizer. It has cjk_width, lowercase and uppercase.", c.Name, name)
				}
				steps = append(steps, step)
			}
			if kind != "CustomNormalizer" {
				return errPart
			}
			return define(out.normalizers, c.Name, func(s string) string {
				for _, step := range steps {
					s = step(s)
				}
				return s
			})
		}},
	} {
		if len(list.parts) > maxComponents {
			return nil, bad("An index has at most %d custom components of one kind.", maxComponents)
		}
		for _, c := range list.parts {
			if c == nil || !componentName.MatchString(c.Name) {
				return nil, bad("The name of a custom %s has 1 to 128 letters, digits, spaces, dashes and underscores, and starts and ends with a letter or a digit.", list.what)
			}
			kind := strings.TrimPrefix(c.Type, "#Microsoft.Azure.Search.")
			allowed, exists := members[kind]
			given := map[string]any{}
			data, err := json.Marshal(c)
			if err == nil {
				err = json.Unmarshal(data, &given)
			}
			if err != nil {
				return nil, err
			}
			for name := range given {
				if name != "@odata.type" && name != "name" && !slices.Contains(allowed, name) {
					exists = false
				}
			}
			if !exists || len(c.CharFilters) > 0 || len(c.TokenFilters) > maxComponents {
				return nil, bad("The %s %s: the simulator does not have its type or one of its options. It has no character filters.", list.what, c.Name)
			}
			if err := list.add(kind, c); err == errPart {
				return nil, bad("The %s %s has the wrong type or an option out of its range.", list.what, c.Name)
			} else if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

var errPart = &failure{status: 400}

func define[V any](names map[string]V, name string, value V) error {
	if _, exists := names[name]; exists {
		return bad("The name %s of a custom component is used twice, or by a built-in component.", name)
	}
	names[name] = value
	return nil
}

func copyTo[V any](to, from map[string]V) {
	for name, value := range from {
		to[name] = value
	}
}

func number(value *int, preset int) int {
	if value == nil {
		return preset
	}
	return *value
}

// characters are the characters of the named classes, or nil for all.
func characters(classes []string) (func(rune) bool, bool) {
	if len(classes) == 0 {
		return nil, true
	}
	var tests []func(rune) bool
	for _, class := range classes {
		test := map[string]func(rune) bool{"letter": unicode.IsLetter, "digit": unicode.IsDigit, "whitespace": unicode.IsSpace, "punctuation": unicode.IsPunct, "symbol": unicode.IsSymbol}[class]
		if test == nil || len(tests) == 5 {
			return nil, false
		}
		tests = append(tests, test)
	}
	return func(r rune) bool {
		return slices.ContainsFunc(tests, func(test func(rune) bool) bool { return test(r) })
	}, true
}

// follows checks that the index can take the place of the older one without
// building its documents again. downtime is the parameter allowIndexDowntime.
func (x *index) follows(old *index, downtime bool) error {
	if x.inherits {
		x.k1, x.b = old.k1, old.b
	}
	const rebuild = " An index must be deleted and created again for that."
	same := func(a, b any) bool {
		left, err := json.Marshal(a)
		right, err2 := json.Marshal(b)
		return err == nil && err2 == nil && string(left) == string(right)
	}
	for path, before := range old.paths {
		now := x.paths[path]
		if now == nil {
			return notAllowed("The field %s cannot be deleted.%s", path, rebuild)
		}
		a, b := *before, *now
		a.Retrievable, b.Retrievable, a.SynonymMaps, b.SynonymMaps, a.Fields, b.Fields = nil, nil, nil, nil, nil, nil
		if a.SearchAnalyzer != nil && b.SearchAnalyzer != nil {
			a.SearchAnalyzer = b.SearchAnalyzer
		}
		if !same(a, b) {
			return notAllowed("The field %s exists: only retrievable, searchAnalyzer and synonymMaps can change.%s", path, rebuild)
		}
	}
	added := false
	for _, list := range [][2][]*component{{old.Analyzers, x.Analyzers}, {old.Tokenizers, x.Tokenizers}, {old.TokenFilters, x.TokenFilters}, {old.Normalizers, x.Normalizers}} {
		now := map[string]*component{}
		for _, c := range list[1] {
			now[c.Name] = c
		}
		for _, c := range list[0] {
			if !same(c, now[c.Name]) {
				return notAllowed("The custom component %s cannot change or be deleted.%s", c.Name, rebuild)
			}
		}
		added = added || len(list[1]) > len(list[0])
	}
	if len(x.Suggesters) != len(old.Suggesters) {
		return notAllowed("A suggester cannot be added or deleted.%s", rebuild)
	}
	for i, s := range x.Suggesters {
		before := old.Suggesters[i]
		for _, path := range before.Fields {
			if !slices.Contains(s.Fields, path) {
				return notAllowed("The suggester %s cannot lose a field.%s", s.Name, rebuild)
			}
		}
		for _, path := range s.Fields {
			if old.paths[path] != nil && !slices.Contains(before.Fields, path) || s.Name != before.Name {
				return notAllowed("The suggester %s can only get new fields.%s", s.Name, rebuild)
			}
		}
	}
	if changed := math.Abs(x.k1-old.k1)+math.Abs(x.b-old.b) > 0; (added || changed) && !downtime {
		return notAllowed("New analyzers and other values of k1 and b need the query parameter allowIndexDowntime=true.")
	}
	return nil
}
