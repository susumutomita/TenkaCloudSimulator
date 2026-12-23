package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

// The simulator has no vulnerability database. A scan compares the package
// versions a function's ZIP declares with the one file the operator names at
// start-up, and every finding names that file, its version and its SHA-256.

const (
	// Bounds of the simulator's scan of one function.
	inspectorPackageLimit = 1000
	inspectorVersionLimit = 128
	inspectorPathLimit    = 1024
)

// InspectorVulnerabilities is the validated content of the operator's file.
type InspectorVulnerabilities struct {
	vulnerabilities []inspectorVulnerability
	// evidence names the file in every finding; digest is its SHA-256.
	evidence, digest string
}

type inspectorVulnerability struct {
	id, source, sourceURL, severity, description string
	affected                                     []inspectorRange
}

// inspectorRange is the range of affected versions of one Python package:
// introduced (inclusive, or every earlier version) up to fixed (exclusive, or
// no fixed version is known).
type inspectorRange struct {
	name, fixed       string
	introduced, until []string
}

func (r inspectorRange) covers(order []string) bool {
	return slices.Compare(r.introduced, order) <= 0 && (r.fixed == "" || slices.Compare(order, r.until) < 0)
}

// operatorObject reads the members of one object of an operator's document. It
// keeps the first problem, and done also reports a member that nothing read.
type operatorObject struct {
	at      string
	members map[string]any
	err     error
}

func (o *operatorObject) fail(format string, args ...any) {
	if o.err == nil {
		o.err = fmt.Errorf(o.at+": "+format, args...)
	}
}

func (o *operatorObject) text(member string, limit int, required bool) string {
	value, present := o.members[member]
	delete(o.members, member)
	text, ok := value.(string)
	if present && (!ok || text == "" || len(text) > limit) || !present && required {
		o.fail("%s must be a string of 1 to %d bytes", member, limit)
	}
	return text
}

// each reads a required list of objects.
func (o *operatorObject) each(member string, read func(*operatorObject)) {
	items, ok := o.members[member].([]any)
	delete(o.members, member)
	if !ok {
		o.fail("%s must be a list", member)
	}
	for i, item := range items {
		child := &operatorObject{at: fmt.Sprintf("%s.%s[%d]", o.at, member, i)}
		if child.members, ok = item.(map[string]any); !ok {
			child.fail("expected an object")
		}
		read(child)
		if o.err == nil {
			o.err = child.done()
		}
	}
}

func (o *operatorObject) done() error {
	for member := range o.members {
		o.fail("the member %q is not part of the format (names are exact and case-sensitive)", member)
	}
	return o.err
}

// LoadInspectorVulnerabilities reads and validates the operator's file. A file
// with any invalid content is refused whole: nothing is loaded from it.
func LoadInspectorVulnerabilities(name string) (*InspectorVulnerabilities, error) {
	const what = "Inspector vulnerability file"
	data, err := readOperatorFile(what, name, operatorFileLimit)
	if err != nil {
		return nil, err
	}
	document, err := operatorDocument(what, data)
	if err != nil {
		return nil, err
	}
	model, err := loadModel("inspector2")
	if err != nil {
		return nil, err
	}
	out, seen := &InspectorVulnerabilities{digest: fmt.Sprintf("%x", sha256.Sum256(data))}, map[string]bool{}
	file := &operatorObject{at: what, members: document}
	out.evidence = fmt.Sprintf("Found by the simulator, which compared the function's package metadata with the operator's vulnerability file %s, version %s (SHA-256 %s). It is not a finding of the AWS vulnerability database.",
		filepath.Base(name), file.text("version", 64, true), out.digest)
	file.each("vulnerabilities", func(item *operatorObject) {
		v := inspectorVulnerability{id: item.text("id", 128, true), source: item.text("source", 128, true), sourceURL: item.text("sourceUrl", 1024, false),
			severity: item.text("severity", 16, false), description: item.text("description", 400, true)}
		if v.severity == "" {
			v.severity = "UNTRIAGED"
		}
		if severities := model.shape("Severity").Enum; !slices.Contains(severities, v.severity) {
			item.fail("severity must be one of %v", severities)
		}
		if seen[v.id] {
			item.fail("%s is listed twice", v.id)
		}
		seen[v.id] = true
		item.each("affected", func(affected *operatorObject) {
			name := affected.text("package", 128, true)
			if !pythonPackage.MatchString(name) {
				affected.fail("package %q must be the bare name of a Python package (PEP 508), without extras, versions or spaces", name)
			}
			r := inspectorRange{name: inspectorPackageName(name), fixed: affected.text("fixed", inspectorVersionLimit, false)}
			introduced := affected.text("introduced", inspectorVersionLimit, false)
			r.introduced, r.until = pythonVersion(introduced), pythonVersion(r.fixed)
			if introduced != "" && r.introduced == nil || r.fixed != "" && r.until == nil {
				affected.fail("introduced and fixed must be PEP 440 versions")
			}
			if r.fixed != "" && slices.Compare(r.introduced, r.until) >= 0 {
				affected.fail("introduced must be earlier than fixed")
			}
			v.affected = append(v.affected, r)
		})
		if len(v.affected) == 0 {
			item.fail("affected must name at least one package")
		}
		out.vulnerabilities = append(out.vulnerabilities, v)
	})
	if err := file.done(); err != nil {
		return nil, err
	}
	return out, nil
}

