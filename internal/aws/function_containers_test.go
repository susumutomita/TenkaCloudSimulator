package aws

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	tideRole    = "arn:aws:iam::000000000000:role/tides"
	tideSession = "AROATIDEROLE0001:high-tide"
	tideARN     = "arn:aws:lambda:us-east-1:000000000000:function:high-tide"
	tideURI     = tideRegistry + ":45489/tides:low"
)

var tideCaller = roleCaller{account: "000000000000", role: tideRole, id: "AROATIDEROLE0001", session: "high-tide"}

// functionEngine writes a command that runs the containers of functions as
// processes of this machine. Each environment has its files in a folder of its
// name. The function's own container runs the file app, its extensions ext.
func functionEngine(t *testing.T) (engine, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake engine is a POSIX shell script")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("the agent of a function container needs node")
	}
	dir = t.TempDir()
	engine = filepath.Join(dir, "engine")
	script := `#!/bin/sh
dir='` + dir + `'
echo "$1 $2" >> "$dir/calls"
after() { want=$1; shift; while [ $# -gt 0 ]; do [ "$1" = "$want" ] && { echo "$2"; return; }; shift; done; }
case "$1" in
version) echo arm64 ;;
image)
  if [ "$2" = rm ]; then rm "$dir/image-${3#*:}"; exit; fi
  [ "$5" = weather:1 ] && echo ` + fakeImageID + ` && exit
  [ -e "$dir/image-${5#*:}" ] && exit
  echo "No such image: $5" >&2; exit 1 ;;
load)
  cat > "$dir/archive"
  [ -e "$dir/full" ] && { echo "no space left" >&2; exit 1; }
  : > "$dir/image-$(tar -xOf "$dir/archive" manifest.json | sed 's/.*tenkacloud-function:\([0-9a-f]*\).*/\1/')" ;;
run)
  name=$(after --name "$@"); mkdir "$dir/$name"
  for source; do :; done
  for arg; do [ "$arg" = "$source" ] || printf '%s\n' "$arg"; done > "$dir/$name/run"
  echo $$ > "$dir/$name/pid"
  [ -e "$dir/broken" ] && { echo "no such network" >&2; exit 125; }
  exec node -e "$(printf %s "$source" | sed "s#/codebuild/#$dir/$name/#g")" ;;
create)
  name=$(after --name "$@"); name=${name%-code}
  [ -e "$dir/gone" ] && { echo "No such image" >&2; exit 1; }
  printf '%s\n' "$@" > "$dir/$name/create"
  cp "$(after --env-file "$@")" "$dir/$name/variables" ;;
cp)
  [ -d "$dir/extensions" ] || { echo "no such directory" >&2; exit 1; }
  COPYFILE_DISABLE=1 tar -C "$dir" -cf - extensions ;;
inspect) echo true ;;
start|exec)
  if [ "$1" = start ]; then name=${3%-code}; file=app; else name=${2%-code}; file=ext; printf '%s\n' "$@" > "$dir/$name/exec"; fi
  echo $$ >> "$dir/$name/pid"
  while IFS= read -r line; do case "$line" in AWS_*|TIDE*) export "$line" ;; esac; done < "$dir/$name/variables"
  NODE_EXTRA_CA_CERTS= exec node "$dir/$file" ;;
rm)
  echo "$*" >> "$dir/removed"
  kill -9 $(cat "$dir/$5/pid") 2> /dev/null ;;
esac
`
	// A process that a parallel test forks now would hold the open file, and the
	// kernel starts no file that somebody can still write.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	for name, content := range map[string]string{"engine": script, "app": tideApp, "ext": tideExtension} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return engine, dir
}

// tideApp is a client of the Runtime API. An event says what it does.
const tideApp = `
const base = "http://" + process.env.AWS_LAMBDA_RUNTIME_API + "/2018-06-01/runtime/";
const post = (path, body, headers) => fetch(base + path, {method: "POST", body, headers});
(async () => {
  console.log("start of", process.env.TIDE_NAME);
  if (process.env.TIDE_NAME === "none") return;
  if (process.env.TIDE_NAME === "storm") return post("init/error", JSON.stringify({errorType: "Storm", errorMessage: "no start", stackTrace: ["at sea"]}));
  for (let count = 1; ; count++) {
    const next = await fetch(base + "invocation/next"), id = next.headers.get("lambda-runtime-aws-request-id"), event = await next.json();
    console.log("event", count);
    if (event.wait) await new Promise(done => setTimeout(done, event.wait));
    if (event.exit) process.exit(event.exit);
    if (event.fail) await post("invocation/" + id + "/error", JSON.stringify({errorType: "Ebb", errorMessage: "too low"}));
    else await post("invocation/" + id + "/response", event.text ?? JSON.stringify({count, event, headers: Object.fromEntries([...next.headers].filter(([name]) => name.startsWith("lambda-runtime")))}));
  }
})();
`

const tideExtension = `
const base = "http://" + process.env.AWS_LAMBDA_RUNTIME_API + "/2020-01-01/extension/";
(async () => {
  const answer = await fetch(base + "register", {method: "POST", headers: {"Lambda-Extension-Name": "gauge"}, body: JSON.stringify({events: ["INVOKE"]})});
  const headers = {"Lambda-Extension-Identifier": answer.headers.get("lambda-extension-identifier")};
  const {functionName, handler} = await answer.json();
  console.log("gauge of", functionName, "with", handler);
  for (;;) {
    console.log("gauge", (await (await fetch(base + "event/next", {headers})).json()).eventType);
    while (process.env.TIDE_GATE && !require("fs").existsSync(process.env.TIDE_GATE)) await new Promise(done => setTimeout(done, 10));
  }
})();
`

// tideCloud is an AWS Emulator with one function and one image.
type tideCloud struct {
	*fakeEmulator
	image    *tideImageFiles
	function map[string]any // the Configuration
	code     string         // of the function
	location string         // where it is, if elsewhere
	pulls    int            // of manifests by tag
	reads    int            // of the code

	parameters map[string]string // of the stack
}

func newTideCloud(t *testing.T) *tideCloud {
	c := &tideCloud{fakeEmulator: newFakeEmulator(t), image: newTideImage("arm64")}
	c.function = map[string]any{"FunctionName": "high-tide", "FunctionArn": tideARN, "Role": tideRole, "Version": "$LATEST", "RevisionId": "one", "MemorySize": 512, "Timeout": 60, "Architectures": []string{"arm64"},
		"Environment": map[string]any{"Variables": map[string]string{"TIDE_NAME": "spring", "TIDE_KEY": "hidden value", "AWS_REGION": "nowhere"}}}
	c.code = standInLine(`{}`)
	c.more = c.serve
	return c
}

// standInLine starts the code of a function that stands in for the image.
func standInLine(config string) string {
	return "// tenka-image " + base64.StdEncoding.EncodeToString([]byte(config)) + " " + tideURI + "\nexports.handler = 1"
}

// archive returns the code of the function as Lambda keeps it, and its digest.
func (c *tideCloud) archive() ([]byte, string) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("index.js")
	if err == nil {
		_, err = io.WriteString(file, c.code)
	}
	if err = errors.Join(err, writer.Close()); err != nil {
		c.t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	return archive.Bytes(), base64.StdEncoding.EncodeToString(sum[:])
}

func (c *tideCloud) serve(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
	switch {
	case operation == "GET /2015-03-31/functions/high-tide":
		configuration := maps.Clone(c.function)
		if configuration["CodeSha256"] == nil {
			_, configuration["CodeSha256"] = c.archive()
		}
		location := c.location
		if location == "" {
			location = c.server.URL + "/code/high-tide?signature=tide"
		}
		return json.NewEncoder(w).Encode(map[string]any{"Configuration": configuration, "Code": map[string]string{"Location": location}}) == nil
	case operation == "GET /code/high-tide":
		if c.reads++; r.URL.RawQuery != "signature=tide" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusForbidden)
		}
		data, _ := c.archive()
		_, _ = w.Write(data)
	case operation == "GetCallerIdentity":
		_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		user := map[bool]string{true: tideSession, false: "AROAOTHERROLE001:other"}[strings.HasPrefix(credential, "EMULATORTIDE/") && r.Header.Get("X-Amz-Security-Token") == "tide-session"]
		_, _ = fmt.Fprintf(w, "<R><GetCallerIdentityResult><Account>000000000000</Account><UserId>%s</UserId></GetCallerIdentityResult></R>", user)
	case operation == "GetAuthorizationToken":
		_, _ = io.WriteString(w, `{"authorizationData":[{"authorizationToken":"dGlkZQ=="}]}`)
	case strings.HasPrefix(r.URL.Path, "/v2/tides/"):
		data, ok := c.image.files[strings.TrimPrefix(r.URL.Path, "/v2/tides/")]
		if r.URL.Path == "/v2/tides/manifests/low" {
			c.pulls++
		}
		if r.Header.Get("Authorization") != "Basic dGlkZQ==" {
			w.WriteHeader(http.StatusUnauthorized)
		} else if !ok {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = w.Write(data)
	default:
		return false
	}
	return true
}

