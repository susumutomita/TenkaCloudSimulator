package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Training IDs are incident inventory only. A row never creates a principal,
// a secret or an entry in the request authentication providers.
var trainingKeyID = regexp.MustCompile(`^TRAINING-[A-Z0-9][A-Z0-9-]{2,45}$`)

var iamTrainingFields = map[string][]string{
	"ListUsers":       {"MaxItems", "Marker", "PathPrefix"},
	"ListAccessKeys":  {"UserName", "MaxItems", "Marker"},
	"UpdateAccessKey": {"UserName", "AccessKeyId", "Status"},
}

type IAMTrainingKeySeed struct {
	UserName string
	KeyID    string
}

func iamTrainingKeySchema(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_iam_training_key_inventory (
		key_id TEXT PRIMARY KEY, user_name TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('Active','Inactive')),
		created TEXT NOT NULL);
		CREATE INDEX IF NOT EXISTS aws_iam_training_keys_by_user
		ON aws_iam_training_key_inventory(user_name, key_id);`)
	return err
}

func validTrainingUser(name string) bool {
	return iamInlineName.MatchString(name) && len(name) <= 64 &&
		!strings.EqualFold(name, core.Administrator)
}

// SeedTrainingKeys is a local operator bootstrap, not an HTTP operation.
// It is atomic and idempotent: restarting never restores a retired key.
func (s *IAMRoleStore) SeedTrainingKeys(ctx context.Context, seeds []IAMTrainingKeySeed) error {
	if len(seeds) > 100 {
		return errors.New("at most 100 training inventory entries per startup")
	}
	if err := iamTrainingKeySchema(s.db); err != nil {
		return err
	}
	if len(seeds) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, seed := range seeds {
		if !validTrainingUser(seed.UserName) || !trainingKeyID.MatchString(seed.KeyID) {
			return errors.New("training inventory requires a non-reserved user name and a TRAINING-prefixed ID")
		}
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT user_name FROM aws_iam_training_key_inventory WHERE key_id=?`, seed.KeyID).Scan(&owner)
		switch {
		case err == nil:
			if owner != seed.UserName {
				return errors.New("training inventory ID already belongs to another user")
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var total, owned int
		err = tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN user_name=? THEN 1 END) FROM aws_iam_training_key_inventory`, seed.UserName).Scan(&total, &owned)
		if err != nil {
			return err
		}
		if total >= 100 || owned >= 2 {
			return errors.New("training inventory limit reached (100 local IDs, 2 per user)")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO aws_iam_training_key_inventory(key_id,user_name,status,created) VALUES(?,?,'Active',?)`, seed.KeyID, seed.UserName, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type iamTrainingKey struct {
	UserName    string
	AccessKeyId string
	Status      string
	CreateDate  string
}

func (g *Gateway) serveIAMTrainingKeys(w http.ResponseWriter, r *http.Request, action string, input url.Values) {
	user := input.Get("UserName")
	if action != "ListUsers" && !validTrainingUser(user) {
		iamError(w, ssmFailure{"ValidationError", "Specify an explicit training inventory user."})
		return
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = core.Administrator
	}
	resource := "*"
	if action != "ListUsers" {
		resource = "arn:aws:iam::000000000000:user/" + user
	}
	decision, err := g.sdkDecision(r, principal, "iam:"+action, resource)
	if err != nil {
		iamError(w, err)
		return
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		iamError(w, ssmFailure{"AccessDenied", "IAM evaluation: " + decision})
		return
	}
	fail := func(e error) { iamError(w, e) }
	ctx := r.Context()
	if action == "UpdateAccessKey" {
		id := input.Get("AccessKeyId")
		if !trainingKeyID.MatchString(id) || input.Get("Status") != "Inactive" {
			fail(ssmFailure{"ValidationError", "Only deactivation of an explicit training inventory ID is supported."})
			return
		}
		res, err := g.Roles.db.ExecContext(ctx, `UPDATE aws_iam_training_key_inventory SET status='Inactive' WHERE user_name=? AND key_id=?`, user, id)
		if err != nil {
			fail(err)
			return
		}
		n, err := res.RowsAffected()
		if err != nil {
			fail(err)
			return
		}
		if n != 1 {
			fail(ssmFailure{"NoSuchEntity", "Training key not found for this user."})
			return
		}
		iamResponse(w, action, nil)
		return
	}
	max := 100
	if input.Has("MaxItems") {
		max, err = strconv.Atoi(input.Get("MaxItems"))
		if err != nil || max < 1 || max > 1000 {
			fail(ssmFailure{"ValidationError", "MaxItems must be 1–1000."})
			return
		}
	}
	if action == "ListUsers" {
		g.listIAMTrainingUsers(w, ctx, input, max)
		return
	}
	marker := input.Get("Marker")
	if input.Has("Marker") && !trainingKeyID.MatchString(marker) {
		fail(ssmFailure{"ValidationError", "Invalid training inventory marker."})
		return
	}
	rows, err := g.Roles.db.QueryContext(ctx, `SELECT user_name,key_id,status,created FROM aws_iam_training_key_inventory WHERE user_name=? ORDER BY key_id`, user)
	if err != nil {
		fail(err)
		return
	}
	defer rows.Close()
	var all []iamTrainingKey
	for rows.Next() {
		var k iamTrainingKey
		if err := rows.Scan(&k.UserName, &k.AccessKeyId, &k.Status, &k.CreateDate); err != nil {
			fail(err)
			return
		}
		all = append(all, k)
	}
	if err := rows.Err(); err != nil {
		fail(err)
		return
	}
	if len(all) == 0 {
		fail(ssmFailure{"NoSuchEntity", "Training inventory user not found."})
		return
	}
	if marker != "" {
		found := false
		for i, k := range all {
			if k.AccessKeyId == marker {
				all, found = all[i+1:], true
				break
			}
		}
		if !found {
			fail(ssmFailure{"ValidationError", "Marker does not belong to this training inventory user."})
			return
		}
	}
	result := struct {
		Keys      []iamTrainingKey `xml:"AccessKeyMetadata>member"`
		Truncated bool             `xml:"IsTruncated"`
		Marker    string           `xml:"Marker,omitempty"`
	}{Keys: all}
	if len(all) > max {
		result.Keys, result.Truncated, result.Marker = all[:max], true, all[max-1].AccessKeyId
	}
	iamResponse(w, action, result)
}

type iamTrainingUser struct {
	Path       string
	UserName   string
	UserId     string
	Arn        string
	CreateDate string
}

func (g *Gateway) listIAMTrainingUsers(w http.ResponseWriter, ctx context.Context, input url.Values, max int) {
	if input.Has("PathPrefix") && input.Get("PathPrefix") != "/" {
		iamError(w, ssmFailure{"ValidationError", "Only the root training inventory path is supported."})
		return
	}
	marker := input.Get("Marker")
	if input.Has("Marker") && !validTrainingUser(marker) {
		iamError(w, ssmFailure{"ValidationError", "Invalid training user marker."})
		return
	}
	rows, err := g.Roles.db.QueryContext(ctx, `SELECT user_name,MIN(created) FROM aws_iam_training_key_inventory GROUP BY user_name HAVING user_name > ? ORDER BY user_name LIMIT ?`, marker, max+1)
	if err != nil {
		iamError(w, err)
		return
	}
	defer rows.Close()
	result := struct {
		Users     []iamTrainingUser `xml:"Users>member"`
		Truncated bool              `xml:"IsTruncated"`
		Marker    string            `xml:"Marker,omitempty"`
	}{}
	for rows.Next() {
		var user iamTrainingUser
		if err := rows.Scan(&user.UserName, &user.CreateDate); err != nil {
			iamError(w, err)
			return
		}
		digest := sha256.Sum256([]byte(user.UserName))
		user.UserId = "LOCAL" + strings.ToUpper(hex.EncodeToString(digest[:8]))
		user.Arn = "arn:aws:iam::000000000000:user/" + user.UserName
		user.Path = "/"
		result.Users = append(result.Users, user)
	}
	if err := rows.Err(); err != nil {
		iamError(w, err)
		return
	}
	if len(result.Users) > max {
		result.Users, result.Truncated = result.Users[:max], true
		result.Marker = result.Users[max-1].UserName
	}
	iamResponse(w, "ListUsers", result)
}
