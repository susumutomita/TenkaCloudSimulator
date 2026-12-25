package catalog

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// What a package decision is computed from. The simulator holds no package or
// vulnerability data of its own: rules, policy exceptions and the one file the
// operator names at start-up are the only sources.

// continuumEcosystem has the forms of one documented ecosystem. A name or a
// version in another form names no package, so no rule could ever match it.
type continuumEcosystem struct {
	name, version *regexp.Regexp
	// order turns a version into a key that slices.Compare orders; nil marks
	// an ecosystem whose order of versions the simulator does not know.
	order func(string) []string
}

// https://semver.org/#is-there-a-suggested-regular-expression-regex-to-check-a-semver-string
const wholeSemVer = `(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`

var (
	plainText           = regexp.MustCompile(`^[0-9A-Za-z._+-]+$`)
	continuumEcosystems = map[string]continuumEcosystem{
		"cargo":  {regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`), regexp.MustCompile(`^` + wholeSemVer), continuumSemVer},
		"npm":    {regexp.MustCompile(`^(?:@[A-Za-z0-9._~!*'()-]+/)?[A-Za-z0-9._~!*'()-]+$`), regexp.MustCompile(`^` + wholeSemVer), continuumSemVer},
		"golang": {regexp.MustCompile(`^[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*$`), regexp.MustCompile(`^v?` + wholeSemVer), continuumGoVersion},
		"nuget":  {regexp.MustCompile(`^[A-Za-z0-9._-]+$`), plainText, continuumNuGetVersion},
		"pypi":   {pythonPackage, regexp.MustCompile(`^[^\s]+$`), pythonVersion},
		"gem":    {regexp.MustCompile(`^[A-Za-z0-9._-]+$`), plainText, nil},
		"maven":  {regexp.MustCompile(`^[A-Za-z0-9._-]+:[A-Za-z0-9._-]+$`), plainText, nil},
	}
)

// exact reads one whole version. A bound of a range may lack numbers; this may not.
func (e continuumEcosystem) exact(version string) (order []string, valid bool) {
	if !e.version.MatchString(version) {
		return nil, false
	}
	if e.order == nil {
		return nil, true
	}
	order = e.order(version)
	return order, order != nil
}

// https://semver.org/#backusnaur-form-grammar-for-valid-semver-versions, with
// the missing and the fourth number that version ranges and NuGet have.
var releaseVersion = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?(?:\.([0-9]+))?(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// continuumSemVer reads a version of three numbers, as npm and Cargo have them.
func continuumSemVer(text string) []string {
	if m := releaseVersion.FindStringSubmatch(text); m == nil || m[4] != "" {
		return nil
	}
	return continuumRelease(text)
}

func continuumGoVersion(text string) []string {
	return continuumSemVer(strings.TrimPrefix(text, "v"))
}

// continuumNuGetVersion compares pre-release labels without case, as NuGet does.
func continuumNuGetVersion(text string) []string {
	return continuumRelease(strings.ToLower(text))
}

// continuumRelease orders versions by https://semver.org/#spec-item-11. A
// missing number is 0, so that a range can say >=1.0. Build metadata does not
// take part in the order.
func continuumRelease(text string) []string {
	m := releaseVersion.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	number := func(digits string) string {
		digits = strings.TrimLeft(digits, "0")
		return fmt.Sprintf("%03d%s", len(digits), digits)
	}
	key := []string{number(m[1]), number(m[2]), number(m[3]), number(m[4])}
	if m[5] == "" {
		// A release follows all of its pre-releases.
		return append(key, "~")
	}
	for _, part := range strings.Split(m[5], ".") {
		if strings.Trim(part, "0123456789") == "" {
			key = append(key, "0"+number(part))
		} else {
			key = append(key, "1"+part)
		}
	}
	return key
}

// continuumPackage is the one package version under evaluation.
type continuumPackage struct {
	ecosystem, name, version string
	order                    []string
	// public is the order without the local version (2.0.0 of 2.0.0+cpu) that
	// PEP 440 compares with a version that has none.
	public []string
}

func (p continuumPackage) against(version string) []string {
	if p.public != nil && !strings.Contains(version, "+") {
		return p.public
	}
	return p.order
}

// continuumName is a package name in the form that is compared.
func continuumName(ecosystem, name string) string {
	switch ecosystem {
	case "pypi":
		return inspectorPackageName(name)
	case "nuget", "golang":
		// NuGet IDs have no case, and a package URL holds a Go module in lower case.
		return strings.ToLower(name)
	}
	return name
}

// continuumPurl reads the package version that a package URL names. Whatever
// it cannot read is refused: an answer about another package would be wrong.
func continuumPurl(text string) (continuumPackage, error) {
	refuse := func(why string) (continuumPackage, error) {
		return continuumPackage{}, continuumInvalid("purl", "'%s' is not a package URL that the simulator can evaluate: %s.", text, why)
	}
	bare, _, _ := strings.Cut(text, "#")
	bare, _, _ = strings.Cut(bare, "?")
	ecosystem, path, _ := strings.Cut(strings.TrimPrefix(bare, "pkg:"), "/")
	forms, known := continuumEcosystems[ecosystem]
	if !known {
		return refuse("the supported types are cargo, gem, golang, maven, npm, nuget and pypi")
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	last := parts[len(parts)-1]
	at := strings.LastIndex(last, "@")
	if at < 0 {
		return refuse("it has no version")
	}
	parts[len(parts)-1] = last[:at]
	parts = append(parts, last[at+1:])
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || !utf8.ValidString(decoded) {
			return refuse("its name or version is empty or badly encoded")
		}
		parts[i] = decoded
	}
	separator := "/"
	if ecosystem == "maven" {
		separator = ":"
	}
	name, version := strings.Join(parts[:len(parts)-1], separator), parts[len(parts)-1]
	if !forms.name.MatchString(name) {
		return refuse("its name is not a " + ecosystem + " package name")
	}
	order, valid := forms.exact(version)
	if !valid {
		return refuse("its version is not a " + ecosystem + " version")
	}
	p := continuumPackage{ecosystem: ecosystem, name: continuumName(ecosystem, name), version: version, order: order}
	if public, _, local := strings.Cut(version, "+"); local && ecosystem == "pypi" {
		p.public = forms.order(public)
	}
	return p, nil
}

// continuumIdentity is a PackageIdentity: a package, or some of its versions.
type continuumIdentity struct {
	ecosystem, name, version string
	order                    []string
	bounds                   []continuumBound
}

type continuumBound struct {
	operator, version string
	order             []string
}

var continuumComparison = regexp.MustCompile(`^(>=|<=|=|>|<)\s*([^\s<>=]+)$`)

// continuumIdentify reads a PackageIdentity. path names it in a refusal.
func continuumIdentify(path string, value any) (continuumIdentity, error) {
	m, _ := value.(map[string]any)
	id := continuumIdentity{ecosystem: dataText(m["ecosystem"]), version: dataText(m["version"])}
	forms, known := continuumEcosystems[id.ecosystem]
	if !known {
		return id, continuumInvalid(path+"/ecosystem", "'%s' is not a supported package ecosystem.", id.ecosystem)
	}
	name := dataText(m["name"])
	if !forms.name.MatchString(name) {
		return id, continuumInvalid(path+"/name", "'%s' is not a %s package name.", name, id.ecosystem)
	}
	id.name = continuumName(id.ecosystem, name)
	if id.version != "" {
		var valid bool
		if id.order, valid = forms.exact(id.version); !valid {
			return id, continuumInvalid(path+"/version", "'%s' is not a %s package version.", id.version, id.ecosystem)
		}
	}
	ranged := dataText(m["versionRange"])
	if ranged == "" {
		return id, nil
	}
	if id.version != "" {
		return id, continuumInvalid(path, "version and versionRange are mutually exclusive.")
	}
	if forms.order == nil {
		return id, continuumInvalid(path+"/versionRange", "The simulator does not order %s versions. Use version, or omit both to match every version.", id.ecosystem)
	}
	for _, part := range strings.Split(ranged, ",") {
		b := continuumBound{}
		if match := continuumComparison.FindStringSubmatch(strings.TrimSpace(part)); match != nil {
			b.operator, b.version, b.order = match[1], match[2], forms.order(match[2])
		}
		if b.order == nil {
			return id, continuumInvalid(path+"/versionRange", "'%s' is not a valid %s package version range.", ranged, id.ecosystem)
		}
		id.bounds = append(id.bounds, b)
	}
	return id, nil
}

func (id continuumIdentity) covers(p continuumPackage) bool {
	if id.ecosystem != p.ecosystem || id.name != p.name {
		return false
	}
	// Two spellings of one version are the same version where the order is known.
	if id.version != "" && !(id.version == p.version || p.order != nil && slices.Equal(id.order, p.against(id.version))) {
		return false
	}
	return !slices.ContainsFunc(id.bounds, func(b continuumBound) bool {
		switch c := slices.Compare(p.against(b.version), b.order); b.operator {
		case "=":
			return c != 0
		case ">":
			return c <= 0
		case ">=":
			return c < 0
		case "<":
			return c >= 0
		default:
			return c > 0
		}
	})
}

// ContinuumPackages is the validated content of the operator's file.
type ContinuumPackages struct{ vulnerabilities []continuumVulnerability }

type continuumVulnerability struct {
	id, severity   string
	kev, malicious bool
	// record holds the members that GetVulnerability returns.
	record   map[string]any
	affected []continuumIdentity
}

// continuumVulnerabilityLimit keeps the evidence of one decision inside the
// official maximum of a list of vulnerability IDs.
const continuumVulnerabilityLimit = 1024

// LoadContinuumPackages reads and validates the operator's file. A file with
// any invalid content is refused whole: nothing is loaded from it.
func LoadContinuumPackages(name string) (*ContinuumPackages, error) {
	const what = "Continuum package file"
	document, err := readOperatorDocument(what, name)
	if err != nil {
		return nil, err
	}
	model, err := loadModel(continuumModel)
	if err != nil {
		return nil, err
	}
	items, ok := document["vulnerabilities"].([]any)
	if !ok || len(document) != 1 || len(items) > continuumVulnerabilityLimit {
		return nil, fmt.Errorf("%s must hold one list, vulnerabilities, of at most %d objects", what, continuumVulnerabilityLimit)
	}
	out, seen := &ContinuumPackages{}, map[string]bool{}
	for i, item := range items {
		at := fmt.Sprintf("%s: vulnerabilities[%d]", what, i)
		v, err := continuumRecord(model, at, item)
		if err != nil {
			return nil, err
		}
		if seen[v.id] {
			return nil, fmt.Errorf("%s: %s is listed twice", at, v.id)
		}
		seen[v.id] = true
		out.vulnerabilities = append(out.vulnerabilities, v)
	}
	return out, nil
}

func continuumRecord(model *Model, at string, item any) (continuumVulnerability, error) {
	v := continuumVulnerability{}
	members, ok := item.(map[string]any)
	if !ok {
		return v, fmt.Errorf("%s: expected an object", at)
	}
	if kev, sent := members["kev"]; sent {
		if v.kev, ok = kev.(bool); !ok {
			return v, fmt.Errorf("%s: kev must be true or false", at)
		}
	}
	if severity, sent := members["severity"]; sent {
		if _, err := (&decoder{model: model}).decode("InspectorSeverity", severity, at+".severity", 0); err != nil {
			return v, err
		}
		v.severity = severity.(string)
	}
	affected, ok := members["affected"].([]any)
	if !ok || len(affected) == 0 {
		return v, fmt.Errorf("%s: affected must be a list of at least one package", at)
	}
	for i, one := range affected {
		where := fmt.Sprintf("%s.affected[%d]", at, i)
		decoded, err := (&decoder{model: model}).decode("PackageIdentity", one, where, 0)
		if err != nil {
			return v, err
		}
		id, err := continuumIdentify(where, decoded)
		if err != nil {
			return v, fmt.Errorf("%s: %w", where, err)
		}
		v.affected = append(v.affected, id)
	}
	for _, own := range []string{"kev", "severity", "affected"} {
		delete(members, own)
	}
	// The rest is what GetVulnerability returns, so its shape decides.
	record, err := (&decoder{model: model}).decode("GetVulnerabilityResponse", members, at, 0)
	if err != nil {
		return v, err
	}
	v.record = record.(map[string]any)
	v.id = v.record["id"].(string)
	v.malicious, _ = v.record["malicious"].(bool)
	switch v.severity {
	case "":
	case "UNTRIAGED":
		v.record["severity"] = "UNKNOWN"
	default:
		v.record["severity"] = v.severity
	}
	return v, nil
}

// continuumFacts is what the operator's file says about one package version.
// Without a record nothing is known, and only PACKAGE_IDENTITY can match.
type continuumFacts struct {
	ids            []any
	severity       string
	kev, malicious bool
}

// continuumSeverities orders the ratings. Any rating is higher than UNTRIAGED,
// which is the severity only when no vulnerability has one.
var continuumSeverities = []string{"", "UNTRIAGED", "LOW", "MEDIUM", "HIGH", "CRITICAL"}

func (data *ContinuumPackages) about(p continuumPackage) continuumFacts {
	facts := continuumFacts{}
	if data == nil {
		return facts
	}
	for _, v := range data.vulnerabilities {
		if !slices.ContainsFunc(v.affected, func(id continuumIdentity) bool { return id.covers(p) }) {
			continue
		}
		facts.ids = append(facts.ids, v.id)
		facts.kev, facts.malicious = facts.kev || v.kev, facts.malicious || v.malicious
		if slices.Index(continuumSeverities, v.severity) > slices.Index(continuumSeverities, facts.severity) {
			facts.severity = v.severity
		}
	}
	return facts
}

// continuumValues is the documented table of the value that each signal and
// operator takes. A pair that it lacks is refused, MALICIOUS too: that signal
// is reserved for service-managed policies.
var continuumValues = map[[2]string]string{
	{"PACKAGE_IDENTITY", "MATCHES"}: "packageIdentity", {"KEV", "PRESENT"}: "",
	{"INSPECTOR_SEVERITY", "EQUALS"}: "severity", {"INSPECTOR_SEVERITY", "AT_LEAST"}: "severity",
	{"INSPECTOR_SEVERITY", "NOT_EQUALS"}: "severity", {"INSPECTOR_SEVERITY", "IN"}: "stringSet",
}

// continuumCondition checks one condition of a customer rule.
func continuumCondition(path string, value any) error {
	condition, _ := value.(map[string]any)
	signal, operator := dataText(condition["signal"]), dataText(condition["operator"])
	sent := ""
	holder, _ := condition["value"].(map[string]any)
	for member := range holder {
		sent = member
	}
	if want, known := continuumValues[[2]string{signal, operator}]; !known || want != sent {
		return continuumInvalid(path, "The signal %s, operator %s, and condition value variant are incompatible.", signal, operator)
	}
	switch sent {
	case "packageIdentity":
		_, err := continuumIdentify(path+"/value/packageIdentity", holder[sent])
		return err
	case "severity":
		if holder[sent] == "UNTRIAGED" && operator != "EQUALS" {
			return continuumInvalid(path+"/value/severity", "UNTRIAGED is not valid with the operator %s.", operator)
		}
	case "stringSet":
		seen := map[any]bool{}
		for _, one := range holder[sent].([]any) {
			if seen[one] || one == "" || !slices.Contains(continuumSeverities, one.(string)) {
				return continuumInvalid(path+"/value/stringSet", "The set must hold different values of LOW, MEDIUM, HIGH, CRITICAL and UNTRIAGED.")
			}
			seen[one] = true
		}
	}
	return nil
}

// meets reports whether a package has what a stored condition asks for.
func (facts continuumFacts) meets(p continuumPackage, value any) (bool, error) {
	condition, _ := value.(map[string]any)
	holder, _ := condition["value"].(map[string]any)
	switch dataText(condition["signal"]) {
	case "PACKAGE_IDENTITY":
		id, err := continuumIdentify("", holder["packageIdentity"])
		return err == nil && id.covers(p), err
	case "KEV":
		return facts.kev, nil
	case "MALICIOUS":
		return facts.malicious, nil
	}
	// A package without a rating never matches a rule about severity.
	if facts.severity == "" {
		return false, nil
	}
	switch wanted := dataText(holder["severity"]); dataText(condition["operator"]) {
	case "EQUALS":
		return facts.severity == wanted, nil
	case "NOT_EQUALS":
		return facts.severity != wanted, nil
	case "AT_LEAST":
		return slices.Index(continuumSeverities, facts.severity) >= slices.Index(continuumSeverities, wanted), nil
	default:
		return slices.Contains(spStrings(holder["stringSet"]), facts.severity), nil
	}
}

// continuumPolicy is a policy as a decision reads it. The baseline is one more
// policy: it has the one rule that customer policies cannot have.
type continuumPolicy struct {
	id, arn  string
	baseline bool
	document map[string]any
}

// continuumException is an active policy exception.
type continuumException struct {
	arn, policy string
	rules       []string
	identity    continuumIdentity
}

type continuumVerdict struct {
	mode, reason string
	evidence     []any
}

// continuumModes orders the enforcement modes by strength.
var continuumModes = []string{"NONE", "AUDIT", "ENFORCE"}

// continuumEvaluate decides about one package. Every rule is evaluated on its
// own; an exception takes only the rules it names out of the decision, and
// only for the packages it names. The evidence keeps a match that an exception
// suppressed, so that the record says why the package was allowed.
func continuumEvaluate(p continuumPackage, facts continuumFacts, policies []continuumPolicy, exceptions []continuumException) (continuumVerdict, error) {
	out := continuumVerdict{mode: "NONE", reason: "NO_DENY_MATCH"}
	suppressed := make([][]any, len(exceptions))
	for _, policy := range policies {
		rules, _ := policy.document["rules"].([]any)
		for _, item := range rules {
			rule, _ := item.(map[string]any)
			when, _ := rule["denyWhen"].(map[string]any)
			conditions, _ := when["allOf"].([]any)
			matched := len(conditions) > 0
			for _, condition := range conditions {
				met, err := facts.meets(p, condition)
				if err != nil {
					return out, err
				}
				matched = matched && met
			}
			if !matched {
				continue
			}
			ruleID, mode := dataText(rule["ruleId"]), dataText(rule["enforcementMode"])
			if policy.baseline {
				out.evidence = append(out.evidence, map[string]any{"mandatoryBaseline": map[string]any{"baselineArn": policy.arn, "vulnerabilityIds": facts.ids}})
			} else {
				out.evidence = append(out.evidence, map[string]any{"policyRuleMatch": map[string]any{"policyArn": policy.arn, "ruleId": ruleID, "enforcementMode": mode}})
			}
			lifted := false
			for i, exception := range exceptions {
				if exception.policy == policy.arn && slices.Contains(exception.rules, ruleID) && exception.identity.covers(p) {
					suppressed[i], lifted = append(suppressed[i], ruleID), true
				}
			}
			if lifted {
				continue
			}
			if slices.Index(continuumModes, mode) > slices.Index(continuumModes, out.mode) {
				out.mode = mode
			}
			if policy.baseline {
				out.reason = "MALICIOUS_PACKAGE"
			} else if out.reason == "NO_DENY_MATCH" {
				out.reason = "POLICY_RULE_MATCHED"
			}
		}
	}
	for i, exception := range exceptions {
		if len(suppressed[i]) > 0 {
			out.evidence = append(out.evidence, map[string]any{"policyException": map[string]any{"exceptionArn": exception.arn, "policyArn": exception.policy, "ruleIds": suppressed[i]}})
		}
	}
	return out, nil
}

// continuumInvalid is a ValidationException that names the field at fault.
func continuumInvalid(path, format string, args ...any) *fault {
	f := invalid(format, args...)
	f.fields = map[string]any{"fieldList": []any{map[string]any{"path": path, "message": f.message}}}
	f.message = "1 validation error detected. " + f.message
	return f
}
