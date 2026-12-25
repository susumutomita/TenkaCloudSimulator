package catalog

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// A service whose container is a Python server really answers requests. There is
// no process that stays: every request and every health check runs the program
// from its start in the contained interpreter, which hands it the request where
// it would accept a connection (see pythonruntime.Visit).
//
// A deployment is an operation with a row in aws_apprunner_deployments. The
// worker below makes its health check. The document of the service says in
// _instance which deployment is live and, while an update is under way, in
// _rollback the configuration of the live version.
const (
	// appRunnerTrafficPrefix starts the local way to a service:
	// /_apprunner/{ServiceUrl}/{path}. AWS takes the name from the Host header.
	appRunnerTrafficPrefix = "/_apprunner/"
	appRunnerDomain        = ".awsapprunner.com"
	// appRunnerBodyBytes bounds the body of a request and an answer; both cross
	// the sandbox in Base64 and share its 256 KiB with the output of the program.
	appRunnerBodyBytes = 128 << 10
	appRunnerHeadBytes = 16 << 10
	// appRunnerRequestsAtOnce bounds the requests in memory. Two of them run.
	appRunnerRequestsAtOnce = 8
	// appRunnerStartTime is for the first start of the shared interpreter.
	appRunnerStartTime = 2 * time.Minute
	// appRunnerRunBytes bounds the description of a service that runs. An update
	// keeps the live version beside the new one in the 64 KiB of the row.
	appRunnerRunBytes = 30 << 10
	appRunnerAgent    = "AppRunner-Simulator-HealthCheck"
)

// appRunnerConfiguration are the members of a service that an update changes.
var appRunnerConfiguration = []string{"SourceConfiguration", "InstanceConfiguration", "HealthCheckConfiguration", "NetworkConfiguration", "ObservabilityConfiguration", "AutoScalingConfigurationArn", "AutoScalingConfigurationSummary"}

// appRunnerKeep keeps the configuration of the live version for a failed update.
func appRunnerKeep(document map[string]any) {
	if document["_instance"] == nil {
		return // No version was ever healthy, so there is none to return to.
	}
	live := map[string]any{}
	for _, member := range appRunnerConfiguration {
		if value, ok := document[member]; ok {
			live[member] = value
		}
	}
	document["_rollback"] = live
}

// appRunnerRestore makes the live version the configuration of the service again.
func appRunnerRestore(document map[string]any) {
	live, ok := document["_rollback"].(map[string]any)
	if !ok {
		return
	}
	delete(document, "_rollback")
	for _, member := range appRunnerConfiguration {
		delete(document, member)
		if value, ok := live[member]; ok {
			document[member] = value
		}
	}
}

// appRunnerInstanceID names the instance of a deployment in the logs.
func appRunnerInstanceID(operation string) string { return strings.ReplaceAll(operation, "-", "") }

// arProgram is what the simulator runs of a service.
type arProgram struct {
	args        []string
	environment map[string]string
	port        int
}

// appRunnerProgram reads the program of a version, or says why the simulator
// cannot run it.
func appRunnerProgram(document map[string]any) (p arProgram, refusal string) {
	image := arObject(arObject(document["SourceConfiguration"])["ImageRepository"])
	configuration := arObject(image["ImageConfiguration"])
	args, broken := appRunnerWords(dataText(configuration["StartCommand"]))
	if refusal := containerRefusal(dataText(image["ImageIdentifier"]), args); refusal != "" {
		return p, strings.TrimSpace(refusal + " " + broken)
	}
	if member := ecsUnread(configuration, "Port", "StartCommand", "RuntimeEnvironmentVariables"); member != "" {
		return p, "The simulator does not support " + member + " of the image configuration."
	}
	if dataText(arObject(document["InstanceConfiguration"])["InstanceRoleArn"]) != "" {
		return p, "The simulator does not support InstanceRoleArn, because it gives the program no credentials."
	}
	// The description is the same for the deployment and for the requests after it.
	description := maps.Clone(document)
	delete(description, "_instance")
	delete(description, "_rollback")
	if raw, err := json.Marshal(description); err != nil || len(raw) > appRunnerRunBytes {
		return p, fmt.Sprintf("The simulator runs only a service whose description has at most %d bytes.", appRunnerRunBytes)
	}
	var variables []any
	for name, value := range arObject(configuration["RuntimeEnvironmentVariables"]) {
		variables = append(variables, map[string]any{"name": name, "value": value})
	}
	port, _ := strconv.Atoi(dataText(configuration["Port"]))
	if port == 0 {
		port = 8080
	}
	environment, err := containerEnvironment(append(variables, map[string]any{"name": "PORT", "value": strconv.Itoa(port)}))
	if err != nil {
		return p, err.Error()
	}
	return arProgram{args, environment, port}, ""
}

