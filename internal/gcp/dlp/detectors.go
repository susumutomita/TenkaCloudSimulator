package dlp

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// detector finds one built-in infoType by a rule. An infoType that needs a
// model of a language or of a context, such as PERSON_NAME, is not here: it is
// refused, so that no caller takes an empty result for a clean text.
type detector struct {
	name, display, about         string
	sensitivity, place, industry string
	types                        []string
	find                         func(t *text, emit emitter)
}

// emitter takes the place of a value in a text. It returns false when the work ends.
type emitter func(from, to int, l likelihood) bool

// text is what is inspected at once: the text of a request or one cell.
type text struct {
	string
	words  []word
	tokens []token // for dictionaries, made on demand
}

// word is a run of ASCII letters, digits and underscores. A letter of another
// script ends it, so that a number in Japanese text is found.
type word struct {
	from, to int
	digits   bool
}

func wordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

func (t *text) split(s string) {
	t.string, t.words, t.tokens = s, t.words[:0], nil
	for i := 0; i < len(s); i++ {
		if !wordByte(s[i]) {
			continue
		}
		w := word{from: i, digits: true}
		for ; i < len(s) && wordByte(s[i]); i++ {
			w.digits = w.digits && s[i] <= '9'
		}
		w.to = i
		t.words = append(t.words, w)
	}
}

func (t *text) word(i int) string { return t.string[t.words[i].from:t.words[i].to] }

// joined is the one byte between word i and the next one, 0 when there is
// another number of bytes.
func (t *text) joined(i int) byte {
	if i < 0 || i+1 >= len(t.words) || t.words[i+1].from != t.words[i].to+1 {
		return 0
	}
	return t.string[t.words[i].to]
}

// alone reports that no word before from or after to belongs to the same number,
// which one of the marks joins. A space joins only groups of the same size.
func (t *text) alone(from, to int, marks string) bool {
	belongs := func(i, gap, edge int) bool {
		if i < 0 || i >= len(t.words) || !t.words[i].digits {
			return false
		}
		mark, w, e := t.joined(gap), t.words[i], t.words[edge]
		return mark != 0 && strings.IndexByte(marks, mark) >= 0 && (mark != ' ' || w.to-w.from == e.to-e.from)
	}
	return !belongs(from-1, from-1, from) && !belongs(to+1, to, to)
}

// numbers finds a number that is written in one of the layouts, which are sizes
// of groups of digits with what is between them, and that passes the check.
func numbers(layouts map[string]likelihood, valid func(digits string) bool) func(*text, emitter) {
	type part struct {
		size int
		mark byte // after the group
	}
	type layout struct {
		parts      []part
		marks      string
		likelihood likelihood
	}
	all := []layout{}
	for written, l := range layouts {
		one := layout{marks: "-.", likelihood: l}
		for len(written) > 0 {
			end := strings.IndexAny(written, " -.")
			if end < 0 {
				end = len(written)
			}
			size, _ := strconv.Atoi(written[:end])
			p := part{size: size}
			if end < len(written) {
				p.mark = written[end]
				one.marks += string(p.mark)
				end++
			}
			one.parts, written = append(one.parts, p), written[end:]
		}
		all = append(all, one)
	}
	return func(t *text, emit emitter) {
		for i := range t.words {
			if !t.words[i].digits {
				continue
			}
		layouts:
			for _, l := range all {
				last := i + len(l.parts) - 1
				if last >= len(t.words) {
					continue
				}
				for j, p := range l.parts {
					w := t.words[i+j]
					if !w.digits || w.to-w.from != p.size || p.mark != 0 && t.joined(i+j) != p.mark {
						continue layouts
					}
				}
				digits := t.word(i)
				for j := i + 1; j <= last; j++ {
					digits += t.word(j)
				}
				if t.alone(i, last, l.marks) && valid(digits) && !emit(t.words[i].from, t.words[last].to, l.likelihood) {
					return
				}
			}
		}
	}
}

// codes finds words that pass a check.
func codes(size int, l likelihood, valid func(code string) bool) func(*text, emitter) {
	return func(t *text, emit emitter) {
		for i, w := range t.words {
			if w.to-w.from == size && valid(t.word(i)) && !emit(w.from, w.to, l) {
				return
			}
		}
	}
}

