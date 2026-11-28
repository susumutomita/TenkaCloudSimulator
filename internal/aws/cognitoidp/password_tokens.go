package cognitoidp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type passwordKeys struct{ id, access *rsa.PrivateKey }

func (s *Store) poolKeys(ctx context.Context, tx *sql.Tx, c passwordClient, create bool) (passwordKeys, error) {
	var result passwordKeys
	var idDER, accessDER []byte
	load := func() error {
		return tx.QueryRowContext(ctx, "SELECT id_der,access_der FROM aws_cognito_password_keys WHERE "+groupParent, c.account, c.region, c.pool).Scan(&idDER, &accessDER)
	}
	err := load()
	if errors.Is(err, sql.ErrNoRows) && create {
		id, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return result, err
		}
		access, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return result, err
		}
		wantID, wantAccess := x509.MarshalPKCS1PrivateKey(id), x509.MarshalPKCS1PrivateKey(access)
		before, err := directoryChanges(ctx, tx)
		if err != nil {
			return result, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_password_keys(account,region,pool_id,id_der,access_der) VALUES(?,?,?,?,?)", c.account, c.region, c.pool, wantID, wantAccess); err != nil {
			return result, err
		}
		if err = exactDirectoryChanges(ctx, tx, before, 1); err != nil {
			return result, err
		}
		if err = load(); err != nil {
			return result, err
		}
		if !bytes.Equal(wantID, idDER) || !bytes.Equal(wantAccess, accessDER) {
			return result, errDirectoryMutation
		}
	} else if err != nil {
		return result, err
	}
	result.id, err = x509.ParsePKCS1PrivateKey(idDER)
	if err != nil {
		return result, err
	}
	result.access, err = x509.ParsePKCS1PrivateKey(accessDER)
	if err != nil {
		return result, err
	}
	if result.id.N.BitLen() != 2048 || result.access.N.BitLen() != 2048 || result.id.N.Cmp(result.access.N) == 0 {
		return result, errDirectoryMutation
	}
	return result, nil
}

type passwordFamily struct {
	account, region, pool, client, sub, origin string
	issued, expires, revoked                   int64
}

func readFamily(row interface{ Scan(...any) error }) (passwordFamily, error) {
	var f passwordFamily
	err := row.Scan(&f.account, &f.region, &f.pool, &f.client, &f.sub, &f.origin, &f.issued, &f.expires, &f.revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return f, errAppDenied
	}
	if err != nil {
		return f, err
	}
	scope := Scope{f.account, f.region}
	if !scope.valid() || !scope.validPoolID(f.pool) || !passwordClientID.MatchString(f.client) || !subPattern.MatchString(f.sub) || !subPattern.MatchString(f.origin) || f.issued <= 0 || f.expires-f.issued != passwordRefreshSeconds || f.revoked < 0 {
		return f, errDirectoryMutation
	}
	return f, nil
}

const familyCols = "account,region,pool_id,client_id,sub,origin_jti,issued,expires,revoked"