// appRunnerWords splits a StartCommand into words with the quotes of a POSIX
// shell. A command that needs a shell for more than that is refused.
func appRunnerWords(command string) (words []string, refusal string) {
	var word strings.Builder
	begun, escaped, quote := false, false, byte(0)
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case escaped:
			if quote == '"' && !strings.Contains("\"\\$`", string(c)) {
				word.WriteByte('\\')
			}
			word.WriteByte(c)
			escaped = false
		case c == '\\' && quote != '\'':
			begun, escaped = true, true
		case quote != 0 && c == quote:
			quote = 0
		case quote == '\'':
			word.WriteByte(c)
		case strings.IndexByte("$`", c) >= 0 || quote == 0 && strings.IndexByte("|&;<>()*?[]{}~#", c) >= 0:
			return nil, "StartCommand has the character " + string(c) + " outside single quotes, which needs a shell."
		case quote == '"':
			word.WriteByte(c)
		case c == '\'' || c == '"':
			begun, quote = true, c
		case c == ' ' || c == '\t':
			if begun {
				words = append(words, word.String())
				word.Reset()
				begun = false
			}
		default:
			begun = true
			word.WriteByte(c)
		}
	}
	if escaped || quote != 0 {
		return nil, "StartCommand has a quote that does not end."
	}
	if begun {
		words = append(words, word.String())
	}
	return words, ""
}

// appRunnerHealthVisit is the documented health check of a version: over TCP the
// program must accept connections, over HTTP it must answer GET Path.
func appRunnerHealthVisit(document map[string]any, port int) (pythonruntime.Visit, string) {
	visit := pythonruntime.Visit{Port: port, Limit: appRunnerBodyBytes}
	health := arObject(document["HealthCheckConfiguration"])
	if health["Protocol"] != "HTTP" {
		return visit, ""
	}
	path := dataText(health["Path"])
	request, err := http.NewRequest(http.MethodGet, "http://"+dataText(document["ServiceUrl"])+path, nil)
	if err != nil || !strings.HasPrefix(path, "/") || len(path) > appRunnerHeadBytes {
		return visit, "The Path of the health check is not the path of a URL."
	}
	request.Header.Set("User-Agent", appRunnerAgent)
	number := func(member string) int {
		n, _ := Number(health[member])
		return int(n)
	}
	visit.Check = &pythonruntime.HealthCheck{Healthy: number("HealthyThreshold"), Unhealthy: number("UnhealthyThreshold"), Timeout: number("Timeout")}
	visit.Request, err = appRunnerWire(request)
	if err != nil {
		return visit, "The health check cannot be sent."
	}
	return visit, ""
}

// appRunnerWire is a request as it is sent to the program.
func appRunnerWire(request *http.Request) ([]byte, error) {
	var wire bytes.Buffer
	request.Close = true
	err := request.Write(&wire)
	return wire.Bytes(), err
}

// visitAppRunner runs a program for one visit, with no transaction open. An error
// means that it did not come to a result; the note of the answer then says why.
func (e *Engine) visitAppRunner(ctx context.Context, p arProgram, visit pythonruntime.Visit, background bool) (pythonruntime.Served, string, error) {
	began := false
	run := func() (result pythonruntime.Result, err error) {
		if e.cfg.ContainerPython == nil {
			return result, errors.New("this simulator has no interpreter for containers")
		}
		interpreter, err := e.cfg.ContainerPython(ctx)
		if err != nil {
			return result, err
		}
		in, err := containerSource(p.args).Serve(visit)
		if err != nil {
			return result, err
		}
		in.Environment, in.Timeout, in.Background = p.environment, containerRunLimit, background
		in.Begin = func() error { began = true; return nil }
		return interpreter.Run(ctx, in)
	}
	result, err := run()
	var served pythonruntime.Served
	if err == nil {
		served, err = pythonruntime.ReadServed(result)
	}
	if err != nil {
		end := containerOutcome(ctx, began, err)
		served = pythonruntime.Served{Note: end.reason}
		if end.exit != nil {
			served.Note = fmt.Sprintf("The program ended the interpreter with exit status %d.", *end.exit)
		}
	}
	return served, result.Logs, err
}

