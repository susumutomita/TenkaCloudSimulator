package dlp

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// place says where a transformation is used.
type place struct {
	where   string
	cell    bool // the whole of a cell, not a finding
	table   bool // the item is a table
	reverse bool // for content.reidentify
}

// record is the row of a value, as the request has it. It is nil for a text.
type record struct {
	columns map[string]int
	values  []value
	row     int
}

func (r *record) field(name string) *value {
	if r != nil {
		if i, known := r.columns[name]; known && r.values[i].set() {
			return &r.values[i]
		}
	}
	return nil
}

// change returns the new value for one, or the reason why there is none. The
// reason does not repeat the value.
type change func(v *value, k *kind, r *record) (out value, reason string)

// change checks a transformation and prepares it.
func (p *primitive) change(at place, keys *keys) (change, error) {
	ways := 0
	for _, set := range []bool{p.ReplaceConfig != nil, p.RedactConfig != nil, p.CharacterMaskConfig != nil, p.CryptoHashConfig != nil, p.CryptoDeterministicConfig != nil,
		p.DateShiftConfig != nil, p.TimePartConfig != nil, p.FixedSizeBucketingConfig != nil, p.BucketingConfig != nil, p.ReplaceWithInfoTypeConfig != nil,
		p.ReplaceDictionaryConfig != nil, len(p.CryptoReplaceFfxFpeConfig) > 0} {
		if set {
			ways++
		}
	}
	at.where += ".primitiveTransformation"
	switch {
	case ways != 1:
		return nil, rest.Invalid("%s must have one transformation.", at.where)
	case len(p.CryptoReplaceFfxFpeConfig) > 0:
		return nil, rest.Invalid("%s.cryptoReplaceFfxFpeConfig is not supported. Google recommends cryptoDeterministicConfig instead of it.", at.where)
	case p.CryptoDeterministicConfig != nil:
		return p.CryptoDeterministicConfig.change(at, keys)
	case at.reverse:
		return nil, rest.Invalid("%s: only cryptoDeterministicConfig can be reversed.", at.where)
	case p.ReplaceConfig != nil:
		return p.ReplaceConfig.change(at)
	case p.RedactConfig != nil:
		return func(*value, *kind, *record) (value, string) { return texted(""), "" }, nil
	case p.CharacterMaskConfig != nil:
		return p.CharacterMaskConfig.change(at)
	case p.CryptoHashConfig != nil:
		return p.CryptoHashConfig.change(at, keys)
	case p.DateShiftConfig != nil:
		return p.DateShiftConfig.change(at, keys)
	case p.TimePartConfig != nil:
		return p.TimePartConfig.change(at)
	case p.FixedSizeBucketingConfig != nil:
		return p.FixedSizeBucketingConfig.change(at)
	case p.BucketingConfig != nil:
		return p.BucketingConfig.change(at)
	case p.ReplaceWithInfoTypeConfig != nil:
		if at.cell {
			return nil, rest.Invalid("%s.replaceWithInfoTypeConfig requires a finding: use it in infoTypeTransformations.", at.where)
		}
		return func(_ *value, k *kind, _ *record) (value, string) { return texted("[" + k.name + "]"), "" }, nil
	}
	list := p.ReplaceDictionaryConfig.WordList
	if list == nil || len(list.Words) == 0 {
		return nil, rest.Invalid("%s.replaceDictionaryConfig requires a wordList with words.", at.where)
	}
	return func(*value, *kind, *record) (value, string) { return texted(list.Words[pick(len(list.Words))]), "" }, nil
}

func (c *replaceConfig) change(at place) (change, error) {
	if c.NewValue == nil || !c.NewValue.set() {
		return nil, rest.Invalid("%s.replaceConfig requires a newValue.", at.where)
	}
	if err := c.NewValue.check(at.where + ".replaceConfig.newValue"); err != nil {
		return nil, err
	}
	return func(*value, *kind, *record) (value, string) { return *c.NewValue, "" }, nil
}