var detectors = []*detector{
	{name: "BRAZIL_CPF_NUMBER", display: "Brazil CPF number", about: "The 11-digit number of a taxpayer in Brazil, with its two check digits.", sensitivity: "HIGH", place: "BRAZIL", types: []string{"GOVERNMENT_ID", "PII", "SPII"},
		find: numbers(map[string]likelihood{"3.3.3-2": veryLikely, "11": possible}, validCPF)},
	{name: "CREDIT_CARD_NUMBER", display: "Credit card number", about: "A number of 12 to 19 digits that begins as the number of a payment card does and has the Luhn check digit.", sensitivity: "HIGH", place: "GLOBAL", industry: "FINANCE", types: []string{"PII", "SPII"},
		find: numbers(cardLayouts(), func(d string) bool { return d[0] >= '2' && d[0] <= '6' && luhn(d) })},
	{name: "EMAIL_ADDRESS", display: "Email address", about: "An email address with a local part of at most 64 and a domain of at most 255 characters.", sensitivity: "MODERATE", place: "GLOBAL", types: []string{"PII"}, find: findEmails},
	{name: "GCP_API_KEY", display: "Google Cloud API key", about: "A key of 39 characters that begins with AIza.", sensitivity: "HIGH", place: "GLOBAL", types: []string{"CREDENTIAL", "PII", "SPII"}, find: findAPIKeys},
	{name: "IBAN_CODE", display: "IBAN code", about: "An International Bank Account Number (ISO 13616) with the length of its country and the check digits.", sensitivity: "HIGH", place: "GLOBAL", industry: "FINANCE", types: []string{"PII", "SPII"}, find: findIBANs},
	{name: "ICCID_NUMBER", display: "ICCID number", about: "The number of a SIM card: 19 or 20 digits that begin with 89, with the Luhn check digit.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"},
		find: numbers(map[string]likelihood{"19": likely, "20": likely}, func(d string) bool { return strings.HasPrefix(d, "89") && luhn(d) })},
	{name: "IMEI_HARDWARE_ID", display: "IMEI hardware ID", about: "The 15-digit number of a mobile phone, with the Luhn check digit.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"},
		find: numbers(map[string]likelihood{"15": possible, "2-6-6-1": likely, "2 6 6 1": likely}, luhn)},
	{name: "IP_ADDRESS", display: "IP address", about: "An IPv4 or IPv6 address.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"}, find: findIPs},
	{name: "JAPAN_CORPORATE_NUMBER", display: "Japan corporate number", about: "The 13-digit number of a corporation in Japan, with its check digit.", sensitivity: "MODERATE", place: "JAPAN", types: []string{"GOVERNMENT_ID"},
		find: numbers(map[string]likelihood{"13": possible, "1-4-4-4": likely, "1 4 4 4": likely}, validCorporateNumber)},
	{name: "JAPAN_INDIVIDUAL_NUMBER", display: "Japan My Number", about: "The 12-digit individual number of a resident of Japan, with its check digit.", sensitivity: "HIGH", place: "JAPAN", types: []string{"GOVERNMENT_ID", "PII", "SPII"},
		find: numbers(map[string]likelihood{"12": possible, "4-4-4": likely, "4 4 4": likely}, validIndividualNumber)},
	{name: "JSON_WEB_TOKEN", display: "JSON Web Token", about: "A JSON Web Token in the compact form, whose first part names an algorithm.", sensitivity: "HIGH", place: "GLOBAL", types: []string{"CREDENTIAL", "PII", "SPII"}, find: findJWTs},
	{name: "MAC_ADDRESS", display: "MAC address", about: "The 48-bit address of a network adapter.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"}, find: macs(func(byte) bool { return true })},
	{name: "MAC_ADDRESS_LOCAL", display: "Local MAC address", about: "A MAC address that is administered locally.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"}, find: macs(func(first byte) bool { return first&2 != 0 })},
	{name: "MAC_ADDRESS_UNIVERSAL", display: "Universal MAC address", about: "A MAC address that a manufacturer assigned.", sensitivity: "MODERATE", place: "GLOBAL", industry: "TELECOMMUNICATIONS", types: []string{"PII"}, find: macs(func(first byte) bool { return first&2 == 0 })},
	{name: "SPAIN_NIE_NUMBER", display: "Spain NIE number", about: "The identification number of a foreigner in Spain: X, Y or Z, seven digits and a check letter.", sensitivity: "HIGH", place: "SPAIN", types: []string{"GOVERNMENT_ID", "PII", "SPII"},
		find: codes(9, likely, func(c string) bool {
			first := strings.IndexByte("XYZ", c[0])
			return first >= 0 && validNIF(strconv.Itoa(first)+c[1:])
		})},
	{name: "SPAIN_NIF_NUMBER", display: "Spain NIF number", about: "The tax identification number of a citizen of Spain: eight digits and a check letter.", sensitivity: "HIGH", place: "SPAIN", types: []string{"GOVERNMENT_ID", "PII", "SPII"}, find: codes(9, likely, validNIF)},
	{name: "URL", display: "URL", about: "A URL with http, https or ftp.", sensitivity: "LOW", place: "GLOBAL", find: findURLs},
	{name: "US_BANK_ROUTING_MICR", display: "US bank routing number", about: "The nine-digit routing number of the American Bankers Association, with its check digit.", sensitivity: "MODERATE", place: "UNITED_STATES", industry: "FINANCE", types: []string{"CONTEXTUAL_INFORMATION"},
		find: numbers(map[string]likelihood{"9": possible}, validRouting)},
	{name: "US_DEA_NUMBER", display: "US DEA number", about: "The registration number of the US Drug Enforcement Administration: two letters and seven digits, the last one a check digit.", sensitivity: "HIGH", place: "UNITED_STATES", industry: "HEALTH", types: []string{"GOVERNMENT_ID", "PII"}, find: codes(9, likely, validDEA)},
	{name: "US_HEALTHCARE_NPI", display: "US National Provider Identifier", about: "The 10-digit number of a provider of health care in the US, with its check digit.", sensitivity: "MODERATE", place: "UNITED_STATES", industry: "HEALTH", types: []string{"GOVERNMENT_ID", "PII"},
		find: numbers(map[string]likelihood{"10": possible}, func(d string) bool { return (d[0] == '1' || d[0] == '2') && luhn("80840"+d) })},
	{name: "US_SOCIAL_SECURITY_NUMBER", display: "US Social Security number", about: "The nine-digit Social Security number. It has no check digit: without hyphens or spaces it is UNLIKELY.", sensitivity: "HIGH", place: "UNITED_STATES", types: []string{"GOVERNMENT_ID", "PII", "SPII"},
		find: numbers(map[string]likelihood{"3-2-4": likely, "3 2 4": possible, "9": unlikely}, func(d string) bool {
			return d[:3] != "000" && d[:3] != "666" && d[0] != '9' && d[3:5] != "00" && d[5:] != "0000"
		})},
	{name: "VEHICLE_IDENTIFICATION_NUMBER", display: "Vehicle identification number", about: "The 17-character number of a motor vehicle, with the check digit that North America requires.", sensitivity: "MODERATE", place: "GLOBAL", types: []string{"PII"}, find: codes(17, likely, validVIN)},
}

