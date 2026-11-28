package cognitoidp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func GroupOperations() []string {
	return []string{"CreateGroup", "GetGroup", "UpdateGroup", "DeleteGroup", "ListGroups"}
}

type groupRequest struct {
	pool, name, token string
	description       sql.NullString
	precedence        sql.NullInt32
	limit             int
}

func parseGroup(op string, scope Scope, raw []byte) (groupRequest, error) {
	f := boundedObjectFields(raw, 4)
	in := groupRequest{pool: clientString(f["UserPoolId"]), name: clientString(f["GroupName"]), limit: maxPage}
	if !scope.validPoolID(in.pool) {
		return in, errInvalid
	}
	if op == "ListGroups" {
		if !only(f, "UserPoolId", "Limit", "NextToken") {
			return in, errInvalid
		}
		if num, ok := f["Limit"]; ok {
			n, err := strconv.Atoi(string(num))
			if err != nil || n < 0 || n > maxPage {
				return in, errInvalid
			}
			in.limit = n
		}
		if token, ok := f["NextToken"]; ok {
			in.token = clientString(token)
			if in.token == "" || strings.IndexFunc(in.token, unicode.IsSpace) >= 0 {
				return in, errInvalid
			}
		}
		return in, nil
	}
	if !groupNameRE.MatchString(in.name) {
		return in, errInvalid
	}
	if op == "CreateGroup" || op == "UpdateGroup" {
		if !only(f, "UserPoolId", "GroupName", "Description", "Precedence") {
			return in, errInvalid
		}
		if d, ok := f["Description"]; ok {
			var value *string
			if json.Unmarshal(d, &value) != nil || value == nil || utf8.RuneCountInString(*value) > 2048 {
				return in, errInvalid
			}
			in.description = sql.NullString{String: *value, Valid: true}
		}
		if p, ok := f["Precedence"]; ok {
			v, err := strconv.ParseInt(string(p), 10, 32)
			if err != nil || v < 0 {
				return in, errInvalid
			}
			in.precedence = sql.NullInt32{Int32: int32(v), Valid: true}
		}
	} else if !only(f, "UserPoolId", "GroupName") {
		return in, errInvalid
	}
	return in, nil
}

func serveGroup(w http.ResponseWriter, ctx context.Context, s *Store, scope Scope, actor Actor, authorize Authorize, op string, raw []byte) {
	in, err := parseGroup(op, scope, raw)
	if err != nil {
		operationError(w, err)
		return
	}
	if err := ctx.Err(); err != nil {
		operationError(w, err)
		return
	}
	if !authorize(ctx, "cognito-idp:"+op, scope.arn(in.pool)) {
		writeError(w, http.StatusForbidden, "AccessDeniedException", "Local IAM policy does not allow this user pool operation.")
		return
	}
	out, err := s.operateGroup(ctx, scope, actor, op, in)
	if errors.Is(err, errDuplicateGroup) {
		writeError(w, http.StatusBadRequest, "GroupExistsException", "A group with this name already exists in the user pool.")
		return
	}
	if err != nil {
		operationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func isGroupOperation(op string) bool { return slices.Contains(GroupOperations(), op) }