// inspectorPackageName is the PEP 503 normalized name of a Python package.
func inspectorPackageName(name string) string {
	return strings.ToLower(packageSeparators.ReplaceAllString(name, "-"))
}

var (
	packageSeparators = regexp.MustCompile(`[-_.]+`)
	// https://peps.python.org/pep-0508/#names
	pythonPackage = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	// https://peps.python.org/pep-0440/ appendix B, on lower-case text.
	pep440 = regexp.MustCompile(`^v?(?:([0-9]+)!)?([0-9]+(?:\.[0-9]+)*)(?:[-_.]?(a|b|c|rc|alpha|beta|pre|preview)[-_.]?([0-9]*))?` +
		`(?:-([0-9]+)|[-_.]?(post|rev|r)[-_.]?([0-9]*))?(?:[-_.]?(dev)[-_.]?([0-9]*))?(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?$`)
	pep440Pre = map[string]string{"alpha": "a", "beta": "b", "c": "rc", "pre": "rc", "preview": "rc"}
	// A requirement that names one exact version, with optional extras, hashes
	// and environment marker.
	pinnedRequirement = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*(?:\[[^\]]*\])?\s*={2,3}\s*([0-9A-Za-z][^\s;,*]*)\s*(?:;.*|--hash.*)?$`)
	requirementNote   = regexp.MustCompile(`(^|\s)#.*$`)
)

// pythonVersion returns a key that slices.Compare orders as PEP 440 orders the
// versions, or nil for text that is not a version. Within a key "" sorts before
// and "~" after every other element.
func pythonVersion(text string) []string {
	m := pep440.FindStringSubmatch(strings.ToLower(strings.TrimSpace(text)))
	if m == nil || len(text) > inspectorVersionLimit {
		return nil
	}
	number := func(digits string) string {
		digits = strings.TrimLeft(digits, "0")
		return fmt.Sprintf("%03d%s", len(digits), digits)
	}
	key := []string{number(m[1])}
	release := strings.Split(m[2], ".")
	for len(release) > 1 && strings.Trim(release[len(release)-1], "0") == "" {
		release = release[:len(release)-1]
	}
	for _, part := range release {
		key = append(key, number(part))
	}
	pre, post, dev := "~", "", "~"
	if m[5] != "" || m[6] != "" {
		post = number(m[5] + m[7])
	}
	if m[8] != "" {
		dev = number(m[9])
	}
	if letter := m[3]; letter != "" {
		if pep440Pre[letter] != "" {
			letter = pep440Pre[letter]
		}
		pre = letter + number(m[4])
	} else if post == "" && dev != "~" {
		pre = ""
	}
	key = append(key, "", pre, post, dev)
	if m[10] != "" {
		for _, part := range packageSeparators.Split(m[10], -1) {
			if strings.Trim(part, "0123456789") == "" {
				part = "n" + number(part)
			} else {
				part = "a" + part
			}
			key = append(key, part)
		}
	}
	return key
}

// inspectorPackage is one package version that a file of the ZIP declares.
type inspectorPackage struct {
	name, version, manager, file string
	order                        []string
}

// inspectorText returns the lines of a metadata file. It honors a byte-order
// mark as pip does: PowerShell writes requirements.txt as marked UTF-16. A NUL
// means that the text is binary, or in an encoding that no mark declares.
func inspectorText(data []byte) (string, error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	for mark, order := range map[string]binary.ByteOrder{"\xff\xfe": binary.LittleEndian, "\xfe\xff": binary.BigEndian} {
		if bytes.HasPrefix(data, []byte(mark)) && len(data)%2 == 0 {
			units := []uint16{}
			for i := 2; i < len(data); i += 2 {
				units = append(units, order.Uint16(data[i:]))
			}
			text = string(utf16.Decode(units))
			break
		}
	}
	if strings.Contains(text, "\x00") {
		return "", errors.New("the package metadata is not readable text")
	}
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), nil
}

