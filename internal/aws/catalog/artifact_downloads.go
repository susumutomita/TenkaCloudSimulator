package catalog

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// AWS answers GetTermForReport and GetReport with presigned Amazon S3 URLs.
// The simulator answers with a URL of its own listener for the content that
// the operator supplied with the report, byte for byte.

const (
	// ArtifactDocumentPath is the path of every document URL. One seal follows
	// it, and that seal is the credential, as the signature of a presigned URL is.
	ArtifactDocumentPath = "/_simulator/artifact/documents/"
	// ArtifactDocumentPattern routes a document URL to ServeArtifactDocument.
	ArtifactDocumentPattern = "GET " + ArtifactDocumentPath + "{seal}"

	// The API reference documents no lifetime for a term token or a URL. Both
	// are the simulator's choice.
	artifactTermTokenLife = 15 * time.Minute
	artifactURLLife       = 5 * time.Minute

	// What a seal opens. The two documents carry the name of their member in
	// the operator file.
	artifactTermToken      = "termToken"
	artifactTermDocument   = "termDocument"
	artifactReportDocument = "reportDocument"
)

type artifactDocument struct {
	contentType, extension string
	data                   []byte
}

// artifactTakeDocuments removes the two document members from a report of the
// operator file, so that what remains is the official ReportDetail shape. A
// report has both or neither: without terms no caller could get the token
// that GetReport needs.
func artifactTakeDocuments(raw any, at string) (map[string]artifactDocument, error) {
	report, _ := raw.(map[string]any)
	documents := map[string]artifactDocument{}
	for _, member := range []string{artifactTermDocument, artifactReportDocument} {
		value, present := report[member]
		if !present {
			continue
		}
		document, err := newArtifactDocument(value)
		if err != nil {
			return nil, fmt.Errorf("%s.%s %w", at, member, err)
		}
		documents[member] = document
		delete(report, member)
	}
	if len(documents) == 1 {
		return nil, fmt.Errorf("%s needs both %s and %s or neither", at, artifactTermDocument, artifactReportDocument)
	}
	return documents, nil
}

// newArtifactDocument reads {"text": ...} or {"pdf": ...}. The form fixes the
// content type, so the file cannot place an active page on the simulator's origin.
func newArtifactDocument(value any) (artifactDocument, error) {
	object, _ := value.(map[string]any)
	if text, _ := object["text"].(string); text != "" && len(object) == 1 {
		return artifactDocument{"text/plain; charset=utf-8", ".txt", []byte(text)}, nil
	}
	encoded, _ := object["pdf"].(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(object) != 1 || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return artifactDocument{}, errors.New(`must be {"text": "<text>"} or {"pdf": "<PDF file in base64>"}`)
	}
	return artifactDocument{"application/pdf", ".pdf", data}, nil
}

// artifactDownload answers GetTermForReport and GetReport for a report the
// caller is authorized for.
func (q *request) artifactDownload(catalog *ArtifactCatalog, report string) (map[string]any, error) {
	now := q.e.cfg.Now()
	if len(catalog.documents[report]) == 0 {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The operator file holds no document content for report " + report + "."}
	}
	document := artifactTermDocument
	if q.op.Name == "GetReport" {
		document = artifactReportDocument
		token, _ := q.input["termToken"].(string)
		if use, of, ok := catalog.open(token, q.principal, now); !ok || use != artifactTermToken || of != report {
			return nil, &fault{kind: "validation", code: "ValidationException", message: "The termToken was not issued to this caller for this report, or it has expired. Call GetTermForReport again."}
		}
	}
	origin, ok := loopbackOrigin(q.ctx, q.tls)
	if !ok {
		return nil, Failure("ValidationException", "A numeric loopback listener is required for local document URLs.")
	}
	out := map[string]any{"documentPresignedUrl": origin + ArtifactDocumentPath + catalog.seal(document, report, "", now.Add(artifactURLLife))}
	if document == artifactTermDocument {
		out["termToken"] = catalog.seal(artifactTermToken, report, q.principal, now.Add(artifactTermTokenLife))
	}
	return out, nil
}

// ServeArtifactDocument serves the content behind a document URL to whoever
// holds the URL, until it expires. It reads no caller identity.
func (e *Engine) ServeArtifactDocument(w http.ResponseWriter, r *http.Request) {
	use, report, ok := e.artifact.open(r.PathValue("seal"), "", e.cfg.Now())
	document, held := e.artifact.documents[report][use]
	if !ok || !held {
		http.Error(w, "This document URL is not valid or has expired.", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", document.contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+report+"-"+use+document.extension+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(document.data))
}

// seal returns a text that opens one use of one report for one holder until a
// time. A document URL has the holder "": whoever has the URL. The key is made
// when the operator file is loaded and is never stored, so a seal is neither
// kept anywhere nor valid after a restart. The text fits the pattern and the
// length of the modeled termToken.
func (c *ArtifactCatalog) seal(use, report, holder string, expires time.Time) string {
	claim := fmt.Sprintf("%s_%s_%d_%s", use, report, expires.Unix(), rand.Text())
	return claim + "_" + c.mac(claim, holder)
}

// open returns the use and the report of a seal made for the holder that has
// not expired.
func (c *ArtifactCatalog) open(seal, holder string, now time.Time) (use, report string, ok bool) {
	cut := max(strings.LastIndexByte(seal, '_'), 0)
	if !hmac.Equal([]byte(strings.TrimPrefix(seal[cut:], "_")), []byte(c.mac(seal[:cut], holder))) {
		return "", "", false
	}
	// Only seal makes a claim with a valid MAC, so it has its four parts.
	claim := strings.Split(seal[:cut], "_")
	expires, err := strconv.ParseInt(claim[2], 10, 64)
	return claim[0], claim[1], err == nil && now.Unix() < expires
}

func (c *ArtifactCatalog) mac(claim, holder string) string {
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write([]byte(claim + "\x00" + holder))
	return hex.EncodeToString(mac.Sum(nil))
}