// change edits the function while no request is running.
func (c *tideCloud) change(edit func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	edit()
}

// tideContainers connects the fake engine to the cloud.
func tideContainers(t *testing.T, cloud *tideCloud) (*FunctionContainers, string) {
	t.Helper()
	engine, dir := functionEngine(t)
	routes := provisioningRoutes(t, cloud.fakeEmulator)
	routes.external["ecr"] = true
	c, err := NewFunctionContainers(FunctionOptions{Engine: engine, AgentImage: "weather:1", Network: "sea"}, routes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	front := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(front.Close)
	if err := c.Attach(front.Listener.Addr().String(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})); err != nil {
		t.Fatal(err)
	}
	c.port, c.runtimePort, c.servicesPort = 0, 0, 0 // A real container has a loopback of its own.
	return c, dir
}

var tideEvents int

// ask sends one event as the stand-in does.
func ask(t *testing.T, c *FunctionContainers, limit time.Duration, event string) imageAnswer {
	t.Helper()
	tideEvents++
	body := fmt.Sprintf(`{"id":"event-%d","event":%s,"deadline":%d,"arn":%q,"trace":"Root=1","client":{"custom":1},"group":"/aws/lambda/high-tide","stream":"today","credentials":{"key":"EMULATORTIDE","secret":"tide-secret","token":"tide-session"}}`,
		tideEvents, event, time.Now().Add(limit).UnixMilli(), tideARN)
	reply := c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte(body)}, "/invoke")
	var answer imageAnswer
	if reply.Status != 200 || json.Unmarshal(reply.Body, &answer) != nil {
		t.Fatalf("%+v", reply)
	}
	return answer
}

func environmentNames(c *FunctionContainers) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for _, e := range c.environments {
		if e.state != environmentClosing {
			names = append(names, e.name)
		}
	}
	return names
}

func fileText(t *testing.T, parts ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// askNext asks once every container has ended its event. A container is ready for
// the next one shortly after its answer, and until then another one would start.
func askNext(t *testing.T, c *FunctionContainers, limit time.Duration, event string) imageAnswer {
	t.Helper()
	eventually(t, "the end of the last event", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !slices.ContainsFunc(c.environments, func(e *functionEnvironment) bool { return e.state == environmentBusy })
	})
	return ask(t, c, limit, event)
}

func TestAContainerHandlesTheEventsOfAFunction(t *testing.T) {
	cloud := newTideCloud(t)
	cloud.code = standInLine(`{"Command":["from code"],"WorkingDirectory":"/sea"}`)
	c, dir := tideContainers(t, cloud)
	first := ask(t, c, 20*time.Second, `{"tide":1.50}`)
	var payload struct {
		Count   int
		Event   json.RawMessage
		Headers map[string]string
	}
	if first.Error != nil || json.Unmarshal(first.Payload, &payload) != nil || payload.Count != 1 || first.Log != "start of spring\nevent 1\n" {
		t.Fatalf("%+v %s, %v", first, first.Payload, first.Error)
	}
	if h := payload.Headers; h["lambda-runtime-invoked-function-arn"] != tideARN || h["lambda-runtime-trace-id"] != "Root=1" || h["lambda-runtime-client-context"] != `{"custom":1}` || h["lambda-runtime-cognito-identity"] != "" || h["lambda-runtime-deadline-ms"] == "" {
		t.Errorf("%v", h)
	}
	names := environmentNames(c)
	if len(names) != 1 {
		t.Fatalf("%v", names)
	}
	digest := strings.TrimPrefix(cloud.image.digest, "sha256:")
	run := strings.Split(strings.TrimSpace(fileText(t, dir, names[0], "run")), "\n")
	for _, name := range []string{"dynamodb.us-east-1", "bedrock-runtime.us-east-1", "api.ecr.us-east-1", "iam"} {
		if i := slices.Index(run, name+".amazonaws.com:127.0.0.1"); i < 0 || run[i-1] != "--add-host" {
			t.Errorf("the container finds %s elsewhere", name)
		}
	}
	from, to := slices.Index(run, "--add-host"), slices.Index(run, "--volume")
	run = slices.Delete(run, max(from, 0), to)
	if want := []string{"run", "--interactive", "--rm", "--pull=never", "--name", names[0], "--network", "sea", "--user", "0", "--read-only", "--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges",
		"--volume", "/codebuild", "--entrypoint", "node", fakeImageID, "-e"}; !slices.Equal(run, want) {
		t.Errorf("the agent: %q", run)
	}
	create := strings.Split(strings.TrimSpace(fileText(t, dir, names[0], "create")), "\n")
	if i := slices.Index(create, "--env-file"); i > 0 {
		create = slices.Delete(create, i, i+2)
	}
	if want := []string{"create", "--rm", "--pull=never", "--name", names[0] + "-code", "--platform", "linux/arm64", "--network", "container:" + names[0], "--pid", "container:" + names[0], "--volumes-from", names[0] + ":ro",
		"--read-only", "--tmpfs", "/tmp:rw,exec,mode=1777,size=512m", "--user", "993:990", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "1024", "--memory", "768m", "--memory-swap", "768m",
		"--no-healthcheck", "--log-driver", "none", "--workdir=/sea", "--entrypoint=/bin/tide", "tenkacloud-function:" + digest, "-v", "from code"}; !slices.Equal(create, want) {
		t.Errorf("the function: %q", create)
	}
	variables := strings.Split(fileText(t, dir, names[0], "variables"), "\n")
	for _, want := range []string{"AWS_ACCESS_KEY_ID=EMULATORTIDE", "AWS_SECRET_ACCESS_KEY=tide-secret", "AWS_SESSION_TOKEN=tide-session", "AWS_REGION=us-east-1", "AWS_LAMBDA_FUNCTION_NAME=high-tide", "AWS_LAMBDA_FUNCTION_MEMORY_SIZE=512",
		"AWS_LAMBDA_LOG_GROUP_NAME=/aws/lambda/high-tide", "TIDE_KEY=hidden value", "AWS_CA_BUNDLE=/codebuild/ca-bundle.pem", "GIT_SSL_CAINFO=/codebuild/ca-bundle.pem"} {
		if !slices.Contains(variables, want) {
			t.Errorf("the variables lack %s", want)
		}
	}
	if !strings.Contains(strings.Join(variables, "\n"), "\nAWS_ENDPOINT_URL=https://127.0.0.1:") {
		t.Error("the function does not know the endpoint")
	}
	if _, live := c.routes.roles.find("EMULATORTIDE", "tide-session", time.Now()); !live {
		t.Error("the endpoint does not know the credentials of the function")
	}
	// The container serves the next events, an error among them.
	if second := askNext(t, c, 20*time.Second, `{"fail":true}`); second.Error == nil || second.Error.Type != "Ebb" || second.Error.Message != "too low" || second.Error.Trace == nil || second.Payload != nil || second.Log != "event 2\n" {
		t.Errorf("%+v, %v", second, second.Error)
	}
	if third := askNext(t, c, 20*time.Second, `{"text":"low"}`); third.Error == nil || third.Error.Type != "TenkaCloudSimulator.ContainerError" || !strings.Contains(third.Error.Message, "did not answer with JSON") {
		t.Errorf("%+v", third)
	}
	if fourth := askNext(t, c, 20*time.Second, `{"text":""}`); fourth.Error != nil || fourth.Payload != nil || !slices.Equal(environmentNames(c), names) {
		t.Errorf("%+v", fourth)
	}
	// Lambda ends the container after a timeout, and so does its own exit.
	if late := askNext(t, c, 1500*time.Millisecond, `{"wait":20000}`); !late.Expired || late.Log != "event 5\n" {
		t.Errorf("%+v", late)
	}
	exited := ask(t, c, 20*time.Second, `{"exit":7}`)
	if exited.Error == nil || exited.Error.Type != "Runtime.ExitError" || exited.Error.Message != fmt.Sprintf("RequestId: event-%d Error: Runtime exited with error: exit status 7", tideEvents) || exited.Log != "start of spring\nevent 1\n" {
		t.Errorf("%+v, %v", exited, exited.Error)
	}
	// An update of the function replaces a container that waits.
	ask(t, c, 20*time.Second, `{}`)
	old := environmentNames(c)
	cloud.change(func() { cloud.function["RevisionId"] = "two" })
	if updated := askNext(t, c, 20*time.Second, `{}`); updated.Log != "start of spring\nevent 1\n" || slices.Equal(environmentNames(c), old) {
		t.Errorf("%+v", updated)
	}
	if cloud.reads != 2 {
		t.Errorf("%d reads of the code, one for each version", cloud.reads)
	}
	if cloud.pulls != 2 || strings.Count(fileText(t, dir, "calls"), "load ") != 1 {
		t.Errorf("%d lookups of the tag, one for each version, and %s", cloud.pulls, fileText(t, dir, "calls"))
	}
	left := environmentNames(c)
	c.Close()
	if len(left) != 1 || !strings.Contains(fileText(t, dir, "removed"), "rm --force --volumes "+left[0]+"-code "+left[0]+"\n") {
		t.Errorf("removed %s", fileText(t, dir, "removed"))
	}
	if _, err := os.Stat(filepath.Join(dir, "image-"+digest)); err == nil {
		t.Error("the copy of the image is left")
	}
	if _, live := c.routes.roles.find("EMULATORTIDE", "tide-session", time.Now()); live {
		t.Error("the credentials are left")
	}
	if reply := c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte(`{"id":"late"}`)}, "/invoke"); reply.Refused != "failed" {
		t.Errorf("a closed simulator: %+v", reply)
	}
}

