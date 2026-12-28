package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
)

// lambdaListPage is the first page size that ListObjectsV2 tries for a function.
// One exchange with a function is bounded, so a listing comes in several and the
// SDK shim joins them to the page that the function asked for.
const lambdaListPage = 200

// lambdaS3Bucket serves the operations of a function on many objects at once.
func (g *Gateway) lambdaS3Bucket(ctx context.Context, headers http.Header, operation string, raw json.RawMessage) json.RawMessage {
	invalid := func(message string) json.RawMessage { return bridgeFailure("InvalidRequest", message, 400) }
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	serve := func(method, bucket string, query url.Values, body []byte, limit int) *capabilityResponse {
		w := &capabilityResponse{header: make(http.Header), limit: limit}
		target := url.URL{Scheme: "http", Host: "simulator.invalid", Path: "/" + bucket, RawQuery: query.Encode()}
		r, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return w
		}
		r.Header = headers
		g.serveS3(w, r)
		return w
	}
	if operation == "DeleteObjects" {
		var input struct {
			Bucket string
			Delete struct {
				XMLName xml.Name `xml:"Delete" json:"-"`
				Objects []struct {
					Key       string
					VersionId *string `xml:",omitempty"`
				} `xml:"Object"`
				Quiet bool
			}
		}
		if decoder.Decode(&input) != nil || !ValidBucket(input.Bucket) {
			return invalid("DeleteObjects takes Bucket and Delete with Objects (Key, VersionId) and Quiet.")
		}
		for _, object := range input.Delete.Objects {
			// XML would carry another character in its place, and name another object.
			if !validText(object.Key) || object.VersionId != nil && !validText(*object.VersionId) {
				return invalid("An object key or version ID has a control character.")
			}
		}
		document, err := xml.Marshal(input.Delete)
		if err != nil {
			return bridgeFailure("ServiceException", "The request cannot be written.", 500)
		}
		sum := sha256.Sum256(document)
		headers.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sum[:]))
		// The objects are gone when the answer is written, so it has to fit.
		w := serve(http.MethodPost, input.Bucket, url.Values{"delete": {""}}, document, 1<<20)
		if w.code >= 300 {
			return s3BridgeFailure(w)
		}
		var output struct {
			Deleted []s3DeletedObject
			Errors  []s3DeleteError `xml:"Error"`
		}
		if xml.Unmarshal(w.body.Bytes(), &output) != nil {
			return bridgeFailure("ServiceException", "Invalid local service response.", 500)
		}
		result := map[string]any{}
		if len(output.Deleted) != 0 {
			result["Deleted"] = output.Deleted
		}
		if len(output.Errors) != 0 {
			result["Errors"] = output.Errors
		}
		return s3BridgeResult(w, result)
	}
	var input struct {
		Bucket, Prefix, Delimiter, ContinuationToken, StartAfter string
		MaxKeys                                                  *int
	}
	if decoder.Decode(&input) != nil || !ValidBucket(input.Bucket) {
		return invalid("ListObjectsV2 takes Bucket, Prefix, Delimiter, MaxKeys, ContinuationToken and StartAfter.")
	}
	query := url.Values{"list-type": {"2"}}
	for name, value := range map[string]string{"prefix": input.Prefix, "delimiter": input.Delimiter, "continuation-token": input.ContinuationToken, "start-after": input.StartAfter} {
		if value != "" {
			query.Set(name, value)
		}
	}
	page := lambdaListPage
	if input.MaxKeys != nil && *input.MaxKeys <= page {
		page = *input.MaxKeys
	} else if input.MaxKeys != nil && *input.MaxKeys > 1000 {
		return bridgeFailure("InvalidArgument", "max-keys must be between 0 and 1000.", 400)
	}
	for ; ; page /= 2 { // Long keys: S3 may also answer with fewer than it was asked for.
		query.Set("max-keys", strconv.Itoa(page))
		w := serve(http.MethodGet, input.Bucket, query, nil, 0)
		if !w.exceeded || page <= 1 {
			if w.code >= 300 {
				return s3BridgeFailure(w)
			}
			// A key can also be longer in JSON than it was in XML.
			if result := lambdaListing(w); len(result) <= capabilityBytes || page <= 1 {
				return result
			}
		}
	}
}

// lambdaListing is a page of ListObjectsV2 in the form of the SDK.
func lambdaListing(w *capabilityResponse) json.RawMessage {
	var output struct {
		Name, Prefix, Delimiter, ContinuationToken, NextContinuationToken, StartAfter string
		KeyCount                                                                      int
		IsTruncated                                                                   bool
		Contents                                                                      []listedObject
		CommonPrefixes                                                                []commonPrefix
	}
	if xml.Unmarshal(w.body.Bytes(), &output) != nil {
		return bridgeFailure("ServiceException", "Invalid local service response.", 500)
	}
	result := map[string]any{"Name": output.Name, "Prefix": output.Prefix, "KeyCount": output.KeyCount, "IsTruncated": output.IsTruncated}
	for name, value := range map[string]string{"Delimiter": output.Delimiter, "ContinuationToken": output.ContinuationToken, "NextContinuationToken": output.NextContinuationToken, "StartAfter": output.StartAfter} {
		if value != "" {
			result[name] = value
		}
	}
	if len(output.Contents) != 0 {
		result["Contents"] = output.Contents
	}
	if len(output.CommonPrefixes) != 0 {
		result["CommonPrefixes"] = output.CommonPrefixes
	}
	return s3BridgeResult(w, result)
}

func s3BridgeResult(w *capabilityResponse, result map[string]any) json.RawMessage {
	result["ResponseMetadata"] = map[string]int{"HTTPStatusCode": w.code}
	return bridgeResult(result)
}

func s3BridgeFailure(w *capabilityResponse) json.RawMessage {
	var failure struct{ Code, Message string }
	if xml.Unmarshal(w.body.Bytes(), &failure) != nil || failure.Code == "" {
		failure.Code, failure.Message = "ServiceException", "Local service operation failed."
	}
	return bridgeFailure(failure.Code, failure.Message, w.code)
}
