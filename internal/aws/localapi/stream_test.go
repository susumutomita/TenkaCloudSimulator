package localapi

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestStreamIsPrivateAndBounded(t *testing.T) {
	cfg := `{"version":"2.0","routes":[{"method":"GET","path":"/albums/{album}/tracks/{n}","authorization":"NONE","integration":"read"}]}`
	req := `{"method":"GET","target":"/albums/a/tracks/9?a=1&a=2","headers":{"authorization":"Bearer unused","Cookie":"ignore","X-Simulator-Test":"ignore"}}`
	input := strings.Join([]string{cfg, req, cfg, `{"method":"GET","target":"/missing"}`, req}, "\n")
	var buf bytes.Buffer
	if err := Run(strings.NewReader(input), &buf, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "ignore") || strings.Contains(buf.String(), "unused") {
		t.Fatal("authority leaked")
	}
	dec := json.NewDecoder(&buf)
	for _, want := range []int{204, 200, 400, 404, 200} {
		var got reply
		if err := dec.Decode(&got); err != nil || got.Status != want {
			t.Fatalf("status %d want %d: %v", got.Status, want, err)
		}
		if want == 200 && (got.Integration != "read" || !bytes.Contains(got.Event, []byte(`"album":"a"`)) || !bytes.Contains(got.Event, []byte(`"a":"1,2"`))) {
			t.Fatal("lost parameters")
		}
		if want != 200 && (got.Event != nil || got.Integration != "") {
			t.Fatal("unexpected invocation")
		}
	}
	for _, invalid := range []string{strings.Replace(cfg, "NONE", "AWS_IAM", 1), strings.Replace(cfg, "NONE", "JWT", 1), strings.Replace(cfg, "NONE", "", 1), strings.Replace(cfg, "{n}", "{album}", 1), strings.Replace(cfg, "{album}", "{album+}", 1), strings.Replace(cfg, "2.0", "3.0", 1)} {
		if Run(strings.NewReader(invalid), &buf, "") == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
}

func TestGatewayGrantsAndParameterPrecedence(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://127.0.0.1:45443/music"
	keys := `{"keys":[{"kid":"one","alg":"RS256","use":"sig","kty":"RSA","e":"AQAB","n":"` + base64.RawURLEncoding.EncodeToString(key.N.Bytes()) + `"}]}`
	now := time.Now().Unix()
	for _, version := range []string{"1.0", "2.0"} {
		t.Run(version, func(t *testing.T) {
			grant := "COGNITO_USER_POOLS"
			a := &authorizer{Issuer: issuer, ClientID: "player", TokenUse: "id", RequiredClaims: map[string]string{"custom:station": "east", "email": ""}}
			if err := json.Unmarshal([]byte(keys), &a.JWKS); err != nil {
				t.Fatal(err)
			}
			claims := jwt.MapClaims{"iss": issuer, "aud": "player", "sub": "user", "exp": now + 60, "iat": now, "auth_time": now, "token_use": "id", "custom:station": "east", "email": "test@example.invalid"}
			bad := []jwt.MapClaims{{"iss": issuer + "/wrong"}, {"sub": ""}, {"exp": now - 10}, {"auth_time": nil}, {"token_use": "access"}, {"custom:station": "west"}, {"custom:station": nil}, {"email": nil}, {"aud": "other"}}
			var scopes []string
			if version == "2.0" {
				grant = "JWT"
				scopes = []string{"album.read", "album.admin"}
				a.RequiredScopes = []string{"profile", "openid"}
				a.TokenUse = "access"
				delete(claims, "aud")
				claims["token_use"] = "access"
				claims["client_id"] = "player"
				claims["scope"] = "openid profile album.read"
				bad[4] = jwt.MapClaims{"token_use": "id"}
				bad = append(bad, jwt.MapClaims{"client_id": "other"}, jwt.MapClaims{"scope": "profile openid"}, jwt.MapClaims{"scope": "openid album.admin"})
			}
			c := config{Version: version, Authorizer: a, Routes: []route{
				{Method: "GET", Path: "/artists/{id}", Authorization: grant, Scopes: scopes, Integration: "artists"},
				{Method: "GET", Path: "/artists/featured", Authorization: "NONE", Integration: "featured"},
			}}
			if err := c.validate(); err != nil {
				t.Fatal(err)
			}
			req := request{Method: "GET", Target: "/artists/featured", Headers: map[string]string{}}
			if c.project(req).Integration != "featured" {
				t.Fatal("literal not selected")
			}
			req.Target = "/artists/summer%20day?format=json"
			if c.project(req).Status != 401 {
				t.Fatal("missing authorization")
			}
			invoke := func(delta jwt.MapClaims) reply {
				payload := maps.Clone(claims)
				maps.Copy(payload, delta)
				token := jwt.NewWithClaims(jwt.SigningMethodRS256, payload)
				token.Header["kid"] = "one"
				signed, err := token.SignedString(key)
				if err != nil {
					t.Fatal(err)
				}
				req.Headers["Authorization"] = "Bearer " + signed
				return c.project(req)
			}
			ok := invoke(nil)
			if ok.Status != 200 || !bytes.Contains(ok.Event, []byte(`"id":"summer day"`)) || !bytes.Contains(ok.Event, []byte(`"auth_time":"`)) || bytes.Contains(ok.Event, []byte("groups")) || bytes.Contains(ok.Event, []byte("roles")) || bytes.Contains(ok.Event, []byte("Bearer")) {
				t.Fatalf("projection status %d", ok.Status)
			}
			if bytes.Contains(ok.Event, []byte(`"jwt":`)) != (version == "2.0") {
				t.Fatal("wrong authorizer envelope")
			}
			for i, delta := range bad {
				got := invoke(delta)
				if got.Status != 401 && got.Status != 403 || got.Event != nil {
					t.Fatalf("grant %d was accepted", i)
				}
			}
			if invoke(jwt.MapClaims{"cognito:groups": []string{"music", "editor"}}).Status != 200 {
				t.Fatal("group projection")
			}
			if version == "1.0" {
				a.TokenUse = "access"
				a.ClientCredentials = true
				if c.validate() == nil {
					t.Fatal("unscoped machine configuration")
				}
			}
			if version == "2.0" {
				a.ClientCredentials = true
				a.RequiredClaims = nil
				a.RequiredScopes = nil
				if invoke(nil).Status == 200 || invoke(jwt.MapClaims{"sub": "player", "auth_time": nil}).Status != 200 {
					t.Fatal("machine/user separation")
				}
			}
		})
	}
}
