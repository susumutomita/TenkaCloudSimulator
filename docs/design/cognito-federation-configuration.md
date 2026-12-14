# Bounded local Cognito federation configuration

This [#253](https://github.com/susumutomita/TenkaCloudSimulator/issues/253)
slice stores and inspects local test configuration. It does **not** enable
federation sign-in on its own. Normal launches support the [pool, group and administrator directory operations](cognito-user-pools.md).

Launch the ordinary simulator with `--cognito-local-federation-config` to
enable this configuration slice. The flag requires authenticated numeric
loopback and rejects `--allow-remote`, `--unsafe-no-auth`, and hostname
listeners. Send the existing signed local Cognito AWS JSON 1.1 POST to `/`,
not a separate web route. The peer and the signed Host must be numeric
loopback; browser-origin, cookie, and forwarded requests are not accepted.
The existing whole signed request limit is **4 KiB**, including the inline
fixture XML and JSON escaping. Do not use real AWS credentials or IdP metadata;
the intended input is a compact self-contained local test document.

| Opt-in operation | Supported wire input and output |
| --- | --- |
| `CreateIdentityProvider` | `UserPoolId`, `ProviderName` (`Keycloak`, `Entra` or a named Entra profile), `ProviderType: "SAML"`, `ProviderDetails: {"MetadataFile":"<xml>"}`, optional `AttributeMapping`. `ProviderDetails.IDPInit` may be omitted or the string `"false"`. |
| `DescribeIdentityProvider` | `UserPoolId` and `ProviderName`. Each provider operation returns the stored `IdentityProvider` projection: provider name/type, pool ID, any supported mapping, the selected `SSORedirectBindingURI`, and fixed `ProviderDetails.IDPInit: "false"`. No inline XML, certificate, or private revision is returned. |
| [`UpdateIdentityProvider`](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_UpdateIdentityProvider.html) | A same-profile resave only. Supply the existing `UserPoolId` and `ProviderName`, the inline `ProviderDetails.MetadataFile`, and an explicit matching `AttributeMapping` (use `{}` for no mapping). `ProviderDetails.IDPInit` may be omitted or `"false"`. Do not send `ProviderType`, which is Create-only. |
| `CreateUserPoolClient` | `UserPoolId`, `ClientName`, `CallbackURLs`, `SupportedIdentityProviders` (either existing providers or an explicit empty array), `AllowedOAuthFlows: ["code"]`, `AllowedOAuthFlowsUserPoolClient: true`, and `AllowedOAuthScopes` including `openid`. `GenerateSecret` may be omitted or exactly `false`. |
| `DescribeUserPoolClient` | `UserPoolId` and the `ClientId` from creation. Each supported client operation returns just the supported `UserPoolClient` metadata, not a secret or token. |
| [`UpdateUserPoolClient`](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_UpdateUserPoolClient.html) | The existing client’s `UserPoolId` and `ClientId`, plus the **complete** supported profile: `ClientName`, `CallbackURLs`, nonempty `SupportedIdentityProviders`, `AllowedOAuthFlows: ["code"]`, `AllowedOAuthFlowsUserPoolClient: true`, and `AllowedOAuthScopes` including `openid`. Only existing federation clients and current named providers in the same pool qualify. |

These six federation-profile operations are available only when the option is enabled.
Provider trust changes, client/provider list and individual deletes remain
unsupported; existing `DeleteUserPool` removes the owned configuration.
AWS app-client Update can reset omitted settings to defaults. The local hosted profile
cannot represent an omitted or disabled OAuth configuration, so incomplete
requests are rejected rather than treated as partial updates. Use the
supported settings from `DescribeUserPoolClient` with the desired changes.
The simulator rejects unsupported fields even when a caller supplies an AWS
default or an empty list (including `GenerateSecret`, `DefaultRedirectURI`,
`LogoutURLs`, explicit non-hosted auth and token policy settings).
The disposable SAML setup launcher has a separate sign-out option. In that
profile keep the exact registered `LogoutURLs` on every client update.

Provider resave differs deliberately from AWS's general trust update. It
compares the saved issuer, exact redirect binding, certificate bytes, effective
metadata expiry, and allowed attribute mapping. Only an existing same-pool
signed registration with a current pin can be acknowledged. No write, new
revision, key discovery or validity extension occurs. For retries, retain
the original approved inline metadata; Describe's read-only projection is not
an Update request. Omitting metadata or the mapping, changing any saved
setting, rotating a certificate, or passing additional provider fields such
as identifiers, ACR mapping, or metadata URLs is unsupported.
[IdP-initiated SAML](https://docs.aws.amazon.com/cognito/latest/developerguide/cognito-user-pools-SAML-session-initiation.html)
is not enabled. Omitting `IDPInit` and specifying `"false"` select the same
fixed SP-initiated behavior; this is not a stored per-provider flag.

An explicit `SupportedIdentityProviders: []` at creation saves a dormant
client. Create and Describe return the same ID and `[]`, never `null`.
Omission and `null` are rejected instead of selecting a default or password
provider. A signed `CreateIdentityProvider` request does not attach it automatically.
The first signed Update must keep the saved name, exact callback list and scope
list and attach at least one same-pool signed registration with a current
pin. It cannot activate a legacy metadata-only provider or set a client back
to zero providers. No authorize redirect, assertion completion or token
issuance is available to a dormant client.

The publisher is constructed explicitly for the provider layer's trusted scope
and local caller. Before opening storage it requires the caller's current
local policy decision for the exact action and user-pool ARN. Returning
the full raw typed configuration to an internal reader requires both client
and provider describe decisions before storage is opened. Each wire Describe
requires only its matching action, returns only the selected projection, and
never exposes the raw graph or revision.
These action/resource choices follow the
[AWS IAM reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cognito-idp.html).
The publisher does not verify a credential; its caller must already have
done so. It does not cache policy decisions or make the decision and SQL
commit one cross-layer transaction.

| Internal operation | Bounded effect |
| --- | --- |
| Add provider | [CreateIdentityProvider](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_CreateIdentityProvider.html) policy. Each exact provider label requires one operator-supplied inline SAML metadata entity and IdP role with one current explicitly pinned public X.509 signing certificate. |
| Acknowledge existing provider | Its own `UpdateIdentityProvider` policy on the exact pool ARN. Verifies the current registration and matching admitted profile in the scoped read transaction. Returns the existing projection without changing the revision or acquiring Describe permission. |
| Add public client | [CreateUserPoolClient](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_CreateUserPoolClient.html) policy. Server-generated ID, 1–5 exact loopback callbacks, 0–2 providers from the same live pool, `openid` and optional `email` or `profile`. Resource scopes require an explicit [disposable launcher allowlist](../local-saml-setup.md#automatic-registration). The only representable profile is public authorization code with `S256` ([RFC 7636](https://www.rfc-editor.org/rfc/rfc7636#section-4.2)). |
| Replace public client profile | Its own `UpdateUserPoolClient` policy on the exact existing pool ARN. The scoped transaction verifies the old client and named providers and replaces just that client’s allowed settings without changing its ID. It commits a fresh canonical revision. Optional hosted authorization consumes the new profile on its next request, with all of its existing HTTPS, state and signature checks. |
| Inspect binding | Both `DescribeUserPoolClient` and `DescribeIdentityProvider` policies. Match client ID, its registered provider, exact callback string, declared `S256`, requested scopes and current pin in the same pool/revision. A supplied prior revision must still be current. This is a configuration read, not authentication. |
| Remove client/provider | The corresponding `DeleteUserPoolClient` or `DeleteIdentityProvider` policy. Provider removal fails while a client references it; it never deletes clients under the provider's policy. Pool deletion removes all configuration without a separate cleanup call. |

The local subset accepts no metadata URLs, no remote key discovery or
callbacks, no confidential client secret or alternate grant, and no authority
mapping. Inline XML is limited to 32 KiB and structurally bounded; only the
entity identifier, selected HTTP-Redirect destination, pin, validity, and
permitted claim mapping are persisted. An HTTP-POST declaration is accepted
only at the same broker and does not become an alternative destination. A pin
is an operator's trust input, not proof that the metadata document was signed.
RSA pins require an odd 2048–4096-bit modulus and odd exponent from 3 through
2³¹−1, matching the pinned Go verifier's accepted public key shape and the
local size limit.
A configured callback must be a canonical numeric-loopback HTTP(S) origin with explicit
port and path and cannot preselect OAuth response parameters. Registered
callback strings are compared without normalization. The separately enabled
hosted browser profile still requires HTTPS on the same numeric loopback host.

The versioned projection fits in the canonical pool's 64 KiB metadata slot,
capped at two providers and ten clients per pool. A read or failed edit does
not initialize a generation. Accepted edits serialize on the same SQLite
transaction as the scoped lookup, with exact readback and a fresh committed
revision; no separate pool registry can be recreated. Bounded maps, slices,
and revision expectations are copied before a policy callback so the checked
and used inputs are the same. The implementation does not fetch configuration
or send anything to a broker.

Ordinary configuration accepts the existing `Entra` and `Keycloak` names.
The disposable [SAML setup launcher](../local-saml-setup.md) pins one
Entra registration name at startup. Only this launcher accepts named
Entra profiles such as `team-entra`, which follow `^[a-z0-9][a-z0-9-]{0,25}-entra$`.
The exact label selects a separate registration and subject namespace.
Each Entra profile requires the signed immutable directory object ID.
Only a matching persistent NameID can populate its federated `identities`
entry. This prevents a legacy mutable sign-in name from becoming an
identity link. Keycloak continues to use its pairwise persistent NameID.

The separately enabled local hosted browser uses this saved configuration.
It still requires the existing signed trust registration (older metadata-only
providers cannot sign in), validated SAML, PKCE, expiry, and the same original
configuration revision. An update is not a login and does not make a pending
browser operation valid under the new revision. No live Entra/Keycloak, SDK
compatibility beyond this metadata profile, or ProtoShip sign-in is implied.
Restart preserves saved configuration, not the hosted process's SAML
signing certificate, token signing keys or pending browser transactions.
Older binaries that require a nonempty provider list cannot read a dormant
client's pool federation configuration.