func detectorOf(name string) *detector {
	i, found := slices.BinarySearchFunc(detectors, name, func(d *detector, name string) int { return strings.Compare(d.name, name) })
	if !found {
		return nil
	}
	return detectors[i]
}

func cardLayouts() map[string]likelihood {
	layouts := map[string]likelihood{}
	for size := 12; size <= 19; size++ {
		layouts[strconv.Itoa(size)] = likely
	}
	for _, grouped := range []string{"4-4-4-4", "4-6-5", "4-4-4-4-3"} {
		layouts[grouped] = veryLikely
		layouts[strings.ReplaceAll(grouped, "-", " ")] = veryLikely
	}
	return layouts
}

// luhn is the check of ISO/IEC 7812-1.
func luhn(digits string) bool {
	sum := 0
	for i := range len(digits) {
		n := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0 && strings.Trim(digits, "0") != ""
}

// validIndividualNumber follows Article 5 of the Order of the Ministry of
// Internal Affairs and Communications No. 85 of 2014.
func validIndividualNumber(digits string) bool {
	sum := 0
	for n := 1; n <= 11; n++ {
		weight := n + 1
		if n > 6 {
			weight = n - 5
		}
		sum += int(digits[11-n]-'0') * weight
	}
	check := 11 - sum%11
	if check > 9 {
		check = 0
	}
	return int(digits[11]-'0') == check
}

// validCorporateNumber follows the National Tax Agency of Japan. The first digit
// is the check digit.
func validCorporateNumber(digits string) bool {
	sum := 0
	for i := 1; i <= 12; i++ {
		sum += int(digits[13-i]-'0') * (2 - i%2)
	}
	return int(digits[0]-'0') == 9-sum%9
}

func validCPF(digits string) bool {
	if strings.Count(digits, digits[:1]) == 11 {
		return false
	}
	for size := 9; size <= 10; size++ {
		sum := 0
		for i := range size {
			sum += int(digits[i]-'0') * (size + 1 - i)
		}
		if int(digits[size]-'0') != sum*10%11%10 {
			return false
		}
	}
	return true
}

func validNIF(code string) bool {
	n, err := strconv.ParseUint(code[:8], 10, 32)
	return err == nil && code[8] == "TRWAGMYFPDXBNJZSQVHLCKE"[n%23]
}

// validRouting has the ranges of the first two digits that are in use.
func validRouting(digits string) bool {
	area, _ := strconv.Atoi(digits[:2])
	sum := 0
	for i := range 9 {
		sum += int(digits[i]-'0') * [3]int{3, 7, 1}[i%3]
	}
	return sum%10 == 0 && strings.Trim(digits, "0") != "" && (area <= 12 || area >= 21 && area <= 32 || area >= 61 && area <= 72 || area == 80)
}

func validDEA(code string) bool {
	if strings.IndexByte("ABCDEFGHJKLMPRSTUX", code[0]) < 0 || code[1] != '9' && (code[1] < 'A' || code[1] > 'Z') {
		return false
	}
	sum := 0
	for i := 2; i < 9; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
		if i < 8 {
			sum += int(code[i]-'0') * (1 + i%2)
		}
	}
	return sum%10 == int(code[8]-'0')
}

