package aws

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// objectPart is the size of a part. The AWS Emulator accepts no request with more
// than emulatorBody.
const (
	objectPart   = 8 << 20
	emulatorBody = 16 << 20
)

// objectSend sends one S3 request for an object and returns the answer.
type objectSend func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error)

// storeObject stores an object with one request or, if it is large, in parts, as
// the AWS SDKs do. It returns the last answer. An upload that fails is aborted.
func storeObject(send objectSend, headers http.Header, data []byte) ([]byte, int, error) {
	if len(data) <= objectPart {
		_, answer, status, err := send(http.MethodPut, nil, headers, data)
		return answer, status, err
	}
	return storeInParts(send, headers, bytes.NewReader(data), int64(len(data)))
}

// storeInParts stores an object of a known size while it reads the content. The
// object appears only after the content has ended without an error.
func storeInParts(send objectSend, headers http.Header, content io.Reader, size int64) ([]byte, int, error) {
	_, answer, status, err := send(http.MethodPost, url.Values{"uploads": {""}}, headers, nil)
	if err != nil || status != http.StatusOK {
		return answer, status, err
	}
	var upload struct{ UploadId string }
	if xml.Unmarshal(answer, &upload) != nil || upload.UploadId == "" {
		return nil, 0, errors.New("the object store gave an upload without an ID")
	}
	answer, status, err = storeParts(send, upload.UploadId, content, size)
	if err != nil || status != http.StatusOK {
		_, _, _, _ = send(http.MethodDelete, url.Values{"uploadId": {upload.UploadId}}, http.Header{}, nil)
	}
	return answer, status, err
}

func storeParts(send objectSend, id string, content io.Reader, size int64) ([]byte, int, error) {
	type part struct {
		PartNumber int
		ETag       string
	}
	whole := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}{}
	for number := 1; size > 0; number++ {
		data := make([]byte, objectPart)[:min(size, objectPart)]
		if _, err := io.ReadFull(content, data); err != nil {
			return nil, 0, fmt.Errorf("the content of the object is incomplete: %w", err)
		}
		header, answer, status, err := send(http.MethodPut, url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {id}}, http.Header{}, data)
		if err != nil || status != http.StatusOK {
			return answer, status, err
		}
		whole.Part, size = append(whole.Part, part{number, header.Get("ETag")}), size-int64(len(data))
	}
	// Only its end tells whether the content is what the caller signed.
	if n, err := io.ReadFull(content, make([]byte, 1)); n != 0 || err != io.EOF {
		return nil, 0, errors.Join(errors.New("the content of the object does not end as stated"), err)
	}
	body, err := xml.Marshal(whole)
	if err != nil {
		return nil, 0, err
	}
	_, answer, status, err := send(http.MethodPost, url.Values{"uploadId": {id}}, http.Header{}, body)
	// S3 can answer 200 and then report a failure.
	var failure struct{ XMLName xml.Name }
	if err == nil && status == http.StatusOK && xml.Unmarshal(answer, &failure) == nil && failure.XMLName.Local == "Error" {
		status = http.StatusInternalServerError
	}
	return answer, status, err
}

// wholeObject are the headers for which an object must stay one request: Amazon S3
// computes a checksum of the content, or needs the caller's key for each part.
var wholeObject = []string{"content-md5", "x-amz-checksum-", "x-amz-copy-source", "x-amz-sdk-checksum-algorithm", "x-amz-server-side-encryption-customer-", "x-amz-trailer", "x-amz-write-offset-bytes"}

// tooLarge reports whether a request stores one object that the AWS Emulator
// refuses only for its size, although Amazon S3 takes up to 5 GiB, and that Tenka
// can store in parts.
func tooLarge(r *http.Request, sig sdkSignature) bool {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if sig.service != "s3" || r.Method != http.MethodPut || r.ContentLength <= emulatorBody || bucket == "" || key == "" ||
		r.URL.RawQuery != "" && r.URL.RawQuery != "x-id=PutObject" || payload == "" || payload == unsignedTrailer {
		return false
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		if slices.ContainsFunc(wholeObject, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			return false
		}
	}
	return true
}

// relayInParts stores the object of one request in parts and answers as for one
// request. The signature of the request has been verified. as signs the parts.
func (e *localEmulator) relayInParts(ctx context.Context, r *http.Request, sig sdkSignature, as signer) (*http.Response, error) {
	described, always, last := http.Header{}, http.Header{}, http.Header{}
	signed := strings.Split(sig.headers, ";")
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		switch {
		case lower == "content-encoding":
			described[name] = values
		case !slices.Contains(signed, lower) && !strings.HasPrefix(lower, "if-"):
		case lower == "x-amz-expected-bucket-owner" || lower == "x-amz-request-payer":
			always[name] = values
		case lower == "if-match" || lower == "if-none-match":
			last[name] = values
		case slices.Contains([]string{"x-amz-date", "x-amz-content-sha256", "x-amz-security-token", "x-amz-user-agent"}, lower):
		case strings.HasPrefix(lower, "x-amz-") || lower == "content-type" || slices.Contains(objectMetadata, lower):
			described[name] = values
		}
	}
	var header http.Header
	answer, status, err := storeInParts(func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error) {
		ctx, headers, by := ctx, headers.Clone(), as
		for name, values := range always {
			headers[name] = values
		}
		switch {
		case method == http.MethodDelete:
			// The caller may be unable to abort, or gone.
			by = signer{e.key, e.secret, ""}
			late, done := context.WithTimeout(context.WithoutCancel(ctx), relayDeadline)
			defer done()
			ctx = late
		case method == http.MethodPost && query.Has("uploadId"):
			for name, values := range last {
				headers[name] = values
			}
		}
		response, err := e.signedWith(ctx, by, sig.region, "s3", method, r.URL.Path, query, headers, body)
		data, status, err := readEmulatorObject(response, err, routeObjectLimit)
		if err != nil {
			return nil, nil, 0, err
		}
		if method != http.MethodDelete {
			header = response.Header
		}
		return response.Header, data, status, nil
	}, described, r.Body, r.ContentLength)
	if err != nil {
		return nil, err
	}
	header = header.Clone()
	header.Del("Content-Length")
	if status == http.StatusOK {
		var whole struct{ ETag string }
		if xml.Unmarshal(answer, &whole) != nil || whole.ETag == "" {
			return nil, errors.New("the object store gave an object without an ETag")
		}
		header.Set("ETag", whole.ETag)
		header.Del("Content-Type")
		answer = nil
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(answer)), ContentLength: int64(len(answer))}, nil
}
