package catalog

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// An upload is a catalog row of kind "upload" under its project. Its url is
// an address of this simulator that takes the file by HTTP PUT and gives it
// back by GET, as the presigned Amazon S3 URL of AWS does. The simulator
// checks the file while it answers the PUT, so an upload is INITIALIZED until
// then and SUCCEEDED or FAILED after it; PROCESSING is never reported.
const (
	// dfUploadPath is followed by {project ID}/{upload ID}.
	dfUploadPath = "/_devicefarm/uploads/"
	// "The URL expires after 24 hours" (Automating Device Farm).
	dfUploadLife = 24 * time.Hour

	// Simulator bounds; AWS documents 4 GB for an app.
	dfUploadBytes   = 8 << 20
	dfStoredBytes   = 64 << 20
	dfTestSpecBytes = 256 << 10

	dfUploadChecked = "Accepted by the checks of the simulator: only the names in the archive or the outline of the test spec were read. Nothing was installed, parsed further or run."
)

const deviceFarmUploadSchema = `CREATE TABLE IF NOT EXISTS aws_devicefarm_uploads(
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 body BLOB NOT NULL)`

// dfPart is an entry that a package must hold: the code "Troubleshooting
// Device Farm" gives for its absence, and the paths that satisfy it.
type dfPart struct {
	code  string
	paths []string
}

var (
	dfManifest  = []dfPart{{"AAPT_DUMP_XMLTREE_FAILED", []string{"AndroidManifest.xml"}}}
	dfJavaTests = []dfPart{
		{"DEPENDENCY_DIR_MISSING", []string{"dependency-jars/*"}},
		{"JAR_MISSING_IN_DEPENDENCY_DIR", []string{"dependency-jars/*.jar"}},
		{"TESTS_JAR_FILE_MISSING", []string{"*-tests.jar"}},
	}
)

// dfPackages lists, for each upload type and file extension the simulator
// accepts, what the archive must hold. APPIUM_WEB types share the entry of
// their APPIUM type, and test specs are not archives.
var dfPackages = map[string]map[string][]dfPart{
	"ANDROID_APP": {".apk": dfManifest},
	"IOS_APP": {".ipa": {
		{"PAYLOAD_DIR_MISSING", []string{"Payload/*"}},
		{"APP_DIR_MISSING", []string{"Payload/*.app/*"}},
		{"PLIST_FILE_MISSING", []string{"Payload/*.app/Info.plist"}},
	}},
	"EXTERNAL_DATA":                   {".zip": nil},
	"APPIUM_JAVA_JUNIT_TEST_PACKAGE":  {".zip": dfJavaTests},
	"APPIUM_JAVA_TESTNG_TEST_PACKAGE": {".zip": dfJavaTests},
	"APPIUM_PYTHON_TEST_PACKAGE": {".zip": {
		{"TEST_DIR_MISSING", []string{"tests/*"}},
		{"REQUIREMENTS_TXT_FILE_MISSING", []string{"requirements.txt"}},
	}},
	"APPIUM_NODE_TEST_PACKAGE":     {".zip": nil},
	"APPIUM_RUBY_TEST_PACKAGE":     {".zip": nil},
	"INSTRUMENTATION_TEST_PACKAGE": {".apk": dfManifest, ".zip": dfManifest},
	"XCTEST_TEST_PACKAGE": {".zip": {
		{"XCTEST_DIR_MISSING", []string{"*.xctest/*"}},
		{"PLIST_FILE_MISSING", []string{"*.xctest/Info.plist"}},
	}},
	"XCTEST_UI_TEST_PACKAGE": {
		".ipa": {
			{"PAYLOAD_DIR_MISSING", []string{"Payload/*"}},
			{"APP_DIR_MISSING", []string{"Payload/*.app/*"}},
			{"PLUGINS_DIR_MISSING", []string{"Payload/*.app/Plug[Ii]ns/*"}},
			{"XCTEST_DIR_MISSING_IN_PLUGINS_DIR", []string{"Payload/*.app/Plug[Ii]ns/*.xctest/*"}},
			{"PLIST_FILE_MISSING", []string{"Payload/*.app/Info.plist"}},
			{"PLIST_FILE_MISSING_IN_XCTEST_DIR", []string{"Payload/*.app/Plug[Ii]ns/*.xctest/Info.plist"}},
		},
		// The runner itself, or an .ipa file that holds it.
		".zip": {{"APP_DIR_MISSING", []string{"*.app/*", "*.ipa"}}},
	},
}

