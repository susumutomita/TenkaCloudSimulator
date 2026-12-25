package functions

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// An app has two hosts: its own, and that of its deployment service.
const (
	siteDomain = ".azurewebsites.net"
	scmDomain  = ".scm.azurewebsites.net"
)

const (
	maxBody    = 64 << 10
	maxHeaders = 32 << 10
	maxURL     = 8 << 10
)

// reply is a response that is ready to be sent.
type reply struct {
	status int
	media  string
	body   []byte
	header map[string]string
}

func inJSON(status int, value any) *reply {
	return &reply{status: status, media: "application/json; charset=utf-8", body: []byte(encode(value))}
}

func inText(status int, text string) *reply {
	return &reply{status: status, media: "text/plain; charset=utf-8", body: []byte(text)}
}

// ServeHTTP serves "/<app>.azurewebsites.net/..." and
// "/<app>.scm.azurewebsites.net/...".
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	// What a function returns is shown under the origin of the simulator. It
	// never runs there with the authority of that origin.
	header.Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), maxAnswer)
	defer cancel()
	out, err := e.serve(r.WithContext(ctx))
	if err != nil {
		var known *failure
		if errors.Is(err, dataplane.ErrTooLarge) {
			known = &failure{413, "The body of the request is larger than the limit of the simulator."}
		} else if !errors.As(err, &known) {
			// The text of another error can name a file or a row of the host.
			known = &failure{500, "The simulator could not finish the request."}
		}
		out = inText(known.status, known.message+"\n")
	}
	for name, value := range out.header {
		header.Set(name, value)
	}
	if out.media != "" {
		header.Set("Content-Type", out.media)
	}
	w.WriteHeader(out.status)
	if r.Method != http.MethodHead && out.status != http.StatusNoContent && out.status != http.StatusNotModified {
		_, _ = w.Write(out.body)
	}
}

func (e *Engine) serve(r *http.Request) (*reply, error) {
	switch e.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, &failure{401, "An authenticated simulator session is required."}
	case http.StatusForbidden:
		return nil, &failure{403, "Only the configured local Azure owner may use function apps."}
	}
	if len(r.URL.EscapedPath())+len(r.URL.RawQuery) > maxURL {
		return nil, &failure{414, "The path and the query are larger than the limit of the simulator, 8 KiB."}
	}
	words := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i, word := range words {
		plain, err := url.PathUnescape(word)
		if err != nil {
			return nil, &failure{400, "The path of the request cannot be read."}
		}
		words[i] = plain
	}
	host := strings.ToLower(words[0])
	if name, found := strings.CutSuffix(host, scmDomain); found {
		return e.deploymentService(r, name, words[1:])
	}
	name, found := strings.CutSuffix(host, siteDomain)
	if !found {
		return nil, &failure{404, "An address starts with the host of the app: <app>" + siteDomain + " or <app>" + scmDomain + "."}
	}
	return e.site(r, name, words[1:])
}

// address is the path of an HTTP function below the host of the app.
func (a *app) address(f *function) string {
	path := strings.Trim(member(f.trigger(), "route"), "/")
	if path == "" {
		path = f.Name
	}
	if a.hostFile.Prefix != "" {
		path = a.hostFile.Prefix + "/" + path
	}
	return path
}

// find chooses the HTTP function for a path.
func (a *app) find(method string, words []string) (*function, map[string]string) {
	if a.hostFile.Prefix != "" {
		for _, word := range strings.Split(a.hostFile.Prefix, "/") {
			if len(words) == 0 || !strings.EqualFold(words[0], word) {
				return nil, nil
			}
			words = words[1:]
		}
	}
	if n := len(words); n > 1 && words[n-1] == "" {
		words = words[:n-1] // A slash at the end changes nothing.
	}
	var best *function
	var bestRoute route
	var bestValues map[string]string
	for _, f := range a.functions {
		if f.kind() != "httpTrigger" || !f.takes(method) || a.disabled(f) {
			continue
		}
		t, err := f.route()
		if err != nil {
			continue // check refused such a function before it was stored.
		}
		if values, ok := t.match(words); ok && (best == nil || t.before(bestRoute) < 0) {
			best, bestRoute, bestValues = f, t, values
		}
	}
	return best, bestValues
}