// The answer about a function names the place of its code. Another server could
// otherwise say which image runs.
func TestTheCodeOfAStandInComesFromTheEmulator(t *testing.T) {
	cloud := newTideCloud(t)
	emulator := provisioningRoutes(t, cloud.fakeEmulator).emulator
	other := httptest.NewTLSServer(cloud.server.Config.Handler)
	defer other.Close()
	_, digest := cloud.archive()
	for server, want := range map[string]string{cloud.server.URL: tideURI, other.URL: ""} {
		if code, err := emulator.standIn(t.Context(), server+"/code/high-tide?signature=tide", digest); code.image != want || (err == nil) != (want != "") {
			t.Errorf("%s: %+v, %v", server, code, err)
		}
	}
	if cloud.reads != 1 {
		t.Errorf("the code was read %d times", cloud.reads)
	}
}

func TestAnImageThatDoesNotStart(t *testing.T) {
	for want, test := range map[string]struct {
		change func(*tideCloud, *FunctionContainers, string)
		log    string
	}{
		"Storm: no start": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.function["Environment"] = map[string]any{"Variables": map[string]string{"TIDE_NAME": "storm"}}
		}, "start of storm\n"},
		"Runtime.ExitError: RequestId: ID Error: Runtime exited without providing a reason": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.function["Environment"] = map[string]any{"Variables": map[string]string{"TIDE_NAME": "none"}}
		}, "start of none\n"},
		"Runtime.InvalidEntrypoint: RequestId: ID Error: the container image has neither an ENTRYPOINT nor a CMD": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.image = newTideImage("arm64", "none")
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the credentials do not belong to the function": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			serve := cloud.more
			cloud.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
				if operation == "GetCallerIdentity" {
					r.Header.Del("X-Amz-Security-Token")
				}
				return serve(w, r, operation, form, body)
			}
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the agent of the container does not start: no such network": {func(_ *tideCloud, _ *FunctionContainers, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "broken"), nil, 0o600)
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the container does not start: No such image": {func(_ *tideCloud, _ *FunctionContainers, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "gone"), nil, 0o600)
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: cannot copy the container image " + tideURI + ": the container engine cannot load it: no space left": {func(_ *tideCloud, _ *FunctionContainers, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "full"), nil, 0o600)
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: cannot use the container image " + tideURI + ": the registry does not have it": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			delete(cloud.image.files, "manifests/low")
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the function high-tide is not the stand-in of a container image": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.function["Role"] = "arn:aws:iam::000000000000:role/other"
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the function high-tide is not the stand-in of a container image ": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.code = "exports.handler = 1"
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the function high-tide changed while the simulator read it": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.function["CodeSha256"] = "b3RoZXI="
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the function high-tide has code that the simulator cannot read": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.location = cloud.server.URL + "/code/high-tide"
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the function high-tide has code that the simulator cannot read ": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.location = "https://localhost:1/code/high-tide?signature=tide"
		}, ""},
		"TenkaCloudSimulator.ContainerError: TenkaCloud Simulator: the container does not start: the variable TIDE_KEY has more than one line, which the container engine cannot take": {func(cloud *tideCloud, _ *FunctionContainers, _ string) {
			cloud.function["Environment"] = map[string]any{"Variables": map[string]string{"TIDE_KEY": "a\nb"}}
		}, ""},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			cloud := newTideCloud(t)
			c, dir := tideContainers(t, cloud)
			cloud.change(func() { test.change(cloud, c, dir) })
			body := fmt.Sprintf(`{"id":"ID","event":{},"deadline":%d,"credentials":{"key":"EMULATORTIDE","secret":"s","token":"tide-session"}}`, time.Now().Add(20*time.Second).UnixMilli())
			reply := c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte(body)}, "/invoke")
			var answer imageAnswer
			if json.Unmarshal(reply.Body, &answer) != nil || answer.Error == nil || answer.Error.Error() != strings.TrimSpace(want) || answer.Log != test.log {
				t.Fatalf("%s", reply.Body)
			}
			if names := environmentNames(c); len(names) != 0 {
				t.Errorf("%v is left", names)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.copies) != 0 && strings.Contains(want, "No such image") {
				t.Error("the next event would not copy the image again")
			}
		})
	}
}

func TestExtensionsOfAnImage(t *testing.T) {
	for _, tool := range []string{"none", "qemu-x86_64", "qemu-x86_64-static"} {
		t.Run(tool, func(t *testing.T) { testExtension(t, tool) })
	}
}

func testExtension(t *testing.T, tool string) {
	cloud := newTideCloud(t)
	cloud.image = newTideImage("amd64")
	cloud.function["Architectures"] = []string{"x86_64"}
	c, dir := tideContainers(t, cloud)
	c.tools = dir + "/"
	if err := os.WriteFile(filepath.Join(dir, tool), []byte("tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"gauge": 0o700, "readme": 0o600} {
		if err := errors.Join(os.MkdirAll(filepath.Join(dir, "extensions", "lib"), 0o700), os.WriteFile(filepath.Join(dir, "extensions", name), nil, mode)); err != nil {
			t.Fatal(err)
		}
	}
	answer := ask(t, c, 20*time.Second, `{}`)
	if answer.Error != nil || !strings.Contains(answer.Log, "gauge of high-tide with from image\n") || !strings.Contains(answer.Log, "event 1\n") {
		t.Fatalf("%+v, %v", answer, answer.Error)
	}
	if next := askNext(t, c, 20*time.Second, `{}`); !strings.Contains(answer.Log+next.Log, "gauge INVOKE\n") {
		t.Errorf("the extension got no event: %q", answer.Log+next.Log)
	}
	name := environmentNames(c)[0]
	started := strings.Split(strings.TrimSpace(fileText(t, dir, name, "exec")), "\n")
	want := []string{"exec", name + "-code", "/opt/extensions/gauge"}
	if tool != "none" {
		want = slices.Insert(want, 2, "/codebuild/qemu")
		if fileText(t, dir, name, "qemu") != "tool" {
			t.Error("the container has no emulator")
		}
	}
	if !slices.Equal(started, want) {
		t.Errorf("%q", started)
	}
	// The function ends with its extension.
	pids := strings.Fields(fileText(t, dir, name, "pid"))
	if err := exec.Command("kill", "-9", pids[len(pids)-1]).Run(); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if c.sweep(time.Now()); len(environmentNames(c)) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if names := environmentNames(c); len(names) != 0 {
		t.Errorf("%v runs without its extension", names)
	}
}

func TestAContainerThatWaitsForItsExtension(t *testing.T) {
	cloud := newTideCloud(t)
	c, dir := tideContainers(t, cloud)
	gate := filepath.Join(dir, "gate") // Until it exists, the extension works on its event.
	cloud.function["Environment"] = map[string]any{"Variables": map[string]string{"TIDE_NAME": "spring", "TIDE_GATE": gate}}
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "extensions"), 0o700), os.WriteFile(filepath.Join(dir, "extensions", "gauge"), nil, 0o700)); err != nil {
		t.Fatal(err)
	}
	count := func(answer imageAnswer) (count int) {
		t.Helper()
		var payload struct{ Count int }
		if answer.Error != nil || json.Unmarshal(answer.Payload, &payload) != nil {
			t.Fatalf("%+v, %v", answer, answer.Error)
		}
		return payload.Count
	}
	waiting := func() (names []string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range c.environments {
			if e.state == environmentWaiting {
				names = append(names, e.name)
			}
		}
		return names
	}
	// The answers come while the extension works, and each event has a container.
	if first, second := count(ask(t, c, 20*time.Second, `{}`)), count(ask(t, c, 20*time.Second, `{}`)); first != 1 || second != 1 || len(waiting()) != 0 {
		t.Errorf("events %d and %d of their containers, and %v wait", first, second, waiting())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the end of the work of both extensions", func() bool { return len(waiting()) == 2 })
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	// The time of the function ends the work of its extension.
	if third := count(ask(t, c, 2*time.Second, `{}`)); third != 2 {
		t.Errorf("event %d of a container that waited", third)
	}
	eventually(t, "the end of the container", func() bool { return len(environmentNames(c)) == 1 })
}

