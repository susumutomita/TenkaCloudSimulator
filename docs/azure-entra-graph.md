# Disposable Entra application directory

The standalone binary exposes a small Graph application directory on a
dedicated HTTPS loopback listener. Start one process per exercise. It creates
a directory with one synthetic member and no applications, its own trust root, and an operator identity. It has no
access to Microsoft services or external tenants.

In a private terminal, use an absolute, physical path with an owner-only
parent. Keep shell tracing disabled.

```sh
umask 077
workspace=$(mktemp -d)
workspace=$(cd "$workspace" && pwd -P)
dist/tenkacloud-simulator entra-graph serve --directory "$workspace/directory" &
pid=$!
```

Wait for the local listener address before running this separate operation.

```sh
dist/tenkacloud-simulator entra-graph register-application \
  --directory "$workspace/directory" --display-name "Report index" \
  --permission Application.Read.All --output "$workspace/registration.json"
```

The registration client verifies the local CA and uses the directory's
operator identity for [application registration](https://learn.microsoft.com/en-us/graph/api/application-post-applications?view=graph-rest-1.0),
service principal creation, [application role assignment](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-post-approleassignments?view=graph-rest-1.0)
and adding a password. It requests a [client credentials token](https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow)
and verifies that the client can retrieve its own application. Only then
does it create the owner-only output file. Existing outputs are refused.
Treat the JSON fields `tenantId`, `clientId`, and `clientSecret` as private.
Use a file input when handing these values to a local secret store.

## Scope

The private directory contains the base URL in `endpoint`, `ca.pem`, the
two local object identifiers, and an operator token. Use the same base URL
for `/{tenant-id}/oauth2/v2.0/token` and `/v1.0/applications`. The Graph
scope string is an identifier only. No client can promote itself to operator.

The API supports fetching one application and listing applications with
one equality filter on `displayName` or `appId` and a `$select` list. The client
ID also names one application, as in `/v1.0/applications(appId='{id}')`.
`passwordCredentials` appears only in a `$select` list, without the secret.
Token lifetime is ten minutes. The directory holds at most 64 applications
and 256 active grants. Its lifetime is bounded to eight hours.

A refusal by a Graph operation has the JSON form of Graph, with an `error.code`
such as `Request_BadRequest`, `Authorization_RequestDenied` or
`Request_ResourceNotFound`. The token endpoint has the OAuth form, where `error`
is a string, once the request itself is valid: a wrong field, secret or scope. A
wrong method, header, query or content type, a body over 16 KiB and one that is
not UTF-8 have the Graph form there too. A request that the listener itself
refuses, for example because of its `Host`, gets a 403 without JSON.

Separate Graph and SAML processes do not share state. Registration
alone establishes no browser session. Creating a [group](#search-groups), group
membership, guest users and deleting the user are not supported. [Invitations](#invite-a-user) are
refused. Programs with the fixed
addresses of Microsoft need a [forwarder](#use-the-public-host-names).

## List directory users

To exercise [List users](https://learn.microsoft.com/graph/api/user-list?view=graph-rest-1.0),
add `--tenant-id UUID --user-permission User.Read.All` to the registration
command above. Use the tenant ID from this listener. The operator grants
the [application permission](https://learn.microsoft.com/graph/permissions-reference#userreadall)
separately from application read or write access. Obtain a fresh client
credentials token after consent. Old tokens retain their original scopes.
The operator credential itself cannot list users.

Send `GET /v1.0/users` to the same local listener. The default fields are
`id`, `displayName`, `mail` and `userPrincipalName`. Use `$select` to choose
fields, including `userType`, `accountEnabled`, `otherMails` and
`proxyAddresses`. The directory has one enabled Member with no aliases, so
`proxyAddresses` has one entry, `SMTP:` and the address of `mail`. The object
ID and email of the member match the account of the same directory's SAML
issuer, regardless of assignment.
`GET /v1.0/users/{id}` accepts the object ID or the user principal name.

The list also accepts `$filter`, `$count` and `$top` from 1 to 999. The bounded
`$filter` subset accepts equality with quoted strings or booleans,
`otherMails/any(m:m eq 'address')`, `proxyAddresses/any(p:p eq 'smtp:address')`,
`and`, `or` and up to eight nested parentheses. A comparison of strings ignores
case. In `any`, repeat the same variable on both sides of the colon without
spaces. It starts with an ASCII letter and has only ASCII letters and digits.
Use `$count=true` with `ConsistencyLevel: eventual`.
Invalid queries return 400. A valid application token without the user
permission returns 403. Missing, expired and foreign tokens return 401.
Queries do not create users, grant application roles or establish a login
session.

## Invite a user

Some applications
[invite](https://learn.microsoft.com/graph/api/invitation-post?view=graph-rest-1.0)
a person before they look them up and assign them. This directory supports the
case where that person is already its member. Add
`--tenant-id UUID --user-permission User.Invite.All` to the registration
command. Repeat `--user-permission` to have `User.Read.All` too. The operator
can also grant the
[permission](https://learn.microsoft.com/graph/permissions-reference#userinviteall)
(`09850681-111b-4a89-9bed-3f2cae46d706`) through the outgoing Graph
assignment API. Obtain a new token after consent. Graph also accepts
`User.ReadWrite.All` and `Directory.ReadWrite.All`. This directory has neither.

No request succeeds, and none creates a guest, sends mail or changes the
directory. Use this permission to test how an application handles a refusal.

Send `POST /v1.0/invitations` without a query, with one `Content-Type` header,
`application/json`, and a JSON object in UTF-8 of at most 16 KiB:

| Member | Values |
| --- | --- |
| `invitedUserEmailAddress` | Required. At most 256 characters, with a dotted DNS name in ASCII of at most 253 characters after the `@` and the characters that Graph [permits](https://learn.microsoft.com/graph/api/resources/invitation?view=graph-rest-1.0#properties) before it. |
| `inviteRedirectUrl` | Required. An HTTP or HTTPS address that follows the [rules for the addresses of an application](#configure-an-application). |
| `invitedUserDisplayName` | A text of 1 to 256 characters without control characters that is not blank. |
| `invitedUserType` | `Guest` or `Member`. |
| `sendInvitationMessage` | `true` or `false`. |
| `resetRedemption` | `false`. |
| `invitedUserMessageInfo` | An object with none, one or both of `customizedMessageBody` and `messageLanguage`, each a text or `null`. A language tag is not checked. |

The optional members have no effect. Every other member is refused.

An expired or unknown token gets 401, and a client without the permission gets
403. The operator credential cannot invite and gets 404, as for user lookups.
A request that is not valid gets 400 with `Request_BadRequest`. A valid request
of a client with the permission gets 400 with one of these answers. The address
is compared without regard to case, by the simple case folding of Unicode.

| Invited address | `error.code` | `error.message` |
| --- | --- | --- |
| `mail` or `userPrincipalName` of the member | `BadRequest` | `The invited user already exists in the directory as object ID: <id>. They can use that account to sign in to shared apps and resources.` |
| Another address in the verified domain | `BadRequest` | `This user cannot be invited because the domain of the user's email address is a verified domain of this directory.` |
| Any other address | `Request_BadRequest` | `This directory cannot create guest users or send invitation mail. No invitation was created.` |

Only the first answer has an object ID. To read that user, the client also needs
`User.Read.All`, and to assign it to an application
`AppRoleAssignment.ReadWrite.All`.

The first two answers follow Graph. Microsoft's documentation does not describe
these errors. The status and the code are this directory's choice. The texts
follow reports by users of Graph:
[the existing user](https://github.com/microsoftgraph/msgraph-beta-sdk-dotnet/issues/798),
[its spelling of "object ID"](https://learn.microsoft.com/en-us/answers/questions/863599/post-accesspackageassignmentrequests-fails-using-t)
and [the verified domain](https://learn.microsoft.com/en-us/answers/questions/6049769/this-user-cannot-be-invited-because-the-domain-of).
Real Graph can answer these requests differently.

## Read the organization

Add `--tenant-id UUID --organization-permission Organization.Read.All` to the
registration command to
[read the organization](https://learn.microsoft.com/graph/api/organization-get?view=graph-rest-1.0).
`GET /v1.0/organization?$select=verifiedDomains` returns one tenant with one
domain. It is the initial and default domain, and the synthetic user's address
ends with it.

## Search groups

Add `--tenant-id UUID --group-permission Group.ReadWrite.All` to the registration
command to [search groups](https://learn.microsoft.com/graph/api/group-list?view=graph-rest-1.0)
and [delete a group](https://learn.microsoft.com/graph/api/group-delete?view=graph-rest-1.0).
The directory has no groups and cannot create one. A program that looks for
groups it left behind therefore gets the answer of a tenant without any:

- `GET /v1.0/groups` returns an empty list. It accepts a `$select` list and one
  equality filter on `displayName`.
- `GET` and `DELETE` on `/v1.0/groups/{id}` return 404.

Creating a group gets a 403 even with the permission, where a real tenant
creates it.

## Instantiate a non-gallery application

The operator must choose one base application permission per registration. The example above
uses `Application.Read.All`. That client receives HTTP 403 on creation.
To test template creation, register a separate client with
`--permission Application.ReadWrite.All` and a new output path. The
[Graph application permission](https://learn.microsoft.com/en-us/graph/permissions-reference#applicationreadwriteall)
is scoped to this synthetic directory. The supported client writes under
this permission cover template creation, SAML settings, signing certificates
and deletion of the applications that came from the template. Only the operator
deletes a registration that holds credentials or Graph permissions.

Send a [template request](https://learn.microsoft.com/en-us/graph/api/applicationtemplate-instantiate?view=graph-rest-1.0)
to the same listener with a current client token and JSON content type.

```http
POST /v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate
Content-Type: application/json

{"displayName":"Example enterprise app"}
```

HTTP 201 returns an `application` and a `servicePrincipal` with distinct
object IDs and a shared `appId`. Retrieve them using their respective
object IDs. For example, poll `GET /v1.0/applications/{id}?$select=id`
and `GET /v1.0/servicePrincipals/{id}?$select=id,appRoles`.
Neither a password nor a Graph permission is issued by this
operation. Only the operator can grant Graph permissions and add passwords.

## Inspect an enterprise application

Use an operator or a client with either supported permission on the same listener.
[List service principals](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-list?view=graph-rest-1.0)
at `GET /v1.0/servicePrincipals`. Filter by `appId eq '<client GUID>'` or
`displayName eq '<name>'`. Double any single quote inside a name. A registered
application only appears after its service principal has been created.

Use the returned principal ID for
[one principal](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-get?view=graph-rest-1.0)
at `GET /v1.0/servicePrincipals/{id}`. Both reads return `id`, `appId` and
`displayName`. With `$select`, request a subset or include `appRoles`,
`preferredTokenSigningKeyThumbprint` and `keyCredentials`. The
[sign-on settings](#configure-an-application) can be selected too. An
application from the template shows `replyUrls`, `loginUrl`,
`servicePrincipalNames` and, once they are set, `preferredSingleSignOnMode` and
`appRoleAssignmentRequired` by default. The thumbprint and the keys appear only
if they are selected.

The non-gallery template supplies the default `msiam_access` role. Other
registrations have no resource roles.

[Outgoing assignments](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-list-approleassignments?view=graph-rest-1.0)
at `GET /v1.0/servicePrincipals/{id}/appRoleAssignments` show the Graph
permission granted to this principal. The assignment ID matches the one
returned at creation. This operation accepts no query options. As in Graph,
it does not show the users assigned to the application, because the principal
of their assignments is the user. Read those at `appRoleAssignedTo` or at
`GET /v1.0/users/{id}/appRoleAssignments`. The second address needs a client
with [`AppRoleAssignment.ReadWrite.All`](#bind-saml-access-in-a-native-integration).

Deleting the application
removes its principal and assignment from this disposable directory.
A client with `Application.ReadWrite.All` can delete an application from the
template, unless the operator gave it a password or a Graph permission. The
operator can delete every application.

## Configure an application

An application from the template takes its sign-on settings through two
updates. Both need operator access or `Application.ReadWrite.All`, and both
return 204. Members can be sent together or one by one. An absent member keeps
its value.

[Update the application](https://learn.microsoft.com/graph/api/application-update?view=graph-rest-1.0)
at `PATCH /v1.0/applications/{id}`.

| Member | Values |
| --- | --- |
| `displayName` | The name of the application and its service principal. |
| `identifierUris` | Absolute URIs. One that starts with `http` or `https` needs a host. Each one belongs to one application of the directory. |
| `groupMembershipClaims` | `None`, `SecurityGroup`, `DirectoryRole`, `ApplicationGroup`, `All` or null. Stored and returned. There are no groups, so an assertion never holds a group claim. |
| `api.requestedAccessTokenVersion` | 1, 2 or null. Stored and returned. The directory issues tokens for Graph only. |
| `web.redirectUris` | HTTPS addresses with an ASCII host name or an IPv4 address and without a wildcard. HTTP is accepted for `localhost` and `127.0.0.1`. A sign-in can use [some of them](#public-reply-urls) only. |
| `web.homePageUrl` | An HTTP or HTTPS address, or null. |

[Update the service principal](https://learn.microsoft.com/graph/api/serviceprincipal-update?view=graph-rest-1.0)
at `PATCH /v1.0/servicePrincipals/{id}`.

| Member | Values |
| --- | --- |
| `preferredSingleSignOnMode` | `saml`. |
| `appRoleAssignmentRequired` | `true`. |
| `preferredTokenSigningKeyThumbprint` | The thumbprint of an [issued certificate](#select-a-signing-certificate). |
| `replyUrls` | The same addresses as `web.redirectUris` of the application, in any order. A different list is a `Request_BadRequest`. |
| `loginUrl` | An HTTP or HTTPS address, or null. |

Both updates refuse any other member and change nothing then. This includes
`web.logoutUrl`. `servicePrincipalNames` holds the application's
`identifierUris` and its client ID.

An address follows [RFC 3986](https://www.rfc-editor.org/rfc/rfc3986). It can
also hold the international characters of
[RFC 3987](https://www.rfc-editor.org/rfc/rfc3987), except in the host of an HTTP
or HTTPS address. A space, a private character and a text direction mark are
refused, and so is a user name or an escape before the path. The host name of an
HTTP or HTTPS address does not end with a dot.

An address has at most 256 characters, and an application at most 256
identifiers and 256 redirect URIs. Entra
[does not support](https://learn.microsoft.com/entra/identity-platform/reply-url)
international domain names in redirect URIs. This directory therefore refuses a
label that starts with `xn--` there. It also refuses a fragment and the
characters `!`, `$`, `'`, `(`, `)`, `,` and `;` in `web.redirectUris` and
`replyUrls`.

## Select a signing certificate

Use the service principal object ID of a non-gallery application. The
directory operator or a client with `Application.ReadWrite.All` can issue
and select its process-local certificates.

1. Read `GET /v1.0/servicePrincipals/{id}?$select=preferredTokenSigningKeyThumbprint,keyCredentials`.
   A new registration has a null preference and an empty collection.
2. [Issue a certificate](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-addtokensigningcertificate?view=graph-rest-1.0)
   with `POST /v1.0/servicePrincipals/{id}/addTokenSigningCertificate`
   and `{"displayName":"CN=Museum guide"}`. Optional `endDateTime` is an
   ISO 8601 timestamp up to three years ahead, with five minutes of tolerance for
   a different clock. The default is three years.
   HTTP 200 returns the public certificate and its thumbprint. The local
   directory allows up to four unexpired certificates per principal.
3. Send `PATCH /v1.0/servicePrincipals/{id}` with
   `{"preferredTokenSigningKeyThumbprint":"<returned thumbprint>"}`.
   Only an active certificate issued for this principal can be selected.
   HTTP 204 confirms the selection.
4. Repeat the read and check the preferred value against the Base64
   `customKeyIdentifier` on the Sign and Verify entries. The public DER
   appears as Base64 only on the Verify entry in an explicit single-object
   [key projection](https://learn.microsoft.com/en-us/graph/api/resources/keycredential?view=graph-rest-1.0).
   No private key or password is returned. There is no PFX import or export.

A directory-bound IdP requires an explicit selection. It publishes the
selected certificate in its metadata and signs using RSA-SHA256. The
thumbprint is only a lookup identifier. Reopening SQLite requires fresh
issuance and selection.

Selecting another certificate retires the old signing handle. With `--saml`,
re-enroll the IdP and refresh the SP pin after rotation, including when
returning to a previous certificate. An otherwise valid sign-out after
assignment revocation then consumes the local session and returns HTTP 403
without signing a response. With `--saml-applications` there is no enrollment.
Give the application its metadata again after a rotation.
The separate standalone SAML command does not consume Graph selections.

## Run the interactive IdP with Graph

Add `--saml` to the initial `entra-graph serve` command. Use a new, private
workspace for each run. One directory owns one SAML issuer and its signing
key for this run. Both listeners use numeric loopback, separate ports and
independent HTTPS trust roots. Neither endpoint accepts a browser choice of
principal or SP. Losing either listener stops both.

For `--directory "$workspace/directory"` the operator follows these steps.

1. Instantiate and configure a non-gallery principal. Require assignment,
   issue its signing certificate and select it as described above and below.
   No app, permission or assignment is created by the flag.
2. After the directory reports its address, atomically rename a mode 0600
   file containing just the **service principal object ID** and a newline
   to `$workspace/directory.saml-principal`. The object must belong to
   this run. An unknown principal or missing selection stops startup.
3. Read the next stdout line as JSON. It contains `entraMetadataUrl`,
   `signInUrl`, `subject`, `email` and the IdP `tlsPin`. Use
   `directory.saml/local-ca.pem` for this listener only. Verify the SAML
   metadata certificate against the selected Graph certificate.
4. After that line, atomically rename a fresh mode 0600 JSON file to
   `$workspace/directory.saml.sp.json`. Supply `EntityID`, `ACS`, `LogoutACS`
   and `SigningCertificateDER` (Base64 DER of the SP's public certificate).
   Use distinct HTTPS loopback callback paths at the same origin.
   Wait for `{"registered":true}`. Enrollment is single-use.
5. Grant the reported subject the resource role using the assignment
   operation below. Start a signed SP login. Only the operator can read
   the fresh test code at `directory.saml/login-code` in the private
   workspace. Keep the Graph operator files separate from the browser.
   Authorization is checked again when the form is submitted.
6. On shutdown the command removes its Graph and IdP run directories.
   The operator owns both handoff files. Remove those files before
   removing the workspace. A subsequent launch refuses stale handoffs.

### Operator commands for the disposable directory

The following commands use the private directory's existing operator identity
over its pinned HTTPS connection. Specify the expected directory tenant ID
for each operation. The directory grants no permissions to a client on startup.

```sh
dist/tenkacloud-simulator entra-graph create-saml-application \
  --directory "$workspace/directory" --tenant-id "$tenant" --display-name "Museum guide"
```

This creates a non-gallery application, requires role assignment, selects
a newly issued signing certificate and verifies the saved configuration.
It returns `tenantId`, `applicationObjectId`, `appId`, `principalId` and
`appRoleId`. No user is assigned.
Use the principal ID for the private handoff in step 2. The second stdout
line from the server also identifies the selected tenant and principal.
If a label becomes known after enrollment, keep the original receipt and
[update the application](https://learn.microsoft.com/en-us/graph/api/application-update?view=graph-rest-1.0)
by object ID. The CLI checks the tenant and both sides of the application
and service principal pair. It refuses an ambiguous label. A concurrent
change can cause readback to fail after the update. Inspect the original
object ID before retrying.

```sh
dist/tenkacloud-simulator entra-graph rename-saml-application \
  --directory "$workspace/directory" --tenant-id "$tenant" \
  --application-object-id "$object" --app-id "$client" \
  --principal-id "$principal" --display-name "Museum guide (East)"
```

The command uses the [application update](#configure-an-application).
The simulator projects that label on both objects. Graph allows duplicate
labels. The CLI checks uniqueness only at the time of this operation.

After checking the IDs, use the published synthetic subject for step 5.

```sh
dist/tenkacloud-simulator entra-graph assign-saml-user \
  --directory "$workspace/directory" --tenant-id "$tenant" \
  --principal-id "$principal" --app-role-id "$role" --subject "$subject"
```

The assignment targets one application role. The command returns the
assignment ID. A mismatched resource, role, user or repeated grant fails.
Neither operation changes an application's Graph permissions.

## Sign in to every enterprise application

Use `--saml-applications` instead of `--saml` when programs configure the
applications through Graph. Every application from the template can then sign
in, without another command or a handoff file. The two flags exclude each other.
This command takes the place of the first `serve` command on this page.

```sh
dist/tenkacloud-simulator entra-graph serve \
  --directory "$workspace/directory" --saml-applications &
pid=$!
```

SAML and Graph share one listener. The command prints two lines when it is
ready: the address, and one JSON record. The same record is in `saml.json` in
the private directory. The record holds a path, so with `--saml-applications`
the path of the directory must be valid UTF-8.

| Member | Meaning |
| --- | --- |
| `tenantId` | The tenant of the directory |
| `subject`, `email` | Object ID and address of the synthetic user |
| `issuer` | The issuer of every assertion, and the entity ID in the metadata |
| `signInUrl` | The address for sign-in and sign-out requests |
| `metadataUrl` | The federation metadata, without its `appid` query |
| `tlsPin` | SHA-256 pin of the listener's public key, for a browser that a script starts |
| `loginCodeFile` | The file with the current login code, readable by the owner only |
| `memberFile` | The file with the [password of the user](#sign-in-with-a-password), readable by the owner only |

1. Register a client that has `Application.ReadWrite.All`,
   `AppRoleAssignment.ReadWrite.All` and the read permissions it needs.
2. With that client, instantiate an application, issue and select its
   certificate, and [configure](#configure-an-application) it. The mode must be
   `saml`, and assignment must be required.
3. Assign the user as described [below](#bind-saml-access-in-a-native-integration).
4. Give `<metadataUrl>?appid=<application.appId from step 2>` to the
   application. It holds the certificate that the application selected, and no
   other. Its name formats are those of the directory, so an application with a
   policy can support [fewer](#how-a-request-is-decided). The `clientId` of the
   client from step 1 has no metadata.
5. Sign in from the application. The page names the application and asks for
   the login code, or for [the address and password](#sign-in-with-a-password). Read it from the file. The code changes after each use. A page
   that was open at that time still accepts the previous code. If the next code
   cannot be written to the file, new requests get 500 until it can.

### Sign in with a password

A test that signs in at Entra like a person fills in an address, a password and
the code of an authenticator app. The sign-in page accepts these too, so such a
test can run against the directory. `memberFile` has the values:

| Member | Meaning |
| --- | --- |
| `email` | The address, the same as in `saml.json` |
| `password` | The password |
| `totpSecret` | The secret of the authenticator app, in Base32. The codes are those of [RFC 6238](https://www.rfc-editor.org/rfc/rfc6238) with SHA-1, 30 seconds and six digits. |

Start the command, then give these values to the test. They are new for each
run of the directory and belong to its synthetic user only. The page asks for
one value at a time. The names of its fields are those of the pages at
`login.microsoftonline.com`: `loginfmt`, `passwd` and `otc`, each with one
`input` of the type `submit`.

A wrong value counts as one of the six attempts of the form. A one-time code is
also accepted 30 seconds early or late. Such a sign-in does not use up the login
code. These parts of Entra are missing:

- the question whether to stay signed in, because the directory keeps no browser
  session
- conditional access, password changes and the registration of an authenticator
- a refusal of a one-time code that was used before

### Next to a simulator that completes an AWS Emulator

A start script that knows [only the emulator](aws-service-routing.md#a-start-script-that-knows-only-the-emulator)
starts the first `serve` command on this page, without a flag for the sign-in. If the
SDK directory of such a simulator is next to `--directory` and has its file
`browser-companion`, the command does more:

- It acts as with `--saml-applications`, and with a
  [local reply](#public-reply-urls) that leads the domains of user
  pools to the simulator's sign-in listener.
- An application gets the permission that a request needs, even if its registration
  did not ask for it. The first time, the command prints the name of the application
  and of the permission. **A real tenant answers 403 until an administrator consents,
  so register your application there with every permission that this prints.**
- An `entra-saml --wait-for-sp` that starts later in the same private directory has
  the same user, so one person has one address in every application.

### How a request is decided

The directory looks at the settings when the request arrives and again when the
code is entered. Each time it reads all of them at once.

| Condition | When the request arrives | After a valid code |
| --- | --- | --- |
| The `Issuer` is an `identifierUris` value of an application, character for character | Otherwise 400 | Otherwise 403 |
| The assertion consumer address is one of its reply URLs. A request without one uses the first reply URL. | Otherwise 400 | Otherwise 403 |
| The application has a valid selected certificate | Otherwise 400 | Otherwise 403 |
| The mode is `saml`, assignment is required, and the user is assigned | Not checked | Otherwise 403 |

After a valid code, the request must also lead to the same application, the same
recipient and the same browser address as before. Otherwise the answer is 403. A
certificate that was selected in the meantime signs the answer.

No refusal sends a SAML response. Several applications can sign in at the same
time in one browser. A form is valid for at most five minutes and for six
attempts. It ends earlier with the directory, or when 64 newer forms are open.
`RelayState` comes back unchanged. A value with a control character is refused,
because an HTML form cannot carry it. The SAML bindings allow 80 bytes. Longer
values work here, so a test with this directory does not show that they work
elsewhere.

A signature on a request is not checked. Entra
[does the same](https://learn.microsoft.com/entra/identity/enterprise-apps/howto-enforce-signed-saml-authentication)
unless an application requires verification certificates, which this directory
does not support. A signed request, a wrong signature and an unsigned request
therefore have the same result, and none of them counts as verified. Only the
registered reply URLs protect the response.

The [request rules](https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol)
of Entra apply. A request is one XML document in UTF-8 without a document type. Its
members have the order of the SAML schema, and `IssueInstant` is a UTC time that
ends with `Z`. The name formats are persistent, email address, unspecified and
transient. The other attributes of an `AuthnRequest` are ignored, as in Entra. An
attribute that `Issuer`, `NameIDPolicy`, `NameID` or `SessionIndex` cannot have is
refused.

These limits belong to this directory and not to Entra. The query of a request
has at most 8 KiB, and the XML at most 12 KiB. An `ID` has at most 128 ASCII
characters. An assertion is valid from three seconds before its issue until one
minute after it, and never longer than the directory or its certificate. An
`SPNameQualifier` has no tab and no line break, because XML does not keep them.

The local address of an application has at most 384 characters. Its path has only
letters, digits and `-._~`, and no dot segment.

| Requested name format | Name identifier |
| --- | --- |
| Persistent, unspecified or none | A fixed value for the user in this application. Another application gets another value. With a policy that maps `objectid` to the subject, it is the object ID. |
| Email address | The email address. Refused with that policy, because Entra does not document the result. |
| Transient | A new value for each sign-in |

A user pool of this simulator puts `identities` in its tokens only if the name
identifier is the object ID, and its token trigger needs them. Map `objectid`
to the subject for an application that signs in through such a pool.

The assertion holds the object ID, the tenant, the email address and the name,
which is the user principal name.
[Claims mapping policies](#claims-mapping-policies) apply.

These requests are refused or not supported:

- `IsPassive="true"`, because the directory keeps no browser session and each
  sign-in asks for a code or a password
- a requested authentication context, and `Scoping`
- sign-in that starts at the directory

A sign-out request goes to `signInUrl` with the redirect binding. It ends at a
page of the directory, also for a user who is no longer assigned. The
application gets no `LogoutResponse`, because
`web.logoutUrl` cannot be registered here.

### Public reply URLs

A browser goes only to `https://127.0.0.1` after a sign-in. The address needs a
port, a path and no query. Graph stores other reply URLs too, but a sign-in with
them is refused. An application that is registered with a public reply URL but
runs on this computer needs a mapping. Repeat the option for more hosts.

```sh
--local-reply 'https://*.login.example=https://127.0.0.1:9443/*'
```

The host is an IPv4 address or a host name with at least two labels that a
redirect URI can have, without a port. The asterisk stands for one label of a
host name, and not for a number of an IPv4 address.

With this option the registered `https://bakery.login.example/saml2/acs` stands
for `https://127.0.0.1:9443/bakery/saml2/acs`. The registered address must have no
port and no query. The request can name either address. The browser goes to the
local one. The response and its assertion name the one that the request used, or
the registered one if the request has none. If the port is not known yet, leave
it out: the request must then name the local address, and its port is used.

### Use the public host names

Programs often have `graph.microsoft.com` and `login.microsoftonline.com` built
in. The listener has no certificate for these names, and it refuses a request
whose `Host` is not its own address. Such a program needs a forwarder that:

- answers for both names with a certificate that the program trusts
- keeps the method, path, query and body
- sends the request to `endpoint` with that address in `Host`, and checks the
  listener with `ca.pem`
- adds no `Forwarded` or `X-Forwarded-` header

The token endpoint, Graph and the federation metadata then answer at their
official addresses. An `@odata.id` with `https://graph.microsoft.com` works
without a change. The metadata names the local sign-in address, because a
browser opens it. The issuer in the metadata and in the assertions is a local
address too.

The AWS simulator is this forwarder for two of its own kinds of programs:
CodeBuild builds [in a container](aws-codebuild.md#optional-container-builds)
and Node.js functions [in the AWS
Emulator](aws-service-routing.md#let-functions-reach-selected-hosts). Any other
program needs a separate one. Name the directory when you start the AWS
simulator:

```sh
dist/tenkacloud-simulator --entra-directory "$workspace/directory" ...
```

The programs keep their code and the official addresses. You can start the two
in any order. The address and the certificate of the directory change with each
start, and the AWS simulator reads them again for each connection. See [the
details](aws-service-routing.md#a-local-entra-directory).

## Bind SAML access in a native integration

A trusted launcher can use `entragraph.Open(db)` with its own private SQLite
database. This keeps one synthetic subject, template objects, service
principals, their resource roles, SAML settings and user assignments across
reopens. Each open retires the previous owner. Operator credentials, client
secrets, tokens and pins are process-local. Re-enroll trust after a restart.
The default `entra-graph serve` command still runs an ephemeral directory.

1. Use a client with `Application.ReadWrite.All` to
   [update the service principal](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-update?view=graph-rest-1.0).
   Send `PATCH /v1.0/servicePrincipals/{id}` with
   `{"preferredSingleSignOnMode":"saml","appRoleAssignmentRequired":true}`.
   Other modes, disabling assignment checks and unknown fields are refused.
   Read back both settings with `$select`. This profile does not implement
   ownership-scoped `Application.ReadWrite.OwnedBy` or delegated user roles.
2. Issue and select a certificate as above. Bind the template principal via `directory.BindSAML(principalID)`. Check
   the error and pass the resulting handle as `entraidp.Config.Access` for
   the enrolled service provider. Its `Subject()` identifies the directory
   and the synthetic user. The launcher still supplies the exact SP entity
   ID, ACS and signing certificate. A directory grant cannot modify them.
3. The operator grants the assignment client its own
   [AppRoleAssignment.ReadWrite.All](https://learn.microsoft.com/en-us/graph/permissions-reference#approleassignmentreadwriteall)
   role in addition to `Application.Read.All` or `Application.ReadWrite.All`
   via the outgoing Graph assignment endpoint. Obtain a fresh token after
   consent. Existing tokens keep their original permissions.
   For a new client, add both `--tenant-id "$tenant"` and
   `--assignment-permission AppRoleAssignment.ReadWrite.All` to
   `register-application`. The CLI checks the directory before creating
   anything and reads both grants back with the new client token before
   writing its file. This grants no operator privileges and assigns no user.
   Omit both options to retain the single requested application permission.
4. [Assign the user](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-post-approleassignedto?view=graph-rest-1.0)
   with `POST /v1.0/servicePrincipals/{id}/appRoleAssignedTo`. Use the
   synthetic user's object ID as `principalId`, the same service principal ID
   as `resourceId` and its template role ID as `appRoleId`. A successful
   response returns 201 and an assignment ID. `principalType` is optional and
   must be `User`. The same body is accepted at
   `POST /v1.0/servicePrincipals/{id}/appRoleAssignments`. A repeated
   assignment is a 400. GET `appRoleAssignedTo` to
   inspect assignments. DELETE that path with `/{assignmentId}`
   appended to revoke access. No client can grant a Graph permission this way.
5. At sign-in the IdP consumes the single-use code and checks the current
   directory owner, subject, SAML configuration and active assignment before
   signing. A missing or revoked assignment yields 403 with no assertion.
   This does not revoke tokens already issued by the relying party.

## Cleanup

Stop the process and discard the registration when the exercise ends.

```sh
kill -TERM "$pid"
wait "$pid"
rm "$workspace/registration.json"
rmdir "$workspace"
```

## Claims mapping policies

The isolated Graph v1.0 directory implements a small SAML subset. For a new
client, supply the directory tenant with `--tenant-id` and choose one
`--policy-permission`. The operator can also grant that permission through
the outgoing Graph role assignment API. Obtain a new client token after
consent. Existing access tokens keep their original grants.

* `Policy.Read.All` allows [listing](https://learn.microsoft.com/en-us/graph/api/claimsmappingpolicy-list?view=graph-rest-1.0)
  at `/v1.0/policies/claimsMappingPolicies` and reading one policy by ID.
  Lists support display-name equality and field selection.
* `Policy.ReadWrite.ApplicationConfiguration` also allows
  [creation](https://learn.microsoft.com/en-us/graph/api/claimsmappingpolicy-post-claimsmappingpolicies?view=graph-rest-1.0).
  Supply a display name, `isOrganizationDefault: false` and one encoded JSON
  definition. The directory accepts up to 64 policies of at most 4096 definition bytes each.
* For a non-gallery template service principal, request
  `Application.ReadWrite.All` together with either policy permission to
  [list assigned policies](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-list-claimsmappingpolicies?view=graph-rest-1.0),
  [attach one](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-post-claimsmappingpolicies?view=graph-rest-1.0)
  or [remove the reference](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-delete-claimsmappingpolicies?view=graph-rest-1.0).
  Replace a policy by detaching the previous reference first.
  The canonical Graph URI in `@odata.id` identifies a local object and is never fetched.
  Ownership-scoped permissions are outside this profile.

The [mapping definition](https://learn.microsoft.com/en-us/entra/identity-platform/reference-claims-customization)
uses version 1, `IncludeBasicClaimSet` set to the string `true` and
one to three unique targets from the user source. Supported pairs are
`objectid` to the SAML subject (`nameidentifier`), and `userprincipalname`
to `emailaddress` or `name` in the XML SOAP 2005/05 claim namespace.
Literal values, roles, transformations and organization-wide defaults are
rejected. No policy grants sign-in access.

The generated UPN equals the synthetic email. With `--saml`, the persistent
subject already uses the object ID, and mapping the name changes the default
display name to the generated UPN. With `--saml-applications`, the name is the
UPN from the start. Mapping the subject [changes it](#how-a-request-is-decided)
to the object ID, unless the request asks for a transient identifier or an email
address.

The embedded SQLite directory reloads definitions and bindings with the
application. Each new owner still needs fresh credentials and a signing key.