// inspectorPackages reads the packages a function's ZIP declares: the Name and
// Version of each *.dist-info/METADATA, and the requirements of each
// requirements.txt that name one exact version.
func inspectorPackages(code []byte) ([]inspectorPackage, error) {
	archive, err := zip.NewReader(bytes.NewReader(code), int64(len(code)))
	if err != nil {
		return nil, err
	}
	var packages []inspectorPackage
	declare := func(p inspectorPackage) error {
		if p.order = pythonVersion(p.version); p.order == nil || !pythonPackage.MatchString(p.name) || len(p.file) > inspectorPathLimit || len(packages) == inspectorPackageLimit {
			return errors.New("the package metadata is unreadable or exceeds the simulator's bounds")
		}
		packages = append(packages, p)
		return nil
	}
	for _, file := range archive.File {
		installed := path.Base(file.Name) == "METADATA" && strings.HasSuffix(path.Dir(file.Name), ".dist-info")
		if !installed && path.Base(file.Name) != "requirements.txt" || file.FileInfo().IsDir() {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(reader, operatorFileLimit))
		_ = reader.Close()
		if err != nil {
			return nil, err
		}
		text, err := inspectorText(data)
		if err != nil {
			return nil, err
		}
		if installed {
			// Core metadata is a block of headers that the first empty line ends.
			headers, _, _ := strings.Cut(text, "\n\n")
			p := inspectorPackage{manager: "PYTHONPKG", file: file.Name}
			for _, line := range strings.Split(headers, "\n") {
				switch key, value, _ := strings.Cut(line, ":"); strings.ToLower(key) {
				case "name":
					p.name = strings.TrimSpace(value)
				case "version":
					p.version = strings.TrimSpace(value)
				}
			}
			if err := declare(p); err != nil {
				return nil, err
			}
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
			if m := pinnedRequirement.FindStringSubmatch(strings.TrimSpace(requirementNote.ReplaceAllString(line, ""))); m != nil {
				if err := declare(inspectorPackage{name: m[1], version: m[2], manager: "PIP", file: file.Name}); err != nil {
					return nil, err
				}
			}
		}
	}
	return packages, nil
}

// match returns one finding document for each vulnerability of the file that
// affects a declared package. The caller adds the function and the times.
func (data *InspectorVulnerabilities) match(packages []inspectorPackage) []map[string]any {
	declared := map[string][]int{}
	for i, p := range packages {
		name := inspectorPackageName(p.name)
		declared[name] = append(declared[name], i)
	}
	var found []map[string]any
	for _, v := range data.vulnerabilities {
		vulnerable, fixes := []any{}, 0
		reported := map[int]bool{}
		for _, r := range v.affected {
			for _, i := range declared[r.name] {
				p := packages[i]
				if reported[i] || !r.covers(p.order) {
					continue
				}
				reported[i] = true
				item := map[string]any{"name": p.name, "version": p.version, "epoch": int64(0), "packageManager": p.manager, "filePath": p.file}
				if r.fixed != "" {
					item["fixedInVersion"] = r.fixed
					fixes++
				}
				vulnerable = append(vulnerable, item)
			}
		}
		if len(vulnerable) == 0 {
			continue
		}
		fix, advice := "PARTIAL", "The operator's vulnerability file names a fixed version for some of the affected packages (fixedInVersion)."
		switch fixes {
		case 0:
			fix, advice = "NO", "The operator's vulnerability file names no fixed version."
		case len(vulnerable):
			fix, advice = "YES", "Update the affected packages to the versions that the operator's vulnerability file names as fixed (fixedInVersion)."
		}
		details := map[string]any{"vulnerabilityId": v.id, "source": v.source, "vulnerablePackages": vulnerable, "relatedVulnerabilities": []any{}, "referenceUrls": []any{}, "cvss": []any{}}
		if v.sourceURL != "" {
			details["sourceUrl"] = v.sourceURL
		}
		found = append(found, map[string]any{
			"type": "PACKAGE_VULNERABILITY", "severity": v.severity, "title": v.id + " - " + dataText(vulnerable[0].(map[string]any)["name"]),
			"description": v.description + " " + data.evidence, "fixAvailable": fix,
			"remediation": map[string]any{"recommendation": map[string]any{"text": advice}}, "packageVulnerabilityDetails": details,
		})
	}
	return found
}
