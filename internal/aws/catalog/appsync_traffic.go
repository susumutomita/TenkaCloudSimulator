package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
)

// appSyncTrafficPrefix starts the local GraphQL endpoint of an AWS AppSync
// API: POST /_appsync/{region}/{apiId}/graphql.
const appSyncTrafficPrefix = "/_appsync/"

const (
	// The documented quota "Request execution time". Starting the function
	// runtime of the simulator for the first time is not part of it.
	appSyncExecutionTime = 30 * time.Second
	appSyncStartTime     = 2 * time.Minute
	appSyncResolverLimit = 10000 // the documented default of resolverCountLimit
)

// AppSyncLambda is the trusted native Lambda composition of direct Lambda
// resolvers.
type AppSyncLambda struct {
	// Ready waits for the function runtime.
	Ready func(ctx context.Context) error
	// Invoke runs a function once with the permissions of the service role of
	// its data source and returns the JSON it answered. The event has at most
	// apirouting.MaxProxyEventBytes. An *AppSyncFailure is what the GraphQL
	// error entry shows.
	Invoke func(ctx context.Context, call AppSyncCall) ([]byte, error)
}

type AppSyncCall struct {
	Region, Role, Function string
	Event                  []byte
}

// AppSyncFailure is the errorType and message of a resolver that failed.
type AppSyncFailure struct{ Type, Message string }

func (f *AppSyncFailure) Error() string { return f.Message }

var errAppSyncEvent = &AppSyncFailure{"RequestTooLargeException", "The resolver context exceeds the local 256 KiB Lambda event limit."}

// appSyncEvent writes the JSON of a resolver context and stops past the limit:
// one large variable can stand in a list many times.
func appSyncEvent(value any) ([]byte, error) {
	var out []byte
	var write func(any) error
	write = func(value any) error {
		switch v := value.(type) {
		case map[string]any:
			out = append(out, '{')
			for i, key := range slices.Sorted(maps.Keys(v)) {
				if i > 0 {
					out = append(out, ',')
				}
				name, _ := json.Marshal(key)
				out = append(append(out, name...), ':')
				if err := write(v[key]); err != nil {
					return err
				}
			}
			out = append(out, '}')
		case []any:
			out = append(out, '[')
			for i, item := range v {
				if i > 0 {
					out = append(out, ',')
				}
				if err := write(item); err != nil {
					return err
				}
			}
			out = append(out, ']')
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				return err
			}
			out = append(out, raw...)
		}
		if len(out) > apirouting.MaxProxyEventBytes {
			return errAppSyncEvent
		}
		return nil
	}
	err := write(value)
	return out, err
}

// appSyncRefusal answers a whole request before, or instead of, GraphQL data.
type appSyncRefusal struct {
	status        int
	code, message string
}

func (r *appSyncRefusal) Error() string { return r.message }

func appSyncUnserved(format string, args ...any) *appSyncRefusal {
	return &appSyncRefusal{http.StatusNotImplemented, "UnknownOperationException", fmt.Sprintf(format, args...)}
}

// appSyncTarget is what a resolver runs: a function, with the service role of
// its data source.
type appSyncTarget struct{ function, role string }

// appSyncTraffic is one consistent snapshot of everything a request needs.
type appSyncTraffic struct {
	api       row
	schema    *sdlSchema
	keyValid  bool
	resolvers map[string][2]string // Type.field -> data source, document
	sources   map[string]row
}

