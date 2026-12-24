package aws

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func multipartIntent(q url.Values) bool {
	for _, k := range []string{"uploads", "uploadId", "partNumber", "max-parts", "part-number-marker", "max-uploads", "upload-id-marker"} {
		if q.Has(k) {
			return true
		}
	}
	return false
}
func mpInteger(q url.Values, key string, fallback, max int) (int, error) {
	if !q.Has(key) {
		return fallback, nil
	}
	n, err := strconv.Atoi(q.Get(key))
	if err != nil || n < 0 || n > max {
		return 0, core.Fail("InvalidArgument", "Invalid "+key+".")
	}
	return n, nil
}

// s3RecordShape is a request document <root><record><field>text</field>…, with
// option elements of its own beside the records.
type s3RecordShape struct {
	root, record    string
	limit, text     int
	fields, options map[string]bool
}

// s3XMLRecords parses the exact supported grammar, rejecting unknown or
// duplicate fields, trailing documents, DTDs and wrong namespaces. Records and
// the text of a field are bounded before they are kept.
func s3XMLRecords(body []byte, shape s3RecordShape) (records []map[string]string, options map[string]string, err error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	closed := false
	options = map[string]string{}
	var fields map[string]string
	field := ""
	invalid := func() ([]map[string]string, map[string]string, error) {
		return nil, nil, core.Fail("MalformedXML", "Expected "+shape.root+" with "+shape.record+" elements and their supported members only.")
	}
	open := func(name string, into map[string]string) bool {
		if _, duplicate := into[name]; duplicate {
			return false
		}
		fields, field = into, name
		fields[field] = ""
		return true
	}
	for {
		token, err := dec.Token()
		if err == io.EOF {
			if closed {
				return records, options, nil
			}
			return invalid()
		}
		if err != nil {
			return invalid()
		}
		switch t := token.(type) {
		case xml.StartElement:
			if closed || t.Name.Space != "" && t.Name.Space != ns {
				return invalid()
			}
			name := t.Name.Local
			if depth == 0 {
				if name != shape.root {
					return invalid()
				}
				for _, a := range t.Attr {
					if a.Name.Local != "xmlns" {
						return invalid()
					}
				}
			} else if len(t.Attr) != 0 || field != "" {
				return invalid()
			} else if depth == 1 && name == shape.record {
				if len(records) >= shape.limit {
					return invalid()
				}
				fields = map[string]string{}
				records = append(records, fields)
			} else if depth == 1 {
				if !shape.options[name] || !open(name, options) {
					return invalid()
				}
			} else if !shape.fields[name] || !open(name, fields) {
				return invalid()
			}
			depth++
		case xml.CharData:
			if field != "" {
				if len(fields[field])+len(t) > shape.text {
					return invalid()
				}
				fields[field] += string(t)
			} else if strings.TrimSpace(string(t)) != "" {
				return invalid()
			}
		case xml.EndElement:
			depth--
			field = ""
			closed = depth == 0
		case xml.Comment:
		case xml.ProcInst:
			if depth != 0 || closed || t.Target != "xml" {
				return invalid()
			}
		default:
			return invalid()
		}
	}
}