// returned are the headers that a function may set. Cookies, caching and the
// security policy stay with the simulator.
var returned = []string{"Content-Type", "Content-Language", "Content-Disposition", "Etag", "Last-Modified", "Vary", "Retry-After"}

// withheld are request headers that the code does not get: the credentials of
// the simulator and those of the connection.
func withheld(name string) bool {
	return strings.HasPrefix(name, "x-simulator-") || strings.HasPrefix(name, "x-tenkacloud-") || strings.HasPrefix(name, "proxy-") ||
		slices.Contains([]string{"authorization", "cookie", "connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade", "x-amz-security-token", "x-functions-key"}, name)
}

// site serves the functions of an app.
func (e *Engine) site(r *http.Request, name string, words []string) (*reply, error) {
	a, err := e.ready(r.Context(), name)
	switch {
	case err != nil:
		return nil, err
	case a.stopped:
		return nil, &failure{403, "This web app is stopped."}
	case a.private:
		return nil, &failure{403, "Public network access to this app is disabled, and there is no private endpoint."}
	case len(words) > 0 && (strings.EqualFold(words[0], "admin") || strings.EqualFold(words[0], "runtime")):
		return nil, &failure{501, "The admin and runtime addresses need a host key. The simulator makes no keys."}
	case a.problem != "":
		return nil, &failure{503, "The host of the app cannot start. " + a.problem}
	}
	f, values := a.find(r.Method, words)
	if f == nil && r.Method == http.MethodGet && strings.Join(words, "") == "" {
		return inText(200, "Your function app is up and running in the simulator.\n"), nil
	}
	if f == nil {
		return nil, &failure{404, "The app has no enabled HTTP function for this path and method."}
	}
	body, err := dataplane.Body(r, maxBody)
	if err != nil {
		return nil, err
	}
	headers, size := [][2]string{}, 0
	for name, list := range r.Header {
		if withheld(strings.ToLower(name)) {
			continue
		}
		value := strings.Join(list, ", ")
		if size += len(name) + len(value); size > maxHeaders {
			return nil, &failure{431, "The headers are larger than the limit of the simulator, 32 KiB."}
		}
		headers = append(headers, [2]string{name, value})
	}
	slices.SortFunc(headers, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, &failure{400, "The query of the request cannot be read."}
	}
	parameters := map[string]string{}
	for name, list := range query {
		parameters[name] = strings.Join(list, ",")
	}
	address := "https://" + a.host() + siteDomain + (&url.URL{Path: "/" + strings.Join(words, "/"), RawQuery: r.URL.RawQuery}).String()
	given, err := e.call(r.Context(), a, f, map[string]any{"method": r.Method, "url": address, "headers": headers, "params": parameters, "route": values,
		"body": base64.StdEncoding.EncodeToString(body)}, "This function was programmatically called via the host APIs.", false)
	if err != nil {
		return nil, err
	}
	out := &reply{status: 500, header: map[string]string{"X-Simulator-Invocation-Id": given.id}}
	switch {
	case given.late:
		// Azure ends the connection of such a call. A status says more.
		out.status = http.StatusGatewayTimeout
	case given.Failed != "":
	case given.Response == nil:
		out.status = http.StatusNoContent
	case given.Response.Status >= 200 && given.Response.Status <= 599:
		out.status, out.body = given.Response.Status, given.Response.Body
		for _, field := range given.Response.Headers {
			if name := http.CanonicalHeaderKey(field[0]); slices.Contains(returned, name) && !strings.ContainsAny(field[1], "\r\n\x00") {
				out.header[name] = field[1]
			}
		}
	}
	return out, nil
}

