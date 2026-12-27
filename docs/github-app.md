# A local GitHub App with Forgejo

Use `github-app serve` to run one synthetic, read-only GitHub App for one
team. A function can discover the installation and a build can clone a
selected repository. The two guests use the usual GitHub host names.
[Issue #943](https://github.com/susumutomita/TenkaCloudSimulator/issues/943)
describes this workflow.

## Try it

The [end-to-end test](../test/e2e/github_app.py) starts a temporary Forgejo,
creates three public repositories, signs a request in memory, and starts
the App and simulator. Use a **disposable** local AWS Emulator with its
normal authorization checks enabled. The guest test creates a stack, a
role, an SSM parameter and a build project, then deletes them. The emulator
can retain build history. Stop it and discard its data after the test.

Use the built simulator, a [Forgejo binary](https://forgejo.org/download/),
Python with boto3 and cryptography, and a local Docker engine. Forgejo uses
Git on the test machine. The container needs Node.js, Git and a POSIX
shell. One example Dockerfile for preparing the image follows.

```dockerfile
FROM node:22-bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends git
```

```sh
docker build -t local-library:1 /path/to/dockerfile-directory
python3 -B test/e2e/github_app.py /absolute/path/to/forgejo "$EMULATOR_DIR" /usr/local/bin/docker local-library:1
```

The test uses Forgejo 17.0.5, AWS Emulator 1.0.1358 and Git 2.39.5.
An emulated Lambda lists the repositories. A container with networking
disabled clones one, checks a file against the original bytes and fails to
clone the unselected sibling. The test also covers reading branches, limiting
a grant to metadata, revocation, expiry, restart and a repository recreated
under the same name.

## Set up a team

1. Start a separate Forgejo for the team on `http://127.0.0.1:PORT`.
   Use public fixture accounts and public repositories with synthetic data.
   Anyone who can reach that Forgejo can read them directly. Keep the
   server on the loopback of the isolated test machine and use a different
   process and data directory for each team.
2. Create a synthetic RSA key pair of 2048 to 4096 bits for the test app.
   Give the simulator only the public key in PEM SubjectPublicKeyInfo format.
   The signing key stays in the client.
3. Make a private working directory with mode `0700`. Save the following as
   `app.json` in it, using the local port, key and names from your fixtures.
   Each installation needs its own positive integer ID, an account and 1 to
   100 repository names on that account. At most 16 accounts can be selected.
   The configuration must fit in 64 KiB.

```json
{
  "forgejo": "http://127.0.0.1:3001",
  "app_id": 12,
  "client_id": "Iv1.fixture",
  "slug": "library",
  "public_key": "-----BEGIN PUBLIC KEY-----\nREPLACE_WITH_PUBLIC_KEY\n-----END PUBLIC KEY-----\n",
  "installation_token_seconds": 3600,
  "installations": [
    {"id": 91, "account": "reader", "repositories": ["books", "papers"]}
  ]
}
```

Run the command with absolute paths. The directory named by `--directory`
must be new. The simulator binds to a random port on `127.0.0.1` and prints
one JSON line with the HTTPS `endpoint` and the `ca` file path. The CA is
specific to this run. The command stops after eight hours or on SIGTERM or
interrupt, removes the CA and drops every installation token.

```sh
dist/tenkacloud-simulator github-app serve --config "$work/app.json" --directory "$work/run"
```

For an optional synthetic user, add a top-level `user` object with `login`
equal to a configured account and `token_sha256` equal to the hex SHA-256
digest of a random test string starting with `ghu_local_`. Give that test
string to the client as its bearer token. This fixture lasts for the run
and can be changed by restarting with another digest. OAuth login and
token exchange are outside this workflow.

## Connect the guests

Use the endpoint and CA above as `APP_URL` and `APP_CA`. Pass these flags to
the process that runs alongside the AWS Emulator. The [guest test](../test/e2e/github_app_guests.py)
contains a complete delegation policy and launch command. The explicit
policy enables the Lambda layer, Tenka builds and delegated role sessions.
Use the local image name registered on your machine.

```sh
--aws-lambda-host "api.github.com=$APP_URL" --aws-lambda-host "github.com=$APP_URL" \
--aws-lambda-host-ca "$APP_CA" \
--build-host "github.com=$APP_URL,$APP_CA" --build-host "api.github.com=$APP_URL,$APP_CA"
```

Do not enable direct egress, an external build network or privileged builds.
The mappings apply only to these [functions](aws-service-routing.md#let-functions-reach-selected-hosts)
and [containers](aws-codebuild.md#network-and-cleanup). They leave host DNS
and trust stores alone. The API returns GitHub URLs for guest clients. On
the host, send requests only to the printed loopback endpoint with that
run's CA. Following the GitHub URLs on the host would contact GitHub.

## Read operations and grants

| Caller | Supported requests |
| --- | --- |
| [App JWT](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app) | `GET /app`, `GET /app/installations`, `GET /app/installations/{id}`, `GET /repos/{owner}/{repo}/installation` and `POST /app/installations/{id}/access_tokens` |
| Synthetic user | `GET /user`, `GET /user/installations` and `GET /user/installations/{id}/repositories` on the user's account |
| [Installation token](https://docs.github.com/en/rest/apps/installations) | `GET /installation/repositories` and `DELETE /installation/token` |
| User or installation | `GET /repos/{owner}/{repo}` and [`GET /repos/{owner}/{repo}/branches`](https://docs.github.com/en/rest/branches/branches). Branches require read access to contents. |
| Git client | [Smart HTTP](https://git-scm.com/docs/http-protocol) under `/{owner}/{repo}.git`. Use HTTP Basic, username `x-access-token` and an installation token with read access to contents. Only `info/refs?service=git-upload-pack` and `git-upload-pack` are available. |

Send the app's RS256 JWT as a bearer token with `iss` set to the client ID
or app ID, a past or current `iat` and an `exp` at most ten minutes ahead.
The [installation token request](https://docs.github.com/en/rest/apps/apps#create-an-installation-access-token-for-an-app)
can omit the body to grant metadata and contents read access to all selected
repositories. To narrow it, send `repositories` or `repository_ids` with
a nonempty subset. For example, `{"repositories":["books"],"permissions":{"metadata":"read"}}`
grants no content access. The body limit is 16 KiB. The supported permissions
are `metadata` and `contents` with value `read`. Installation tokens live for
1 to 3600 seconds, one hour by default. The process stores at most 1024
live installation grants, indexed by token digest. It checks expiry and
revocation on admission to every request, including both Git requests.

List calls support `page` and `per_page`, starting at 1 and defaulting to
30 items, with at most 100 requested per page. Results include the fields
needed for selection and clone. The app reads [Forgejo](https://forgejo.org/docs/latest/user/api-usage/)
anonymously without forwarding client headers or following redirects. A
Forgejo API response can contain up to 2 MiB. Git requests and responses
are capped at 4 and 64 MiB respectively. Private repositories, Git writes,
webhooks and Git LFS are unsupported.

Invalid or expired credentials receive 401. An unavailable permission
receives 403 and an unselected repository receives 404. Invalid grant
requests receive 422 and a full grant table receives 429. A missing or
changed repository ID or owner, or an unreadable upstream response, fails
with 502. Restart with a reviewed configuration to bind a replacement.
