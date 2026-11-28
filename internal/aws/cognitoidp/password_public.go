package cognitoidp

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// PasswordIssuerPath is served only through the ordinary team access perimeter.
const PasswordIssuerPath = "/_simulator/cognito/pools/"

func IsPasswordPublicRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, PasswordIssuerPath) {
		return true
	}
	op, match := strings.CutPrefix(r.Header.Get("X-Amz-Target"), TargetPrefix)
	return match && slices.Contains(PasswordPublicOperations(), op)
}
func trustedPasswordOrigin(r *http.Request) (string, bool) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().IsLoopback() || peer.Port() == 0 {
		return "", false
	}
	// Bind the issuer to the actual listening socket; host and forwarding headers
	// are never sources of issuer, tenant, pool, or user authority.
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || addr == nil || !addr.IP.IsLoopback() || addr.Port < 1 || addr.Port > 65535 {
		return "", false
	}
	if r.Host != addr.String() {
		return "", false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + addr.String(), true
}
func passwordError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errUserExists):
		writeError(w, 400, "UsernameExistsException", "The username is unavailable.")
	case errors.Is(err, errPassword):
		writeError(w, 400, "InvalidPasswordException", "The password does not meet the local pool policy.")
	case errors.Is(err, errNoUser):
		writeError(w, 400, "UserNotFoundException", "The user does not exist.")
	case errors.Is(err, errClientMissing):
		writeError(w, 400, "ResourceNotFoundException", "The app client does not exist.")
	case errors.Is(err, errUnconfirmed):
		writeError(w, 400, "UserNotConfirmedException", "The user has not been confirmed.")
	case errors.Is(err, errInvited):
		writeError(w, 400, "NotAuthorizedException", "The temporary-password change flow is unavailable.")
	case errors.Is(err, errAppDenied):
		writeError(w, 400, "NotAuthorizedException", "The user or grant is unavailable.")
	default:
		operationError(w, err)
	}
}

