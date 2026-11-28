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

func passwordPublicCall(t *testing.T, srv *httptest.Server, op string, f map[string]any, status int, code string) map[string]any {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest("POST", srv.URL+"/", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Amz-Target", TargetPrefix+op)
	r.Header.Set("Content-Type", JSONMediaType)
	return passwordJSONResponse(t, srv, r, op, status, code)
}

func passwordJSONResponse(t *testing.T, srv *httptest.Server, r *http.Request, op string, status int, code string) map[string]any {
	t.Helper()
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if r.URL.Scheme == "https" && (resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0) {
		t.Fatal("missing verified TLS connection")
	}
	actual := resp.Header.Get("X-Amzn-Errortype")
	if resp.StatusCode != status || actual != code {
		t.Fatalf("%s returned %d/%s; expected %d/%s", op, resp.StatusCode, actual, status, code)
	}
	if resp.ContentLength == 0 {
		if code != "" {
			t.Fatal("missing native error body for", op)
		}
		return nil
	}
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal("invalid result for", op)
	}
	if code != "" {
		message, ok := v["message"].(string)
		if len(v) != 2 || v["__type"] != code || !ok || message == "" {
			t.Fatal("invalid native error body for", op)
		}
	}
	return v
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
		return passwordPublicCall(t, srv, op, f, status, code)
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
	keys := passwordPublicKeys(t, srv, p.ID, http.StatusOK)
	checkKeys := func() {
		t.Helper()
		if !reflect.DeepEqual(keys, passwordPublicKeys(t, srv, p.ID, http.StatusOK)) {
			t.Fatal("published pool keys changed during the session lifecycle")
		}
	}
	publicKeys := map[string]*rsa.PublicKey{}
	for _, k := range keys {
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
	checkKeys()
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
	checkKeys()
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
	checkKeys()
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
	checkKeys()
	if err = owner.Load().delete(t.Context(), scope, p.ID); err != nil {
		t.Fatal(err)
	}
	passwordPublicKeys(t, srv, p.ID, http.StatusNotFound)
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

func passwordPublicKeys(t *testing.T, srv *httptest.Server, pool string, status int) map[string]map[string]string {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + PasswordIssuerPath + pool + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatalf("public keys returned HTTP %d, expected %d", resp.StatusCode, status)
	}
	if status == http.StatusNotFound {
		return nil
	}
	var document map[string][]map[string]string
	if resp.Header.Get("Content-Type") != "application/json" || json.NewDecoder(resp.Body).Decode(&document) != nil ||
		len(document) != 1 || len(document["keys"]) != 2 {
		t.Fatal("invalid public key document")
	}
	byID := make(map[string]map[string]string)
	for _, key := range document["keys"] {
		id := key["kid"]
		if id == "" || byID[id] != nil {
			t.Fatal("missing or duplicate public key identity")
		}
		byID[id] = key
	}
	return byID
}

func TestPasswordClientAndPublicInputContracts(t *testing.T) {
	s, db := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := s.create(t.Context(), scope, "participant directory")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.create(t.Context(), scope, "separate directory")
	if err != nil {
		t.Fatal(err)
	}
	retired, err := s.create(t.Context(), scope, "retired directory")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.delete(t.Context(), scope, retired.ID); err != nil {
		t.Fatal(err)
	}
	admin := NewHTTPHandler(s, scope, Actor{"admin", "fixture"}, federationAllow)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServePasswordPublic(w, r, scope.Account)
	}))
	defer srv.Close()
	passwordPublicKeys(t, srv, pool.ID, http.StatusNotFound)

	const password = "Local-Participant-Password7"
	flows := []string{refreshAuthFlow, passwordAuthFlow}
	client := groupWire(t, admin, "CreateUserPoolClient", map[string]any{
		"UserPoolId": pool.ID, "ClientName": "default client", "ExplicitAuthFlows": flows,
	}, 200, "")["UserPoolClient"].(map[string]any)
	id := client["ClientId"].(string)
	if client["PreventUserExistenceErrors"] != "LEGACY" || client["EnableTokenRevocation"] != true ||
		client["ClientSecret"] != nil || !reflect.DeepEqual(client["ExplicitAuthFlows"], []any{passwordAuthFlow, refreshAuthFlow}) ||
		client["AccessTokenValidity"] != float64(1) || client["IdTokenValidity"] != float64(1) || client["RefreshTokenValidity"] != float64(30) ||
		!reflect.DeepEqual(client["TokenValidityUnits"], map[string]any{"AccessToken": "hours", "IdToken": "hours", "RefreshToken": "days"}) {
		t.Fatal("incorrect defaults for the public password client")
	}
	keys := passwordPublicKeys(t, srv, pool.ID, http.StatusOK)
	siblingBefore := passwordRowsDigest(t, db.Database())
	passwordPublicKeys(t, srv, sibling.ID, http.StatusNotFound)
	if siblingBefore != passwordRowsDigest(t, db.Database()) {
		t.Fatal("reading an unprovisioned key document changed the directory")
	}
	enabled := groupWire(t, admin, "CreateUserPoolClient", map[string]any{
		"UserPoolId": pool.ID, "ClientName": "private errors", "ExplicitAuthFlows": flows, "PreventUserExistenceErrors": "ENABLED",
	}, 200, "")["UserPoolClient"].(map[string]any)["ClientId"].(string)
	if !reflect.DeepEqual(keys, passwordPublicKeys(t, srv, pool.ID, http.StatusOK)) {
		t.Fatal("a second app client replaced its pool's public keys")
	}
	signup := passwordPublicCall(t, srv, "SignUp", map[string]any{
		"ClientId": id, "Username": "registered", "Password": password, "UserAttributes": []any{},
	}, 200, "")
	sub := signup["UserSub"].(string)
	groupWire(t, admin, "AdminConfirmSignUp", map[string]any{"UserPoolId": pool.ID, "Username": "registered"}, 200, "")
	groupWire(t, admin, "AdminCreateUser", map[string]any{
		"UserPoolId": pool.ID, "Username": "invited", "MessageAction": "SUPPRESS", "TemporaryPassword": password,
	}, 200, "")

	login := func(client, user string) map[string]any {
		return map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": user, "PASSWORD": password}}
	}
	session := passwordPublicCall(t, srv, "InitiateAuth", login(id, "registered"), 200, "")["AuthenticationResult"].(map[string]any)
	token := session["AccessToken"].(string)
	wantUser := map[string]any{"Username": "registered", "UserAttributes": []any{map[string]any{"Name": "sub", "Value": sub}}}
	readUser := func(t *testing.T) {
		t.Helper()
		actual := passwordPublicCall(t, srv, "GetUser", map[string]any{"AccessToken": token}, 200, "")
		if !reflect.DeepEqual(actual, wantUser) {
			t.Fatal("GetUser lost or replaced the registered user")
		}
	}
	readUser(t)

	for _, tc := range []struct {
		name, operation, code string
		input                 map[string]any
	}{
		{"missing pool", "CreateUserPoolClient", "InvalidParameterException", map[string]any{"ClientName": "other", "ExplicitAuthFlows": flows}},
		{"retired pool", "CreateUserPoolClient", "ResourceNotFoundException", map[string]any{"UserPoolId": retired.ID, "ClientName": "other", "ExplicitAuthFlows": flows}},
		{"missing flow", "CreateUserPoolClient", "InvalidParameterException", map[string]any{"UserPoolId": pool.ID, "ClientName": "other", "ExplicitAuthFlows": []string{passwordAuthFlow}}},
		{"duplicate flow", "CreateUserPoolClient", "InvalidParameterException", map[string]any{"UserPoolId": pool.ID, "ClientName": "other", "ExplicitAuthFlows": []string{refreshAuthFlow, refreshAuthFlow}}},
		{"unknown error policy", "CreateUserPoolClient", "InvalidParameterException", map[string]any{"UserPoolId": pool.ID, "ClientName": "other", "ExplicitAuthFlows": flows, "PreventUserExistenceErrors": "DEFAULT"}},
		{"unsupported callback URLs", "CreateUserPoolClient", "InvalidParameterException", map[string]any{"UserPoolId": pool.ID, "ClientName": "other", "ExplicitAuthFlows": flows, "CallbackURLs": []string{"https://example.invalid"}}},
		{"describe sibling client", "DescribeUserPoolClient", "ResourceNotFoundException", map[string]any{"UserPoolId": sibling.ID, "ClientId": id}},
		{"delete sibling client", "DeleteUserPoolClient", "ResourceNotFoundException", map[string]any{"UserPoolId": sibling.ID, "ClientId": id}},
		{"confirm absent user", "AdminConfirmSignUp", "UserNotFoundException", map[string]any{"UserPoolId": sibling.ID, "Username": "registered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := passwordRowsDigest(t, db.Database())
			groupWire(t, admin, tc.operation, tc.input, 400, tc.code)
			if before != passwordRowsDigest(t, db.Database()) {
				t.Fatal("rejected client or confirmation request changed saved state")
			}
			readUser(t)
		})
	}
	gotClient := groupWire(t, admin, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool.ID, "ClientId": id}, 200, "")
	if !reflect.DeepEqual(gotClient["UserPoolClient"], client) {
		t.Fatal("client registration changed after refused management calls")
	}

	for _, tc := range []struct {
		name, operation, code string
		input                 map[string]any
	}{
		{"signup requires name", "SignUp", "InvalidParameterException", map[string]any{"ClientId": id, "Password": password}},
		{"signup password policy", "SignUp", "InvalidPasswordException", map[string]any{"ClientId": id, "Username": "new", "Password": "short"}},
		{"unsupported signup attributes", "SignUp", "InvalidParameterException", map[string]any{"ClientId": id, "Username": "new", "Password": password, "UserAttributes": []any{map[string]string{"Name": "email", "Value": "test@example.invalid"}}}},
		{"unknown signup client", "SignUp", "ResourceNotFoundException", map[string]any{"ClientId": "unknown", "Username": "new", "Password": password}},
		{"missing auth parameters", "InitiateAuth", "InvalidParameterException", map[string]any{"ClientId": id, "AuthFlow": "USER_PASSWORD_AUTH"}},
		{"missing password", "InitiateAuth", "InvalidParameterException", map[string]any{"ClientId": id, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": "registered"}}},
		{"unsupported auth flow", "InitiateAuth", "InvalidParameterException", map[string]any{"ClientId": id, "AuthFlow": "USER_SRP_AUTH", "AuthParameters": map[string]string{"USERNAME": "registered"}}},
		{"legacy missing user", "InitiateAuth", "UserNotFoundException", login(id, "absent")},
		{"enabled missing user", "InitiateAuth", "NotAuthorizedException", login(enabled, "absent")},
		{"invited user needs password change", "InitiateAuth", "NotAuthorizedException", login(id, "invited")},
		{"refresh missing grant", "InitiateAuth", "NotAuthorizedException", map[string]any{"ClientId": id, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]string{}}},
		{"refresh using login parameters", "InitiateAuth", "InvalidParameterException", map[string]any{"ClientId": id, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]string{"USERNAME": "registered"}}},
		{"read without access token", "GetUser", "NotAuthorizedException", map[string]any{}},
		{"read using refresh token", "GetUser", "NotAuthorizedException", map[string]any{"AccessToken": session["RefreshToken"]}},
		{"read with unexpected client selector", "GetUser", "InvalidParameterException", map[string]any{"AccessToken": token, "ClientId": id}},
		{"revoke requires token", "RevokeToken", "InvalidParameterException", map[string]any{"ClientId": id}},
		{"revoke with wrong client", "RevokeToken", "UnauthorizedException", map[string]any{"ClientId": enabled, "Token": session["RefreshToken"]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := passwordRowsDigest(t, db.Database())
			passwordPublicCall(t, srv, tc.operation, tc.input, 400, tc.code)
			if before != passwordRowsDigest(t, db.Database()) {
				t.Fatal("rejected participant operation changed saved state")
			}
			readUser(t)
		})
	}
	// Corrected requests use the same previously rejected name and grant.
	signup = passwordPublicCall(t, srv, "SignUp", map[string]any{"ClientId": id, "Username": "new", "Password": password}, 200, "")
	if signup["UserConfirmed"] != false || !subPattern.MatchString(signup["UserSub"].(string)) || signup["UserSub"] == sub {
		t.Fatal("corrected registration did not create its own unconfirmed subject")
	}
	renewed := passwordPublicCall(t, srv, "InitiateAuth", map[string]any{
		"ClientId": id, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]any{"REFRESH_TOKEN": session["RefreshToken"]},
	}, 200, "")["AuthenticationResult"].(map[string]any)
	if _, returned := renewed["RefreshToken"]; returned {
		t.Fatal("refresh returned a replacement opaque grant")
	}
	refreshedUser := passwordPublicCall(t, srv, "GetUser", map[string]any{"AccessToken": renewed["AccessToken"]}, 200, "")
	if !reflect.DeepEqual(refreshedUser, wantUser) {
		t.Fatal("corrected refresh did not preserve its registered user")
	}
	if result := passwordPublicCall(t, srv, "RevokeToken", map[string]any{"ClientId": id, "Token": session["RefreshToken"]}, 200, ""); result != nil {
		t.Fatal("revocation should have an empty success response")
	}
	passwordPublicCall(t, srv, "GetUser", map[string]any{"AccessToken": renewed["AccessToken"]}, 400, "NotAuthorizedException")

}

