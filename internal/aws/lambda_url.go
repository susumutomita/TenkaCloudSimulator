package aws

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
)

// The paths of the API of function URLs, and of the URLs themselves: AWS serves
// https://{id}.lambda-url.{region}.on.aws/{path}, this simulator
// /_lambda-url/{region}/{id}/{path} on its own port.
const (
	lambdaURLAPI     = "/2021-10-31/functions"
	lambdaURLTraffic = "/_lambda-url/"
)

var lambdaURLID = regexp.MustCompile(`^[a-z0-9]{32}$`)

var errLambdaURLForbidden = errors.New("the resource policy of the function does not let everyone use its URL")

// LambdaURL is the public URL of one function. Every one has AuthType NONE and
// InvokeMode BUFFERED.
type LambdaURL struct{ ID, Region, Function, Created string }

func (u LambdaURL) domain() string { return u.ID + ".lambda-url." + u.Region + ".on.aws" }

func (u LambdaURL) address() string { return "https://" + u.domain() + "/" }

func (u LambdaURL) configuration() map[string]any {
	return map[string]any{"FunctionUrl": u.address(), "FunctionArn": lambdaARN(u.Region, u.Function), "AuthType": "NONE", "InvokeMode": "BUFFERED", "CreationTime": u.Created}
}

// checkLambdaURL refuses the settings of a URL that this simulator cannot serve.
func checkLambdaURL(authType, invokeMode string) error {
	switch {
	case authType == "AWS_IAM":
		return apiFailure("NotImplementedException", "A local function URL cannot check signatures: only AuthType NONE is supported.")
	case invokeMode == "RESPONSE_STREAM":
		return apiFailure("NotImplementedException", "A local function URL cannot stream: only InvokeMode BUFFERED is supported.")
	case authType != "NONE" || invokeMode != "" && invokeMode != "BUFFERED":
		return apiFailure("InvalidParameterValueException", "Use AuthType NONE and InvokeMode BUFFERED.")
	}
	return nil
}

func createLambdaURLTx(ctx context.Context, tx *sql.Tx, region, function, id string) (LambdaURL, error) {
	u := LambdaURL{ID: id, Region: region, Function: function, Created: time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}
	var functions, urls int
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM aws_lambda_functions WHERE region=? AND name=?),(SELECT count(*) FROM aws_lambda_urls WHERE region=? AND function_name=?)", region, function, region, function).Scan(&functions, &urls); err != nil {
		return u, err
	}
	if functions == 0 {
		return u, apiFailure("ResourceNotFoundException", "Function not found.")
	}
	if urls != 0 {
		return u, apiFailure("ResourceConflictException", "FunctionUrlConfig exists for this Lambda function.")
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO aws_lambda_urls(id,region,function_name,created) VALUES(?,?,?,?)", u.ID, u.Region, u.Function, u.Created)
	return u, err
}