func (e *Engine) appSyncSnapshot(ctx context.Context, region, id, key string) (appSyncTraffic, error) {
	s := appSyncTraffic{resolvers: map[string][2]string{}, sources: map[string]row{}}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return s, err
	}
	defer tx.Rollback()
	s.api, err = findBy(tx, "appsync", region, "graphqlApi", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return s, &appSyncRefusal{http.StatusNotFound, "NotFoundException", "This Region has no GraphQL API with this ID."}
	}
	if err != nil {
		return s, err
	}
	if key != "" {
		stored, err := findBy(tx, "appsync", region, "apiKey", s.api.ID, key, "id")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return s, err
		}
		expires, ok := Number(stored.Document["expires"])
		s.keyValid = err == nil && ok && e.cfg.Now().Unix() < int64(expires)
	}
	if s.schema, err = appSyncActiveSchema(tx, s.api.ARN); err != nil {
		return s, err
	}
	sources, err := list(tx, "appsync", region, "dataSource", s.api.ID)
	if err != nil {
		return s, err
	}
	for _, source := range sources {
		s.sources[source.Name] = source
	}
	rows, err := tx.QueryContext(ctx, "SELECT type_name,field_name,data_source,document FROM aws_appsync_resolvers WHERE api=?", s.api.ARN)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var typeName, fieldName, source, document string
		if err := rows.Scan(&typeName, &fieldName, &source, &document); err != nil {
			return s, err
		}
		s.resolvers[typeName+"."+fieldName] = [2]string{source, document}
	}
	return s, rows.Err()
}

// target resolves a field to a direct Lambda resolver and refuses, by name,
// everything else that a stored resolver can ask for.
func (s *appSyncTraffic) target(typeName, fieldName string) *appSyncTarget {
	field := typeName + "." + fieldName
	stored, ok := s.resolvers[field]
	if !ok {
		return nil
	}
	document, err := appSyncDecodeResolver(stored[1])
	if err != nil {
		panic(&appSyncRefusal{http.StatusInternalServerError, "InternalFailureException", err.Error()})
	}
	source := s.sources[stored[0]].Document
	if kind := source["type"]; kind != "AWS_LAMBDA" {
		panic(appSyncUnserved("The simulator does not run the resolver of %s: its data source has the type %v, and only AWS_LAMBDA is served.", field, kind))
	}
	for _, member := range []string{"requestMappingTemplate", "responseMappingTemplate", "code"} {
		// The Developer Guide turns a mapping template off with " ".
		if text, _ := document[member].(string); strings.TrimSpace(text) != "" {
			panic(appSyncUnserved("The simulator does not run the resolver of %s: it has %s, and only direct Lambda resolvers without mapping templates or code are served.", field, member))
		}
	}
	if size, _ := Number(document["maxBatchSize"]); size > 0 {
		panic(appSyncUnserved("The simulator does not run the resolver of %s: batching (maxBatchSize) is not served.", field))
	}
	for _, member := range []string{"cachingConfig", "syncConfig"} {
		if document[member] != nil {
			panic(appSyncUnserved("The simulator does not run the resolver of %s: %s is not served.", field, member))
		}
	}
	config, _ := source["lambdaConfig"].(map[string]any)
	target := &appSyncTarget{}
	target.function, _ = config["lambdaFunctionArn"].(string)
	target.role, _ = source["serviceRoleArn"].(string)
	return target
}

// appSyncModes lists the authorization modes of an API, the default first.
func appSyncModes(api row) []string {
	modes := []string{fmt.Sprint(api.Document["authenticationType"])}
	extra, _ := api.Document["additionalAuthenticationProviders"].([]any)
	for _, item := range extra {
		provider, _ := item.(map[string]any)
		modes = append(modes, fmt.Sprint(provider["authenticationType"]))
	}
	return modes
}

// authenticate selects the authorization mode: API_KEY for a request with the
// x-api-key header, else AWS_IAM with the simulator identity of the caller.
func (s *appSyncTraffic) authenticate(key string) (string, error) {
	modes := appSyncModes(s.api)
	if !slices.Contains(modes, "API_KEY") && !slices.Contains(modes, "AWS_IAM") {
		return "", appSyncUnserved("The simulator checks only the authorization modes API_KEY and AWS_IAM; this API uses %s.", strings.Join(modes, ", "))
	}
	mode := "AWS_IAM"
	if key != "" {
		mode = "API_KEY"
	}
	if !slices.Contains(modes, mode) || mode == "API_KEY" && !s.keyValid {
		return "", &appSyncRefusal{http.StatusUnauthorized, "UnauthorizedException", "You are not authorized to make this call."}
	}
	return mode, nil
}

