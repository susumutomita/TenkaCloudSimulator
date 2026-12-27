package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const rePostMemberPrefix = "/_simulator/v1/repostspace/"

var rePostPathID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// These routes are local to the exercise. The public re:Post Private API
// manages access records and does not expose question operations.
func rePostMemberRoute(r *http.Request) (catalog.RePostMemberRequest, int) {
	var in catalog.RePostMemberRequest
	if r.URL.Path != r.URL.EscapedPath() || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return in, 0
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, rePostMemberPrefix), "/")
	if len(parts) < 2 || parts[1] != "spaces" {
		return in, 0
	}
	for _, p := range parts {
		if !rePostPathID.MatchString(p) {
			return in, 0
		}
	}
	in.Region = parts[0]
	if len(parts) == 2 && r.Method == "GET" {
		in.Operation = "ListMemberships"
		return in, 200
	}
	if len(parts) < 6 || parts[3] != "channels" || parts[5] != "questions" {
		return in, 0
	}
	in.SpaceID, in.ChannelID = parts[2], parts[4]
	if len(parts) == 6 {
		if r.Method == "GET" {
			in.Operation = "ListQuestions"
			return in, 200
		}
		if r.Method == "POST" {
			in.Operation = "AskQuestion"
			return in, 201
		}
	}
	if len(parts) == 7 && r.Method == "DELETE" {
		in.QuestionID = parts[6]
		in.Operation = "DeleteQuestion"
		return in, 204
	}
	return in, 0
}

func rePostQuestionBody(r *http.Request, in *catalog.RePostMemberRequest) bool {
	const limit = 64 << 10
	if len(r.Header.Values("Content-Encoding")) != 0 {
		return false
	}
	if in.Operation != "AskQuestion" {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1))
		return err == nil && len(b) == 0
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || media != "application/json" {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return false
	}
	// Two distinct string members with exact spelling, no extra document.
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for range 2 {
		key, err := d.Token()
		if err != nil {
			return false
		}
		value, err := d.Token()
		text, ok := value.(string)
		if err != nil || !ok || text == "" {
			return false
		}
		switch key {
		case "title":
			in.Title = text
		case "body":
			in.Body = text
		default:
			return false
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	_, err = d.Token()
	return err == io.EOF && in.Title != "" && in.Body != ""
}

func rePostMemberAPI(board *catalog.RePostMembers) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		}
		if _, temporary := aws.SDKIdentityFromContext(r.Context()); temporary || !board.Mapped(r.Context()) || consoleScopeFromRequest(r) != nil ||
			len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-Amz-Security-Token")) != 0 || len(r.Header.Values("X-Simulator-Principal")) > 1 {
			fail(403, catalog.ErrRePostMemberDenied.Error())
			return
		}
		in, status := rePostMemberRoute(r)
		if status == 0 {
			fail(404, "Unknown question board route.")
			return
		}
		if !rePostQuestionBody(r, &in) {
			fail(400, "Invalid question board request body.")
			return
		}
		result, err := board.MemberRequest(r.Context(), in)
		switch err {
		case nil:
			w.WriteHeader(status)
			if status != 204 {
				_ = json.NewEncoder(w).Encode(result)
			}
		case catalog.ErrRePostQuestionInvalid:
			fail(400, err.Error())
		case catalog.ErrRePostMemberDenied:
			fail(403, err.Error())
		case catalog.ErrRePostQuestionMissing:
			fail(404, err.Error())
		case catalog.ErrRePostQuestionLimit:
			fail(409, err.Error())
		default:
			fail(500, "Could not complete the question board request.")
		}
	}
}
