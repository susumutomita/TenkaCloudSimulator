package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func localTextFields(r *http.Request, limit int64, fields map[string]*string) bool {
	if len(r.Header.Values("Content-Encoding")) != 0 {
		return false
	}
	if len(fields) == 0 {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1))
		return err == nil && len(b) == 0
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || media != "application/json" {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || !utf8.Valid(raw) {
		return false
	}
	// Distinct required string members with exact spelling, no extra document.
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for range len(fields) {
		key, err := d.Token()
		if err != nil {
			return false
		}
		value, err := d.Token()
		text, ok := value.(string)
		if err != nil || !ok || text == "" {
			return false
		}
		name, ok := key.(string)
		if !ok || fields[name] == nil {
			return false
		}
		*fields[name] = text
		delete(fields, name)
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	_, err = d.Token()
	return err == io.EOF && len(fields) == 0
}

// Local exercise routes accept only a simulator session without cloud
// credentials or a delegated console scope. Each service checks its actor.
func localActorRequest(r *http.Request) bool {
	_, temporary := aws.SDKIdentityFromContext(r.Context())
	return !temporary && consoleScopeFromRequest(r) == nil &&
		len(r.Header.Values("Authorization")) == 0 && len(r.Header.Values("X-Amz-Security-Token")) == 0 &&
		len(r.Header.Values("X-Simulator-Principal")) <= 1
}