type appSyncRequest struct {
	query, operation string
	variables        map[string]any
}

func appSyncDecodeRequest(body []byte) (appSyncRequest, error) {
	bad := func(message string) (appSyncRequest, error) {
		return appSyncRequest{}, &appSyncRefusal{http.StatusBadRequest, "BadRequestException", message}
	}
	input, err := decodeJSONObject(body)
	if err != nil {
		return bad("The body must be one JSON object with the member query.")
	}
	out := appSyncRequest{}
	for _, name := range slices.Sorted(maps.Keys(input)) {
		ok := true
		switch value := input[name]; {
		case name == "query":
			out.query, ok = value.(string)
		case name == "operationName" && value != nil:
			out.operation, ok = value.(string)
		case name == "variables" && value != nil:
			out.variables, ok = value.(map[string]any)
		default:
			ok = value == nil
		}
		if !ok {
			return bad(fmt.Sprintf("Member %q is not supported or has the wrong type: query and operationName are strings and variables is an object.", name))
		}
	}
	if strings.TrimSpace(out.query) == "" {
		return bad("The body needs the member query.")
	}
	return out, nil
}

// appSyncContext holds the parts of the resolver context that every resolver
// of a request shares.
func (e *Engine) appSyncContext(r *http.Request, mode, principal string) (map[string]any, error) {
	all, err := apirouting.ApplicationHeaderValues(r.Header)
	if err != nil {
		return nil, &appSyncRefusal{http.StatusBadRequest, "BadRequestException", "The request headers cannot be passed to a function."}
	}
	delete(all, "x-api-key") // A credential of the caller, like Authorization.
	headers := map[string]any{}
	for name, values := range all {
		if headers[name] = values; len(values) == 1 {
			headers[name] = values[0]
		}
	}
	shared := map[string]any{"identity": nil, "prev": nil, "stash": map[string]any{}, "request": map[string]any{"headers": headers, "domainName": nil}}
	if mode == "AWS_IAM" {
		client, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			client = r.RemoteAddr
		}
		source := []string{}
		for _, address := range strings.Split(strings.Join(all["x-forwarded-for"], ","), ",") {
			if address = strings.TrimSpace(address); address != "" {
				source = append(source, address)
			}
		}
		shared["identity"] = map[string]any{"accountId": e.cfg.Account, "cognitoIdentityPoolId": nil, "cognitoIdentityId": nil, "cognitoIdentityAuthType": nil, "cognitoIdentityAuthProvider": nil,
			"sourceIp": append(source, client), "username": principal, "userArn": "arn:aws:iam::" + e.cfg.Account + ":role/" + principal}
	}
	return shared, nil
}

