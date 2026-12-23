package aws

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

var iamAccessFields = map[string][]string{
	"CreateUser":      {"UserName", "Path"},
	"ListUsers":       {"PathPrefix", "Marker", "MaxItems"},
	"CreateAccessKey": {"UserName"},
	"ListAccessKeys":  {"UserName", "Marker", "MaxItems"},
	"UpdateAccessKey": {"UserName", "AccessKeyId", "Status"},
}

var iamAccessID = regexp.MustCompile(`^[A-Za-z0-9_]{16,128}$`)

const iamLocalUserARN = "arn:aws:iam::000000000000:user/"

// InitIAMAccessKeySchema initializes independent IAM user and key metadata.
// It does not alter the role store or participate in request authentication.
func InitIAMAccessKeySchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS aws_iam_users (
			name TEXT PRIMARY KEY COLLATE NOCASE,
			user_id TEXT NOT NULL UNIQUE,
			created TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS aws_iam_access_keys (
			key_id TEXT PRIMARY KEY,
			user_name TEXT NOT NULL COLLATE NOCASE REFERENCES aws_iam_users(name),
			status TEXT NOT NULL CHECK(status IN ('Active','Inactive')),
			created TEXT NOT NULL);
		CREATE INDEX IF NOT EXISTS aws_iam_access_keys_by_user
			ON aws_iam_access_keys(user_name,key_id);
	`)
	return err
}

type iamAccessUser struct {
	Path       string
	UserName   string
	UserId     string
	Arn        string
	CreateDate string
}

type iamAccessKey struct {
	UserName        string
	AccessKeyId     string
	Status          string
	CreateDate      string
	SecretAccessKey string `xml:",omitempty"`
}

func (g *Gateway) serveIAMAccess(w http.ResponseWriter, r *http.Request, action string, in url.Values) {
	ctx := r.Context()
	db := g.Roles.db
	fail := func(err error) { iamError(w, err) }
	invalid := func(message string) { fail(ssmFailure{"ValidationError", message}) }
	name := in.Get("UserName")
	validName := func(n string) bool {
		return len(n) <= 64 && iamInlineName.MatchString(n) && !strings.EqualFold(n, core.Administrator)
	}
	if action == "UpdateAccessKey" {
		var done func()
		w, done = g.audit(w, r, auditAccessKeyStatus(in, validName(name)))
		defer done()
	}
	if action != "ListUsers" && !validName(name) {
		invalid("Specify an explicit non-reserved IAM user name.")
		return
	}
	if action == "CreateUser" && in.Has("Path") && in.Get("Path") != "/" ||
		action == "ListUsers" && in.Has("PathPrefix") && in.Get("PathPrefix") != "/" {
		fail(ssmFailure{"NotImplemented", "Only the root IAM user path is supported."})
		return
	}
	target := "*"
	canonical := name
	var lookup error
	if action != "ListUsers" {
		if action != "CreateUser" {
			lookup = db.QueryRowContext(ctx, "SELECT name FROM aws_iam_users WHERE name=?", name).Scan(&canonical)
		}
		target = iamLocalUserARN + canonical
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = core.Administrator
	}
	decision, err := g.sdkDecision(r, principal, "iam:"+action, target)
	if err != nil {
		fail(err)
		return
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		fail(ssmFailure{"AccessDenied", "IAM evaluation: " + decision})
		return
	}
	if errors.Is(lookup, sql.ErrNoRows) {
		fail(ssmFailure{"NoSuchEntity", "IAM user not found."})
		return
	}
	if lookup != nil {
		fail(lookup)
		return
	}

	switch action {
	case "CreateUser":
		suffix, err := randomCredential(8)
		if err != nil {
			fail(err)
			return
		}
		item := iamAccessUser{"/", name, "AIDA" + strings.ToUpper(suffix), iamLocalUserARN + name, time.Now().UTC().Format(time.RFC3339)}
		result, err := db.ExecContext(ctx, "INSERT INTO aws_iam_users (name,user_id,created) VALUES (?,?,?) ON CONFLICT(name) DO NOTHING", item.UserName, item.UserId, item.CreateDate)
		if err != nil {
			fail(err)
			return
		}
		n, err := result.RowsAffected()
		if err != nil {
			fail(err)
			return
		}
		if n != 1 {
			fail(ssmFailure{"EntityAlreadyExists", "IAM user already exists."})
			return
		}
		iamResponse(w, action, struct{ User iamAccessUser }{item})
	case "CreateAccessKey":
		item, err := createIAMAccessMetadata(ctx, db, canonical)
		if err != nil {
			fail(err)
			return
		}
		iamResponse(w, action, struct{ AccessKey iamAccessKey }{item})
	case "UpdateAccessKey":
		id, status := in.Get("AccessKeyId"), in.Get("Status")
		if !iamAccessID.MatchString(id) || (status != "Active" && status != "Inactive") {
			invalid("Specify a valid AccessKeyId and Active or Inactive status.")
			return
		}
		result, err := db.ExecContext(ctx, "UPDATE aws_iam_access_keys SET status=? WHERE user_name=? AND key_id=?", status, canonical, id)
		if err != nil {
			fail(err)
			return
		}
		n, err := result.RowsAffected()
		if err != nil {
			fail(err)
			return
		}
		if n != 1 {
			fail(ssmFailure{"NoSuchEntity", "Access key not found for this IAM user."})
			return
		}
		iamResponse(w, action, nil)
	case "ListUsers", "ListAccessKeys":
		max := 100
		if in.Has("MaxItems") {
			max, err = strconv.Atoi(in.Get("MaxItems"))
			if err != nil || max < 1 || max > 1000 {
				invalid("MaxItems must be 1–1000.")
				return
			}
		}
		cursor := ""
		if in.Has("Marker") {
			raw, err := base64.RawURLEncoding.DecodeString(in.Get("Marker"))
			prefix, value, ok := strings.Cut(string(raw), "\x00")
			if err != nil || !ok || prefix != canonical ||
				(action == "ListUsers" && !validName(value)) ||
				(action == "ListAccessKeys" && !iamAccessID.MatchString(value)) {
				invalid("Invalid IAM pagination marker.")
				return
			}
			cursor = value
		}
		if action == "ListUsers" {
			g.listIAMAccessUsers(w, ctx, max, cursor)
		} else {
			g.listIAMAccessKeys(w, ctx, canonical, max, cursor)
		}
	}
}

func createIAMAccessMetadata(ctx context.Context, db *sql.DB, user string) (iamAccessKey, error) {
	id, err := randomCredential(8)
	if err != nil {
		return iamAccessKey{}, err
	}
	material, err := randomCredential(20)
	if err != nil {
		return iamAccessKey{}, err
	}
	item := iamAccessKey{user, "SIMK" + strings.ToUpper(id), "Active", time.Now().UTC().Format(time.RFC3339), material}
	result, err := db.ExecContext(ctx, `INSERT INTO aws_iam_access_keys(key_id,user_name,status,created)
		SELECT ?,?,?,? WHERE (SELECT COUNT(*) FROM aws_iam_access_keys WHERE user_name=?) < 2`, item.AccessKeyId, user, item.Status, item.CreateDate, user)
	if err != nil {
		return iamAccessKey{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return iamAccessKey{}, err
	}
	if n != 1 {
		return iamAccessKey{}, ssmFailure{"LimitExceeded", "IAM users can have at most two access keys."}
	}
	return item, nil
}

func (g *Gateway) listIAMAccessUsers(w http.ResponseWriter, ctx context.Context, max int, cursor string) {
	rows, err := g.Roles.db.QueryContext(ctx, "SELECT name,user_id,created FROM aws_iam_users WHERE name>? ORDER BY name LIMIT ?", cursor, max+1)
	if err != nil {
		iamError(w, err)
		return
	}
	defer rows.Close()
	out := struct {
		Users     []iamAccessUser `xml:"Users>member"`
		Truncated bool            `xml:"IsTruncated"`
		Marker    string          `xml:",omitempty"`
	}{}
	for rows.Next() {
		item := iamAccessUser{Path: "/"}
		if err := rows.Scan(&item.UserName, &item.UserId, &item.CreateDate); err != nil {
			iamError(w, err)
			return
		}
		item.Arn = iamLocalUserARN + item.UserName
		out.Users = append(out.Users, item)
	}
	if err := rows.Err(); err != nil {
		iamError(w, err)
		return
	}
	if len(out.Users) > max {
		out.Marker = base64.RawURLEncoding.EncodeToString([]byte("\x00" + out.Users[max-1].UserName))
		out.Users, out.Truncated = out.Users[:max], true
	}
	iamResponse(w, "ListUsers", out)
}

func (g *Gateway) listIAMAccessKeys(w http.ResponseWriter, ctx context.Context, user string, max int, cursor string) {
	rows, err := g.Roles.db.QueryContext(ctx, "SELECT key_id,status,created FROM aws_iam_access_keys WHERE user_name=? AND key_id>? ORDER BY key_id LIMIT ?", user, cursor, max+1)
	if err != nil {
		iamError(w, err)
		return
	}
	defer rows.Close()
	out := struct {
		Keys      []iamAccessKey `xml:"AccessKeyMetadata>member"`
		Truncated bool           `xml:"IsTruncated"`
		Marker    string         `xml:",omitempty"`
	}{}
	for rows.Next() {
		item := iamAccessKey{UserName: user}
		if err := rows.Scan(&item.AccessKeyId, &item.Status, &item.CreateDate); err != nil {
			iamError(w, err)
			return
		}
		out.Keys = append(out.Keys, item)
	}
	if err := rows.Err(); err != nil {
		iamError(w, err)
		return
	}
	if len(out.Keys) > max {
		out.Marker = base64.RawURLEncoding.EncodeToString([]byte(user + "\x00" + out.Keys[max-1].AccessKeyId))
		out.Keys, out.Truncated = out.Keys[:max], true
	}
	iamResponse(w, "ListAccessKeys", out)
}
