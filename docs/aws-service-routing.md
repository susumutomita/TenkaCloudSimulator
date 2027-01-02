# Select local AWS implementations by signing service

One authenticated TenkaCloud Simulator listener can route ordinary signed AWS
CLI and SDK calls. Without route flags, a policy file and `--aws-emulator-dir`,
the simulator is standalone. Start an isolated AWS Emulator separately if you
want to delegate services. Use one
disposable instance per team, with telemetry disabled. Keep both listeners on
numeric loopback.

## Start next to an AWS Emulator

Start the AWS Emulator, and an [Entra directory](azure-entra-graph.md) if you
need one. Then give the simulator their directories. It prepares the rest, so a
start script needs no policy file, layer archives, images or host lists.

```sh
umask 077
state="$HOME/.local/state/tenka-test"
mkdir -p "$state"
dist/tenkacloud-simulator --listen 127.0.0.1:0 \
  --token-file "$state/operator" --aws-sdk-dir "$state/sdk" \
  --aws-emulator-dir "$HOME/.aws/emulator/9328" \
  --aws-support-dir "$state/support" \
  --entra-directory "$state/entra" \
  --build-engine /usr/local/bin/docker --build-privileged \
  --aws-lambda-engine /usr/local/bin/docker
```

| What the AWS Emulator needs | Who prepares it | To do it yourself |
|---|---|---|
| An owner for each service, operation and resource type | [The default policy](#name-the-owners-in-a-policy-file), as soon as you give `--aws-emulator-dir` | `--aws-delegation-policy` or `--aws-route` |
| [Public Lambda layers](#public-lambda-layers) | `--aws-support-dir` | `--aws-lambda-layer` |
| [Images](#images-for-builds-and-functions) for builds and for functions with a container image | `--aws-support-dir`, if you name an engine | `--build-image`, `--aws-lambda-agent-image` |
| The way to a [local Entra directory](#a-local-entra-directory), and its CA | `--entra-directory` | `--build-host`, `--aws-lambda-host`, `--aws-lambda-host-ca`, `--aws-saml-metadata-ca` |
| [Settings that you make once](#settings-that-you-make-once) in an AWS account | `--aws-support-dir` | Make them after each start |

An option in the last column takes precedence. A layer or a host that you name
yourself replaces only that one. If you name an image for builds, the simulator
builds none for them, and a project with another image is refused.

`--aws-support-dir` is a private directory that the simulator creates and that
stays from start to start. Simulators that run at the same time need one each.
This option is the only one for which the simulator itself downloads something:
packages from PyPI for a layer, and what the container engine needs to build an
image. These downloads contain none of your data. The packages, at most 32 MiB
each, come through the proxy that `HTTPS_PROXY` names, if there is one. Building an
image ends after 20 minutes. You can delete the directory
while the simulator is stopped. It then prepares everything again, but the
settings are gone.

### A start script that knows only the emulator

Some start scripts leave AWS to the emulator and ask Tenka only to fill the gaps
of its stacks, with the routes `*=aws-emulator` and `cloudformation.resources=tenka`.
With `--state :memory:`, `--aws-emulator-dir` and `--aws-sdk-dir`, and without a
policy file, the simulator then chooses all the rest. Each option that you do give
keeps its effect, also `--build-privileged=false`. A choice that your other routes rule
out is left out. The simulator prints what it chose. If you do not want any of this,
[name the owners in a policy file](#cloudformation-resource-providers).
[`scripts/start-with.sh`](start.md#start-an-application-with-the-current-simulator) runs
such a script with the current simulator. Versions before v0.3.5 do not choose anything.

| Choice | Value |
|---|---|
| Owners | [The default policy](#name-the-owners-in-a-policy-file) for everything that no route names |
| `--aws-support-dir` | The emulator's directory with the ending `.tenkacloud` |
| `--aws-lambda-host` | `*=direct`, so functions reach [every public host](#let-functions-reach-selected-hosts). A browser with the [published rules](#isolated-browser-endpoints) does too |
| `--build-engine`, `--aws-lambda-engine` | `docker` from `PATH`, if it answers within 5 seconds, with the network `bridge`. Tenka does not limit what a container reaches there, such as your local network or AWS |
| `--build-privileged` | On. The container of a project in privileged mode controls this engine |
| `--entra-directory`, `--aws-saml-metadata-ca` | The local Entra programs whose directories are next to the SDK directory, if only you can read the directory around them. They can start later |
| Memory of the emulator's container | 4 GiB if its limit is lower, but at most half of the engine's memory. At its limit the emulator stops to answer. The new limit stays until the container is created again |

Such a script knows nothing of the other listeners and of earlier starts. Therefore:

- The simulator opens its listener at once and [builds the images](#images-for-builds-and-functions)
  while it serves. The first build or container waits for its image. A failed build of an
  image starts again with the next container.
- A distribution whose origins are all S3 origins keeps the emulator's
  address `https://127.0.0.1:<port>`. The others have [names](#names-of-distributions).
- The operator's first `PutParameter` without `Overwrite` replaces a parameter that
  [an earlier start](#settings-that-you-make-once) has left. After that it is refused, as in AWS.
- The account has a Shield Advanced subscription.
- An `entra-saml --wait-for-sp` next to the SDK directory accepts the emulator's
  address as the assertion consumer service, and sends the browser to the
  [listener that completes the sign-in](#saml-sign-in-for-emulator-pools).
- An `entra-graph serve` next to it signs in the users of
  [every enterprise application](azure-entra-graph.md), and
  [consents to the permissions](azure-entra-graph.md) that an application uses.
- A SAML sign-in for an emulator pool [links itself to the user](#linked-users) whom an
  administrator has invited with the same address.
- The simulator writes the emulator's address to `browser-companion` in the SDK
  directory. The two Entra programs do the above only next to such a file.

### See the progress

Such a simulator writes lines with `[progress]` to its output, because the programs that
deploy often show nothing for minutes:

```text
[progress] Stack library (us-east-1), 0:35: CREATE_IN_PROGRESS, 46 of 93 resources, waits for Pool (AWS::Cognito::UserPool) and 3 more
[progress] Stack library (us-east-1), 0:55: ROLLBACK_IN_PROGRESS, because Pool (AWS::Cognito::UserPool) failed: …
[progress] Build weather 1f0c9a2e, 1:30: phase BUILD
[progress] Build weather 1f0c9a2e, 2:10: SUCCEEDED
[progress] https://127.0.0.1:43210/ is published. A browser that reaches it: /…/sdk/open-browser
```

- A stack has lines from the call that creates, updates or deletes it until the end of
  that operation. The call must pass this simulator. The count of a new stack includes
  resources that a condition leaves out.
- A deletion that ends within the first seconds has the line `does not exist now`,
  because a name leads to no deleted stack.
- The line `INCOMPLETE` means that the emulator has finished its part of a stack, but the
  simulator has not finished [its own](#see-delegated-resources-in-the-console).
- A build has lines if it runs in a container. Its log stays in CloudWatch Logs. The
  reason of a failure does not contain the values that CodeBuild hides in the log.
- Work that does not change has a line each minute.

### Public Lambda layers

The contents of a public layer are not available without an AWS account. The
simulator therefore makes the layer from the public packages that its publisher
put into it. A catalog in the simulator names each layer version, and the exact
version and SHA-256 of every package. The simulator makes a layer when a stack
first uses it, and keeps the packages for later.

The catalog has versions 44, 45 and 46 of Powertools for AWS Lambda (Python), for
Python 3.10 to 3.14 on `x86_64` and `arm64`, in every commercial Region. The
stack of any other layer version is refused with a message that names the
version. Supply such a layer with `--aws-lambda-layer`.

- The layer has the same packages as the public one, but not the same bytes. It
  leaves out tests, command line programs and native modules. The emulator cannot load
  a native module, and it copies the layer into the memory of every environment of a
  function.
- The [changes to a layer that you provide](#fill-gaps-in-emulator-stacks) also
  apply to this layer.
- Powertools also publishes this layer for Python 3.15. The Python of the AWS
  Emulator cannot load it yet.

### Images for builds and functions

If you name an engine and no image, the simulator builds the image before it
opens its listener. This happens once for each release of the simulator that
changes the image, and it can take some minutes. The names of the images start
with `tenkacloud-simulator/`. The engine keeps them until you remove them.

- Two images serve the CodeBuild images whose names start with `aws/codebuild/`. The
  one for `aws/codebuild/amazonlinux` is based on Amazon Linux 2023 and has `yum` and
  `dnf`, the one for all others is based on Ubuntu 24.04 and has `apt-get`. Both have
  Node.js 24, Python 3, the AWS CLI, Docker with Buildx, Git, `jq`, `zip` and `unzip`.
  They are not the CodeBuild images: a buildspec that needs another tool, or a
  certain version of one, needs `--build-image`.
- The image for functions has Node.js 24 and the programs that run extensions
  for the other architecture.

The base images have fixed digests, and the packages of the distribution come
from its current release. The engine uses its own proxy settings.

### A local Entra directory

`--entra-directory` is the directory that `entra-graph serve --directory` uses.
Node.js functions and container builds then reach the directory as
`graph.microsoft.com` and `login.microsoftonline.com`, and trust its
certificate. If the policy exposes `cognito.federation`, user pools can also
read its federation metadata.

Functions with a container image, and Python functions, do not reach the
directory. If you give image functions a network, both names lead nowhere in
their containers. A container that a build starts itself, with `docker run` or
a `RUN` instruction, does not know the directory either. If the
build has a network, such a container reaches the real hosts.

You can start the two programs in any order, and restart either one. The
simulator reads the address and the CA for each connection. While the directory
does not run, these requests fail. They do not go to the real hosts. A host that
you name with `--build-host` or `--aws-lambda-host` keeps your address.

### Settings that you make once

The AWS Emulator forgets everything when it ends. In an AWS account, some
settings are made once and then stay, such as the API key of an external
service. With `--aws-support-dir`, the simulator keeps these for the next start:

- Systems Manager parameters that the operator sets, with their type, value,
  description, tier, tags and policies
- the Shield Advanced subscription

Use the ordinary commands, for example `aws ssm put-parameter --type
SecureString`. There is no other list of settings, and the start does not ask
for any. A program that reads a parameter that nobody has set gets
`ParameterNotFound`, as in AWS.

- The files are encrypted with AES-256-GCM. The key, `settings.key`, is in the same
  directory, so protect the directory as a whole. The simulator writes no value
  to its output or its log.
- Only the operator adds a setting. A parameter that a stack, a function or a
  build creates comes back when that program runs again. If a role changes or
  deletes a parameter that is kept, the kept copy follows.
- The simulator gives the settings to the AWS Emulator at its own start. Requests
  wait for that until the emulator has answered for 20 seconds. If it still answers
  with a fault of its own, the simulator keeps trying, and the log names each
  setting that is missing.
- If only the AWS Emulator starts again, start the simulator again as well. Until
  then, reads do not find the settings. A role cannot replace one by accident:
  before a role changes a kept setting, the simulator gives it to the emulator
  again. A role that creates a parameter only if it is missing gets
  `ParameterAlreadyExists`, as in AWS. If the emulator answers with a fault of its
  own, the role gets HTTP 502, and its request is not sent.
- If the AWS Emulator refuses a setting, or has another value under its name, the
  log says so and the copy stays. What a role then changes under this name is not
  kept. Set the value again, or delete it.
- If the simulator cannot read a change back from the emulator, the log names the
  setting. The copy follows with the next change that it can read. Set the value
  again if the setting is new, or if the simulator starts again before that.
- A setting larger than 1 MiB is not kept, and the log says so.
- If you overwrite a parameter that a stack has created, the change is not kept,
  and the log says so. The stack could not create its parameter again if it
  were already there. Set the value again after the stack.
- A restored parameter starts again at version 1. Its history and its labels are
  not kept.
- A parameter with its own KMS key is not kept, because the key ends with the
  AWS Emulator. The log names such a parameter.
- A function calls the AWS Emulator directly, so the simulator does not see
  its changes. It keeps the value that it last saw, also if only the simulator
  starts again.
- If the policy gives `ssm` to Tenka, the parameters are in `--state` instead.
- To forget a setting, delete it with the ordinary command. If the key does not
  open a file, the simulator does not start and names the file.

## Run

To choose the owners yourself, use the absolute port directory generated by the local AWS Emulator. Replace
`9328` with its actual port. This directory must contain its own `ca.pem` and
private `emulator_credentials` default profile. Never supply real AWS credentials.

```sh
make build
dist/tenkacloud-simulator --listen 127.0.0.1:4566 --state :memory: \
  --aws-emulator-dir "$HOME/.aws/emulator/9328" \
  --aws-route '*=aws-emulator' --aws-route ssm=tenka \
  --aws-route iam=tenka --aws-route codebuild=tenka
```

With this route table, [CodeBuild](aws-codebuild.md) runs in Tenka and reads
the project ZIP from AWS Emulator S3 under the native project role. For an
offline Node.js 24 test, start the same command through the [optional worker
launcher](aws-codebuild.md#optional-nodejs-24-worker). Only the operator selects
the worker. The client keeps the same endpoint and project API.

For a stack provisioned in AWS Emulator, start the standalone binary with
`--aws-route '*=aws-emulator' --aws-route codebuild=tenka --aws-route codebuild.projects=aws-emulator`.
The same routes work with the optional Node.js worker. Only the explicit
`codebuild.projects` group changes project ownership. The
wildcard never selects an operation group. Keep IAM with the project owner.
Source ZIPs follow the S3 route. Build status events follow the Logs route.
The project group delegates CreateProject,
UpdateProject, DeleteProject, BatchGetProjects and ListProjects. Tenka handles
build execution and history. Both sets of calls require a signed local operator
request. A missing project or failed permission check stops the operation.
See [project ownership](aws-codebuild.md#projects-owned-by-aws-emulator).

In a second terminal at the same working directory, use a disposable subshell.
The client signs with the simulator's local operator identity. Keep the token
private and shell tracing off. Set one endpoint for all calls.

```sh
(
  unset AWS_PROFILE AWS_SESSION_TOKEN AWS_DEFAULT_PROFILE
  export AWS_ACCESS_KEY_ID=TCSIMOPERATOR
  export AWS_SECRET_ACCESS_KEY="$(cat simulator-token)"
  export AWS_REGION=us-east-1 AWS_EC2_METADATA_DISABLED=true
  export AWS_ENDPOINT_URL=http://127.0.0.1:4566
  aws ssm describe-parameters
  aws codebuild list-projects
  aws dynamodb list-tables
  aws s3api list-buckets
)
```

Use a clean client configuration without pre-existing service endpoint overrides.
An SDK that does not support `AWS_ENDPOINT_URL` can use that same URL as an
explicit client endpoint. For S3 select path-style addressing.

## Name the owners in a policy file

A [Cedar](https://docs.cedarpolicy.com/) policy answers one question for each
part of AWS: which local emulator is permitted to handle it.

With `--aws-emulator-dir` and neither `--aws-route` nor
`--aws-delegation-policy`, the simulator uses its default policy. Each release
contains the policy for the AWS Emulator that it was checked with, and the policy names
that revision. An emulator does not tell its version, so the simulator
cannot check it. The default policy leaves everything to the AWS Emulator except
builds, CodePipeline, the types in [Fill gaps in emulator
stacks](#fill-gaps-in-emulator-stacks) and the [conditions of a role's
policies](#conditions-of-a-roles-policies). With `--aws-sdk-dir` and `--state
:memory:`, it also opens the routes for browsers. Print the owners without
opening a listener. Give the same `--aws-sdk-dir` and `--state` as for the start,
because they decide about the routes for browsers:

```sh
dist/tenkacloud-simulator --print-aws-delegation \
  --aws-sdk-dir "$state/sdk" --state :memory:
```

You need a file only for another division. Start from [the default
policy](aws-delegation.cedar). When the AWS Emulator gains a feature that
you kept in Tenka, delete the statements that moved it. Your file replaces the
default policy completely, so compare the two when you update the simulator. To
keep the routes for browsers, add [their
statements](../internal/aws/default_delegation_browser.cedar) to your file.

```sh
dist/tenkacloud-simulator --aws-delegation-policy docs/aws-delegation.cedar \
  --print-aws-delegation
dist/tenkacloud-simulator --listen 127.0.0.1:4566 --state :memory: \
  --aws-emulator-dir "$HOME/.aws/emulator/9328" \
  --aws-delegation-policy docs/aws-delegation.cedar
```

| Element | Values |
|---|---|
| principal | `Emulator::"aws"`, `Emulator::"tenka"` |
| `Action::"serve"` | Answer API calls for `Service::"ssm"` or `Operation::"codebuild:CreateProject"` |
| `Action::"provision"` | Create a CloudFormation resource, such as `ResourceType::"AWS::EC2::Instance"` |
| `Action::"expose"` | Open an optional route, such as `Feature::"cloudfront.viewers"` |

An operation belongs to its service. `resource == Service::"codebuild"` moves
the service but leaves its project operations. `resource in
Service::"codebuild"` moves both.

A resource type belongs to its namespace, such as `Service::"AWS::EC2"`. For
the namespaces in [`signingNames`](../internal/aws/delegation/policy.go), it
also belongs to the one service listed there, such as `Service::"ec2"`. That
service is the same for every type of the namespace, even if the calls for a
type are signed with another name:

- The `AWS::Cognito` types `IdentityPool`, `IdentityPoolPrincipalTag` and
  `IdentityPoolRoleAttachment` belong to `cognito-idp`, not to
  `cognito-identity`.
- `AWS::ECR::PublicRepository` belongs to `ecr`, not to `ecr-public`.

A namespace belongs to nothing. `Service::"AWS::EC2"` is not in
`Service::"ec2"`.

This pair gives Systems Manager to Tenka:

```cedar
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"ssm");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"ssm");
```

- Startup evaluates every service that Tenka can serve, each operation group,
  and each other service, namespace and resource type named in the file. It
  evaluates all remaining services together (`serve *` in the printed list),
  and all remaining types together (`provision *`). Each needs exactly one
  owner.
- You can also name a service that Tenka cannot serve, such as
  `Service::"monitoring"` for CloudWatch. Only the AWS Emulator can own it. If
  the file gives it to Tenka, startup fails. If `serve *` belongs to Tenka,
  requests for a service that Tenka cannot serve are refused.
- Optional routes stay off until the emulator that implements them is
  permitted to `expose` them. Their names equal the `--aws-route` names in the
  sections below, and they keep the same requirements.
- An unknown service, operation, action or route stops the startup. So does a
  name of the wrong kind in the principal, action or resource scope, such as
  `Service::"s3"` in a list of actions.
- The principal, action and resource scope of each statement must match a
  request together. `resource == Service::"AWS::EC2"` in place of
  `resource in` stops the startup.
- A `when` or `unless` condition is not checked that way. It can be false for
  every request, and nothing reports that.
- Resource types and namespaces are not checked against a list, because the
  AWS Emulator can support types that this simulator does not know. Each one
  that you name has a row in the printed list. Check its spelling there.
- The five CodeBuild project operations move together. No other operation can
  leave its service.
- The owner of CloudFormation creates the resources in its stacks. The policy
  can give the types in [Fill gaps in emulator
  stacks](#fill-gaps-in-emulator-stacks) to Tenka while the AWS Emulator owns
  the stack. Any other split of `provision` fails at startup.
- The optional routes `cloudformation.resources` and `wafv2.cloudfront` also
  move resources. While their `expose` rows are printed, Tenka creates the
  [WAF resources described below](#cloudformation-resource-providers).
- A policy assigns every service. It corresponds to `--aws-route '*=…'` with
  exceptions. A list of `--aws-route` flags that leaves services out has no
  equivalent policy. An omitted service uses its native handler without a
  route. Keep using the flags if you depend on that.
- The file is read at startup only. A failed request stays with its owner. The
  file cannot be combined with `--aws-route`.
- To change the file, write a new one and rename it over the old one. Do not
  edit it in place while the simulator starts. A half-written file can look
  complete while its last statements are still missing. Startup reads the file
  twice and stops if it sees a change, but it cannot see every change. Check
  the owners with `--print-aws-delegation`. On Windows, the rename can fail
  while a simulator is reading the old file. Check that it succeeded, and
  repeat it if necessary, before you start the simulator again.

### What a policy file can contain

The file uses a small part of Cedar. Cedar tools read some other parts
differently, and a different reading could change an owner. Startup stops at a
text outside this part and prints its line and column, even if the text is
valid Cedar.

- Statements start with `permit` or `forbid` and end with `;`. Templates and
  annotations such as `@id("one")` are refused. Use comments instead.
- The principal and resource scopes accept `==`, `in`, `is` and `is … in`. The
  action scope accepts `==`, `in` and `in [ … ]`. A scope has no parentheses.
- Conditions in `when { … }` and `unless { … }` combine tests with `&&` and
  `||`. Parentheses can group tests, up to 16 levels deep. One `!` can stand
  in front of `( … )` or `[ … ].contains( … )`. A statement has at most 100
  tests. Use a list for more names.

| Test | Example |
|---|---|
| `==`, `!=` | `resource != Service::"ssm"` |
| `in` | `resource in [Service::"ssm", Service::"iam"]` |
| `is` | `resource is Operation`, `resource is Operation in Service::"codebuild"` |
| `.contains` | `[Service::"ssm", Service::"iam"].contains(resource)` |

- Parentheses group whole tests only. Write names and `principal`, `action` or
  `resource` without them, also in `.contains( … )`. In a condition, `in` and
  `is … in` take one of these or a list. A list has no comma after its last
  name.
- A test compares `principal`, `action`, `resource` and names such as
  `Service::"ssm"`. A list holds one or more names. Numbers, booleans, other
  strings, attributes, `context`, `has`, `like`, `if` and functions are refused.
- A name has no backslash, control character or line break between its quotes.
- An AWS namespace or type that the simulator does not know has 1 to 64 ASCII
  letters or digits in each part after `AWS::`.
- The file is a regular file with at most 65,536 bytes of UTF-8 text. Comments
  start with `//`. Lines end with LF or CRLF. Block comments are refused. Every
  character must be graphic in the sense of Unicode, also in comments and names.
  This leaves out control and format characters, such as U+2028 or the joiner
  inside some emoji. An editor can hide those or show them as a line break.

## Fill gaps in emulator stacks

The AWS Emulator can own CloudFormation and still lack something a template
needs. If a template names a hosted zone that the account has in AWS,
[state its ID](#hosted-zones-that-exist-already). For everything else, let Tenka
`provision` the affected type:

| Type | What Tenka supplies |
|---|---|
| `AWS::IAM::Role` | An AWS managed policy that the emulator does not have, copied from Tenka's own list |
| `AWS::Lambda::Function` | A public layer version, [made from public packages](#public-lambda-layers) or published from a zip file you provide |
| `AWS::Cognito::UserPool` | An MFA policy that allows only software tokens |
| `AWS::Lambda::Function` with a `nodejs` runtime | Node.js APIs that a bundled AWS SDK needs, and [streams that work as in Node.js](#streams-in-a-nodejs-function), from a layer that `NODE_OPTIONS` loads |
| `AWS::Lambda::Function` with a `nodejs` runtime and [selected hosts](#let-functions-reach-selected-hosts) | A way to send HTTPS requests to these hosts |
| `AWS::Lambda::Function` with a `python` runtime | `pkgutil.get_data`, which finds no file of a function or a layer in the emulator, code in the template (`ZipFile`), and `threading.Timer`, which runs at its start there |
| `AWS::Lambda::Function` with a layer that holds `pydantic_core` | The same module written in Python, because the emulator cannot load native modules |
| `AWS::Lambda::Function` with `PackageType: Image` and [a container engine](#run-functions-with-a-container-image) | The execution of the image, which the emulator accepts and then cannot run |
| `AWS::Cognito::UserPoolIdentityProvider` | Text in place of booleans and numbers in `ProviderDetails` |
| `AWS::ApplicationAutoScaling::ScalableTarget` | The tags of the target |
| `AWS::S3::BucketPolicy` | The ARN of a CloudFront origin access identity in place of its canonical user, which the emulator refuses next to a `Deny` |
| `AWS::Lambda::Permission` for `apigateway.amazonaws.com` | `*` in place of a path parameter such as `{itemId}` in `SourceArn`, because the emulator compares it with the path of the request |
| `AWS::Lambda::Url` | The function URL, which the emulator's CloudFormation cannot create although its Lambda API can |
| `AWS::WAFv2::WebACL` | The default version of an AWS managed rule group, in place of a published version that the emulator does not have |
| `AWS::WAFv2::WebACL` that exists | [Changes of its rules and other settings](#change-a-web-acl-that-exists), which the emulator's CloudFormation refuses although its WAF API can make them |
| `AWS::WAFv2::WebACL` with the scope `CLOUDFRONT` | `Count` as the action of the rule `Host_localhost_HEADER`, which otherwise refuses every request of a distribution in the emulator |
| `AWS::WAFv2::IPSet`, `AWS::WAFv2::RegexPatternSet` and `AWS::WAFv2::RuleGroup`, together with `AWS::WAFv2::WebACL` | The ID as the attribute `Id`, in place of the whole reference |
| `AWS::WAFv2::LoggingConfiguration` | The logging configuration, which the emulator's CloudFormation cannot create although its WAF API can |
| `AWS::CloudFront::Distribution` | A domain name, `<distribution ID in lower case>.cloudfront.net`, in place of `127.0.0.1` and a port |
| `Custom::CDKBucketDeployment` | The work of the function that AWS CDK's `BucketDeployment` creates |
| `AWS::ApiGateway::Method` | [REST API methods with mock integrations](#update-api-gateway-methods), by explicit policy only |
| `Custom::TenkaMethodResponses` | [Changes of the responses of a method that exists](#change-the-responses-of-a-method-that-exists), which the emulator's CloudFormation refuses although its API Gateway can make them |
| `AWS::ApiGateway::Resource` | An update of a stack with [more than three parts in an API path](#update-stacks-with-long-api-paths) |
| `AWS::StepFunctions::StateMachine` | The builds of `codebuild:startBuild` and `codebuild:startBuild.sync` tasks, which the emulator cannot start, and quotes around the text in a JSONPath filter |
| `AWS::CodePipeline::Pipeline` | A pipeline of [Tenka's CodePipeline](aws-codepipeline.md) |
| `AWS::CodeStarNotifications::NotificationRule` | [Notifications of a pipeline](aws-codepipeline.md#events-and-notifications), because the emulator has no such service |
| `AWS::CodeBuild::Project` | Numbers and booleans in place of text, for example from a parameter, which the emulator refuses |
| `AWS::Route53::RecordSet` | [Another spelling of the name](#records-with-the-same-name) for an `AAAA` record next to an `A` record, and for every other pair with the same name |
| `AWS::DynamoDB::Table` that exists | [Changes of its global secondary indexes](#change-the-indexes-of-a-table-that-exists), which the emulator's CloudFormation refuses although its DynamoDB API can make them |

```cedar
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");
```

Layer contents are not public through an API. With `--aws-support-dir`, the
simulator [makes the layers of its catalog](#public-lambda-layers). For any
other one, name a zip file for the layer version ARN. The flag can be repeated.

```sh
--aws-lambda-layer arn:aws:lambda:us-east-1:017000801446:layer:Example:1=/path/to/layer.zip
```

The simulator reads the template of `CreateStack`, `UpdateStack` and
`CreateChangeSet`, and asks the emulator for each managed policy and layer the
template names. An ARN can be text, or `Fn::Join` and both forms of `Fn::Sub` can
make it from text, numbers and `AWS::Partition`, `AWS::Region` and
`AWS::URLSuffix`. It can also be a branch of `Fn::If`. An ARN that depends on
anything else, or that a function makes longer than 2,048 bytes, goes to the
emulator as it is. Tenka changes only the references that the emulator cannot
resolve:

- A copied policy is a customer managed policy under `/tenka/aws-managed/`. Its
  name starts with `tenka.`, and its ARN differs from the AWS managed one.
- A replaced layer is a layer version with the same name in the local account.
  The zip file has at most 50 MiB, also after Tenka replaced a native module.
- Each request compares the copies again. A policy copy that somebody changed is
  refused, and a changed zip file becomes a new layer version. When the emulator
  has the original, the stack gets the original. If Tenka cannot read every page
  of the list of versions, or a version that could be the copy, the request fails
  and nothing is published. The same is true if the list names a version of
  another layer, region or account. The request also fails if the emulator
  answers the publication with such a version or with other content.
- A Node.js function gets one more layer, `tenka-node-compat`, and a `--require`
  option in `NODE_OPTIONS`. The layer adds `AbortSignal.abort`,
  `AbortSignal.any`, `AbortSignal.timeout`, `TextEncoder.encodeInto`,
  `URL.canParse`, `URL.parse` and [public keys](#public-keys-in-nodejs-functions)
  for `crypto`, sends the headers that code gives to `fetch`, and lets code
  extend `globalThis.awslambda`. The runtime's own `DynamoDBDocumentClient` then
  leaves out a member of a request that is `undefined`, as the AWS SDK does. It leaves every API that the runtime
  already has. Only a runtime without `AbortSignal.any` also gets another
  `AbortSignal.timeout` and `AbortController.prototype.abort`, because a
  combined signal must abort before the listeners of its sources run. The layer
  does not keep a combined signal that nobody listens to, and one that has
  aborted keeps none of its sources. Its `AbortSignal.timeout` stays until the
  time has passed, even if nothing refers to it. AWS Emulator waits for every
  timer, also after `unref`, before it ends a handler that answers by
  `callback`. Such a handler sets `callbackWaitsForEmptyEventLoop` to `false`.
  When the runtime itself aborts a source, without a controller, the listeners
  of the combined signal can run before listeners of the source that were added
  later. A runtime without `events.addAbortListener` does not call them if
  another listener of such a source stops the event, although the signal reads
  as aborted. A listener added
  with `EventTarget.prototype.addEventListener.call` does not keep a combined
  signal.
  A function stays as it is when it has five layers or when a template
  function computes its layers or environment. The layer also reaches [the
  token endpoints of user pool domains](#token-endpoints-of-user-pool-domains)
  and [function URLs with the headers of a
  browser](#requests-of-a-browser-that-a-function-forwards-to-a-function-url).
- The same layer gives a Node.js function [the Fetch API](#the-fetch-api-in-nodejs-functions)
  if the `Response` of the runtime has no `body`.
- A path parameter in a permission is replaced in plain text and in the text that
  `Fn::Join`, `Fn::Sub` and `Fn::If` return, also in the separator of a
  `Fn::Join`. The arguments of other functions, dynamic references such as
  `{{resolve:ssm:ApiId}}` and a parameter whose braces are in different arguments
  stay as they are.
- A Python function gets one more layer, `tenka-python-compat`. Its `pkgutil`
  is the one of the runtime, except that `get_data` also reads files of
  packages in the function and its layers. A function stays as it is when it
  has five layers or when a template function computes them.
- The handler `index.handler` of a Python function becomes
  `tenka_python/index.handler`, which loads a package of this layer first. The
  emulator runs a thread to its end inside `start`, so a `threading.Timer` ran at
  once. Code that watches its own time limit, as `crhelper` does in custom
  resources, then reported a timeout. With the package, a timer runs when the
  function sleeps past its time or joins it. Other waits with a time limit still
  return at once. A handler that a template function computes stays as it is.
- In a layer that you provide or that Tenka makes, `typing_extensions` uses the
  type variables of the interpreter. The emulator tells the version of the
  runtime, but its `typing` module is that of Python 3.13 or later, and the
  replacement for an earlier version fails there.
- In such a layer, `_pydantic_core.py` takes the place of the native
  module. It covers the validation and serialization that pydantic models and
  Powertools for AWS event handlers use, and raises `NotImplementedError` with
  the name of the option for the rest, such as a URL with an internationalized
  host name or an iterator in the output of `model_dump`. It is written in
  Python and needs frames of the stack, so a value or a schema that nests deeper
  than the interpreter allows gets this error too, even where the native module
  has an answer. So does every `RecursionError` that reaches the module, also
  one that a function of the caller raises, before it can lead to a default
  value or another choice. As the native module, it keeps the schema and the configuration
  that a validator or a serializer was made with, even if the caller changes its
  dicts later. Only a validator function that reads `info.config` sees the dict
  of the caller as it is now. Five things differ from the native module: a
  wrong schema raises its `SchemaError` when it is first used, `repr` of a
  validator or a serializer shows only its name, a nested model follows its
  schema even if its class got another validator or serializer later,
  `cache_strings` does not change which equal strings of a JSON document are one
  object, and a write to or deletion of a read-only attribute of `info` raises an
  `AttributeError` with another text. The tests compare it with the native module for the schemas and values that pydantic's
  models, `TypeAdapter` and Powertools make. More differences can remain for
  code that calls `pydantic_core` itself, and for values whose class changes a
  special method such as `__str__` or `__index__`. It replaces the
  versions 2.50.4 and 2.50.5. For 2.50.4, two results are those of 2.50.5: every
  `TzInfo(0)` is one object, and `validate_python(strict=True)` refuses text for a
  complex number. A stack whose layer has another version is refused. The layer also
  loses its other native modules. A function that
  carries `pydantic_core` in its own code stays as it is.
- A software token policy moves to an extra resource, `<logical ID>TenkaMfa`,
  of type `Custom::TenkaUserPoolMfa`. If an update removes the MFA properties,
  the extra resource stays with its last mode, so the pool keeps its MFA policy
  through this update and later ones. To end the policy, set `MfaConfiguration`
  to `OFF`. The update is refused if a template function computed the mode, or if
  the policy file no longer gives user pools to Tenka. State the MFA properties
  in the template then. An update of a pool with this resource is also refused if
  the template states only one of `MfaConfiguration` and `EnabledMfas`, or if a
  condition can leave one of them out, with `AWS::NoValue` anywhere in its value.
  Tenka does not evaluate conditions. An update whose template generates resources
  with `Fn::ForEach` must state such a pool, and a bucket deployment, under its own
  name. The tags of a scalable target move to
  `<logical ID>TenkaTags`, of type `Custom::TenkaScalableTargetTags`. If an
  update removes the tags, Tenka removes them from the target.
- A function URL becomes a resource of type `Custom::TenkaFunctionUrl` with the
  same logical ID. `Ref`, `FunctionArn` and `FunctionUrl` have the values of a
  function URL. The function must be in the same stack. If an update moves a URL to
  another function and fails later, the emulator leaves the stack in
  `UPDATE_FAILED`. Delete the stack then.
- The version of a managed rule group is removed only if Tenka knows it as a
  published version and the emulator does not list it. The web ACL then has the
  rules of the emulator's default version. A version that nobody published stays
  and fails.
- The emulator shows the web ACL of a distribution a loopback address as the
  `Host` header, not the host that the viewer sent. `Host_localhost_HEADER` of
  `AWSManagedRulesKnownBadInputsRuleSet` refuses such a host, so Tenka adds an
  override that only counts this rule. In AWS the host is a name of the
  distribution and the rule refuses nothing. `GetWebACL` shows the override. A
  template that states an action for this rule, or excludes it, keeps its choice.
  Web ACLs that a caller creates through the WAF API do not get the override.
  Other rules that read the `Host` header also see the loopback address.
- A logging configuration becomes a resource of type
  `Custom::TenkaWebAclLogging` with the same logical ID and the same physical ID,
  the ARN of the web ACL. If that web ACL already has a logging configuration
  that the stack did not make, the resource fails. Its log destination is stored
  and no request is logged there.
- A pipeline becomes a resource of type `Custom::TenkaPipeline`, and a notification rule
  one of type `Custom::TenkaNotificationRule`. The logical ID, the physical ID and the
  attributes stay the same. A pipeline gets the `aws:cloudformation:` tags of its stack.
  Tenka refuses `DisableInboundStageTransitions` and unknown properties.
- Every `Fn::GetAtt` and `Fn::Sub` that reads the `DomainName` of a distribution
  reads it from an extra resource, `<logical ID>TenkaDomain`, of type
  `Custom::TenkaDistributionDomain`. The answers of the CloudFront API have the
  same name. An update of the origins reads it again. [The browser entry](#names-of-distributions) serves it, so this type
  needs the route `browser.endpoints`.
- Every `Fn::GetAtt` and `Fn::Sub` that reads the `Id` of an IP set, a regex
  pattern set or a rule group of AWS WAF reads it from an extra resource,
  `<logical ID>TenkaId`, of type `Custom::TenkaWafId`. The emulator gives other
  resources the whole reference `name|id|scope` in its place. This applies if a
  policy gives `AWS::WAFv2::WebACL` to Tenka.
- The function of a bucket deployment gets no layer if nothing else in the
  template names the function. Nobody calls it, and the emulator would keep the
  AWS CLI of such a layer in memory, unpacked, for every function. The layer
  versions stay, but hold the code of the function in place of the AWS CLI. A
  layer version with a `LayerName`, or one that anything else in the template
  names, stays as it is.
- A bucket deployment calls Tenka instead of its function. Tenka copies the
  files, removes old ones and invalidates the distribution as the function of
  AWS CDK does. The function must be in the same stack. Directly before a
  request, Tenka asks the emulator's IAM whether the function's role allows it,
  and one decision covers one request, one page of a list, or a batch of at most
  50 uploads or deletions. This check covers the policies of the role. It does
  not read the policy of a bucket or a key, so a `Deny` there has no effect on
  the copy. The deployment fails if its role was deleted since it began, even if a
  new role has the same name. It also fails if a statement for one of its steps has a
  condition whose value Tenka does not know, such as `aws:SourceIp`. A statement
  for other actions or other resources does not count, but one with a policy
  variable in its resource does. The deployment also fails if the emulator
  answers a question about the role or its policies incompletely, if the sources
  or the files exceed 512 MiB, or if its result exceeds the 4,096 bytes that
  CloudFormation accepts.
  A slash at the start of the destination prefix is a part of the keys, so
  `/web` and `web` are two destinations. Only the prefix `/` means none.
  Before it changes a bucket, Tenka reads the sources and refuses what it cannot
  deploy exactly. This includes sources that need one path for a file and for a
  folder, and a marker whose value has an object with more than one key, because
  the prepared template does not keep the order of the keys. It also includes:
  - A flag, such as `Prune`, that is neither a boolean nor the text `true` or
    `false`. The function of AWS CDK reads `"True"` as true for some flags and as
    false for others.
  - A key with a dot segment or with more than 1,024 bytes, and an empty source
    key. Also a source key that ends with a slash if `Extract` is `false` or
    `OutputObjectVersionIds` is `true`, because both need its file name.
  - A name in a source that is longer than 1,024 bytes, or that has a part
    between two slashes of more than 255 bytes, or of more than 251 bytes in a
    source with markers. The function writes every file to a file system first,
    so this includes the files that it does not upload.
  - A pattern in `Exclude` or `Include` that starts with a slash, and a
    destination prefix with `*`, `?` or `[` together with a pattern. `aws s3 sync`
    compares a pattern with whole paths, so such a pattern can select a file in
    the source and not the same file at the destination.
  - An empty list of `DistributionPaths` for a distribution. Leave the property
    out to invalidate everything below the destination prefix.
  - A name in a zip file that is not ASCII and not marked as UTF-8, that contains
    a NUL, or that has another form in a Unicode path field. The function would
    give such a file another key.
  - A line of more than 16 MiB in a source with markers.
  - Metadata whose name HTTP does not allow, or whose value is not printable ASCII
    or has a space at one of its ends. An `expires` must have the form
    `Thu, 01 Jan 2099 00:00:00 GMT`.
- A place is a bucket and a prefix. It belongs to the bucket deployment that
  stored files there last. While a deployment stores its files and removes others
  with `Prune`, no other one stores or removes a file.
- A deployment leaves a place when it moves or ends. If its `RetainOnDelete` is
  `false`, Tenka removes all files at that place, but only if all of this is true:
  - The creation of the deployment succeeded and stored a file at this place. The
    physical ID of the deployment names that place, and an update does not change
    it: the emulator does not roll a stack back by itself if a resource fails after
    an update that returned a new ID. So a deployment that comes back to the place
    of its creation can remove the files there again. Files at any other place
    stay. So do the files of a creation that failed, and all files of a deployment
    whose creation stored none or that the function created.
  - The stack goes forward, or somebody deletes it. A stack that rolls back
    removes no file at a place that a deployment leaves.
  - The old and the new place of a move do not overlap. If one holds the other,
    such as `web` and `web/new`, only `Prune` removes files, and only at the new
    place.
  - The bucket has no tag of AWS CDK, `aws-cdk:cr-owned`, for the place, for a
    folder in it or for a folder around it. As in the function, the tag of
    `website` also counts for `web`. If the whole stack is deleted, its bucket
    still has the tag of the deployment itself, so the files stay, as with the
    function. The role of the function needs `s3:GetBucketTagging` for the bucket.
  - No object at the place was stored after the running stack operation began. A
    list counts whole seconds, so the second in which it began counts too.

  Otherwise all of these files stay, and the log of the simulator says why. It
  names the stack and the deployment, but not the place. Remove the files that
  stay yourself before you delete their bucket.

  The last two conditions do not show another deployment that stored its files in
  a bucket without these tags before the operation began. AWS CDK sets the tags if
  the bucket is in the same app. Keep `RetainOnDelete` at its default if two
  deployments share a place in any other bucket.
- A move stores the new files, reads their versions and invalidates the
  distribution before it removes a file at the place that it leaves. So a failure
  of one of these steps removes none there, unless `Prune` did at a new place that
  holds the old one. If `DistributionPaths` covers the old place, the cache can
  take an old file again before the removal.
- If a rollback brings a deployment back to a place, `Prune` has no effect there,
  because another deployment can have stored files at the place since.
- A deployment whose creation succeeded without a file still invalidates the
  distribution when it ends.

The emulator sends the requests for these resources to the topic and queue named
`tenka-provision`. Keep a simulator running until the stack operation finishes.
A stack waits for an answer for its `ServiceTimeout`, or for one hour. That time
goes on while no simulator runs. It includes the wait for an earlier request of
the same resource, the work and the sending of the answer. The work ends after at
most five minutes. It leaves 12 seconds for the answer, or half of the time if
that is less. In each region, up to 16 requests are answered at the same time.
The queue can deliver a request again, so Tenka keeps its answer. If Tenka keeps
1,024 answers whose messages it could not delete, a new request waits in the queue.
Only one bucket deployment of all regions reads, stores or removes files.
After a restart, the simulator looks for the queue of a region when it receives
the first request that describes or lists stacks there. It repeats the look until
the emulator says clearly whether the queue exists. A client that polls
`DescribeStacks` or `DescribeStackEvents` is enough. Without such a request, the
stack goes on waiting.
The policies of the topic and the queue let only CloudFormation send a request
and only the local operator read one. Before each call that can make a stack
send a request, Tenka creates the missing parts and checks the subscriptions of
the topic:

- `CreateStack`, `UpdateStack`, `ExecuteChangeSet`, `DeleteStack`,
  `RollbackStack`, `CancelUpdateStack` and `ContinueUpdateRollback`, if one of
  these three is in the new template, in the template that the stack has now or in
  the one of the change set. Tenka reads the last two as the local operator.
- Each of these calls except `CreateStack`, if the status of the stack is neither
  `REVIEW_IN_PROGRESS` nor ends with `_COMPLETE`. An update that failed or still
  runs can have left a resource that is in no template any more. So here the topic
  and the queue can also appear for a stack that has none of these three.

Tenka refuses the call, also a deletion, and the stack does not change if the
queue has no subscription with raw message delivery, if somebody else subscribed,
or if the emulator does not return this status and these templates. Delete a wrong
subscription, then try again. A call for another stack needs no queue.
`CreateChangeSet` and a template that Tenka refuses do not touch it.
Tenka also refuses a request without the seal that it wrote into the template of
the stack, and a request from before the operation that runs now.

CloudFormation creates each resource with the permissions of the stack's service
role, or else of the caller. Tenka holds its own work for the stack to the same
permissions.

| Work | Permission |
| --- | --- |
| MFA policy | `cognito-idp:SetUserPoolMfaConfig` on the user pool |
| Tags of a scalable target | `application-autoscaling:TagResource` and `application-autoscaling:UntagResource` on the target |
| Function URL | `lambda:CreateFunctionUrlConfig`, `lambda:UpdateFunctionUrlConfig` and `lambda:DeleteFunctionUrlConfig` on the function. Tenka states `lambda:FunctionUrlAuthType`. |
| Changed settings of a web ACL | `wafv2:UpdateWebACL` on the web ACL and on each IP set, regex pattern set and rule group that its rules name. Tenka does not check managed rule groups, because a rule does not state their ARN. |
| Changed indexes of a table | `dynamodb:UpdateTable` on the table |
| Changed responses of a method | `apigateway:GET` on the method and the API’s `/deployments` and `/stages` collections, `apigateway:PUT` and `apigateway:DELETE` on the method and integration responses, `apigateway:POST` on the API's deployments and `apigateway:PATCH` on its stages. Changing request templates or passthrough behavior on a managed method also needs `apigateway:PATCH` on the method’s `/integration` ARN. To remove obsolete snapshots, Tenka also needs `apigateway:DELETE` on each snapshot's deployment ARN (`arn:aws:apigateway:REGION::/restapis/API_ID/deployments/DEPLOYMENT_ID`). |
| Pipeline | `codepipeline:CreatePipeline`, `codepipeline:UpdatePipeline`, `codepipeline:DeletePipeline`, `codepipeline:TagResource` and `codepipeline:UntagResource` on the pipeline, `iam:PassRole` on its role and `codestar-connections:PassConnection` on its connections. `RestartExecutionOnUpdate` also needs `codepipeline:StartPipelineExecution`. |
| Notification rule | `codestar-notifications:CreateNotificationRule`, `codestar-notifications:UpdateNotificationRule`, `codestar-notifications:DeleteNotificationRule` and `codestar-notifications:TagResource` on the rule. The policy of the topic must allow `codestar-notifications.amazonaws.com` to publish. |
| Logging of a web ACL | `wafv2:PutLoggingConfiguration`, `wafv2:GetLoggingConfiguration` and `wafv2:DeleteLoggingConfiguration` on the web ACL, and [the permissions for its destination](https://docs.aws.amazon.com/waf/latest/developerguide/logging-destinations.html) |

The local operator needs no permission. Tenka finds the caller in the
emulator's CloudTrail records. It can evaluate a role session that was assumed
through the simulator without a session policy, session tags or MFA. For any
other session, give the stack a service role. Otherwise the work fails.
CloudTrail does not relate `ExecuteChangeSet`, `ContinueUpdateRollback` and
`DeleteStack` to an operation. If one operation follows another within about 30
seconds, the callers of both need the permission.

Everybody who may read the events of a stack can read why a request failed. The
reason names the operation, the property and the kind of error, but no value of
the template and no message of the emulator.
A simulator that starts without these statements still answers the requests of
stacks from an earlier policy. A template that such a policy prepared can come back
in a `CreateStack` or `UpdateStack`. So this simulator also reads the
`TemplateURL` of these two calls, with the caller's own credentials, and refuses the
call if it cannot read the object. Every template with the word `TenkaSeal` as a key
or a value counts as one that Tenka prepared. So does one that Tenka cannot read, if
it has this word or a backslash. Before such a call, Tenka prepares its queue.
After you change the owner of a type, the next update of a stack uses the new
owner. An update with `UsePreviousTemplate` keeps the earlier changes, except in a
stack with [a container image](#run-functions-with-a-container-image), a CodeBuild
project whose numbers or booleans come from parameters, a table with an index helper,
or [REST API methods](#change-the-responses-of-a-method-that-exists), if it states
the value of a parameter.
To change the owner of `AWS::Lambda::Url`, `AWS::WAFv2::LoggingConfiguration`,
`AWS::CodePipeline::Pipeline` or `AWS::CodeStarNotifications::NotificationRule`,
create the stack again.
`AWS::WAFv2::WebACL`, `AWS::DynamoDB::Table` and `Custom::TenkaMethodResponses` stay
with Tenka once an update has changed the settings of a web ACL, the indexes of a table
or the responses of a method. With another owner, the next update of the stack is
refused.
A bucket deployment that already exists changes its owner only if
`RetainOnDelete` is left out or `true` in the present and in the new template.
Otherwise the end of the old deployment could delete the files of the new one,
and the update is refused. So is one with the text `"True"`, which the function
reads as `false`. Set `RetainOnDelete` to `true`, update the stack with
the earlier policy, and then change the policy.
To check this and the MFA policy, Tenka reads the present template of the stack
as the local operator. It does so for an update whose template generates
resources, or has a bucket deployment, a web ACL, a table or a user pool that can lack
an MFA property. A simulator without these statements does it for every update that
brings a template. Only a complete answer that repeats the name of the stack and
says that it does not exist means that there is no such template. After any other
error, or a present template that is cut or damaged, the update is refused.

### Hosted zones that exist already

Amazon Route 53 chooses the ID of a hosted zone. A template that names a zone of
your AWS account therefore fails in the emulator with `NoSuchHostedZone`, and you
cannot create a zone with that ID. State the zone at the start of the simulator:

```sh
--hosted-zone Z0123456789EXAMPLE=apps.example.com
```

The flag can be repeated. It needs `route53` and `cloudformation` in the AWS Emulator
and a policy that lets Tenka provision a type. At the first use, Tenka creates a
public hosted zone with this name in the emulator, which gives it another ID. Tenka
then translates between both:

| Place | ID |
| --- | --- |
| Template and parameter values of `CreateStack`, `UpdateStack` and `CreateChangeSet` | The stated ID becomes the emulator's, wherever it is a whole word |
| Request for Route 53 | The stated ID becomes the emulator's, in the path, the query and the body |
| Answer of Route 53 | The emulator's ID becomes the stated one, unless the request names the emulator's |
| `GetTemplate` | Your own text |

Everything that comes from a template, such as an environment variable, an output, a
parameter in Systems Manager or the resource of an IAM policy, therefore has the emulator's ID. A
request with it works, too. Policies that you write without CloudFormation, and requests
that a function sends to the emulator, must name the emulator's ID.
Tenka creates no records in the zone apart from those that Route 53 itself makes. The
name does not resolve outside the simulator.

### Records with the same name

The emulator's CloudFormation takes the name of a record set for its whole identity. A
stack with an `A` and an `AAAA` record of the same name therefore fails with `already
exists in stack`. Amazon Route 53 does not distinguish upper and lower case, so Tenka
changes the case of some letters, for example `Portal.example.com`. Which ones depends
only on `Type` and `SetIdentifier`. An `A` or `CNAME` record without `SetIdentifier`
keeps its spelling.

Route 53 stores and returns the name in lower case. `GetTemplate` returns the original
text. The physical ID of the resource and its `Ref` have the changed spelling. The
emulator still refuses two records of one stack that have the same name, type and
`SetIdentifier` in different hosted zones, and records whose name comes only from a
parameter or another resource.

### Token endpoints of user pool domains

A function in the AWS Emulator cannot reach a user pool domain by its name, but
it can reach the same endpoints under the host of the Cognito API. The layer
`tenka-node-compat`, and `tenka-node-egress` which contains it, send these two
requests there:

| The function calls | The layer sends it to |
|---|---|
| `https://<domain>.auth.<region>.amazoncognito.com/oauth2/token` | `https://cognito-idp.<region>.amazonaws.com/<domain>/oauth2/token` |
| `https://<domain>.auth.<region>.amazoncognito.com/oauth2/revoke` | `https://cognito-idp.<region>.amazonaws.com/<domain>/oauth2/revoke` |

This works with `fetch` and `https.request`. It needs no flag and no policy
statement beyond the layer itself. A query, the method and the body stay as they
are. A `Host` or `X-Amz-Target` header is left out. `response.url` of `fetch`
stays the address that the function asked for.

The emulator's runtime drops the `Authorization` header of these requests. So:

- A client with a secret cannot use `Authorization: Basic`. Put `client_id` and
  `client_secret` in the body instead.
- `/oauth2/userInfo` is not sent, because its access token travels in that
  header. It fails as before.

Also note:

- A domain that the emulator does not have fails with `ENOTFOUND`, as before.
- Other paths, ports and plain HTTP fail as before. So does a host name with
  upper-case letters.
- A user and password in the URL are ignored.
- The emulator may answer for a domain even if `<region>` is not the region of
  its pool.
- The layer tries the function's own address first. A runtime that serves the
  domain itself gets the request unchanged.
- Python functions, for example with `urllib`, and functions with a container
  image get none of this. Neither does a function that gets no layer.
- A function gets the new layer when its stack is created or updated.

### Requests of a browser that a function forwards to a function URL

The AWS Emulator refuses a request with `Sec-Fetch-Site: cross-site`, because a
page of another site must not reach it. It does so for the requests of a function
too, so a function that forwards the headers of its visitor gets a 403 from a
function URL. AWS gives this header to the function and does not check it.

The same layer therefore puts the value `none` before the visitor's own values,
when a function sends such a request to a function URL. The function behind
the URL receives `none,cross-site`, and can still refuse another site. It
receives the same if the request has an `Origin` and no `Sec-Fetch-Site`. A
request whose first value is `same-origin` or `none` stays as it is, and so does
every request to another address. A signature that covers `Sec-Fetch-Site` is
refused.

The emulator gives a function URL a port of its own, such as
`https://127.0.0.1:44959/_aws/lambda-url/<id>/`. It serves the function without
this path too, for code that keeps only the host of a function URL. The layer
therefore treats every HTTPS address with a port of `127.0.0.1` or `localhost`
as one.

### Streams in a Node.js function

`tenka-node-compat` also repairs `stream`, `stream/promises`,
`stream/consumers` and `events` for the whole function. The emulator's runtime
reads some sources only once, reports `finish` before the last write is done and
loses errors, so a pipeline could end early and look complete. The layer gives
the runtime's stream classes the methods of Node.js, and streams from `http`
and `zlib` get them too. The expected results of its tests come from Node.js 24.

These parts work as in Node.js:

- `pipeline` and `finished`, with a callback or a promise. A pipeline takes
  streams, iterables, generator functions, an async function as its last step,
  one array of steps, and the options `signal` and `end`.
- `Readable.from`, `for await`, `iterator`, `compose`, and `toArray`, `map`,
  `filter`, `forEach`, `flatMap`, `reduce`, `some`, `every`, `find`, `take` and
  `drop`.
- `read(n)`, `unshift`, `setEncoding`, `pipe`, `highWaterMark`, `cork`, `writev`,
  `final`, `drain`, `destroy`, `construct`, `autoDestroy` and
  `Symbol.asyncDispose`, which `await using` calls.
- `compose`, `addAbortSignal`, `Duplex.from`, `isReadable`, `isErrored`,
  `isDisturbed` and `getDefaultHighWaterMark`.
- The functions of `stream/consumers`, `events.once` and `events.on`. An ES module
  gets the consumers as the default export: `import consumers from
  "node:stream/consumers"`. The emulator finds no single names in a module of a
  layer, so `import {text} from "node:stream/consumers"` fails.

These parts are missing or differ:

- `finished`, `pipeline`, `compose`, `addAbortSignal` and `Duplex.from` refuse a
  web stream with an error that names it. Only the first step of a pipeline can
  be a `ReadableStream`. `Duplex.from` refuses a `Blob`.
- Of the classes, only `Readable` has `fromWeb` and `toWeb`, from [the Fetch
  API](#the-fetch-api-in-nodejs-functions). `stream.duplexPair` does not exist.
  Code can inherit from the `stream` module with `util.inherits`, as
  `jsonwebtoken` does, and use it with `instanceof`. The module is no function,
  so `class X extends stream` and `new stream()` fail: use `stream.Stream`.
  Other functions of `events`, such as `getEventListeners`, do not exist either.
- The runtime's `Buffer` and `TextDecoder` can write more replacement characters
  than Node.js for bytes that are no UTF-8.
- A stream that fails and has no `error` listener ends the invocation, as in
  Node.js. The bare runtime ignores such an error, and still does so when code
  calls `emit("error")` itself.
- The order of events can differ when code writes to a stream after its end or
  changes its listeners while data arrives.
- A runtime whose streams already wait for a slow sink, or that builds them in
  another way, keeps its own classes.

### Public keys in Node.js functions

The Node.js runtime of the emulator has no public keys in `crypto`. The layer
`tenka-node-compat` adds them, so a function can check a token of a user pool or
sign one itself. The results and the usual error codes are those of Node.js.

| Part | What works |
|---|---|
| Keys | `createPublicKey`, `createPrivateKey`, `createSecretKey` and `KeyObject`, from and to JWK, PEM and DER (`spki`, `pkcs1`, `pkcs8`, `sec1`). `createPublicKey` also reads a certificate |
| Signatures | `createSign`, `createVerify`, `sign` and `verify` with RSA (PKCS #1 v1.5 and PSS), ECDSA (P-256, P-384 and P-521, `der` and `ieee-p1363`) and Ed25519 |
| Certificates | `X509Certificate` with its names, dates, serial number, fingerprints, alternative names, `ca`, `publicKey`, `verify` and the text forms |
| WebCrypto | `importKey`, `exportKey`, `sign` and `verify` of `crypto.subtle` for RSASSA-PKCS1-v1_5, RSA-PSS, ECDSA and Ed25519. HMAC and digests stay those of the runtime |
| Digests | `crypto.hash`, and MD5, SHA-1, SHA-256, SHA-384 and SHA-512 in signatures |

- These parts throw an error that names them: encrypted private keys, key
  generation, key agreement, public key encryption, `scrypt`, other curves, keys
  that are only for RSA-PSS, other digests, and the parts of a certificate that
  the table does not list.
- The layer refuses some inputs that Node.js accepts, such as a private key of a
  curve whose number is out of range, or a PSS signature that is shorter than
  the modulus.
- The code is JavaScript and its time depends on the secret values. It is for
  tests on your computer. Do not use it with a key that protects something.
- A function loads this code when it first uses one of these parts. An ES module
  that imports `node:crypto` loads it at its start, which takes about 6 ms.

### Change a web ACL that exists

The emulator's CloudFormation creates a web ACL and then refuses every change of
its properties. If a policy gives `AWS::WAFv2::WebACL` to Tenka, an update can
change the rules, `DefaultAction`, `VisibilityConfig`, `Description` and every
other setting that `UpdateWebACL` takes. The web ACL keeps its ARN and its ID.

The first update that changes a web ACL adds a resource with the name
`<logical ID>TenkaSettings` and the type `Custom::TenkaWebAclSettings`. It sets
the new settings through the WAF API of the emulator. For the emulator's
CloudFormation the web ACL keeps the properties of its creation, with constants in
place of parameters, conditions and the ARNs of other WAF resources. The extra
resource stays until the web ACL ends, also if its first settings come back.
`GetTemplate` returns the original text. If the update is refused or fails later,
the web ACL gets its earlier settings again.

Another `Name` or `Scope` makes a new web ACL, as in AWS. These changes are
refused, and the web ACL stays as it is:

- Another value of `Tags`. `UpdateWebACL` does not change tags.
- The removal of a resource that the properties of the creation name, if it is
  not an IP set, a regex pattern set or a rule group.
- Any change, if the properties of the creation read the `Id` of such a resource and
  not only its `Arn`.
- A property that the emulator does not know. Its WAF API drops such a property
  without an error, so Tenka reads the web ACL again after each change.
- The first change of a web ACL in an update with `UsePreviousTemplate`. Send the
  template again.
- Another value of a function that Tenka does not evaluate in the properties of
  the creation. This includes the `Ref` of a parameter with `NoEcho`, of a list
  or of a parameter from Systems Manager. Also `Fn::ImportValue`,
  `Fn::FindInMap` and an attribute of a resource outside WAF. Here the emulator
  compares the values and refuses the change.

A change that somebody makes through the WAF API stays until the next update that
changes the settings in the template. That update replaces it.

### Change the indexes of a table that exists

The emulator's CloudFormation creates a table with its global secondary indexes and
refuses every later change of them. If a policy gives `AWS::DynamoDB::Table` to Tenka, an
update can create, delete and change an index. The table and its items stay.

The first such update adds the resource `<logical ID>TenkaIndexes` of the type
`Custom::TenkaTableIndexes`. It changes the indexes through the DynamoDB API of the
emulator. For the emulator's CloudFormation the table keeps the indexes of its creation.
The table waits for the extra resource, so whatever depends on it finds the new indexes
active. The extra resource stays until the table ends, also if the first indexes come
back.

- As in AWS, one update can create or delete one index of a table, and it can change
  only the capacity of an index that stays.
- `AttributeDefinitions` moves together with the indexes. `ContributorInsightsSpecification`
  and `ResourcePolicy` of an index cannot change. Such an update is refused.
- An update that changes the key, the name or the local secondary indexes of a table
  replaces it. The emulator does that alone.

### Update stacks with long API paths

The emulator creates a REST API whose paths have more than three parts, such as
`/desks/{deskId}/loans/{loanId}`. It then refuses every update of that stack,
because it looks for the parent of a deep part with an ID that is not the
parent's. An update works if such a part names its parent by the physical ID.

If a policy gives `AWS::ApiGateway::Resource` to Tenka, an update gets these IDs.
The emulator still makes every part. From the fourth part on, Tenka writes the
physical ID of the parent in place of `Ref`, if the update leaves that parent and
every part above it as they are. A part whose parent changes keeps its `Ref`, so
the emulator makes it anew. `GetTemplate` returns the original text.

Tenka names only a parent that is in the template of the stack before and after
the update. That parent has no condition, a constant `PathPart`, and an API from
the same template. Below any other parent the emulator still refuses the update.
So it does if the template comes with `UsePreviousTemplate`.

A template that is sent again without a change stays without a change. The first
update after the creation can contain only the new form of these references if
it states the value of a parameter, or if the template has characters outside
ASCII. It changes no resource.

### Change the responses of a method that exists

The emulator's CloudFormation creates a REST API method with its responses. If the method
has some, a later update that adds one or changes a header of one ends with `Response
already exists for this resource`. An update that removes one is refused, too. If a policy
gives `Custom::TenkaMethodResponses` to Tenka, as the default policy does, an update can
add, change and remove responses of a method and of its integration, for every type of
integration. The stack can come from an earlier version of the simulator.

The first such update adds the resource `<logical ID of the API>TenkaResponses` of the type
`Custom::TenkaMethodResponses`. It changes the responses through the API Gateway of the
emulator. For the emulator's CloudFormation each method keeps the responses of its
creation. A method enabled for the first time by a condition starts with the
responses in the new template. The extra resource stays until the API ends,
even if the stack removes the last method.

A deployment captures the methods at creation. CloudFormation creates new deployments
before the helper changes the responses. The helper therefore takes a new snapshot for
each new deployment after applying the responses. All stages that use that deployment
share the snapshot, even if a stage is added later. Changing a response without creating
a deployment leaves the stage responses unchanged.

- The stage can report a different deployment ID from the stack. The description of
  the snapshot identifies the original deployment and its generation.
- The stack keeps the first deployment of each stage even when the template removes
  it. A stage or deployment that a condition previously excluded is new when the
  condition first allows it. Tenka resolves the retained deployment's parameters
  and conditions against the previous stack. Tenka refuses the update if it cannot
  evaluate the stage or deployment condition, if the new template reuses the
  retained ID for another resource or parameter, or if a reference still needs
  a name that the new template removes.
- Before writing, the helper checks that the named stages exist and that the stack
  can delete obsolete copies. It keeps the previous snapshots for rollback.
  An update rollback restores the earlier responses and stage deployments and
  removes only unused copies from the failed update. It leaves older snapshots
  for the next update, so a denied cleanup does not block recovery.
- For a method already managed by the helper, Tenka applies changes to
  `RequestTemplates` and `PassthroughBehavior` through `UpdateIntegration` if the
  other integration settings stay the same. This preserves the integration responses
  even if another method fails before the helper runs. A change to another setting
  such as `Uri` still makes CloudFormation replace the integration. In that case an
  early rollback can reset the integration responses to their initial values. The
  deployed stage keeps serving its snapshot. An update with a new deployment
  reapplies the responses.

The API must be in the same template, and the method must name it with `Ref`. Tenka leaves
every other method to the emulator. Give each stage its own `AWS::ApiGateway::Stage`
resource. Tenka refuses an inline `StageName` on a deployment or a canary deployment.
Use `Ref` or `Fn::GetAtt` with `DeploymentId` for the stage. Tenka can select a branch of
`Fn::If` for the deployment or the integration when the condition is known. An unresolved
deployment or managed integration stops preparation.

A parameter change with `UsePreviousTemplate` can trigger the same preparation. If
the prepared template changes and exceeds 51,200 bytes, send it with `TemplateURL`.
The helper properties for one API can have up to 256 KiB.

If a policy gives whole methods to Tenka, as below, it changes their responses there.

### Update API Gateway methods

After replacing a path, the AWS Emulator 1.0.1358 can roll back the next update of
a stack, even a change to an unrelated topic. For a REST API with mock
integrations, give Tenka the
[methods](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-apigateway-method.html)
in the policy selected by `--aws-delegation-policy`. The following two rules
extend a policy that otherwise permits the AWS Emulator to provision resources.

```cedar
forbid (principal == Emulator::"aws", action == Action::"provision",
        resource == ResourceType::"AWS::ApiGateway::Method");
permit (principal == Emulator::"tenka", action == Action::"provision",
        resource == ResourceType::"AWS::ApiGateway::Method");
```

Keep the stack, the API and its resources in the AWS Emulator. For deep paths
use the `AWS::ApiGateway::Resource` rules above as well. Create the stack with
the selected policy. To return method handling to the AWS Emulator, delete the
managed stack, remove the two rules and restart with the updated policy before
creating a new stack. Switching an existing method between owners is unsupported.

Tenka replaces each method in the submitted template with a sealed
`Custom::TenkaApiGatewayMethod` resource. `GetTemplate` returns the original
template. The callback checks the stack, then uses the emulator's API Gateway
REST API. The physical ID is the method ARN,
`arn:aws:apigateway:REGION::/restapis/API/resources/RESOURCE/methods/VERB`.
A change of address creates a method at the new address. At the same address,
Tenka compares [GetMethod](https://docs.aws.amazon.com/apigateway/latest/api/API_GetMethod.html)
with the previous settings. It avoids adding responses that are already present.
[PutIntegration](https://docs.aws.amazon.com/apigateway/latest/api/API_PutIntegration.html)
resets the integration responses on this emulator. Tenka writes the desired
responses again, then reads the method back before reporting success.

The stack role or caller needs `apigateway:GET` on the method and the corresponding
`apigateway:PUT`, `apigateway:PATCH` and `apigateway:DELETE` permissions for the
changes and their cleanup. These include the affected method responses
(`/responses/CODE`), integration (`/integration`) and integration responses
(`/integration/responses/CODE`). A partial update attempts to restore the
previous settings. Separate REST calls can become visible during an update and
an unavailable emulator can prevent recovery.

The supported properties are bounded as follows.

* `RestApiId` and `ResourceId` must directly reference the REST API and a non-root
  resource in that same stack. The HTTP method must be a literal GET, POST,
  PUT, DELETE, PATCH, HEAD, OPTIONS or ANY. Set `AuthorizationType` to `NONE`.
  `ApiKeyRequired` is optional.
* Use an [integration](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-properties-apigateway-method-integration.html)
  of type `MOCK`. Supported settings are `RequestTemplates`, `PassthroughBehavior`
  and `IntegrationResponses`. A response may have `SelectionPattern`,
  `ResponseParameters` and `ResponseTemplates`. A method response can declare
  `ResponseModels` and `ResponseParameters`.
* Each response list holds up to 16 unique status strings from 100 through 599.
  Each integration response must have a method response with that status.
  Maps have up to 64 entries. Submitted method properties must fit in
  64 KiB. The resolved callback properties have a separate 128 KiB limit
  to allow for the service token, seal and reference expansion.
  Settings other than the two references must be literal. Unsupported properties
  fail validation. This option covers stack configuration only.

Run `python3 test/e2e/apigateway_methods.py /absolute/path/to/emulator/port`
against a disposable local emulator with telemetry off. The test uses two
policies, reads the methods through the SDK and deletes the stacks.
`formal/GatewayMethods.tla` checks a finite example with two paths.

### Builds that a state machine starts

Give `AWS::StepFunctions::StateMachine` and the service `codebuild` to Tenka. A
task that starts a build then becomes the
[activity](https://docs.aws.amazon.com/step-functions/latest/dg/concepts-activities.html)
`tenka-builds` in the emulator. Tenka is the worker of that activity. It starts
the build and answers the task with the same result as Step Functions: the build
in `$.Build`, or `States.TaskFailed` with the build as its cause. `Catch`,
`Retry`, `ResultPath` and `TimeoutSeconds` work as in any task.

- The state machine's role needs `codebuild:StartBuild` for the project. Tenka
  asks the emulator's IAM. It reads the role from the execution that the task
  names, after the history of that execution confirms that the task is its own.
- When an execution stops or a task times out, Tenka stops the build within
  about 20 seconds if the role allows `codebuild:StopBuild`.
- When the simulator stops during a build, the task fails with
  `States.HeartbeatTimeout` after 60 seconds. Tenka does not run the build
  again, because a repeated build could repeat its effects. Use `Retry` if yours
  can run twice.
- The definition must be in the template, as `DefinitionString` or `Definition`.
  Tenka does not read `DefinitionS3Location`, and it cannot start a build from a
  task that uses JSONata. Each value that CloudFormation fills in must be inside
  a JSON string.
- A role that trusts `codebuild.amazonaws.com` also trusts this simulator's own
  user in the emulator, so that Tenka can run a build with the role.
- `DescribeStateMachine` returns the changed definition, and the history shows an
  activity in place of the CodeBuild task.

In a filter such as `$.items[?(@.Name==first)]`, Step Functions accepts text
without quotes. The emulator does not, so Tenka adds them.

The emulator creates every other resource itself and keeps the order,
rollback, update and deletion of the stack. If the template needs none of
these changes, the request passes through as it is. When the emulator gains a
missing feature, delete the two statements.

What `GetTemplate` returns depends on the `TemplateStage` and on the stack:

| Stack | No stage, or `Original` | `Processed` |
|---|---|---|
| Tenka changed the template | Your original text | What the stack has: the changed template after its transforms, with the extra resources of Tenka |
| The [resource providers](#cloudformation-resource-providers) divide the stack | Your original text | Refused |
| Any other stack | The answer of the emulator | The answer of the emulator |

The changed template carries your text, sealed with the operator's key of the
emulator. A transform, such as `AWS::LanguageExtensions`, makes another text of the
changed template. A question without a stage then reads the stage `Original`, too,
with the credentials of its caller.
A template that needed no change comes back as the emulator returns it, with a
question mark in the place of each character outside ASCII. The requests of a
stack have a seal of the same key. If you replace that key, `GetTemplate` returns
the changed template, and Tenka refuses the requests of existing stacks: their
resources of the three kinds above cannot be updated, rolled back or deleted.
Before you replace the key, finish or delete these stacks. A template that names content neither
emulator has, or that contains a nested stack, fails before the stack is
created. So does a template with a repeated key, which two parsers can read
differently, one whose `Metadata` is not an object, JSON with bytes that are not
UTF-8 or with half of a surrogate pair, such as `\ud800` alone, and YAML that has
no exact JSON form: anchors, aliases, merge keys, several documents, and tags such as
`!!set` or `!!binary`. JSON with a comment is YAML. Tenka also refuses YAML that
it cannot read, even if the emulator can, such as the directive `%YAML 1.2` or the
escape `\/` in a template with a comment. A plain number that JSON would change,
such as `010` or `1.50`, stays text, as in CloudFormation. A template that needs
more than 51,200 bytes after the change also fails. Pass that one with
`TemplateURL`. In a stack that the
[resource providers](#cloudformation-resource-providers) divide, Tenka changes
the part that goes to the emulator, and only a template within that limit works.

A simulator that delegates CloudFormation checks the form of every request for it
before it reads anything, with or without these statements. No parameter may be
repeated. `CreateStack`, `UpdateStack` and `CreateChangeSet` must name one stack
and at most one of `TemplateBody`, `TemplateURL` and `UsePreviousTemplate`.

A `TemplateURL` object is read with the caller's own credentials. The changed
copy is stored next to it, with `.tenka-` and a digest added to the key. The
simulator writes that copy, the policy copies and the layers with its own
credentials, before the emulator decides whether the caller may change the
stack. A role that can read a template can therefore cause such a copy even if
it cannot deploy. The copies hold only Tenka's policy documents, your zip files
and the template the role just read.
If a template needs no change, the emulator reads your object itself, after Tenka
has checked it. Do not replace the object of a `TemplateURL` while a request uses it:
the stack could then get a template that Tenka has not checked.
Deleting the stack leaves the copy, the copied policies and the layers in
place.

## The Fetch API in Node.js functions

In the Lambda runtime of the AWS Emulator, `Response` has no `body`. Code such as
`new Response(response.body, response)` then sends an empty body, and no error
tells you. The layer `tenka-node-compat` replaces the API with one that behaves
like Node.js 24. It changes nothing in a runtime whose `Response` has a `body`.

The layer adds:

- `ReadableStream` with its default reader, `for await`, `tee`, `cancel` and
  `ReadableStream.from`. A source is asked for more only while the queue has
  room. `CountQueuingStrategy` and `ByteLengthQueuingStrategy` are there too.
- `Request`, `Response`, `Headers` and `FormData`, with the checks and the
  `Content-Type` of Node.js. A body can be read once, and `clone` copies it.
- `fetch` with redirects, `gzip`, `deflate` and `br` bodies, and `signal`.
- `Blob.stream`, `Readable.toWeb`, `Readable.fromWeb` and the module
  `node:stream/web` with these classes. An ES module gets them with
  `require` or as the default export: `import web from "node:stream/web"`. The
  emulator finds no single names, such as `import {ReadableStream} from
  "node:stream/web"`, in a layer, so that import fails. The global
  `ReadableStream` works everywhere.

These raise an error that names them:

- `pipeThrough`, `pipeTo`, `"byob"` readers and `autoAllocateChunkSize` of a
  stream.
- The options `integrity` and `referrer` of `fetch`, an address that starts with
  `blob:`, and an answer in the encoding `zstd`.

These differ from Node.js:

- There is no `WritableStream` and no `TransformStream`.
- `fetch` reads the whole request body before it sends it. It returns when the
  whole answer is there, so an answer that never ends gives no response. If an
  answer breaks off, `fetch` itself fails and not only the reading of the body.
- Bytes that are not UTF-8 can give more replacement characters.
- An IP address that is written in another form, such as `127.1` or `[0::1]`,
  stays as it is in `url`.
- `console.log(response)` shows no fields.

## Let functions reach selected hosts

A Lambda function in the AWS Emulator reaches no host outside the emulator. If
Tenka may `provision` `AWS::Lambda::Function`, you can select hosts that its
Node.js functions may call over HTTPS. Without these flags, Tenka sends nothing
to such a host. The same layer carries requests for services of Tenka, and requests
for which Tenka [evaluates a condition](#conditions-of-a-roles-policies).

```sh
--aws-lambda-host api.github.com=direct \
--aws-lambda-host graph.microsoft.com=https://127.0.0.1:9443 \
--aws-lambda-host-ca /path/to/ca.pem
```

- `direct` sends the requests to the real host over the internet, with the
  credentials that the function puts in them.
- For a local Entra directory, use [`--entra-directory`](#a-local-entra-directory)
  instead. It needs no address and no CA file.
- `https://127.0.0.1:<port>` sends them to a local service, which receives this
  address as `Host`. The file in `--aws-lambda-host-ca` certifies all local
  addresses. It is not used for `direct`.
- Each flag names one host. AWS host names are refused, because one of the two
  emulators answers for them. The port is always 443.
- `*=direct` stands for every other public host. There are no other wildcards. It
  leaves out:
  - the names under the domains of AWS, such as `amazonaws.com`, `on.aws` and
    `cloudfront.net`, and with them those of user pools and of distributions
  - `graph.microsoft.com` and `login.microsoftonline.com`, if a local Entra directory
    answers for them
  - names that lead to an address of this computer, or to one that the internet does
    not route, such as those of private networks

`fetch`, `https.request` and clients that use them, such as a bundled AWS SDK,
work without a change to the function. For a host that is not selected, the
function gets the same error as before. Tenka does not follow a redirect. `fetch`
in the function follows it, and the new host must be selected too.

The same path carries a function's SDK requests to [a service that Tenka serves
for roles](#services-that-tenka-serves-for-roles). If the policy gives such a
service to Tenka, it needs no `--aws-lambda-host`.

### How a request travels

The layer `tenka-node-egress` takes the place of `tenka-node-compat`. Deploy the
stack after you add the first host. Functions read the list of hosts once a
minute, so later changes need only a restart of the simulator.

The function sends the request to the queue `tenka-egress` with the credentials
of its role. Tenka deletes the message, sends the request and puts the
answer in a queue that belongs to one execution environment of the function.
Request bodies above 375 KB and response bodies above about 750 KB go through the
bucket `tenka-egress-<account>-<region>`. Tenka deletes a request body before it
sends the request, and a response body after one minute.

The emulator enforces who may use them. A function can send messages, read its
own answers, store its own request bodies and read its own response bodies. This
also holds for a role that allows every action, because the policies of the
queues and the bucket deny everything else. Tenka takes the identity of the
function from SQS and not from the message. The roles of the functions stay as
they are.

Any session of a role in the account can send a message, but Tenka serves only
functions. The session must have the name of a function in the same Region, and
the function or one of its published versions must have the role of the session.
Tenka ignores other messages. If a session with a session policy, tags or MFA was
assumed through the simulator under the name of a function, Tenka refuses the
requests that the function sends until one minute after the session ends. Tenka
does not know a session that was assumed directly at the AWS Emulator or before
the simulator started, so do not let others assume the role of a function there.

### Limits

- Python functions get no access. A Node.js function that keeps its layers, as
  described above, gets none either.
- A request body and a response body can each have up to 6 MiB.
- Tenka waits up to 45 seconds for a host, and the function up to 60 seconds for
  Tenka. Each region handles 16 requests at a time.
- The emulator allows 256 calls in one invocation. A small request uses two of
  them, and a long wait up to about 20. The function's own AWS SDK shares this
  number.
- While a function waits, its timers run with a delay of 1 second, and of up to 5
  seconds when the wait is long. A timeout for the request is late by as much.
- A request can be lost when the simulator stops. Tenka never repeats a request
  that can change something, such as a `POST`.
- HTTP proxies from the environment are not used.

To return to the emulator alone, remove the flags and give
`AWS::Lambda::Function` back to `aws`. Tenka then forwards the template as it is,
and new functions get no layer. A function that exists keeps the layer after an
update, because the emulator keeps settings that a template no longer names. It
reaches no selected host, because the simulator empties the list when it stops.
To remove the layer, create the stack again. If the template has no layers and
variables of its own, one update with `"Layers": []` and
`"Environment": {"Variables": {}}` does the same. The queues and the bucket stay
in the emulator.

## ZIP functions in the AWS Emulator

A ZIP function stays in the emulator even when `--aws-lambda-engine` is set.
Tenka decides from the deployment package, so installing an engine or updating a
stack cannot silently switch the runtime of a ZIP handler. For the Node.js and
Python runtimes described above, Tenka can supply compatibility layers during
stack preparation. A missing API does not trigger a retry in a container.

For example, the Node.js layer adds the [Buffer](https://nodejs.org/docs/latest-v24.x/api/buffer.html)
`Uint` spellings of the runtime's `UInt` methods. If `readUInt32BE` exists,
`readUint32BE` uses that same method. Missing widths stay unavailable.

This keeps ZIP deployments independent of a container engine and runtime
images. The tradeoff is partial runtime compatibility. If a function needs a
full runtime, package it as an image and use the explicit image path below.
Reconsider running ZIPs in containers only with an explicit operator choice,
a memory budget per environment and a way to keep service requests local.

## Run functions with a container image

The AWS Emulator accepts a function with `PackageType: Image`, and every
invocation then fails with `InvalidRuntimeException`. If Tenka may `provision`
`AWS::Lambda::Function`, it can run these images with a local container engine.
This is off by default, and the simulator needs no engine without it. A stack
with such a function then goes to the emulator without a change for the image.

```sh
--aws-sdk-dir /path/to/new/profile \
--aws-lambda-engine /usr/local/bin/docker \
--aws-lambda-agent-image local-node:1 \
--aws-lambda-network bridge
```

- `--aws-lambda-engine` is the absolute path of a Docker-compatible command.
- `--aws-lambda-agent-image` is a local image with `node`. Its container connects
  the function to the simulator. Tenka does not pull it. With
  `--aws-support-dir` you can leave it out, and Tenka [builds
  one](#images-for-builds-and-functions).
- `--aws-lambda-network` names a network of the engine. Without it, the function
  reaches the simulator and nothing else. `--aws-lambda-host` has no effect on
  these functions.

The image must be in an Amazon ECR repository of the same account in the AWS
Emulator, for example from [a privileged build](aws-codebuild.md) that ran
`docker push`. A stack with an image that does not exist fails before the
emulator creates anything.

In the stack, a small Node.js function takes the place of the image. It keeps
the name, role, variables, memory, timeout, permissions, triggers and log group
of your function. For each event it asks Tenka, which starts the image and
returns its answer, its error and its log. The first line of its code names the
image and the `ImageConfig`. The function, or only its `Code`, `PackageType` and
`ImageConfig`, can depend on a condition of the template. Tenka evaluates the
condition, or leaves it to the emulator if it depends on the stack. The `Code`
must not choose an image under a condition within another condition. A condition
within `ImageConfig` must not depend on the stack. An image that the condition
turns off need not exist and gets no Node.js function.

The Node.js function holds the values that the parameters had. If an update with
`UsePreviousTemplate` states the value of a parameter, Tenka prepares your original
template again, as if you had sent it, and the emulator gets the result if it
differs. Tenka refuses the update if it cannot read the original template, for
example after you replaced the operator's key. Send the template again then. It also
refuses a result of more than 51,200 bytes. Pass the template with `TemplateURL`
then. In a stack without such a Node.js function, `UsePreviousTemplate` changes
nothing. If a condition turns off its only image, send the template again to turn
the image on.

As in Lambda, the function keeps the image that its tag named at the deployment.
An update with the same `ImageUri` does not notice that the tag moved, as in
CloudFormation. Name another tag or a digest to change the image. If `ImageUri`
depends on the stack, Tenka cannot look the tag up at the deployment. It does so
with the first event after each update and each start of the simulator.

`UpdateFunctionCode` with an `ImageUri` gives such a function another image, as in
Lambda, and keeps its `ImageConfig`. The emulator checks the permission of the
caller, `RevisionId` and `DryRun`. Tenka answers `InvalidParameterValueException` if
the image does not exist. The stack does not notice the change: an update of the
stack with the same `ImageUri` and `ImageConfig` as before leaves the function as it
is. Another `ImageConfig` brings back the image of the template. A function in
the emulator cannot change an image this way, because its requests do not pass
through Tenka.

The container has what Lambda gives an image:

- The Runtime API and the Extensions API, so base images of AWS, custom runtimes
  and the Lambda Web Adapter work.
- The credentials of the function's role and the variables of the function. AWS
  SDKs find the simulator through `AWS_ENDPOINT_URL`.
- Most names that the AWS SDKs use by default for the services in the function's
  Region, such as `bedrock-runtime.us-east-1.amazonaws.com`, and for the global ones,
  such as `iam.amazonaws.com`. They lead to the simulator, also for a program that
  ignores or removes `AWS_ENDPOINT_URL`. The program must trust the CA file in
  `SSL_CERT_FILE`, as most do. Tenka serves only requests that a role has signed for
  the service and the Region of the name. These names also serve HTTP/2, which the AWS
  SDK for JavaScript uses for the models of Amazon Bedrock. A stream in both
  directions, such as `InvokeModelWithBidirectionalStream`, is refused. The address in
  `AWS_ENDPOINT_URL` serves only HTTP/1.1. Other names lead to AWS if the function has
  a network: those of Amazon S3, of other Regions, of dual-stack and FIPS endpoints,
  and with the name of a resource in them.
- A user without privileges, a read-only file system, and `/tmp` with the size
  from `EphemeralStorage`.

A container handles one event at a time and stays for the next one. It takes that
one when its runtime and all of its extensions ask for it. The answer does not wait
for the extensions, but their work counts for the timeout of the function. A
container ends after a timeout, an update of the function, 10 minutes without an
event, or one hour. A function has up to two containers, and all functions together
up to eight. Further events wait. The containers end with the simulator, also when
it is killed.

### Limits of container images

- Tenka keeps [layers of more than 128 MiB](aws-codebuild.md#build-container-images)
  itself, because the registry of the emulator refuses them.
- Only a stack can create such a function. One that you create with `CreateFunction`
  fails as before.
- `GetFunction` describes the Node.js function. Published versions and aliases
  run the image of the unpublished function.
- A principal that may update the code of the function can choose the image that
  it runs. The repository policy is not evaluated.
- The simulator checks and copies the image with its own credentials, before the
  emulator decides whether the caller may change the stack. A role that cannot
  deploy can therefore learn whether an image exists, but not read it.
- A variable of the function must have one line. The engine cannot take others.
- A function has up to 64 events that wait or run, and all functions together
  have up to 256. Further events fail.
- Response streaming, the Telemetry API and the `SHUTDOWN` event are not
  supported. A container keeps running between two events, and Lambda would
  freeze it.
- The event passes through JavaScript. A whole number above 2<sup>53</sup> loses
  digits.
- The first event can wait for the copy of the image. If the function times out
  meanwhile, the container keeps starting for the next event.
- The container gets 256 MiB more than `MemorySize`, because the engine counts
  the memory of `/tmp` as well.
- An image for another architecture runs through the emulation of the engine. For
  its extensions, Tenka uses `/usr/bin/qemu-x86_64` or `/usr/bin/qemu-aarch64`
  of the agent image if it exists. A static one of version 7.2 or later also
  runs extensions that need AVX2.

To return to the emulator alone, remove the flags and give
`AWS::Lambda::Function` back to `aws`. Then create the stacks again.

## See delegated resources in the console

The AWS Emulator has no console. When it owns one of these services, the
operator's console lists what the emulator stores:

| Console page | List |
|---|---|
| CloudFormation | Stacks |
| Lambda | Functions |
| DynamoDB | Tables |
| Amazon Cognito | User pools |
| S3 | Buckets |
| IAM | Roles |
| CloudWatch Logs | Log groups |
| Service catalog, AWS CodeBuild | Build projects |
| Service catalog, AWS Step Functions | State machines |

The lists are read-only and show at most 500 resources. A list that stops at
500 while resources are still unread says that there can be more, although none
of them may belong to the list. A list shows the resources of the selected
Region, except that the S3 list shows the buckets of every Region and the IAM
list is the same in every Region.

A value that the emulator does not report appears as a dash. Only a log group
without a retention shows "Never expire", because CloudWatch Logs reports none
then. A list that the emulator does not answer shows an error, not an empty
table. So does a list with an identity that does not fit: the ID of a stack or
user pool, or the ARN of a build project, state machine or log group. Tenka does
not check, or show, other IDs and ARNs in the answers.

A stack whose resources are shared between the emulator and Tenka has the
status `INCOMPLETE` while Tenka's part is missing or failed, even if the
emulator reports its own part as complete. If the result of creating a stack
with software token MFA is unknown, the stack with that name in that Region has
the same status. While another request uses such stacks, for example to change
one, the CloudFormation list waits. The list of user pools waits in the same way
while a sign-in has changed a pool. After 25 seconds the list endpoint answers
with HTTP 503, and the console asks the operator to try again.

The console reads the list of stacks again every 5 seconds, and another list as
long as one of its resources changes.

The name of a stack opens its events, resources and outputs, as in the
CloudFormation console. The events show the time, the logical ID, the status and
its reason, the newest one first, and follow a deployment to its end. At most
1,000 rows are read. A deleted stack stays open, but the list does not show it. The
page leaves out the custom resources that the simulator adds to a template, unless
one has failed. While the simulator's part of a stack is missing, the page does
not show the stack as complete.

When the policy gives the service to Tenka, the same page shows Tenka's own view
again. If only the CodeBuild projects are delegated, their list appears above
Tenka's view, which does not show them.

Tenka runs the builds of such projects. The page shows them above both lists: the
status and the current phase of each build and, for the selected one, the time and
result of each phase and the last 1,000 events of its log. Without a selection it
follows the newest build. It reads the builds every 5 seconds, and the log as long
as the build runs. If the emulator owns CloudWatch Logs, the operator's endpoint
`/_simulator/v1/emulator-resources/log-events` reads the log stream there. The
endpoints `stack-events`, `stack-resources` and `stack-outputs` next to it read one
stack by its ID.

Only the operator sees these lists. A participant, or an operator who selected
an exercise identity, does not, because the emulator answers with its own
operator's permissions. The browser never receives the emulator's address or
credentials.

## Loopback CloudFront viewers

AWS Emulator can report a distribution address that only listens inside
its container. To serve that address on the host, add these flags to a
standalone invocation with `--aws-emulator-dir` and a new `--aws-sdk-dir`.

```sh
--state :memory: --aws-route s3=aws-emulator --aws-route cloudfront.viewers=aws-emulator
```

A wildcard route alone leaves viewers off. The simulator polls the local emulator with
[`ListDistributions`](https://docs.aws.amazon.com/cloudfront/latest/APIReference/API_ListDistributions.html)
once a second. It binds available `127.0.0.1` ports above 1023 reported by
enabled distributions with S3 origins only. Aliases, custom origins and
stack outputs cannot select a listener. A deleted or disabled distribution
loses its listener. An unavailable, truncated, conflicting or oversized
inventory (more than 64 distributions or 2 MiB) closes all listeners.

Use the temporary SDK directory's `ca.pem` to verify HTTPS. Any local
process can access the viewer. Use synthetic data in an isolated session.
Each listener forwards GET and HEAD to one distribution's data plane.
AWS Emulator enforces origin access. The simulator drops cookies, does
not attach SDK credentials, refuses redirects and limits responses to
16 MiB. No DNS settings or system trust stores are changed.

## Temporary HTTPS SDK profile

To launch an authenticated listener with its own local CA, choose a fresh
directory for `--aws-sdk-dir` on each run. For example, run this from the
repository root. Use an owner-only directory outside version control.

```sh
umask 077
state="$HOME/.local/state/tenka-test"
mkdir -p "$state"
dist/tenkacloud-simulator --listen 127.0.0.1:0 \
  --token-file "$state/operator" --state "$state/state.db" \
  --aws-sdk-dir "$state/sdk" --ssm-key-file "$state/ssm.key"
```

In a second terminal, use the same working directory. This example supplies
only the temporary operator profile to the CLI.

```sh
sdk="$HOME/.local/state/tenka-test/sdk"
env -i PATH="$PATH" AWS_EC2_METADATA_DISABLED=true AWS_REGION=us-east-1 \
  AWS_CONFIG_FILE="$sdk/config" \
  AWS_SHARED_CREDENTIALS_FILE="$sdk/emulator_credentials" \
  AWS_CA_BUNDLE="$sdk/ca.pem" \
  AWS_ENDPOINT_URL="$(cat "$sdk/endpoint")" aws ssm describe-parameters
```

The generated profile selects path-style S3 addressing and payload signing.
For CLI clients that would otherwise stream optional request checksums over
HTTPS, it sets `request_checksum_calculation = when_required`. This keeps the
payload hash in the signed request. Required checksums, explicit checksums,
response validation and TLS verification stay enabled. The settings apply
only to the generated temporary profile. To check an upload and build using
that profile, add `--sdk-profile` to the [cross-service test](aws-codebuild.md#repeat-the-cross-service-check).

For a Node.js SDK client, pass the same CA file via `NODE_EXTRA_CA_CERTS`.
The listener binds to `127.0.0.1`. Its certificate lasts 24 hours. The
directory must be absent at startup. Files are private and removed at clean
shutdown. If the standard output is a pipe whose reader has already gone, the
start fails and removes them too. Protect the directory after the
terminal closes, a forced stop or a host crash. Never commit the
profile, operator token, key or database. Keep the profile outside any
application bundle or guest filesystem.

Add `--aws-emulator-dir` and `--aws-route` as above to delegate services.
Keep `ssm=tenka` to use [native encrypted parameters](ssm-parameters.md#securestring).
Only the selected native backend uses the key.

## Dispatch rules

- `--aws-route` accepts one assignment per signing service. Exact assignments
  take precedence over `*` in either order. An omitted service retains its
  usual native behavior. Unknown names and repeated assignments fail startup.
- `*=aws-emulator` covers every signing name, including services that this
  simulator does not know. `*=tenka` covers the names in the table below.
  Tenka refuses signed requests for any other name. Each destination
  determines the operations it implements.
- `X-Simulator-AWS-Backend` identifies the selected destination on an
  authenticated routed response. A failed operation stays with that destination.
  The router rejects redirects and returns HTTP 502 on a transport failure.
  SDK retries still follow the client's own retry policy.
- The route table covers signed operator calls reaching this listener. Browser
  sessions, local headers, assumed roles and simulator controls never obtain
  the other process's identity. Use the owning backend to inspect its state.
  The two stores and IAM namespaces remain separate. Calls made internally
  by AWS Emulator, such as resource provisioning in its own CloudFormation,
  do not pass through the router. Switching a service does not move resources.
- Delegation requires authenticated standalone mode. The router validates the
  local signature and protocol, then signs a fresh request to
  `https://127.0.0.1:<port>` using only the AWS Emulator's private local profile
  and CA. Neither the host credential chain nor environment proxy settings are
  used. Restart the router when replacing that profile or CA.

Either owner can serve these names. You can assign any other AWS signing name,
such as `monitoring`, to `aws-emulator` only.

| Protocol | Signing names |
| --- | --- |
| AWS JSON | `application-autoscaling`, `cloudtrail`, `codebuild`, `codepipeline`, `cognito-idp`, `dynamodb`, `ecr`, `events`, `kms`, `logs`, `secretsmanager`, `sqs`, `ssm`, `states`, `wafv2` |
| AWS Query | `cloudformation`, `ec2`, `iam`, `sts` |
| REST | `lambda`, `s3` |

Tenka serves only `LookupEvents` of `cloudtrail`, and only `DescribeKey` of
`kms`, which it answers for role sessions but not for the operator.

Every operation of a delegated service reaches the AWS Emulator. Tenka checks
the local signature, signs the request again and leaves the operation, its
parameters and its errors to the emulator. The emulator's answer returns as it
is sent, without a buffer. Native operations keep their own limits.

| Limit of a delegated request | Value |
| --- | --- |
| Content for S3 | None. Tenka passes it on while it checks the signed hash. [Objects of more than 16 MiB](#large-objects) are stored in parts |
| Content for Lambda | 96 MiB |
| Content for other services | 16 MiB |
| Time for S3, Lambda and Step Functions | 15 minutes |
| Time for other services | 195 seconds: up to 50 to wait for a composite stack, 120 to prepare a stack and at least 25 for the call |

#### Large objects

Amazon S3 accepts an object of up to 5 GiB in one `PutObject` request. The AWS
Emulator refuses every request with more than 16 MiB. Tenka stores a larger object
with a multipart upload and answers as `PutObject` does. The object appears only
when all of the content has arrived and has the signed hash. Two things differ from one
request: the `ETag` is the one of a multipart upload, and an event has the name
`ObjectCreated:CompleteMultipartUpload`. A request with a checksum, a `Content-MD5`
header or a customer-provided encryption key stays one request, which the emulator
refuses with HTTP 413. So does one part of more than 16 MiB. The generated SDK
profile adds no checksum.

Use header SigV4 in a region that the simulator supports. A presigned URL has
no such header, so Tenka does not forward one. Tenka refuses the following
requests with `UnsupportedOperation` and says why:

- An S3 upload that signs each chunk. Tenka cannot sign the chunks again. SDKs
  send one to an HTTP endpoint. Use the [HTTPS SDK
  profile](#temporary-https-sdk-profile), where they send unsigned chunks.
- A path that begins with `/_` or has a `.` or `..` segment.
- A request with a cookie, a trailer, an `Upgrade` header or an `X-Simulator-`
  header, or with two values for a header that SigV4 depends on.
- A request that is signed for one service and names another one in
  `X-Amz-Target`.
- A request for `cloudformation`, `cognito-idp`, `sts` or `wafv2` that is not a
  `POST` to `/` without a query. Tenka completes some operations of these
  services and reads them from this form only.
- A request for a service that the AWS Emulator does not own, unless Tenka has
  its own implementation.

The router passes on the object metadata that a client signs, also with an
assumed role: `Cache-Control`, `Content-Disposition`, `Content-Language` and
`Expires`. It drops one that is not among the signed headers, so the object is
stored without it. Some SDKs leave `Cache-Control` out of their signature. Other
services do not receive these headers.

Tenka changes the content of two operations of Amazon Cognito. AWS accepts
`True` and `False` for `email_verified` and `phone_number_verified`, and the
emulator only `true` and `false`. `AdminCreateUser` and
`AdminUpdateUserAttributes` arrive with the lower-case spelling.

## Assumed roles

Add `--aws-route sts.assumed-roles=aws-emulator` only when both STS and IAM
use the same local AWS Emulator. A successful AssumeRole response binds a
digest of the issued key identifier and session token to the grant expiry.
The process retains at most 1,024 bindings and no signing keys for these roles.
Restarting discards the bindings.

There are two exceptions. In both, the process keeps the role's secret key in
memory until the grant expires, and verifies the caller's signature before any
other step.

- A simulator that also delegates `cloudformation`, by name or with `*`, even
  without a policy file or a type to `provision`. It reads the template of a
  role's update from S3 as that role, to refuse an update that would undo
  [what Tenka did for the stack](#fill-gaps-in-emulator-stacks) under an earlier
  policy. If a type belongs to Tenka, it can also change the template. The role's
  signature covers the template and the user attributes that Tenka changes, so
  Tenka signs the changed request again as the same role. To keep no key for this,
  do not delegate `cloudformation` together with `sts.assumed-roles`.
- [A service that Tenka serves for roles](#services-that-tenka-serves-for-roles).
  The request never reaches the AWS Emulator, so Tenka checks the signature.

An AssumeRole response without exactly one secret key fails with HTTP 502,
because every later request that needs the key would fail. When a grant expires,
each request of the role that is still in progress ends, too. That includes a
wait for another stack and the preparation of a template.

A subsequent signed request must use TLS on numeric loopback and a service
assigned to that emulator. The router forwards the original signed request
to the pinned issuer for signature verification and IAM evaluation. It never
signs the forwarded calls as the operator. The request keeps its `Host`, and the
emulator takes a `Host` with the port of a [function URL](#requests-of-a-browser-that-a-function-forwards-to-a-function-url)
as a request for that function. With `--listen 127.0.0.1:0`, the simulator therefore
chooses a port from 20000 to 29999, which no function URL gets. If you name a port
yourself, choose one below 32768. Mixed identities, expired or unknown
grants and access to the router's reserved resources are rejected. Calls
inside the delegated backend still use its own service implementations.

### Services that Tenka serves for roles

A role of the AWS Emulator can use CodeBuild and CodePipeline while Tenka owns them. Clients with
the role's temporary credentials, commands in a [container
build](aws-codebuild.md#optional-container-builds) and Node.js functions can do
so. Tenka handles each request in three steps:

1. It finds the role of the session and the resources of the operation. A build
   belongs to the resource of its project.
2. It asks the AWS Emulator's IAM whether the role allows the operation on each
   resource. If not, the answer is `AccessDeniedException`.
3. It answers in the same way as for the operator.

| Operation | Resource |
| --- | --- |
| `StartBuild`, `StopBuild`, `RetryBuild`, `BatchGetBuilds`, `ListBuildsForProject`, `BatchGetProjects` | The project, or the project of each build |
| `ListBuilds`, `ListProjects`, `ListPipelines` | `*` |
| `GetPipeline`, `GetPipelineState`, `GetPipelineExecution`, `ListPipelineExecutions`, `ListActionExecutions`, `StartPipelineExecution`, `StopPipelineExecution`, `DeletePipeline`, `UntagResource`, `ListTagsForResource` | The pipeline |
| `PutApprovalResult` | The action of the pipeline |

- `CreateProject`, `UpdateProject` and `DeleteProject` go to the AWS Emulator if
  it owns the project operations. Otherwise, a role cannot use them.
- A role cannot use `CreatePipeline`, `UpdatePipeline` and `TagResource` of CodePipeline.
- IAM evaluates the policies of the role alone. Tenka therefore refuses a session
  that was requested with a session policy, tags or MFA, and every session that
  such a session requests.
- Tenka tells IAM the condition keys that it knows: the Region, the role and its
  tags, the session, the account, the time and the use of HTTPS. A statement in
  the policies or the permissions boundary of the role can depend on another key
  that the request could have, such as `aws:SourceIp` or `aws:ResourceTag/<key>`.
  If that statement can apply to the operation, Tenka refuses the request and
  names the key. The same check protects bucket deployments and the builds of
  state machines.
- Any other service that Tenka owns, such as `ssm` if your policy says so, still
  refuses requests that a role signs.

### Conditions of a role's policies

The AWS Emulator does not tell its policy engine what a condition needs for most
requests that CloudFormation makes in the name of a role, and for some requests
that a role makes itself. A statement with a condition then never applies. A role
that AWS allows to create a stack gets `AccessDenied`. For stacks, this affects CloudWatch, CloudWatch Logs, Amazon Cognito,
DynamoDB, EventBridge, KMS, Secrets Manager, SNS, SQS, Step Functions and
Systems Manager, and `iam:PassRole` for functions.

Tenka can evaluate these conditions:

```cedar
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"iam.policy-conditions");
```

The default policy has this line. A policy of your own needs it, and with flags,
add `--aws-route iam.policy-conditions=tenka`. The feature needs
`sts.assumed-roles`, and CloudFormation in the same AWS Emulator. To turn it off,
for example when the AWS Emulator evaluates the conditions itself, start with a
copy of the default policy without this line.

For CreateStack, UpdateStack, DeleteStack and ExecuteChangeSet the emulator
can omit `aws:RequestedRegion` when it checks the stack operation itself.
Tenka supplies the region of the signed request to the IAM condition check
for that single operation. A matching regional statement keeps its original
resource scope. An applicable explicit Deny still wins, and an undecidable
Deny prevents additional permissions for the call. The checks for resources
inside the stack stay separate. Without `iam.policy-conditions` the emulator
alone checks the call.

An isolated rehearsal with the unmodified official AWS Emulator 1.0.1521
(e1ff4118) and Go candidate 395b7b48 confirmed the result. A role allowed only
in the signed request's region could create, update and delete a queue stack,
and execute its update change set. The same operations in a different region
were denied. A matching explicit Deny and an undecidable condition remained
denied. A stack permitted but with its resource creation denied rolled back.
With just the `iam.policy-conditions` line removed from the default Cedar
policy, the results matched the unmodified emulator, including its refusal
of the same-region role. All local synthetic roles and stacks were cleaned;
no real AWS account was used.

When a role creates, updates or deletes a stack or executes a change set, Tenka
takes these steps:

1. It reads the template, the parameters and the tags of the stack, before and
   after the change. From them it derives the requests that CloudFormation can
   make, with their tags, the tags of the resources and the service that gets a
   role.
2. It asks IAM's `SimulateCustomPolicy` which conditions hold for each request.
3. It creates a role under the path `/tenka/stand-in/`. This role has the
   policies, the permissions boundary and the tags of the caller's role. It also
   has the permissions whose conditions hold, without these conditions. Only the operator can
   assume it.
4. It signs the request with that role. When the stack is at rest, Tenka deletes
   the role. If Tenka stops earlier, it deletes the role after its next start, also
   without this feature, as long as CloudFormation stays in the AWS Emulator.

A statement can hold for one resource of the stack and not for another. Tenka
then leaves it out, because without its condition it would apply to both. These
rules follow from that:

- A condition that Tenka cannot decide counts as one that does not hold. Examples
  are `aws:SourceIp`, a tag with the value of another resource or of a dynamic
  reference, and the tags and the account of a resource outside of the template.
  The time is another one, because the role stays until the stack is at rest.
- Tenka takes the tags of the stack's resources from the template. It does not see
  tags that somebody changed outside of the stack.
- An action such as `kms:Create*` names more operations than those that
  CloudFormation uses for the resources of the stack. Tenka gives the whole
  pattern only if the condition holds whatever the operation is, for example with
  a condition on the Region. Otherwise, it gives the operations of the stack's
  resource types that it knows, one by one. So with a condition on
  `aws:RequestTag`, `kms:Create*` becomes `kms:CreateKey`, without
  `kms:CreateGrant`. The list follows the resource types of AWS CloudFormation and
  the Service Authorization Reference of December 2026. Tenka does not notice when
  AWS changes them.
- `s3files:CreateAccessPoint` asks for the tags of the file system, not for those of
  the access point. Tenka does not give it for a condition on the tags or the
  account of a resource, also if the file system is in the stack. The same applies
  to `logs:PutSubscriptionFilter` if the filter can send to a destination of
  CloudWatch Logs, which can be in another account.
- Some operations show a policy no tags, for example `logs:DescribeLogGroups` and
  `kms:ListKeys`. A condition that needs a tag does not hold for them.
- Another service can send requests in the name of the role, too. A DB instance
  with `ManageMasterUserPassword` creates a secret, and a scalable target creates
  alarms. If a stack has such a resource, no condition on the tags, the account or
  `aws:CalledViaLast` holds for requests to the service that gets them. The same
  applies to requests that read from KMS if a resource uses a key that is not in
  the template.
- Some resources need requests to another Region, for example a subscription with
  `Region` or a DB instance with `AutomaticBackupReplicationRegion`. If a property
  names another Region than that of the stack, or one that Tenka cannot read, no
  condition on the Region holds for that service and the services that it asks, not
  even one that allows both Regions. The same applies to a global table of DynamoDB
  and to a replica key of KMS. A global service such as Route 53 keeps its own
  Region.
- Tenka does not see another Region that only an ARN names, such as that in
  `SourceDBInstanceIdentifier` of a replica or in the ARN of a KMS key. A condition
  on the Region can then give more than AWS does.
- Some resources can pass a role that no property names, for example an environment
  of Elastic Beanstalk in `OptionSettings` or a conformance pack of AWS Config in
  its template. If a stack has a resource of a type that Tenka knows for this, no
  condition on `iam:PassedToService` holds.
- For more than 20 other types, such as `AWS::Glue::Table` and `AWS::RDS::Deployment`, the
  schema asks for `iam:PassRole` but no property names a role. Tenka does not count
  them, so a condition on `iam:PassedToService` can give more than AWS does.
- A dynamic reference to Secrets Manager or Systems Manager, or a parameter with a
  type of Systems Manager, can name a resource of anybody. If a stack has one, no
  condition on the tags or the account of a resource holds for requests that read
  from this service.
- A text that Tenka cannot read counts as a dynamic reference to both services.
  This is a parameter with `NoEcho`, the value of a parameter in Systems Manager,
  `Fn::ImportValue`, a function that Tenka does not know, and what `Ref` or
  `Fn::GetAtt` returns for a custom resource, a private type, a wait condition or a
  provisioned product. A text that `Fn::Split` or a list parameter can cut inside
  of `{{resolve:` counts, too. `Ref` and `Fn::GetAtt` of other resources do not.
- A conditional `Deny` applies without its condition if it holds for every
  request. If it can hold for some of them, Tenka adds no permission for that
  service. The same applies to a `Deny` whose actions Tenka cannot assign to its
  requests, and to one with a policy variable in `Resource` or `NotResource`, also
  if it has no condition. An `Allow` adds nothing if such a variable has a default
  value.
- Only policies with the version `2012-10-17` have policy variables. If a statement
  of another policy contains `${`, Tenka does not evaluate it: an `Allow` adds
  nothing, and a `Deny` counts as one that can hold. Tenka reads the text without
  the escapes of JSON, so `\u0024{` is the same as `${`.
- Tenka does not evaluate stacks with a service role, a nested stack or a macro,
  and sessions with a session policy, tags or MFA. It also leaves out stacks that
  still change or whose last change failed without a complete rollback, and the
  operations `RollbackStack` and `ContinueUpdateRollback`, because such a stack can
  have resources that no template names. The AWS Emulator alone decides about them.
- The same applies to roles with a condition that would see another value if the
  other role sends the request. These are conditions on the caller, such as
  `aws:PrincipalArn`, `aws:userid`, `aws:TokenIssueTime` or a tag of the role whose
  key starts with `aws:`, and those on `cloudformation:TemplateUrl` and
  `cloudformation:ChangeSetName`.
- In a permissions boundary, Tenka evaluates each conditional `Deny`. A
  conditional `Allow` there stays as the AWS Emulator evaluates it.
- Tenka sends the template that it evaluated, not its URL, and names the stack by
  its ID. If the stack changes during the evaluation, the request fails. Send it
  again.
- Tenka leaves requests alone that give a template of more than 51,200 bytes by
  URL. To use such a template, create a change set and execute it.
- Tenka leaves requests alone that two readers could understand in different ways,
  for example with the same field, parameter or tag twice, or a list with a gap.
- IAM limits the inline policies of a role to 10,240 characters together, with those
  of the caller's role. If the permissions do not fit, the request fails and the log
  names the reason. A statement for all actions needs the most space, because Tenka
  names each service of the stack. With `Allow` for `*` on `*` and a condition on the
  Region, a stack with resources of 15 services needs 8,867 characters, one with 17
  services 10,027, and one with 20 services 11,703. Name fewer actions, or put the
  inline policies of the role into managed ones.

Parts of a user pool are a special case. The AWS Emulator checks the creation of
a client, a domain, a group, an identity provider or a resource server on
`arn:aws:cognito:<region>:<account>:user-pool-<part>/<name>`, not on the pool. If a
statement covers every user pool of the Region, Tenka repeats it for these names.
Such a name does not tell the pool. So if Tenka repeats an `Allow`, a `Deny` for
some pools applies to the parts of every pool. If a `Deny` stops the permissions for
Amazon Cognito as above, Tenka repeats nothing.

New resources of AWS WAF are a similar case. AWS checks the creation of a web ACL on
`arn:aws:wafv2:<region>:<account>:<scope>/webacl/<name>/<ID>`. The AWS Emulator uses
`arn:aws:wafv2:<region>:<account>:web-acl/<name>`. So a role that may only create web
ACLs with certain names gets `AccessDenied`. If a statement covers the ARN whatever
the ID is, Tenka repeats it for the emulator's name. It does the same for IP sets,
regex pattern sets and rule groups. The template must state the name.

Three differences remain while a stack changes:

- Events of the stack and CloudTrail show the name of the other role.
- A resource policy that names the caller's role does not match the other role. So
  an explicit `Deny` for the caller's role in such a policy has no effect, either.
- The AWS Emulator checks the creation of an alarm as `monitoring:DescribeAlarms`.
  The role needs that permission.

A role's own requests go to the AWS Emulator first. If it answers that no
identity-based policy allows an action on a resource, Tenka evaluates the
statements with a condition or a policy variable for exactly this action and this
resource. If one allows it and none denies it, Tenka makes a role as for a stack.
This role gets the one permission that was missing and sends the request again.
Then Tenka deletes the role. It repeats this for at most four permissions for each
request. In all other cases the caller gets the answer to the last request. These
rules apply:

- Tenka knows the caller, the Region, the time, the tags in the request, the tags of
  the resource and the account in its ARN. For `PutMetricData`, it also knows
  `cloudwatch:namespace`. A statement with another condition key does not apply, and
  a `Deny` with such a key keeps the refusal. The same applies to a policy variable
  in `Resource` or `NotResource` if the request has no value for it, and to `${` in a
  policy without the version `2012-10-17`.
- In the policies of AWS, the ARN of a log group [ends with
  `:*`](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/iam-access-control-overview-cwl.html)
  for every action but `ListTagsForResource`, `TagResource` and `UntagResource`. The
  AWS Emulator refuses a request such as `FilterLogEvents` then. For a log group,
  Tenka therefore evaluates all statements, also those without a condition, for the ARN
  with and without `:*`.
- `StartQuery`, `DescribeFieldIndexes` and `DescribeIndexPolicies` can be about several
  log groups, and the AWS Emulator does not say which. Tenka reads them from the request
  and needs a permission for each one, as AWS does. It leaves the refusal if the request
  does not name them clearly, for example if the query has a `SOURCE` command.
- An action such as `ListStacks` has no resource, so a policy allows it only for `*`.
  The refusal can name all resources of the service or of one kind, for example
  `table/*`. Tenka then evaluates a `Resource` for this name and for `*`.
- The AWS Emulator names no resource if an action such as `PutMetricData` has none, or
  an ARN without the name, for example for `DescribeLogGroups`. Then a conditional
  `Deny` for anything but `*` keeps the refusal, and for an ARN without the name any
  such `Deny` does. The same applies
  if a function hands over a refusal for a resource that ends in `*`, because only
  the function says so. Then a conditional `Allow` with `NotResource`, with `?` in
  `Resource` or, for a refusal without an ARN, with `aws:ResourceAccount` does not
  apply, either.
- If the missing permission belongs to another service than the request, the
  called service has sent a request of its own. Tenka does not know the tags in it.
  It knows the Region only if the ARN of the resource has the Region of the role's
  request, or if the permission is `iam:PassRole`.
- The answer must have the error code `AccessDenied` or `AccessDeniedException` and
  name the session that sent the request. A function that the request started can
  miss a permission, too. Tenka does not send such a request again, so nothing runs
  twice.
- Tenka does not evaluate a session or a role that it leaves out for stacks.
- If JSON or CBOR of a request also has the text of a form in it, services could
  read other values than Tenka does. Then the tags and the namespace are unknown.
- Tenka reads the tags of a request only in the member that the operation defines
  for them. It knows the operations that create, change and tag resources of
  Amazon Cognito, CloudWatch Logs, DynamoDB, EventBridge, KMS, Lambda, Secrets
  Manager, Step Functions and Systems Manager, and the guardrails and inference
  profiles of Amazon Bedrock. Anything else in a request that mentions tags makes
  them unknown.
- A function in the AWS Emulator sends its requests directly to the emulator. If
  the emulator refuses a request of a Node.js function with [the layer for
  requests](#let-functions-reach-selected-hosts), the layer hands the request and the
  refusal to Tenka, and the same rules apply. The function's own role must have
  signed it. The function keeps the first answer if Tenka does not send the
  request again. For other functions, a condition in the policies of the role does
  not hold.
- The AWS SDK that is part of the Lambda runtime gets its answers at once. So the
  function stands still for this exchange, for at most 10 seconds. After that, it gets
  the refusal, but Tenka can still finish the request. The layer writes
  the requests of its clients for Amazon Cognito user pools, CloudWatch, CloudWatch
  Logs, DynamoDB, EventBridge, KMS, Secrets Manager, Amazon SQS, Step Functions and
  Systems Manager. The clients of other services keep the refusal. An AWS SDK that
  the function brings with it has neither limit.
- The tags of a resource are unknown if the AWS Emulator does not list it with
  tags. Tenka reads them before it sends the request again, so a change of the
  tags between the two steps has no effect on this request.
- Tenka never repeats requests of more than 1 MiB, and requests to Amazon S3 and AWS
  STS. Of the requests to CloudFormation, it repeats those whose name begins with
  `Describe`, `Get` or `List`. The tags of a stack come from `DescribeStacks`, and
  those of a resource of Amazon Bedrock from its `ListTagsForResource`.

### Names of distributions

In AWS, the viewers of a distribution send a host name without a port. Some
applications build their public address from that header, for example the return
address of a sign-in. Give `AWS::CloudFront::Distribution` to Tenka to get such
names:

```cedar
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::CloudFront::Distribution");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::CloudFront::Distribution");
```

The AWS Emulator still creates and serves the distribution. Every enabled one gets
the name `<distribution ID in lower case>.cloudfront.net`, also with a custom
origin. The names replace the listeners above.

- The [isolated browser endpoints](#isolated-browser-endpoints) serve these names.
  The settings for the browser cover all of `cloudfront.net`, so a page can open a
  distribution that appears after the browser started. A name that belongs to no
  local distribution is refused.
- The request goes to the distribution with its method, body, cookies and `Host`
  header. Cookies, redirects and streamed answers come back unchanged. The behaviors,
  functions and origin access of the distribution are the emulator's.
- The emulator refuses viewers that come from another site, which CloudFront does
  not. For these, Tenka puts `none` in front of the value of `Sec-Fetch-Site`. The
  origin gets both, for example `none,cross-site`. If its application compares the
  header with one word, let it look at `Origin`, which is unchanged.
- A request can have a whole address in its path or query, for example
  `/sign-in?next=https://example.test/`. The emulator finds nothing at such a
  request, so Tenka sends `https%3A//`. The function or the origin reads the same
  text after it decodes it.
- `X-Amz-Cf-Id` of an answer is the ID of the request at Tenka.
- A [build in a container](aws-codebuild.md#optional-container-builds) reaches the names too. Tenka looks for new
  distributions once a second and adds them to `/etc/hosts` of the container. Its
  CA bundle has the certificate.
- Alternate domain names lead nowhere, and functions of the emulator cannot call
  the names.

#### The web ACL of a named distribution

The emulator evaluates the web ACL of the distribution and writes its log. Tenka
adds two things for a distribution with a name:

**Rules that the emulator does not have.** The group
`AWSManagedRulesKnownBadInputsRuleSet` of the emulator has only `PROPFIND_METHOD` and
`Host_localhost_HEADER`. Tenka refuses the requests that these rules match:

| Rules | What matches |
|---|---|
| `Log4JRCE_HEADER`, `_QUERYSTRING`, `_BODY`, `_URIPATH` | A lookup such as `${jndi:ldap://example.com/}`, also if lookups inside it hide letters of `jndi` |
| `JavaDeserializationRCE_HEADER`, `_BODY`, `_URIPATH`, `_QUERYSTRING` | `(java.lang.Runtime)`, `getRuntime().exec` and `class.module.classLoader` |
| `ExploitablePaths_URIPATH` | The folder `web-inf` in the path |

These follow the examples that
[AWS publishes](https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-baseline.html).
AWS does not publish its patterns, so AWS can refuse other requests.

- Tenka reads the value as it is, decoded once and decoded twice. It reads the first
  16 KB of a body, also without a `Content-Length`.
- The viewer gets the 403 page of CloudFront. The [custom error
  responses](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/GeneratingCustomErrorResponses.html)
  and the response headers policy of the distribution do not change it.
- The settings of the web ACL apply: the order of its rules, `Count` for the group or
  the rule, and excluded rules. The emulator alone decides if the group has a scope-down
  statement, if the rule has an action other than `Count` or a plain `Block`, or if an earlier
  rule could let the request pass. Such an earlier rule allows requests, asks for a
  CAPTCHA or a challenge, or refers to a rule group of the account. Inside the group,
  Tenka compares only the rules of the table.
- An earlier rule of the emulator can match the same request. The log then still
  names the rule of Tenka.
- Tenka writes the record to the log group of the logging configuration, with its
  redacted fields and its filter. It writes nothing to Amazon S3 or Amazon Data
  Firehose. The metrics and the sampled requests of the web ACL do not have the request.
- `ReactJSRCE_BODY`, the rules of later versions and missing rules of other groups
  match nothing.

**The host and the ID of a request in the log.** The emulator records its own
address as `host`, and no `requestId`. `FilterLogEvents` and `GetLogEvents` for a
log group whose name begins with `aws-waf-logs-` return the name of the distribution and
the ID that the viewer got as `X-Amz-Cf-Id`. They leave out the match of
`Host_localhost_HEADER`, which only the emulator's address causes. A redacted `host`
stays redacted. Every other
reader gets the record as the emulator wrote it: a filter pattern, CloudWatch Logs
Insights, a subscription, Amazon S3 and Amazon Data Firehose. So does the session of a
role with a session policy, tags or MFA.

### Addresses of function URLs and of the registry

The emulator gives a function URL a port of its own machine, such as
`https://127.0.0.1:44959/_aws/lambda-url/<id>/`. If the emulator runs in a container,
nothing answers at this port outside of it. With `--aws-sdk-dir`, Tenka then
serves the same address with the certificate of its browser endpoints. The path
`/_aws/lambda-url/<id>/` is optional there.

- Tenka learns an address when somebody creates, changes or reads the function URL,
  with a template or with the Lambda API. It serves at most 256 of them, until it
  stops.
- The emulator checks `AuthType`. A request without a signature gets a 403 from a
  function URL with `AWS_IAM`.
- If another program uses the port, Tenka leaves it to that program.

The registry of Amazon ECR has such a port, too. Tenka serves it after the first
request to the ECR API of a Region that has a repository. A client on this machine
reaches it under the name in the URI of a repository. If it cannot resolve that name,
it can use `localhost` with the same port, which is the registry of the first Region:

```sh
aws ecr get-login-password | docker login --username AWS --password-stdin localhost:39917
docker push localhost:39917/library:one
```

## CloudFormation resource providers

Use an isolated, fresh local AWS Emulator with an in-memory simulator. Keep
both processes running together for the full lifetime of each stack. The
wildcard delegates ordinary services. Two more permissions explicitly select
resource ownership.

```cedar
permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"cloudformation.resources");
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"wafv2.cloudfront");
```

The same division as flags, `*=aws-emulator` with the two features as routes to
`tenka`, is [a start that lets the simulator choose the
rest](#a-start-script-that-knows-only-the-emulator) if you add `--aws-sdk-dir`.

The first extension handles [WAF logging configurations](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-wafv2-loggingconfiguration.html)
in new inline CREATE change sets. The local AWS Emulator retains the
Web ACL and log group. Both must belong to the same stack. Tenka resolves
their physical identities after creation. It uses the delegated WAF API to
check for existing configuration, write the settings and read them back.
Deletion checks ownership and verifies removal before deleting the parent.
`ExecuteChangeSet` and `CreateStack` wait up to 25 seconds for the stack. If it
needs longer, they succeed, and the stack stays in `CREATE_IN_PROGRESS`. Poll
`DescribeStacks` with the name of the stack: the first call after the emulator
has finished adds the settings of Tenka and then reports `CREATE_COMPLETE`. If the
emulator gives Tenka no complete answer about the stack, its resources or its user
pools, this call fails with `Throttling`, the stack stays, and the next call tries
again. An answer about another stack, an incomplete list and an error without a
known code are not complete, either. If this never changes, delete the stack.
Until then the stack accepts `DescribeStackEvents`, `GetTemplate` and
`DeleteStack` only. A limit of the client or of this wait never starts a rollback.
If one call has no time for all user pools or logging configurations, the next one
goes on after the last step that is confirmed.
The delegated part can have at most 100 resources, with those that Tenka adds.

Only a complete answer about the stack itself changes what Tenka knows of it. After
a connection that breaks, a server error or an answer that names another stack, the
next call about the stack asks the emulator again before it does anything else:

- A creation without an answer is sent again exactly as before. The emulator knows a
  change set by its names and its template, and a stack by its `ClientRequestToken`. It
  returns the same IDs, and the creation goes on.
- If the emulator answers that something else has the name (`AlreadyExistsException`),
  the result is certain: nothing of your stack exists. Tenka forgets your creation. The
  other stack stays as it is, and everybody can use it. Create yours under another name.
- If the emulator gives no answer, or refuses the repeated creation for another reason
  although it knows the name, the result stays open. Every call by the name of this
  stack repeats the creation first. Until the result is certain, the call fails with
  `Throttling` and does nothing else. Repeat it later. Tenka never executes or deletes
  something of which it knows only the name.
- After an `ExecuteChangeSet` without an answer, Tenka reads the status of the
  stack. A change set that has not run can be executed again or deleted. For one that
  runs or has run, the same `ExecuteChangeSet` succeeds once more and executes nothing.
  One with other parameters is another request, and is refused.
- Repeat a `DeleteChangeSet` without an answer. If the change set is gone and the stack
  has not run it, the names are free.
- Tenka deletes a stack by its ID, also after a part of Tenka has failed. `DeleteStack`
  succeeds only after the emulator reports `DELETE_COMPLETE` or knows no such stack. If
  that does not happen within 25 seconds, or the deletion fails, the call fails. The
  stack then stays hidden and accepts only `DeleteStack`. Repeat it until it succeeds.

In every other case, `DeleteStack`, or `DeleteChangeSet` before the change set runs,
gives a stack up. Then create it again. Both need an emulator that answers.
While Tenka works on such a stack, other requests for CloudFormation, user pools
and global web ACLs wait. They fail with `Retry later` after 25 seconds, or end
when their client leaves. A client that reads its answer slowly holds nobody up.
With `cloudformation.resources=tenka`, each CloudFormation request of the operator also
waits until the emulator has answered the earlier ones. So no answer can show a
composite stack without the part of Tenka.
A logging configuration or global Web ACL cannot have the logical ID of an
[extra resource](#fill-gaps-in-emulator-stacks) in the same stack, such as
`<logical ID>TenkaMfa` or `<logical ID>TenkaTags`.
Use one writer per exercise. WAF provides no conditional update token for
logging configurations.

The same CloudFormation route supports new, inline stacks of up to eight
[Cognito user pools](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cognito-userpool.html).
Use `CreateStack` or a CREATE change set with a local operator. Both
`cloudformation` and `cognito-idp` must point at the same AWS Emulator.
The WAF routes are optional for pools.

```yaml
Resources:
  Members:
    Type: AWS::Cognito::UserPool
    Properties:
      UserPoolName: survey-members
      MfaConfiguration: 'ON'
      EnabledMfas: [SOFTWARE_TOKEN_MFA]
```

The backend creates the pool. The provider checks the stack ID, region,
resource type, physical ID and empty client list before calling
[SetUserPoolMfaConfig](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_SetUserPoolMfaConfig.html).
It reads the policy back with `GetUserPoolMfaConfig` and requires the exact
requested mode (`ON` or `OPTIONAL`) with software tokens enabled. Create
clients only after the stack completes. Check the MFA configuration with
`aws cognito-idp get-user-pool-mfa-config --user-pool-id "$POOL_ID"`.
The original MFA properties remain available through `GetTemplate`.

For direct [CreateStack](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_CreateStack.html)
with a `ClientRequestToken`, the router first requires a complete, unpaginated
`DescribeStacks` inventory to rule out an existing stack with the same name.
It forwards the token unchanged. During the same router session, an exact
retry of a successful creation returns the original stack ID only after
rechecking the live stack, physical pool IDs and MFA settings. A retry
cannot change the template or reapply the policy.

Use a single writer and a disposable backend accessible only through the
router. In-process coordination ends when the router stops. Avoid external
writers and direct access to the backend during provisioning. A failed
verification triggers stack deletion. The router checks for `DELETE_COMPLETE`
on the original stack ID. If deletion fails, retry `DeleteStack` before
reusing the directory. A creation without a `ClientRequestToken` gets one from
Tenka, so that the emulator can know a repeated creation as the same one. While the
result of a `CreateStack` is unknown, the router refuses new clients for the user
pools in that region. Mixed resources, retention, transforms,
updates, multiple factors, template URLs and role-based provisioning are
outside this mode. Calls inside delegated CloudFormation never pass through
the router. MFA configuration alone does not test enrollment or sign-in.

The second extension assigns CloudFront Web ACLs to Tenka in us-east-1.
A supported template must also have delegated resources. The stack owns
the policy, managed rule version choices, rate settings and log configuration.
Read them through ListWebACLs, GetWebACL and GetLoggingConfiguration on
the same signed endpoint. The owner rejects direct WAF changes. This tests
control-plane configuration only. No CloudFront request processing, managed
inspection engine or log delivery is provided.

An unfiltered DescribeStacks can return a single complete inventory.
Every composite stack in the region must have finished provisioning and
match its backend ID, name and status exactly once. The router adds outputs
only to their owner. Missing or conflicting records, pending cleanup and
pagination fail the aggregate read. Individual DescribeStacks calls remain
available by name or ID. Use a named stack with DescribeChangeSet, GetTemplate,
DescribeStackResources, ListStackResources and DescribeStackEvents.
ListStacks, DescribeStackResources with a PhysicalResourceId and DescribeEvents
with an OperationId fail while a composite stack in the region is not complete,
also while its change set waits or its deletion is not confirmed. The answer could
belong to that stack.
The resource group uses backend-issued identities for mutations. Unsupported
policies, references and updates fail. A provisioning error initiates cleanup
of owned resources. Template retention policies still apply to the delegated
stack. Inspect the owning backend if cleanup fails. Delete stacks before
stopping the simulator. Change-set ownership and local policy state expire
with the process.

## Isolated browser endpoints

Add `--aws-route=browser.endpoints=aws-emulator` alongside delegated
Cognito and [CloudFront viewers](#loopback-cloudfront-viewers) on an
in-memory deployment. Only the local provider is contacted. The optional
listener binds to numeric loopback on a random port. It uses the local
REST API, HTTP API and user pool inventories for us-east-1. Missing, incomplete
or oversized inventories disable routing. The initial implementation
supports up to 32 pools and 32 APIs in total, with one page per inventory.
Only REST and HTTP APIs with an enabled default endpoint are mapped.
A duplicate API ID across inventories invalidates the snapshot. WebSocket
endpoints are excluded.

Use the private SDK directory as CURL_HOME and its `browser.pem` as
CURL_CA_BUNDLE in a disposable test process. Wait for the resource names
in `browser-rules`. For Chromium use an empty temporary user data directory,
disable background networking and proxies, and pass `browser-rules` as
the value of `--host-resolver-rules` and `browser-pins` as the value of
`--ignore-certificate-errors-spki-list`. Use the contents of the files.
Sign in at local resources only with synthetic accounts. Do not use a shared
browser profile, system trust changes or system DNS changes. Delete the temporary browser directory on exit.

The program `open-browser` in the SDK directory does all of this. It starts Chrome or
Chromium, or the browser that `CHROME_PATH` names, with a profile of its own, and opens the
page of each distribution. To open something else, add addresses and switches of the
browser. A browser that you use for other things does not find the names of the
resources: it shows `DNS_PROBE_FINISHED_NXDOMAIN` when an application sends you to its
sign-in page. Quit the new browser to end the program and delete the profile.
Use a separate application-level network allowlist for automated tests.

While a [local Entra directory](#a-local-entra-directory) with a SAML sign-in
runs, `browser-pins` and `browser.pem` also have its certificate. After a
[start script that knows only the emulator](#a-start-script-that-knows-only-the-emulator),
`browser-pins` has those of each `entra-saml --wait-for-sp` next to the SDK directory, too.
The files follow each start of these programs. A browser reads them once, so start the
browser after them.

The rules let the browser reach nothing but local resources. The simulator
opens the public hosts only if a
[start script knows only the emulator](#a-start-script-that-knows-only-the-emulator)
and functions have `*=direct`. Pages can then load scripts from other sites,
and a user can sign in at an external service, such as a source host. For this,
the last rule but one leads every other name on port 443 to a listener on
`127.0.0.1`:

- The listener reads the host name in the first TLS message and connects the
  browser to that host. The browser checks the certificate of the host itself,
  and the simulator cannot read the connection.
- Like functions, the browser does not reach other names of AWS, the names of
  Microsoft Entra ID while a local directory replaces them, or addresses in
  private networks.
- The simulator does not use a proxy for these connections. Names with another
  port, and `http://` addresses, stay closed. `.curlrc` leads only to local
  resources.

The listener supports anonymous GET and preflight on inventoried REST
and HTTP APIs, discovery metadata for existing pools, and navigation to
the delegated hosted authorization endpoint. The delegated emulator must
enforce resource authorization. If it does not accept SAML identity
providers, let Tenka accept [their sign-ins](#saml-sign-in-for-emulator-pools).

The authorization request needs exactly one `redirect_uri` on a registered
viewer, in a query that can be read as a whole. A `;` or an invalid percent
escape in any parameter, such as `state`, gets HTTP 400, also without Tenka's
SAML sign-in.

For [Cognito public clients](https://docs.aws.amazon.com/cognito/latest/developerguide/token-endpoint.html),
POST a form of at most 8 KiB to the pool domain at `/oauth2/token`.
The only accepted grant is `authorization_code` with a client ID, code,
redirect URI and PKCE verifier. The redirect origin must match the registered
viewer making the request. The delegated issuer must verify the registered
redirect, the one-time code and the PKCE challenge. Client secrets, refresh
grants, cookies and SDK credentials are outside this interface. The listener
checks the `Origin` header itself and does not send it to the issuer, because
the AWS Emulator refuses a token request that has one.

After a successful exchange the listener retains up to 1,024 token digests
in memory, bound to the viewer origin, distribution, domain and pool for
the shorter of the returned lifetime and one hour. Restarting loses these
bindings. Only the originating viewer can forward the issued ID or access
token as a Bearer header to an inventoried API, on GET and DELETE without a
body and on POST, PUT and PATCH with JSON (up to 1 MiB) or no body. The resource server must still validate the token and check tenant
membership and permissions. API CORS policy remains with the API.

A registered viewer can send the same requests without a token, for example to
a route that accepts an invitation. The authorizer of the route decides who may
use it. The listener refuses such a request if it has no `Origin` header or
names another origin.

The AWS Emulator refuses a REST API request from another site, even when the
API allows every origin. The listener has already matched the origin with a
registered viewer, so it sends a request refused for this reason once more
without the `Origin` header. The API does not see the header in that case.

## SAML sign-in for emulator pools

The AWS Emulator stores SAML identity providers but does not sign users in
with them. Let Tenka be the service provider for those pools while the
emulator keeps the users, the authorization codes and the tokens:

```cedar
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"cognito.federation");
```

With flags, add `--aws-route cognito.federation=tenka`. The feature needs
[browser endpoints](#isolated-browser-endpoints) and an AWS Emulator that
serves Cognito and Lambda. Name the certificate authority of each local
identity provider. The flag can be repeated, and the file can appear after
startup. A file must be a regular file of at most 64 KiB.

```sh
--aws-saml-metadata-ca /path/to/local-ca.pem
```

The simulator opens one more listener on `127.0.0.1` with a random port and
writes its origin to `browser-signin` in the SDK directory, and the origin of the
emulator whose sign-ins it completes to `browser-signin-for`. Register these
addresses at the identity provider, where `<domain>` is the domain prefix of
the pool:

| Purpose | Address |
|---|---|
| Assertion consumer service | `<origin>/<domain>/saml2/idpresponse` |
| Single logout | `<origin>/<domain>/saml2/logout` |

`GetSigningCertificate` returns the certificate that signs the requests, for
each pool and caller that the emulator accepts. It changes with every start.

The provider's `MetadataURL` must use HTTPS with a numeric loopback host, such
as `127.0.0.1`, and a port. It can have a query, such as
`?appid=<application ID>`. The sign-in page in the metadata must be an HTTPS
address of `127.0.0.1` with any port, and so must the sign-out page if the
provider has `IDPSignout`. From any other host, or without TLS, the browser
would not send the cookie that belongs to the sign-in, so Tenka refuses the
sign-in before it starts.

A browser that opens `/oauth2/authorize` with `identity_provider`, or
`/logout`, moves to this listener. Without `identity_provider` it reaches the
emulator's own page. As in Cognito, PKCE is optional. A request that uses it
needs `code_challenge_method=S256` and a valid `code_challenge`, or it is
refused at once. A `login_hint` is accepted and has no effect, because Cognito does
not forward it to a SAML provider. Refused is also a callback URL with a query or a fragment, because the
emulator appends `?code=` to it as it is, and an empty `state`, because the
emulator does not return it. A callback or sign-out address of another scheme
than HTTP and HTTPS is also refused at once. A client can register one that
opens an application, but the page that ends the sign-in cannot link to it.

The browser returns only to an address that the client still has when the
sign-in, the refusal of a trigger or the sign-out is complete. If the address,
the client or the domain changed in the meantime, the browser gets an error
page without a link. While Tenka reads the domain, the client and the provider
for this decision, requests to user pools through the simulator wait, so none of
them can change a part of it. A change that goes directly to the emulator still
can.

After a valid answer from the identity provider, Tenka does the following:

1. It runs the pool's `PreSignUp` trigger for a new user, and
   `PreAuthentication` for a returning one. The trigger can refuse the user.
   Changes in its answer are ignored.
2. It creates or updates the user `<provider>_<NameID>` with the mapped
   attributes. A new user joins the group `<pool ID>_<provider>`, and then gets
   the link to the identity.
3. It runs `PostConfirmation` for a new user, or `PostAuthentication` for a
   returning one.
4. It runs the `PreTokenGeneration` trigger and stores the claims of its
   answer as [attributes of the user](#claims-of-the-token-trigger).
5. It signs that user in at the emulator and returns the emulator's code to
   the application.

The emulator finds a user only by name. While a sign-in waits for a trigger, an
import or its turn, somebody else can replace the user by another one with the
same name. So Tenka goes by the `sub` of the user that the sign-in found or
created. Before each group of changes to a user, such as the claims of step 4,
before the removal of a user and before step 5, Tenka reads the user again. If
the `sub` is another one or the user is gone, Tenka changes, links and removes
nobody, and the sign-in ends with HTTP 409. That also holds if Tenka finds it
while it removes the user of a failed first sign-in. From that look to the last
change of the group, requests to user pools through the simulator wait. Cognito
has no conditional change, so a request that goes directly to the emulator can
still replace the user in between. A change can also reach the emulator after
Tenka stopped waiting for its answer, which it does after ten seconds.

Somebody else can also change a returning user while `PreAuthentication` runs.
Tenka then compares the mapped attributes with the user as they are after the
trigger. The mapped values win, and `PostAuthentication` gets the attributes
that the pool has after the update. If the user was disabled or lost the link to
the identity in the meantime, the sign-in is refused.

For step 5 Tenka fills in the emulator's sign-in page. The page must arrive
completely with status 200 and have one form. That form posts to the address of
the page. Its query can leave out parameters of the sign-in, as the emulator does
with `lang` and `nonce`, but it names no other parameter and no other value.
Tenka sends all of them. If the application asks for no `scope`, Tenka names all
scopes of the client, as Cognito does. The form has the text field `username`, the password
field `password`, the button `signInSubmitButton` and otherwise only hidden
fields, each with its own name. The sign-in fails for any other page, such as
one with a script, a disabled field or a second form, and for an answer that
does not name exactly one address.

The emulator gives no code while a pool requires MFA. For such a pool Tenka
sets MFA to optional for the length of step 5 and then restores it. Requests
to user pools through the simulator wait during that time, and get HTTP 503 if
it takes too long. That includes other SAML sign-ins and sign-outs, and the
discovery document and the token exchange of the browser endpoints. The list of
browser endpoints does not wait, because it reads only the names of pools and
domains. A program in a [container build](aws-codebuild.md#optional-container-builds)
waits, too, if it uses the name of a sign-in domain. So does a signed request for a
service other than S3 whose path has the form of a sign-in page or a token
endpoint, such as `/canary/login`. If the emulator does not know the service, the
user pool answers.

Requests that go directly to the emulator, such as its own sign-in page, do not
wait. Neither do requests that the emulator makes itself, for a distribution or an API
whose origin or integration is a sign-in domain. **During that time a user who has not
activated a second factor can sign in there with the password alone**, and the
session stays valid afterwards. That is every user with an empty
`UserMFASettingList`, also after `VerifySoftwareToken` without
`SetUserMFAPreference`. A user who has activated one gets no code there.
Amazon Cognito has no such time: it
[leaves the authentication of federated users to their provider](https://docs.aws.amazon.com/cognito/latest/developerguide/user-pool-settings-mfa.html)
and needs no change of the pool. The emulator (read in the source of 1.0.1358) gives
codes only after a sign-in on its own
[page](https://github.com/aws/aws-emulator/blob/v1.0.1358/services/service-com-amazonaws-cognitoidentityprovider-awscognitoidentityproviderservice/src/state/hosted_ui.rs).
That page has no step for a second factor and no exception for a federated user.

The pool carries the tag `tenka:mfa-required` with the value `true` until the
requirement is back. Right before each change of the requirement, Tenka reads
the tag and the MFA mode in one description of the pool. If somebody removes the
tag or gives it another value, Tenka leaves the pool as it is, and it keeps a
mode that somebody else has set. Cognito has no conditional change, so a change
of the tag or the mode that reaches the emulator directly between that
description and Tenka's change can be overwritten. The description does not show
the other MFA settings, such as the allowed factors. Tenka reads them one call
earlier, so a change of those can also be overwritten from then on.
A change of Tenka itself can reach the pool after Tenka stopped waiting for it.
MFA could then stay optional without the tag.

A pool that requires MFA and already has the tag with another value gets no
sign-in until you remove it. If somebody changes the MFA setting while Tenka
marks the pool, Tenka keeps the new setting and removes the mark. If the
emulator refuses the restoration or answers incompletely, Tenka repeats it, the
browser gets no code and the requests keep waiting. If the simulator stops in
between, the next one restores every pool with that tag at its start, also
without this feature. To keep MFA optional in such a pool, remove the tag before
you start it. That repair at the start gives each page of the pool list and each
pool one minute, and has no limit for all pools together.

A first sign-in is done once the emulator has accepted the user into the
provider's group and then shows the user that this sign-in made with the link to
the identity. If it fails before that, Tenka removes the user before the next
sign-in of the same user begins, but only if an answer of the emulator has shown
that this sign-in made it. A failure after that point keeps the user, also one
of the `PostConfirmation` trigger or of the code. The next sign-in is then one
of a returning user, so `PostConfirmation` does not run again, also if the
simulator stopped before it ran. The link is the last step, so every linked user
is in the group. A lost answer, or a stop of the simulator before the link, can
leave a user without an identity in the pool. Later sign-ins with its name are
then refused until you delete that user.

Tenka counts only complete answers about the user or the import job in question.
While it does not know what became of them, the next sign-ins of that user wait,
and get HTTP 503 if it takes too long. A restart of the simulator ends that
wait.

#### Linked users

If somebody has linked the identity to another user of the pool with
`AdminLinkProviderForUser`, Tenka signs in that user and creates no
`<provider>_<NameID>`. The application gets a token with the attributes of the
linked user. Steps 1 to 5 are those of a returning user. Step 5 sets a password,
so a password that the user has chosen before no longer works.

Cognito never links on its own. A user whom an administrator has created with
`AdminCreateUser` and who signs in with SAML then has two users, and the second
one lacks the attributes of the first. With
[a start script that knows only the emulator](#a-start-script-that-knows-only-the-emulator),
Tenka links them at the sign-in and prints the pool, the provider and the user. All of
these must be true:

- The `PreSignUp` trigger allows the sign-up of the identity.
- The user is enabled, still has the status `FORCE_CHANGE_PASSWORD`, so nobody has
  chosen a password, and has no identity.
- The email address of the user is verified, and the provider has asserted the same one.
- The provider speaks for the address: it is the only one of the pool, or one of its
  `IdpIdentifiers` is the domain of the address.
- The identity has no link, and no own user that is newer than the invited one. Tenka
  deletes an older own user, as an administrator must before a link.

If several users fit, Tenka takes the newest. **In AWS, this sign-in stays a second user
until an administrator links it.** So a message about a link shows a step that your
deployment in AWS needs, too.

A sign-out ends the session at the identity provider if all of these are true:

- The provider had `IDPSignout` at the sign-in and still has it.
- The pool still has that provider, with the same metadata address or document,
  and the domain still belongs to the pool.
- The provider's answer to the sign-in had a `SessionIndex` of at most 256
  visible ASCII characters.
- Tenka kept fewer than 64 sessions of all users at the time of the sign-in.
- The sign-in was at most one hour ago, and the `SessionNotOnOrAfter` of the
  provider's answer has not passed.
- The simulator has not restarted since the sign-in.
- It is the latest sign-in of this browser to the domain, and no sign-out
  followed it.

Otherwise the browser only leaves the application, and the session at the
provider stays. The next sign-in can then succeed without a password. If 64
sign-outs already wait for a provider, the browser gets HTTP 503 and can try
again.

Differences from Cognito:

- A pool with an inbound federation trigger is refused, and so is a pool whose
  users sign in with an email address or a phone number.
- The status of a user is `CONFIRMED`, not `EXTERNAL_PROVIDER`.
- The first sign-in of a user takes some seconds longer if the pool has a
  `PreSignUp` trigger. Tenka then adds the user with a user import job of the
  emulator, because `AdminCreateUser` would run the trigger a second time with
  `PreSignUp_AdminCreateUser`. The job uses the role `tenka-cognito-import`,
  which Tenka creates, and appears in `ListUserImportJobs`. The sign-in fails
  with HTTP 409 if the role has another trust policy, a permissions boundary, or
  any policy other than the one that Tenka writes. Tenka also checks a role that
  it has just created, and does not change such a role. The role belongs to
  Tenka: nobody else may use or change it while a simulator runs. IAM has no
  conditional change, so Tenka can replace a policy that somebody adds to the role
  during this check, and does not see a change after it.
- An import does not report the `sub` of its user. It gives the user a random
  value of 43 characters in the attribute `zoneinfo`, and only a user with that
  value counts as the imported one. Tenka then puts the mapped value there, or
  removes the attribute, before the user gets the link to the identity. A pool
  with a `PreSignUp` trigger is refused if `zoneinfo` cannot be changed. If the
  pool allows fewer characters in it, no user is added and the sign-in fails.
- Sign-ins of the same user run one after another, each until it has its code.
- There is no Cognito session. Each sign-in goes to the identity provider.
- Sign-ins in progress are kept in memory and end with the process.

### Claims of the token trigger

The AWS Emulator issues the tokens and does not run the
[pre token generation trigger](https://docs.aws.amazon.com/cognito/latest/developerguide/user-pool-lambda-pre-token-generation.html)
for these sign-ins. Tenka calls it with the version 1 event
`TokenGeneration_HostedAuth` before the code is issued. An ID token of the
emulator contains the custom attributes of the user, so Tenka writes each
claim in `claimsToAddOrOverride` to the attribute of the same name.

The sign-in fails, and the attributes stay as they were, in these cases:

- The function reports an error or gives an answer that Cognito would not
  recognize. The application gets the error at its callback address.
- A claim is not a `custom:` attribute of the pool, has an empty value, or is
  missing from the `ReadAttributes` of the client.
- The answer has `claimsToSuppress` or `groupOverrideDetails`.
- `PreTokenGenerationConfig` selects `V2_0` or later.

This differs from Cognito in the following ways:

- The claims are visible as attributes in `AdminGetUser`. The events of later
  sign-ins do not show them.
- At each sign-in, Tenka removes the claims that the trigger no longer returns
  and restores what the attributes held before. After a restart of the
  simulator it no longer knows which attributes were claims, and keeps them.
- The trigger does not run when the emulator issues tokens for a refresh token.