// validVIN has the values and weights of 49 CFR 565.15.
func validVIN(code string) bool {
	sum, digits := 0, 0
	for i := range 17 {
		c, n := code[i], 0
		switch {
		case c >= '0' && c <= '9':
			n = int(c - '0')
			digits++
		case c >= 'A' && c <= 'H':
			n = int(c-'A') + 1
		case c >= 'J' && c <= 'R' && c != 'O' && c != 'Q':
			n = int(c-'J') + 1
		case c >= 'S' && c <= 'Z':
			n = int(c-'S') + 2
		default:
			return false
		}
		sum += n * [17]int{8, 7, 6, 5, 4, 3, 2, 10, 0, 9, 8, 7, 6, 5, 4, 3, 2}[i]
	}
	return digits > 0 && digits < 17 && code[8] == "0123456789X"[sum%11]
}

// ibanLengths is the length for each country of the registry of ISO 13616.
const ibanLengths = "AD24AE23AL28AT20AZ28BA20BE16BG22BH22BI27BR29BY28CH21CR22CY28CZ24DE22DJ27DK18DO28EE20EG29ES24FI18FK18FO18FR27GB22GE22GI23GL18GR27GT28HN28HR21HU28IE22IL23IQ23IS26IT27JO30KW30KZ20LB28LC32LI21LT20LU20LV21LY25MC27MD24ME22MK19MN20MR27MT31MU30NI28NL18NO15OM23PK24PL28PS29PT25QA29RO24RS22RU33SA24SC31SD18SE24SI19SK24SM27SO23ST25SV28TL23TN24TR26UA29VA22VG24XK20YE30"