func TestAnEventThatWaitsForAContainer(t *testing.T) {
	cloud := newTideCloud(t)
	c, _ := tideContainers(t, cloud)
	c.copying.Lock() // The copy of the image takes a while.
	first := ask(t, c, 800*time.Millisecond, `{}`)
	names := environmentNames(c)
	c.copying.Unlock()
	if !first.Expired || !strings.Contains(first.Log, "It keeps starting") || len(names) != 1 {
		t.Fatalf("%+v, %v", first, names)
	}
	if second := ask(t, c, 20*time.Second, `{}`); second.Error != nil || second.Payload == nil || !slices.Equal(environmentNames(c), names) {
		t.Errorf("the next event did not use the container that started: %+v", second)
	}
	// Two events at once use two containers, and a third one waits.
	var wait sync.WaitGroup
	for range 3 {
		tideEvents++
		body := fmt.Sprintf(`{"id":"event-%d","event":{"wait":300},"deadline":%d,"credentials":{"key":"EMULATORTIDE","secret":"s","token":"tide-session"}}`, tideEvents, time.Now().Add(20*time.Second).UnixMilli())
		wait.Go(func() {
			reply := c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte(body)}, "/invoke")
			var answer imageAnswer
			if json.Unmarshal(reply.Body, &answer) != nil || answer.Error != nil || answer.Payload == nil {
				t.Errorf("%s", reply.Body)
			}
		})
	}
	wait.Wait()
	if names := environmentNames(c); len(names) != environmentsPerFunction {
		t.Errorf("%v", names)
	}
	// A long event is fetched with a second request, by its own session only.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	body := fmt.Sprintf(`{"id":"long","event":{"wait":500},"deadline":%d,"credentials":{}}`, time.Now().Add(20*time.Second).UnixMilli())
	request := functionRequest{Method: "POST", Body: []byte(body)}
	if reply := c.serve(ctx, "us-east-1", tideCaller, request, "/invoke"); string(reply.Body) != `{"running":true}` {
		t.Errorf("%s", reply.Body)
	}
	other := tideCaller
	other.session = "low-tide"
	for reason, reply := range map[string]functionReply{
		"another session": c.serve(t.Context(), "us-east-1", other, request, "/wait"),
		"another Region":  c.serve(t.Context(), "eu-west-1", tideCaller, request, "/wait"),
		"another path":    c.serve(t.Context(), "us-east-1", tideCaller, request, "/"),
		"another method":  c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "GET", Body: request.Body}, "/wait"),
		"no ID":           c.serve(t.Context(), "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte("{}")}, "/invoke"),
	} {
		if reply.Refused != "failed" {
			t.Errorf("%s: %+v", reason, reply)
		}
	}
	if reply := c.serve(t.Context(), "us-east-1", tideCaller, request, "/wait"); !strings.Contains(string(reply.Body), `"payload":{"count":`) {
		t.Errorf("%s", reply.Body)
	}
}

// The function is updated while an event of the version before waits.
func TestAContainerIsForTheEventThatWaitsForIt(t *testing.T) {
	cloud := newTideCloud(t)
	c, _ := tideContainers(t, cloud)
	look := func() hostedFunction {
		f, err := c.lookup(t.Context(), "us-east-1", tideCaller)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	old := look()
	cloud.change(func() { cloud.function["RevisionId"] = "two" })
	updated := look()
	park := func(f hostedFunction, state environmentState, waiters int) *functionEnvironment {
		e := newFunctionEnvironment(c, f, tideCaller, imageInvocation{})
		e.state, e.waiters, e.used = state, waiters, time.Now()
		close(e.started)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.environments = append(c.environments, e)
		return e
	}
	take := func(f hostedFunction, limit time.Duration) *functionEnvironment {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		ready, _ := c.take(ctx, f, tideCaller, imageInvocation{})
		return ready
	}
	is := func(e *functionEnvironment, state environmentState, waiters int) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return e.state == state && e.waiters == waiters
	}
	first, second := park(old, environmentWaiting, 1), park(old, environmentWaiting, 1)
	for name, f := range map[string]hostedFunction{"the same version": old, "the next version": updated} {
		if got := take(f, 50*time.Millisecond); got != nil || !is(first, environmentWaiting, 1) || !is(second, environmentWaiting, 1) {
			t.Errorf("an event of %s took or ended a container that another event waits for", name)
		}
	}
	c.mu.Lock()
	c.environments = nil
	c.mu.Unlock()

	// The container can end before its event has it.
	first, second = park(old, environmentStarting, 0), park(old, environmentStarting, 0)
	got := make(chan *functionEnvironment, 1)
	go func() { got <- take(old, 20*time.Second) }()
	eventually(t, "an event that waits", func() bool { return is(first, environmentStarting, 1) })
	c.mu.Lock()
	c.retire(first)
	c.changed()
	c.mu.Unlock()
	eventually(t, "an event that waits for another container", func() bool { return is(first, environmentClosing, 0) && is(second, environmentStarting, 1) })
	c.mu.Lock()
	second.state = environmentWaiting
	c.changed()
	c.mu.Unlock()
	if e := <-got; e != second || !is(second, environmentBusy, 0) {
		t.Errorf("the event got %+v", e)
	}

	eventually(t, "the end of the first container", func() bool { return len(environmentNames(c)) == 1 })
	if next := park(updated, environmentWaiting, 0); take(old, 50*time.Millisecond) != next || !is(next, environmentBusy, 0) {
		t.Error("an event from before the update ended the container of the next version")
	}
}

func TestTheTimeOfAnEvent(t *testing.T) {
	cloud := newTideCloud(t)
	c, _ := tideContainers(t, cloud)
	cloud.function["Timeout"] = 2
	if answer := ask(t, c, time.Hour, `{"wait":20000}`); !answer.Expired {
		t.Errorf("an event lasts longer than the timeout of its function: %+v", answer)
	}
	cloud.change(func() { cloud.function["Timeout"], cloud.function["RevisionId"] = 1_000_000, "two" })
	answer := ask(t, c, 24*time.Hour, `{}`)
	var payload struct{ Headers map[string]string }
	if answer.Error != nil || json.Unmarshal(answer.Payload, &payload) != nil {
		t.Fatalf("%+v, %v", answer, answer.Error)
	}
	deadline, err := strconv.ParseInt(payload.Headers["lambda-runtime-deadline-ms"], 10, 64)
	if left := time.Until(time.UnixMilli(deadline)); err != nil || left > imageEventTime || left < imageEventTime-time.Minute {
		t.Errorf("%v are left, %v", left, err)
	}
}

func TestTheSimulatorStopsDuringAnEvent(t *testing.T) {
	c, _ := tideContainers(t, newTideCloud(t))
	got := make(chan imageAnswer, 1)
	go func() {
		defer close(got)
		got <- ask(t, c, 20*time.Second, `{"wait":20000}`)
	}()
	eventually(t, "a container with an event", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.environments) == 1 && c.environments[0].state == environmentBusy
	})
	c.stop()
	if answer := <-got; answer.Expired || answer.Error == nil || !strings.Contains(answer.Error.Message, "the simulator stops") {
		t.Errorf("%+v", answer)
	}
}