// RunAppRunnerDeployments makes the health checks of the deployments that the
// service operations accepted, the oldest first and one at a time, until ctx
// ends. A deployment that a stop interrupted is made again.
func (e *Engine) RunAppRunnerDeployments(ctx context.Context) {
	if e == nil || e.cfg.ContainerPython == nil {
		return
	}
	workEverySecond(ctx, "AWS App Runner could not finish a deployment", e.deployAppRunner)
}

// deployAppRunner makes the next deployment and reports whether there was one.
func (e *Engine) deployAppRunner(ctx context.Context) (bool, error) {
	var arn, operation string
	err := e.store.db.QueryRowContext(ctx, `SELECT o.service_arn,o.id FROM aws_apprunner_deployments d JOIN aws_apprunner_operations o ON o.id=d.operation_id
 WHERE d.ended_ms IS NULL ORDER BY o.started_ms,o.rowid LIMIT 1`).Scan(&arn, &operation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	failure, output := "The stored service cannot be read.", ""
	if service, err := findARN(e.store.db, "apprunner", arn); err == nil {
		var program arProgram
		if program, failure = appRunnerProgram(service.Document); failure == "" {
			var visit pythonruntime.Visit
			if visit, failure = appRunnerHealthVisit(service.Document, program.port); failure == "" {
				var served pythonruntime.Served
				served, output, _ = e.visitAppRunner(ctx, program, visit, true)
				if ctx.Err() != nil {
					return false, nil // The next start of the simulator makes the deployment again.
				}
				if !served.Healthy {
					failure = served.Note
				}
			}
		}
	}
	// The result is recorded even while the simulator is stopping.
	return true, e.endAppRunnerDeployment(context.WithoutCancel(ctx), arn, operation, failure, output)
}

// endAppRunnerDeployment records the result of a deployment. After a failure the
// live version, if there is one, stays the configuration of the service.
func (e *Engine) endAppRunnerDeployment(ctx context.Context, arn, operation, failure, output string) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := exactlyOne(tx.ExecContext(ctx, "UPDATE aws_apprunner_deployments SET ended_ms=?,failed=? WHERE operation_id=? AND ended_ms IS NULL", e.cfg.Now().UnixMilli(), failure != "", operation)); err != nil {
		return err
	}
	service, err := findARN(tx, "apprunner", arn)
	if err != nil {
		log.Printf("AWS App Runner ended the deployment of a service that it cannot read: %v", err)
		return tx.Commit()
	}
	instance := appRunnerInstanceID(operation)
	message := "The health check passed. Requests go to instance " + instance + "."
	switch {
	case failure == "":
		delete(service.Document, "_rollback")
		service.Document["_instance"] = instance
	case service.Document["_instance"] != nil:
		appRunnerRestore(service.Document)
		message = "The deployment failed and the last healthy version stays. " + failure
	default:
		message = "The deployment failed. " + failure
	}
	if err := updateUnchecked(tx, service); err != nil {
		return err
	}
	kept, err := e.logAppRunner(ctx, tx, service, "service", "deployment/"+instance, "[AppRunner] "+message)
	if err != nil {
		return err
	}
	if _, err := e.logAppRunner(ctx, tx, service, "application", "instance/"+instance, output); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if failure != "" && !kept {
		log.Printf("AWS App Runner could not deploy %s in operation %s: %.500q", service.ARN, operation, failure)
	}
	return nil
}

// logAppRunner writes to one of the two documented log groups of a service, as
// far as the simulator's CloudWatch Logs has room, and reports whether all of the
// output is there.
func (e *Engine) logAppRunner(ctx context.Context, tx *sql.Tx, service row, group, stream, output string) (bool, error) {
	if e.cfg.ContainerLog == nil {
		return false, nil // CloudWatch Logs is not served here.
	}
	var end containerEnd
	err := e.keepOutput(ctx, tx, ContainerLog{Region: service.Region, Group: "/aws/apprunner/" + service.Name + "/" + service.ID + "/" + group, Stream: stream, ServiceOwned: true}, output, containerLogBytes, &end)
	if end.note != "" {
		log.Printf("AWS App Runner did not keep all output of %s: %s", service.ARN, end.note)
	}
	return end.note == "", err
}

// arRefusal is an answer of the simulator itself, not of a service.
type arRefusal struct {
	status int
	reason string
}

func (r *arRefusal) Error() string { return r.reason }

