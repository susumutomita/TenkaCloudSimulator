package aws

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

var buildObjectSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func buildObjectPath(path string) bool {
	bucket, key, ok := strings.Cut(path, "/")
	if !ok || !ValidBucket(bucket) || !validS3Key(key) {
		return false
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "." || segment == ".." || !buildObjectSegment.MatchString(segment) {
			return false
		}
	}
	return true
}

func (routes *ServiceRoutes) buildObject(ctx context.Context, region string, policy core.Policy, target string, data []byte) (int, []byte) {
	denied := []byte("<Error><Code>AccessDenied</Code></Error>")
	failed := []byte("<Error><Code>InternalError</Code></Error>")
	path, rest, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || !buildObjectPath(string(path)) {
		return 403, denied
	}
	action, method := "s3:GetObject", "GET"
	headers := make(http.Header)
	var body []byte
	if target == "S3.PutObject" {
		action, method = "s3:PutObject", "PUT"
		mime, payload, present := bytes.Cut(rest, []byte{'\n'})
		if !present || len(payload) > catalog.MaxBuildSourceBytes ||
			string(mime) != "application/json" && string(mime) != "application/octet-stream" && string(mime) != "application/zip" {
			return 403, denied
		}
		headers.Set("Content-Type", string(mime))
		body = payload
	} else if target != "S3.GetObject" || len(rest) != 0 {
		return 403, denied
	}
	if core.Evaluate(policy, action, "arn:aws:s3:::"+string(path)) != "allowed" {
		return 403, denied
	}
	now := time.Now().UTC()
	date := now.Format("20060102")
	scope := sdkSignature{service: "s3", region: region, date: date, scope: date + "/" + region + "/s3/aws4_request", headers: "x-amz-date"}
	if method == "PUT" {
		scope.headers = "content-type;x-amz-date"
	}
	headers.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	resp, err := routes.emulator.send(ctx, scope, method, "/"+string(path), "", headers, body)
	if err != nil {
		return 502, failed
	}
	defer resp.Body.Close()
	if location := resp.Header.Get("X-Amz-Bucket-Region"); location != "" && location != region {
		return 403, denied
	}
	if resp.StatusCode == 404 && method == "GET" {
		return 404, []byte("<Error><Code>NoSuchKey</Code></Error>")
	}
	if resp.StatusCode != 200 {
		return 502, failed
	}
	// Include a framing byte even for an empty successful object.
	out, err := io.ReadAll(io.LimitReader(resp.Body, catalog.MaxBuildSourceBytes+1))
	if err != nil || len(out) > catalog.MaxBuildSourceBytes {
		return 502, failed
	}
	return 200, append([]byte{0}, out...)
}
