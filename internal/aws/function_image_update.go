package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// In the AWS Emulator, a function with a container image is a small Node.js
// function, so UpdateFunctionCode refuses an image for it. Tenka sends the
// request again then, with the code of the same Node.js function for the new
// image. The emulator has checked the caller's permission before it refuses.

var functionCodePath = regexp.MustCompile(`^/2015-03-31/functions/(?:(?:arn:aws:lambda:[a-z0-9-]+:)?[0-9]{12}:function:)?([A-Za-z0-9_-]{1,64})/code$`)

// changesCode reports whether a request can name another image.
func (s *stackProvisioner) changesCode(r *http.Request, service string) bool {
	return s != nil && s.images != nil && s.egress != nil && service == "lambda" && r.Method == http.MethodPut && r.URL.RawQuery == "" &&
		r.ContentLength > 0 && r.ContentLength <= repeatedBody && functionCodePath.MatchString(r.URL.Path)
}

// changeImage looks at the answer to a request, and sends another one if the
// emulator refused an image for the stand-in of a container image.
func (s *stackProvisioner) changeImage(ctx context.Context, r *http.Request, sig sdkSignature, body []byte, answer *http.Response, send func([]byte) (*http.Response, error)) (*http.Response, error) {
	if !s.changesCode(r, sig.service) || answer.StatusCode != http.StatusBadRequest || !strings.HasPrefix(answer.Header.Get("X-Amzn-ErrorType"), "InvalidParameterValueException") {
		return answer, nil
	}
	var fields map[string]json.RawMessage
	var uri string
	if json.Unmarshal(body, &fields) != nil || json.Unmarshal(fields["ImageUri"], &uri) != nil || uri == "" {
		return answer, nil
	}
	for _, other := range []string{"ZipFile", "S3Bucket", "S3Key", "S3ObjectVersion"} {
		if fields[other] != nil {
			return answer, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, relayDeadline)
	defer cancel()
	name := functionCodePath.FindStringSubmatch(r.URL.Path)[1]
	present, architectures, err := s.emulator.presentStandIn(ctx, sig.region, name)
	if err != nil {
		log.Printf("cannot change the image of the function %s: it %v", name, err)
		return answer, nil
	}
	_ = json.Unmarshal(fields["Architectures"], &architectures)
	if len(architectures) != 1 {
		return answer, nil
	}
	account, err := s.emulator.account(ctx, sig.region)
	if err != nil {
		return nil, err
	}
	image, err := s.emulator.findImage(ctx, uri, account, architectures[0])
	if err != nil {
		message, _ := json.Marshal(map[string]string{"Type": "User", "message": fmt.Sprintf("Source image %s is not valid: %v. Provide a valid source image.", uri, err)})
		_ = answer.Body.Close()
		answer.Body, answer.ContentLength = io.NopCloser(bytes.NewReader(message)), int64(len(message))
		answer.Header.Set("Content-Length", strconv.Itoa(len(message)))
		return answer, nil
	}
	s.images.copy(image)
	var archive bytes.Buffer
	files := zip.NewWriter(&archive)
	file, _ := files.Create("index.js") // A buffer takes everything.
	_, _ = io.WriteString(file, provision.StandInCode(present.config, provision.ImagePin{Name: uri, Image: image.pinned}))
	_ = files.Close()
	delete(fields, "ImageUri")
	fields["ZipFile"], _ = json.Marshal(archive.Bytes())
	changed, _ := json.Marshal(fields)
	_ = answer.Body.Close()
	return send(changed)
}

// presentStandIn reads the stand-in that a function is now.
func (e *localEmulator) presentStandIn(ctx context.Context, region, name string) (standIn, []string, error) {
	var out struct {
		Configuration struct {
			CodeSha256    string
			Architectures []string
		}
		Code struct{ Location string }
	}
	data, status, err := e.rest(ctx, region, "lambda", http.MethodGet, "/2015-03-31/functions/"+name, nil, nil)
	if err != nil {
		return standIn{}, nil, err
	}
	if status != http.StatusOK || json.Unmarshal(data, &out) != nil {
		return standIn{}, nil, fmt.Errorf("has no description in the AWS Emulator: status %d", status)
	}
	code, err := e.standIn(ctx, out.Code.Location, out.Configuration.CodeSha256)
	return code, out.Configuration.Architectures, err
}