func deleteLambdaURL(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, region, function string) (found bool, err error) {
	result, err := db.ExecContext(ctx, "DELETE FROM aws_lambda_urls WHERE region=? AND function_name=?", region, function)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

// readLambdaURL finds a URL by its "id" or by its "function_name".
func readLambdaURL(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, region, column, value string) (LambdaURL, error) {
	u := LambdaURL{Region: region}
	err := db.QueryRowContext(ctx, "SELECT id,function_name,created FROM aws_lambda_urls WHERE region=? AND "+column+"=?", region, value).Scan(&u.ID, &u.Function, &u.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return u, apiFailure("ResourceNotFoundException", "The resource you requested does not exist.")
	}
	return u, err
}

// serveLambdaURLConfig answers {name}/url of the API of 2021-10-31.
func (g *Gateway) serveLambdaURLConfig(w http.ResponseWriter, r *http.Request, region, name string, authorize func(action, resource string) bool) {
	resource := lambdaARN(region, name)
	switch r.Method {
	case "GET":
		if !authorize("lambda:GetFunctionUrlConfig", resource) {
			return
		}
		u, err := readLambdaURL(r.Context(), g.Lambdas.db, region, "function_name", name)
		if err != nil {
			lambdaError(w, err)
			return
		}
		configuration := u.configuration()
		configuration["LastModifiedTime"] = u.Created
		lambdaJSON(w, 200, configuration)
	case "POST":
		if !authorize("lambda:CreateFunctionUrlConfig", resource) {
			return
		}
		var input struct{ AuthType, InvokeMode string }
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
		if err != nil || !iamTrustFields(data, "AuthType", "InvokeMode") || iamStrictJSON(data, &input) != nil {
			lambdaError(w, apiFailure("InvalidParameterValueException", "Use AuthType and InvokeMode. Cors is not supported."))
			return
		}
		if err = checkLambdaURL(input.AuthType, input.InvokeMode); err != nil {
			lambdaError(w, err)
			return
		}
		u, err := g.Lambdas.createURL(r.Context(), region, name)
		if err != nil {
			lambdaError(w, err)
			return
		}
		lambdaJSON(w, 201, u.configuration())
	case "DELETE":
		if !authorize("lambda:DeleteFunctionUrlConfig", resource) {
			return
		}
		found, err := deleteLambdaURL(r.Context(), g.Lambdas.db, region, name)
		if err == nil && !found {
			err = apiFailure("ResourceNotFoundException", "The resource you requested does not exist.")
		}
		if err != nil {
			lambdaError(w, err)
			return
		}
		lambdaJSON(w, 204, nil)
	default:
		lambdaError(w, apiFailure("NotImplementedException", "This function URL operation is not implemented."))
	}
}

func (s *LambdaStore) createURL(ctx context.Context, region, function string) (LambdaURL, error) {
	id, err := s3NewID()
	if err != nil {
		return LambdaURL{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LambdaURL{}, err
	}
	defer tx.Rollback()
	u, err := createLambdaURLTx(ctx, tx, region, function, id)
	if err != nil {
		return LambdaURL{}, err
	}
	return u, tx.Commit()
}

func isLambdaURL(r *http.Request) bool {
	return r.Header.Get("X-Simulator-Service") == "" && strings.HasPrefix(r.URL.Path, lambdaURLTraffic)
}

// serveLambdaURL answers one request to a function URL. AWS lets everyone in
// only if the resource policy of the function allows it, for both actions.
func (g *Gateway) serveLambdaURL(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, kind, message string) {
		if kind != "" {
			w.Header().Set("X-Amzn-ErrorType", kind)
		}
		lambdaJSON(w, status, map[string]string{"Message": message})
	}
	region, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), lambdaURLTraffic), "/")
	id, path, _ := strings.Cut(rest, "/")
	if g.Lambdas == nil || !slices.Contains(Regions, region) || !lambdaURLID.MatchString(id) || !apiHTTPMethod(r.Method) || r.Method == "ANY" {
		refuse(400, "", "Use an HTTP method and /_lambda-url/{region}/{url-id}/{path}.")
		return
	}
	const missing = "This simulator has no such function URL."
	u, err := readLambdaURL(r.Context(), g.Lambdas.db, region, "id", id)
	if serviceMissing(err) {
		refuse(404, "", missing)
		return
	}
	if err != nil {
		refuse(500, "", "Internal Server Error")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, apirouting.MaxProxyEventBytes))
	if err != nil {
		refuse(413, "", "A request to a local function URL may have at most 256 KiB.")
		return
	}
	event, err := lambdaURLEvent(r, u, "/"+path, body, time.Now().UTC())
	if err != nil {
		refuse(400, "", "The request cannot form a local Lambda event: "+err.Error()+".")
		return
	}
	ctx, cancel, err := lambdaAnswerDeadline(w, r)
	if err != nil {
		refuse(500, "", "Internal Server Error")
		return
	}
	defer cancel()
	result, err := g.runLambda(ctx, region, u.Function, event, lambdaBounds{}, func(tx *sql.Tx) error {
		// The URL can be gone by the time the whole body is here.
		if _, err := readLambdaURL(ctx, tx, region, "id", id); err != nil {
			return err
		}
		policy, _, err := lambdaPolicyRead(ctx, tx, region, u.Function)
		if err == nil && !lambdaPolicyAllowsURL(policy, region, u.Function) {
			err = errLambdaURLForbidden
		}
		return err
	})
	if serviceMissing(err) {
		refuse(404, "", missing)
		return
	}
	if errors.Is(err, errLambdaURLForbidden) {
		refuse(403, "AccessDeniedException", "Forbidden. The resource policy of the function must allow both lambda:InvokeFunctionUrl and lambda:InvokeFunction.")
		return
	}
	if err != nil && errors.Is(elbTargetError(err, errELBTargetFailed, errLambdaStopped), errELBInternal) {
		refuse(500, "", "Internal Server Error")
		return
	}
	var response apirouting.ProxyResponse
	if err == nil && !result.FunctionError {
		response, err = lambdaURLResponse(result.Payload)
	}
	if err != nil || result.FunctionError {
		refuse(502, "", "Internal Server Error")
		return
	}
	for name, values := range apirouting.DownloadHeaders(response) {
		w.Header()[name] = values
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.WriteString(w, response.Body)
}