func TestTheNumberOfEvents(t *testing.T) {
	c := &FunctionContainers{change: make(chan struct{}), calls: map[string]*imageCall{}}
	c.ctx, c.stop = context.WithCancel(t.Context())
	done := make(chan struct{})
	close(done)
	other := tideCaller
	other.session = "high-tide-2"
	for i := range eventsPerFunction {
		c.calls[fmt.Sprintf("us-east-1 %s high-tide %d", tideCaller.id, i)] = &imageCall{done: done, taken: make(chan struct{})}
	}
	event := func(caller roleCaller, id string) functionReply {
		return c.serve(t.Context(), "us-east-1", caller, functionRequest{Method: "POST", Body: []byte(`{"id":"` + id + `"}`)}, "/wait")
	}
	invoke := functionRequest{Method: "POST", Body: []byte(`{"id":"more"}`)}
	if reply := c.serve(t.Context(), "us-east-1", tideCaller, invoke, "/invoke"); reply.Refused != "failed" || !strings.Contains(fmt.Sprint(reply), "64 events of this container image wait already") {
		t.Errorf("%+v", reply)
	}
	if reply := event(other, "0"); reply.Refused != "failed" {
		t.Errorf("another function read an answer: %+v", reply)
	}
	// An answer is delivered once and makes room.
	answered := c.calls[fmt.Sprintf("us-east-1 %s high-tide 0", tideCaller.id)]
	if first, second := event(tideCaller, "0"), event(tideCaller, "0"); first.Status != http.StatusOK || second.Refused != "failed" || len(c.calls) != eventsPerFunction-1 {
		t.Errorf("%+v, %+v, %d answers", first, second, len(c.calls))
	}
	select {
	case <-answered.taken:
	default:
		t.Error("the event stays after its answer")
	}
	// An event takes its place among all of them until it ends, however many
	// requests for its answer have ended before.
	long := fmt.Sprintf("us-east-1 %s high-tide long", tideCaller.id)
	for i := 0; len(c.calls) < eventsInAll-1; i++ {
		c.calls[fmt.Sprint("us-east-1 others ", i)] = &imageCall{done: done, taken: make(chan struct{})}
	}
	c.calls[long] = &imageCall{done: make(chan struct{}), taken: make(chan struct{})}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for range 2 {
		if reply := c.serve(gone, "us-east-1", tideCaller, functionRequest{Method: "POST", Body: []byte(`{"id":"long"}`)}, "/wait"); reply.Status != http.StatusOK || string(reply.Body) != `{"running":true}` {
			t.Errorf("%+v %s", reply, reply.Body)
		}
		if reply := c.serve(t.Context(), "us-east-1", other, invoke, "/invoke"); reply.Refused != "failed" || !strings.Contains(fmt.Sprint(reply), "256 events of container images wait already") {
			t.Errorf("%+v", reply)
		}
	}
}

// parkedEnvironments adds environments without containers.
func parkedEnvironments(c *FunctionContainers, state environmentState, arns ...string) {
	for i, arn := range arns {
		e := newFunctionEnvironment(c, hostedFunction{arn: arn, key: arn}, roleCaller{}, imageInvocation{})
		e.state, e.used = state, time.Now().Add(time.Duration(i)*time.Second)
		close(e.started)
		c.environments = append(c.environments, e)
	}
}

func TestTheNumberOfContainers(t *testing.T) {
	fresh := func() *FunctionContainers {
		c := &FunctionContainers{change: make(chan struct{}), copies: map[string]*imageCopy{}, engine: "/no/such/engine"}
		c.ctx, c.stop = context.WithCancel(context.Background())
		return c
	}
	tide := hostedFunction{arn: "tide", key: "tide"}
	c := fresh()
	parkedEnvironments(c, environmentBusy, "tide")
	if !c.room(tide) {
		t.Error("no second container for a function")
	}
	if parkedEnvironments(c, environmentBusy, "tide"); c.room(tide) || !c.room(hostedFunction{arn: "wind"}) {
		t.Error("the limit of one function is wrong")
	}
	c = fresh()
	parkedEnvironments(c, environmentBusy, "a", "a", "b", "b", "c", "c", "d", "d")
	if c.room(tide) || len(c.environments) != environmentsInAll {
		t.Error("the limit of all functions is wrong")
	}
	for _, i := range []int{1, 3, 5} {
		c.environments[i].state = environmentWaiting
	}
	c.environments[1].waiters = 1 // Its event comes soon.
	c.mu.Lock()
	if c.room(tide) || c.environments[1].state != environmentWaiting || c.environments[3].state != environmentClosing || c.environments[5].state != environmentWaiting {
		t.Error("not the container that waited for the longest time ends")
	}
	if c.room(tide) || c.environments[5].state != environmentWaiting {
		t.Error("a second container ends although the first one makes room")
	}
	c.mu.Unlock()
	c.workers.Wait()
	if !c.room(tide) {
		t.Error("the end of a container makes no room")
	}

	c = fresh()
	parkedEnvironments(c, environmentStarting, "tide", "tide", "wind")
	c.environments[0].waiters = 1
	if c.starting(tide) != c.environments[1] {
		t.Error("an event does not find the container that nobody waits for")
	}

	c = fresh()
	now := time.Now()
	parkedEnvironments(c, environmentWaiting, "new", "idle", "old", "failed", "busy")
	c.environments[1].used = now.Add(-environmentIdle - time.Second)
	c.environments[2].created = now.Add(-environmentAge - time.Second)
	c.environments[3].runtime.fail(functionFault{})
	c.environments[4].state, c.environments[4].used = environmentBusy, now.Add(-environmentIdle-time.Second)
	c.environments[4].digest = "used"
	c.copies["used"], c.copies["unused"] = &imageCopy{used: now.Add(-imageUnused - time.Second)}, &imageCopy{used: now.Add(-imageUnused - time.Second)}
	c.sweep(now)
	c.workers.Wait()
	var left []string
	for _, e := range c.environments {
		left = append(left, e.function.arn)
	}
	if !slices.Equal(left, []string{"new", "busy"}) || c.copies["used"] == nil || c.copies["unused"] != nil {
		t.Errorf("%v, %v", left, c.copies)
	}
}

func TestFunctionContainerOptions(t *testing.T) {
	engine, dir := functionEngine(t)
	routes := provisioningRoutes(t, newFakeEmulator(t))
	good := FunctionOptions{Engine: engine, AgentImage: "weather:1"}
	for want, change := range map[string]func(*FunctionOptions){
		"require --aws-lambda-engine":  func(o *FunctionOptions) { o.Engine = "" },
		"network require --aws-lambda": func(o *FunctionOptions) { *o = FunctionOptions{Network: "sea"} },
		"absolute path":                func(o *FunctionOptions) { o.Engine = "engine" },
		"requires --aws-lambda-agent":  func(o *FunctionOptions) { o.AgentImage = "" },
		"requires --aws-lambda-agent-": func(o *FunctionOptions) { o.AgentImage = "-v" },
		"other than host":              func(o *FunctionOptions) { o.Network = "host" },
		"No such image: other:1":       func(o *FunctionOptions) { o.AgentImage = "other:1" },
	} {
		routes.external["ecr"] = true
		options := good
		change(&options)
		if c, err := NewFunctionContainers(options, routes); c != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", options, err, want)
		}
	}
	routes.external["ecr"] = false
	for _, routes := range []*ServiceRoutes{nil, routes, {external: map[string]bool{"ecr": true}, roles: &emulatorRoleGrants{}}, {external: map[string]bool{"ecr": true}, provisioner: routes.provisioner}} {
		if _, err := NewFunctionContainers(good, routes); err == nil || !strings.Contains(err.Error(), "requires a policy") {
			t.Errorf("%+v: %v", routes, err)
		}
	}
	none, err := NewFunctionContainers(FunctionOptions{}, nil)
	if none.Close(); none != nil || err != nil || none.Attach("", nil) != nil {
		t.Errorf("%v, %v", none, err)
	}
	routes.external["ecr"] = true
	c, err := NewFunctionContainers(good, routes)
	if err != nil || c.network != "none" || c.architecture != "arm64" || routes.provisioner.images != c {
		t.Fatalf("%+v, %v", c, err)
	}
	if c.Attach("0.0.0.0:1", nil) == nil {
		t.Error("an endpoint without a CA was accepted")
	}
	c.Close()
	if err := os.WriteFile(engine, []byte("#!/bin/sh\n[ $1 = image ] && echo "+fakeImageID+" && exit\necho 'cannot connect' >&2; exit 1\n"), 0o700); err != nil {
		t.Fatal(dir, err)
	}
	if _, err := NewFunctionContainers(good, routes); err == nil || !strings.Contains(err.Error(), "cannot connect") {
		t.Errorf("an engine that is off: %v", err)
	}
}

