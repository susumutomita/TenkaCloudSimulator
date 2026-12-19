# Disposable Entra application directory

The standalone binary exposes a small Graph application directory on a
dedicated HTTPS loopback listener. Start one process per exercise. It creates
an empty directory, its own trust root, and an operator identity. It has no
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
optional display-name equality and `$select=id,appId,displayName`.
Token lifetime is ten minutes. The directory holds at most 64 applications
and 256 active grants. Its lifetime is bounded to eight hours.

The directory has its own state. User sign-in, SAML assignments, B2B
invitations and applications configured with fixed public Graph endpoints
are outside this API. Registration alone establishes no browser session.

Stop the process and discard the registration when the exercise ends.

```sh
kill -TERM "$pid"
wait "$pid"
rm "$workspace/registration.json"
rmdir "$workspace"
```