func dfIsTestSpec(uploadType string) bool { return strings.HasSuffix(uploadType, "_TEST_SPEC") }

// dfFormats returns the archive checks of an upload type by file extension.
func dfFormats(uploadType string) map[string][]dfPart {
	if dfIsTestSpec(uploadType) {
		return map[string][]dfPart{".yml": nil, ".yaml": nil}
	}
	return dfPackages[strings.Replace(uploadType, "APPIUM_WEB_", "APPIUM_", 1)]
}

// dfUploadRequest checks a CreateUpload request: the type must be one the API
// reference still lists, and the file name must fit it.
func dfUploadRequest(in map[string]any) error {
	name, uploadType := dataText(in["name"]), dataText(in["type"])
	if err := dfText("name", name, false); err != nil {
		return err
	}
	if strings.Contains(name, "/") {
		return dfArgument("name must not contain a forward slash.")
	}
	formats := dfFormats(uploadType)
	if formats == nil {
		return dfArgument("Uploads of type %s are not accepted.", uploadType)
	}
	extension := path.Ext(name)
	if _, ok := formats[extension]; !ok || name == extension {
		accepted := []string{}
		for format := range formats {
			accepted = append(accepted, format)
		}
		slices.Sort(accepted)
		return dfArgument("The file name of an upload of type %s must end with %s.", uploadType, strings.Join(accepted, " or "))
	}
	return nil
}

// dfTaggable keeps tags off uploads, which the tagging operations do not list.
func dfTaggable(in map[string]any) error {
	if parts := strings.SplitN(dataText(in["ResourceARN"]), ":", 6); len(parts) == 6 && strings.HasPrefix(parts[5], "upload:") {
		return dfArgument("An upload cannot be tagged.")
	}
	return nil
}

// dfNamed authorizes a request on every ARN it names at the given paths,
// whether or not the resource exists, and on * when it names none.
func dfNamed(paths ...string) func(*request) []string {
	return func(q *request) []string {
		var named []string
		for _, member := range paths {
			named = append(named, refValues(q.input, member)...)
		}
		if named == nil {
			return []string{"*"}
		}
		return named
	}
}

// dfProcess is the simulator's processing of a received file.
func dfProcess(uploadType, name string, body []byte) (status, message string) {
	if dfIsTestSpec(uploadType) {
		if err := dfTestSpec(body); err != nil {
			return "FAILED", "The file is not a test spec: " + err.Error()
		}
		return "SUCCEEDED", dfUploadChecked
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return "FAILED", uploadType + "_UNZIP_FAILED: the file does not open as a ZIP archive."
	}
	for _, part := range dfFormats(uploadType)[path.Ext(name)] {
		if !slices.ContainsFunc(part.paths, func(pattern string) bool { return dfHolds(archive, pattern) }) {
			return "FAILED", fmt.Sprintf("%s_%s: the archive holds no %s.", uploadType, part.code, strings.Join(part.paths, " or "))
		}
	}
	return "SUCCEEDED", dfUploadChecked
}

// dfHolds reports whether an entry, or a directory above it, has a path that
// matches the pattern.
func dfHolds(archive *zip.Reader, pattern string) bool {
	depth := strings.Count(pattern, "/") + 1
	return slices.ContainsFunc(archive.File, func(entry *zip.File) bool {
		segments := strings.SplitN(entry.Name, "/", depth+1)
		if len(segments) < depth {
			return false
		}
		held, _ := path.Match(pattern, strings.Join(segments[:depth], "/"))
		return held
	})
}