// multipartXML reads the parts of a completion and the checksums they repeat.
func multipartXML(body []byte) ([]S3Part, error) {
	shape := s3RecordShape{root: "CompleteMultipartUpload", record: "Part", limit: 10000, text: 64, fields: map[string]bool{"PartNumber": true, "ETag": true}}
	for _, a := range s3ChecksumAlgorithms {
		shape.fields["Checksum"+a.name] = true
	}
	records, _, err := s3XMLRecords(body, shape)
	if err != nil {
		return nil, err
	}
	var parts []S3Part
	for _, fields := range records {
		n, err := strconv.Atoi(strings.TrimSpace(fields["PartNumber"]))
		if _, ok := fields["ETag"]; err != nil || !ok {
			return nil, core.Fail("MalformedXML", "Every Part needs a PartNumber and an ETag.")
		}
		p := S3Part{Number: n, ETag: strings.TrimSpace(fields["ETag"])}
		for _, a := range s3ChecksumAlgorithms {
			*p.value(a.name) = strings.TrimSpace(fields["Checksum"+a.name])
		}
		parts = append(parts, p)
	}
	return parts, nil
}
func (g *Gateway) multipart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	q := r.URL.Query()
	op := ""
	allowed := map[string]bool{"x-id": true}
	switch {
	case key == "" && q.Has("uploads") && r.Method == "GET":
		op = "list"
		for _, k := range []string{"uploads", "prefix", "max-uploads", "key-marker", "upload-id-marker"} {
			allowed[k] = true
		}
	case key != "" && q.Has("uploads") && r.Method == "POST":
		op = "create"
		allowed["uploads"] = true
	case key != "" && q.Has("uploadId"):
		allowed["uploadId"] = true
		switch r.Method {
		case "PUT":
			op = "part"
			allowed["partNumber"] = true
		case "POST":
			op = "complete"
		case "DELETE":
			op = "abort"
		case "GET":
			op = "parts"
			allowed["max-parts"] = true
			allowed["part-number-marker"] = true
		}
	}
	if op == "" {
		fail(w, r, "InvalidArgument", "Invalid multipart method or resource.")
		return
	}
	for k := range q {
		if !allowed[k] {
			fail(w, r, "NotImplemented", "Unsupported multipart query: "+k)
			return
		}
	}
	if q.Has("uploads") && q.Get("uploads") != "" || q.Has("uploadId") && (len(q.Get("uploadId")) != 32 || !validText(q.Get("uploadId"))) {
		fail(w, r, "InvalidArgument", "Invalid multipart upload identifier.")
		return
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "if-") {
			fail(w, r, "NotImplemented", "Multipart conditional extensions are unsupported.")
			return
		}
	}
	if g.S3 == nil {
		fail(w, r, "InternalError", "S3 multipart state is unavailable.")
		return
	}
	region, err := apiScopeRegion(r, "s3", "")
	if err != nil {
		fail(w, r, "InvalidArgument", "Invalid multipart service or region scope.")
		return
	}
	b, err := g.Store.BucketContext(r.Context(), bucket)
	if err != nil {
		fromError(w, r, err)
		return
	}
	if b.Region != region {
		w.Header().Set("x-amz-bucket-region", b.Region)
		fail(w, r, "IllegalLocationConstraintException", "Use the bucket's region for multipart operations.")
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), multipartScopeKey{}, multipartBucketScope{region, b.Created.Format(time.RFC3339Nano)}))
	id := q.Get("uploadId")
	if op == "list" || op == "parts" || op == "abort" {
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if e != nil || len(body) != 0 {
			fail(w, r, "InvalidArgument", "This multipart operation requires an empty body.")
			return
		}
	}
	switch op {
	case "create":
		attributes, e := s3RequestMetadata(r.Header)
		if e == nil {
			attributes.Checksum, e = s3UploadChecksum(r.Header)
		}
		if e != nil {
			fromError(w, r, e)
			return
		}
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if e != nil || len(body) != 0 {
			fail(w, r, "InvalidArgument", "CreateMultipartUpload requires an empty body.")
			return
		}
		u, e := g.S3.CreateUploadAttributes(r.Context(), bucket, key, s3ContentType(r.Header), r.Header.Get("X-Amz-Storage-Class"), attributes)
		if e != nil {
			fromError(w, r, e)
			return
		}
		if u.ChecksumAlgorithm != "" {
			w.Header().Set("x-amz-checksum-algorithm", u.ChecksumAlgorithm)
			w.Header().Set("x-amz-checksum-type", u.ChecksumType)
		}
		writeXML(w, 200, struct {
			XMLName               xml.Name `xml:"InitiateMultipartUploadResult"`
			XMLNS                 string   `xml:"xmlns,attr"`
			Bucket, Key, UploadId string
		}{XMLNS: ns, Bucket: bucket, Key: key, UploadId: u.ID})
	case "part":
		n, e := mpInteger(q, "partNumber", 0, 10000)
		if e != nil || n == 0 {
			fail(w, r, "InvalidArgument", "partNumber must be 1–10000.")
			return
		}
		data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxObjectBytes))
		if e != nil {
			fail(w, r, "EntityTooLarge", "Part exceeds the 8 MiB simulator limit.")
			return
		}
		checksum, e := s3BodyChecksum(r, data)
		if e != nil {
			fromError(w, r, e)
			return
		}
		part, e := g.S3.UploadPartChecksum(r.Context(), bucket, key, id, n, data, checksum)
		if e != nil {
			fromError(w, r, e)
			return
		}
		w.Header().Set("ETag", part.ETag)
		for _, a := range s3ChecksumAlgorithms {
			if value := *part.value(a.name); value != "" {
				w.Header().Set(a.header(), value)
			}
		}
		w.WriteHeader(200)
	case "abort":
		if e := g.S3.AbortUpload(r.Context(), bucket, key, id); e != nil {
			fromError(w, r, e)
			return
		}
		w.WriteHeader(204)
	case "complete":
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if e != nil {
			fail(w, r, "MalformedXML", "Completion XML exceeds 1 MiB.")
			return
		}
		// Content-MD5 covers this document; x-amz-checksum- covers the object.
		if e = s3ContentMD5(r.Header, body); e != nil {
			fail(w, r, "BadDigest", e.Error())
			return
		}
		parts, e := multipartXML(body)
		if e != nil {
			fromError(w, r, e)
			return
		}
		expected := s3Expected{Type: r.Header.Get("x-amz-checksum-type"), Size: r.Header.Get("x-amz-mp-object-size")}
		if expected.Checksum, e = s3SentChecksum(r.Header); e != nil {
			fromError(w, r, e)
			return
		}
		v, e := g.S3.CompleteUploadExpecting(r.Context(), bucket, key, id, parts, expected)
		if e != nil {
			fromError(w, r, e)
			return
		}
		if v.ID != "" {
			w.Header().Set("x-amz-version-id", v.ID)
		}
		result := struct {
			XMLName                     xml.Name `xml:"CompleteMultipartUploadResult"`
			XMLNS                       string   `xml:"xmlns,attr"`
			Location, Bucket, Key, ETag string
			ChecksumType                string `xml:",omitempty"`
			s3ChecksumFields
		}{XMLNS: ns, Location: "/" + bucket + "/" + url.PathEscape(key), Bucket: bucket, Key: key, ETag: v.ETag, s3ChecksumFields: s3ChecksumXML(v.Attributes.Checksum)}
		if v.Attributes.Checksum != nil {
			result.ChecksumType = v.Attributes.Checksum.Type
		}
		writeXML(w, 200, result)
	case "parts":
		limit, e := mpInteger(q, "max-parts", 1000, 1000)
		if e != nil {
			fromError(w, r, e)
			return
		}
		marker, e := mpInteger(q, "part-number-marker", 0, 10000)
		if e != nil {
			fromError(w, r, e)
			return
		}
		upload, parts, e := g.S3.UploadParts(r.Context(), bucket, key, id)
		if e != nil {
			fromError(w, r, e)
			return
		}
		page := []S3Part{}
		for _, p := range parts {
			if p.Number > marker {
				page = append(page, p)
			}
		}
		truncated := limit > 0 && len(page) > limit
		if limit == 0 {
			page = nil
		} else if truncated {
			page = page[:limit]
		}
		next := 0
		if truncated {
			next = page[len(page)-1].Number
		}
		writeXML(w, 200, struct {
			XMLName               xml.Name `xml:"ListPartsResult"`
			XMLNS                 string   `xml:"xmlns,attr"`
			Bucket, Key, UploadId string
			PartNumberMarker      int
			NextPartNumberMarker  int `xml:",omitempty"`
			MaxParts              int
			IsTruncated           bool
			StorageClass          string
			ChecksumAlgorithm     string   `xml:",omitempty"`
			ChecksumType          string   `xml:",omitempty"`
			Parts                 []S3Part `xml:"Part"`
		}{XMLNS: ns, Bucket: bucket, Key: key, UploadId: id, PartNumberMarker: marker, NextPartNumberMarker: next, MaxParts: limit, IsTruncated: truncated, StorageClass: upload.StorageClass, ChecksumAlgorithm: upload.ChecksumAlgorithm, ChecksumType: upload.ChecksumType, Parts: page})
	case "list":
		limit, e := mpInteger(q, "max-uploads", 1000, 1000)
		if e != nil {
			fromError(w, r, e)
			return
		}
		prefix, km, um := q.Get("prefix"), q.Get("key-marker"), q.Get("upload-id-marker")
		if len(prefix) > 1024 || len(km) > 1024 || len(um) > 128 || !validText(prefix+km+um) || um != "" && km == "" {
			fail(w, r, "InvalidArgument", "Invalid multipart listing cursor.")
			return
		}
		uploads, e := g.S3.Uploads(r.Context(), bucket)
		if e != nil {
			fromError(w, r, e)
			return
		}
		page := []S3Upload{}
		markerIndex := -1
		if um != "" {
			for i, u := range uploads {
				if u.Key == km && u.ID == um {
					markerIndex = i
					break
				}
			}
			if markerIndex < 0 {
				fail(w, r, "InvalidArgument", "Multipart cursor upload no longer exists; restart the listing.")
				return
			}
		}
		for i, u := range uploads {
			if strings.HasPrefix(u.Key, prefix) && (km == "" || u.Key > km || u.Key == km && um != "" && i > markerIndex) {
				page = append(page, u)
			}
		}
		truncated := limit > 0 && len(page) > limit
		nk, nu := "", ""
		if limit == 0 {
			page = nil
		} else if truncated {
			page = page[:limit]
			last := page[len(page)-1]
			nk, nu = last.Key, last.ID
		}
		writeXML(w, 200, struct {
			XMLName                           xml.Name `xml:"ListMultipartUploadsResult"`
			XMLNS                             string   `xml:"xmlns,attr"`
			Bucket, KeyMarker, UploadIdMarker string
			NextKeyMarker                     string `xml:",omitempty"`
			NextUploadIdMarker                string `xml:",omitempty"`
			Prefix                            string
			MaxUploads                        int
			IsTruncated                       bool
			Uploads                           []S3Upload `xml:"Upload"`
		}{XMLNS: ns, Bucket: bucket, KeyMarker: km, UploadIdMarker: um, NextKeyMarker: nk, NextUploadIdMarker: nu, Prefix: prefix, MaxUploads: limit, IsTruncated: truncated, Uploads: page})
	}
}
