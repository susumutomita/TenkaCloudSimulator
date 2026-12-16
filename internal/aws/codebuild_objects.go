package aws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc64"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

var buildObjectSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

var buildHeaderValue = regexp.MustCompile(`^[ -~]+$`)
var buildObjectCRC64 = crc64.MakeTable(0x9a6c9329ac4bc9b5)

func buildObjectOperation(target string) bool {
	return target == "S3.GetObject" || target == "S3.HeadObject" || target == "S3.PutObject"
}

// The CLI sends a base64-encoded CRC64NVME for single-part uploads.
// Verify the bytes before allowing any change to the destination bucket.
func buildObjectDigest(data []byte) string {
	sum := crc64.Checksum(data, buildObjectCRC64)
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, sum))
}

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
	switch target {
	case "S3.HeadObject":
		method = "HEAD"
	case "S3.PutObject":
		action, method = "s3:PutObject", "PUT"
	case "S3.GetObject":
	default:
		return 403, denied
	}
	if core.Evaluate(policy, action, "arn:aws:s3:::"+string(path)) != "allowed" {
		return 403, denied
	}
	headers := make(http.Header)
	var body []byte
	if method == "PUT" {
		descriptor, payload, present := bytes.Cut(rest, []byte{'\n'})
		mime, digest, check := strings.Cut(string(descriptor), "\t")
		if !present || len(payload) > catalog.MaxBuildSourceBytes ||
			mime != "application/json" && mime != "application/octet-stream" && mime != "application/zip" {
			return 403, denied
		}
		if check && digest != buildObjectDigest(payload) {
			return 400, []byte("<Error><Code>BadDigest</Code></Error>")
		}
		headers.Set("Content-Type", mime)
		body = payload
	} else if len(rest) != 0 {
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
	if resp.StatusCode == 404 && method != "PUT" {
		return 404, []byte("<Error><Code>NoSuchKey</Code></Error>")
	}
	if resp.StatusCode != 200 {
		return 502, failed
	}
	if method == "HEAD" {
		// Only forward metadata required by a bounded single-part download.
		if resp.ContentLength < 0 || resp.ContentLength > catalog.MaxBuildSourceBytes {
			return 400, []byte("<Error><Code>InvalidRequest</Code></Error>")
		}
		metadata := map[string]string{"content-length": strconv.FormatInt(resp.ContentLength, 10)}
		for _, key := range []string{"last-modified", "etag", "content-type"} {
			if value := resp.Header.Get(key); value != "" {
				if len(value) > 512 || !buildHeaderValue.MatchString(value) {
					return 502, failed
				}
				metadata[key] = value
			}
		}
		out, _ := json.Marshal(metadata)
		return 200, append([]byte{0}, out...)
	}
	// Include a framing byte even for an empty successful object.
	out, err := io.ReadAll(io.LimitReader(resp.Body, catalog.MaxBuildSourceBytes+1))
	if err != nil || len(out) > catalog.MaxBuildSourceBytes {
		return 502, failed
	}
	return 200, append([]byte{0}, out...)
}