// ServePasswordPublic handles only the same-team public user-flow operations
// and public-key document after the perimeter has authenticated the local caller.
func (s *Store) ServePasswordPublic(w http.ResponseWriter, r *http.Request, account string) {
	origin, ok := trustedPasswordOrigin(r)
	if s == nil || !accountRE.MatchString(account) || !ok || len(r.Header.Values("Authorization")) != 0 || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		RejectAuthentication(w)
		return
	}
	ctx := r.Context()
	if strings.HasPrefix(r.URL.Path, PasswordIssuerPath) {
		tail := strings.TrimPrefix(r.URL.Path, PasswordIssuerPath)
		pool, ok := strings.CutSuffix(tail, "/.well-known/jwks.json")
		region, _, match := strings.Cut(pool, "_")
		scope := Scope{account, region}
		if r.Method != "GET" || !ok || !match || !scope.valid() || !scope.validPoolID(pool) || len(r.Header.Values("X-Amz-Target")) > 0 {
			http.NotFound(w, r)
			return
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			operationError(w, err)
			return
		}
		defer tx.Rollback()
		keys, err := s.poolKeys(ctx, tx, passwordClient{account: account, region: region, pool: pool}, false)
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			operationError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{hostedJWK(&keys.id.PublicKey), hostedJWK(&keys.access.PublicKey)}})
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != "POST" || r.URL.Path != "/" || r.Body == nil || len(r.Header.Values("X-Amz-Target")) != 1 || len(r.Header.Values("Content-Type")) != 1 || err != nil || media != JSONMediaType {
		operationError(w, errInvalid)
		return
	}
	op, _ := strings.CutPrefix(r.Header.Get("X-Amz-Target"), TargetPrefix)
	// A JWT may contain 100 maximum-size Unicode group names.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		operationError(w, errInvalid)
		return
	}
	f := boundedObjectFields(raw, 4)
	if f == nil {
		operationError(w, errInvalid)
		return
	}
	if op == "RevokeToken" {
		token := clientString(f["Token"])
		if !only(f, "Token", "ClientId") || token == "" {
			operationError(w, errInvalid)
			return
		}
		// This operation only accepts opaque refresh tokens. A compact JWT is
		// an unsupported input type regardless of its contents or issuer.
		if strings.Count(token, ".") == 2 {
			writeError(w, 400, "UnsupportedTokenTypeException", "Only refresh tokens can be revoked.")
			return
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		operationError(w, err)
		return
	}
	defer tx.Rollback()
	var out any
	if op == "GetUser" {
		if !only(f, "AccessToken") {
			err = errInvalid
		} else {
			out, err = s.getPasswordUser(ctx, tx, account, origin, clientString(f["AccessToken"]))
		}
	} else {
		id := clientString(f["ClientId"])
		if !passwordClientID.MatchString(id) {
			err = errClientMissing
		} else {
			var c passwordClient
			c, err = getPasswordClient(ctx, tx, account, id)
			if err == nil {
				out, err = s.userGrant(ctx, tx, c, origin+PasswordIssuerPath+c.pool, op, f)
			}
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if op == "RevokeToken" && (errors.Is(err, errAppDenied) || errors.Is(err, errClientMissing)) {
			writeError(w, 400, "UnauthorizedException", "The app client and refresh token cannot authorize revocation.")
			return
		}
		passwordError(w, err)
		return
	}
	writeJSON(w, 200, out)
}
func (s *Store) userGrant(ctx context.Context, tx *sql.Tx, c passwordClient, issuer, op string, f map[string]json.RawMessage) (any, error) {
	switch op {
	case "SignUp":
		if !only(f, "Username", "ClientId", "Password", "UserAttributes") {
			return nil, errInvalid
		}
		if a, ok := f["UserAttributes"]; ok {
			var list []json.RawMessage
			if json.Unmarshal(a, &list) != nil || list == nil || len(list) != 0 {
				return nil, errInvalid
			}
		}
		name, pw := clientString(f["Username"]), clientString(f["Password"])
		if !groupNameRE.MatchString(name) {
			return nil, errInvalid
		}
		if !validTemporaryPassword(pw) {
			return nil, errPassword
		}
		u, err := persistDirectoryUser(ctx, tx, c.scope(), directoryInput{pool: c.pool, username: name, password: pw}, "UNCONFIRMED", s.passwordNow().UnixMilli())
		if err != nil {
			return nil, err
		}
		return map[string]any{"UserConfirmed": false, "UserSub": u.sub}, nil
	case "InitiateAuth":
		if !only(f, "AuthFlow", "ClientId", "AuthParameters") {
			return nil, errInvalid
		}
		args := boundedObjectFields(f["AuthParameters"], 2)
		if args == nil {
			return nil, errInvalid
		}
		switch clientString(f["AuthFlow"]) {
		case "USER_PASSWORD_AUTH":
			if !only(args, "USERNAME", "PASSWORD") {
				return nil, errInvalid
			}
			name, pw := clientString(args["USERNAME"]), clientString(args["PASSWORD"])
			if !groupNameRE.MatchString(name) || pw == "" || len(pw) > 1024 {
				return nil, errInvalid
			}
			u, err := s.checkPassword(ctx, tx, c, name, pw)
			if err != nil {
				return nil, err
			}
			return s.issuePasswordTokens(ctx, tx, c, u, issuer, passwordFamily{}, true)
		case "REFRESH_TOKEN_AUTH":
			if !only(args, "REFRESH_TOKEN") {
				return nil, errInvalid
			}
			refresh := clientString(args["REFRESH_TOKEN"])
			if refresh == "" || len(refresh) > 1024 {
				return nil, errAppDenied
			}
			family, err := familyByRefresh(ctx, tx, c, refresh)
			if err != nil {
				return nil, err
			}
			u, err := findDirectoryUser(ctx, tx, c.scope(), c.pool, family.sub)
			if err != nil {
				return nil, err
			}
			return s.issuePasswordTokens(ctx, tx, c, u, issuer, family, false)
		default:
			return nil, errInvalid
		}
	case "RevokeToken":
		if !only(f, "Token", "ClientId") {
			return nil, errInvalid
		}
		refresh := clientString(f["Token"])
		if refresh == "" || len(refresh) > 1024 {
			return nil, errInvalid
		}
		family, err := familyByRefresh(ctx, tx, c, refresh)
		if err != nil {
			return nil, err
		}
		if family.revoked != 0 {
			return nil, nil
		}
		family.revoked = s.passwordNow().Unix()
		before, err := directoryChanges(ctx, tx)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE aws_cognito_password_families SET revoked=? WHERE account=? AND client_id=? AND origin_jti=? AND revoked=0", family.revoked, c.account, c.id, family.origin); err != nil {
			return nil, err
		}
		if err = exactDirectoryChanges(ctx, tx, before, 1); err != nil {
			return nil, err
		}
		if saved, err := familyByRefresh(ctx, tx, c, refresh); err != nil || saved != family {
			return nil, errDirectoryMutation
		}
		return nil, nil
	default:
		return nil, errInvalid
	}
}
func (s *Store) checkPassword(ctx context.Context, tx *sql.Tx, c passwordClient, name, pw string) (directoryUser, error) {
	u, err := findDirectoryUser(ctx, tx, c.scope(), c.pool, name)
	missing := errors.Is(err, errNoUser) || err == nil && u.name != name
	if err != nil && !missing {
		return u, err
	}
	var salt = make([]byte, 16)
	var hash = make([]byte, 32)
	if !missing {
		if err = tx.QueryRowContext(ctx, "SELECT salt,verifier FROM aws_cognito_native_users WHERE "+groupParent+" AND sub=?", c.account, c.region, c.pool, u.sub).Scan(&salt, &hash); err != nil {
			return u, err
		}
		if len(salt) != 16 || len(hash) != 32 {
			return u, errDirectoryMutation
		}
	}
	proof, err := pbkdf2.Key(sha256.New, pw, salt, 600000, 32)
	if err != nil {
		return u, err
	}
	same := subtle.ConstantTimeCompare(hash, proof) == 1
	if missing && !c.prevent {
		return u, errNoUser
	}
	if missing || !same || !u.enabled {
		return u, errAppDenied
	}
	switch u.status {
	case "UNCONFIRMED":
		return u, errUnconfirmed
	case "FORCE_CHANGE_PASSWORD":
		return u, errInvited
	case "CONFIRMED":
		return u, nil
	default:
		return u, errDirectoryMutation
	}
}