func ibanLength(country string) int {
	for i := 0; i < len(ibanLengths); i += 4 {
		if ibanLengths[i:i+2] == country {
			n, _ := strconv.Atoi(ibanLengths[i+2 : i+4])
			return n
		}
	}
	return 0
}

func findIBANs(t *text, emit emitter) {
	for i, w := range t.words {
		if w.to-w.from < 4 || t.string[w.from] < 'A' || t.string[w.from] > 'Z' {
			continue
		}
		size, code, last := ibanLength(t.string[w.from:w.from+2]), t.word(i), i
		if len(code) == 4 { // written in groups of four
			for len(code) < size && last+1 < len(t.words) && t.joined(last) == ' ' && len(t.word(last+1)) == min(4, size-len(code)) {
				last++
				code += t.word(last)
			}
		}
		if size > 0 && len(code) == size && validIBAN(code) && !emit(w.from, t.words[last].to, veryLikely) {
			return
		}
	}
}

func validIBAN(code string) bool {
	rest := 0
	for i := range len(code) {
		c := code[(i+4)%len(code)]
		switch {
		case c >= '0' && c <= '9':
			rest = (rest*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			rest = (rest*100 + int(c-'A') + 10) % 97
		default:
			return false
		}
	}
	return rest == 1 && code[2] <= '9' && code[3] <= '9'
}

func macs(kind func(first byte) bool) func(*text, emitter) {
	return func(t *text, emit emitter) {
		for i := 0; i+5 < len(t.words); i++ {
			mark := t.joined(i)
			if mark != ':' && mark != '-' || t.joined(i-1) == mark || t.joined(i+5) == mark {
				continue
			}
			valid := true
			for j := i; j < i+6 && valid; j++ {
				_, err := strconv.ParseUint(t.word(j), 16, 8)
				valid = err == nil && len(t.word(j)) == 2 && (j == i+5 || t.joined(j) == mark)
			}
			if !valid {
				continue
			}
			first, _ := strconv.ParseUint(t.word(i), 16, 8)
			if kind(byte(first)) && !emit(t.words[i].from, t.words[i+5].to, likely) {
				return
			}
			i += 5
		}
	}
}

func findIPs(t *text, emit emitter) {
	s := t.string
	for i := 0; i+3 < len(t.words); i++ {
		if t.joined(i) != '.' || t.joined(i+1) != '.' || t.joined(i+2) != '.' || !t.alone(i, i+3, ".") {
			continue
		}
		from, to := t.words[i].from, t.words[i+3].to
		if at, err := netip.ParseAddr(s[from:min(to, from+16)]); err == nil && at.Is4() && !emit(from, to, likely) {
			return
		}
	}
	// An address of version 6 has colons, and can begin or end with two.
	for i := 0; i < len(s); i++ {
		if !v6Byte(s[i]) {
			continue
		}
		from, colons := i, 0
		for ; i < len(s) && v6Byte(s[i]); i++ {
			if s[i] == ':' {
				colons++
			}
		}
		one := strings.TrimRight(s[from:i], ".")
		if colons < 2 || len(one) > 45 || from > 0 && wordByte(s[from-1]) || i < len(s) && wordByte(s[i]) {
			continue
		}
		if len(one) > 2 && one[len(one)-1] == ':' && one[len(one)-2] != ':' { // the colon of the sentence
			one = one[:len(one)-1]
		}
		at, err := netip.ParseAddr(one)
		l := likely
		if strings.Contains(one, "::") && len(strings.FieldsFunc(one, func(c rune) bool { return c == ':' })) < 3 {
			l = unlikely // such as ::1, which is also a part of programs
		}
		if err == nil && at.Is6() && !emit(from, from+len(one), l) {
			return
		}
	}
}

func v6Byte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == ':' || c == '.'
}

