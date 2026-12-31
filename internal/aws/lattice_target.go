package aws

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LatticeLambda lets the LAMBDA target groups of VPC Lattice use the native
// Lambda functions. gateway is read per request.
func LatticeLambda(gateway func() *Gateway) *catalog.LatticeLambda {
	return &catalog.LatticeLambda{Permit: latticePermit, Forward: func(w http.ResponseWriter, r *http.Request, f catalog.LatticeForward) (int, string) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, elbEventBytes))
		if err != nil {
			return 413, "Request body exceeds the local 256 KiB Lambda event limit."
		}
		event, err := latticeEvent(r, f, body)
		if err != nil {
			return 400, "Request headers, query or body cannot form a bounded Lambda event."
		}
		return gateway().serveLambdaTarget(w, r, f.Region, lambdaLatticePrincipal, f.GroupARN, f.Function, event, 0)
	}}
}

// latticePermit adds the statement VPC Lattice adds "to your Lambda function
// policy on your behalf" when a function is registered. Without mayAdd it does
// not tell a missing function from a missing statement.
func latticePermit(ctx context.Context, tx *sql.Tx, region, function, group string, mayAdd bool) error {
	name, err := elbFunctionName(region, function)
	if err != nil {
		return &catalog.LatticeTargetProblem{Message: "A Lambda target is the unqualified ARN of a function of this Region and account."}
	}
	var refused ssmFailure
	policy, _, err := lambdaPolicyRead(ctx, tx, region, name)
	if err != nil && !errors.As(err, &refused) {
		return err
	}
	if err == nil && lambdaPolicyAllows(policy, region, name, lambdaLatticePrincipal, group) {
		return nil
	}
	if !mayAdd {
		return catalog.ErrLatticePermission
	}
	if err == nil {
		_, err = addTx(ctx, tx, region, name, "vpc-lattice-"+group[strings.LastIndex(group, "/")+1:], lambdaGrant{Principal: lambdaLatticePrincipal, Action: "lambda:InvokeFunction", SourceARN: group}, "")
	}
	if errors.As(err, &refused) {
		return &catalog.LatticeTargetProblem{Message: "The Lambda function cannot be registered: " + refused.message}
	}
	return err
}

// plainLambdaBody reports the content types whose body VPC Lattice and a
// function URL send to a function as is; they Base64 encode every other one.
func plainLambdaBody(contentType string) bool {
	kind, _, _ := strings.Cut(contentType, ";")
	kind = strings.ToLower(strings.TrimSpace(kind))
	return strings.HasPrefix(kind, "text/") || slices.Contains([]string{"application/json", "application/xml", "application/javascript"}, kind)
}

// latticeEvent builds the documented V1 or V2 event of a LAMBDA target group.
func latticeEvent(r *http.Request, f catalog.LatticeForward, body []byte) ([]byte, error) {
	headers, err := apirouting.ApplicationHeaderValues(r.Header)
	if err != nil {
		return nil, err
	}
	query, err := rawQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	headers["host"] = []string{f.Domain}
	headers["x-forwarded-for"] = []string{forwardedFor(r, strings.Join(headers["x-forwarded-for"], ", "))}
	path, text := f.Path, string(body)
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	encoded := len(body) > 0 && (!plainLambdaBody(r.Header.Get("Content-Type")) || !utf8.Valid(body))
	if encoded {
		text = base64.StdEncoding.EncodeToString(body)
	}
	var event map[string]any
	if f.EventVersion == "V2" {
		identity := map[string]string{"sourceVpcArn": "arn:aws:ec2:" + f.Region + ":000000000000:vpc/" + f.VPC}
		if f.Caller != "" {
			identity["type"], identity["principal"] = "AWS_IAM", "arn:aws:iam::000000000000:role/"+f.Caller
		}
		event = map[string]any{"version": "2.0", "path": path, "method": r.Method, "headers": headers, "queryStringParameters": query, "body": text, "isBase64Encoded": encoded,
			"requestContext": map[string]any{"serviceNetworkArn": f.NetworkARN, "serviceArn": f.ServiceARN, "targetGroupArn": f.GroupARN, "identity": identity,
				"region": f.Region, "timeEpoch": strconv.FormatInt(f.Epoch, 10)}}
	} else {
		joined := map[string]string{}
		for name, values := range headers {
			joined[name] = strings.Join(values, ", ")
		}
		event = map[string]any{"raw_path": path, "method": r.Method, "headers": joined, "query_string_parameters": lastValues(query), "body": text, "is_base64_encoded": encoded}
	}
	data, err := json.Marshal(event)
	if err != nil || len(data) > elbEventBytes {
		return nil, errors.New("encoded VPC Lattice event exceeds the local Lambda event limit")
	}
	return data, nil
}
