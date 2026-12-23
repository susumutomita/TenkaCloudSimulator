package provision

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const deploymentBase = `"SourceBucketNames":["src"],"SourceObjectKeys":["dir/site.zip"],"DestinationBucketName":"dst"`

func deploymentOf(t *testing.T, properties string) BucketDeployment {
	t.Helper()
	d, err := ParseBucketDeployment([]byte("{" + deploymentBase + properties + "}"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func site(t *testing.T, files ...string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for i := 0; i < len(files); i += 2 {
		file, err := writer.Create(files[i])
		if err == nil {
			_, err = file.Write([]byte(files[i+1]))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func texts(files map[string][]byte) map[string]string {
	result := map[string]string{}
	for name, content := range files {
		result[name] = string(content)
	}
	return result
}

func TestParseBucketDeployment(t *testing.T) {
	d := deploymentOf(t, "")
	if !bool(d.Extract && d.RetainOnDelete && d.Prune && d.OutputObjectKeys && d.WaitForDistributionInvalidation && !d.OutputObjectVersionIds) || !slices.Equal(d.DistributionPaths, []string{"/*"}) {
		t.Errorf("unexpected defaults: %+v", d)
	}
	d = deploymentOf(t, `,"Extract":"false","Prune":"false","RetainOnDelete":false,"OutputObjectVersionIds":"true","DestinationBucketKeyPrefix":"/web/app"`)
	if bool(d.Extract || d.Prune || d.RetainOnDelete || !d.OutputObjectVersionIds) {
		t.Errorf("unexpected values: %+v", d)
	}
	// The prefixes and paths that the function gives to S3 and CloudFront.
	for prefix, want := range map[string][2]string{"": {"", "/*"}, "/": {"", "/*"}, "a": {"a/", "/a/*"}, "a/": {"a/", "/a/*"}, "/web/app": {"/web/app/", "/web/app/*"}, "//web": {"//web/", "//web/*"}} {
		if d := deploymentOf(t, `,"DestinationBucketKeyPrefix":"`+prefix+`"`); d.Prefix() != want[0] || !slices.Equal(d.DistributionPaths, want[1:]) {
			t.Errorf("prefix %q became %q and %q", prefix, d.Prefix(), d.DistributionPaths)
		}
	}
	if d := deploymentOf(t, `,"DistributionPaths":["/a"]`); !slices.Equal(d.DistributionPaths, []string{"/a"}) {
		t.Errorf("paths %q", d.DistributionPaths)
	}
	if d := deploymentOf(t, `,"DistributionPaths":[]`); len(d.DistributionPaths) != 0 {
		t.Errorf("an empty list without a distribution became %q", d.DistributionPaths)
	}
	// Only a file name needs a key that does not end with a slash.
	for _, properties := range []string{`"a/b/"`, `"` + strings.Repeat("k", MaxKey) + `"`} {
		if _, err := ParseBucketDeployment([]byte(`{"SourceBucketNames":["a"],"DestinationBucketName":"d","SourceObjectKeys":[` + properties + `]}`)); err != nil {
			t.Errorf("%.20s: %v", properties, err)
		}
	}
	const unnamed = "SourceObjectKeys: a key that ends with a slash has no file name, which Extract and OutputObjectVersionIds need"
	source := func(key, more string) string {
		return `{"SourceBucketNames":["a","a"],"DestinationBucketName":"d","SourceObjectKeys":["b","` + key + `"]` + more + `}`
	}
	for properties, want := range map[string]string{
		`[`: "ResourceProperties: not an object",
		`{"SourceBucketNames":["a"],"SourceObjectKeys":["b"]}`:                                 "DestinationBucketName: missing",
		`{"DestinationBucketName":"d"}`:                                                        "SourceBucketNames: missing",
		`{"SourceBucketNames":["a","b"],"SourceObjectKeys":["b"],"DestinationBucketName":"d"}`: "SourceObjectKeys: each source needs one bucket and one key",
		`{` + deploymentBase + `,"SourceMarkers":[{},{}]}`:                                     "SourceMarkers: more markers than sources",
		`{` + deploymentBase + `,"Prune":"maybe"}`:                                             "Prune: the value has the wrong type",
		`{` + deploymentBase + `,"DistributionPaths":"/a"}`:                                    "DistributionPaths: the value has the wrong type",
		`{` + deploymentBase + `,"SourceMarkersConfig":[{"jsonEscape":"maybe"}]}`:              "SourceMarkersConfig: the value has the wrong type",
		`{` + deploymentBase + `,"DistributionId":"E1","DistributionPaths":[]}`:                "DistributionPaths: the list is empty, and an invalidation needs a path",
		`{` + deploymentBase + `,"DistributionId":"E1","DistributionPaths":null}`:              "DistributionPaths: the list is empty, and an invalidation needs a path",
		source("", ""): "SourceObjectKeys: a key is empty",
		source(strings.Repeat("k", MaxKey+1), ""):        "SourceObjectKeys: a key is longer than 1024 bytes",
		source("a/b/", `,"Extract":"false"`):             unnamed,
		source("a/b/", `,"OutputObjectVersionIds":true`): unnamed,
	} {
		if _, err := ParseBucketDeployment([]byte(properties)); err == nil || err.Error() != "BucketDeployment failed: "+want {
			t.Errorf("%s: %v", properties, err)
		}
	}
}

// The function takes "True" for true in Prune and for false in the others. This
// refuses more than that on purpose: only the text of a boolean counts.
func TestAFlagHasOneSpelling(t *testing.T) {
	for _, name := range []string{"Extract", "RetainOnDelete", "Prune", "OutputObjectKeys", "OutputObjectVersionIds", "WaitForDistributionInvalidation"} {
		for value, want := range map[string]bool{`true`: true, `"true"`: true, `false`: false, `"false"`: false} {
			if d := deploymentOf(t, `,"`+name+`":`+value); reflect.ValueOf(d).FieldByName(name).Bool() != want {
				t.Errorf("%s of %s is %v", name, value, !want)
			}
		}
		for _, value := range []string{`"True"`, `"TRUE"`, `"False"`, `" true"`, `""`, `1`, `null`, `["true"]`} {
			if _, err := ParseBucketDeployment([]byte(`{` + deploymentBase + `,"` + name + `":` + value + `}`)); err == nil || err.Error() != "BucketDeployment failed: "+name+": the value has the wrong type" {
				t.Errorf("%s of %s: %v", name, value, err)
			}
		}
	}
	if _, err := ParseBucketDeployment([]byte(`{` + deploymentBase + `,"SourceMarkersConfig":[{"jsonEscape":"True"}]}`)); err == nil {
		t.Error("accepted another spelling for the markers")
	}
}

// A rollback gets the properties that failed as the old ones.
func TestAnOldDestinationNeedsNoOtherProperty(t *testing.T) {
	for prefix, want := range map[string]string{"": "", "/": "/", "web": "web/", "/web/": "/web/"} {
		if old, err := ParseOldDestination([]byte(`{"DestinationBucketName":"d","DestinationBucketKeyPrefix":"` + prefix + `","Prune":"maybe"}`)); err != nil || old.DestinationBucketName != "d" || old.Prefix() != want {
			t.Errorf("%q: %q in %q, %v", prefix, old.Prefix(), old.DestinationBucketName, err)
		}
	}
	for _, properties := range []string{"", "null", `{"DestinationBucketKeyPrefix":"web"}`, `{"DestinationBucketName":["d"]}`} {
		if _, err := ParseOldDestination([]byte(properties)); err == nil {
			t.Errorf("accepted %q", properties)
		}
	}
}

func TestDeploymentFiles(t *testing.T) {
	d := deploymentOf(t, "")
	d.SourceObjectKeys = []string{"one.zip", "two.zip"}
	d.SourceMarkers = []map[string]any{{}, {"<<a>>": "A&B", "<<b>>": "x"}}
	files, err := d.Files(t.Context(), [][]byte{
		site(t, "index.html", "<<a>>", "dir/", "", "dir/a.js", "first", "../../up.txt", "up", "/abs//./x.txt", "abs"),
		site(t, "dir/a.js", "<<a>>\n<<b>><<a>>"),
	})
	want := map[string]string{"index.html": "<<a>>", "dir/a.js": "A&B\nxA&B", "up.txt": "up", "abs/x.txt": "abs"}
	if err != nil || !maps.Equal(texts(files), want) {
		t.Errorf("got %q, %v", texts(files), err)
	}
	d.Extract = false
	if files, err := d.Files(t.Context(), [][]byte{[]byte("one"), []byte("<<a>>")}); err != nil || !maps.Equal(texts(files), map[string]string{"one.zip": "one", "two.zip": "<<a>>"}) {
		t.Errorf("without extraction: %q, %v", texts(files), err)
	}
	d.Extract = true
	d.Exclude = []string{"dir/*"}
	if files, err := d.Files(t.Context(), [][]byte{site(t, "a", "", "dir/b", "")}); err != nil || !maps.Equal(texts(files), map[string]string{"a": ""}) {
		t.Errorf("excluded files: %q, %v", texts(files), err)
	}
	if _, err := d.Files(t.Context(), [][]byte{[]byte("text")}); err == nil {
		t.Error("accepted text as an archive")
	}
}

// The function reads the names in an archive with Python's zipfile, which
// decodes them in its own way. Any name that it can read as another one is
// refused, even the name of a folder or of a file that no upload has.
func TestAnArchiveNamesItsFilesExactly(t *testing.T) {
	extra := func(id byte, content string) []byte {
		return append([]byte{id, 0x70, byte(len(content)), 0}, content...)
	}
	for name, test := range map[string]struct {
		header zip.FileHeader
		want   string // or nothing for a refusal
	}{
		"ASCII":                          {zip.FileHeader{Name: "a~\\b.txt"}, "a~\\b.txt"},
		"marked as UTF-8":                {zip.FileHeader{Name: "é.txt"}, "é.txt"},
		"not marked":                     {zip.FileHeader{Name: "é.txt", NonUTF8: true}, ""},
		"not marked, a folder":           {zip.FileHeader{Name: "é/", NonUTF8: true}, ""},
		"another encoding":               {zip.FileHeader{Name: "\xe9.txt"}, ""},
		"marked, but another encoding":   {zip.FileHeader{Name: "\xe9.txt", Flags: 0x800}, ""},
		"a NUL":                          {zip.FileHeader{Name: "a\x00b.txt"}, ""},
		"an extra field":                 {zip.FileHeader{Name: "a", Extra: extra(0x76, "abcde")}, "a"},
		"another name":                   {zip.FileHeader{Name: "a", Extra: extra(0x75, "abcde")}, ""},
		"another name in a second field": {zip.FileHeader{Name: "a", Extra: append(extra(0x76, "abcde"), extra(0x75, "")...)}, ""},
		"an extra field that is cut off": {zip.FileHeader{Name: "a", Extra: extra(0x76, "abcde")[:8]}, ""},
	} {
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		if _, err := writer.CreateHeader(&test.header); err != nil {
			t.Fatal(name, err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(name, err)
		}
		files, err := deploymentOf(t, "").Files(t.Context(), [][]byte{archive.Bytes()})
		if names := slices.Collect(maps.Keys(files)); (err == nil) != (test.want != "") || err == nil && !slices.Equal(names, []string{test.want}) || err != nil && !strings.Contains(err.Error(), "has a name that is not ASCII") {
			t.Errorf("%s: %q, %v", name, names, err)
		}
	}
}

// endingContext ends when somebody has asked for its state often enough.
type endingContext struct {
	context.Context
	left, late int // questions before the end, and after it
}

func (c *endingContext) Err() error {
	if c.left--; c.left >= 0 {
		return nil
	}
	c.late++
	return context.Canceled
}

// The work on the files of a deployment is local, and it can take minutes.
func TestTheWorkOnFilesEndsWithItsContext(t *testing.T) {
	const many = 200
	folders, keys, markers := []string{}, []string{}, map[string]any{}
	objects, empty := []Object{}, []string{}
	for i := range many {
		id := strconv.Itoa(1000 + i)
		empty = append(empty, id, "")
		folders, keys, markers["<"+id+">"] = append(folders, id+"/", ""), append(keys, id), "x"
		objects = append(objects, Object{Key: id, Size: "1"})
	}
	marked := BucketDeployment{Extract: true, SourceObjectKeys: []string{"s.zip"}, SourceMarkers: []map[string]any{markers}}
	plain := BucketDeployment{DestinationBucketName: "d", Extract: true, SourceObjectKeys: []string{"s.zip"}, Prune: true}
	random := make([]byte, many<<14)
	for i := range random {
		random[i] = byte(rand.Uint32())
	}
	all := map[string]string{}
	for marker := range markers {
		all[marker] = "x"
	}
	extract := func(d BucketDeployment, sources ...[]byte) func(context.Context) error {
		return func(ctx context.Context) error { _, err := d.Files(ctx, sources); return err }
	}
	replace := func(text string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := replaceMarkers(ctx, []byte(text), all, 1<<30)
			return err
		}
	}
	stale := func(d BucketDeployment) func(context.Context) error {
		return func(ctx context.Context) error { _, err := d.Stale(ctx, objects, nil, BucketDeployment{}); return err }
	}
	filtered := BucketDeployment{DestinationBucketName: "d", Extract: true, Prune: true, SourceObjectKeys: []string{"s.zip"}, Exclude: []string{"x"}}
	for name, test := range map[string]struct {
		passes int // over the many items
		work   func(context.Context) error
	}{
		"the entries of an archive": {1, extract(plain, site(t, folders...))},
		"the content of an entry":   {1, extract(plain, site(t, "a", string(random)))},
		"the markers":               {2, func(ctx context.Context) error { _, err := marked.markers(ctx, 0); return err }},
		"markers that are missing":  {1, replace("text")},
		"markers that are there":    {2, replace("<1000><1001>")}, // Each marker is counted, and then compared with the others.
		"files without markers":     {2, extract(plain, site(t, empty...))},
		"files with a marker":       {3, extract(BucketDeployment{Extract: true, SourceObjectKeys: []string{"s.zip"}, SourceMarkers: []map[string]any{{"m": "x"}}}, site(t, empty...))},
		"the filter":                {3, extract(filtered, site(t, empty...))}, // Each file meets one pattern.
		"patterns without a file":   {1, extract(BucketDeployment{Exclude: keys})},
		"patterns for one file":     {3, extract(BucketDeployment{Extract: true, SourceObjectKeys: []string{"s.zip"}, Exclude: append([]string{"a"}, keys...), Include: keys[:many/2]}, site(t, "a", ""))},
		"the objects to be pruned":  {1, stale(plain)},
		"the filter for objects":    {2, stale(filtered)},
	} {
		work := test.work
		whole := &endingContext{Context: t.Context(), left: 1 << 30}
		if err := work(whole); err != nil {
			t.Fatal(name, err)
		}
		asked := 1<<30 - whole.left
		if asked < test.passes*many {
			t.Errorf("%s: the context was asked only %d times", name, asked)
		}
		for _, left := range []int{0, asked / 2, asked - 1} {
			ctx := &endingContext{Context: t.Context(), left: left}
			if err := work(ctx); err == nil || ctx.late > 3 {
				t.Errorf("%s: after %d of %d questions: %v, and %d more", name, left, asked, err, ctx.late)
			}
		}
	}
}

// The function writes each file to a file system first, even one that it does
// not upload. This refuses paths of more than 1024 bytes and folders of more than
// 251 bytes in a source with markers on purpose.
func TestAFileNeedsANameThatTheFunctionCanStore(t *testing.T) {
	part := func(size int) string { return strings.Repeat("n", size) }
	long := strings.Repeat(part(203)+"/", 5) // 1020 bytes
	for name, test := range map[string]struct{ plain, markers bool }{
		part(251):          {true, true},
		part(252):          {true, false},
		part(255):          {true, false},
		part(256):          {false, false},
		part(256) + "/":    {false, false},
		part(256) + "/a":   {false, false},
		"a/" + part(256):   {false, false},
		"a/" + part(255):   {true, false},
		"skip" + part(252): {false, false},
		long + "1234":      {true, true},
		long + "12345":     {false, false},
	} {
		for markers, want := range map[bool]bool{false: test.plain, true: test.markers} {
			d := BucketDeployment{Extract: true, SourceObjectKeys: []string{"s.zip"}, Exclude: []string{"skip*"}}
			if markers {
				d.SourceMarkers = []map[string]any{{"m": "x"}}
			}
			if _, err := d.Files(t.Context(), [][]byte{site(t, name, "")}); (err == nil) != want || err != nil && !strings.Contains(err.Error(), "name that is longer than 255 bytes") {
				t.Errorf("%.8s… of %d bytes, with markers %v: %v", name, len(name), markers, err)
			}
		}
		if strings.HasSuffix(name, "/") {
			continue
		}
		base := name[strings.LastIndex(name, "/")+1:]
		files, err := BucketDeployment{SourceObjectKeys: []string{name}}.Files(t.Context(), [][]byte{nil})
		if _, stored := files[base]; stored != (len(base) <= 255) || stored != (err == nil) {
			t.Errorf("the key %.8s… of %d bytes without extraction: %v", name, len(name), err)
		}
	}
}

// The function extracts all sources into one directory. The results are its own,
// except that it loses a file instead of failing in the cases marked as lost.
func TestSourcesShareOneDirectory(t *testing.T) {
	for name, test := range map[string]struct {
		sources        [][]string
		plain, markers string // the files, or nothing for a failure
	}{
		"a file, then a folder":               {[][]string{{"asset", "asset/index.html"}}, "", ""},
		"a folder, then a file":               {[][]string{{"asset/index.html", "asset"}}, "", ""},
		"an entry for a folder, then a file":  {[][]string{{"asset/", "asset"}}, "", ""},
		"a file, then an entry for a folder":  {[][]string{{"asset", "asset/"}}, "", ""},
		"a file, then a folder in the second": {[][]string{{"asset"}, {"asset/index.html"}}, "", ""},
		"a folder, then a file in the second": {[][]string{{"asset/index.html"}, {"asset"}}, "", ""},
		"a file, then a deeper folder":        {[][]string{{"a/b", "a/b/c/d"}}, "", ""},
		"an excluded conflict":                {[][]string{{"skip", "skip/a"}}, "", ""},
		"one file in two sources":             {[][]string{{"asset"}, {"asset"}}, "asset=1", "asset=1"},
		"one folder in two entries":           {[][]string{{"a/", "a/b", "a/", "a/c"}}, "a/b=0 a/c=0", "a/b=0 a/c=0"},
		"a file without a name":               {[][]string{{".."}}, "", ""},
		"a folder without a name":             {[][]string{{"../", "x"}}, "x=0", "x=0"},
		"an absolute path":                    {[][]string{{"/abs"}}, "abs=0", ""},
		"a path to the parent":                {[][]string{{"../up"}}, "up=0", ""},
		"a path through the parent":           {[][]string{{"a/x", "a/../b"}}, "a/b=0 a/x=0", ""},
		"a file that ends with a dot":         {[][]string{{"a/."}}, "a=0", ""},
		"a path with empty parts":             {[][]string{{"./x//y"}}, "x/y=0", "x/y=0"},
		"a, then a.new":                       {[][]string{{"a", "a.new"}}, "a=0 a.new=0", ""},
		"a.new, then a (lost)":                {[][]string{{"a.new", "a"}}, "a=0 a.new=0", ""},
		"a and the folder a.new":              {[][]string{{"a", "a.new/b"}}, "a=0 a.new/b=0", ""},
		"a.new in the first source (lost)":    {[][]string{{"a.new"}, {"a"}}, "a=1 a.new=0", ""},
		"a.new in the second source":          {[][]string{{"a"}, {"a.new"}}, "a=0 a.new=1", "a=0 a.new=1"},
	} {
		sources, keys := make([][]byte, len(test.sources)), make([]string, len(test.sources))
		markers := make([]map[string]any, len(test.sources))
		for i, names := range test.sources {
			var files []string
			for _, name := range names {
				content := strconv.Itoa(i)
				if strings.HasSuffix(name, "/") {
					content = ""
				}
				files = append(files, name, content)
			}
			sources[i], keys[i], markers[i] = site(t, files...), "s.zip", map[string]any{"m": "x"}
		}
		for _, with := range []struct {
			markers []map[string]any
			want    string
		}{{nil, test.plain}, {markers, test.markers}} {
			files, err := BucketDeployment{Extract: true, SourceObjectKeys: keys, SourceMarkers: with.markers, Exclude: []string{"skip*"}}.Files(t.Context(), sources)
			var got []string
			for _, name := range slices.Sorted(maps.Keys(files)) {
				got = append(got, name+"="+string(files[name]))
			}
			if strings.Join(got, " ") != with.want || (err != nil) != (with.want == "") {
				t.Errorf("%s with the markers %v: %q, %v", name, with.markers, got, err)
			}
		}
	}
	// The function reads the list of names, so it replaces twice.
	d := deploymentOf(t, `,"SourceMarkers":[{"M":"M!"}]`)
	if files, err := d.Files(t.Context(), [][]byte{site(t, "a", "1", "a", "M")}); err != nil || string(files["a"]) != "M!!" {
		t.Errorf("a file with two entries: %q, %v", files, err)
	}
}

func TestReplacedMarkersAreBounded(t *testing.T) {
	markers := map[string]string{"m": "1234", "n": ""}
	if content, err := replaceMarkers(t.Context(), []byte("mnm"), markers, 8); err != nil || string(content) != "12341234" {
		t.Errorf("%q %v", content, err)
	}
	if _, err := replaceMarkers(t.Context(), []byte("mnm"), markers, 7); err == nil {
		t.Error("the text grew beyond the limit")
	}
	// A file is replaced in parts of whole lines, and a line has a limit.
	line := strings.Repeat("x", maxPart-2) + "m\n"
	for text, want := range map[string]string{
		line + "m":             strings.Replace(line, "m", "1234", 1) + "1234",
		"m\n" + line[2:] + "m": "1234\n" + strings.Replace(line[2:], "m", "1234", 1) + "1234",
		"x" + line:             "",
		"m\n" + strings.Repeat("x", maxPart) + "m\nx": "",
	} {
		if want == "" {
			if _, err := replaceMarkers(t.Context(), []byte(text), markers, 1<<30); err == nil || !strings.Contains(err.Error(), "longer than 16 MiB") {
				t.Errorf("a long line in a text of %d bytes: %v", len(text), err)
			}
			continue
		}
		if content, err := replaceMarkers(t.Context(), []byte(text), markers, int64(len(want))); err != nil || string(content) != want {
			t.Errorf("a text of %d bytes became one of %d: %v", len(text), len(content), err)
		}
		if _, err := replaceMarkers(t.Context(), []byte(text), markers, int64(len(want))-1); err == nil {
			t.Errorf("a text of %d bytes grew beyond the limit", len(text))
		}
	}
	d := deploymentOf(t, "")
	if _, err := d.files(t.Context(), [][]byte{site(t, "a", "123", "b", "45")}, 5); err != nil {
		t.Error(err)
	}
	if _, err := d.files(t.Context(), [][]byte{site(t, "a", "123", "b", "45")}, 4); err == nil {
		t.Error("the files together exceed the limit")
	}
	for name, markers := range map[string]string{"an empty marker": `{"":"x"}`, "a part of another marker": `{"ab":"x","a":"y"}`, "a part of another value": `{"a":"xb","b":"y"}`, "an overlap": `{"ab":"X","bc":"Y"}`, "an overlap with itself": `{"aba":"X","m":"Y"}`, "a line break": `{"a\nb":"X"}`} {
		d = deploymentOf(t, `,"SourceMarkers":[`+markers+`]`)
		if _, err := d.Files(t.Context(), [][]byte{site(t, "a", "m")}); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	d = deploymentOf(t, `,"SourceMarkers":[{"<<1>>":"<<1>>!","<<10>>":"b"}],"SourceMarkersConfig":[{"jsonEscape":true}]`)
	if files, err := d.Files(t.Context(), [][]byte{site(t, "a", "<<1>><<10>>")}); err != nil || string(files["a"]) != "<<1>>!b" {
		t.Errorf("%q %v", files, err)
	}
	d = deploymentOf(t, `,"SourceMarkers":[{"m":12345678901234567890}],"SourceMarkersConfig":[{"jsonEscape":true}]`)
	if files, err := d.Files(t.Context(), [][]byte{site(t, "a", "m")}); err != nil || string(files["a"]) != "12345678901234567890" {
		t.Errorf("%q %v", files, err)
	}
}

// The function replaces the markers in the order in which it receives them.
func TestReplacedMarkersDependOnNoOrder(t *testing.T) {
	random := rand.New(rand.NewPCG(989, 1))
	word := func(least, most int) string {
		text := make([]byte, least+random.IntN(most-least+1))
		for i := range text {
			text[i] = "abc"[random.IntN(3)]
		}
		return string(text)
	}
	var orders func(done []byte, markers []string, values map[string]string, visit func([]byte))
	orders = func(done []byte, markers []string, values map[string]string, visit func([]byte)) {
		if len(markers) == 0 {
			visit(done)
		}
		for i, marker := range markers {
			orders(bytes.ReplaceAll(done, []byte(marker), []byte(values[marker])), slices.Concat(markers[:i], markers[i+1:]), values, visit)
		}
	}
	accepted, refused := 0, 0
	for range 200000 {
		d := BucketDeployment{SourceMarkers: []map[string]any{{word(1, 3): word(0, 3), word(1, 3): word(0, 3), word(1, 3): word(0, 3)}}}
		content := []byte(word(0, 9))
		markers, err := d.markers(t.Context(), 0)
		var got []byte
		if err == nil {
			got, err = replaceMarkers(t.Context(), content, markers, 1<<20)
		}
		if err != nil {
			refused++
			continue
		}
		accepted++
		orders(content, slices.Collect(maps.Keys(markers)), markers, func(want []byte) {
			if !bytes.Equal(got, want) {
				t.Fatalf("%q with %q: got %q, one order gives %q", content, markers, got, want)
			}
		})
	}
	if accepted < 1000 || refused < 1000 {
		t.Errorf("%d accepted, %d refused", accepted, refused)
	}
	for value, ok := range map[string]bool{"0": true, "": true, "<": false} {
		markers, err := BucketDeployment{SourceMarkers: []map[string]any{{"<<marker:0>>": value, "<<marker:1>>": "x"}}}.markers(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := replaceMarkers(t.Context(), []byte("<<marker:0>><marker:1>> <<marker:1>>"), markers, 1<<20); (err == nil) != ok {
			t.Errorf("value %q: %v", value, err)
		}
	}
}

func TestReadEntryIsBounded(t *testing.T) {
	archive := site(t, "a", "12345")
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	if content, err := readEntry(reader.File[0], 5); err != nil || string(content) != "12345" {
		t.Errorf("%q %v", content, err)
	}
	if _, err := readEntry(reader.File[0], 4); err == nil {
		t.Error("read more than the limit")
	}
}

func TestMarkerEncodings(t *testing.T) {
	for _, test := range []struct{ config, value, want string }{
		{`{}`, `"a\"<b>"`, `a"<b>`},
		{`{}`, `["a"]`, ""},
		{`{"jsonEscape":"true"}`, `"a\"<b>"`, `a\"<b>`},
		{`{"jsonEscape":true}`, `["a"]`, `["a"]`},
		{`{"jsonEscape":true}`, `"\u65e5\u007f<\ud83d\ude00/"`, `\u65e5\u007f<\ud83d\ude00/`},
		{`{"jsonEscape":true}`, `"\\\n\r\t\f\b\u0001"`, `\\\n\r\t\f\b\u0001`},
		{`{"jsonEscape":true}`, `{"b":[1,{"c":null}],"a":true}`, ""}, // The prepared template has another order.
		{`{"jsonEscape":true}`, `[{"b":[1,{"c":null}]},{"\u65e5":{}}]`, `[{"b": [1, {"c": null}]}, {"\u65e5": {}}]`},
		{`{"jsonEscape":true}`, `[{"b":{"c":1,"d":2}}]`, ""},
		{`{"jsonEscape":true}`, `[-0,-0.0,-0e0,-1]`, `[0, -0.0, -0.0, -1]`},
		{`{"jsonEscape":true}`, `[12345678901234567890,1.0,1.50,1e2,1e16,0.00001,-2.5e-7,0.0]`, `[12345678901234567890, 1.0, 1.5, 100.0, 1e+16, 1e-05, -2.5e-07, 0.0]`},
		{`{"jsonEscape":true}`, `1e999`, ""},
		{`{"jsonEscape":true,"markerEncodings":{"m":"LITERAL"}}`, `"a\"b"`, `a"b`},
		{`{"markerEncodings":{"m":"JSON_VALUE"}}`, `"a\"b"`, `"a\"b"`},
		{`{"markerEncodings":{"m":"YAML_STRING"}}`, `"plain-1.x"`, `plain-1.x`},
		{`{"markerEncodings":{"m":"YAML_STRING"}}`, `"a: b"`, `"a: b"`},
		{`{"markerEncodings":{"m":"YAML_STRING"}}`, `"Yes"`, `"Yes"`},
		{`{"markerEncodings":{"m":"YAML_STRING"}}`, `1`, ""},
		{`{"markerEncodings":{"m":"OTHER"}}`, `"a"`, ""},
		{`{"markerEncodings":{"m":""}}`, `"a"`, ""},
	} {
		var config markersConfig
		var value any
		decoder := json.NewDecoder(strings.NewReader(test.value))
		decoder.UseNumber()
		if json.Unmarshal([]byte(test.config), &config) != nil || decoder.Decode(&value) != nil {
			t.Fatal(test)
		}
		if got, err := config.encode("m", value); got != test.want || (err != nil) != (test.want == "") {
			t.Errorf("%s of %s: %q, %v", test.config, test.value, got, err)
		}
	}
	d := deploymentOf(t, `,"SourceMarkers":[{"m":["a"]}]`)
	if _, err := d.Files(t.Context(), [][]byte{site(t, "a", "m")}); err == nil {
		t.Error("accepted a list as literal text")
	}
	d = deploymentOf(t, `,"SourceMarkers":[{"m":["a"]}],"SourceMarkersConfig":[{"jsonEscape":"true"}]`)
	if files, err := d.Files(t.Context(), [][]byte{site(t, "a", "m")}); err != nil || string(files["a"]) != `["a"]` {
		t.Errorf("%q %v", files, err)
	}
}

func TestFilterFollowsTheLastMatch(t *testing.T) {
	names := []string{"index.html", "assets/a.js", "assets/deep/b.css", "a[1].txt", "日本.txt", "a^b"}
	for _, test := range []struct {
		exclude, include []string
		want             []string
	}{
		{nil, nil, names},
		{[]string{"*"}, nil, nil},
		{[]string{"*"}, []string{"assets/*"}, []string{"assets/a.js", "assets/deep/b.css"}},
		{[]string{"assets/*"}, nil, []string{"index.html", "a[1].txt", "日本.txt", "a^b"}},
		{[]string{"*"}, []string{"日?.txt", "*.htm?"}, []string{"index.html", "日本.txt"}},
		{[]string{"*"}, []string{"a[[]1].txt", "a[!x]b"}, []string{"a[1].txt", "a^b"}},
		{[]string{"*"}, []string{"a[^]b", "[a"}, []string{"a^b"}},
		{[]string{"*"}, []string{"a[]^]b", "assets/[a-c].js"}, []string{"assets/a.js", "a^b"}},
	} {
		selected, err := BucketDeployment{Exclude: test.exclude, Include: test.include}.filter(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			wanted, err := selected(name)
			if err != nil {
				t.Fatal(err)
			}
			return !wanted
		})
		if !slices.Equal(got, test.want) {
			t.Errorf("exclude %q include %q: %q", test.exclude, test.include, got)
		}
	}
	// The command compares /* with each path of the folder that it copies from, and
	// not with one of the destination. This also refuses patterns like /web/a, which
	// match nothing in both places, and prefixes like v? on purpose.
	refused := []BucketDeployment{{Exclude: []string{"/*"}}, {Exclude: []string{"a", "/web/a"}}, {Include: []string{"/*"}}}
	for _, prefix := range []string{"v[1]", "v*", "v?", "v["} {
		refused = append(refused, BucketDeployment{DestinationBucketKeyPrefix: prefix, Exclude: []string{"a"}}, BucketDeployment{DestinationBucketKeyPrefix: prefix, Include: []string{"a"}})
		if _, err := (BucketDeployment{DestinationBucketKeyPrefix: prefix}).Files(t.Context(), nil); err != nil {
			t.Errorf("the prefix %q without a pattern: %v", prefix, err)
		}
	}
	for _, d := range append(refused, BucketDeployment{Exclude: []string{"[z-a]"}}, BucketDeployment{Include: []string{"[z-a]"}}) {
		if _, err := d.Files(t.Context(), nil); err == nil {
			t.Errorf("%+v: accepted", d)
		}
		if _, err := d.Stale(t.Context(), nil, nil, BucketDeployment{}); err == nil {
			t.Errorf("%+v: accepted", d)
		}
	}
}

func TestStale(t *testing.T) {
	d := deploymentOf(t, `,"DestinationBucketKeyPrefix":"web","Exclude":["keep/*"]`)
	var objects []Object
	for _, object := range []string{"web/ 1", "web/index.html 1", "web/old.js 0", "web/keep/a 1", "web/keep/ 1", "web/folder/ 0", "web/data/ 1", "website/x 1", "other 1"} {
		key, size, _ := strings.Cut(object, " ")
		objects = append(objects, Object{Key: key, Size: size})
	}
	files := map[string][]byte{"index.html": nil}
	for old, want := range map[[2]string][]string{
		{}:                  {"web/", "web/old.js", "web/data/"},
		{"dst", "web/data"}: {"web/", "web/old.js"},
		{"dst", ""}:         nil,
		{"other", ""}:       {"web/", "web/old.js", "web/data/"},
	} {
		got, err := d.Stale(t.Context(), objects, files, BucketDeployment{DestinationBucketName: old[0], DestinationBucketKeyPrefix: old[1]})
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("the old place %v: %v %v", old, got, err)
		}
	}
	for _, size := range []string{"", "-1", "+1", " 0", "x"} {
		if got, err := d.Stale(t.Context(), []Object{{Key: "web/folder/", Size: size}}, nil, BucketDeployment{}); err == nil {
			t.Errorf("the size %q: %v", size, got)
		}
	}
	d.Prune = false
	if got, err := d.Stale(t.Context(), objects, nil, BucketDeployment{}); got != nil || err != nil {
		t.Errorf("%v %v", got, err)
	}
}

func TestDeploymentHeaders(t *testing.T) {
	d := deploymentOf(t, `,"SystemMetadata":{"Cache-Control":"no-cache","acl":"private"},"UserMetadata":{"team":"web"}`)
	headers, err := d.Headers("a/index.html")
	if err != nil || !reflect.DeepEqual(map[string][]string(headers), map[string][]string{"Content-Type": {"text/html"}, "Cache-Control": {"no-cache"}, "X-Amz-Acl": {"private"}, "X-Amz-Meta-Team": {"web"}}) {
		t.Errorf("%v %v", headers, err)
	}
	d.SystemMetadata = map[string]string{"content-type": "text/x"}
	if headers, err := d.Headers("index.html"); err != nil || headers.Get("Content-Type") != "text/x" {
		t.Errorf("%v %v", headers, err)
	}
	d.SystemMetadata = map[string]string{"acl": "", "ACL": "public-read"}
	if headers, err := d.Headers(""); err == nil {
		t.Errorf("one of two spellings was chosen: %v", headers)
	}
	d.SystemMetadata, d.UserMetadata = nil, map[string]string{"team": "web", "Team": "app"}
	if headers, err := d.Headers(""); err == nil {
		t.Errorf("one of two spellings was chosen: %v", headers)
	}
	for name, wrong := range map[string][2]map[string]string{
		"a space at the start": {nil, {"a": " b"}}, "a space at the end": {{"cache-control": "no-cache "}, nil}, "only a space": {nil, {"a": " "}}, "a tab": {nil, {"a": "b\tc"}},
		"another form of a time": {{"expires": "2099-01-01T00:00:00Z"}, nil}, "another day of the week": {{"Expires": "Mon, 01 Jan 2099 00:00:00 GMT"}, nil}, "no time": {{"expires": ""}, nil},
		"a space in a name": {nil, {"bad key": "v"}}, "a colon in a name": {nil, {"a:b": "v"}}, "a name of another alphabet": {nil, {"é": "v"}}, "no name": {nil, {"": "v"}},
		"a line break": {nil, {"a": "b\r\nc: d"}}, "a control character": {nil, {"a": "\x00"}}, "a line break at the end": {{"cache-control": "no-cache\n"}, nil}, "another alphabet": {{"content-disposition": "é"}, nil},
	} {
		d.SystemMetadata, d.UserMetadata = wrong[0], wrong[1]
		if headers, err := d.Headers(""); err == nil {
			t.Errorf("%s: %q", name, headers)
		}
	}
	d.SystemMetadata, d.UserMetadata = map[string]string{"cache-control": "", "expires": "Thu, 01 Jan 2099 00:00:00 GMT"}, map[string]string{"a_b.c-1": "x  y ~", "one": "x"}
	if headers, err := d.Headers(""); err != nil || headers.Get("X-Amz-Meta-A_b.c-1") != "x  y ~" || headers.Get("X-Amz-Meta-One") != "x" || headers.Get("Expires") != "Thu, 01 Jan 2099 00:00:00 GMT" {
		t.Errorf("%q %v", headers, err)
	}
	d.UserMetadata, d.SystemMetadata = nil, map[string]string{"grants": "all"}
	if _, err := d.Headers("index.html"); err == nil || err.Error() != "BucketDeployment failed: SystemMetadata: unsupported key" {
		t.Errorf("unsupported metadata: %v", err)
	}
}

// The table is the one of CPython 3.13.9. Python 3.12 knows no .webp and .rtf,
// and Python 3.14 has other types for .wav, .avi and .woff2.
func TestContentTypeFollowsPython(t *testing.T) {
	for name, want := range map[string]string{
		"a.js": "text/javascript", "a.CSS": "text/css", "d.ir/file": "", ".html": "", "..html": "", "a.svgz": "image/svg+xml", "a.tgz": "application/x-tar",
		"a.js.gz": "text/javascript", "a.gz": "", ".gz": "", "a.woff2": "", "a.SVGZ": "image/svg+xml", "a.Tgz": "application/x-tar", "a.js.GZ": "", "a.js.Z": "text/javascript", "a.unknown": "", "a.": "", "a.map": "",
		"a.webp": "image/webp", "a.rtf": "text/rtf", "a.wav": "audio/x-wav", "a.avi": "video/x-msvideo",
	} {
		if got := contentType("x/" + name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}