func familyByRefresh(ctx context.Context, tx *sql.Tx, c passwordClient, refresh string) (passwordFamily, error) {
	digest := sha256.Sum256([]byte(refresh))
	return readFamily(tx.QueryRowContext(ctx, "SELECT "+familyCols+" FROM aws_cognito_password_families WHERE digest=? AND account=? AND region=? AND pool_id=? AND client_id=?", digest[:], c.account, c.region, c.pool, c.id))
}
func groupsForClaims(ctx context.Context, tx *sql.Tx, c passwordClient, sub string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.name FROM aws_cognito_memberships e JOIN aws_cognito_membership_groups m USING(account,region,pool_id,generation)
 WHERE e.account=? AND e.region=? AND e.pool_id=? AND e.sub=? ORDER BY m.name`, c.account, c.region, c.pool, sub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if !groupNameRE.MatchString(v) || len(out) >= MembershipLimit {
			return nil, errDirectoryMutation
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func signPasswordToken(claims jwt.MapClaims, key *rsa.PrivateKey) (string, error) {
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = hostedKeyID(&key.PublicKey)
	return t.SignedString(key)
}
func (s *Store) issuePasswordTokens(ctx context.Context, tx *sql.Tx, c passwordClient, u directoryUser, issuer string, f passwordFamily, newFamily bool) (map[string]any, error) {
	now := s.passwordNow().Unix()
	result := map[string]any{"TokenType": "Bearer", "ExpiresIn": passwordSessionSeconds}
	if newFamily {
		// A refresh in the last second of the refresh lifetime can still issue
		// an access token for a full hour. Keep its online revocation state.
		if _, err := tx.ExecContext(ctx, "DELETE FROM aws_cognito_password_families WHERE client_id=? AND sub=? AND expires<=?", c.id, u.sub, now-passwordSessionSeconds); err != nil {
			return nil, err
		}
		refresh := rand.Text() + rand.Text()
		f = passwordFamily{c.account, c.region, c.pool, c.id, u.sub, newDirectoryID(), now, now + passwordRefreshSeconds, 0}
		digest := sha256.Sum256([]byte(refresh))
		before, err := directoryChanges(ctx, tx)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_password_families("+familyCols+",digest) VALUES(?,?,?,?,?,?,?,?,?,?)", f.account, f.region, f.pool, f.client, f.sub, f.origin, f.issued, f.expires, f.revoked, digest[:]); err != nil {
			return nil, err
		}
		if err = exactDirectoryChanges(ctx, tx, before, 1); err != nil {
			return nil, err
		}
		saved, err := familyByRefresh(ctx, tx, c, refresh)
		if err != nil {
			return nil, err
		}
		if saved != f {
			return nil, errDirectoryMutation
		}
		result["RefreshToken"] = refresh
	}
	if f.revoked != 0 || now < f.issued || now >= f.expires || u.status != "CONFIRMED" || !u.enabled {
		return nil, errAppDenied
	}
	keys, err := s.poolKeys(ctx, tx, c, false)
	if err != nil {
		return nil, err
	}
	names, err := groupsForClaims(ctx, tx, c, u.sub)
	if err != nil {
		return nil, err
	}
	for _, use := range []string{"id", "access"} {
		claims := jwt.MapClaims{"iss": issuer, "sub": u.sub, "token_use": use, "iat": now, "exp": now + passwordSessionSeconds, "auth_time": f.issued, "origin_jti": f.origin, "jti": newDirectoryID()}
		if len(names) > 0 {
			claims["cognito:groups"] = slices.Clone(names)
		}
		key, out := keys.id, "IdToken"
		if use == "id" {
			claims["aud"] = c.id
			claims["cognito:username"] = u.name
		} else {
			claims["client_id"] = c.id
			claims["username"] = u.name
			claims["scope"] = "aws.cognito.signin.user.admin"
			key, out = keys.access, "AccessToken"
		}
		raw, err := signPasswordToken(claims, key)
		if err != nil {
			return nil, err
		}
		result[out] = raw
	}
	return map[string]any{"AuthenticationResult": result}, nil
}
func (s *Store) getPasswordUser(ctx context.Context, tx *sql.Tx, account, origin, raw string) (any, error) {
	if raw == "" || len(raw) > 112<<10 {
		return nil, errAppDenied
	}
	unverified := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, unverified); err != nil {
		return nil, errAppDenied
	}
	issuer, _ := unverified.GetIssuer()
	id, ok := strings.CutPrefix(issuer, origin+PasswordIssuerPath)
	if !ok || strings.Contains(id, "/") {
		return nil, errAppDenied
	}
	region, _, ok := strings.Cut(id, "_")
	sc := Scope{account, region}
	if !ok || !sc.valid() || !sc.validPoolID(id) {
		return nil, errAppDenied
	}
	c := passwordClient{account: account, region: region, pool: id}
	keys, err := s.poolKeys(ctx, tx, c, false)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errAppDenied
	}
	if err != nil {
		return nil, err
	}
	claims := jwt.MapClaims{}
	now := s.passwordNow()
	parsed, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		if t.Header["kid"] != hostedKeyID(&keys.access.PublicKey) {
			return nil, errAppDenied
		}
		return &keys.access.PublicKey, nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer), jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil || !parsed.Valid || claims["token_use"] != "access" || claims["scope"] != "aws.cognito.signin.user.admin" {
		return nil, errAppDenied
	}
	client, _ := claims["client_id"].(string)
	sub, _ := claims.GetSubject()
	family, _ := claims["origin_jti"].(string)
	if !passwordClientID.MatchString(client) || !subPattern.MatchString(sub) || !subPattern.MatchString(family) {
		return nil, errAppDenied
	}
	f, err := readFamily(tx.QueryRowContext(ctx, "SELECT "+familyCols+" FROM aws_cognito_password_families WHERE "+groupParent+" AND origin_jti=? AND client_id=? AND sub=?", sc.Account, sc.Region, id, family, client, sub))
	if err != nil {
		return nil, err
	}
	if f.revoked != 0 || now.Unix() < f.issued {
		return nil, errAppDenied
	}
	u, err := findDirectoryUser(ctx, tx, sc, id, sub)
	if errors.Is(err, errNoUser) {
		return nil, errAppDenied
	}
	if err != nil {
		return nil, err
	}
	if !u.enabled || u.status != "CONFIRMED" {
		return nil, errAppDenied
	}
	return map[string]any{"Username": u.name, "UserAttributes": u.wire("UserAttributes")["UserAttributes"]}, nil
}
