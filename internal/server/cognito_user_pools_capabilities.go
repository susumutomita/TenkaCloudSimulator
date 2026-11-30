package server

import (
	"net"
	"net/http"
	"net/netip"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func cognitoPasswordPresentation(w http.ResponseWriter, r *http.Request) bool {
	_, actor := provider.ActorFromContext(r.Context())
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return actor && w.Header().Get("X-Simulator-Authentication") == "required" && consoleScopeFromRequest(r) == nil &&
		err == nil && peer.Addr().IsLoopback() && peer.Port() != 0 &&
		ok && addr != nil && addr.IP.IsLoopback() && addr.Port > 0 && addr.Port <= 65535 && r.Host == addr.String()
}

func cognitoUserPoolCapabilities(localFederation, participantUI bool) map[string]any {
	c := map[string]any{
		"operations":              append(append([]string{"CreateUserPool", "DescribeUserPool", "ListUserPools", "DeleteUserPool"}, cognitoidp.GroupOperations()...), cognitoidp.DirectoryOperations()...),
		"protocol":                "JSON 1.1 (X-Amz-Target AWSCognitoIdentityProviderService.*)",
		"nativeSDKAuthentication": true, "poolLimitPerAccountRegion": cognitoidp.PoolLimit,
		"groupsPerUser": cognitoidp.MembershipLimit, "groupLimitPerPool": cognitoidp.GroupLimit, "metadataOnly": false, "console": participantUI, "scalar": participantUI, "signIn": true,
		"unsupported": []string{"client secrets, hosted UI and OAuth grants", "group IAM roles", "OAuth", "SAML", "MFA and password change challenges", "triggers", "active deletion protection"},
	}
	ops := c["operations"].([]string)
	ops = append(ops, cognitoidp.PasswordManagementOperations()...)
	c["operations"] = append(ops, cognitoidp.PasswordPublicOperations()...)
	c["passwordClient"] = map[string]any{"console": participantUI, "scalar": participantUI, "reference": "/_simulator/docs/cognito-password.html", "flows": []string{"USER_PASSWORD_AUTH", "REFRESH_TOKEN_AUTH"}, "confirmation": "signed AdminConfirmSignUp", "accessTokenSeconds": 3600, "idTokenSeconds": 3600, "refreshTokenDays": 30, "keyAlgorithm": "RS256", "groupClaims": true}
	if localFederation {
		configured := c["operations"].([]string)
		for _, op := range cognitoidp.LocalFederationConfigOperations() {
			if !slices.Contains(configured, op) {
				configured = append(configured, op)
			}
		}
		c["operations"] = configured
		c["localFederationConfiguration"] = map[string]any{
			"mode": "explicit signed numeric-loopback configuration only", "providerType": "SAML",
			"providers": []string{"Keycloak", "Entra"}, "metadata": "synthetic inline MetadataFile only",
			"publicClientProfile":    "authorization_code, S256 configuration only",
			"identityProviderUpdate": "same-profile-no-op", "idpInitiated": false,
			"requestBytes": cognitoidp.RequestLimit, "console": false, "scalar": false, "signIn": false,
		}
		c["unsupported"] = []string{"federation provider trust changes, client/provider list and individual delete", "app client settings outside the local public code profile", "group IAM roles",
			"SAML and OAuth sign-in in the management profile", "MFA and password change challenges", "triggers", "active deletion protection"}
	}
	return c
}