func (c *characterMaskConfig) change(at place) (change, error) {
	if utf8.RuneCountInString(c.MaskingCharacter) > 1 {
		return nil, rest.Invalid("%s.characterMaskConfig.maskingCharacter must have a length of 1.", at.where)
	}
	kept := [utf8.RuneSelf]bool{}
	others := map[rune]bool{}
	for _, ignore := range c.CharactersToIgnore {
		if (ignore.CharactersToSkip == "") == (ignore.CommonCharactersToIgnore == "") {
			return nil, rest.Invalid("%s.characterMaskConfig.charactersToIgnore must have one of charactersToSkip and commonCharactersToIgnore.", at.where)
		}
		for _, r := range ignore.CharactersToSkip {
			others[r] = true
		}
		for i := range kept {
			b := byte(i)
			switch ignore.CommonCharactersToIgnore {
			case "NUMERIC":
				kept[i] = kept[i] || b >= '0' && b <= '9'
			case "ALPHA_UPPER_CASE":
				kept[i] = kept[i] || b >= 'A' && b <= 'Z'
			case "ALPHA_LOWER_CASE":
				kept[i] = kept[i] || b >= 'a' && b <= 'z'
			case "PUNCTUATION":
				kept[i] = kept[i] || b > ' ' && b < 0x7f && (!wordByte(b) || b == '_')
			case "WHITESPACE":
				kept[i] = kept[i] || b == ' ' || b >= '\t' && b <= '\r'
			}
		}
	}
	keep := func(r rune) bool { return r < utf8.RuneSelf && kept[r] || others[r] }
	return func(v *value, _ *kind, _ *record) (value, string) {
		numeric := v.Integer != nil || v.Float != nil
		with := '*'
		if numeric {
			with = '0'
		}
		if c.MaskingCharacter != "" {
			with, _ = utf8.DecodeRuneInString(c.MaskingCharacter)
		}
		runes := []rune(v.String())
		left := 0
		for _, r := range runes {
			if !keep(r) {
				left++
			}
		}
		switch n := int(c.NumberToMask); {
		case n > 0:
			left = min(left, n)
		case n < 0:
			left = max(0, left+n)
		}
		for i := range runes {
			if c.ReverseOrder {
				i = len(runes) - 1 - i
			}
			if left > 0 && !keep(runes[i]) {
				runes[i] = with
				left--
			}
		}
		out := texted(string(runes))
		// The type of a number stays where the result is still one.
		if v.Integer != nil {
			if n, err := strconv.ParseInt(*out.Text, 10, 64); err == nil {
				return value{Integer: (*jsonwire.Int64)(&n)}, ""
			}
		} else if n, ok := out.number(); ok && v.Float != nil {
			return value{Float: &n}, ""
		}
		return out, ""
	}, nil
}

func (c *cryptoHashConfig) change(at place, keys *keys) (change, error) {
	key, err := keys.read(c.CryptoKey, at.where+".cryptoHashConfig", 32, 64)
	return func(v *value, _ *kind, _ *record) (value, string) {
		if v.Text == nil && v.Integer == nil {
			return value{}, "only a text or an integer can be hashed"
		}
		return texted(base64.StdEncoding.EncodeToString(mac(key, v.String()))), ""
	}, err
}

