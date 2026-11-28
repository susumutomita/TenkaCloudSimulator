package cognitoidp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	passwordSessionSeconds = 3600
	passwordRefreshSeconds = 30 * 24 * 3600
	// The local password profile uses two explicit flows, no secret or delivery.
	passwordAuthFlow = "ALLOW_USER_PASSWORD_AUTH"
	refreshAuthFlow  = "ALLOW_REFRESH_TOKEN_AUTH"
)

var (
	passwordClientID   = regexp.MustCompile(`^cpw[0-9a-f]{32}$`)
	passwordClientName = regexp.MustCompile(`^[A-Za-z0-9_ +=,.@-]{1,128}$`)
	errAppDenied       = errors.New("password grant unavailable")
	errUnconfirmed     = errors.New("account confirmation required")
	errInvited         = errors.New("temporary-password change flow unsupported")
	errClientMissing   = errors.New("app client unavailable")
)

type passwordClient struct {
	account, region, pool, id, name string
	created                         int64
	prevent                         bool
}

func (c passwordClient) scope() Scope { return Scope{c.account, c.region} }
func (c passwordClient) view() any {
	prevent := "LEGACY"
	if c.prevent {
		prevent = "ENABLED"
	}
	return map[string]any{"UserPoolClient": map[string]any{"UserPoolId": c.pool, "ClientId": c.id, "ClientName": c.name,
		"CreationDate": float64(c.created) / 1000, "LastModifiedDate": float64(c.created) / 1000, "ExplicitAuthFlows": []string{passwordAuthFlow, refreshAuthFlow},
		"EnableTokenRevocation": true, "PreventUserExistenceErrors": prevent, "AccessTokenValidity": 1, "IdTokenValidity": 1, "RefreshTokenValidity": 30,
		"TokenValidityUnits": map[string]string{"AccessToken": "hours", "IdToken": "hours", "RefreshToken": "days"}}}
}
func PasswordManagementOperations() []string {
	return []string{"CreateUserPoolClient", "DescribeUserPoolClient", "DeleteUserPoolClient", "AdminConfirmSignUp"}
}
func PasswordPublicOperations() []string {
	return []string{"SignUp", "InitiateAuth", "GetUser", "RevokeToken"}
}

var passwordSchema = []string{
	`CREATE TABLE IF NOT EXISTS aws_cognito_password_clients (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,id TEXT NOT NULL UNIQUE,name TEXT NOT NULL,created_ms INTEGER NOT NULL,prevent INTEGER NOT NULL,
	PRIMARY KEY(account,region,pool_id,id),FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE)`,
	`CREATE TABLE IF NOT EXISTS aws_cognito_password_keys (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,id_der BLOB NOT NULL,access_der BLOB NOT NULL,
	PRIMARY KEY(account,region,pool_id),FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE)`,
	`CREATE TABLE IF NOT EXISTS aws_cognito_password_families (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,client_id TEXT NOT NULL,sub TEXT NOT NULL,origin_jti TEXT NOT NULL UNIQUE,
	digest BLOB PRIMARY KEY NOT NULL,issued INTEGER NOT NULL,expires INTEGER NOT NULL,revoked INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(account,region,pool_id,client_id) REFERENCES aws_cognito_password_clients(account,region,pool_id,id) ON DELETE CASCADE,
	FOREIGN KEY(account,region,pool_id,sub) REFERENCES aws_cognito_native_users(account,region,pool_id,sub) ON DELETE CASCADE)`,
	`CREATE INDEX IF NOT EXISTS aws_cognito_password_families_client ON aws_cognito_password_families(account,region,pool_id,client_id)`,
	`CREATE INDEX IF NOT EXISTS aws_cognito_password_families_sub ON aws_cognito_password_families(account,region,pool_id,sub)`,
}

