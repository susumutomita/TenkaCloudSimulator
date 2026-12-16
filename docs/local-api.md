# Local API Gateway event adapter

Run `tenkacloud-simulator local-api` as a child of a trusted local runtime.
It reads one JSON object per line on standard input. The first line fixes the
routes, authorizer and named integrations for the lifetime of the child.
The process returns `{"status":204}` when ready. Each subsequent request
gets one reply, in order. EOF or a termination signal stops the child.

```jsonl
{"version":"2.0","routes":[{"method":"GET","path":"/albums/{id}","authorization":"NONE","integration":"read"}]}
{"method":"GET","target":"/albums/42?edition=live","headers":{"accept":"application/json"},"body":""}
```

A successful projection has status 200, an integration name and an event.
The caller binds each name to a trusted Lambda handler and delivers its
response. A status of 400, 401, 403 or 404 has no event. Keep the pipes
private. Never accept configuration frames or function paths from a browser.
The adapter neither listens on a network port nor executes handlers.

## Supported subset

- One payload format per process. Use `1.0` for REST proxy events and
  `2.0` for HTTP API proxy events. Templates support literal, named and
  terminal greedy segments. REST chooses the most specific resource before
  the method. HTTP API checks the method first. Each line must fit in
  512 KiB and each UTF-8 event in 256 KiB. There are at most 1,024 routes.
- Every route declares `authorization`. Only explicit `NONE` is public.
  `COGNITO_USER_POOLS` (REST) or `JWT` (HTTP) requires an `authorizer`
  with an exact local HTTPS `issuer`, `clientId`, `tokenUse` (`id` or
  `access`) and pinned `jwks`. The runtime obtains public keys over a
  trusted local channel. Restart to rotate them. Only RS256 signing keys
  of 2048–4096 bits with exponent 65537 are supported.
- User tokens require a subject, authentication time, matching client,
  issuer, purpose and valid expiry. Each `requiredClaims` entry requires
  a nonempty string and, for a nonempty expected value, an exact match.
  All `requiredScopes` and at least one of any route `scopes` must match.
  For a separate machine-only issuer set `clientCredentials` to true.
  Only scoped access tokens for the bound client subject without user
  authentication time are accepted. User and machine grants use distinct
  processes. No caller supplies the authorizer context.
- For explicit `AWS_IAM` routes, pass `--token-file` with the private
  operator token file for a disposable local SDK profile. Set `host`
  to that API's numeric loopback host and port and `region` to the
  signing region (`us-east-1`, `us-west-2`, `ap-northeast-1` or
  `eu-west-1`). Only that local operator's header-signed, query-free
  `execute-api` requests are supported. Sign host and date, optionally
  content type or content SHA-256. Temporary sessions, presigned URLs,
  unsigned payloads and general IAM policy evaluation are outside this
  subset. The caller must enforce TLS and the expected host.
- Cookies, authorization credentials and simulator control headers are
  excluded. Do not log request frames or events. The operator's runtime
  enforces response handling, TLS and origin restrictions.

This adapter reuses the AWS provider's [REST](https://docs.aws.amazon.com/apigateway/latest/developerguide/set-up-lambda-proxy-integrations.html)
and [HTTP](https://docs.aws.amazon.com/apigateway/latest/developerguide/http-api-develop-integrations-lambda.html) event conventions.
It does not create persistent API Gateway resources.
