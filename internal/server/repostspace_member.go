package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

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
	if in.Operation != "AskQuestion" {
		return localTextFields(r, 0, nil)
	}
	return localTextFields(r, 64<<10, map[string]*string{"title": &in.Title, "body": &in.Body})
}

func rePostMemberAPI(board *catalog.RePostMembers) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		}
		if !board.Mapped(r.Context()) || !localActorRequest(r) {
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