func (c *deterministicConfig) change(at place, keys *keys) (change, error) {
	at.where += ".cryptoDeterministicConfig"
	key, err := keys.read(c.CryptoKey, at.where, 16, 24, 32)
	if err != nil {
		return nil, err
	}
	if at.reverse && c.CryptoKey.Transient != nil {
		return nil, rest.Invalid("%s: a transient key exists only for one request, so nothing can be reversed with it.", at.where)
	}
	name := ""
	if t := c.SurrogateInfoType; t != nil {
		if err := t.check(at.where + ".surrogateInfoType"); err != nil {
			return nil, err
		}
		name = t.Name
	} else if !at.cell {
		return nil, rest.Invalid("%s.surrogateInfoType is required for a value in a text: without it, no one could find the surrogate again.", at.where)
	}
	if c.Context != nil && c.Context.Name == "" {
		return nil, rest.Invalid("%s.context.name is required.", at.where)
	}
	s, err := newSIV(key)
	// Documented: without a row, or without the field in it, the value is encrypted as it is.
	context := func(r *record) string {
		if c.Context != nil {
			if v := r.field(c.Context.Name); v != nil {
				return v.String()
			}
		}
		return ""
	}
	if !at.reverse {
		return func(v *value, _ *kind, r *record) (value, string) {
			token := s.seal([]byte(v.String() + context(r)))
			if name != "" {
				token = name + "(" + strconv.Itoa(len(token)) + "):" + token
			}
			return texted(token), ""
		}, err
	}
	return func(v *value, _ *kind, r *record) (value, string) {
		token := v.String()
		if name != "" {
			var marked bool
			if token, marked = strings.CutPrefix(token, name+"("); !marked {
				return value{}, "it is not a surrogate of the surrogateInfoType"
			}
			size, begin := surrogateSize(token)
			if token = token[begin:]; size == 0 || size != len(token) {
				return value{}, "it is not a complete surrogate"
			}
		}
		opened, ok := s.open(token)
		plain, same := strings.CutSuffix(string(opened), context(r))
		if !ok || !same || !utf8.ValidString(plain) {
			return value{}, "the surrogate was not made with this key and context"
		}
		return texted(plain), ""
	}, err
}

const maxShift = 365_250

func (c *dateShiftConfig) change(at place, keys *keys) (change, error) {
	at.where += ".dateShiftConfig"
	low, high := int(c.LowerBoundDays), int(c.UpperBoundDays)
	if low > high || low < -maxShift || high > maxShift {
		return nil, rest.Invalid("%s requires lowerBoundDays and upperBoundDays from -%d to %d, the lower one first.", at.where, maxShift, maxShift)
	}
	var key []byte
	if c.Context != nil || c.CryptoKey != nil {
		if c.Context == nil || c.Context.Name == "" || c.CryptoKey == nil || !at.table {
			return nil, rest.Invalid("%s: context and cryptoKey must be set together, and only for a table.", at.where)
		}
		var err error
		if key, err = keys.read(c.CryptoKey, at.where, 16, 24, 32); err != nil {
			return nil, err
		}
	}
	row, days := -1, 0
	return func(v *value, _ *kind, r *record) (value, string) {
		moment, form, ok := v.moment()
		if !ok {
			return value{}, "it is not a date that the simulator reads"
		}
		switch {
		case key != nil:
			context := r.field(c.Context.Name)
			if context == nil {
				return value{}, "its row has no value in the field of the context"
			}
			days = low + int(binary.BigEndian.Uint64(mac(key, context.String()))%uint64(high-low+1))
		case r == nil || r.row != row: // the dates of one row move together
			days = low + pick(high-low+1)
			if r != nil {
				row = r.row
			}
		}
		moment = moment.AddDate(0, 0, days)
		switch {
		case moment.Year() < 1 || moment.Year() > 9999:
			return value{}, "the shifted date is not in the years 1 to 9999"
		case v.Text != nil:
			return texted(moment.Format(form)), ""
		case v.Date != nil:
			return value{Date: &date{int32(moment.Year()), int32(moment.Month()), int32(moment.Day())}}, ""
		}
		return value{Timestamp: &rest.Time{Time: moment}}, ""
	}, nil
}

func (c *timePartConfig) change(at place) (change, error) {
	if c.PartToExtract == "" {
		return nil, rest.Invalid("%s.timePartConfig requires a partToExtract.", at.where)
	}
	return func(v *value, _ *kind, _ *record) (value, string) {
		part := 0
		if c.PartToExtract == "HOUR_OF_DAY" {
			since, ok := v.clock()
			if !ok {
				moment, form, dated := v.moment()
				if !dated || v.Date != nil || v.Text != nil && !strings.Contains(form, "15") {
					return value{}, "it has no time of day that the simulator reads"
				}
				since = time.Duration(moment.Hour()) * time.Hour
			}
			part = int(since / time.Hour)
		} else {
			moment, _, ok := v.moment()
			if !ok {
				return value{}, "it is not a date that the simulator reads"
			}
			switch c.PartToExtract {
			case "YEAR":
				part = moment.Year()
			case "MONTH":
				part = int(moment.Month())
			case "DAY_OF_MONTH":
				part = moment.Day()
			case "DAY_OF_WEEK": // from Monday, as in ISO 8601
				part = (int(moment.Weekday())+6)%7 + 1
			case "WEEK_OF_YEAR":
				_, part = moment.ISOWeek()
			}
		}
		if v.Text != nil {
			return texted(strconv.Itoa(part)), ""
		}
		n := jsonwire.Int64(part)
		return value{Integer: &n}, ""
	}, nil
}