// appRunnerSigned reports whether r has an AWS signature, which routes the request
// and may be what authenticated it to the simulator. Any other Authorization
// header is for the program: the simulator's perimeter does not accept it and
// has admitted the caller by the simulator token or cookie.
func appRunnerSigned(r *http.Request) bool {
	return slices.ContainsFunc(r.Header.Values("Authorization"), func(value string) bool {
		return len(value) >= 5 && strings.EqualFold(value[:5], "AWS4-") || strings.Contains(value, "Credential=TCSIM")
	})
}

// appRunnerTraffic is the App Runner binding when r is for a service, and nil
// otherwise. A request of the API names its operation in X-Amz-Target.
func (e *Engine) appRunnerTraffic(r *http.Request) *binding {
	if !strings.HasPrefix(r.URL.Path, appRunnerTrafficPrefix) || r.Header.Get("X-Amz-Target") != "" {
		return nil
	}
	service := r.Header.Get("X-Simulator-Service")
	if appRunnerSigned(r) {
		service = restService(r)
	}
	if service != "apprunner" {
		return nil
	}
	return e.byTarget["AppRunner"]
}

// serveAppRunnerRequest sends one request to a service. The local token
// perimeter precedes it. No IAM action applies, because a public service has no
// caller authentication.
func (e *Engine) serveAppRunnerRequest(w http.ResponseWriter, r *http.Request) bool {
	b := e.appRunnerTraffic(r)
	if b == nil {
		return false
	}
	answer, content, err := e.appRunnerAnswerRequest(w, r, b)
	if err != nil {
		refusal := &arRefusal{http.StatusInternalServerError, "App Runner state could not be read."}
		errors.As(err, &refusal)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Simulator-App-Runner-Reason", refusal.reason)
		w.WriteHeader(refusal.status)
		_, _ = fmt.Fprintf(w, "%d %s\n", refusal.status, refusal.reason)
		return true
	}
	for name, values := range apirouting.DownloadHeaders(apirouting.ProxyResponse{MultiValueHeaders: answer.Header}) {
		w.Header()[name] = values
	}
	w.WriteHeader(answer.StatusCode)
	_, _ = w.Write(content)
	return true
}

