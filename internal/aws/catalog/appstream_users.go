package catalog

import (
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"time"
)

// appStreamUserQuota is the documented "Users in the user pool | 50" quota.
const appStreamUserQuota = 50

// appStreamUserPool checks the authentication type: "You must specify USERPOOL."
func appStreamUserPool(value any) error {
	if value != "USERPOOL" {
		return appStreamCombination("You must specify USERPOOL as the authentication type.")
	}
	return nil
}

func appStreamNoUser(name string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The user " + name + " does not exist in the user pool."}
}

// appStreamUserID reads the user pool row of this Region. User names are
// email addresses and are case-sensitive, as documented.
func (q *request) appStreamUserID(tx querier, name string) (int64, error) {
	var id int64
	err := tx.QueryRow("SELECT seq FROM aws_appstream_users WHERE region=? AND name=?", q.region, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, appStreamNoUser(name)
	}
	return id, err
}

// appStreamUser serves CreateUser, DeleteUser, EnableUser and DisableUser.
// The service authorization reference names no resource for them.
func appStreamUser(q *request) (map[string]any, error) {
	// Every text member has a model pattern that already refuses control characters.
	if err := appStreamUserPool(q.input["AuthenticationType"]); err != nil {
		return nil, err
	}
	name := dataText(q.input["UserName"])
	if q.op.Name == "CreateUser" {
		// "If the value is null, the email is sent." The simulator sends no email.
		if q.input["MessageAction"] != "SUPPRESS" {
			return nil, Failure("OperationNotPermittedException", "The simulator sends no welcome email; specify MessageAction SUPPRESS.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if q.op.Name == "CreateUser" {
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM aws_appstream_users WHERE region=?", q.region).Scan(&n); err != nil {
				return err
			}
			if _, err := q.appStreamUserID(tx, name); err == nil {
				return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The user " + name + " already exists in the user pool."}
			}
			if n >= appStreamUserQuota {
				return &fault{kind: "limit", code: "LimitExceededException", message: "The user pool holds at most 50 users in a Region."}
			}
			_, err := tx.Exec("INSERT INTO aws_appstream_users(region,name,first,last,enabled,created) VALUES(?,?,?,?,1,?)",
				q.region, name, q.input["FirstName"], q.input["LastName"], q.now().Format(time.RFC3339Nano))
			return err
		}
		id, err := q.appStreamUserID(tx, name)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "DeleteUser":
			_, err = tx.Exec("DELETE FROM aws_appstream_users WHERE seq=?", id)
		case "EnableUser":
			_, err = tx.Exec("UPDATE aws_appstream_users SET enabled=1 WHERE seq=?", id)
		default:
			_, err = tx.Exec("UPDATE aws_appstream_users SET enabled=0 WHERE seq=?", id)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// appStreamPage pages a list by a decimal offset token. The simulator's
// default page is the whole list unless the model or reference sets one.
func appStreamPage(q *request, items []any, size int64, member string) (map[string]any, error) {
	start := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		n, err := strconv.ParseInt(token, 10, 64)
		if err != nil || n < 1 || n >= int64(len(items)) || strconv.FormatInt(n, 10) != token {
			return nil, appStreamCombination("The pagination token is not valid for this list.")
		}
		start = n
	}
	end := int64(len(items))
	// Compare against the remaining count so a huge MaxResults cannot
	// overflow start+size.
	if size > 0 && size < end-start {
		end = start + size
	}
	out := map[string]any{member: items[start:end]}
	if end < int64(len(items)) {
		out["NextToken"] = strconv.FormatInt(end, 10)
	}
	return q.appStreamProject(out)
}

func appStreamDescribeUsers(q *request) (map[string]any, error) {
	if err := appStreamUserPool(q.input["AuthenticationType"]); err != nil {
		return nil, err
	}
	size, _ := appStreamInt(q.input, "MaxResults")
	if _, ok := q.input["MaxResults"]; ok && size < 1 {
		return nil, appStreamCombination("MaxResults must be at least 1.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT name,first,last,enabled,created FROM aws_appstream_users WHERE region=? ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []any{}
	for rows.Next() {
		var name, created string
		var first, last sql.NullString
		var enabled bool
		if err := rows.Scan(&name, &first, &last, &enabled, &created); err != nil {
			return nil, err
		}
		user := map[string]any{"UserName": name, "Enabled": enabled, "Status": "UNCONFIRMED", "CreatedTime": created, "AuthenticationType": "USERPOOL"}
		if first.Valid {
			user["FirstName"] = first.String
		}
		if last.Valid {
			user["LastName"] = last.String
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return appStreamPage(q, users, size, "Users")
}

// appStreamUserStacks serves BatchAssociateUserStack and
// BatchDisassociateUserStack. Every named stack is authorized first; then a
// missing stack or user is reported per item and the rest are applied.
func appStreamUserStacks(q *request) (map[string]any, error) {
	if err := appStreamText(q.input); err != nil {
		return nil, err
	}
	items, _ := q.input["UserStackAssociations"].([]any)
	stacks := map[string]bool{}
	for _, item := range items {
		a, _ := item.(map[string]any)
		if err := appStreamUserPool(a["AuthenticationType"]); err != nil {
			return nil, err
		}
		if a["SendEmailNotification"] == true {
			return nil, Failure("OperationNotPermittedException", "The simulator sends no email; omit SendEmailNotification or set it to false.")
		}
		stacks[dataText(a["StackName"])] = true
	}
	names := make([]string, 0, len(stacks))
	for name := range stacks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := q.authorize(q.appStreamARN("stack", name)); err != nil {
			return nil, err
		}
	}
	failures := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		failures = failures[:0]
		for _, item := range items {
			a := item.(map[string]any)
			association := map[string]any{"StackName": a["StackName"], "UserName": a["UserName"], "AuthenticationType": "USERPOOL"}
			stack, err := q.appStreamRow(tx, "stack", dataText(a["StackName"]))
			var missing *fault
			if errors.As(err, &missing) {
				failures = append(failures, map[string]any{"UserStackAssociation": association, "ErrorCode": "STACK_NOT_FOUND", "ErrorMessage": missing.message})
				continue
			} else if err != nil {
				return err
			}
			user, err := q.appStreamUserID(tx, dataText(a["UserName"]))
			if errors.As(err, &missing) {
				failures = append(failures, map[string]any{"UserStackAssociation": association, "ErrorCode": "USER_NAME_NOT_FOUND", "ErrorMessage": missing.message})
				continue
			} else if err != nil {
				return err
			}
			if q.op.Name == "BatchAssociateUserStack" {
				_, err = tx.Exec("INSERT INTO aws_appstream_user_stacks(user,stack) VALUES(?,?) ON CONFLICT DO NOTHING", user, stack.ARN)
			} else {
				_, err = tx.Exec("DELETE FROM aws_appstream_user_stacks WHERE user=? AND stack=?", user, stack.ARN)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.appStreamProject(map[string]any{"errors": failures})
}

// appStreamUserStackList serves DescribeUserStackAssociations. A response
// holds at most 25 associations, as the reference documents for the list.
func appStreamUserStackList(q *request) (map[string]any, error) {
	stack, byStack := q.input["StackName"].(string)
	user, byUser := q.input["UserName"].(string)
	if !byStack && !byUser {
		return nil, appStreamCombination("Specify the stack name, or the user name and the authentication type, or both.")
	}
	if byUser || q.input["AuthenticationType"] != nil {
		if err := appStreamUserPool(q.input["AuthenticationType"]); err != nil {
			return nil, err
		}
	}
	size, _ := appStreamInt(q.input, "MaxResults")
	if size < 1 || size > 25 {
		size = 25
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	query := "SELECT r.name,u.name FROM aws_appstream_user_stacks a JOIN aws_appstream_users u ON u.seq=a.user JOIN aws_catalog_resources r ON r.arn=a.stack WHERE u.region=?"
	args := []any{q.region}
	if byStack {
		query += " AND a.stack=?"
		args = append(args, q.appStreamARN("stack", stack))
	}
	if byUser {
		query += " AND u.name=?"
		args = append(args, user)
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, query+" ORDER BY r.name,u.seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var stackName, userName string
		if err := rows.Scan(&stackName, &userName); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"StackName": stackName, "UserName": userName, "AuthenticationType": "USERPOOL"})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return appStreamPage(q, items, size, "UserStackAssociations")
}