func ensurePasswordSchema(tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('aws_cognito_native_users') WHERE name='modified_ms')").Scan(&present); err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE aws_cognito_native_users ADD COLUMN modified_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE aws_cognito_native_users SET modified_ms=created_ms"); err != nil {
			return err
		}
	}
	for _, ddl := range passwordSchema {
		if _, err := tx.Exec(ddl); err != nil {
			return err
		}
	}
	return nil
}
func getPasswordClient(ctx context.Context, tx *sql.Tx, account, id string) (passwordClient, error) {
	var c passwordClient
	err := tx.QueryRowContext(ctx, "SELECT account,region,pool_id,id,name,created_ms,prevent FROM aws_cognito_password_clients WHERE account=? AND id=?", account, id).Scan(&c.account, &c.region, &c.pool, &c.id, &c.name, &c.created, &c.prevent)
	if errors.Is(err, sql.ErrNoRows) {
		err = errClientMissing
	}
	if err == nil && (!c.scope().validPoolID(c.pool) || !passwordClientID.MatchString(c.id) || !passwordClientName.MatchString(c.name) || c.created <= 0) {
		err = errDirectoryMutation
	}
	return c, err
}
func passwordManagementRequest(op string, fields map[string]json.RawMessage) bool {
	switch op {
	case "CreateUserPoolClient":
		return fields["ExplicitAuthFlows"] != nil
	case "DescribeUserPoolClient", "DeleteUserPoolClient":
		return strings.HasPrefix(clientString(fields["ClientId"]), "cpw")
	case "AdminConfirmSignUp":
		return true
	default:
		return false
	}
}
func (s *Store) passwordManagement(w http.ResponseWriter, ctx context.Context, scope Scope, authorize Authorize, op string, f map[string]json.RawMessage) {
	pool := clientString(f["UserPoolId"])
	if !scope.validPoolID(pool) {
		operationError(w, errInvalid)
		return
	}
	if !authorize(ctx, "cognito-idp:"+op, scope.arn(pool)) {
		writeError(w, 403, "AccessDeniedException", "The caller cannot manage this pool.")
		return
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		operationError(w, err)
		return
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cognito_user_pools WHERE "+groupParent+")", scope.Account, scope.Region, pool).Scan(&exists); err == nil && !exists {
		err = errMissing
	}
	var out any
	if err == nil {
		switch op {
		case "CreateUserPoolClient":
			out, err = s.createPasswordClient(ctx, tx, scope, pool, f)
		case "AdminConfirmSignUp":
			err = s.confirmNativeUser(ctx, tx, scope, pool, f)
		default:
			id := clientString(f["ClientId"])
			if !only(f, "UserPoolId", "ClientId") || !passwordClientID.MatchString(id) {
				err = errInvalid
				break
			}
			var c passwordClient
			c, err = getPasswordClient(ctx, tx, scope.Account, id)
			if err == nil && (c.pool != pool || c.region != scope.Region) {
				err = errClientMissing
			}
			if err == nil {
				if op == "DescribeUserPoolClient" {
					out = c.view()
				} else {
					err = deletePasswordClient(ctx, tx, c)
				}
			}
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		passwordError(w, err)
		return
	}
	writeJSON(w, 200, out)
}
func (s *Store) createPasswordClient(ctx context.Context, tx *sql.Tx, scope Scope, pool string, f map[string]json.RawMessage) (any, error) {
	if !only(f, "UserPoolId", "ClientName", "GenerateSecret", "ExplicitAuthFlows", "EnableTokenRevocation", "PreventUserExistenceErrors") {
		return nil, errInvalid
	}
	name := clientString(f["ClientName"])
	var flows []string
	if !passwordClientName.MatchString(name) || json.Unmarshal(f["ExplicitAuthFlows"], &flows) != nil || len(flows) != 2 || !slices.Contains(flows, passwordAuthFlow) || !slices.Contains(flows, refreshAuthFlow) {
		return nil, errInvalid
	}
	if x, ok := f["GenerateSecret"]; ok && string(x) != "false" {
		return nil, errInvalid
	}
	if x, ok := f["EnableTokenRevocation"]; ok && string(x) != "true" {
		return nil, errInvalid
	}
	prevent := "LEGACY"
	if v, ok := f["PreventUserExistenceErrors"]; ok {
		prevent = clientString(v)
		if prevent != "ENABLED" && prevent != "LEGACY" {
			return nil, errInvalid
		}
	}
	var key [16]byte
	rand.Read(key[:])
	c := passwordClient{scope.Account, scope.Region, pool, "cpw" + hex.EncodeToString(key[:]), name, s.passwordNow().UnixMilli(), prevent == "ENABLED"}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_password_clients(account,region,pool_id,id,name,created_ms,prevent) VALUES(?,?,?,?,?,?,?)", c.account, c.region, c.pool, c.id, c.name, c.created, c.prevent); err != nil {
		return nil, err
	}
	if err = exactDirectoryChanges(ctx, tx, before, 1); err != nil {
		return nil, err
	}
	got, err := getPasswordClient(ctx, tx, c.account, c.id)
	if err != nil {
		return nil, err
	}
	if got != c {
		return nil, errDirectoryMutation
	}
	if _, err = s.poolKeys(ctx, tx, c, true); err != nil {
		return nil, err
	}
	return c.view(), nil
}
func deletePasswordClient(ctx context.Context, tx *sql.Tx, c passwordClient) error {
	var families int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cognito_password_families WHERE client_id=?", c.id).Scan(&families); err != nil {
		return err
	}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM aws_cognito_password_clients WHERE account=? AND id=?", c.account, c.id); err != nil {
		return err
	}
	if err = exactDirectoryChanges(ctx, tx, before, families+1); err != nil {
		return err
	}
	if _, err = getPasswordClient(ctx, tx, c.account, c.id); !errors.Is(err, errClientMissing) {
		return errDirectoryMutation
	}
	return nil
}
func (s *Store) confirmNativeUser(ctx context.Context, tx *sql.Tx, scope Scope, pool string, f map[string]json.RawMessage) error {
	name := clientString(f["Username"])
	if !only(f, "UserPoolId", "Username") || !groupNameRE.MatchString(name) {
		return errInvalid
	}
	u, err := findDirectoryUser(ctx, tx, scope, pool, name)
	if err != nil {
		return err
	}
	if u.status != "UNCONFIRMED" {
		return errAppDenied
	}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return err
	}
	u.modified = max(u.modified, s.passwordNow().UnixMilli())
	u.status = "CONFIRMED"
	if _, err = tx.ExecContext(ctx, "UPDATE aws_cognito_native_users SET status=?,modified_ms=? WHERE "+groupParent+" AND sub=? AND status='UNCONFIRMED'", u.status, u.modified, scope.Account, scope.Region, pool, u.sub); err != nil {
		return err
	}
	if err = exactDirectoryChanges(ctx, tx, before, 1); err != nil {
		return err
	}
	got, err := findDirectoryUser(ctx, tx, scope, pool, u.sub)
	if err != nil {
		return err
	}
	if got != u {
		return errDirectoryMutation
	}
	return nil
}
func (s *Store) passwordNow() time.Time {
	if s.authClock != nil {
		return s.authClock()
	}
	return time.Now()
}