func (e *Engine) appRunnerAnswerRequest(w http.ResponseWriter, r *http.Request, b *binding) (*http.Response, []byte, error) {
	host, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), appRunnerTrafficPrefix), "/")
	routed := r
	if !appRunnerSigned(r) {
		routed = r.Clone(r.Context())
		routed.Header.Del("Authorization")
	}
	region, err := e.region(routed, b)
	id, known := strings.CutSuffix(host, "."+region+appRunnerDomain)
	if err != nil || !known || len(id) != 10 {
		return nil, nil, &arRefusal{http.StatusNotFound, "Use /_apprunner/{ServiceUrl}/{path} in the Region of the service."}
	}
	select {
	case e.appRunnerRequests <- struct{}{}:
		defer func() { <-e.appRunnerRequests }()
	default:
		return nil, nil, &arRefusal{http.StatusTooManyRequests, fmt.Sprintf("The simulator takes %d requests to App Runner services at a time.", appRunnerRequestsAtOnce)}
	}
	// A request extends the write deadline of the server: it can start the
	// interpreter and then run for the whole time.
	deadline := time.Now().Add(appRunnerStartTime + containerRunLimit)
	if err := http.NewResponseController(w).SetWriteDeadline(deadline.Add(10 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, nil, err
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	body, err := readBody(w, r, appRunnerBodyBytes)
	if err != nil {
		return nil, nil, &arRefusal{http.StatusRequestEntityTooLarge, fmt.Sprintf("The simulator takes a request body of at most %d bytes.", appRunnerBodyBytes)}
	}
	service, err := e.appRunnerLiveVersion(region, host, id)
	if err != nil {
		return nil, nil, err
	}
	program, refusal := appRunnerProgram(service.Document)
	if refusal != "" {
		return nil, nil, &arRefusal{http.StatusServiceUnavailable, refusal}
	}
	request, wire, err := appRunnerForward(r, host, path, body)
	if err != nil {
		return nil, nil, err
	}
	served, output, err := e.visitAppRunner(ctx, program, pythonruntime.Visit{Port: program.port, Request: wire, Limit: appRunnerBodyBytes}, false)
	if logged := e.logAppRunnerRequest(context.WithoutCancel(ctx), service, output); logged != nil {
		log.Printf("AWS App Runner could not store the output of a request: %v", logged)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, nil, &arRefusal{http.StatusGatewayTimeout, fmt.Sprintf("The service did not answer within the simulator's %s, the wait for a sandbox included.", containerRunLimit)}
	}
	if len(served.Answer) == 0 {
		return nil, nil, &arRefusal{http.StatusBadGateway, strings.TrimSpace("The service gave no answer. " + served.Note)}
	}
	return appRunnerParse(served.Answer, request)
}

// appRunnerLiveVersion reads the service behind a ServiceUrl with the
// configuration of its live version.
func (e *Engine) appRunnerLiveVersion(region, host, id string) (row, error) {
	services, err := readableRows(e.store.db, "service='apprunner' AND region=? AND kind='service' AND parent='' AND id>=? AND id<?", region, id, id+"g")
	if err != nil {
		return row{}, err
	}
	for _, service := range services {
		if service.Document["ServiceUrl"] != host {
			continue
		}
		latest, err := appRunnerLatest(e.store.db, service.ARN)
		if err != nil {
			return row{}, err
		}
		if latest.Type == "DELETE_SERVICE" {
			break
		}
		if !latest.serves(service) {
			return row{}, &arRefusal{http.StatusServiceUnavailable, "The service is paused or has no healthy version."}
		}
		appRunnerRestore(service.Document)
		if lookupPath(service.Document, "NetworkConfiguration.IngressConfiguration.IsPubliclyAccessible") == false {
			return row{}, &arRefusal{http.StatusForbidden, "The service is private, and the simulator has no VPC ingress connections."}
		}
		return service, nil
	}
	return row{}, &arRefusal{http.StatusNotFound, "No App Runner service of this Region has this ServiceUrl."}
}

// appRunnerForward is the request that the program gets. Cookies, signatures,
// session tokens and the headers of the simulator do not reach it, nor does an
// Authorization header beside a signature or with the caller's simulator token.
func appRunnerForward(r *http.Request, host, path string, body []byte) (*http.Request, []byte, error) {
	malformed := &arRefusal{http.StatusBadRequest, "The request cannot be forwarded."}
	headers, err := apirouting.ApplicationHeaderValues(r.Header)
	if err != nil {
		return nil, nil, malformed
	}
	target := "http://" + host + "/" + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	request, err := http.NewRequest(r.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, malformed
	}
	if appRunnerSigned(r) || slices.ContainsFunc(headers["authorization"], func(value string) bool { return appRunnerHasToken(r, value) }) {
		delete(headers, "authorization")
	}
	delete(headers, "expect")          // The body is there already.
	request.Header["User-Agent"] = nil // Without one of the caller, Go would send its own.
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	wire, err := appRunnerWire(request)
	if err != nil {
		return nil, nil, malformed
	}
	if len(wire)-len(body) > appRunnerHeadBytes {
		return nil, nil, &arRefusal{http.StatusRequestHeaderFieldsTooLarge, fmt.Sprintf("The simulator takes a request line and headers of at most %d bytes.", appRunnerHeadBytes)}
	}
	return request, wire, nil
}

// appRunnerHasToken reports whether value has the token or the session cookie that
// r presents to the simulator.
func appRunnerHasToken(r *http.Request, value string) bool {
	secrets := r.Header.Values("X-Simulator-Token")
	for _, cookie := range r.Cookies() {
		if strings.HasPrefix(cookie.Name, "tcsim_") {
			secrets = append(secrets, cookie.Value)
		}
	}
	return slices.ContainsFunc(secrets, func(secret string) bool { return secret != "" && strings.Contains(value, secret) })
}

// appRunnerParse reads what a program sent as the response to a request.
func appRunnerParse(sent []byte, request *http.Request) (*http.Response, []byte, error) {
	malformed := &arRefusal{http.StatusBadGateway, "The answer of the service is not a complete HTTP response."}
	answer, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(sent)), request)
	if err != nil || answer.StatusCode < 200 || answer.StatusCode > 599 {
		return nil, nil, malformed
	}
	content, err := io.ReadAll(answer.Body)
	if err != nil {
		return nil, nil, malformed
	}
	return answer, content, nil
}

// logAppRunnerRequest keeps the output of a request in the stream of the instance
// that answers it.
func (e *Engine) logAppRunnerRequest(ctx context.Context, service row, output string) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := e.logAppRunner(ctx, tx, service, "application", "instance/"+dataText(service.Document["_instance"]), output); err != nil {
		return err
	}
	return tx.Commit()
}
