package aws

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// objectPart is the size of a part. The AWS Emulator accepts no request with more
// than 16 MiB.
const objectPart = 8 << 20

// objectSend sends one S3 request for an object and returns the answer.
type objectSend func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error)

// storeObject stores an object with one request or, if it is large, in parts, as
// the AWS SDKs do. It returns the last answer. An upload that fails is aborted.
func storeObject(send objectSend, headers http.Header, data []byte) ([]byte, int, error) {
	if len(data) <= objectPart {
		_, answer, status, err := send(http.MethodPut, nil, headers, data)
		return answer, status, err
	}
	_, answer, status, err := send(http.MethodPost, url.Values{"uploads": {""}}, headers, nil)
	if err != nil || status != http.StatusOK {
		return answer, status, err
	}
	var upload struct{ UploadId string }
	if xml.Unmarshal(answer, &upload) != nil || upload.UploadId == "" {
		return nil, 0, errors.New("the object store gave an upload without an ID")
	}
	answer, status, err = storeParts(send, upload.UploadId, data)
	if err != nil || status != http.StatusOK {
		_, _, _, _ = send(http.MethodDelete, url.Values{"uploadId": {upload.UploadId}}, http.Header{}, nil)
	}
	return answer, status, err
}

func storeParts(send objectSend, id string, data []byte) ([]byte, int, error) {
	type part struct {
		PartNumber int
		ETag       string
	}
	whole := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}{}
	for number := 1; len(data) > 0; number++ {
		size := min(len(data), objectPart)
		header, answer, status, err := send(http.MethodPut, url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {id}}, http.Header{}, data[:size])
		if err != nil || status != http.StatusOK {
			return answer, status, err
		}
		whole.Part, data = append(whole.Part, part{number, header.Get("ETag")}), data[size:]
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
