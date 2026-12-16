package localapi

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// The owner pins a local issuer and its public keys over a private pipe.
// No URL or key supplied in a request is ever dereferenced.
type authorizer struct {
	ClientCredentials bool
	Issuer            string
	ClientID          string
	TokenUse          string
	JWKS              struct {
		Keys []struct{ Kid, Kty, Use, Alg, N, E string }
	}
	RequiredClaims map[string]string
	RequiredScopes []string
	keys           map[string]*rsa.PublicKey
}

var errConfig = errors.New("invalid local API configuration")
var errGrant = errors.New("invalid local API token")

func (a *authorizer) init() error {
	u, err := url.Parse(a.Issuer)
	if err != nil || u.Scheme != "https" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.Port() == "" || u.RawQuery != "" || u.Fragment != "" || a.ClientID == "" || (a.TokenUse != "id" && a.TokenUse != "access") {
		return errConfig
	}
	if a.ClientCredentials && a.TokenUse != "access" {
		return errConfig
	}
	a.keys = make(map[string]*rsa.PublicKey)
	for _, k := range a.JWKS.Keys {
		raw, err := base64.RawURLEncoding.DecodeString(k.N)
		n := new(big.Int).SetBytes(raw)
		if err != nil || k.Kty != "RSA" || k.Alg != "RS256" || k.Use != "sig" || k.E != "AQAB" || k.Kid == "" || a.keys[k.Kid] != nil || n.BitLen() < 2048 || n.BitLen() > 4096 {
			return errConfig
		}
		a.keys[k.Kid] = &rsa.PublicKey{N: n, E: 65537}
	}
	if len(a.keys) == 0 {
		return errConfig
	}
	return nil
}

func (a *authorizer) verify(header string, scopes []string) (map[string]string, int) {
	bearer, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || len(bearer) > 32768 {
		return nil, 401
	}
	claims := jwt.MapClaims{}
	t, err := jwt.ParseWithClaims(bearer, claims, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		if key := a.keys[kid]; key != nil {
			return key, nil
		}
		return nil, errGrant
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(a.Issuer), jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithJSONNumber())
	if err != nil || !t.Valid || claims["token_use"] != a.TokenUse {
		return nil, 401
	}
	sub, _ := claims.GetSubject()
	authTime, _ := claims["auth_time"].(json.Number)
	when, _ := authTime.Int64()
	if sub == "" || (!a.ClientCredentials && when <= 0) || a.ClientCredentials && (sub != a.ClientID || len(scopes) == 0 || claims["auth_time"] != nil) {
		return nil, 401
	}
	if a.TokenUse == "id" && claims["aud"] != a.ClientID || a.TokenUse == "access" && (claims["client_id"] != a.ClientID || claims["aud"] != nil && claims["aud"] != a.ClientID) {
		return nil, 401
	}
	for key, value := range a.RequiredClaims {
		if s, ok := claims[key].(string); !ok || s == "" || (value != "" && value != s) {
			return nil, 403
		}
	}
	scope, _ := claims["scope"].(string)
	granted := strings.Fields(scope)
	for _, required := range a.RequiredScopes {
		if !slices.Contains(granted, required) {
			return nil, 403
		}
	}
	if len(scopes) > 0 && !slices.ContainsFunc(scopes, func(required string) bool { return slices.Contains(granted, required) }) {
		return nil, 403
	}
	result := make(map[string]string)
	for name, v := range claims {
		switch value := v.(type) {
		case string:
			result[name] = value
		case nil:
			continue
		case []any:
			var items []string
			for _, v := range value {
				item, ok := v.(string)
				if !ok {
					items = nil
					break
				}
				items = append(items, item)
			}
			if len(items) == len(value) {
				result[name] = "[" + strings.Join(items, " ") + "]"
				continue
			}
			data, err := json.Marshal(value)
			if err != nil {
				return nil, 401
			}
			result[name] = string(data)
		default:
			data, err := json.Marshal(value)
			if err != nil {
				return nil, 401
			}
			result[name] = string(data)
		}
	}
	return result, 200
}