func findEmails(t *text, emit emitter) {
	s := t.string
	for at := strings.IndexByte(s, '@'); at >= 0 && at < len(s); {
		from, to := at, at+1
		for from > 0 && at-from <= 64 && (wordByte(s[from-1]) || strings.IndexByte(".%+-'", s[from-1]) >= 0) {
			from--
		}
		for to < len(s) && to-at <= 256 && (wordByte(s[to]) && s[to] != '_' || s[to] == '-' || s[to] == '.') {
			to++
		}
		whole := at-from <= 64 && to-at <= 256
		for from < at && strings.IndexByte(".-'", s[from]) >= 0 {
			from++
		}
		to = at + len(strings.TrimRight(s[at:to], ".-"))
		if whole && validEmail(s[from:at], s[at+1:max(to, at+1)]) && !emit(from, to, likely) {
			return
		}
		next := strings.IndexByte(s[at+1:], '@')
		if next < 0 {
			return
		}
		at += 1 + next
	}
}

func validEmail(local, domain string) bool {
	if local == "" || local[len(local)-1] == '.' || strings.Contains(local, "..") {
		return false
	}
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
	}
	top := labels[len(labels)-1]
	return len(labels) > 1 && len(top) > 1 && strings.Trim(top, "0123456789") != ""
}

func findURLs(t *text, emit emitter) {
	s := t.string
	for from := 0; from < len(s); {
		next := strings.Index(s[from:], "://")
		if next < 0 {
			return
		}
		mark := from + next
		start := mark
		for start > from && mark-start <= 5 && wordByte(s[start-1]) {
			start--
		}
		end := mark + 3
		for end < len(s) && end-start < 2048 && s[end] > ' ' && s[end] < 0x7f && strings.IndexByte("\"<>`{}|\\^", s[end]) < 0 {
			end++
		}
		from = end
		end = mark + 3 + len(strings.TrimRight(s[mark+3:end], ".,;:!?'()[]"))
		switch strings.ToLower(s[start:mark]) {
		case "http", "https", "ftp":
			if end > mark+3 && wordByte(s[mark+3]) && !emit(start, end, likely) {
				return
			}
		}
	}
}

// tokenRun is the end of the run of characters of base64url at from.
func tokenRun(s string, from int) int {
	for from < len(s) && (wordByte(s[from]) || s[from] == '-') {
		from++
	}
	return from
}

func findAPIKeys(t *text, emit emitter) {
	s := t.string
	for from := 0; from < len(s); from++ {
		end := tokenRun(s, from)
		if end-from == 39 && s[from:from+4] == "AIza" && !emit(from, end, veryLikely) {
			return
		}
		from = end
	}
}

func findJWTs(t *text, emit emitter) {
	s := t.string
	for from := 0; from < len(s); from++ {
		end := tokenRun(s, from)
		if end-from < 8 || end-from > 4096 || s[from:from+3] != "eyJ" || end >= len(s) || s[end] != '.' {
			from = end
			continue
		}
		claims := tokenRun(s, end+1)
		if claims == end+1 || claims >= len(s) || s[claims] != '.' {
			from = end
			continue
		}
		signature := tokenRun(s, claims+1)
		var header struct {
			Alg string `json:"alg"`
		}
		raw, err := base64.RawURLEncoding.DecodeString(s[from:end])
		if err == nil && json.Unmarshal(raw, &header) == nil && header.Alg != "" && signature > claims+1 && !emit(from, signature, veryLikely) {
			return
		}
		from = claims
	}
}

// listInfoTypes lists only what the simulator detects.
func listInfoTypes(q *rest.Request) (any, error) {
	if filter := q.Query.Get("filter"); filter != "" && filter != "supported_by=INSPECT" {
		return nil, rest.Invalid("The simulator reads only the filter supported_by=INSPECT.")
	}
	if len(q.Query.Get("languageCode")) > 35 {
		return nil, rest.Invalid("languageCode is not a BCP-47 language tag.")
	}
	type object = map[string]any
	list := make([]object, 0, len(detectors))
	for _, d := range detectors {
		categories := []object{{"locationCategory": d.place}}
		if d.industry != "" {
			categories = append(categories, object{"industryCategory": d.industry})
		}
		for _, name := range d.types {
			categories = append(categories, object{"typeCategory": name})
		}
		list = append(list, object{"name": d.name, "displayName": d.display, "description": d.about, "supportedBy": []string{"INSPECT"},
			"categories": categories, "sensitivityScore": object{"score": "SENSITIVITY_" + d.sensitivity}})
	}
	return object{"infoTypes": list}, nil
}
