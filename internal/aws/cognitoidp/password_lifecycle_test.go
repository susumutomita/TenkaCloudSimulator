package cognitoidp

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Close an actual HTTP/1 connection when the committed handler first tries to
// publish status. No response bytes reach the calling client in this case.
type lostPasswordReply struct {
	http.ResponseWriter
	observed chan error
}

func (w lostPasswordReply) WriteHeader(status int) {
	conn, _, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		err = conn.Close()
	}
	if err == nil && status != http.StatusOK {
		err = errors.New("the application did not attempt a success response")
	}
	w.observed <- err
}
func (w lostPasswordReply) Write(_ []byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPasswordClientDeletionPreservesFederationClient(t *testing.T) {
	ctx := t.Context()
	s, db := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := s.create(ctx, scope, "shared pool")
	if err != nil {
		t.Fatal(err)
	}
	publisher := federationPublisherFor(t, s, scope, federationAllow)
	if _, err := publisher.addProvider(ctx, pool.ID, federationProviderFixture(t, "Keycloak")); err != nil {
		t.Fatal(err)
	}
	federated, err := publisher.addClient(ctx, pool.ID, federationInput())
	if err != nil {
		t.Fatal(err)
	}
	before, revision, err := publisher.configuration(ctx, pool.ID)
	if err != nil || before.clientIndex(federated.ID) < 0 {
		t.Fatal("missing registered federation client", err)
	}
	optedIn, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []*Store{s, optedIn} {
		handler := NewHTTPHandler(store, scope, Actor{"test", "fixture"}, federationAllow)
		groupWire(t, handler, "DeleteUserPoolClient", map[string]any{"UserPoolId": pool.ID, "ClientId": federated.ID}, 400, "UnknownOperationException")
		after, currentRevision, err := publisher.configuration(ctx, pool.ID)
		if err != nil || currentRevision != revision || !reflect.DeepEqual(before, after) {
			t.Fatal("deletion changed the saved federation configuration", err)
		}
	}
}

func TestPasswordClientRegistrationAuthenticationAndRevocation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "directory.db")
	var owner atomic.Pointer[Store]
	var clock atomic.Int64
	clock.Store(time.Now().Unix())
	open := func() *core.Store {
		db, err := core.New(file)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewStore(db.Database())
		if err != nil {
			t.Fatal(err)
		}
		s.authClock = func() time.Time { return time.Unix(clock.Load(), 0) }
		owner.Store(s)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"admin", "admin"}
	p, err := owner.Load().create(t.Context(), scope, "password")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	admin := func(op string, f map[string]any, status int, code string) map[string]any {
		f["UserPoolId"] = p.ID
		h := NewHTTPHandler(owner.Load(), scope, actor, func(_ context.Context, action, arn string) bool {
			if action != "cognito-idp:"+op || arn != scope.arn(p.ID) {
				t.Fatal("incorrect admin admission")
			}
			return allow
		})
		return groupWire(t, h, op, f, status, code)
	}
	clientFields := func() map[string]any {
		return map[string]any{"ClientName": "native-password", "ExplicitAuthFlows": []string{passwordAuthFlow, refreshAuthFlow}, "PreventUserExistenceErrors": "ENABLED", "GenerateSecret": false, "EnableTokenRevocation": true}
	}
	allow = false
	admin("CreateUserPoolClient", clientFields(), 403, "AccessDeniedException")
	allow = true
	for _, name := range []string{"GenerateSecret", "EnableTokenRevocation"} {
		f := clientFields()
		f[name] = name == "GenerateSecret"
		admin("CreateUserPoolClient", f, 400, "InvalidParameterException")
	}
	client := admin("CreateUserPoolClient", clientFields(), 200, "")["UserPoolClient"].(map[string]any)
	id := client["ClientId"].(string)
	if admin("DescribeUserPoolClient", map[string]any{"ClientId": id}, 200, "")["UserPoolClient"].(map[string]any)["ClientId"] != id || client["ClientSecret"] != nil {
		t.Fatal("incorrect public client")
	}
	other := admin("CreateUserPoolClient", clientFields(), 200, "")["UserPoolClient"].(map[string]any)["ClientId"].(string)
	var loseNext atomic.Bool
	lost := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if loseNext.CompareAndSwap(true, false) {
			w = lostPasswordReply{w, lost}
		}
		owner.Load().ServePasswordPublic(w, r, scope.Account)
	}))
	defer srv.Close()
	public := func(op string, f map[string]any, status int, code string) map[string]any {
		t.Helper()
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := http.NewRequest("POST", srv.URL+"/", bytes.NewReader(b))
		r.Header.Set("X-Amz-Target", TargetPrefix+op)
		r.Header.Set("Content-Type", JSONMediaType)
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		actual := resp.Header.Get("X-Amzn-Errortype")
		if resp.StatusCode != status || actual != code {
			t.Fatalf("%s returned %d/%s; expected %d/%s", op, resp.StatusCode, actual, status, code)
		}
		if resp.ContentLength == 0 {
			return nil
		}
		var v map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			t.Fatal("invalid result for", op)
		}
		return v
	}
	loseResponse := func(op string, fields map[string]any) {
		t.Helper()
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequest("POST", srv.URL+"/", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Amz-Target", TargetPrefix+op)
		r.Header.Set("Content-Type", JSONMediaType)
		loseNext.Store(true)
		resp, err := srv.Client().Do(r)
		if resp != nil {
			resp.Body.Close()
			t.Fatal("lost response reached the caller")
		}
		if !errors.Is(err, io.EOF) {
			t.Fatalf("unexpected result of discarded response: %v", err)
		}
		if err := <-lost; err != nil {
			t.Fatal(err)
		}
	}
	pw := "Synthetic-Group-Password7"
	signup := map[string]any{"ClientId": id, "Username": "learner", "Password": pw}
	signed := public("SignUp", signup, 200, "")
	sub := signed["UserSub"].(string)
	if signed["UserConfirmed"] != false || signed["Session"] != nil || signed["CodeDeliveryDetails"] != nil {
		t.Fatal("invented delivery")
	}
	public("SignUp", signup, 400, "UsernameExistsException")
	login := func(name, password string, status int, code string) map[string]any {
		return public("InitiateAuth", map[string]any{"ClientId": id, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": name, "PASSWORD": password}}, status, code)
	}
	login("learner", pw, 400, "UserNotConfirmedException")
	login("absent", pw, 400, "NotAuthorizedException")
	login("learner", "wrong", 400, "NotAuthorizedException")
	if u := admin("AdminGetUser", map[string]any{"Username": sub}, 200, ""); u["UserStatus"] != "UNCONFIRMED" {
		t.Fatal("wrong initial status")
	}
	allow = false
	admin("AdminConfirmSignUp", map[string]any{"Username": sub}, 403, "AccessDeniedException")
	allow = true
	clock.Add(1)
	admin("AdminConfirmSignUp", map[string]any{"Username": sub}, 200, "")
	admin("AdminConfirmSignUp", map[string]any{"Username": sub}, 400, "NotAuthorizedException")
	if u := admin("AdminGetUser", map[string]any{"Username": sub}, 200, ""); u["UserStatus"] != "CONFIRMED" || u["UserLastModifiedDate"].(float64) <= u["UserCreateDate"].(float64) {
		t.Fatal("confirmation did not persist")
	}
	admin("CreateGroup", map[string]any{"GroupName": "readers"}, 200, "")
	admin("AdminAddUserToGroup", map[string]any{"Username": sub, "GroupName": "readers"}, 200, "")
	first := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	second := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	third := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	issuer := srv.URL + PasswordIssuerPath + p.ID
	response, err := srv.Client().Get(issuer + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var ks struct{ Keys []map[string]string }
	if response.StatusCode != 200 || json.NewDecoder(response.Body).Decode(&ks) != nil || len(ks.Keys) != 2 {
		t.Fatal("invalid JWKS")
	}
	publicKeys := map[string]*rsa.PublicKey{}
	for _, k := range ks.Keys {
		if len(k) != 6 || k["kty"] != "RSA" || k["alg"] != "RS256" || k["use"] != "sig" || k["e"] != "AQAB" {
			t.Fatal("invalid public signing key")
		}
		n, err := base64.RawURLEncoding.DecodeString(k["n"])
		if err != nil {
			t.Fatal("invalid key modulus")
		}
		publicKeys[k["kid"]] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537}
	}
	if len(publicKeys) != 2 {
		t.Fatal("key purpose collapsed")
	}
	verify := func(token, use string) (jwt.MapClaims, string) {
		t.Helper()
		claims := jwt.MapClaims{}
		kid := ""
		opts := []jwt.ParserOption{jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer), jwt.WithExpirationRequired(), jwt.WithTimeFunc(func() time.Time { return time.Unix(clock.Load(), 0) })}
		if use == "id" {
			opts = append(opts, jwt.WithAudience(id))
		}
		valid, err := jwt.ParseWithClaims(token, claims, func(j *jwt.Token) (any, error) { kid, _ = j.Header["kid"].(string); return publicKeys[kid], nil }, opts...)
		if err != nil || !valid.Valid || claims["sub"] != sub || claims["token_use"] != use || !subPattern.MatchString(claims["jti"].(string)) {
			t.Fatal("JWT verification failed for", use)
		}
		return claims, kid
	}
	access := func(toks map[string]any) string { return toks["AccessToken"].(string) }
	refresh := func(toks map[string]any) string { return toks["RefreshToken"].(string) }
	get := func(token string, status int, code string) map[string]any {
		return public("GetUser", map[string]any{"AccessToken": token}, status, code)
	}
	c1, k1 := verify(access(first), "access")
	id1, k2 := verify(first["IdToken"].(string), "id")
	c2, _ := verify(access(second), "access")
	if k1 == k2 || c1["origin_jti"] != id1["origin_jti"] || c1["origin_jti"] == c2["origin_jti"] || c1["jti"] == id1["jti"] || c1["client_id"] != id || c1["scope"] != "aws.cognito.signin.user.admin" || c1["cognito:groups"].([]any)[0] != "readers" {
		t.Fatal("issued claims incorrect")
	}
	if first["TokenType"] != "Bearer" || first["ExpiresIn"] != float64(passwordSessionSeconds) || get(access(first), 200, "")["Username"] != "learner" {
		t.Fatal("GetUser result disagrees with verified subject")
	}
	get(first["IdToken"].(string), 400, "NotAuthorizedException")
	familyCount := func() int {
		t.Helper()
		var count int
		if err := db.Database().QueryRow("SELECT count(*) FROM aws_cognito_password_families WHERE client_id=? AND sub=?", id, sub).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	beforeLoss := familyCount()
	loseResponse("InitiateAuth", map[string]any{"ClientId": id, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": "learner", "PASSWORD": pw}})
	if familyCount() != beforeLoss+1 {
		t.Fatal("committed login was lost with its HTTP response")
	}
	deliberate := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	if familyCount() != beforeLoss+2 {
		t.Fatal("a new login did not create an independent family")
	}
	get(access(deliberate), 200, "")
	loseResponse("RevokeToken", map[string]any{"ClientId": id, "Token": refresh(deliberate)})
	get(access(deliberate), 400, "NotAuthorizedException")
	get(access(first), 200, "")
	public("RevokeToken", map[string]any{"ClientId": id, "Token": refresh(deliberate)}, 200, "")
	renew := func(client, token string, status int, code string) map[string]any {
		return public("InitiateAuth", map[string]any{"ClientId": client, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]string{"REFRESH_TOKEN": token}}, status, code)
	}
	renew(other, refresh(first), 400, "NotAuthorizedException")
	admin("AdminRemoveUserFromGroup", map[string]any{"Username": "learner", "GroupName": "readers"}, 200, "")
	newTokens := renew(id, refresh(first), 200, "")["AuthenticationResult"].(map[string]any)
	newClaims, _ := verify(access(newTokens), "access")
	if newTokens["RefreshToken"] != nil || newClaims["origin_jti"] != c1["origin_jti"] || newClaims["jti"] == c1["jti"] || newClaims["cognito:groups"] != nil {
		t.Fatal("refresh changed family or retained stale membership")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	open()
	get(access(first), 200, "")
	revoke := func(client string, token string, status int, code string) {
		public("RevokeToken", map[string]any{"ClientId": client, "Token": token}, status, code)
	}
	revoke(other, refresh(first), 400, "UnauthorizedException")
	revoke("unknown", refresh(first), 400, "UnauthorizedException")
	revoke(id, access(first), 400, "UnsupportedTokenTypeException")
	revoke(id, first["IdToken"].(string), 400, "UnsupportedTokenTypeException")
	get(access(first), 200, "")
	revoke(id, refresh(first), 200, "")
	revoke(id, refresh(first), 200, "")
	get(access(first), 400, "NotAuthorizedException")
	get(access(newTokens), 400, "NotAuthorizedException")
	renew(id, refresh(first), 400, "NotAuthorizedException")
	verify(access(first), "access")
	get(access(second), 200, "")
	clock.Add(passwordSessionSeconds)
	get(access(second), 400, "NotAuthorizedException")
	later := renew(id, refresh(second), 200, "")["AuthenticationResult"].(map[string]any)
	get(access(later), 200, "")
	clock.Add(passwordRefreshSeconds - passwordSessionSeconds - 1)
	lastSecond := renew(id, refresh(second), 200, "")["AuthenticationResult"].(map[string]any)
	lastRevocable := renew(id, refresh(third), 200, "")["AuthenticationResult"].(map[string]any)
	clock.Add(1)
	renew(id, refresh(second), 400, "NotAuthorizedException")
	get(access(later), 400, "NotAuthorizedException")
	get(access(lastSecond), 200, "")
	login("learner", pw, 200, "")
	get(access(lastRevocable), 200, "")
	revoke(id, refresh(third), 200, "")
	get(access(lastRevocable), 400, "NotAuthorizedException")
	verify(access(lastRevocable), "access")
	get(access(lastSecond), 200, "")
	clock.Add(passwordSessionSeconds - 2)
	get(access(lastSecond), 200, "")
	clock.Add(1)
	get(access(lastSecond), 400, "NotAuthorizedException")
	final := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	admin("AdminDeleteUser", map[string]any{"Username": "learner"}, 200, "")
	get(access(final), 400, "NotAuthorizedException")
	renew(id, refresh(final), 400, "NotAuthorizedException")
	replacement := public("SignUp", signup, 200, "")
	if replacement["UserSub"] == sub {
		t.Fatal("reused deleted signup subject")
	}
	admin("AdminConfirmSignUp", map[string]any{"Username": "learner"}, 200, "")
	last := login("learner", pw, 200, "")["AuthenticationResult"].(map[string]any)
	admin("DeleteUserPoolClient", map[string]any{"ClientId": id}, 200, "")
	get(access(last), 400, "NotAuthorizedException")
	renew(id, refresh(last), 400, "ResourceNotFoundException")
	admin("DeleteUserPoolClient", map[string]any{"ClientId": other}, 200, "")
	if err = owner.Load().delete(t.Context(), scope, p.ID); err != nil {
		t.Fatal(err)
	}
	res, err := srv.Client().Get(issuer + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal("retired pool keys still visible")
	}
}

func TestPasswordPublicRejectsUntrustedOrigin(t *testing.T) {
	s, _ := poolFixture(t)
	r := httptest.NewRequest("POST", "http://example.invalid/", strings.NewReader("{}"))
	r.Header.Set("X-Amz-Target", TargetPrefix+"GetUser")
	w := httptest.NewRecorder()
	s.ServePasswordPublic(w, r, "012345678901")
	if w.Code != 403 {
		t.Fatal("untrusted issuer accepted")
	}
}