// dfTestSpec checks the outline "Test spec syntax" documents.
func dfTestSpec(body []byte) error {
	if len(body) > dfTestSpecBytes {
		return fmt.Errorf("the simulator reads at most %d bytes", dfTestSpecBytes)
	}
	var spec struct {
		Version string `yaml:"version"`
		Phases  map[string]struct {
			Commands []string `yaml:"commands"`
		} `yaml:"phases"`
		Artifacts []string `yaml:"artifacts"`
	}
	if err := yaml.Unmarshal(body, &spec); err != nil {
		return err
	}
	if spec.Version != "0.1" {
		return errors.New("version must be 0.1")
	}
	for phase := range spec.Phases {
		if !slices.Contains([]string{"install", "pre_test", "test", "post_test"}, phase) {
			return fmt.Errorf("%q is not a phase", phase)
		}
	}
	return nil
}

// dfUploadBinding is the Device Farm binding when r addresses an upload URL,
// and nil otherwise. A presigned URL is used without a signature or a target
// header, so this path is claimed here.
func (e *Engine) dfUploadBinding(r *http.Request) *binding {
	if !strings.HasPrefix(r.URL.Path, dfUploadPath) || r.Header.Get("X-Amz-Target") != "" {
		return nil
	}
	return e.byTarget["DeviceFarm_20150623"]
}

// serveDeviceFarmUpload serves an upload URL behind the local token
// perimeter. The URL carries no authority of its own: a PUT needs
// CreateUpload on the project and a GET needs GetUpload on the upload.
func (e *Engine) serveDeviceFarmUpload(w http.ResponseWriter, r *http.Request) bool {
	b := e.dfUploadBinding(r)
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	name := map[string]string{http.MethodPut: "CreateUpload", http.MethodGet: "GetUpload"}[r.Method]
	if name == "" {
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, b.model, "ArgumentException", http.StatusMethodNotAllowed, "Use PUT to send the file or GET to read it.")
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	project, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, dfUploadPath), "/")
	q := &request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], region: dfRegion, principal: principal, ctx: r.Context(), header: r.Header, w: w}
	arn := q.formatARN(b.spec.resource("upload"), id, id, &row{ID: project})
	q.input = map[string]any{"projectArn": q.formatARN(b.spec.resource("project"), project, project, nil)}
	if err := q.authorize(arn); err != nil {
		e.fail(w, b, q.op, err)
		return true
	}
	if r.Method == http.MethodPut {
		defer e.placeLargeBody(r)()
		body, err := readBody(w, r, dfUploadBytes)
		if err == nil {
			err = q.dfReceive(arn, body)
		}
		if err != nil {
			e.fail(w, b, q.op, err)
		}
		return true
	}
	body, err := q.dfFile(arn)
	if err != nil {
		e.fail(w, b, q.op, err)
		return true
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	_, _ = w.Write(body)
	return true
}

// dfFile reads the file an upload received.
func (q *request) dfFile(arn string) ([]byte, error) {
	if _, err := q.dfUpload(q.e.store.db, arn); err != nil {
		return nil, err
	}
	var body []byte
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT body FROM aws_devicefarm_uploads WHERE arn=?", arn).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", code: "NotFoundException", message: "This upload has not received its file."}
	}
	return body, err
}

// dfReceive stores the file of an upload with the result of its checks. The
// generation of the row read here guards the write, so one file wins.
func (q *request) dfReceive(arn string, body []byte) error {
	upload, err := q.dfUpload(q.e.store.db, arn)
	if err != nil {
		return err
	}
	if upload.Document["status"] != "INITIALIZED" {
		return dfArgument("This upload already received its file; create another upload.")
	}
	if !q.now().Before(gsTime(upload.Document, "created").Add(dfUploadLife)) {
		return &fault{kind: "denied", message: "The upload URL expired 24 hours after CreateUpload."}
	}
	upload.Document["status"], upload.Document["message"] = dfProcess(dataText(upload.Document["type"]), upload.Name, body)
	return q.commit(func(tx *sql.Tx) error {
		var held int
		if err := tx.QueryRow("SELECT coalesce(sum(length(body)),0) FROM aws_devicefarm_uploads").Scan(&held); err != nil {
			return err
		}
		if held+len(body) > dfStoredBytes {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The simulator keeps at most %d bytes of uploaded files.", dfStoredBytes)}
		}
		if err := updateRow(tx, upload); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_devicefarm_uploads(arn, body) VALUES(?,?)", arn, body))
	})
}