func (c *fixedSizeBucketingConfig) change(at place) (change, error) {
	at.where += ".fixedSizeBucketingConfig"
	low, high, ok := 0.0, 0.0, c.LowerBound != nil && c.UpperBound != nil && c.LowerBound.Text == nil && c.UpperBound.Text == nil
	if ok {
		var first, second bool
		low, first = c.LowerBound.number()
		high, second = c.UpperBound.number()
		ok = first && second && low < high
	}
	if !ok || !(c.BucketSize >= 0.01) {
		return nil, rest.Invalid("%s requires a lowerBound and a larger upperBound, integers or floats, and a bucketSize of at least 0.01.", at.where)
	}
	shown := func(n float64) string { return strconv.FormatFloat(math.Round(n*100)/100, 'f', -1, 64) }
	return func(v *value, _ *kind, _ *record) (value, string) {
		n, ok := v.number()
		switch {
		case !ok:
			return value{}, "it is not a number"
		case n < low:
			return texted("-" + shown(low)), ""
		case n >= high:
			return texted(shown(high) + "+"), ""
		}
		from := low + math.Floor((n-low)/c.BucketSize)*c.BucketSize
		return texted(shown(from) + "-" + shown(min(from+c.BucketSize, high))), ""
	}, nil
}

func (c *bucketingConfig) change(at place) (change, error) {
	at.where += ".bucketingConfig"
	if len(c.Buckets) == 0 || len(c.Buckets) > maxBuckets {
		return nil, rest.Invalid("%s requires 1 to %d buckets.", at.where, maxBuckets)
	}
	for i, b := range c.Buckets {
		if b.ReplacementValue == nil || !b.ReplacementValue.set() {
			return nil, rest.Invalid("%s: every bucket requires a replacementValue.", at.where)
		}
		for _, v := range []*value{b.Min, b.Max, b.ReplacementValue} {
			if v != nil {
				if err := v.check(at.where + ".buckets"); err != nil {
					return nil, err
				}
			}
		}
		if b.Min == nil && b.Max == nil {
			return nil, rest.Invalid("%s: every bucket requires a min or a max.", at.where)
		}
		if b.Min != nil && b.Max != nil {
			if order, comparable := compare(b.Min, b.Max); !comparable || order >= 0 {
				return nil, rest.Invalid("%s: the min of a bucket must be less than its max and of the same type.", at.where)
			}
		}
		for _, o := range c.Buckets[:i] {
			before := func(a, b *value) bool { // that a, a max, is not after b, a min
				if a == nil || b == nil {
					return false
				}
				order, comparable := compare(a, b)
				return comparable && order <= 0
			}
			if !before(b.Max, o.Min) && !before(o.Max, b.Min) {
				return nil, rest.Invalid("%s: buckets must not overlap.", at.where)
			}
		}
	}
	return func(v *value, _ *kind, _ *record) (value, string) {
		i := slices.IndexFunc(c.Buckets, func(b bucket) bool {
			if b.Min != nil {
				if order, ok := compare(v, b.Min); !ok || order < 0 {
					return false
				}
			}
			if b.Max != nil {
				if order, ok := compare(v, b.Max); !ok || order >= 0 {
					return false
				}
			}
			return true
		})
		if i < 0 {
			return value{}, "no bucket has it"
		}
		return *c.Buckets[i].ReplacementValue, ""
	}, nil
}