func appSyncWrite(w http.ResponseWriter, status int, body gqlObject) {
	raw, err := json.Marshal(body)
	if err != nil {
		status, raw = http.StatusInternalServerError, []byte(`{"errors":[{"errorType":"InternalFailureException","message":"The response could not be encoded."}]}`)
	}
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// serveAppSyncQuery answers one GraphQL request on the local endpoint of an
// API. The local token perimeter precedes it.
func (e *Engine) serveAppSyncQuery(w http.ResponseWriter, r *http.Request) bool {
	bindings := e.bySigning["appsync"]
	if len(bindings) == 0 || !strings.HasPrefix(r.URL.Path, appSyncTrafficPrefix) || restService(r) != "appsync" || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	// A request extends the write deadline of the server: it can start the
	// function runtime and then run for the whole execution time.
	deadline := time.Now().Add(appSyncStartTime + appSyncExecutionTime)
	if err := http.NewResponseController(w).SetWriteDeadline(deadline.Add(10 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		appSyncWrite(w, http.StatusInternalServerError, appSyncErrors("InternalFailureException", "The response deadline could not be configured."))
		return true
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	response, err := e.appSyncAnswer(ctx, w, r, bindings[0])
	var refusal *appSyncRefusal
	switch {
	case errors.As(err, &refusal):
		w.Header().Set("X-Amzn-ErrorType", refusal.code)
		appSyncWrite(w, refusal.status, appSyncErrors(refusal.code, refusal.message))
	case err != nil:
		w.Header().Set("X-Amzn-ErrorType", "InternalFailureException")
		appSyncWrite(w, http.StatusInternalServerError, appSyncErrors("InternalFailureException", "AWS AppSync state could not be read or its function runtime could not start."))
	default:
		appSyncWrite(w, http.StatusOK, response)
	}
	return true
}

func appSyncErrors(code, message string) gqlObject {
	return gqlObject{{"errors", []any{gqlObject{{"errorType", code}, {"message", message}}}}}
}

// appSyncInvalid is the answer to a query that the schema or the
// specification refuses: no data and one error.
func appSyncInvalid(query string, err error) (gqlObject, error) {
	entry := gqlObject{{"path", nil}, {"locations", nil}, {"message", "Validation error: " + err.Error()}}
	var invalid *gqlError
	var syntax *sdlError
	switch {
	case errors.As(err, &invalid):
		entry[1].value = gqlLocation(query, invalid.pos)
	case errors.As(err, &syntax):
		entry[2].value = "Invalid syntax: " + err.Error()
	default:
		return nil, err
	}
	return gqlObject{{"data", nil}, {"errors", []any{entry}}}, nil
}

func (e *Engine) appSyncAnswer(ctx context.Context, w http.ResponseWriter, r *http.Request, b *binding) (answer gqlObject, err error) {
	defer sdlRecover(&err) // The bound of the response refuses during execution.
	missing := &appSyncRefusal{http.StatusNotFound, "NotFoundException", "Use POST /_appsync/{region}/{apiId}/graphql in the Region of the request."}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, appSyncTrafficPrefix), "/")
	region, regionErr := e.region(r, b)
	if len(parts) != 3 || parts[2] != "graphql" || regionErr != nil || region != parts[0] {
		return nil, missing
	}
	if r.Method != http.MethodPost {
		return nil, &appSyncRefusal{http.StatusMethodNotAllowed, "BadRequestException", missing.message}
	}
	body, err := readBody(w, r, 0)
	if err != nil {
		return nil, &appSyncRefusal{http.StatusRequestEntityTooLarge, "BadRequestException", "GraphQL requests are limited to 256 KiB, the simulator's bound."}
	}
	key := r.Header.Get("X-Api-Key")
	traffic, err := e.appSyncSnapshot(ctx, region, parts[1], key)
	if err != nil {
		return nil, err
	}
	mode, err := traffic.authenticate(key)
	if err != nil {
		return nil, err
	}
	api := traffic.api.Document
	if api["visibility"] == "PRIVATE" || api["apiType"] == "MERGED" {
		return nil, appSyncUnserved("The simulator serves neither private nor merged GraphQL APIs.")
	}
	request, err := appSyncDecodeRequest(body)
	if err != nil {
		return nil, err
	}
	if traffic.schema == nil {
		return nil, &appSyncRefusal{http.StatusBadRequest, "GraphQLSchemaException", "The GraphQL API has no accepted schema."}
	}
	document, err := parseQuery(request.query)
	if err != nil {
		return appSyncInvalid(request.query, err)
	}
	plan := &gqlPlan{schema: traffic.schema, mode: mode, defaultMode: appSyncModes(traffic.api)[0], introspects: api["introspectionConfig"] != "DISABLED", target: traffic.target}
	nodes, err := plan.build(document, request.operation, request.variables)
	if err != nil {
		return appSyncInvalid(request.query, err)
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	if mode == "AWS_IAM" {
		if err := e.appSyncAuthorize(ctx, w, traffic.api.ARN, principal, nodes); err != nil {
			return nil, err
		}
	}
	shared, err := e.appSyncContext(r, mode, principal)
	if err != nil {
		return nil, err
	}
	if plan.runs {
		if e.cfg.AppSyncLambda == nil {
			return nil, appSyncUnserved("This simulator composition runs no Lambda functions.")
		}
		if err := e.cfg.AppSyncLambda.Ready(ctx); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, appSyncExecutionTime)
	defer cancel()
	depthLimit, _ := Number(api["queryDepthLimit"])
	resolverLimit, _ := Number(api["resolverCountLimit"])
	if resolverLimit == 0 {
		resolverLimit = appSyncResolverLimit
	}
	run := &gqlRun{ctx: ctx, source: request.query, depthLimit: int(depthLimit), resolverLimit: int(resolverLimit),
		call: func(ctx context.Context, n *gqlNode, source any) (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			event := maps.Clone(shared)
			info := map[string]any{"fieldName": n.name, "parentTypeName": n.parent, "variables": plan.values, "selectionSetList": []string{}, "selectionSetGraphQL": ""}
			if n.children != nil {
				left := apirouting.MaxProxyEventBytes
				list := plan.paths(n.typ.base(), n.selections, "", []string{}, &left)
				if left < 0 {
					return nil, errAppSyncEvent
				}
				var text strings.Builder
				gqlPrint(&text, n.selections, "")
				info["selectionSetList"], info["selectionSetGraphQL"] = list, text.String()
			}
			event["arguments"], event["source"], event["info"] = n.args, source, info
			raw, err := appSyncEvent(event)
			if err != nil {
				return nil, err
			}
			payload, err := e.cfg.AppSyncLambda.Invoke(ctx, AppSyncCall{Region: region, Role: n.resolver.role, Function: n.resolver.function, Event: raw})
			if err != nil {
				return nil, err
			}
			value, ok := gqlJSON(string(payload))
			if !ok {
				return nil, errors.New("the function answered no JSON")
			}
			return value, nil
		}}
	data, _ := run.object(nodes, nil, nil)
	answer = gqlObject{{"data", data}}
	if len(run.errors) > 0 {
		answer = append(answer, gqlEntry{"errors", run.errors})
	}
	return answer, nil
}

// appSyncAuthorize asks IAM for appsync:GraphQL on every root field. A field
// that is not allowed becomes an Unauthorized field error, and its resolver
// does not run. The Developer Guide's example policies name root fields only.
func (e *Engine) appSyncAuthorize(ctx context.Context, w http.ResponseWriter, api, principal string, nodes []*gqlNode) error {
	overall := ""
	for _, n := range nodes {
		if n.typ == nil {
			continue // __typename names a type of the request's own operation.
		}
		decision, err := e.cfg.Authorize(ctx, principal, "appsync:GraphQL", api+"/types/"+n.parent+"/fields/"+n.name)
		if err != nil {
			return err
		}
		if decision != "allowed" {
			n.denied = true
		}
		if overall == "" || decision != "allowed" {
			overall = decision
		}
	}
	if overall != "" {
		w.Header().Set("X-Simulator-IAM-Decision", overall)
	}
	return nil
}

// appSyncKeyValidity sets expires, rounded down to the hour, and deletes, 60
// days later, as the ApiKey and CreateApiKey references describe them.
func appSyncKeyValidity(q *request, _ *sql.Tx, r *row) error {
	const day = 24 * 60 * 60
	now := q.now().Unix()
	expires, supplied := q.input["expires"].(int64)
	if !supplied {
		if q.op.Name == "UpdateApiKey" {
			return nil
		}
		expires = now + 7*day
	}
	if expires < now+day || expires > now+365*day {
		return Failure("ApiKeyValidityOutOfBoundsException", "expires must be between 1 and 365 days from now.")
	}
	expires -= expires % 3600
	r.Document["expires"], r.Document["deletes"] = expires, expires+60*day
	return nil
}

// appSyncKeyOwner authorizes an API key operation on its GraphQL API: the
// service authorization reference lists no resource type for a key.
func appSyncKeyOwner(_ *request, own string) string {
	api, _, _ := strings.Cut(own, "/apikeys/")
	return api
}