// deploymentService serves the part of Kudu that deploys a ZIP file and reads
// the logs.
func (e *Engine) deploymentService(r *http.Request, name string, words []string) (*reply, error) {
	path := strings.ToLower(strings.Trim(strings.Join(words, "/"), "/"))
	if path == "api/zipdeploy" {
		if r.Method != http.MethodPost {
			return nil, &failure{405, "A ZIP file is deployed with POST."}
		}
		return e.zipDeploy(r, name)
	}
	list, one := "", ""
	switch {
	case path == "api/deployments" || strings.HasPrefix(path, "api/deployments/"):
		list, one = "deployments", strings.Trim(strings.TrimPrefix(path, "api/deployments"), "/")
	case path+"/" == logRoot || strings.HasPrefix(path, logRoot):
		list, one = "logs", strings.Trim(strings.TrimPrefix(path+"/", logRoot), "/")
	default:
		return nil, &failure{501, "The simulator has the deployment of a ZIP file at /api/zipdeploy, the list /api/deployments and the logs below /" + logRoot + " only."}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil, &failure{405, "Only GET is possible here."}
	}
	var out *reply
	err := e.within(r.Context(), func(tx *sql.Tx) error {
		a, err := e.open(tx, name)
		if err != nil {
			return err
		}
		if list == "logs" {
			out, err = a.logs(tx, strings.Split(one, "/"))
		} else {
			out, err = a.deployed(tx, one)
		}
		return err
	})
	return out, err
}

// open reads an app for its deployment service, which also works while the app
// is stopped.
func (e *Engine) open(tx *sql.Tx, name string) (*app, error) {
	key, document, err := e.cfg.Resource(tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoApp
	}
	if err != nil {
		return nil, err
	}
	a, err := load(tx, key, document)
	if err == nil && a.private {
		err = &failure{403, "Public network access to this app is disabled, and there is no private endpoint."}
	}
	return a, err
}

var errNoApp = &failure{404, "There is no such function app. Create it through Azure Resource Manager as " + ResourceType + "."}

// shown is a deployment as Kudu shows it.
func (a *app) shown(d deployment) map[string]any {
	address := "https://" + a.host() + scmDomain + "/api/deployments/" + d.ID
	out := d.properties()
	for name, value := range map[string]any{"id": d.ID, "status_text": "", "progress": "", "received_time": out["start_time"], "last_success_end_time": out["end_time"],
		"complete": true, "is_temp": false, "is_readonly": true, "url": address, "log_url": address + "/log", "site_name": a.host()} {
		out[name] = value
	}
	return out
}

func (a *app) deployed(tx *sql.Tx, id string) (*reply, error) {
	found, err := deployments(tx, a.key)
	if err != nil {
		return nil, err
	}
	list := []any{}
	for i, d := range found {
		if id == d.ID || id == "latest" && i == 0 {
			return inJSON(200, a.shown(d)), nil
		}
		list = append(list, a.shown(d))
	}
	if id != "" {
		return nil, &failure{404, "Deployment '" + cut(id) + "' was not found."}
	}
	return inJSON(200, list), nil
}

