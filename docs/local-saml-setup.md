# Set up local SAML for a test application

Use `local-saml-setup` with your own application's HTTPS callback.
The command creates a new Cognito user pool and a public app client.
Use a separate operator client or provisioning script to register the
built-in Entra test identity provider and attach it to that app client
through the signed management API. The simulator never starts or contacts
the callback application.

## Start an isolated run

Use a [binary built from source](releases.md) that includes this command.
Run `./dist/tenkacloud-simulator local-saml-setup --help` to see its three
required inputs. For example, replacing these paths and callback as needed:

```sh
./dist/tenkacloud-simulator local-saml-setup \
  --token-file /absolute/private/saml-operator-token \
  --fixture-dir /absolute/private/new-saml-run \
  --callback-url https://127.0.0.1:18443/callback
```

- `--token-file` is the absolute path to an existing private regular file,
  such as mode `0600`, containing a dedicated local operator token of 32–256
  URL-safe characters. Keep it in a private directory, such as mode `0700`.
  The launcher does not create or change it.
- `--fixture-dir` must be a new absolute path under an existing private
  directory. Keep this directory for this run only.
- `--callback-url` is the test app's exact `https://127.0.0.1:PORT/PATH`
  callback, with an explicit port and canonical nonempty path. The URL must
  not contain a query or fragment. Host aliases and HTTP are not supported.

Wait for one JSON object on stdout. It contains `managementUrl`, `issuer`,
`userPoolId`, `clientId`, `clientName`, `callbackUrl`, `identityProvider`,
`scope`, `spMetadataUrl`, `entraMetadataUrl`, and `attributeMapping`.
At readiness both metadata endpoints have responded and the stored client
has no identity providers. The returned `identityProvider` is the name to
use when registering Entra. Sign-in requires both registration and attachment.
With `--client-scopes` or `--pre-token-generation`, the descriptor also
includes the fixture's synthetic `subject` (SAML NameID) and `email` for
provisioning. The output excludes the operator token, login code, signing
keys and private file paths.

The run uses three separate `127.0.0.1` HTTPS origins: signed Cognito
management, Cognito hosted sign-in, and the Entra fixture. Use that run's
`local-ca.pem` to verify their TLS certificates in your isolated test
client and browser trust stores. Do not install the CA in system or daily
browser trust, disable certificate verification, or forward the ports. The
test app brings its own trusted HTTPS listener at the selected callback.

## Client scopes

The default client allows `openid email`. An active registered
callback origin can fetch `<issuer>/.well-known/jwks.json` over HTTPS
using CORS with credentials omitted. The hosted listener checks the
current client and provider binding on each request. Providers can map
different optional claims. Authorization and token exchange check the
requested scopes. A different port, a removed registration or a cross-site
request cannot read this document.
This permission applies only to the public keys.

To set a different scope list on
the inactive client, add this option to the startup command.

```sh
--client-scopes "openid email profile files/read"
```

Include both `openid` and `email` and separate each entry with a single space.
The list allows up to 16 distinct scopes. Adding `profile` includes a signed
synthetic display name and a `name` entry in `attributeMapping`. Each side
of the slash in resource scopes such as `files/read` must start with an ASCII
letter and contain at most 48 letters, digits, dots, underscores or hyphens.

An explicit list bounds the grants that the signed management API can
configure for this run. Resource scopes require an explicit list. Retain
the exact scope order when attaching the provider. The access token contains
only the scopes requested and allowed by the client. Use separate runs for
different trust boundaries.

## Optional local integrations

- Use `--provider-name` to select a single Entra registration for the run.
  Use the returned name for both configuration and sign-in.
- `--parameter-store` enables signed SSM `GetParameter` and `PutParameter`
  on the same disposable management endpoint. Sign with service `ssm`.