func TestVariablesForTheEngine(t *testing.T) {
	if file, err := engineVariables(map[string]string{"B": "two words = #", "A": "", "PATH": "/srv"}); string(file) != "A=\nB=two words = #\nPATH=/srv\n" || err != nil {
		t.Errorf("%q %v", file, err)
	}
	for name, value := range map[string]string{"A B": "", "1A": "", "A=B": "", "": "", "LF": "a\nPATH=b", "CR": "x\r"} {
		if file, err := engineVariables(map[string]string{name: value}); err == nil {
			t.Errorf("%s=%q was accepted: %q", name, value, file)
		}
	}
	image := &functionImage{entrypoint: []string{"start"}, command: []string{"image"}}
	// The handler that an extension hears is after the arrow.
	for want, config := range map[string]provision.ImageConfig{"start image > image": {}, "other image > image": {EntryPoint: []string{"other"}}, "start own > own": {Command: []string{"own"}}, "a b c > b": {EntryPoint: []string{"a"}, Command: []string{"b", "c"}},
		"own > own": {EntryPoint: []string{}, Command: []string{"own"}}, "start > ": {Command: []string{}}} {
		if line, handler, err := commandLine(hostedFunction{config: config}, image); strings.Join(line, " ")+" > "+handler != want || err != nil {
			t.Errorf("%+v: %q, %q, %v", config, line, handler, err)
		}
	}
	killed := exec.Command("/bin/sh", "-c", "exit 137").Run()
	if runtime.GOOS != "windows" && exitStatus(killed) != "signal: killed" {
		t.Errorf("%s", exitStatus(killed))
	}
	if exitStatus(nil) != "exit status 0" || exitStatus(errors.New("other")) != "the container engine lost the process" {
		t.Error("wrong exit status")
	}
}

func TestSessionsOfContainers(t *testing.T) {
	grants := &emulatorRoleGrants{}
	as, until := signer{"EMULATORTIDE", "secret", "session"}, time.Now().Add(time.Hour)
	live := func() bool { _, ok := grants.find(as.key, as.token, time.Now()); return ok }
	first, second := grants.lend(as, tideSession, until), grants.lend(as, tideSession, until)
	grant, _ := grants.find(as.key, as.token, time.Now())
	if grant.session != tideSession || grant.secret != "secret" || grant.limited {
		t.Errorf("%+v", grant)
	}
	first()
	if first(); !live() {
		t.Error("the session ended with the first of two containers")
	}
	if second(); live() {
		t.Error("the session is left")
	}
	// A session that STS issued here does not end with a container.
	grants.grants[roleGrantID(as.key, as.token)] = roleGrant{signer: as, until: until}
	if grants.lend(as, tideSession, until)(); !live() {
		t.Error("the session of a client ended")
	}
}

func tarFiles(t *testing.T, name string) map[string]string {
	t.Helper()
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	files := map[string]string{}
	for reader := tar.NewReader(file); ; {
		entry, err := reader.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(reader)
		files[entry.Name] = string(data)
	}
}

const tideFunction = `"High":{"Type":"AWS::Lambda::Function","Properties":{"Role":"role","PackageType":"Image","Code":{"ImageUri":{"Fn::Sub":"${Repository}:low"}},"Architectures":["arm64"],"MemorySize":512}}`

// tideStack is a stack with a function that has a container image.
func tideStack(repository string) url.Values {
	form := createStack(`{"Parameters":{"Repository":{"Type":"String"},"Unused":{"Type":"String"}},"Resources":{` + tideFunction + `}}`)
	form.Set("Parameters.member.1.ParameterKey", "Repository")
	form.Set("Parameters.member.1.ParameterValue", repository)
	return form
}

// newTideStackCloud is a tideCloud that also has what a stack with a function
// needs.
func newTideStackCloud(t *testing.T) (*tideCloud, *egressCloud) {
	cloud, egress := newTideCloud(t), newEgressCloud(t)
	egress.fakeEmulator, cloud.roles = cloud.fakeEmulator, map[string]fakeRole{"tides": {arn: tideRole, id: "AROATIDEROLE0001"}}
	tide := cloud.more
	cloud.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "ListRoles" {
			_, _ = fmt.Fprintf(w, "<ListRolesResponse><ListRolesResult><Roles><member><RoleId>AROATIDEROLE0001</RoleId><Arn>%s</Arn></member></Roles></ListRolesResult></ListRolesResponse>", tideRole)
			return true
		}
		if operation == "DescribeStacks" {
			_, _ = io.WriteString(w, "<R><DescribeStacksResult><Stacks><member><StackStatus>UPDATE_COMPLETE</StackStatus><Parameters>")
			for name, value := range cloud.parameters {
				_, _ = fmt.Fprintf(w, "<member><ParameterKey>%s</ParameterKey><ParameterValue>%s</ParameterValue></member>", name, value)
			}
			_, _ = io.WriteString(w, "</Parameters></member></Stacks></DescribeStacksResult></R>")
			return true
		}
		return (operation != "GetCallerIdentity" || strings.Contains(r.Header.Get("Authorization"), "Credential=EMULATORTIDE/")) && tide(w, r, operation, form, body) || egress.serve(w, r, operation, form, body)
	}
	return cloud, egress
}