// zipDeploy takes a package. It is loaded once before it replaces the code, so
// that a package with a fault changes nothing.
func (e *Engine) zipDeploy(r *http.Request, name string) (*reply, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, &failure{400, "The query of the request cannot be read."}
	}
	async := false
	for name, values := range query {
		value := strings.ToLower(values[0])
		if !strings.EqualFold(name, "isAsync") || len(values) != 1 || value != "true" && value != "false" {
			return nil, &failure{400, "The simulator has the query parameter isAsync with true or false only. It never builds a package remotely."}
		}
		async = value == "true"
	}
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/") {
		return nil, &failure{415, "The body of the request must be the ZIP file itself."}
	}
	d := deployment{ID: arm.NewID(), Started: e.now().UnixMilli(), Active: true}
	var a *app
	if err := e.within(r.Context(), func(tx *sql.Tx) error { a, err = e.open(tx, name); return err }); err != nil {
		return nil, err
	}
	select {
	case e.deploying <- struct{}{}:
		defer func() { <-e.deploying }()
	default:
		return nil, &failure{409, "There is a deployment currently in progress. Please try again when it completes."}
	}
	data, err := dataplane.Body(r, maxPackage)
	if errors.Is(err, dataplane.ErrTooLarge) {
		return nil, &failure{413, fmt.Sprintf("The package is larger than the limit of the simulator, %d KiB.", maxPackage>>10)}
	}
	if err != nil {
		return nil, err
	}
	b, err := open(data)
	if err == nil {
		a.hostFile = b.host
		var found []*function
		if found, err = e.index(r.Context(), a, b.functions, b.code, false); err == nil {
			d.Ended = e.now().UnixMilli()
			err = e.within(r.Context(), func(tx *sql.Tx) error { return a.deploy(tx, b, found, d) })
		}
	}
	var bad *invalid
	switch {
	case errors.As(err, &bad):
		return nil, &failure{400, bad.why}
	case errors.Is(err, errChanged):
		return nil, &failure{409, "The app was changed during the deployment. Please try again."}
	case err != nil:
		return nil, err
	}
	out := &reply{status: 200}
	if async {
		// The deployment is over already. The official clients look at its address.
		out = &reply{status: 202, header: map[string]string{"Location": "https://" + a.host() + scmDomain + "/api/deployments/" + d.ID}}
	}
	out.header = with(out.header, "SCM-DEPLOYMENT-ID", d.ID)
	return out, nil
}

func with(header map[string]string, name, value string) map[string]string {
	if header == nil {
		header = map[string]string{}
	}
	header[name] = value
	return header
}

// logRoot is the directory of the log files in the file service of Kudu. The
// path is compared without letter case.
const logRoot = "api/vfs/logfiles/application/functions/function/"

var logFile = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}t[0-9]{2}-[0-9]{2}-[0-9]{2}z-([0-9a-f]{10})\.log$`)

func (r run) file() string {
	return time.UnixMilli(r.Started).UTC().Format("2006-01-02T15-04-05Z") + "-" + strings.ReplaceAll(r.ID, "-", "")[:10] + ".log"
}

// logs lists the functions with a log, the runs of a function, or gives the log
// of a run. Azure puts many runs into a file; here every run has its own.
func (a *app) logs(tx *sql.Tx, words []string) (*reply, error) {
	list := []any{}
	entry := func(name, path, media string, size, changed int64) {
		list = append(list, map[string]any{"name": name, "size": size, "mtime": moment(changed), "crtime": moment(changed), "mime": media,
			"href": "https://" + a.host() + scmDomain + "/api/vfs/LogFiles/Application/Functions/Function/" + path,
			"path": "/home/LogFiles/Application/Functions/Function/" + strings.TrimSuffix(path, "/")})
	}
	if len(words) == 1 && words[0] == "" {
		rows, err := tx.Query("SELECT name,max(started) FROM azure_function_runs WHERE app=? GROUP BY name ORDER BY name", a.key)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			var changed int64
			if err := rows.Scan(&name, &changed); err != nil {
				return nil, err
			}
			entry(name, name+"/", "inode/directory", 0, changed)
		}
		return inJSON(200, list), rows.Err()
	}
	var named []string
	switch {
	case len(words) == 1:
	case len(words) == 2:
		if named = logFile.FindStringSubmatch(words[1]); named != nil {
			break
		}
		fallthrough
	default:
		return nil, errNoLog
	}
	rows, err := tx.Query("SELECT name,id,started,log FROM azure_function_runs WHERE app=? AND name=? ORDER BY seq DESC", a.key, words[0])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var one run
		if err := rows.Scan(&one.Name, &one.ID, &one.Started, &one.Log); err != nil {
			return nil, err
		}
		if named != nil && strings.EqualFold(one.file(), words[1]) {
			return inText(200, one.Log), nil
		}
		entry(one.file(), one.Name+"/"+one.file(), "text/plain", int64(len(one.Log)), one.Started)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if named != nil || len(list) == 0 {
		return nil, errNoLog
	}
	return inJSON(200, list), nil
}

var errNoLog = &failure{404, "There is no such log. The functions with a log are listed at /api/vfs/LogFiles/Application/Functions/Function/."}