- `--pre-token-generation` requires a connected private Unix stream socket
  inherited from the launcher as file descriptor 3.
  The launcher handles one newline-delimited JSON
  [Cognito V1 pre-token event](https://docs.aws.amazon.com/cognito/latest/developerguide/user-pool-lambda-pre-token-generation.html)
  at a time, with source `TokenGeneration_HostedAuth`. Return the same event
  with `response.claimsOverrideDetails.claimsToAddOrOverride` set to a map
  of up to 16 new `custom:` claims (nonempty strings of at most 256 bytes).
  Only the ID token receives them. An invalid reply, an unavailable socket,
  a reply over 32 KiB or a timeout of five seconds prevents token issuance.
  The simulator never calls a user-supplied URL or command for this hook.

## Register Entra and attach the existing client manually

The examples use the default provider name `Entra`. If you select a named
registration, use the returned `identityProvider` consistently when saving
the IdP, attaching it to the client and starting sign-in.

Use direct, header-signed SigV4 `POST /` requests to `managementUrl` for the
[bounded Cognito configuration API](design/cognito-federation-configuration.md).
Use `us-east-1`, service `cognito-idp`, and the local SDK access key
`TCSIMOPERATOR`. The dedicated token-file value is the matching secret key;
read it privately inside the local operator client. Do not use a real AWS
profile or the browser login code. Browser, forwarded and bearer requests
are not accepted by the management listener.

1. Read `DescribeUserPoolClient` for the returned `userPoolId` and `clientId`.
   Its `SupportedIdentityProviders` is `[]`. Neither that empty list nor
   saving the provider alone lets the client sign in.
2. Fetch the XML from `entraMetadataUrl` over the run's trusted TLS. Send
   signed `CreateIdentityProvider` for this pool with `ProviderName: "Entra"`,
   `ProviderType: "SAML"`, `ProviderDetails.MetadataFile` containing the
   inline XML (not the URL), and the returned `attributeMapping`. The
   `spMetadataUrl` is the other side's public metadata; do not use it as IdP
   input. For signed logout, also set `ProviderDetails.IDPSignout` to
   `"true"`. Read the provider with `DescribeIdentityProvider` and check the
   name, type, attribute mapping and redirect endpoints.
3. Send signed `UpdateUserPoolClient` with the **same** pool and client ID.
   Keep the exact client name, callbacks, logout URLs and `AllowedOAuthScopes`
   from `DescribeUserPoolClient`. Retain `AllowedOAuthFlowsUserPoolClient: true`
   and `AllowedOAuthFlows: ["code"]`. Replace only
   `SupportedIdentityProviders` with `["Entra"]` for the default name.
4. Read the client again with `DescribeUserPoolClient`. Confirm that it
   lists the selected provider and all other settings are unchanged.

If you save the same provider again using `UpdateIdentityProvider`, send the
original approved inline metadata and explicit unchanged mapping; omit
`ProviderType`, which is Create-only. The stored settings and current
signing pin must still match. This operation only acknowledges the existing
settings. It does not attach the client, renew validity, or update trust;
certificate rotation is not supported. `DescribeIdentityProvider` does not
return the inline XML needed for the re-save.

## Sign in and stop

Configure the test app with the returned issuer, client ID, exact callback,
scope and registered provider name. Use authorization code with PKCE S256. The issuer's
explicit endpoints are `/oauth2/authorize`, `/oauth2/token`, and
`/.well-known/jwks.json` appended to the issuer URL. Your app still checks
state, nonce, and token signature, issuer, audience and expiry. Requesting
`openid email` includes the mapped synthetic email in the ID token, not a
verified mailbox.

With `--interactive`, omit `identity_provider` to use the [managed login
redirect](https://docs.aws.amazon.com/cognito/latest/developerguide/authorization-endpoint.html).
Cognito checks the client, exact callback, requested scopes and PKCE challenge
before redirecting to the issuer's [login page](https://docs.aws.amazon.com/cognito/latest/developerguide/login-endpoint.html).
Select a registered SAML provider to continue. Cognito checks the live
assignment again before issuing the signed request. An empty or repeated
provider parameter is invalid. The page supports Japanese (`lang=ja`) and
English. Local password sign-in and provider aliases are outside this SAML
fixture. Without interactive mode, specify the provider name as before.

The authorize endpoint accepts a single optional [managed login language](https://docs.aws.amazon.com/cognito/latest/developerguide/cognito-user-pools-managed-login.html)
such as `lang=ja` or `lang=en`. The direct SAML flow has no Cognito language
selection screen. It leaves the IdP's language and cookies unchanged.
The signed [ID token](https://docs.aws.amazon.com/cognito/latest/developerguide/amazon-cognito-user-pools-using-the-id-token.html)
includes one `identities` entry for the registered provider and the verified
persistent [SAML NameID](https://docs.aws.amazon.com/cognito/latest/developerguide/cognito-user-pools-saml-idp.html).
For this disposable link, `dateCreated` is the authentication time in Unix
milliseconds encoded as a string. The access token omits this array.

Start sign-in from your app. Enter the value of the private `login-code`
file only on that run's Entra sign-in form. With `--interactive` the form shows the
command that prints the code, but never the code. The fixture represents one
synthetic user and accepts its code once; it grants no management access.
Keep the code and operator token out of URLs, logs, screenshots, and chat.
The Entra sign-in request expires within two minutes. In the default mode,
start a new run once the code has been used.

The default launcher stops after ten minutes, or you can stop it with **Ctrl+C**.
The signed management and hosted endpoints share one process-memory SQLite
database. No database file is created or opened, and this state cannot be
resumed. Normal shutdown closes the listeners and discards the in-memory
state. The run directory contains only `local-ca.pem` and `login-code`;
normal shutdown removes those files and removes the directory only if
empty. A file with one of these names but other contents is not the
launcher's: it stays, and the launcher reports it and exits with an error.
If its standard output is a pipe whose reader has already gone when it
prints its record, the launcher cleans up and exits with an error. A
reader that leaves after the record, as `| head -1` does, does not stop
the launcher.
The caller's token file and ordinary Simulator workspace are never
modified. A forced stop or host crash may leave the CA and login-code
files; after the process stops, remove only those run files. Clean up the
app's own test session and isolated trust separately. On restart use a new
run directory and reconfigure the app with the new endpoints, IDs and trust.

This profile is for disposable local testing only. It does not connect to
AWS or Microsoft, replace a production identity provider, or imply browser
or host compatibility. The [protocol acceptance test](../cmd/simulator/local_saml_setup_resave_acceptance_test.go)
uses a strict HTTPS test client and a synthetic protected app, not a browser.

## Repeat a manual sign-in

Start `local-saml-setup` with both `--interactive` and the exact
`--logout-url` described below. Enroll the IdP once with signed logout
enabled. The private test directory, signing keys and app client are
stable until Ctrl+C or the eight-hour limit.

1. Open the application's SSO entry point. The private `login-code` file
   appears when the IdP accepts a fresh signed request. Enter its contents
   in the matching local form within two minutes.
2. Check the protected page, then complete the application's normal sign-out.
3. Start SSO again in the same browser. Read the newly replaced file after
   the form opens. The previous code cannot be used for this login.

By default only one sign-in can be active at a time. A new request replaces an abandoned
form. If the browser closes without signing out, the local session expires
within five minutes. Sign-in requests, assertions, authorization codes and
tokens keep their existing lifetimes. A new run creates a new directory and
requires registration again. Use a fresh run if a code cannot be published.

### Inspect the active Entra registration

On an interactive sign-in page, use **Entra の SAML 設定を確認**. The read-only
page is also available at the exact IdP origin and tenant in `entraMetadataUrl`,
with the path `/{tenant}/saml2/settings`. It shows the enrolled SP entity ID,
ACS and logout reply URL, IdP issuer and endpoints, claim names, public signing
certificate SHA-256 fingerprint and expiry. The metadata link downloads the
same XML used for registration. This view does not verify whether the SP
has completed its own registration. It exposes no sign-in codes, user
attributes, session identifiers or operator authority.

If a browser is closed before sign-out, you may want another independent
login immediately. Add `--parallel-sign-ins` to the interactive command to
allow up to eight live sessions for the same synthetic identity. Each has
its own signed logout index and expires within five minutes. Complete one
sign-in form before opening another. Only the newest unsubmitted form works.
Tabs in one browser profile may share the SP's most recent cookie. Use
separate temporary browser profiles if you need independent SP sign-outs.
Reloading a signed link never issues a fresh code. Use the retry page to
return to the registered application and start a new sign-in.

## Also test SAML single logout

For the managed fixture only, add an exact app return address on the same
numeric-loopback HTTPS origin as the login callback, for example
`--logout-url https://127.0.0.1:18443/signed-out` or
`--logout-url https://127.0.0.1:18443/`. The [sign-out destination](https://docs.aws.amazon.com/cognito/latest/developerguide/logout-endpoint.html)
must match the registered URL exactly, including the slash for a root path.
The login callback must have a different, nonempty path.
This opt-in enables the Cognito logout endpoints, enrolls the synthetic
IdP with the SP's exact logout endpoint, and adds an explicit `LogoutURLs`
list to the same dormant client. The readiness descriptor then includes
`logoutUrl`. Regular startup and `local-sso` do not enable this mode.

Save the provider with inline metadata and `ProviderDetails.IDPSignout: "true"`.
The metadata must include a same-origin Redirect logout endpoint. The
managed command supplies checked metadata for the built-in fixture
without remote discovery. Keep the exact
saved `LogoutURLs` during both attachment and later updates to the
existing client. Start sign-out in the browser at the issuer's `/logout`
with the client ID and exact registered `logout_uri`. The signed SAML
round trip ends the fixture's managed and synthetic IdP sessions and
returns to the origin that completed login. The app clears its own session.
Existing signed JWTs and previously issued authorization codes keep their
independent lifetimes. If a run is interrupted after the IdP consumes the
session, restart the disposable fixture rather than reusing its login code.

This disposable synthetic IdP intentionally returns the signed logout
response using HTTP POST, as Cognito requires. Microsoft's real Entra
SAML sign-out documentation describes Redirect-only behavior; this
mode is not a claim that real Entra can use Cognito's POST callback.