func TestAStackWithAContainerImage(t *testing.T) {
	cloud, egress := newTideStackCloud(t)
	c, dir := tideContainers(t, cloud)
	routes := c.routes
	repository := tideRegistry + ":45489/tides"
	routes.ServeOwned(http.NotFoundHandler(), "secret")
	const foreign = "not in an Amazon ECR repository of this account"
	for name, want := range map[string]string{repository + "x": "the registry does not have it", "docker.io/tides": foreign, strings.Replace(repository, "000000000000", "999999999999", 1): foreign} {
		if w := operatorCall(t, routes, tideStack(name)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "the source image "+name+":low is not usable") || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if cloud.stack != nil {
		t.Fatal("the emulator got a stack that cannot work")
	}
	// Nobody knows before the stack whether this function will exist.
	later := tideStack(repository + "x")
	later.Set("TemplateBody", strings.NewReplacer(`"Resources":`, `"Conditions":{"Later":{"Fn::Equals":[{"Fn::Select":[0,["a"]]},"b"]}},"Resources":`, `"Type":"AWS::Lambda::Function"`, `"Type":"AWS::Lambda::Function","Condition":"Later"`).Replace(later.Get("TemplateBody")))
	if w := operatorCall(t, routes, later); w.Code != http.StatusOK || object(cloud.sent()["High"])["Condition"] != "Later" {
		t.Errorf("a missing image that may not be needed: %d %s", w.Code, w.Body)
	}
	if w := operatorCall(t, routes, tideStack(repository)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	properties := object(object(cloud.sent()["High"])["Properties"])
	code, _ := json.Marshal(properties["Code"])
	if properties["PackageType"] != nil || properties["Handler"] != "index.handler" || !strings.HasPrefix(string(code), `{"ZipFile":{"Fn::Join":["",["// tenka-image `) || !strings.Contains(string(code), `",{"Fn::Sub":"${Repository}:low"},"\n`) {
		t.Errorf("%v", properties)
	}
	if layers, _ := properties["Layers"].([]any); len(layers) != 1 || !strings.Contains(fmt.Sprint(layers[0]), ":layer:"+provision.EgressLayer) {
		t.Errorf("%v", properties["Layers"])
	}
	// The copy starts before the first event.
	eventually(t, "the copy of the image", func() bool {
		_, err := os.Stat(filepath.Join(dir, "image-"+strings.TrimPrefix(cloud.image.digest, "sha256:")))
		return err == nil
	})
	hosts := ""
	egress.locked(func() { hosts = egress.objects[egressTestBucket+"/hosts.json"] })
	if hosts != `["`+provision.ImageHost+`"]` {
		t.Errorf("a function may reach %s", hosts)
	}
	// An event of the stand-in arrives like every request of a function.
	event := fmt.Sprintf(`{"id":"one","event":{"tide":1},"deadline":%d,"credentials":{"key":"EMULATORTIDE","secret":"s","token":"tide-session"}}`, time.Now().Add(20*time.Second).UnixMilli())
	egress.deliver(tideSession, testMessage(func(m map[string]any) {
		m["method"], m["url"], m["body"] = "POST", "https://"+provision.ImageHost+"/invoke", []byte(event)
	}))
	if reply := egress.reply(tideSession, testEnvironment); reply.Status != http.StatusOK || !strings.Contains(string(reply.Body), `"event":{"tide":1}`) {
		t.Errorf("%+v %s", reply, reply.Body)
	}
	// Events of images do not take the places of other requests, and have a limit.
	eventually(t, "the end of the first event", func() bool { return len(c.slots) == 0 }) // It ends after its answer.
	for cap(c.slots) > len(c.slots) {
		c.slots <- struct{}{}
	}
	egress.deliver(tideSession, testMessage(func(m map[string]any) {
		m["method"], m["url"], m["body"] = "POST", "https://"+provision.ImageHost+"/invoke", []byte(event)
	}))
	if reply := egress.reply(tideSession, testEnvironment); reply.Refused != "failed" || !strings.Contains(fmt.Sprint(reply), "512 requests for container images wait already") {
		t.Errorf("%+v", reply)
	}
}

func TestWithoutAnEngineTheEmulatorKeepsAContainerImage(t *testing.T) {
	cloud, _ := newTideStackCloud(t)
	routes := provisioningRoutes(t, cloud.fakeEmulator)
	routes.ServeOwned(http.NotFoundHandler(), "secret")
	for name, config := range map[string]string{"an image that does not exist": "", "a setting that depends on the stack": `"ImageConfig":{"Command":[{"Fn::GetAtt":["Other","Arn"]}]},`} {
		form := tideStack(tideRegistry + ":45489/none")
		form.Set("TemplateBody", strings.Replace(form.Get("TemplateBody"), `"MemorySize"`, config+`"MemorySize"`, 1))
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK || cloud.stack.Get("TemplateBody") != form.Get("TemplateBody") {
			t.Errorf("%s: %d %s, sent %v", name, w.Code, w.Body, cloud.stack)
		}
		cloud.change(func() { cloud.stack = nil })
	}
}

func TestAFunctionKeepsTheImageOfATagThatMoved(t *testing.T) {
	cloud, _ := newTideStackCloud(t)
	// deploy sends a stack request to a new simulator and does what it asks for.
	deploy := func(form url.Values) (line string) {
		t.Helper()
		c, _ := tideContainers(t, cloud)
		c.routes.ServeOwned(http.NotFoundHandler(), "secret")
		if w := operatorCall(t, c.routes, form); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		c.Close()
		code := object(object(object(cloud.sent()["High"])["Properties"])["Code"])
		parts := object(code["ZipFile"])["Fn::Join"].([]any)[1].([]any)
		cloud.change(func() {
			cloud.parameters = map[string]string{"Repository": tideRegistry + ":45489/tides"}
			cloud.template = cloud.stack.Get("TemplateBody")
			cloud.code = parts[0].(string) + tideURI + parts[2].(string)
		})
		line, _, _ = strings.Cut(cloud.code, "\n")
		return line
	}
	// runs returns the digest of the image that a new simulator starts.
	runs := func() string {
		t.Helper()
		c, dir := tideContainers(t, cloud)
		if answer := ask(t, c, 20*time.Second, `{}`); answer.Error != nil {
			t.Fatal(answer.Error)
		}
		create := fileText(t, dir, environmentNames(c)[0], "create")
		_, digest, _ := strings.Cut(create, "tenkacloud-function:")
		c.Close()
		return "sha256:" + digest[:64]
	}
	move := func(image *tideImageFiles) {
		cloud.change(func() {
			files := maps.Clone(cloud.image.files)
			maps.Copy(files, image.files)
			cloud.image = &tideImageFiles{files: files}
		})
	}
	update := func(edit ...string) url.Values {
		form := tideStack(tideRegistry + ":45489/tides")
		form.Set("Action", "UpdateStack")
		form.Set("TemplateBody", strings.NewReplacer(edit...).Replace(form.Get("TemplateBody")))
		return form
	}
	first, second := newTideImage("arm64"), newTideImage("arm64", "none")
	created := deploy(tideStack(tideRegistry + ":45489/tides"))
	move(second)
	if got := runs(); got != first.digest {
		t.Errorf("the tag moved, and the function runs %s", got)
	}
	template := cloud.template
	if deploy(update()); cloud.template != template {
		t.Errorf("the same template changes the function from\n%s\nto\n%s", template, cloud.template)
	}
	previous := update()
	previous.Del("Parameters.member.1.ParameterValue")
	previous.Set("Parameters.member.1.UsePreviousValue", "true")
	if deploy(previous); cloud.template != template {
		t.Errorf("the previous parameters change the function from\n%s\nto\n%s", template, cloud.template)
	}
	if line := deploy(update("512", "1024")); line != created {
		t.Errorf("more memory changes the code from\n%s\nto\n%s", created, line)
	}
	// The image of an older stand-in, or one that is gone, is the present one.
	cloud.template = strings.Replace(cloud.template, strings.Fields(created)[2], "e30=", 1)
	if line := deploy(update()); line == created || !strings.HasPrefix(line, "// tenka-image ") {
		t.Errorf("an older stand-in becomes %s", line)
	}
	move(newTideImage("amd64"))
	cloud.function["Architectures"] = []string{"x86_64"}
	deploy(update("arm64", "x86_64"))
	if got := runs(); got != newTideImage("amd64").digest {
		t.Errorf("with another architecture, the function runs %s", got)
	}
}

func TestAnUpdateOfAContainerImageUsesThePresentParameters(t *testing.T) {
	cloud, _ := newTideStackCloud(t)
	c, _ := tideContainers(t, cloud)
	c.routes.ServeOwned(http.NotFoundHandler(), "secret")
	const template = `{"Parameters":{"Task":{"Type":"String","Default":"web"},"Tag":{"Type":"String","Default":"none"}},"Resources":{"High":{"Type":"AWS::Lambda::Function","Properties":{"Role":"role","PackageType":"Image","Architectures":["arm64"],
		"Code":{"ImageUri":{"Fn::Sub":"${AWS::AccountId}.dkr.ecr.${AWS::Region}.${AWS::URLSuffix}/tides:${Tag}"}},"ImageConfig":{"Command":[{"Ref":"Task"}]}}}}}`
	name := "000000000000.dkr.ecr.us-east-1.amazonaws.com/tides"
	const refused = "the Command in ImageConfig depends on the stack"
	for _, test := range []struct {
		title, present string
		form           []string // names of members, and their values
		want           string
	}{
		{"left out", "worker", nil, "worker"},
		{"the previous value", "worker", []string{"ParameterKey", "Task", "UsePreviousValue", "true"}, "worker"},
		{"another value", "worker", []string{"ParameterKey", "Task", "ParameterValue", "cron"}, "cron"},
		{"a parameter that the stack does not have", "", nil, "web"},
		{"the previous value of such a parameter", "", []string{"ParameterKey", "Task", "UsePreviousValue", "true"}, refused},
		{"a secret", "****", nil, refused},
		{"another value of a secret", "****", []string{"ParameterKey", "Task", "ParameterValue", "cron"}, "cron"},
	} {
		cloud.change(func() {
			cloud.stack, cloud.template, cloud.parameters = nil, `{"Resources":{}}`, map[string]string{"Tag": "low", "Task": test.present}
			if test.present == "" {
				delete(cloud.parameters, "Task")
			}
		})
		form := updateStack(template)
		for i := 0; i < len(test.form); i += 2 {
			form.Set("Parameters.member.1."+test.form[i], test.form[i+1])
		}
		w := operatorCall(t, c.routes, form)
		if test.want == refused {
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), refused) || cloud.stack != nil {
				t.Errorf("%s: %d %s", test.title, w.Code, w.Body)
			}
			continue
		}
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", test.title, w.Code, w.Body)
			continue
		}
		code := object(object(object(cloud.sent()["High"])["Properties"])["Code"])
		text := object(code["ZipFile"])["Fn::Join"].([]any)[1].([]any)[0].(string) + name + ":low"
		if image, config, ok := provision.ParseStandIn(text); !ok || image != name+"@"+cloud.image.digest || !slices.Equal(config.Command, []string{test.want}) {
			t.Errorf("%s: %s %+v", test.title, image, config)
		}
	}
	cloud.change(func() { cloud.status["DescribeStacks"] = http.StatusServiceUnavailable })
	if w := operatorCall(t, c.routes, updateStack(template)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot read the parameters of the stack s") {
		t.Errorf("without the parameters: %d %s", w.Code, w.Body)
	}
}

