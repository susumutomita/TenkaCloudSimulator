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

// DirectoryOperations are signed administrative operations on an existing native pool.
func DirectoryOperations() []string {
	return []string{"AdminCreateUser", "AdminGetUser", "AdminDeleteUser", "AdminAddUserToGroup", "AdminRemoveUserFromGroup", "AdminListGroupsForUser", "ListUsersInGroup"}
}

type directoryInput struct {
	pool, username, group, password, token string
	limit                                  int
}

func parseDirectory(op string, scope Scope, raw []byte) (directoryInput, error) {
	f := boundedObjectFields(raw, 5)
	v := directoryInput{pool: clientString(f["UserPoolId"]), username: clientString(f["Username"]), group: clientString(f["GroupName"]), limit: maxPage}
	if !scope.validPoolID(v.pool) || (op != "ListUsersInGroup" && !groupNameRE.MatchString(v.username)) {
		return v, errInvalid
	}
	switch op {
	case "AdminCreateUser":
		if !only(f, "UserPoolId", "Username", "MessageAction", "TemporaryPassword", "UserAttributes") || clientString(f["MessageAction"]) != "SUPPRESS" {
			return v, errInvalid
		}
		if attrs, ok := f["UserAttributes"]; ok {
			var list []json.RawMessage
			if json.Unmarshal(attrs, &list) != nil || list == nil || len(list) != 0 {
				return v, errInvalid
			}
		}
		if raw, ok := f["TemporaryPassword"]; ok {
			var pw *string
			if json.Unmarshal(raw, &pw) != nil || pw == nil {
				return v, errInvalid
			}
			v.password = *pw
			if !validTemporaryPassword(v.password) {
				return v, errPassword
			}
		}
	case "AdminAddUserToGroup", "AdminRemoveUserFromGroup":
		if !only(f, "UserPoolId", "Username", "GroupName") || !groupNameRE.MatchString(v.group) {
			return v, errInvalid
		}
	case "AdminListGroupsForUser", "ListUsersInGroup":
		selector := "Username"
		if op == "ListUsersInGroup" {
			selector = "GroupName"
			if !groupNameRE.MatchString(v.group) {
				return v, errInvalid
			}
		}
		if !only(f, "UserPoolId", selector, "Limit", "NextToken") {
			return v, errInvalid
		}
		if raw, ok := f["Limit"]; ok {
			n, err := strconv.Atoi(string(raw))
			if err != nil || n < 0 || n > maxPage {
				return v, errInvalid
			}
			v.limit = n
		}
		if raw, ok := f["NextToken"]; ok {
			v.token = clientString(raw)
			if v.token == "" || strings.IndexFunc(v.token, unicode.IsSpace) >= 0 {
				return v, errInvalid
			}
		}
	case "AdminGetUser", "AdminDeleteUser":
		if !only(f, "UserPoolId", "Username") {
			return v, errInvalid
		}
	default:
		return v, errInvalid
	}
	return v, nil
}

func validTemporaryPassword(s string) bool {
	if utf8.RuneCountInString(s) < 8 || utf8.RuneCountInString(s) > 256 || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return false
	}
	var upper, lower, digit, symbol bool
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= '0' && r <= '9':
			digit = true
		case r >= 33 && r <= 126:
			symbol = true
		}
	}
	return upper && lower && digit && symbol
}

func serveDirectory(w http.ResponseWriter, ctx context.Context, s *Store, scope Scope, actor Actor, auth Authorize, op string, raw []byte) {
	in, err := parseDirectory(op, scope, raw)
	if err == nil && !auth(ctx, "cognito-idp:"+op, scope.arn(in.pool)) {
		writeError(w, http.StatusForbidden, "AccessDeniedException", "Local IAM policy does not allow this user pool operation.")
		return
	}
	var out any
	if err == nil {
		out, err = s.directory(ctx, scope, actor, op, in)
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, out)
	case errors.Is(err, errNoUser):
		writeError(w, http.StatusBadRequest, "UserNotFoundException", "The user does not exist in this user pool.")
	case errors.Is(err, errUserExists):
		writeError(w, http.StatusBadRequest, "UsernameExistsException", "The user already exists in this user pool.")
	case errors.Is(err, errPassword):
		writeError(w, http.StatusBadRequest, "InvalidPasswordException", "The temporary password does not meet the local pool policy.")
	case errors.Is(err, errMembershipLimit):
		writeError(w, http.StatusBadRequest, "InvalidParameterException", "The user has reached the group membership limit.")
	default:
		operationError(w, err)
	}
}

func (s *Store) directory(ctx context.Context, scope Scope, actor Actor, op string, in directoryInput) (any, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRowContext(ctx, "SELECT 1 FROM aws_cognito_user_pools WHERE "+groupParent, scope.Account, scope.Region, in.pool).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return nil, errMissing
	} else if err != nil {
		return nil, err
	}
	var u directoryUser
	if op != "AdminCreateUser" && op != "ListUsersInGroup" {
		u, err = findDirectoryUser(ctx, tx, scope, in.pool, in.username)
		if err != nil {
			return nil, err
		}
	}
	if in.group != "" {
		if _, err = fetchGroup(ctx, tx, scope, in.pool, in.group); errors.Is(err, sql.ErrNoRows) {
			return nil, errMissing
		} else if err != nil {
			return nil, err
		}
	}
	var out any
	switch op {
	case "AdminCreateUser":
		u, err = createDirectoryUser(ctx, tx, scope, in)
		if err == nil {
			out = map[string]any{"User": u.wire("Attributes")}
		}
	case "AdminGetUser":
		out = u.wire("UserAttributes")
	case "AdminDeleteUser":
		err = deleteDirectoryUser(ctx, tx, scope, in.pool, u)
	case "AdminAddUserToGroup", "AdminRemoveUserFromGroup":
		err = changeMembership(ctx, tx, scope, in, u, op == "AdminAddUserToGroup")
	default:
		out, err = s.listMemberships(ctx, tx, scope, actor, op, in, u)
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func isDirectoryOperation(op string) bool { return slices.Contains(DirectoryOperations(), op) }