func TestPasswordPublicTLSDiscoveryAndWireLimits(t *testing.T) {
	s, db := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := s.create(t.Context(), scope, "TLS directory")
	if err != nil {
		t.Fatal(err)
	}
	admin := NewHTTPHandler(s, scope, Actor{"admin", "fixture"}, federationAllow)
	client := groupWire(t, admin, "CreateUserPoolClient", map[string]any{
		"UserPoolId": pool.ID, "ClientName": "participant", "ExplicitAuthFlows": []string{passwordAuthFlow, refreshAuthFlow},
	}, 200, "")["UserPoolClient"].(map[string]any)["ClientId"].(string)
	// The gateway uses this same selector after authenticating the team. The
	// standard TLS test server supplies real peer and local socket addresses.
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsPasswordPublicRequest(r) {
			t.Error("the provider did not select the participant or discovery request")
			http.NotFound(w, r)
			return
		}
		s.ServePasswordPublic(w, r, scope.Account)
	})
	srv := httptest.NewTLSServer(public)
	defer srv.Close()
	const pw = "Local-Directory-Password7"
	enrolled := passwordPublicCall(t, srv, "SignUp", map[string]any{"ClientId": client, "Username": "reader", "Password": pw}, 200, "")
	sub := enrolled["UserSub"].(string)
	groupWire(t, admin, "AdminConfirmSignUp", map[string]any{"UserPoolId": pool.ID, "Username": "reader"}, 200, "")
	params := map[string]string{"USERNAME": "reader", "PASSWORD": pw}
	login := map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": params}
	access := func(server *httptest.Server) string {
		t.Helper()
		result := passwordPublicCall(t, server, "InitiateAuth", login, 200, "")
		return result["AuthenticationResult"].(map[string]any)["AccessToken"].(string)
	}
	token := access(srv)
	keys := passwordPublicKeys(t, srv, pool.ID, http.StatusOK)
	claims := jwt.MapClaims{}
	signed, err := jwt.ParseWithClaims(token, claims, func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		key := keys[kid]
		modulus, err := base64.RawURLEncoding.DecodeString(key["n"])
		if err != nil || len(modulus) != 256 || key["e"] != "AQAB" || key["alg"] != "RS256" {
			return nil, errors.New("unexpected public key for the TLS issuer")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: 65537}, nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(srv.URL+PasswordIssuerPath+pool.ID), jwt.WithSubject(sub), jwt.WithExpirationRequired())
	if err != nil || !signed.Valid || claims["client_id"] != client || claims["token_use"] != "access" {
		t.Fatal("the discovered keys and TLS issuer do not verify the issued access token")
	}
	user := map[string]any{"Username": "reader", "UserAttributes": []any{map[string]any{"Name": "sub", "Value": sub}}}
	read := func(t *testing.T, server *httptest.Server, grant string) {
		t.Helper()
		got := passwordPublicCall(t, server, "GetUser", map[string]any{"AccessToken": grant}, 200, "")
		if !reflect.DeepEqual(got, user) {
			t.Fatal("the working session did not read the enrolled subject")
		}
	}
	read(t, srv, token)
	before := passwordRowsDigest(t, db.Database())
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		if passwordRowsDigest(t, db.Database()) != before {
			t.Fatal("read or rejected request changed durable directory state")
		}
		read(t, srv, token)
	}
	wireBody := func(fields map[string]any) string {
		t.Helper()
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	request := func(t *testing.T, method, path, op, media, body string) *http.Request {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if op != "" {
			r.Header.Set("X-Amz-Target", TargetPrefix+op)
		}
		if media != "" {
			r.Header.Set("Content-Type", media)
		}
		return r
	}

	discovery := PasswordIssuerPath + pool.ID + "/.well-known/jwks.json"
	for _, tc := range []struct{ name, method, path, op string }{
		{"wrong discovery method", "POST", discovery, ""},
		{"missing pool in path", "GET", PasswordIssuerPath + ".well-known/jwks.json", ""},
		{"wrong discovery suffix", "GET", PasswordIssuerPath + pool.ID + "/.well-known/keys.json", ""},
		{"service action on key discovery", "GET", discovery, "GetUser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.Client().Do(request(t, tc.method, tc.path, tc.op, "", ""))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Amzn-Errortype") != "" || string(body) != "404 page not found\n" {
				t.Fatal("wrong discovery route did not return a plain HTTP 404")
			}
			assertUnchanged(t)
		})
	}

	getBody := wireBody(map[string]any{"AccessToken": token})
	const requestLimit = 128 << 10
	exact := getBody + strings.Repeat(" ", requestLimit-len(getBody))
	requestAtLimit := request(t, "POST", "/", "GetUser", JSONMediaType+"; charset=utf-8", exact)
	if got := passwordJSONResponse(t, srv, requestAtLimit, "GetUser", 200, ""); !reflect.DeepEqual(got, user) {
		t.Fatal("valid maximum-size JSON request lost the subject")
	}
	for _, tc := range []struct{ name, method, path, op, media, body string }{
		{"read uses POST", "GET", "/", "GetUser", JSONMediaType, ""},
		{"action uses root path", "POST", "/GetUser", "GetUser", JSONMediaType, getBody},
		{"plain JSON media type", "POST", "/", "GetUser", "application/json", getBody},
		{"empty request body", "POST", "/", "GetUser", JSONMediaType, ""},
		{"incomplete JSON object", "POST", "/", "GetUser", JSONMediaType, "{"},
		{"request above byte limit", "POST", "/", "GetUser", JSONMediaType, exact + " "},
		{"signup metadata outside profile", "POST", "/", "SignUp", JSONMediaType, wireBody(map[string]any{"ClientId": client, "Username": "prospective", "Password": pw, "ClientMetadata": map[string]string{"screen": "enrollment"}})},
		{"login metadata outside profile", "POST", "/", "InitiateAuth", JSONMediaType, wireBody(map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": params, "ClientMetadata": map[string]string{"screen": "signin"}})},
		{"password flow requires password parameter", "POST", "/", "InitiateAuth", JSONMediaType, wireBody(map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": "reader", "ANSWER": pw}})},
		{"overlong revoke field", "POST", "/", "RevokeToken", JSONMediaType, wireBody(map[string]any{"ClientId": client, "Token": strings.Repeat("a", 1025)})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passwordJSONResponse(t, srv, request(t, tc.method, tc.path, tc.op, tc.media, tc.body), tc.op, 400, "InvalidParameterException")
			assertUnchanged(t)
		})
	}

	// Both listeners publish the same pool keys. The second rejects the first
	// listener's access token and accepts an access token it issues itself.
	moved := httptest.NewTLSServer(public)
	defer moved.Close()
	if srv.URL == moved.URL || !reflect.DeepEqual(keys, passwordPublicKeys(t, moved, pool.ID, 200)) {
		t.Fatal("the same pool should publish the same keys on a different listener")
	}
	passwordPublicCall(t, moved, "GetUser", map[string]any{"AccessToken": token}, 400, "NotAuthorizedException")
	assertUnchanged(t)
	read(t, moved, access(moved))
}