// lambdaURLEvent builds the event in payload format 2.0. As in every event of
// this simulator, cookies and local credentials stay out of it.
// https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html
func lambdaURLEvent(r *http.Request, u LambdaURL, path string, body []byte, now time.Time) ([]byte, error) {
	all, err := apirouting.ApplicationHeaderValues(r.Header)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	for name, values := range all {
		headers[name] = strings.Join(values, ",")
	}
	source := forwardedFor(r, "")
	headers["host"], headers["x-forwarded-for"], headers["x-forwarded-proto"], headers["x-forwarded-port"] = u.domain(), forwardedFor(r, headers["x-forwarded-for"]), "https", "443"
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errors.New("the query needs & between its fields and valid percent-encoding")
	}
	event := map[string]any{"version": "2.0", "routeKey": "$default", "rawPath": path, "rawQueryString": r.URL.RawQuery, "headers": headers, "isBase64Encoded": false,
		"requestContext": map[string]any{"accountId": "anonymous", "apiId": u.ID, "domainName": u.domain(), "domainPrefix": u.ID, "requestId": fmt.Sprintf("TCSIMURL%016x", sequence.Add(1)),
			"routeKey": "$default", "stage": "$default", "time": now.Format("02/Jan/2006:15:04:05 -0700"), "timeEpoch": now.UnixMilli(),
			"http": map[string]string{"method": r.Method, "path": path, "protocol": r.Proto, "sourceIp": source, "userAgent": r.UserAgent()}}}
	if len(query) > 0 {
		joined := map[string]string{}
		for name, values := range query {
			joined[name] = strings.Join(values, ",")
			if !utf8.ValidString(name) || !utf8.ValidString(joined[name]) {
				return nil, errors.New("the query is not UTF-8")
			}
		}
		event["queryStringParameters"] = joined
	}
	if len(body) > 0 && plainLambdaBody(r.Header.Get("Content-Type")) && utf8.Valid(body) {
		event["body"] = string(body)
	} else if len(body) > 0 {
		event["body"], event["isBase64Encoded"] = base64.StdEncoding.EncodeToString(body), true
	}
	data, err := json.Marshal(event)
	if err != nil || len(data) > apirouting.MaxProxyEventBytes {
		return nil, errors.New("it exceeds 256 KiB")
	}
	return data, nil
}

// lambdaURLResponse reads the answer of a function in payload format 2.0. JSON
// without a statusCode is the body of a 200. Cookies are checked, but like
// Set-Cookie they do not reach the origin of the console.
func lambdaURLResponse(payload []byte) (apirouting.ProxyResponse, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields["statusCode"] == nil {
		return apirouting.ProxyResponse{StatusCode: 200, Body: string(payload)}, nil
	}
	var cookies []string
	if raw, ok := fields["cookies"]; ok && json.Unmarshal(raw, &cookies) != nil {
		return apirouting.ProxyResponse{}, errors.New("cookies must be a list of strings")
	}
	delete(fields, "cookies")
	encoded := string(fields["isBase64Encoded"]) == "true"
	if encoded {
		delete(fields, "isBase64Encoded")
	}
	known, err := json.Marshal(fields)
	if err != nil {
		return apirouting.ProxyResponse{}, err
	}
	response, err := apirouting.ParseProxyResponse(known)
	if err != nil || response.MultiValueHeaders != nil {
		return apirouting.ProxyResponse{}, errors.New("the function did not answer in payload format 2.0")
	}
	if encoded {
		body, err := base64.StdEncoding.DecodeString(response.Body)
		if err != nil {
			return apirouting.ProxyResponse{}, err
		}
		response.Body = string(body)
	}
	return response, nil
}