// A stand-in holds the values of the parameters, and UsePreviousTemplate names
// the template with that stand-in.
func TestAnUpdateWithThePreviousTemplatePreparesItAgain(t *testing.T) {
	cloud, _ := newTideStackCloud(t)
	c, _ := tideContainers(t, cloud)
	c.routes.ServeOwned(http.NotFoundHandler(), "secret")
	const image = `"Properties":{"Role":"role","MemorySize":{"Ref":"Size"},"PackageType":"Image","Architectures":["arm64"],"Code":{"ImageUri":"000000000000.dkr.ecr.us-east-1.amazonaws.com/tides:low"},"ImageConfig":{"Command":[{"Ref":"Task"}]}}`
	const template = `{"Description":"満潮","Parameters":{"Task":{"Type":"String","Default":"web"},"Tides":{"Type":"String","Default":"high"},"Size":{"Type":"Number","Default":512}},
		"Conditions":{"High":{"Fn::Not":[{"Fn::Equals":[{"Ref":"Tides"},"none"]}]},"Low":{"Fn::Equals":[{"Ref":"Tides"},"both"]}},
		"Resources":{"High":{"Condition":"High","Type":"AWS::Lambda::Function",` + image + `},"Low":{"Condition":"Low","Type":"AWS::Lambda::Function",` + image + `}}}`
	if w := operatorCall(t, c.routes, createStack(template)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	created := cloud.stack.Get("TemplateBody")
	// Only TemplateURL can bring a larger one.
	const file = "/templates/large.json"
	cloud.objects[file] = strings.Replace(template, "{", `{"Metadata":{"Notes":"`+strings.Repeat("x", inlineTemplateLimit)+`"},`, 1)
	if w := operatorCall(t, c.routes, url.Values{"Action": {"CreateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com" + file}}); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	large := cloud.objects[strings.TrimPrefix(cloud.stack.Get("TemplateURL"), "https://s3.us-east-1.amazonaws.com")]
	pinned := cloud.image.digest
	files := maps.Clone(cloud.image.files)
	maps.Copy(files, newTideImage("arm64", "none").files)
	cloud.change(func() { cloud.image = &tideImageFiles{files: files} }) // The tag moved.
	previous := func(action string, parameter ...string) url.Values {
		form := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}}
		for i := 0; i < len(parameter); i += 2 {
			form.Set("Parameters.member.1."+parameter[i], parameter[i+1])
		}
		return form
	}
	const key, value = "ParameterKey", "ParameterValue"
	send := func(present string, form url.Values) *httptest.ResponseRecorder {
		cloud.change(func() {
			cloud.stack, cloud.template, cloud.parameters = nil, present, map[string]string{"Task": "web", "Tides": "high"}
		})
		return operatorCall(t, c.routes, form)
	}
	for _, test := range []struct {
		form      url.Values
		high, low []string // the commands, or nothing for a function without a stand-in
	}{
		{previous("UpdateStack", key, "Task", value, "worker"), []string{"worker"}, nil},
		{previous("CreateChangeSet", key, "Task", value, "worker"), []string{"worker"}, nil},
		{previous("UpdateStack", key, "Tides", value, "both"), []string{"web"}, []string{"web"}},
		{previous("UpdateStack", key, "Tides", value, "none"), nil, nil},
	} {
		if w := send(created, test.form); w.Code != http.StatusOK || cloud.stack.Has("UsePreviousTemplate") || !cloud.stack.Has("TemplateBody") {
			t.Errorf("%v: %d %s, sent %v", test.form, w.Code, w.Body, cloud.stack)
			continue
		}
		if source, ok := provision.Original([]byte(cloud.stack.Get("TemplateBody")), c.routes.emulator.secret); ok && string(source) != template || !ok && cloud.stack.Get("TemplateBody") != template {
			t.Errorf("%v: the caller's template became %s", test.form, source)
		}
		for name, want := range map[string][]string{"High": test.high, "Low": test.low} {
			code := object(object(object(cloud.sent()[name])["Properties"])["Code"])
			parts, _ := object(code["ZipFile"])["Fn::Join"].([]any)
			if want == nil {
				if code["ImageUri"] == nil {
					t.Errorf("%v: %s has the code %v", test.form, name, code)
				}
				continue
			}
			if len(parts) != 2 {
				t.Errorf("%v: %s has the code %v", test.form, name, code)
				continue
			}
			texts := parts[1].([]any)
			uri, config, ok := provision.ParseStandIn(texts[0].(string) + texts[1].(string))
			if !ok || !slices.Equal(config.Command, want) || name == "High" && !strings.HasSuffix(uri, "@"+pinned) {
				t.Errorf("%v: %s runs %s with %v", test.form, name, uri, config.Command)
			}
		}
	}
	// Every other update keeps the template that the stack has.
	for name, test := range map[string]struct {
		present string
		form    url.Values
	}{
		"no parameter":       {created, previous("UpdateStack")},
		"the previous value": {created, previous("UpdateStack", key, "Task", "UsePreviousValue", "true")},
		"another parameter":  {created, previous("UpdateStack", key, "Size", value, "1024")},
		"a large template":   {large, previous("CreateChangeSet", key, "Size", value, "1024")},
		"no image":           {`{"Resources":{}}`, previous("UpdateStack", key, "Task", value, "worker")},
		"no template":        {created, url.Values{"Action": {"UpdateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "UsePreviousTemplate": {"false"}, "Parameters.member.1.ParameterKey": {"Task"}, "Parameters.member.1.ParameterValue": {"worker"}}},
	} {
		if w := send(test.present, test.form); w.Code != http.StatusOK || cloud.stack.Encode() != test.form.Encode() {
			t.Errorf("%s: %d %s, sent %v", name, w.Code, w.Body, cloud.stack)
		}
	}
	if w := send(large, previous("UpdateStack", key, "Task", value, "worker")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Pass the template with TemplateURL") || cloud.stack != nil {
		t.Errorf("a large template with another command: %d %s", w.Code, w.Body)
	}
	// Another key of the operator, or somebody else's change, breaks the seal.
	if w := send(strings.Replace(created, `"arm64"`, `"x86_64"`, 1), previous("UpdateStack", key, "Task", value, "worker")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Send the template again") || cloud.stack != nil {
		t.Errorf("without the original template: %d %s", w.Code, w.Body)
	}
}

func TestParametersOfAStackRequest(t *testing.T) {
	input := inputOf(url.Values{
		"Parameters.member.1.ParameterKey": {"Tide"}, "Parameters.member.1.ParameterValue": {"high"},
		"Parameters.member.2.ParameterKey": {"Wind"}, "Parameters.member.2.UsePreviousValue": {"true"},
		"Parameters.member.3.ParameterKey": {"Moon"}, "Parameters.member.3.UsePreviousValue": {"false"},
		"Tags.member.1.ParameterKey": {"Other"}, "StackName": {"s"},
	})
	if given := input.given; len(given) != 2 || given["Tide"] != "high" || given["Moon"] != "" || !slices.Equal(input.kept, []string{"Wind"}) || input.update {
		t.Errorf("%+v", input)
	}
}

func TestAnImageDoesNotReachTheRealEntra(t *testing.T) {
	cloud := newTideCloud(t)
	c, dir := tideContainers(t, cloud)
	c.routes.entra = entraDirectory{path: "/entra"}
	if answer := ask(t, c, 20*time.Second, `{}`); answer.Error != nil {
		t.Fatal(answer.Error)
	}
	run := strings.Join(strings.Split(strings.TrimSpace(fileText(t, dir, environmentNames(c)[0], "run")), "\n"), " ")
	if want := "--volume /codebuild --add-host graph.microsoft.com:127.0.0.1 --add-host login.microsoftonline.com:127.0.0.1 --entrypoint node"; !strings.Contains(run, want) {
		t.Errorf("the agent: %s", run)
	}
}

// A typed value of a build project comes from the parameters too.
func TestThePreviousTemplateOfABuildProjectTakesNewParameters(t *testing.T) {
	cloud, _ := newTideStackCloud(t)
	c, _ := tideContainers(t, cloud)
	c.routes.ServeOwned(http.NotFoundHandler(), "secret")
	c.routes.provisioner.types = append(slices.Clone(c.routes.provisioner.types), stackProject)
	const template = `{"Parameters":{"Task":{"Type":"String"},"Minutes":{"Type":"Number","Default":30}},"Resources":{"Tide":{"Type":"AWS::CodeBuild::Project","Properties":{"Name":{"Ref":"Task"},"TimeoutInMinutes":%s}}}}`
	for value, want := range map[string]string{`{"Ref":"Minutes"}`: "45", "20": ""} {
		if w := operatorCall(t, c.routes, createStack(fmt.Sprintf(template, value))); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		present := cloud.stack.Get("TemplateBody")
		cloud.change(func() {
			cloud.stack, cloud.template, cloud.parameters = nil, present, map[string]string{"Task": "web", "Minutes": "30"}
		})
		form := url.Values{"Action": {"UpdateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}, "Parameters.member.1.ParameterKey": {"Minutes"}, "Parameters.member.1.ParameterValue": {"45"},
			"Parameters.member.2.ParameterKey": {"Task"}, "Parameters.member.2.UsePreviousValue": {"true"}}
		if w := operatorCall(t, c.routes, form); w.Code != http.StatusOK || cloud.stack.Has("UsePreviousTemplate") != (want == "") {
			t.Fatalf("%s: %d %s, sent %v", value, w.Code, w.Body, cloud.stack)
		}
		if want == "" {
			continue
		}
		if got := fmt.Sprint(object(object(cloud.sent()["Tide"])["Properties"])["TimeoutInMinutes"]); got != want {
			t.Errorf("%s: %s", value, got)
		}
	}
}
