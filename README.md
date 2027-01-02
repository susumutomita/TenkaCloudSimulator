# TenkaCloud Simulator

English | [日本語](README.ja.md)

An independent learning simulator for cloud APIs and console workflows, without a cloud account.
AWS is the main focus, with limited Google Cloud, Azure and optional Sakura support.
Supported console actions and APIs share the same SQLite state.
In CloudFormation, choose **Create stack** to paste or upload YAML or JSON, choose **Next** to validate it, supply parameters, acknowledge any required IAM capability, then review and choose **Submit**. The VPC example runs with default settings. Open a stack for events and outputs, or select it to delete its managed resources. Updates and change sets are unsupported. Terraform can create and destroy a stack with [`aws_cloudformation_stack`](docs/cloudformation-rest.md#read-the-template-back-and-repeat-a-deletion). A template can also run a local Lambda function as a [custom resource](docs/cloudformation-callbacks.md); such a stack is created and deleted in the background. A Python function can call the API Gateway stages of the same simulator [with their AWS URLs](docs/lambda.md#関数内http), and nothing else.
EC2 offers **Create VPC** and, for local administrators using the [VM runtime](docs/start.md#explicit-battle-runtime-linux-and-macos), **Launch instances** with the first configured AMI prefilled.
New EC2-owned VPCs have one [main route table and a read-only IPv4 `local` route](docs/ec2-read-discovery.md#native-vpc-lifecycle); each [block added later](docs/ec2-vpc-addresses.md) brings its own. The VPC console shows which subnets use the main table without an explicit association. [Route table reads](docs/ec2-read-discovery.md#route-table-readback) support bounded regional pages and an explicit-only subnet association filter. There is no automatic migration. An operator can [repair one legacy native VPC on a stopped copy](docs/ec2-legacy-native-main-repair.md); CloudFormation ownership is unchanged. Native subnet [settings](docs/ec2-native-subnet.md) save the public IPv4 auto-assign preference without allocating an address or forwarding traffic.

One Go binary includes the consoles, API reference, SQLite and Python Lambda runtime.
The reference sends real requests to your simulator. Entries of the AWS service catalog [fill in the service that they are for](docs/aws-catalog.md#console-and-api-reference).
**Running a built binary needs no Go, Node.js, host Python, Docker, external database
or real cloud connection. Use dummy credentials and practice data only.**

An explicitly configured Battle VM runtime is separate from these default API
simulation requirements: it needs Linux or macOS (amd64 or arm64; WSL2 on Windows), a trusted pinned QEMU/firmware/image
bundle and private operator configuration. Host clock qualification is also
required; enabling the flag does not establish it. See [opt-in runtime setup](docs/start.md#explicit-battle-runtime-linux-and-macos).
Battle capability discovery resolves only after the retained instance is ready and its exact CloudFormation stack is complete.
A CloudFormation instance must use a subnet and security groups declared by that same stack, all in one VPC. Invalid placement is rejected before any pending stack or guest launch is published.


[AWS Cost and Usage Reports](docs/cost-usage-reports.md) can deliver a reproducible CSV of current local S3 storage to a native bucket. [Cost Explorer](docs/cost-explorer.md) queries those observations with operator-defined synthetic pricing, bucket tags, grouping and a two-sample forecast. If a source has invalid stored S3 tags, the previous report and measurements remain available.

[Timestream for LiveAnalytics](docs/timestream-records.md) stores versioned measurements in local tables. Use the native ingest and query clients or the Cloudscape table view to write and read timestamped values.

AWS Serverless Application Repository can publish, read and list application versions from a SAM template and report the derived parameters and capabilities. `CreateCloudFormationTemplate` hands a version that the simulator's CloudFormation can deploy to its `CreateStack` through a link that lives for one hour; SAM templates (there is no SAM transform) and change sets are refused. [Versions, hand-off and limits](docs/aws-serverlessrepo.md)
AWS Serverless Application Repository also lists the nested applications a version's template names and unshares an application from the team's own organization, which then cannot be shared with it again. [Nested applications and unsharing](docs/aws-serverlessrepo.md#nested-applications)

AWS Resilience Hub stores resiliency policies and applications, takes a topology template as the draft of an application, and publishes and lists numbered versions of it, and assesses a version against the policy with a few documented rules of the simulator, not of AWS; it resolves no resources. [Operations and limits](docs/aws-resilience-hub.md)

AWS Well-Architected Tool can import a custom lens, publish it, review a workload, and compare the current answers with recorded milestones. Reattaching the same custom lens restores its saved review. [Custom lens workflow](docs/wellarchitected-custom-lenses.md)
AWS IoT Greengrass V2 stores private component versions from JSON or YAML recipes and deployments to local AWS IoT things and thing groups, with revisions, cancel and delete; no device runs them. The operator can report synthetic core devices with their installed components, and their deployments stay queued. The V1 API, which AWS retired on October 7, 2026, is not served. [Greengrass workflow](docs/aws-iot-greengrass.md)


Amazon GuardDuty generates sample findings of seven documented types, and finds a stopped or deleted trail and a disabled S3 bucket public access block in the CloudTrail events that the simulator records; each such finding names its event. It archives new findings that match suppression rules, queries them with finding criteria, and stores member accounts; no other data source is read. [Findings and members](docs/aws-guardduty.md)

AWS Resource Explorer searches the resources stored in your simulator at request time, including S3 buckets, DynamoDB tables, IAM roles, EC2 network resources, Lambda functions and the other native stores listed in its page, honouring the view filter, the index Region and type, and IAM, and refuses any query outside a documented syntax subset. [Search scope and syntax](docs/aws-resource-explorer.md)

Amazon Q Developer in chat applications (AWS Chatbot) stores Amazon Chime webhook, Slack channel and Microsoft Teams channel configurations with their guardrail policy ARNs, custom actions and the associations between them, and records the messages published to a configuration's local SNS topics in an operator-readable sink instead of posting to any chat client. Slack workspaces and Teams teams are synthetic entries the operator declares with `--chatbot-workspaces-file`; no OAuth happens and guardrails are stored, not evaluated. [Chat configurations and the local sink](docs/aws-chatbot.md)

AWS re:Post Private stores spaces, channels, administrators and roles. With `--repostspace-member principal=accessor-id`, participants can read questions in channels where they hold both space and channel grants. The channel role `ASKER` enables posting. The local board uses the simulator login. The native management API still checks IAM against the space ARN and refuses email invitations. [Set up member access and ask a question](docs/aws-repostspace.md)

AWS End User Messaging Push stores projects and their FCM and APNs channels and sends push messages to device addresses into a local sink the team operator reads; no device, Apple or Google service is contacted, and the endpoint APIs AWS retired with Amazon Pinpoint are not served. [Channels, sends and limits](docs/aws-end-user-messaging-push.md)

Amazon WorkSpaces Applications stores Elastic fleets, stacks and their associations, and a user pool with stack assignments; starting a fleet fails with a reason and leaves it STOPPED, no streaming session, streaming URL or email is created, and image-based fleets are refused because the simulator has no images. [Fleets, users and limits](docs/aws-workspaces-applications.md)

## Start and sign in

From the repository root, with **Go 1.26.3 or newer, GNU make and a POSIX shell** installed:

```sh
make start
```

This builds the current source and starts at `127.0.0.1:4566`, reusing
`./practice.db` and `./simulator-token`. A failed build never starts an old binary.
For a temporary session, pass `--state :memory:` when running the simulator
directly. Committed resources survive a canceled request during that session.
Stopping the simulator discards the in-memory state.

1. Open <http://127.0.0.1:4566/_simulator/console/>.
2. Choose **Choose token file**, select `simulator-token`, then **Open sandbox**.
   The browser reads the file locally and sends the token only when you sign in.
   You can also paste the token into the masked field.
3. Press **Ctrl+C** to stop. Restart with `make start` to keep your saved resources.

The operator token controls this environment. Keep it out of Git, logs and screen
recordings, and never give it to participants. New token files use mode `0600`.
Interactive startup can display the token; redirected output and CI suppress it.
**Account → Sign out** ends only that browser session.

More: [startup options and existing binaries](docs/start.md),
[starting an application with the current simulator](docs/start.md#start-an-application-with-the-current-simulator),
[token-file help](docs/login-token-file.md), [sessions](docs/console-sessions.md).
This README describes this source tree; main and released binaries may differ,
including Lambda Tail support. Check the [binary's source/version](docs/releases.md).
The [release workflow](docs/releases.md#asset-contract) packages Rust separately as `tenkacloud-simulator-rust_<os>_<arch>`. Check its own SHA-256 before use.

### Optional: local Cognito and Entra sign-in sample

With this source's built binary, run `./dist/tenkacloud-simulator local-sso`
to try one synthetic sign-in through the built-in Entra SAML and Cognito
components. An isolated browser trust store is required. It does not replace
ordinary Simulator sign-in. Use `--callback-url` to enroll one explicitly selected
HTTPS loopback application instead. See the [local SSO guide](docs/local-sso.md).
The IdP creates one synthetic account per run. Every successful SAML
assertion to its one enrolled SP carries a synthetic `.invalid` email.
A configured Cognito client receives it in the ID token only with an
explicit mapping and `email` scope; the sample still uses `openid` only.
There is no verification claim, and a restart creates a different address.
See [local SAML mapping](docs/azure-entra-local-saml.md#using-the-synthetic-email-in-a-local-cognito-client).

The separate [signed configuration API](docs/design/cognito-federation-configuration.md)
can save a public app client before its SAML provider exists. Pass an explicit
empty provider list; the client cannot sign in until an authorized update
attaches a registered provider in the same pool.
Retrying an exact signed SAML provider save returns its existing settings
without changing trust. Certificate rotation is not supported by this API.

### Sign in to an existing loopback SAML service provider

Use [`entra-saml`](docs/azure-entra-local-saml.md#run-with-an-existing-service-provider)
with an existing SP entity ID, exact HTTPS assertion consumer URL and public
request-signing certificate. This command runs one isolated synthetic Entra
identity provider. The SP administrator registers the returned metadata.
No directory, client or application is created on the SP.
Use [deferred enrollment](docs/azure-entra-local-saml.md#publish-metadata-before-the-service-provider-exists)
to publish metadata before the SP has issued its request-signing certificate.

### Optional: set up local SAML for your own test app

Use [`local-saml-setup`](docs/local-saml-setup.md) with your own local HTTPS
callback. The command starts a disposable loopback environment with a
new Cognito pool and an inactive app client. Use the signed management API
to register the built-in Entra fixture and attach it to that client.
The optional `--client-scopes` argument sets the client's allowed scopes
at creation. The client stays inactive until the caller completes both steps.
In `--interactive` mode a request without `identity_provider` opens the
Cognito login page. It offers the currently assigned SAML providers that
support the requested callback and scopes. Direct SAML sign-in is unchanged.
An active client's registered HTTPS callback origin can read the pool's
public verification keys from a same-site browser fetch without credentials.
Ordinary Simulator startup is unchanged. Add an explicit
`--logout-url` on the callback's HTTPS origin to test the synthetic Entra
fixture's signed Cognito single logout. Existing JWTs retain their own expiry.
The exact app root `/` is a valid sign-out target. Direct SAML sign-in
accepts Cognito's optional `lang` parameter. The ID token carries the verified
federated identity in `identities`. Use `--provider-name` to name the local
Entra registration and `--pre-token-generation` to opt in to an application
trigger over an inherited private socket. Add `--parameter-store` only if the
application needs signed `GetParameter` and `PutParameter` for this run.
For repeated manual tests, add `--interactive` together with `--logout-url`.
The test sign-in page links to the running Entra fixture's read-only SAML
settings. Sign out before signing back in, or opt in to independent sessions
with `--parallel-sign-ins`. Every sign-in needs a fresh signed request and a
new private code. The interactive directory lasts up to eight hours. The
default run still allows one sign-in and lasts ten minutes.

With `--firehose-s3-delivery`, verified DirectPut streams buffer producer bytes and deliver them to the team's native S3 bucket under an existing Firehose IAM role. [Firehose delivery](docs/firehose-delivery.md)

### Route AWS CLI and SDK requests through one endpoint

To use the simulator [next to an AWS
Emulator](docs/aws-service-routing.md#start-next-to-an-aws-emulator), give it the
emulator's directory with `--aws-emulator-dir`. A default policy names the owner
of each service. With `--aws-support-dir`, the simulator also makes public Lambda layers
and container images from public packages, and keeps the parameters and the
Shield Advanced subscription that you set for the next start. With `--entra-directory`,
Node.js functions and container builds reach a local Entra directory by its official
host names. The simulator itself downloads something only for `--aws-support-dir`.
A request of a container build to a [sign-in domain](docs/aws-codebuild.md) has at
most 64 KiB. It waits up to 25 seconds while a SAML sign-in changes the user pool
(then HTTP 503), and the emulator has another 25 seconds to answer (then HTTP 502).

Run [a synthetic GitHub App](docs/github-app.md) with `github-app serve`
to let a Lambda function list selected repositories on a local Forgejo
and a container build clone one with a short-lived installation token.
Only the guests map the GitHub host names to the loopback service.

[Select services at startup](docs/aws-service-routing.md) with `--aws-route`.
For example, `--aws-route '*=aws-emulator' --aws-route ssm=tenka` keeps SSM
in this process and delegates the other supported signing services to a
separately started local AWS Emulator. An explicit `--aws-emulator-dir`
supplies the local port and TLS configuration. Clients keep one
`AWS_ENDPOINT_URL`. The default startup requires no second process.

You can also keep the owners in a Cedar policy file with
[`--aws-delegation-policy`](docs/aws-service-routing.md#name-the-owners-in-a-policy-file),
which replaces the default policy. To move a service between the two emulators,
edit the file. `--print-aws-delegation` lists the resolved owners without starting.

The native Rust program has `--aws-emulator-dir` and `--aws-route` with the same default
owners. It has no `--aws-delegation-policy` and no `github-app serve` yet, and its `--help`
names only what it has. It was compared with the Go program beside a stand-in for the
AWS Emulator. Beside the official one, one application platform was deployed and passed
its own end-to-end check with commit `6f759342` on 2027-01-02. Other uses beside the
official one are not verified.

A CloudFormation stack in the AWS Emulator can
[change the responses of its REST API methods](docs/aws-service-routing.md#change-the-responses-of-a-method-that-exists),
which the emulator alone refuses. Once Tenka manages the responses, it can also
update request templates without replacing the integration. The stack role or
caller needs API Gateway read access to the API's stages and deployments so the
helper can check stage assignments and identify unused snapshots.

For CloudFormation stacks with REST API mock integrations, a policy can also assign
[API Gateway methods](docs/aws-service-routing.md#update-api-gateway-methods)
to Tenka. This lets a stack update a path and replace request templates through
the local emulator's API Gateway operations.

Every operation of a delegated service reaches the AWS Emulator, which owns
its parameters, results and errors. S3 objects can have any size. See
[the limits of a delegated request](docs/aws-service-routing.md#dispatch-rules).

A Node.js function that gets Tenka's compatibility layer can also call the
[token and revocation endpoints of a user pool
domain](docs/aws-service-routing.md#token-endpoints-of-user-pool-domains) that
the emulator serves. The emulator drops its `Authorization` header.

Node.js functions in the AWS Emulator can call hosts outside it if you
[select each host](docs/aws-service-routing.md#let-functions-reach-selected-hosts)
with `--aws-lambda-host`. Tenka then sends these requests to the real host or to
a local service. This is off by default.

[ZIP functions](docs/aws-service-routing.md#zip-functions-in-the-aws-emulator)
stay in the AWS Emulator even when you enable the container engine. The Node.js
layer also supplies missing `Buffer` aliases such as `readUint32BE` when the
runtime has the corresponding `readUInt32BE` method.

The AWS Emulator does not run Lambda functions with a container image. With
[`--aws-lambda-engine`](docs/aws-service-routing.md#run-functions-with-a-container-image),
Tenka runs these images in a local container engine. This is also off by default.
Most names of AWS services in the function's Region, but not those of Amazon S3,
lead to the simulator there.

When the emulator gives a function URL or its container registry an address on this
computer, Tenka [serves that address](docs/aws-service-routing.md#addresses-of-function-urls-and-of-the-registry),
on the loopback only.

One kind of start turns these choices on by itself: with `--state :memory:`,
`--aws-emulator-dir`, `--aws-sdk-dir` and the routes `*=aws-emulator` and
`cloudformation.resources=tenka`, but without a policy file. Functions then reach
every public host over HTTPS. If `docker` answers, CodeBuild builds and functions
with an image run in containers on the network `bridge`. `--aws-support-dir`,
with its downloads, is a directory next to that of the emulator. If the emulator runs
in a container of `docker` with less than 4 GiB of memory, the simulator raises that
limit to 4 GiB, but to at most half of the engine's memory. **A project in
privileged mode gets a privileged container, and whoever can start a build of
it controls the container engine.** The simulator prints what it chose, and
[how far each stack and build is](docs/aws-service-routing.md#see-the-progress). An
option that you give wins, for example `--build-privileged=false`. See
[the list of choices](docs/aws-service-routing.md#a-start-script-that-knows-only-the-emulator).

A template can name a Route 53 hosted zone that your AWS account already has. Give the
simulator that zone with `--hosted-zone <hosted zone ID>=<domain name>`. See
[hosted zones that exist already](docs/aws-service-routing.md#hosted-zones-that-exist-already).

The AWS Emulator ignores most policy statements that have a condition, so it can
refuse a role that AWS allows to create a stack. Tenka can
[evaluate these conditions](docs/aws-service-routing.md#conditions-of-a-roles-policies).
For each such request it creates a role in the AWS Emulator and deletes it later.
The default policy turns this on. If you name the owners yourself, it stays off
until you add `--aws-route iam.policy-conditions=tenka`, or the line for it to
your policy file.

For stack changes this includes checking `aws:RequestedRegion` on the
stack operation separately from the resources it changes.

You can also delegate Application Auto Scaling and CodePipeline to inspect
resources created by the same backend's CloudFormation service.

For S3-backed mixed stacks, the optional [delegated provider build](tools/aws-emulator-provider/)
adds an IAM policy, software-token MFA provisioning and operator-supplied
Lambda layers inside the process that creates the resources.

The optional [CloudFormation resource providers](docs/aws-service-routing.md#cloudformation-resource-providers)
support WAF control-plane resources and software-token MFA on new,
pool-only stacks. Unfiltered `DescribeStacks` includes composite outputs when
all routed stacks in the region are ready and fit in one response. The separate
[Entra application directory](docs/azure-entra-graph.md) supports explicit
application registration on loopback. An operator can grant a client read
access or explicitly authorize it to instantiate a non-gallery template.
Only explicit consent with both `--tenant-id` and `--assignment-permission
AppRoleAssignment.ReadWrite.All` enables the client to manage user assignments.
For synthetic SAML claim mapping, explicitly select one policy permission
and the directory tenant. See [claims mapping policies](docs/azure-entra-graph.md#claims-mapping-policies)
for supported mappings, grants and limitations.
For read-only access to the synthetic directory member, add
`--tenant-id UUID --user-permission User.Read.All` at registration.
See [directory users](docs/azure-entra-graph.md#list-directory-users) for the supported fields
and queries, which include a search by proxy address.
Repeat the option with `User.Invite.All` to test how an application handles a
[refused invitation](docs/azure-entra-graph.md#invite-a-user). No invitation
succeeds, and none creates a guest or sends mail.
`--tenant-id UUID --organization-permission Organization.Read.All` allows
reading the verified domain.
`--tenant-id UUID --group-permission Group.ReadWrite.All` allows searching
[groups](docs/azure-entra-graph.md#search-groups). The directory has none.
Readers can list registered service principals and inspect their outgoing
Graph role assignments. A directory-bound SAML IdP uses the explicitly
selected Graph signing certificate. The in-process directory supports storing a
synthetic SAML application in SQLite and enforcing user assignments at sign-in.
Use `entra-graph serve --directory "$workspace/directory" --saml` to attach
one interactive SAML issuer to that run's directory. This requires private
operator enrollment and explicit assignment. The operator commands
`create-saml-application` and `assign-saml-user` perform these separate Graph
operations. Separate processes stay isolated.
Use `--saml-applications` instead to sign in to
[every enterprise application](docs/azure-entra-graph.md#sign-in-to-every-enterprise-application)
that a client configures through Graph, each with its own identifier, reply
URLs and certificate. No further command is needed after startup.
Use [`rename-saml-application`](docs/azure-entra-graph.md#operator-commands-for-the-disposable-directory)
to change a non-gallery application's display name after registration.
The command checks the tenant, object, application and principal IDs from
the creation receipt. It does not grant access or replace the signing key.

A synthetic member has the address `user-<object id>@tenant-<last 12 characters of the tenant id>.entra.invalid`.
The domain has 33 characters, so an application can register it as an identifier of an Amazon Cognito identity provider (at most 40).
Earlier releases used the whole tenant id. The address of an existing directory therefore changes: read it again wherever an application stored it.
At every start the simulator holds such values against the official AWS models and does not start with one that AWS refuses;
see [values that applications pass on to AWS](docs/aws-catalog.md#values-that-applications-pass-on-to-aws).

When AWS Emulator runs in a container, opt in to
[loopback CloudFront viewers](docs/aws-service-routing.md#loopback-cloudfront-viewers)
to read objects from S3-backed distributions on the host, or give every distribution
[a domain name](docs/aws-service-routing.md#names-of-distributions).

For an isolated [HTTPS SDK profile](docs/aws-service-routing.md#temporary-https-sdk-profile),
add `--aws-sdk-dir` with a new directory path. The generated profile uses
path-style S3 URLs and signs request bodies. A separate `--ssm-key-file`
enables [Standard SecureString](docs/ssm-parameters.md#securestring) in the
native Parameter Store. Keep that private key with the matching state across
restarts. Use only test data.

### Connect clients that do not use HTTP

Some resources serve the clients of their own protocol on a TCP port of
`127.0.0.1` for as long as they exist. The service returns the endpoint, and
`GET /_simulator/v1/local-ports` lists all that you may connect to:

- Redis: ElastiCache and MemoryDB clusters
- CQL (Cassandra): Amazon Keyspaces, one port for a Region with a keyspace
- MongoDB: DocumentDB clusters with an instance
- NFS version 3: file shares of Storage Gateway, FSx for OpenZFS file systems
- SFTP: servers of AWS Transfer Family

Most clients sign in with a simulator access token or an access key. SFTP users
have an SSH key, and an NFS client needs only the secret path of its share or
volume. These ports open only in a standalone simulator with authentication,
never with `--allow-remote`. How to connect and sign in is in the
[local ports guide](docs/local-ports.md).

## Try it: run a Python Lambda and read its output

Prefer the browser? In the local console, open **Lambda → Create function**, choose an existing execution role, edit the Python sample in CodeMirror, and create it. Use **Code → Deploy code**, then **Test** to run it without making a ZIP yourself. Deployed handler source can be reopened after reload, including existing Python ZIP functions. Deploy preserves the other ZIP files. Reading source requires `lambda:GetFunction`; editing also requires `lambda:UpdateFunctionCode`. Unsaved drafts remain in memory; download them before leaving. See [console limits](docs/lambda.md).

Use the operator session above. In the **AWS** console:

1. Open **IAM → Roles → Create role**. Choose **AWS service → Lambda**, leave
   permissions empty, and create a role named `hello-role`.
2. Open **Lambda → Create function**. Name it `hello-local` and choose
   `hello-role` under **Permissions → Existing role**. Choose **Create function**.
3. Save this as `lambda_function.py` and ZIP that file at the archive root
   using your usual ZIP tool. No host Python is needed to run the function.

```python
def lambda_handler(event, context):
    print("Hello from local Lambda", flush=True)
    return {"message": "hello", "event": event}
```

4. In the function's **Code** tab, upload the ZIP and choose **Deploy**.
5. Open **Test**, enter `{"name":"world"}`, select **Include log tail for this
   test**, then choose **Test**. The response contains your event; the log shows
   `Hello from local Lambda`.

Tail is **off by default**. For the API, explicitly send `X-Amz-Log-Type: Tail`
with synchronous Invoke; `X-Amz-Log-Result` contains base64-encoded output,
up to the last **4 KiB**. Logs can contain sensitive values. Every run also writes
its output to [CloudWatch Logs](docs/cloudwatch-logs.md#lambda-functions); stdout then
stderr is not chronological interleaving. Tail uses the existing `lambda:InvokeFunction` permission.

Python 3.12 only, 128 MiB guest memory, 1–60 second timeout, and no arbitrary
network access. The empty role is enough for this example; S3/SSM calls need
explicit role permissions. See [Lambda APIs, ZIP limits and SDK bridge](docs/lambda.md).

## Find a service guide

Native IAM recognizes the pinned AWS-managed CloudWatch Lambda Insights policy
for role attachment. Native CloudFormation can combine one catalog policy
with inline policies on a service role when IAM is also native. The policy
does not install or run the Lambda Insights extension.

Each guide lists the supported operations and limits. An API does not imply a
console, CloudFormation adapter or Challenge integration. When a client
disconnects before a write to an AWS catalog service commits, the change is
normally [rolled back](docs/aws-catalog.md#routing-and-authorization).

- **Storage and data:** [S3](docs/s3.md) ([multipart](docs/s3-multipart.md)),
  [DynamoDB](docs/dynamodb.md), [Parameter Store](docs/ssm-parameters.md).
  S3 saves a bucket default storage class (`STANDARD` or `INTELLIGENT_TIERING`)
  that later `PutObject` and `CreateMultipartUpload` writes without
  `x-amz-storage-class` inherit; an explicit class of either kind wins. The class
  is a saved label: access tiers and pricing are not simulated, and archive
  classes and restore remain unsupported. A
  [lifecycle rule](docs/s3.md#ライフサイクルルール) removes objects under a prefix
  after a number of days.
  `GetObject` and `HeadObject` also accept `If-Match` lists without empty elements
  when a strong tag matches the selected version. Write conditions are unchanged.
  An AWS SDK works with its default checksum settings: the checksum, user metadata
  and system headers it sends are saved with the version. `CopyObject`,
  `DeleteObjects` and `ListObjects` are available too.
- Manage customer pricing plans, group real local Organizations accounts, and read synthetic monthly costs through [AWS Billing Conductor](docs/billing-conductor-pricing.md).
- **Systems Manager documents:** [default-version metadata and version history](docs/ssm-documents.md).
  In the local console, Details reads saved metadata without loading the definition.
  Content lists versions and compares selected definitions. Neither tab executes them.
- [CloudFormation stack deletion](docs/cloudformation-rest.md) works after restarting the Simulator on the original host. An unresolved VM process keeps the stack and its resources in place.
- With a trusted guest image, `AWS::EC2::Instance` boots a real virtual machine with the memory of its instance type, and its [open web ports](docs/start.md#the-instance-and-its-public-ports) answer HTTP requests to any path on the simulator's own port.
- An assumed role can store and page through [custom inventory for a managed instance](docs/ssm-custom-inventory.md) when the local EC2 runtime is configured. Successful owner-checked stack deletion retires its snapshots atomically; a refused deletion preserves them without restoring node readiness.
- **Functions and messaging:** [Lambda](docs/lambda.md), [API Gateway](docs/apigateway.md)
  ([view the saved deployment for a REST stage](docs/apigateway.md#console-and-evidence)),
  [SQS](docs/sqs.md), [SNS](docs/sns.md) ([Standard topic creation in the console](docs/sns.md#standard-topics-in-the-console), local HTTP/HTTPS subscriptions, native SQS fanout and scoped notification topic policies),
  [CloudWatch Logs](docs/cloudwatch-logs.md) with retention and the [output of Lambda functions](docs/cloudwatch-logs.md#lambda-functions), and [CloudWatch custom samples, statistics and local threshold alarms](docs/cloudwatch-metrics.md). The CloudWatch console reads evaluated metric alarms and their samples; five monitoring Query examples are available in the API reference.
  A Lambda function can have a public [function URL](docs/lambda.md#関数url) without API Gateway: create it with the SDK or `AWS::Lambda::Url`, grant everyone its two actions, and call it on the simulator's own port.
  When a REST stage passes `/feed/` to a Lambda proxy through `/{proxy+}`, the function receives `feed/` in `pathParameters.proxy`. This also applies to [calls from another Lambda](docs/lambda.md#関数内http).
- [CodeStar Notifications](docs/aws-codestar-notifications.md) delivers local CodeCommit branch changes through Standard SNS topics to subscribed SQS queues. Manage rules in the English or Japanese Cloudscape console.
- [AWS Support](docs/aws-support.md) stores practice cases, follow-up messages and small attachments in the team's local database. A case can carry the AMS Advanced incident service code.
- [Migration Hub](docs/aws-migration-hub.md) tracks task and application reports against a team’s local S3 inventory. Import the CSV through Application Discovery Service and read progress, history and server associations through Migration Hub.
- [Application Discovery Service](docs/aws-application-discovery.md) counts that inventory, exports it to a ZIP archive, deletes servers from it and manages synthetic agents that the team operator reports. Start with `--discovery-cloud-map-service <service ID>` to run an exercise collector: an agent that participants start and stop and that adds the servers which one existing Cloud Map HTTP service declares. It is not the AWS Discovery Agent and scans no host.
- [AWS Cloud Control API](docs/aws-cloud-control.md) creates, reads, updates and deletes native SSM Standard String parameters. Follow the returned request token to completion or cancel a pending change.
- [Cloud9 environment sharing](docs/aws-cloud9.md) stores environment membership and permissions in the team database. Invite an active local STS session of a native IAM role through the Cloud9 Console, SDK or API reference.
- [CodeCommit](docs/aws-codecommit.md) stores local Git files, commits and branch tips in the owning repository. Open its Console details to edit a file, inspect a parent commit or create a branch at that revision.
- **Identity and secrets:** [IAM](docs/iam.md), [native SDK / STS](docs/sts-native.md),
  [Secrets Manager](docs/secrets-manager.md), [KMS](docs/kms.md), [WAFv2](docs/wafv2.md).
  [IAM access-key metadata](docs/iam.md#ユーザーとアクセスキーのメタデータ) supports listing
  keys and changing their saved status. It does not issue usable credentials.
  A role can have a [permissions boundary](docs/iam.md#アクセス許可の境界), so an
  exercise can let participants create roles within a limit.
  A [local KMS grant](docs/kms.md#grants-for-a-local-iam-role) can give an existing IAM role access to one key’s metadata. Create, list and revoke it with the KMS SDK. The SDK also supports [scheduling and canceling key deletion](docs/kms.md#scheduled-key-deletion).
  Manage role trust in the IAM Console, read the role in the API reference and
  assume it through the local STS SDK.
  Role sessions can sign S3 requests, as `aws s3 cp` does
  ([native signed S3](docs/design/native-s3-signed-role.md)), except when S3 is left to
  the AWS Emulator. A virtual machine gets the
  [credentials of its instance role](docs/ec2-instance-role.md).
  A participant's console sign-in from a handoff code lasts
  [as long as the session that issued the code](docs/console-sessions.md).
- **CloudShell:** a [shell in the browser](docs/cloudshell.md) with an AWS CLI that is signed in
  with the participant's role. It runs in a virtual machine and needs the Battle runtime.
- **Amazon ECR** stores images in the simulator. Create an `AWS::ECR::Repository` and use
  its `RepositoryUri` inside a Battle VM with Docker and the [updated guest bundle](test/battle/README.md).
  [Sign in, push, inspect and pull an image](docs/design/0001-go-standalone.md#amazon-ecr)
  using the instance role. The password lasts 12 hours in the issuing Region.
  All repositories share 4 GiB with a state file or 512 MiB in memory.
  To delete a stack while its repository still contains images, set `EmptyOnDelete` to `true`.
  `DeleteRepository` returns `RepositoryNotEmptyException` while the repository contains images,
  unless the caller sets `force` to `true`.
  The native Rust CLI has the same repositories, images and passwords, and creates `AWS::ECR::Repository`.
  It does not serve the registry inside a virtual machine yet. With `--unsafe-no-auth` it serves the registry
  to requests whose `Host` is the registry of the `RepositoryUri`.
- **Session Manager:** the [terminal of a virtual machine](docs/ssm-terminal.md) in the console, or with
  `aws ssm start-session` and the plugin of AWS. One session at a time per machine; `StartSession` ends
  an earlier session whose page is gone, and is refused with `TargetNotConnected` while its page is open.
- **Networking:** [read-only EC2 instance discovery in the API Reference](docs/api-reference.md#aws-services-and-the-shared-endpoint),
  [EC2/VPC discovery and VPC create/delete](docs/ec2-read-discovery.md),
  [EC2-managed VPC Name and tags API](docs/ec2-read-discovery.md#native-vpc-tag-editing),
  [VPC DNS settings through the EC2 Query API and console](docs/ec2-vpc-dns-attributes.md),
  [additional IPv4 blocks and IPv6 blocks of VPCs and subnets in the SDK](docs/ec2-vpc-addresses.md),
  [managed prefix lists, DHCP option sets and subnet CIDR reservations as saved settings in the SDK](docs/ec2-vpc-configuration.md),
  [Elastic IP addresses and network interfaces as saved settings, without packets](docs/ec2-vpc-interfaces.md),
  [read-only Resource map for a selected VPC](docs/ec2-vpc-console.md#read-only-resource-map),
  [local internet gateway allocation, VPC attachment and tags in SDK and Console](docs/ec2-internet-gateways.md),
  [route tables: CloudFormation readback, native tables and explicit subnet associations](docs/ec2-read-discovery.md#route-table-readback),
  [tags on EC2-managed custom route tables in SDK and Console](docs/ec2-read-discovery.md#native-route-table-tag-editing),
  [native IPv4 routes and atomic target replacement in the console and SDK](docs/ec2-native-default-route.md),
  [IPv4 subnet lifecycle and saved subnet tag API](docs/ec2-native-subnet.md),
  [security groups: CloudFormation readback and detached groups](docs/ec2-read-discovery.md#security-group-readback),
  [security group rules for IPv4, IPv6, prefix lists and other groups, saved without filtering; the ingress rules of a CloudFormation stack filter, and can be revoked while its virtual machine runs](docs/ec2-vpc-security-group-rules.md),
  [tags on EC2-managed security groups in SDK and Console](docs/ec2-read-discovery.md#native-security-group-tag-editing),
  [network ACL rules for IPv4, IPv6 and ICMP, and saved native subnet associations](docs/ec2-detached-network-acls.md),
  [VPC creation and the limited VPC-and-subnet option in the Console](docs/ec2-read-discovery.md#console-vpc-and-one-subnet),
  [regional VPC console pages and saved-resource links](docs/ec2-vpc-console.md),
  [VPC deletion with a review of its components in the Console](docs/ec2-vpc-console.md#delete-a-vpc-with-its-components),
  [Elastic Load Balancing](docs/elb.md) (Lambda functions and virtual machines as targets, CloudFormation, Console placement, listener and target health views, editable health check paths, and 16 Query presets),
  [CloudFront VPC origins](docs/cloudfront-vpc-origin.md),
  [CloudFront distributions, Console saved-content downloads and invalidation](docs/cloudfront-local-content.md),
  [Route 53 public zones and one-PTR Console](docs/route53.md#console-browse-public-zones-and-create-one-ptr).
- **Scaling:** [Create a scaling plan in the Console and read back local DynamoDB table capacity](docs/autoscaling-plans.md).
- **Infrastructure:** [CloudFormation](docs/cloudformation-rest.md) with
  [intrinsic functions](docs/cloudformation-intrinsics.md) such as `Fn::Select`, `Fn::Join` and `Fn::Split`;
  the ID of a new stack ends with a UUID, as in AWS, and stacks from before keep their ID,
  [custom resources](docs/cloudformation-callbacks.md) and [cleanup of their S3 versions after a successful delete callback](docs/cloudformation-callbacks.md#s3-versions-written-by-a-custom-resource),
  [EC2 template preview and opt-in local instance creation in the Console](docs/ec2-read-discovery.md#instance-launch-preview-is-not-a-launch),
  [regional Web ACLs for REST stages and load balancers](docs/wafv2.md#cloudformation),
  [SSM value parameters](docs/cloudformation-ssm-parameters.md),
  [native IAM profiles](docs/cloudformation-iam-profiles.md),
  [pinned SSM policy](docs/iam-ssm-managed-policy.md).
- **Local AI inference (opt-in):** [Bedrock Runtime InvokeModel/Converse through your own
  Ollama or an optional macOS Foundation Models helper](docs/bedrock-runtime.md). Off by default; no cloud fallback, streaming or tool use. Bedrock ListFoundationModels and GetFoundationModel expose the IDs and regional ARNs of explicitly mapped local aliases through the native SDK, console and API reference. [Claude Platform on AWS messages](docs/aws-claude-platform.md#answer-messages-with-a-local-model) can use the same backend; the model that answers is not Claude.
  The native Rust build serves both with the same options.
- **Other clouds:** [Google Cloud Storage / Azure Blob Storage](docs/multicloud-storage.md),
  [Cloud Storage with the official Python clients](docs/gcp-storage.md#official-clients),
  [Azure Blob console: download the selected revision](docs/azure-blob.md#download-from-the-console),
  [Azure Blob conditional and CRC64 read limits](docs/azure-blob.md#single-range-download-subset),
  [App Engine (Python 3.12 WSGI versions, traffic splits, firewall)](docs/gcp-appengine.md)
  ([edit and verify a saved traffic split in the console](docs/gcp-appengine.md#console)),
  [Cloud DNS (bounded zone and record changes; Console SRV editor)](docs/acceptance/gcp-cloud-dns.md),
  [Telecom Network Automation blueprint drafts, review and revisions (`--enable-telco-automation`)](docs/gcp-telco-automation.md),
  [Google Cloud License Manager regional configurations and operation receipts](docs/gcp-license-manager.md),
  [Cloud Storage for Firebase bucket links (`--enable-firebase-storage`)](docs/gcp-firebase-storage.md),
  [Error Reporting groups, event triage and source log readback](docs/gcp-error-reporting.md),
  [Cloud Trace v1 ingestion, paginated trace views and lookup by saved ID](docs/gcp-trace.md),
  [Cloud Profiler v2 profiles posted by a REST client in the agent protocol or offline, with checked pprof data](docs/gcp-profiler.md),
  [Batch jobs that run a Python script per task in the contained interpreter](docs/gcp-batch.md),
  [Cloud SQL instance, database and user configuration without a database server](docs/gcp-cloudsql.md),
  [Cloud Location Finder regions, zones and filters](docs/gcp-catalog.md#cloud-location-finder),
  [Google Cloud API Gateway configuration, OpenAPI documents and regional gateway links](docs/gcp-catalog.md#api-gateway),
  [Managed Lustre instance configuration without a file system](docs/gcp-catalog.md#managed-lustre),
  [Cloud Network Insights provider configuration without probes or measurements](docs/gcp-catalog.md#cloud-network-insights),
  [BigQuery datasets, tables, rows and queries in a subset of GoogleSQL SELECT](docs/gcp-bigquery.md),
  [Bigtable tables with real rows, filters and garbage collection through REST (gRPC client libraries do not connect)](docs/gcp-bigtable.md),
  [Universal Ledger transactions with verified signatures, balances and settlement on one local ledger (`--universal-ledger-operator-key-file`)](docs/gcp-universal-ledger.md),
  [Media CDN services, origins and keysets with a local path that routes, checks signatures and caches](docs/gcp-media-cdn.md),
  [Dataflow jobs of the classic template Word_Count over Cloud Storage objects](docs/gcp-dataflow.md),
  [Workflows that run their steps, expressions, retries, parallel branches and waits, without HTTP calls or connectors](docs/gcp-workflows.md),
  [Cloud Run functions in Python 3.12 from Cloud Storage sources, without packages or network](docs/gcp-functions.md),
  [Eventarc triggers that deliver the object events of local buckets to those workflows and functions](docs/gcp-eventarc.md),
  [Earth Engine images from GeoTIFF objects, with expressions and region statistics over their pixels](docs/gcp-earth-engine.md),
  [Data Studio search, trash, sharing and purge of synthetic assets from an operator's file (`--data-studio-assets-file`)](docs/gcp-data-studio.md),
  [Cloud KMS keys that encrypt, sign and make MACs in software, with versions, rotation and destruction](docs/gcp-kms.md),
  [Secret Manager and Parameter Manager with versions, aliases, expiry and parameters that render secrets](docs/gcp-secret-manager.md),
  [Certificate Authority Service that signs real certificates and revocation lists and publishes none at a URL](docs/gcp-certificate-authority-service.md),
  [Pub/Sub topics and pull subscriptions with redelivery, ordering keys, filters, dead letters and seek (REST only, no push)](docs/gcp-pubsub.md),
  [Cloud Tasks queues with rates and retries that call the simulated App Engine](docs/gcp-cloud-tasks.md),
  [Cloud Scheduler cron jobs that publish to Pub/Sub or call App Engine](docs/gcp-cloud-scheduler.md),
  [Google Cloud console](docs/gcp-console.md),
  [saved Compute Engine global operations](docs/gcp-catalog.md#console-and-api-reference),
  [Azure console](docs/azure-console.md),
  [Azure Queue Storage (bounded named-queue operations)](docs/acceptance/azure-queue.md),
  [Azure App Configuration key-values, labels, locks, revisions and snapshots with the official client](docs/azure-app-configuration.md),
  [Azure Table Storage tables, typed entities, filters and transactions with the official client](docs/azure-table-storage.md),
  [Azure Key Vault secrets and software keys with versions, soft delete, signatures and encryption](docs/azure-key-vault.md),
  [local Entra OIDC verification fixture (not login or SAML)](docs/azure-entra-verification-fixture.md),
  [Sakura Cloud regions, zones and local disk and server plans](docs/sakura.md#regions-zones-and-plans),
  [opt-in Sakura Cloud IaaS configuration: servers, disks, switches, interfaces and packet filters, without VMs or traffic](docs/sakura.md),
  [Sakura network console and 27 local API operations for switches, bridges, interfaces and packet filters](docs/sakura.md#network-console),
  [opt-in Sakura Object Storage management console and S3-compatible data API](docs/sakura-object-storage.md),
  [opt-in Sakura AppRun configuration API and console (no container runs)](docs/sakura-apprun.md),
  [opt-in Red Hat OpenShift Service on AWS (ROSA) cluster settings through OpenShift Cluster Manager, without provisioning](docs/rosa.md),
  [opt-in VMware Cloud on AWS configuration: SDDCs, clusters, hosts and tasks, without vSphere](docs/vmware-cloud-on-aws.md).
- **Cognito User Pools:** [Local pools, directory and password sign-in](docs/design/cognito-user-pools.md). Verified local SigV4
  supports pool creation, description, listing and deletion, plus groups, administrator-created users and group membership. The team database retains immutable user subjects and both membership views across restart. A public app client supports registration, administrator confirmation, password login, refresh and revocation. Each pool publishes its signing keys at its local issuer. A signed-in participant can open **Amazon Cognito** in the Console or its linked Scalar reference to register, sign in, inspect the current subject, refresh or revoke an application session. Explicit
  [local configuration opt-in](docs/design/cognito-federation-configuration.md) adds Create/Describe for
  synthetic SAML providers and Create/Describe/Update for a bounded public federation client profile; that mode alone does not enable sign-in,
  issuance, Console or Scalar support. The separate [local SSO sample](docs/local-sso.md)
  runs an isolated browser flow on demand.
- **SimpleDB:** Native `PutAttributes` and `DeleteAttributes` accept one SDK-style `Expected` condition. It
  can compare a single value or require that an attribute be absent. The check and
  change share one transaction. Delete individual values, entire attributes or the item;
  repeat unconditional deletion safely. [Native `Select`](docs/simpledb-select.md) reads matching items or their names
  with a single predicate and paged results. Batch operations are not supported. A write that exceeds the [256-pair item limit](docs/simpledb-item-limits.md)
  is rejected atomically. In the [SimpleDB console](docs/simpledb-console.md),
  find item names by an optional exact attribute value, read an item, then conditionally replace or delete a single attribute.
  The [local API reference](docs/simpledb-console.md#create-a-practice-domain-in-the-api-reference) can also create a practice domain with the native Query API.
- **SES v2 template preview.** `TestRenderEmailTemplate` returns a MIME message from the stored subject and text or HTML body. Supply flat string values for `{{name}}` tags. The operation uses the template’s regional IAM ARN and sends no email. [AWS catalog service bounds](docs/aws-catalog-services.md)
- **SES v2 local domain verification.** Register a regional domain under `.test`, publish its three verification CNAMEs in its local public hosted zone, and inspect the current verification status. [Domain identity workflow](docs/ses-domain-identities.md)
- **SES v2 local mail.** `SendEmail` accepts simple UTF-8 messages and saved templates for a verified local sender. The operator can inspect a local receipt and download the MIME bytes that reached the team inbox. [Local mail workflow](docs/ses-domain-identities.md#send-and-inspect-a-local-message)
- **Google Cloud Interconnect locations.** Browse published Dedicated Interconnect facilities and matching Cross-Cloud Interconnect provider locations through Compute v1. [Location discovery](docs/gcp-interconnect-locations.md)
- **AWS Budgets.** Evaluate a monthly S3 usage budget against the bytes stored by your team. Read actual threshold notifications and the approval status of a manual budget action locally. [Budget workflow and permissions](docs/aws-budgets.md)
- **EC2 Image Builder.** The console and SDK manage components, image recipes, infrastructure configurations and image pipelines, and follow a local image lifecycle. The SDK can update the infrastructure configuration or pipeline and start a build manually even if the pipeline is disabled. Nothing is built and no AMI is produced. [Image Builder operations](docs/aws-imagebuilder.md)
- **AWS B2B Data Interchange.** Profiles, capabilities, transformers and partnerships are stored records. `StartTransformerJob` reads one X12 850 004010 purchase order from S3 and writes the purchase-order JSON of the AWS inbound tutorial back to S3; `GetTransformerJob` reports it. The stored mapping template is not evaluated. [Job behaviour and limits](docs/aws-b2b-data-interchange.md)
- **Amazon Managed Service for Prometheus.** Workspaces, rule groups namespaces and alert manager definitions through the SDK and console, plus a bounded data plane: remote write ingestion, instant and range queries over a PromQL subset, and recording and alerting rules evaluated on read. No notification is sent. [Operations and limits](docs/aws-managed-prometheus.md)
- **Amazon Location Service.** Geofence collections, geofences, trackers, device positions and tracker consumers through the SDK and console: documented polygon and circle rules, position filtering, 30-day retention and ENTER and EXIT events evaluated locally and kept in a bounded per-Region log instead of EventBridge. Place indexes search the places that the team operator supplies (`POST /_simulator/v1/location/places`), and every answer names that source. Maps and route calculators are metadata; map tiles and routes answer 501 because no map data exists locally. [Operations and limits](docs/aws-location.md)
- **Amazon Forecast.** Datasets, dataset groups holding one dataset of each type, and dataset import jobs that read a CSV object from the local S3 store through an IAM role, validate every row against the schema and report field statistics. Predictors and forecasts are computed from the imported target data by one baseline that the simulator defines and names (seasonal averages and quantiles); it is not an Amazon Forecast algorithm, and those are refused. `QueryForecast` returns the values. [Operations and limits](docs/aws-forecast.md)
- **AWS User Notifications.** The console and SDK manage notification configurations, event rules and channel associations; a CodeCommit branch change that matches an active rule becomes a notification readable in its Region. Nothing is delivered to channels. [User Notifications](docs/aws-user-notifications.md)
- **AWS Elastic Beanstalk.** Create applications, versions, configuration templates and environments, set general options and environment properties, update and terminate environments, and read the events of their deployments from the console or SDK. The simulator runs no instance, so every launch and update, including a configuration change, is recorded as failed. [Environment lifecycle and configuration](docs/aws-elasticbeanstalk.md)
- **Amazon EC2 Auto Scaling.** Create Auto Scaling groups on launch configurations, add simple and step scaling policies, and change the desired capacity inside the group limits by hand or by executing a policy, with cooldowns. The simulator launches no instance, so a group never has instances. [Groups, policies and cooldowns](docs/aws-ec2-auto-scaling.md)
- **Amazon EMR clusters and steps.** The SDK can run a cluster; the console lists clusters and steps, adds S3DistCp steps that copy S3 objects with the instance profile role, cancel a step and terminate the cluster. No Hadoop or instance runs. [EMR operations](docs/aws-emr.md)
- **AWS Audit Manager.** Custom controls and frameworks, assessments, manual evidence (text or a local S3 object), evidence collected from the local CloudTrail event history, and a JSON assessment report written to the local S3 bucket. [Audit workflow](docs/aws-audit-manager.md)
- **Amazon Fraud Detector.** The SDK defines variables, event types, detectors, rules, detector versions and model metadata, and `GetEventPrediction` evaluates the rules of a detector version locally; the console lists a detector's versions and rules and requests a prediction. No model is trained and no event is stored. [Fraud Detector operations](docs/aws-fraud-detector.md)
- **AWS CloudTrail.** Look up the management events of the requests your team made to the catalog services, and of changes to Lambda code, IAM access key status, S3 public access settings and Systems Manager parameters, filter them by one attribute or a time range, and start or stop the saved logging state of a trail. The unchanged AWS CLI reads the same history with `aws cloudtrail lookup-events`. The team operator can add synthetic events that an investigation exercise starts with. Request bodies are not recorded and no log file is delivered. [Event history and limits](docs/aws-cloudtrail.md)
- **AWS IAM Identity Center.** The console and SDK assign a principal ID to a permission set in the local account, follow the creation and deletion requests, and list the assignments. An assignment is a record only: there is no identity store, IAM role, portal or SSO token. [Account assignments](docs/aws-iam-identity-center.md)
- **Amazon CodeGuru Profiler (part of the service).** Agents read their configuration and post JSON profiles. The SDK and console list and read the UTC-aligned aggregated profiles, under the documented retention. No recommendation or finding is computed. The discontinued CodeGuru Security is not served. [Profiler operations and limits](docs/aws-codeguru-profiler.md)
- **Amazon CodeGuru Reviewer (part of the service).** Review a branch of a local CodeCommit repository and read the recommendations of eight simple line rules for Java and Python. The rules are the simulator's own, not Amazon CodeGuru detectors. AWS closed new associations on November 7, 2025, so AssociateRepository is refused and the operator supplies an existing association. [Reviewer operations, rules and limits](docs/aws-codeguru-reviewer.md)
- **AWS Directory Service (part of the service).** Create AWS Managed Microsoft AD directories on native EC2 subnets, with an alias and tags, and manage their users, groups and memberships through AWS Directory Service Data. A trust between two local directories verifies only when both sides exist with complementary directions and the same trust password, of which only a salted digest is kept. No domain controller runs: LDAP, Kerberos, DNS, SMB, domain join and sign-in are not served. [Directories, trusts, accounts and limits](docs/aws-directory-service.md)
- **AWS IoT TwinMaker.** Workspaces, scenes, component types with inherited static property definitions, and entities in a parent-child tree with validated component property values; GetPropertyValue answers entity-specific static values and defaults. Time-series data, data connectors and knowledge-graph queries are refused. [TwinMaker operations and limits](docs/aws-iot-twinmaker.md)
- **Amazon Elastic Kubernetes Service.** The SDK creates clusters, managed node groups, Fargate profiles and access entries with namespace- or cluster-scoped access policies; the first three go from CREATING to ACTIVE and from DELETING to gone on the simulator clock. Each ACTIVE cluster answers a small Kubernetes API for namespaces and Pods below `/_eks/` of the same HTTP port, to the token of `aws eks get-token` and as the access policies of its role allow. A Pod of one official `python:3.12` container with a `python3 -c` command that matches a Fargate profile runs in the simulator's own Python, with its real phase, exit code and log. The console creates and deletes Fargate profiles, and shows namespaces, Pods and their logs when you paste such a token. Node groups are metadata only, and no node or add-on runs. [EKS operations and limits](docs/aws-eks.md)
- **AWS Account Management.** The console and SDK can rename the local account, replace its primary contact, and manage its three alternate contacts. Each team keeps its own account data. [Account operations](docs/aws-account-management.md)
- **Amazon WorkSpaces Thin Client environments and devices.** The console and SDK create, update, list and delete environments, each with a local activation code. Older environments in Tokyo remain readable and deletable. The simulator has no Thin Client hardware: its operator registers synthetic devices with an activation code, and the SDK reads, updates, deregisters and deletes them. Software set operations are refused. [Environment and device operations](docs/aws-workspaces-thin-client.md)
- **AWS CodeDeploy.** The console and SDK can create deployment groups and deployments for the Server platform, read and list them, and stop a deployment. Nothing is deployed: a deployment fails with `NO_INSTANCES` after 10 seconds unless it is stopped, and a rollback request only records a message. [CodeDeploy operations and limits](docs/aws-codedeploy.md)
- **AWS Clean Rooms.** Collaborations, the creator's membership, configured tables with an aggregation analysis rule and their associations; one bounded protected SQL query runs over local Glue and S3 data and writes a CSV result, removing groups below the rule's minimum. [Clean Rooms](docs/aws-clean-rooms.md)
- **AWS IoT Core certificates, messages and rules.** The console and SDK create and register X.509 certificates, change their status, attach policies and things, and delete them. Clients that sign in with IAM credentials publish and subscribe with MQTT 3.1.1 over WebSocket at `/mqtt` (QoS 0 and 1), and the SDK publishes and reads retained messages (`iot-data`). Rules select messages with a documented subset of the SQL and send the result to SQS, SNS, Lambda, S3, DynamoDB, CloudWatch Logs or another topic, each with the authority of the action's role. Certificates do not open connections, and there is no device shadow. [Certificates, policies, things, messages and rules](docs/aws-iot-core.md)
- **AWS IoT Device Defender.** The SDK runs on-demand audits of the stored certificates and policies with three of the official checks, and attaches security profiles to thing groups. The operator reports synthetic device metrics, which the profiles judge; the other checks are refused with a reason, and no traffic is observed. [Audits and violations](docs/aws-iot-device-defender.md)
- **AWS Elemental MediaConnect flows (part of the service).** The console and SDK can create flows with one or two sources, add, update and remove sources and outputs, and start, stop and delete flows. Flows are stored configuration: no media is received or sent, so a started flow is in `ERROR` with the reason in `Messages` and is never `ACTIVE`. [MediaConnect flows](docs/aws-mediaconnect.md)
  The native Rust build with AWS enabled supports `CreateGateway`, `DescribeGateway` and `ListGateways` for MediaConnect gateway records. Egress blocks and network ranges must use IPv4 CIDR notation. A saved gateway reports `ACTIVE` without registering an instance, establishing a bridge or sending or receiving media.
- **AWS HealthImaging (part of the service).** The SDK creates data stores, imports synthetic DICOM P10 files from local S3 buckets with the job's data access role into image sets, and searches, reads, versions, updates, reverts and deletes image set metadata; the console lists and deletes image sets. Pixel data is not stored, so image frames and image set copies are refused. [HealthImaging operations and limits](docs/aws-healthimaging.md)
- **AWS HealthLake (part of the service).** An SDK or any HTTP client can create, read, update, delete and search bounded FHIR R4 Patient, Encounter, Observation and Condition resources at the data store's own endpoint on the simulator's port, and import and export jobs read and write NDJSON in local S3 with the job's data access role. For synthetic records only. It is not full FHIR validation; other resource types, history, bundles and SMART on FHIR requests are refused. [HealthLake operations and limits](docs/aws-healthlake.md)
- **AWS Glue visual job runs.** The console and SDK can start a visual Glue job that maps one S3 CSV object to another with the job's IAM role, then list its runs; scripts, crawlers and triggers stay unsupported. [Glue operations](docs/aws-glue.md)
- **Amazon Comprehend custom classification.** The SDK can train a multi-class document classifier from CSV data in local S3 and run a classification job that writes `output.tar.gz` to local S3, both with the request's data access role; the console lists classifiers and jobs. The model is the simulator's own naive Bayes, not Comprehend's; detection, endpoints and other analysis jobs stay unsupported. [Comprehend operations](docs/aws-comprehend.md)
- **Amazon Braket quantum tasks.** The SDK can run OpenQASM 3 circuits (up to 12 qubits, an explicit gate list) on a local state-vector device served under SV1's ARN; each task finishes in its create call and writes `results.json` to local S3. The console shows the device and the tasks. It is the simulator's own backend, not AWS's SV1; QPUs and hybrid jobs stay unsupported. [Braket operations](docs/aws-braket.md)
- **AWS Resource Access Manager.** The console and SDK can create resource shares, associate and disassociate account principals and existing transit gateways, VPC Lattice services and service networks, and accept or reject the invitations addressed to the local account. No other account can use a shared resource. Each team keeps its own state. [RAM operations](docs/aws-resource-access-manager.md)
- **AWS License Manager.** The console and SDK can associate license configurations with named EC2 instances and AMIs, read consumption and usage, and have an enforced license count refuse one more instance association. Associations are synthetic: nothing is discovered or launched, and they are not connected to EC2 instance launches. [License associations](docs/aws-license-manager.md)
- **AWS Service Catalog.** Administrators publish CloudFormation products from local S3 templates in portfolios and grant IAM principals access; end users provision a version as a stack of the local CloudFormation engine and terminate it. [Products and provisioning](docs/aws-service-catalog.md)
- **Amazon CloudSearch.** The SDK defines text index fields, deploys them with IndexDocuments, uploads JSON document batches and runs simple one-word searches through local endpoints; the console manages the index fields. Each team keeps its own domains and documents. [CloudSearch operations](docs/aws-cloudsearch.md)
- **Amazon Bedrock AgentCore (part of the service).** The SDK and console create agent runtimes, store each update as an immutable version, move the DEFAULT endpoint with them and pin other endpoints to versions; each runtime gets a workload identity. InvokeAgentRuntime runs an agent deployed as a small Python ZIP package in the contained interpreter, in sessions that pin their version, go idle and can be stopped; the agent keeps no memory between requests. A runtime with a container image is stored but cannot be invoked. [AgentCore operations](docs/aws-bedrock-agentcore.md)
- **Amazon Nova Act (part of the service).** The console and SDK keep workflow definitions, workflow runs, sessions and acts, and the client moves a run and its acts to their final status. No model and no browser runs: the operation that asks the model for the next browser action returns HTTP 501. [Operations, states and limits](docs/aws-nova-act.md)
- **AWS Entity Resolution.** Workflow creation, updates and job starts require `iam:PassRole` on the workflow role. Schema mappings, rule-based matching workflows, matching jobs that read CSV Glue tables from the local S3 store with the workflow role and write CSV results, and deterministic local record matching through `GenerateMatchId`, `GetMatchId` and `BatchDeleteUniqueId`. [Entity Resolution](docs/aws-entityresolution.md)
- **AWS Data Exchange.** The console and SDK import local S3 objects into owned data set revisions as assets, list and rename them, and export them to another local bucket; jobs complete when started. The embedded API reference reads and changes the same state. Each team keeps its own data. [Asset jobs](docs/aws-data-exchange.md)
- **AWS Supply Chain (the API of Amazon Connect Decisions).** The SDK creates instances, data lake namespaces and datasets, stores checked records from events and bill-of-materials imports, and runs data integration flows that load CSV and JSON files from the local S3 store and write datasets back to it, with the rights that the author of the flow has at every run. The local [Amazon Connect Decisions view](docs/aws-supplychain.md#track-a-shortage-in-amazon-connect-decisions) lets the operator track shortages in the imported inventory. A subsequent stock update confirms recovery. It sends no orders and makes no forecasts. SparkSQL transformations and Parquet files are refused. [Supply Chain data lake](docs/aws-supplychain.md)
- **Amazon OpenSearch Service.** The SDK creates and configures domains, whose access policy decides requests to the domain endpoint together with IAM, and manages indexes with text and keyword fields; the endpoint DescribeDomain returns stores, reads, deletes and searches JSON documents through a bounded subset of the OpenSearch REST API without relevance scoring. The console manages indexes and lists documents. Each team keeps its own domains and documents. [OpenSearch Service operations](docs/aws-opensearch.md)
- **Amazon OpenSearch Serverless.** The SDK creates `SEARCH` collections and the encryption, network and data access policies that open them; the endpoint BatchGetCollection returns manages indexes and stores, reads, deletes and searches documents for a caller that both IAM and a data access policy allow. Other collection types, VPC endpoints, SAML and customer managed keys are refused. [OpenSearch Serverless operations](docs/aws-opensearch-serverless.md)
- **Amazon Personalize.** Import interactions from a CSV object in local S3 with the job's service role, train the transparent Popularity-Count recipe (items ranked by distinct users), deploy a campaign and call `GetRecommendations`; every step completes locally and synchronously. [Amazon Personalize](docs/aws-personalize.md)
- **Amazon Kendra.** The SDK and console add inline text documents to an index, search them with Query and Retrieve (lexical BM25 ranking with excerpts, highlights and passages, not Kendra's semantic ranking), check their status and delete them; indexes report their document statistics. Each team keeps its own indexes and documents. [Kendra operations](docs/aws-kendra.md)
- **Amazon Q Business (part of the service).** The console and SDK ingest inline text documents into native indexes, list and delete them, and retrieve source-backed passages through native retrievers with attribute filters. Each team keeps its own applications and documents. With a local Ollama model that the operator enables, `ChatSync` answers from those passages and names them as its sources; no conversation is stored, and streaming chat and conversation history are refused. S3 data sources sync documents from the local S3 store with the permissions of their role. [Amazon Q Business operations](docs/aws-qbusiness.md)
- **AWS Mainframe Modernization.** Applications keep every version with its inline definition, and runtime environments are created on native EC2 subnets and security groups. You can change their maintenance window and resize an environment without deployments. In the console, inspect a version, deploy it to a Micro Focus environment, start or stop the application and run, inspect or cancel batch jobs. A deployed application really runs its batch jobs: a bounded interpreter inside the simulator executes a subset of JCL, COBOL, SORT and IDCAMS with data sets imported from the local S3, and writes the output to CloudWatch Logs. What the subset lacks is refused by name. Compiled programs, CICS, databases and terminals do not exist. [Applications, batch jobs and limits](docs/aws-mainframe-modernization.md)
- **Amazon CodeCatalyst (part of the service).** Import existing spaces with `--codecatalyst-fixture`. The local operator can manage projects and read workflow metadata through boto3, the console and the API reference. Workflow runs, personal access tokens and connected accounts are unsupported. [CodeCatalyst setup and operations](docs/aws-codecatalyst.md)
- **Claude Platform on AWS (part of the service).** The console, the official `anthropic[aws]` SDK and the embedded API reference share regional workspaces. Create, tag, rename and archive workspaces and inspect local model mappings under the `aws-external-anthropic` IAM actions. Use the SDK or reference for files and text messages. Inference requires an operator-selected local model. API keys, streaming, tools and batches are unsupported. [Claude Platform on AWS](docs/aws-claude-platform.md)
- **AWS Savings Plans (part of the service).** Record plans from synthetic offerings that you supply in a file with `--savingsplans-offerings-file` (they are not AWS prices; without the file there are none), queue, delete and return them, and tag them. With synthetic hourly usage in the same file, Cost Explorer reports the utilization of the recorded plans. No payment exists. [Savings Plans](docs/aws-savings-plans.md)
- **AWS Launch Wizard (part of the service).** Validate deployment specifications against local workload definitions that you supply in a file with `--launchwizard-workloads-file` (they are not AWS content; without the file there are none), dry-run, record, list, tag and delete deployments with their events. Nothing is provisioned, so every recorded deployment is `FAILED`. [Launch Wizard](docs/aws-launch-wizard.md)
- **AWS Control Tower and AWS Control Catalog (part of the service).** Enable, update, list and disable controls on organizational units of the local AWS Organizations store, with operation history and tags, using synthetic controls that you supply in a file with `--controlcatalog-controls-file` (they are not AWS control definitions; without the file there are none). Enabling stores a record only: nothing is deployed or enforced. A landing zone is a record as well: its operations end `FAILED` and name the parts of the manifest that the simulator does not set up, or `SUCCEEDED` when the manifest asks for none. Enabling `AWSControlTowerBaseline` registers an organizational unit and lists its member accounts as governed; its operations end `FAILED` because nothing is set up in the accounts. [Control Tower](docs/aws-control-tower.md)
- **AWS Health (part of the service).** Read synthetic events, event types and affected entities that you supply in a file with `--health-events-file` (they are not AWS events; without the file there are none), with account visibility, clock-derived status and paging. The organizational view is not served. [AWS Health](docs/aws-health.md)
- **AWS Trusted Advisor (part of the service).** See which security groups open ports to 0.0.0.0/0 and which S3 buckets lack versioning: the simulator applies the published criteria of these two checks to its own resources. Add synthetic checks, recommendations and resource findings with `--trustedadvisor-data-file`, move prioritized recommendations through their lifecycle and include or exclude resources. Every result names its origin; none is an AWS finding and no other check runs. [Trusted Advisor](docs/aws-trusted-advisor.md)
- **Amazon GameLift Streams (part of the service).** Applications become READY when their executable is in a local S3 bucket. Stream groups keep their locations, capacities and application associations, and expire after 365 days. No compute is provisioned and no media is streamed, so a stream session is recorded as `ERROR` with `placementTimeout` and never becomes active; connecting to one answers 501. [Operations and limits](docs/aws-gameliftstreams.md)
- **Amazon FSx (part of the service).** Create and update OpenZFS file systems with their root volume, add, change and delete volumes below it, and back up and restore file systems with their files. NFS version 3 clients on the same computer mount the volumes on a [local port](docs/local-ports.md); a random part of the volume path, which DescribeVolumes shows, admits them. Snapshots can be read, restored and cloned. The console and SDK can update Lustre maintenance and compression settings, and backup settings on persistent deployments. Lustre file systems and file caches are stored settings that stay `CREATING`, and updates of storage, throughput or network stay `PENDING`. No SMB, iSCSI or Lustre protocol is served, and Windows and ONTAP file systems are refused. [Operations and limits](docs/aws-fsx.md), [file caches](docs/aws-file-cache.md)
- **AWS Compute Optimizer (part of the service).** Opt a Region in and out, and list EC2 instance recommendations from synthetic data that you supply in a file with `--compute-optimizer-recommendations-file` (they are not AWS findings; the simulator analyzes nothing and without the file there are none). [Compute Optimizer](docs/aws-compute-optimizer.md)
- **Amazon Inspector (part of the service).** Enable Lambda standard scanning, read coverage and findings, and suppress findings with filters. The simulator reads the package versions in the ZIP of its own Lambda functions (`requirements.txt` and `*.dist-info`) and compares them with a vulnerability file that you supply with `--inspector-vulnerability-file`. Every finding names that file, its version and its SHA-256; nothing comes from the AWS vulnerability database, and without the file nothing is found. Amazon EC2, Amazon ECR and code scanning are refused. [Amazon Inspector](docs/aws-inspector.md)
- **AWS Continuum for software supply chain (preview, part of the service).** Keep a deny policy and its exceptions, and ask for decisions about package versions with their evidence. A decision is computed only from the policy, the exceptions, the malicious-package baseline and a file of vulnerabilities that you supply with `--continuum-package-file`. The simulator has no vulnerability or malware data: a response header says how many of your records cover the package, and an `ALLOW` without any does not mean that it is safe. Code scans, findings, patches and penetration tests answer 501. [AWS Continuum](docs/aws-continuum.md)
- **AWS Ground Station (part of the service).** Keep configs and mission profiles, list synthetic satellites and ground stations that you supply in a file with `--ground-station-data-file` (they are not real satellites or AWS antennas; without the file there are none), and reserve, list, read and cancel contacts. No antenna exists, so a contact that reaches its start time becomes `AWS_FAILED`, never a completed pass. [Ground Station](docs/aws-ground-station.md)
- **AWS Artifact (part of the service).** List reports and customer agreements, and read report metadata, from synthetic records that you supply in a file with `--artifact-documents-file` (they are not AWS compliance reports or agreements; without the file there are none). When the file also holds the terms and the content of a report, `GetTermForReport` and `GetReport` return local URLs of them that expire. Agreements cannot be accepted or terminated. [AWS Artifact](docs/aws-artifact.md)
- **Amazon Managed Blockchain.** The console and SDK can create Hyperledger Fabric networks, add and remove members through proposals that the network's voting policy decides, accept or reject invitations and manage peer nodes, as stored metadata only; no ledger or transaction exists. [Managed Blockchain operations](docs/aws-managed-blockchain.md)
- **AWS IoT Wireless.** The console and SDK provision LoRaWAN destinations, profiles, gateways and devices, and deliver the documented `Hello` test uplink of a device to the AWS IoT rule or MQTT topic of its destination; no radio or network server exists. [IoT Wireless](docs/aws-iot-wireless.md)
- **Amazon Simple Workflow Service.** Deciders and activity workers written with the SDK can run workflow executions against the local simulator, with domains, types, history, timeouts, timers, signals, child workflows and the console panel kept in the team's database. Polls return at once instead of holding the connection. [SWF operations and limits](docs/aws-swf.md)
- **Amazon Cloud Directory.** The SDK and the console panel can publish a schema of typed facets, create directories from it and build an object graph of nodes and leaf nodes with named links, read by path or by identifier with ownership and link rules enforced; indexes, policies, typed links and batches are not served. [Cloud Directory operations and limits](docs/aws-clouddirectory.md)
- **AWS Config.** A configuration recorder records the changes of stored ACM, Athena, CloudTrail, CodeBuild, EventBridge, RDS and Redshift resources as configuration items, and the managed rule REQUIRED_TAGS is evaluated on them, from the SDK and the console panel. Recording runs inside AWS Config requests, nothing is delivered to S3, and other rules are refused. [AWS Config operations and limits](docs/aws-config.md)
- **AWS Marketplace.** Sellers can create draft SaaS products and fill in their product information through change sets that settle after a short preparation window, cancel open change sets, and list, describe and tag products and change sets in us-east-1. Each settled draft supports a local seven-day trial for one user. A buyer can request, accept and cancel the trial. A seller can check the entitlement until cancellation or expiry. Products stay in Draft and no purchase, billing or software delivery takes place. [Marketplace operations and limits](docs/aws-marketplace-catalog.md)
- **AWS DataSync (S3 locations).** The console and SDK create S3 locations and tasks, start task executions that copy filtered objects between local S3 buckets with each location's bucket access role and verify them, and cancel or queue executions. A failed or cancelled execution leaves the destination unchanged. Agents and other location types are not served. [Transfers and limits](docs/aws-datasync.md)
- **AWS Deadline Cloud farms, queues, fleets, jobs, steps and tasks.** Submit jobs from Open Job Description templates (JSON or YAML, job and task parameters, step dependencies), inspect their steps and tasks, and requeue, suspend, cancel, mark succeeded or failed, and archive them as the Developer Guide documents, with the documented quotas, IAM checks including `iam:PassRole`, and Region isolation. No worker exists, so no task is ever run or rendered. [Jobs and limits](docs/aws-deadline-cloud.md)
- **Amazon Elastic VMware Service.** A self-deployed environment (`SELF_DEPLOYED`) creates its ten VLAN subnets in the simulator's Amazon EC2 and becomes `CREATED`. The simulator has no bare-metal hosts and runs no VMware software, so a host is recorded as `CREATE_FAILED`, and an environment with a VCF version stays `CREATING` while its host and VLAN operations answer the documented refusals. Elastic IP associations, account settings, connectors and entitlements are not served. [EVS operations and limits](docs/aws-evs.md)
- **AWS Network Security Manager.** Rules, templates, policies, scopes and deployments are kept with their drafts and versions, and a published deployment acts: its policies are merged by priority into a web ACL that the simulator's AWS WAF evaluates for API Gateway REST stages, so the policy with the lowest priority number decides whether a request is answered or blocked. Settings that this AWS WAF cannot apply and other resource types are refused when they are published, and the operations for organization administrators are not served. [Network Security Manager operations and limits](docs/aws-network-security-manager.md)
- **Amazon WorkSpaces Core Managed Instances.** The WorkSpaces Instances API keeps WorkSpace Instance and volume records: instances move from `ALLOCATING` to `ALLOCATED` and, once deleted, through `DEALLOCATING` to `DEALLOCATED`, under the documented Region quotas, and volumes are associated with allocated instances. No EC2 instance or EBS volume is launched, so launch and volume settings are refused. [WorkSpaces Instances operations and limits](docs/aws-workspaces-instances.md)
- **AWS End User Messaging Social.** WhatsApp Business Accounts and phone numbers are linked through a local signup fixture that stands in for Meta, with event destinations, tags, Region isolation and a read-only console view kept in the team's database. Text messages stay in a local sink that the team operator reads and clears, and a customer message supplied by the operator reaches the account's SNS topic. Media and templates are refused. [Operations and limits](docs/aws-socialmessaging.md)
- **AWS CodePipeline.** A pipeline of Amazon S3 or GitHub sources, AWS CodeBuild, manual approval and Amazon S3 deploy actions runs locally as the pipeline role. A GitHub source needs `--code-connection` and starts the pipeline by itself. The simulator has versions, automatic stage retry, EventBridge events, superseded and queued executions, stop, approval timeouts and a console panel. Other action providers are stored but not run. [CodePipeline operations and limits](docs/aws-codepipeline.md)
  The native Rust build with AWS enabled serves the same pipeline operations. Beside AWS Emulator it also runs pipelines that a stack there owns, starts their builds and calls the functions and topics of the EventBridge rules there that match a state change. Without AWS Emulator it keeps these events and sends none.
- **Amazon Athena.** `StartQueryExecution`, `GetQueryExecution`, `StopQueryExecution`, `GetQueryResults` and `ListQueryExecutions` run a bounded `SELECT` subset against one built-in sample table in a workgroup with managed query results; other SQL, S3 output locations, Glue and federated catalogs are refused. [Athena operations and limits](docs/aws-athena.md)
- **Amazon Neptune Analytics.** Graphs and graph snapshots with a clock-evaluated lifecycle, documented quotas and deletion protection, and an openCypher subset (MATCH, WHERE, CREATE, SET, DELETE, RETURN) run over graph data kept in the team's database. Neptune Database clusters and instances become available on the simulator clock, stop and start (and start again after seven days) and take manual cluster snapshots of their configuration through the RDS API the neptune SDK client uses; no Neptune Database engine, endpoint or graph query runs there. [Neptune operations and limits](docs/aws-neptune.md)
- **Amazon Verified Permissions.** Policy stores keep a schema and static Cedar policies, and the console, SDK and Scalar evaluate authorization requests with a documented bounded Cedar subset. [Policies and limits](docs/aws-verifiedpermissions.md)
- **AWS CloudHSM (control plane only).** Create clusters in local VPC subnets, sign the certificate request of a cluster and initialize it with a really verified certificate chain, and create, copy, delete and restore backups under a retention policy on the simulator clock. No HSM exists: a cluster protects no key, performs no cryptographic operation and never becomes ACTIVE. [CloudHSM operations and limits](docs/aws-cloudhsm.md)
- **AWS Payment Cryptography (part of the service).** Symmetric keys, aliases and tags are kept per Region, and the data plane encrypts and decrypts (TDES and AES, ECB and CBC), computes and verifies HMAC and CMAC, and generates and verifies CVV and CVV2 with published, tested algorithms. It is not a hardware security module and gives no PCI assurance; asymmetric keys, key import and export, PIN, DUKPT and EMV operations are refused. [Payment Cryptography operations and limits](docs/aws-payment-cryptography.md)
- **Amazon Macie (part of the service).** A one-time classification job applies your custom data identifiers to text objects in local S3 buckets and stores a sensitive data finding for each object with matches; the console and SDK list jobs, findings and buckets. Managed data identifiers, schedules and policy findings are not implemented. [Macie operations and limits](docs/aws-macie.md)
- **AWS Signer (part of the service).** Notation signing profiles sign a payload with a local ECDSA P-384 key, and the jobs can be described, listed and revoked. The returned signature verifies offline. StartSigningJob signs a versioned Lambda zip archive in the local S3 store and writes the signed archive back, in a layout of the simulator's own. [Signer operations and limits](docs/aws-signer.md)
- **AWS Outposts.** The console and SDK keep sites, site addresses, rack properties and Outposts as local records with filtered, paged lists, and read the asset and asset-instance inventory of an Outpost, which is empty because no hardware is ordered or provisioned. The catalog, orders and capacity tasks are not served. [Outposts operations](docs/aws-outposts.md)
- **Amazon WorkMail.** The console and SDK manage organizations, users and mailbox metadata: users are enabled on the organization's test mail domain, disabled and deleted, and mailbox quotas are set. No mail is received, stored or sent. [WorkMail users and mailboxes](docs/aws-workmail.md)
- **AWS Wickr (part of the service).** The SDK manages networks, security groups, users and bots with their settings as local records; the console lists them and edits networks, groups and bots. Suspend and resume a bot with the SDK. No Wickr client can connect: there are no messages, calls or devices, no invitation is sent, and a new user or bot stays pending. Single sign-on, OpenTDF and data retention bots are not served. [Wickr networks and users](docs/aws-wickr.md)
- **AWS Backup (part of the service).** Back up an Amazon Timestream for LiveAnalytics table into a vault's recovery point and restore the copy into a new table, with retention evaluated against the clock; backup plans and selections are stored but never start a job, and other resource types are refused. [Backup and restore](docs/aws-backup.md)
- **Amazon Detective.** The console and SDK keep one behavior graph per Region and its invited member accounts, verified against the local Organizations account ledger; no email is sent. An investigation of an IAM user or role reports what the CloudTrail events recorded since the graph was created prove, with the simulator's own rules and without a severity. [Detective operations](docs/aws-detective.md)
- **Amazon AI Operations (CloudWatch investigations).** The console and SDK keep the investigation group of a Region with its role, retention, resource policy and tags. The public API has no operation that starts an investigation, so none exists: nothing is scanned or analyzed, and no model is called. [Operations, permissions and limits](docs/aws-ai-operations.md)
- **Amazon Keyspaces (for Apache Cassandra).** Keyspaces, table schemas and settings, user-defined types and tags are local records with the documented quotas and IAM actions. CQL clients read and write rows on a [local port](docs/local-ports.md) of each Region, within a bounded set of statements. [Keyspaces operations](docs/aws-keyspaces.md)
- **Amazon MQ.** The SDK manages broker configurations, revisions, brokers with a clock-evaluated lifecycle and ActiveMQ users; the console lists, creates and inspects configurations and lists, updates, reboots or deletes brokers. It shows the current engine version and pending upgrades separately. Broker updates reject engine downgrades and preserve pending upgrades until reboot. No broker endpoint or message transport is served. [Amazon MQ operations](docs/aws-mq.md)
- **AWS IoT SiteWise.** The SDK creates asset models with attribute and measurement properties and hierarchies, creates and associates assets, ingests property values with the documented timestamp window and queries current and historical values; the console lists models, assets and current values. No gateway, formula or other AWS service is involved. [IoT SiteWise operations](docs/aws-iot-sitewise.md)
  The native Rust build with AWS enabled supports `CreateGateway`, `DescribeGateway` and `ListGateways` for IoT SiteWise gateway records. Specify exactly one platform in `gatewayPlatform` (`greengrass`, `greengrassV2` or `siemensIE`). The simulator does not contact a device, synchronize gateway capabilities or ingest data through the gateway.
- **Amazon MemoryDB (part of the service).** The SDK manages clusters, ACLs, users, subnet groups and parameter groups with a clock-evaluated lifecycle, the built-in open-access ACL and default user, documented node quotas and engine upgrade paths; the console lists clusters and ACLs and deletes clusters. Redis clients connect to a cluster on a [local port](docs/local-ports.md) with IAM authentication tokens or a simulator credential, and access strings are enforced for a bounded set of commands. No Redis OSS or Valkey engine runs. [MemoryDB operations](docs/aws-memorydb.md)
- **Amazon Lightsail.** The SDK keeps instances, block storage disks and static IPs as local records, starts and stops the instances, and attaches disks and static IPs to them; the console lists, creates and removes them and starts and stops instances. No virtual machine runs: a created or started instance stays `pending` with the reason in its operation, and no workload exists. [Amazon Lightsail operations](docs/aws-lightsail.md)
- **Amazon ElastiCache.** The SDK manages cache clusters and replication groups with a clock-evaluated lifecycle and takes, lists and deletes their snapshots, including a final snapshot on delete; the console lists all three with their status and endpoint. Redis clients connect to redis and valkey caches on a [local port](docs/local-ports.md), with TLS and cluster mode, for a bounded set of commands. No cache engine runs, Memcached is not served, and a snapshot holds configuration only. [Amazon ElastiCache operations](docs/aws-elasticache.md)
- **AWS Fault Injection Service (part of the service).** Experiment templates can be started and stopped as experiments. Two actions run: `aws:fis:wait`, and `aws:kinesis:stream-provisioned-throughput-exception`, which throttles the targeted local Kinesis data streams until the action ends or the experiment is stopped. The experiment role is never assumed; every other action, alarm stop conditions, logging and multi-account experiments are refused. [FIS operations and limits](docs/aws-fis.md)
- **Amazon MWAA (part of the service).** Create, read, list, update and delete Managed Workflows for Apache Airflow environments with the documented value sets and quotas. An environment reads the Python DAG files of its S3 folder as its execution role and becomes `AVAILABLE`; its DAGs run on a schedule or on request, one task at a time, in the contained Python interpreter. `InvokeRestApi` lists, pauses and runs DAGs and shows task instances, logs, XComs and import errors with the shapes of the Airflow REST API, and the console uses it to pause and run DAGs and to follow their tasks. A small module of the simulator interprets the DAG files: it is not Apache Airflow, and a part of Airflow that it lacks is an import error. There is no Airflow web server, so the login and CLI tokens are refused, and Airflow 3 environments, which the default version gives, end as `CREATE_FAILED`. [MWAA environments and DAGs](docs/aws-mwaa.md)
- **Amazon Managed Grafana.** Create, read, list, update and delete workspaces, store their configuration string and data source lists, list and upgrade Grafana versions, and add or revoke Admin, Editor and Viewer roles of IAM Identity Center user and group IDs with the documented quotas and IAM actions. A metrics panel in the console charts a PromQL query over the samples of a local Prometheus workspace, for a user with a role in the workspace and through the workspace's IAM role. No Grafana server runs: there is no workspace URL, dashboard or Grafana HTTP API. [Managed Grafana workspaces](docs/aws-managed-grafana.md)
- **AWS App Runner services.** A service that is one Python 3.12 server (`http.server` or `wsgiref`) answers local HTTP requests. Each deployment runs the health check, and a failed one keeps the last healthy version. The console and SDK can create, pause, resume, deploy and delete services (UpdateService is available through the SDK). No image is pulled: any other service ends in `CREATE_FAILED`. [Service lifecycle](docs/aws-apprunner.md)
- **Amazon ECS tasks and services.** RunTask runs a Fargate task whose one container is the official `python:3.12` image with a `python3 -c` command, in the simulator's own Python and one at a time, with exit codes and `awslogs` output in CloudWatch Logs; StopTask ends it. No image is pulled, and any other task stops with TaskFailedToStart and the reason. Services keep desiredCount 0 with one completed deployment. The console lists both per cluster. [Tasks, services and limits](docs/aws-ecs.md)
- **Amazon IVS channels, stream keys and playback keys.** Channels are created with their one stream key, updated, listed and deleted through the SDK, Scalar and the console. Public keys for playback authorization are checked and kept as fingerprints, and every IVS resource can be tagged. A create that carries tags also needs `ivs:TagResource` (`ivschat:TagResource` for chat), so a policy that allows only the create action has to add it. No ingest or playback server exists, so no stream is ever live and the stream operations answer ChannelNotBroadcasting. [Channels, keys and limits](docs/aws-ivs.md)
- **Amazon SageMaker projects and domains.** Create, list, describe, update and delete project and domain metadata, including a domain's VPC and subnet connection settings. Nothing is provisioned and no Studio application or compute runs; those operations are refused. [Projects and domains](docs/aws-sagemaker.md)
- **Amazon SageMaker AI training and inference.** Train a Linear Learner model (binary classification or regression) on CSV files in the local S3, host the model artifact on an endpoint and call `InvokeEndpoint`. The job and the endpoint use their own IAM roles, and accepted work continues after a restart. The numbers come from the simulator's own trainer, not from the AWS algorithm. No container runs, so every other image is refused. [Training, inference and limits](docs/aws-sagemaker.md#training-and-inference)
- **Amazon Augmented AI human loops.** Start, describe, list, stop and delete human loops of custom-task SageMaker flow definitions, with idempotent starts, name conflicts, the documented in-flight quotas and Region isolation. There is no worker portal: the team operator completes a loop with synthetic reviewer answers through an operator-only control, which writes the documented `output.json` to the flow definition's S3 output path with its role's permissions. Built-in Textract and Rekognition task types are refused. [Human loops and limits](docs/aws-a2i.md)
- **Amazon Rekognition (part of the service).** Measure the dominant colours, brightness, contrast and sharpness of a PNG or JPEG image from its pixels, and index, list, search, compare and delete faces in collections or search a stored video for them. The simulator recognises nothing: faces, labels and the persons of a video are synthetic data that the operator declares for a file by its SHA-256, and any other file is refused. No image of a real person may be declared. [Rekognition operations, rules and limits](docs/aws-rekognition.md)
- **AWS AppFabric.** The console and SDK can manage app bundles, app authorizations, ingestions and ingestion destinations. No application is contacted. An ingestion delivers synthetic audit records that you supply in a file with `--appfabric-tenants-file` to a local Amazon S3 bucket as raw JSON; OCSF, Parquet, Amazon Data Firehose and OAuth2 connections are refused. [AppFabric operations and limits](docs/aws-appfabric.md)
- **Amazon VPC Lattice.** The console and SDK can manage service networks, services, listeners, target groups, service and VPC associations and auth policies, and one local request to a service is resolved through the associations, authorized by the identity and auth policies and answered by the listener's fixed response or by the local Lambda function registered with the target group it forwards to. Other target types receive nothing and no network exists. [VPC Lattice operations and limits](docs/aws-vpc-lattice.md)
  The native Rust build with AWS enabled stores service network metadata through `CreateServiceNetwork`, `GetServiceNetwork` and `ListServiceNetworks`. Names must be unique within a region. Each region holds up to 50 service networks. Creating a record does not associate a service or VPC, provision a listener or route traffic.
- **AWS RTB Fabric.** The console and SDK can manage requester and responder gateways and request the links between them; the other side accepts or rejects a link with the SDK or API. A local bid request to the requester gateway crosses an active link to a responder gateway whose domain name is a local Application Load Balancer, which must answer within the documented 1.5 seconds. Modules, external links, routing rules and other responder targets are not served. [RTB Fabric links and bid requests](docs/aws-rtb-fabric.md)
- **AWS PrivateLink.** The console and SDK can put a VPC endpoint service in front of a local Network Load Balancer, allow principals, and create interface endpoints to it; the provider accepts or rejects each connection with the SDK or API. A local request through an available endpoint reaches the Application Load Balancer behind the Network Load Balancer and its Lambda function or fixed response. Endpoints of AWS services, Gateway Load Balancers, endpoint policies and private DNS are not served. [PrivateLink services, endpoints and requests](docs/aws-privatelink.md)
- **AWS Verified Access.** The console and SDK can manage instances, trust providers, groups and endpoints with their Cedar policies. The operator can describe a request with its trust data, and the stored policies allow or deny it in the local Cedar evaluator. No trust provider is contacted, the client secret of an OIDC provider is discarded, and an endpoint stays pending because it serves no traffic. [Verified Access policies and evaluation](docs/aws-verified-access.md)
- **Amazon Managed Service for Apache Flink.** Create, read, list, update and delete applications with their versions and tags as validated control-plane metadata. A runtime can be upgraded in place to another Flink runtime, and application code is read from Amazon S3 with the execution role and checked to be an archive. There is no Flink engine: a start is checked, recorded and fails with its reason, applications stay `READY`, and stop, rollback and snapshot operations answer as for an application that is not running. [Flink applications](docs/aws-managed-flink.md)
- **Amazon Quick Sight.** Import a bounded CSV or TSV dataset into SPICE from an Amazon S3 manifest in the native S3 store, create, read, update and publish dashboards and analyses whose definitions are checked against the dataset's columns, and share dashboards with groups so that `SearchDashboards` answers from the stored grants. Nothing is rendered or queried; other data source types, templates, users and embedding return errors or HTTP 501. [Quick Sight](docs/aws-quicksight.md)
  The native Rust build with AWS enabled serves the same 47 operations. It reads the S3 files and saves a refresh in one transaction, so a refresh is never superseded there.
- **AWS Data Pipeline.** Define a pipeline of one Default object, two S3DataNodes and one CopyActivity, validate and activate it, and the simulator copies one local S3 text object to another key under the pipeline role's permissions, with runs, attempts, cancellation and deletion. No EC2, EMR, task runner or schedule exists. [AWS Data Pipeline](docs/aws-datapipeline.md)
- **AWS End User Messaging SMS.** Request sender IDs, group them in pools and call SendTextMessage: the message is stored in a local sink that only the team operator reads, goes from queued through pending to the documented Success or Failure outcome of the AWS destination simulator number it was sent to, and each state is published to the SNS and CloudWatch Logs event destinations of its configuration set. A message feedback record fails after one hour. Nothing reaches a carrier; phone numbers, voice, MMS, registrations and Firehose event destinations do not exist. [AWS End User Messaging SMS](docs/aws-end-user-messaging-sms.md)
- **AWS AppSync.** Upload a GraphQL schema, which is parsed and checked locally, add data sources and attach UNIT resolvers to schema fields with stock SDKs, then send GraphQL queries and mutations to `POST /_appsync/{region}/{apiId}/graphql` with an API key or your simulator identity: direct Lambda resolvers run your local functions under the data source's role. Mapping templates, resolver code, other data sources and subscriptions do not run and are refused by name. [AWS AppSync](docs/aws-appsync.md)
- **AWS Transfer Family.** Create service-managed users with SSH public keys, tags, roles, session policies and home directory mappings, and directory-group accesses, on stored servers, with the documented user, key and access quotas, a simulator limit of 1,000 directory mappings (AWS allows 2,000 per user), IAM checks and cascade on server deletion. A public SFTP server for Amazon S3 listens on a [local port](docs/local-ports.md); its users sign in with their SSH key and work on the simulator's S3 objects as their role and session policy allow. FTPS, FTP, AS2, connector transfers and workflow runs are not served. [Transfer Family users and accesses](docs/aws-transfer-family.md)
- **Amazon DevOps Guru.** Keep a per-Region resource collection of CloudFormation stacks or one tag key, and list, search, describe and delete insights with their recommendations and events, and give feedback. Insights are operator-supplied synthetic data from `--devopsguru-insights-file`, evaluated against the engine clock; the simulator performs no analysis, and the official end-of-support dates (no new customers from 2026-10-29, no access after 2027-09-30) are enforced. [Amazon DevOps Guru](docs/aws-devops-guru.md)
- **AWS DevOps Agent.** Keep agent spaces, versioned assets, triggers and backlog tasks. Run a local investigation of one CloudWatch alarm and review the measured statistic, threshold and finding in the journal. The console and SDK use the same records. No external agent runs, no trigger fires, and uploads are never executed. Other tasks wait until canceled. [Run a local investigation](docs/aws-devops-agent.md#investigate-a-local-alarm)
- **AWS Security Agent (configuration).** Keep applications, agent spaces, memberships, customer managed packs of security requirements, and artifacts, with tags and the documented quotas. Nothing is tested or reviewed: penetration tests, code reviews, threat models, findings and target domains answer HTTP 501. [AWS Security Agent](docs/aws-security-agent.md)
- **Amazon Elastic File System.** The SDK and console manage file systems, access points and mount targets placed in native EC2 subnets and security groups, with the documented quotas, placement rules and throughput limits. Small files are written, read, listed and deleted over one local HTTP path, `/_efs/{mount-target}/{access-point}/{path}`, which applies the access point's root directory and POSIX user, mode bits, the identity policy and the file system policy (`ClientMount`, `ClientWrite`, `ClientRootAccess`); `SizeInBytes` reports what is stored. No NFS server exists, so nothing can be mounted. [Amazon EFS](docs/aws-efs.md)
- **AWS Database Migration Service.** Create a replication instance, Amazon S3 source and target endpoints and a full-load replication task or DMS Serverless replication configuration, and the simulator loads the CSV tables an external table definition describes from one local bucket into `LOAD00000001.csv` objects of another, under each endpoint's service access role, with per-table statistics and a checkpoint that `resume-processing` honours. Other engines, change data capture, tags and connection tests are refused. [Endpoints, tasks and full loads](docs/aws-dms.md)
- **AWS Storage Gateway.** Get a single-use activation key from the simulator's local appliance, activate gateways, allocate cache, and keep virtual tapes, cached iSCSI volumes and NFS file shares with shutdown, start, deletion, tags and restart. NFS version 3 clients on the same computer mount a file share on a [local port](docs/local-ports.md) and work with the objects of its S3 bucket as files. No iSCSI or tape protocol is served, and volumes and tapes hold no data. [AWS Storage Gateway](docs/aws-storagegateway.md)
- **Amazon DocumentDB.** Through the RDS API the docdb SDK client uses, docdb clusters and instances become available on the simulator clock, list their members, stop and start (and start again after seven days), and take manual cluster snapshots, also as a final snapshot on delete; the console lists them with the Neptune ones and stops, starts or snapshots a cluster. MongoDB clients read and write documents of a docdb cluster on a [local port](docs/local-ports.md), with a bounded set of commands. A snapshot also holds the documents and indexes, and can be copied and restored into a new cluster. [DocumentDB operations and limits](docs/aws-documentdb.md)
- **Amazon Lex V2.** Build intents, custom slot types and slots into a locale, publish numbered versions behind aliases, and hold text conversations through RecognizeText, GetSession and DeleteSession: sample utterances are matched word for word, required slots are elicited with their prompts, and an intent ends as ReadyForFulfillment. No machine learning model, speech or Lambda function exists. [Amazon Lex V2 operations and dialog rules](docs/aws-lex.md)
- **Amazon Redshift Data API.** Run `SELECT` statements of integer literals on a simulated Redshift cluster or Redshift Serverless workgroup through ExecuteStatement, and read their status, stored result and history with DescribeStatement, GetStatementResult and ListStatements from the SDK or the console. Clusters report available one second after creation; no warehouse, endpoint or other SQL exists. [Redshift Data API](docs/aws-redshift-data.md)
- **Amazon Redshift Serverless.** Create, read, update, tag and delete namespaces and workgroups, and name a workgroup in the Redshift Data API to run a statement. Admin passwords are refused, never stored, and no endpoint listens. [Redshift Serverless](docs/aws-redshift-serverless.md)
- **Amazon DataZone.** A publishing project creates custom asset types and assets, publishes them to the domain catalog, and another project's owner searches the listings, requests access and gets an approved or rejected decision that survives restarts; the console, Scalar and SDKs share the same records. Nothing is granted by an approved subscription: no data store, permission, data portal or environment exists. [Amazon DataZone](docs/aws-datazone.md)
- **AWS Security Incident Response.** Create, update, move through the documented statuses and close self-managed cases from the console or SDK. AWS responders and AWS-supported cases are not simulated. [Case workflow and limits](docs/aws-security-incident-response.md)
- **Amazon Security Lake.** Collect the simulator's CloudTrail events as OCSF records in a data lake's S3 bucket, and give each subscriber S3 access to only its own sources through a role with an external ID and an SQS notification. Other AWS sources, Parquet and query access are not served. [Configuration and limits](docs/aws-security-lake.md)
- **AWS X-Ray.** `PutTraceSegments` stores segment documents locally, and `BatchGetTraces` and `GetTraceSummaries` read them back for up to 30 days. Sampling rules are stored but never applied. Service maps, insights and sampling targets return HTTP 501. [Trace workflow and limits](docs/aws-xray.md)
- **AWS Systems Manager Incident Manager.** A caller, an EventBridge rule or a CloudWatch alarm starts an incident from the template of a response plan. A repeated start by the same rule or alarm, or with the same deduplication string, joins the open incident. The contacts and escalation plans of the plan are engaged stage by stage inside the simulator, and updates go to local SNS topics. No text message, voice call or email is sent: the team operator reads the pages at a local address. The console shows the timeline and resolves incidents. Automation runbooks are stored and not run; findings, resource policies and on-call rotations return HTTP 501. AWS closed the service to new customers on November 7, 2025; the simulator serves it as for an account where it is already enabled. [Incident workflow and limits](docs/aws-incident-manager.md)
- **Amazon EventBridge.** `PutEvents` matches each entry against the enabled rules of a custom event bus with a documented subset of the event-pattern operators and delivers it to a Standard SQS queue, another custom bus or an Incident Manager response plan, recording every delivered and failed attempt. Targets, input paths and input transformers are applied for real or refused. Scheduled rules, the default bus, API destinations and replays return an error. [Routing workflow and limits](docs/aws-eventbridge.md)
- **Amazon EventBridge Scheduler.** Schedules with `at`, `rate` and `cron` expressions in any time zone really invoke their target when the time comes, with the execution role of the schedule: a Standard SQS queue, a Standard SNS topic, a Lambda function or a custom event bus of the simulator. Flexible windows, start and end dates, retries, a dead-letter queue and deletion after completion work. Universal targets and other services are refused by name, and a time that came while the simulator was stopped is not replayed. The team operator reads every attempt with `POST /_simulator/v1/scheduler/invocations`. [Targets, retries and limits](docs/aws-eventbridge-scheduler.md)
- **Amazon EventBridge Pipes.** A running pipe polls a Standard SQS queue or a Kinesis stream with its own IAM role, filters the messages, optionally calls a Lambda function as enrichment and delivers to a Standard SQS queue, a Standard SNS topic, a Kinesis stream, a Lambda function or a custom event bus. When the target fails, queue messages stay in the queue and reach the dead-letter queue of its `RedrivePolicy`, and a stream is read again from the failed record. Other sources and targets, log destinations and batching windows return an error. [Operations, delivery and limits](docs/aws-eventbridge-pipes.md)
- **Amazon EventBridge Schemas.** Custom registries keep OpenAPI 3 and JSON Schema documents with every version, and schemas can be searched by keyword. Discoverers, code bindings and the registries that AWS provides are refused, and no event is validated against a schema. [Versions and limits](docs/aws-eventbridge-schemas.md)
- **Amazon EBS volumes and snapshots.** Create, modify, tag and delete volumes through the EC2 API, take and copy snapshots, and read and write their 512 KiB blocks with verified checksums through the EBS direct APIs. A volume made from a snapshot or copied from a volume keeps its content. Snapshots can be locked, archived and shared, and Recycle Bin rules keep deleted volumes and snapshots for a while. No instance attaches a volume, so `AttachVolume` returns an error, and encryption is not available. [Operations and limits](docs/aws-ebs.md)
- **AWS Site-to-Site VPN.** Create customer gateways, virtual private gateways and VPN connections through the EC2 API, attach a gateway to a VPC, and route a VPC to it. No tunnel is negotiated: both tunnels of a connection stay `DOWN`, and no pre-shared key is made or shown. [Operations and limits](docs/aws-vpn.md)
- **AWS Transit Gateway.** Attach VPCs to a transit gateway, associate and propagate route tables, add static and blackhole routes and search them. `GET /_ec2/route` answers where the stored route tables send an address from a subnet; no packet moves. VPN, peering and multicast are not available. [Operations, routes and limits](docs/aws-transit-gateway.md)
- **AWS Direct Connect.** Order connections, create private and transit virtual interfaces and Direct Connect gateways, and associate a gateway with virtual private gateways or transit gateways, also through a proposal. No circuit exists: nothing becomes available, and nothing is forwarded. [Operations, rules and limits](docs/aws-direct-connect.md)
- **AWS Interconnect (part of the service).** Request, list, tag and delete connections from a Direct Connect gateway to synthetic partner environments that you supply in a file with `--interconnect-environments-file` (without the file there are none). No partner is contacted and no circuit exists, so every connection stays `requested`. [Operations, environments and limits](docs/aws-interconnect.md)
- **Amazon S3 Glacier vault archives.** Upload an archive to a vault with its SHA-256 tree hash, start an archive or inventory retrieval job, and download the output once the simulator clock completes the job. Vault archives share no state with S3 objects or their Glacier storage classes. [Vault workflow and limits](docs/aws-glacier.md)
- **AWS Private CA.** Create a root or subordinate certificate authority with a real local key pair, sign its request, issue certificates from three templates and record revocations. The keys are simulator-only software keys, and no CRL or OCSP response is produced. [Local PKI workflow and limits](docs/aws-private-ca.md)
- **AWS Certificate Manager.** Request private certificates signed by a local Private CA authority, import certificates with their keys, read them with GetCertificate and export them with an encrypted private key. Renew and revoke exported private certificates. Public requests with DNS validation are issued by a local simulator test CA, which is not publicly trusted, once their exact CNAME records exist in the simulator's own Route 53; requests with email validation stay PENDING_VALIDATION. [Local certificate workflow and limits](docs/aws-acm.md)
- **Amazon Aurora.** Aurora MySQL and Aurora PostgreSQL DB clusters, writer and replica instances and manual DB cluster snapshots follow a clock-evaluated lifecycle through the RDS API, and the RDS Data API runs a small local SQL subset (tables, INSERT, SELECT, UPDATE, DELETE) authenticated by a local Secrets Manager secret. A snapshot, also the final snapshot of a deleted cluster, holds the tables and rows of the cluster and can be copied and restored into a new cluster. No MySQL or PostgreSQL engine runs. [Clusters, snapshots, SQL subset and limits](docs/aws-aurora.md)
- **AWS Elemental MediaConvert (part of the service).** Queues, presets and job templates start real audio jobs: a job reads a PCM WAV object from the local S3 as its IAM role, changes the bit depth (16 or 24) and the channels (mono or stereo), and writes up to four WAV objects. Jobs can be read, listed, searched and canceled, and a paused queue holds them back. Video, every other codec and container, resampling and clipping are refused by name or end the job with an error code. [Jobs, conversion rules and limits](docs/aws-mediaconvert.md)
- **AWS Elemental MediaLive.** Pull inputs, their attachment to channels (one channel per input, class pairing, up to 20 per channel) and channel schedules (fixed, follow and immediate actions, input switches, follow chains, 1500 actions) are stored and checked through the native API. The simulator has no encoder, so a channel runs only when nothing has to be encoded: StartChannel passes Dolby Digital and Dolby Digital Plus audio through from a transport stream or HLS in the simulator's own S3, or from its own MediaPackage, to audio-only HLS in its own S3, carries out the input switches in real time and reports alerts. Video and AAC do not work: a setting that needs an encoder is refused by its path. [Channels, inputs, schedules and limits](docs/aws-medialive.md)
  The native Rust build with AWS enabled supports `CreateNetwork`, `DescribeNetwork` and `ListNetworks` for MediaLive network records. IP pools and routes use IPv4 CIDR notation. Records remain `IDLE` with no associated clusters. Saving a record does not configure network interfaces, install routes or deliver media.
- **Amazon Connect Health.** Domains, subscriptions that are activated and deactivated, and domain tags are stored through the native API, with the quota of 10 domains per account and IAM checks on the domain and the subscription. In the console, a local operator can open **Appointment practice** for a domain, manage bookings for two synthetic visitors and review the last 20 interactions. No calls, patient records or external bookings are involved. The clinical operations (medical coding, patient insights, listening sessions, datasets and feedback) return HTTP 501, and their text is neither stored nor logged. Needs an SDK that has the `connecthealth` model, such as boto3 1.45.8. [Operations and limits](docs/aws-connect-health.md)
- **AWS Elemental Inference (settings only).** Dictionaries, question sets with numbered versions, functions, feeds and their schedules are stored and checked through the native API, and a due schedule action changes the outputs of its feed. No video is received and no model runs: the `dataEndpoints` of a feed do not work and a feed policy gives nobody access. Synthetic sports fixtures come from a file of the operator (`--elemental-inference-fixtures-file`). Needs an SDK that has the `elementalinference` model, such as boto3 1.45.8. [Operations and limits](docs/aws-elemental-inference.md)
- **Amazon Aurora DSQL.** Create single-Region clusters and peer two clusters across Regions with a witness Region. Deletion protection, a customer managed key from the local KMS and a versioned resource-based policy are checked and stored. No SQL endpoint runs. [Cluster workflow and limits](docs/aws-aurora-dsql.md)
- **AWS Security Hub.** Enable the Security Hub CSPM hub of a Region, enable three standards and switch their controls, keep member records, and import, query and update custom ASFF findings with the documented provider and customer rules and retention. No security check runs and no account is invited. See [docs/aws-security-hub.md](docs/aws-security-hub.md).
- **AWS Shield.** Create a Shield Advanced subscription, protect CloudFront distributions, Route 53 hosted zones, Application Load Balancers and Global Accelerator accelerators that exist in the simulator, and group them with members computed from the protections. Response team access and emergency contacts are stored, no attack is detected or mitigated and nobody is contacted. The operator can supply synthetic attack records for protected resources, which ListAttacks, DescribeAttack and DescribeAttackStatistics then serve. [Subscription workflow and limits](docs/aws-shield.md)
- **AWS Global Accelerator.** Disabled standard accelerators take listeners and endpoint groups with port ranges, port overrides, health check settings, traffic dials and weighted endpoints, under the documented quotas, served only in us-west-2 as AWS does. A local request names the endpoint a client's connection would get from the dials, weights, affinity and failover rules. Endpoints report the target health a local Application Load Balancer really observed and stay INITIAL otherwise. No address is allocated and no traffic is moved. [Listeners, endpoint groups and local route selection](docs/aws-global-accelerator.md)
- **AWS Elemental MediaTailor.** Playback configurations return local HLS endpoint prefixes; server-side and client-side ad insertion sessions read origin manifests from the simulator's own S3 store (after s3:GetObject) and rewrite them deterministically. The ad decision server is never contacted and no ad is inserted, so breaks keep the underlying content; DASH, channel assembly playback and other origins are not served. [Playback sessions and limits](docs/aws-mediatailor.md)
- **AWS Firewall Manager.** Set the default administrator account in the local organization, create Shield Advanced policies over the Application Load Balancers and CloudFront distributions that exist in the simulator, and read their compliance, evaluated on every read. A policy with remediation creates the missing Shield Advanced protections when it is put; no web ACL is created and nothing runs in the background. [Administrator, policies and limits](docs/aws-firewall-manager.md)
- **AWS Cloud WAN.** Core networks on a Network Manager global network take versioned policy documents with segments, edge locations, attachment policies, shares and static routes; executing a version makes it LIVE, VPC attachments of simulator VPCs are mapped to segments and accepted or rejected, and GetNetworkRoutes evaluates the LIVE policy on read. No traffic flows; connect, VPN and other attachment types, network function groups and routing policies return 501. [Core networks, policies and attachments](docs/aws-cloud-wan.md)
- **AWS Network Firewall.** VPC firewalls take a firewall policy, subnet mappings, delete, subnet and policy change protections and optimistic update tokens under the documented quota of 5 per Region, and a policy in use cannot be deleted. `GET /_network-firewall/evaluate` answers whether a stored policy would pass, drop, reject or alert on a connection you describe, and which stateless rule, domain list or Suricata compatible rule decides; a rule outside the supported grammar is refused, not skipped. When the route tables of a VPC send the traffic of its internet gateway to a firewall endpoint, the firewall also filters the requests to an internet-facing load balancer: a dropped request does not arrive, and alerts go to a CloudWatch Logs log group. No other traffic passes a firewall. [Firewalls, evaluation and limits](docs/aws-network-firewall.md)
- **Amazon Application Recovery Controller.** Clusters, control panels, routing controls and safety rules can be created, and routing control states change atomically under assertion and gating rules, wait periods and overrides. Zonal shifts of an Application Load Balancer are started, extended, canceled and expire as recorded state, one per load balancer; they move no traffic. [Routing control and zonal shift](docs/aws-arc.md)
- **AWS Telco Network Builder packages.** Function and network packages are onboarded from a CSAR .zip with TOSCA descriptor checks, enabled, read back and deleted under the documented quotas and usage rules, and network instances are created and deleted as NOT_INSTANTIATED records. Instantiation, update and termination deploy nothing: each records a network operation that has already FAILED with that reason. [Packages, instances and operations](docs/aws-tnb.md)
- **Amazon Data Lifecycle Manager.** An enabled policy for EBS volumes runs on the simulator clock: with its execution role it snapshots the volumes that have a target tag, tags the snapshots and deletes old ones by count or age. The console shows the next start times and the last runs. Policies for instances and AMIs are stored but never run. [Policies and schedules](docs/aws-dlm.md)
- **AWS CodeArtifact generic packages.** Publish a generic package version with its SHA-256, download exactly the stored bytes, list, archive, dispose and delete versions, within simulator size and count limits. Repository endpoints, authorization tokens, upstreams and external connections are refused, so no package manager or public registry is involved. [Package workflow and limits](docs/aws-codeartifact.md)
- **Amazon Comprehend Medical on synthetic text.** `DetectPHI` and PHI detection jobs over local S3 objects find protected health information that has a written form (dates, ages, e-mail addresses, telephone numbers, URLs, labelled identifiers and names) with the simulator's own documented rules. It is not for real patient data and not a de-identification tool. No clinical language model exists: the other four job types can be started, described and listed but are recorded as FAILED with the reason, stopping is refused, and DetectEntitiesV2 and the Infer operations return HTTP 501. [Rules, jobs and limits](docs/aws-comprehend-medical.md)

- **[AWS CodeBuild builds](docs/aws-codebuild.md).** Start, read, list, stop and delete bounded builds. Run inline `NO_SOURCE` commands or enable a local IAM-authorized S3 ZIP with `--aws-route codebuild=tenka`. For CloudFormation projects owned by AWS Emulator, add `--aws-route codebuild.projects=aws-emulator --aws-route iam=aws-emulator` to keep the project and role there while Tenka runs the build. The standalone binary supports both project stores for built-in commands. Select each worker SDK permission independently with `--codebuild-allow-action`. An [optional offline worker](docs/aws-codebuild.md#optional-nodejs-24-worker) runs Node.js 24 in a disposable container for trusted test projects. It accepts matching build regions and a 12-digit account ID. Worker lifecycle events go to local CloudWatch Logs. Choose the Logs backend independently of project ownership. Operators can separately allow [role-scoped SDK operations](docs/aws-codebuild.md#optional-sdk-operations-in-a-build) for DynamoDB items, native Parameter Store reads, bounded S3 object transfers and one level of child builds. Each project runs with its own role. An operator can pin a local Linux tool image by ID with `--codebuild-node-image=sha256:…` on the launcher. With AWS CLI v2 installed, `aws s3 cp` can transfer single objects up to 16 MiB through the same role checks. Use `--codebuild-history-env` for specific non-secret job identifiers. The worker does not upload buildspec artifacts. Container builds run projects with a cache, but restore and save nothing. The CodeBuild actions of [AWS CodePipeline](docs/aws-codepipeline.md#builds) run as container builds too. To run ordinary shell buildspecs instead, name a local container engine and image with `--build-engine` and `--build-image`. Such [container builds](docs/aws-codebuild.md#optional-container-builds) use the service role for the AWS CLI, S3 sources and artifacts, parameters, secrets and CloudWatch Logs, report exported variables, and have no network of their own unless you name one.
  The native Rust build with AWS enabled does the same on Linux and macOS, container builds beside AWS Emulator included.
- **AWS IoT Device Management jobs.** Add things to static thing groups, run SNAPSHOT jobs on things and group members, and let devices take and report their executions through the Jobs data plane (`iot-jobs-data`), with cancel and delete (force where documented), per-execution versions, signed pages and the documented target and group quotas, from the SDK or the console. No MQTT notification, timer, rollout or dynamic group exists. [Thing groups, jobs and executions](docs/aws-iot-device-management.md)
- **Amazon Connect flows and task contacts.** Create, validate, publish, rename, list and delete flows in the Flow language subset the simulator can run, start task contacts that run their published flow once (contact attributes, Compare, target queue with MaxContacts, queueing and disconnect), describe and stop them, and read or update their attributes, with the documented 7-day task expiry, 24-month retention and active task quota. No telephony, chat, agent or routing exists. [Flows and task contacts](docs/aws-connect.md)
- **Rust Device Farm projects.** The native AWS simulator supports project deletion in us-west-2. It refuses deletion while a run is active. A run waiting for a device expires after five minutes. Deleting a project removes its device pools, uploads and runs. This does not enable device execution.
- **AWS Device Farm uploads, runs and device pools.** CreateUpload returns a local URL that takes the file by PUT; the simulator checks the archive or test spec and reports SUCCEEDED or FAILED. ScheduleRun stores a run, but no device exists: it waits as PENDING_DEVICE and ends as ERRORED or STOPPED, never PASSED. Projects take device pools with the documented rule operators, whole-list rule updates, maxDevices and clearMaxDevices, paging and tags, served only in us-west-2 as AWS does. Rules are never evaluated. [Uploads, runs, device pools and limits](docs/aws-devicefarm.md)
- **Amazon GameLift Servers fleets and game sessions.** Create builds from a zip file in the local S3 store with a storage role that trusts GameLift (with the `iam:PassRole` check), create Anywhere fleets on custom locations, and register, list and deregister computes, with the documented quotas, paging and tags. Create, search, update and terminate game sessions and reserve player slots in them. No game server process runs: a session becomes ACTIVE, accepts a player or ends only when the simulator operator reports it for a registered compute. Placements and matchmaking return HTTP 501. [Fleets, sessions and limits](docs/aws-gamelift-servers.md)
- **AWS Transform MGN.** Import an inventory CSV from native S3 to create source servers, applications and waves; read and update each server's launch and replication configuration; associate servers with applications and applications with waves; and disconnect, archive and delete servers. When the team operator supplies the disk blocks of a server, test and cutover jobs create EBS volumes from them and compare the checksums. No replication agent connects and no instance starts, so every launch ends as `FAILED` with the reason. [Scope and limits](docs/aws-mgn.md)
- **AWS Elastic Disaster Recovery.** The team operator supplies the disk blocks of a source server, and each report becomes a point in time made of real EBS snapshots. A recovery or drill creates EBS volumes from the chosen point, compares their checksums and writes a job log. No replication agent connects and no instance starts, so every launch ends as `FAILED` with the reason. [Reports, launches and limits](docs/aws-drs.md)
- **Oracle Database@AWS.** ODB networks, Exadata infrastructures, Exadata VM clusters and Autonomous VM clusters with the documented subnet, Availability Zone, host name, client token and delete-in-use rules and IAM checks. The simulator has no Oracle Cloud Infrastructure, so every resource is recorded FAILED with the reason and database servers, nodes and peering return HTTP 501. [Lifecycle and limits](docs/aws-oracle-database.md)
- **AWS Elemental MediaPackage origin endpoints and VOD packaging configurations.** Create, describe, list, update and delete live origin endpoints under channels and VOD packaging configurations under packaging groups, with the documented quotas, update defaults, paging, parent protection and the `TagResource` and `iam:PassRole` checks. A live channel takes HLS (MPEG-TS) from an encoder such as FFmpeg at its ingest URL, and its HLS endpoints play it back, both with the simulator's sign-in. DASH, CMAF, Smooth Streaming, every DRM `Encryption` setting and VOD assets are refused. [Endpoints, configurations and limits](docs/aws-mediapackage.md)
- **Amazon Chime SDK meetings and messaging channels.** Create, get and delete meetings; create, list, update and delete attendees with the documented capability rules, limits and idempotent ExternalUserId; create, list and delete app instance users; and create, list and delete channels and memberships as an AppInstanceUser bearer with the documented mode rules. No media flows: a meeting has no media placement, join tokens are accepted by nothing, and messages and transcription return HTTP 501. [Scope and limits](docs/aws-chime-sdk.md)
- **Amazon Polly lexicons and voices.** The console and SDK store, read, list and delete PLS pronunciation lexicons with the attributes the service derives, and list the published voices with their language and engines. Speech synthesis and synthesis tasks are refused; the simulator has no speech engine. [Polly operations](docs/aws-polly.md)
- **AWS AppConfig.** Store hosted configuration versions, validate them against a JSON Schema, and roll one out with a linear deployment strategy. State and progress follow the simulator clock, and you can stop or revert the rollout. [Rollout workflow](docs/aws-appconfig.md)
  The native Rust CLI with AWS enabled stores, reads, lists and updates strategy definitions with `ReplicateTo=NONE`. It rejects SSM document replication. Strategy deletion and rollout execution remain unavailable in Rust.
- **Amazon WorkSpaces.** The console and SDK register directories on native EC2 subnets with the native `workspaces_DefaultRole` role, import BYOL images, create bundles, and create, describe, start, stop and terminate WorkSpaces under the documented default quotas. No desktop, volume or domain controller exists; each step settles on the simulator clock. [Directories, bundles and WorkSpaces](docs/aws-workspaces.md)
- **AWS HealthOmics references and read sets.** Import FASTA reference genomes and gzip FASTQ read sets from the local S3 store with an IAM role that trusts the service, read back the stored files, the computed FASTA index, read and base counts and ETags, export read sets to S3, and delete them under the documented rules. A workflow records its checked definition archive and parameter template; its runs end FAILED because there is no WDL, Nextflow or CWL engine. BAM and CRAM files and variant stores are not supported. [HealthOmics](docs/aws-omics.md)
- **Product status:** [Azure](docs/azure-product-status.md) and [Google Cloud](docs/gcp-product-status.md) list what works, what is only recorded and what is not started.
- **Configuration-only catalogs:** [AWS](docs/aws-catalog.md),
  [Google Cloud](docs/gcp-catalog.md), [Azure Resource Manager](docs/azure-catalog.md)
  ([deploy ARM templates to a resource group, with validate and what-if](docs/azure-catalog.md#arm-template-deployments);
  [view saved custom network security rules, Cosmos DB account regions, and Service Bus queue delivery settings](docs/azure-catalog.md#console-and-api-reference)).
  AWS Parallel Computing Service stores clusters, compute node groups and queues
  with a lifecycle on the engine clock, validates subnets, security groups and
  instance profiles against the native EC2 and IAM stores, and keeps the
  documented Slurm settings and size limits readable and mergeable with
  `UpdateCluster`. The console lets you change a compute node group’s maximum
  instance count within the cluster limit. Retrying a cluster, group or queue update with the same
  client token and parameters within 24 hours preserves later edits. A cluster with the Slurm REST API turned on takes Python jobs
  through a subset of that API and really runs them, one at a time, in the
  contained interpreter. Slurm itself does not run, shell jobs are refused and
  no instance is launched. [Lifecycle, limits, jobs and references](docs/aws-pcs.md);
  [queue associations and IAM](docs/pcs-queue-associations.md).
  Amazon WorkSpaces Secure Browser stores portals and their user settings and
  network settings, associates one settings resource with several portals,
  checks network settings against native EC2 VPCs, subnets and security groups,
  and refuses deleting settings in use. No browser session, streaming instance
  or network interface exists. [Associations, references and IAM](docs/aws-workspaces-web.md).
  Google Compute decides Private Service Connect connections between a service
  attachment and the endpoints of other VPC networks in the team project. No
  traffic is served. [Connection states and limits](docs/gcp-catalog.md#private-service-connect).
  Google Compute stores empty Cross-Site networks with a name and description.
  [Supported operations and physical limits](docs/coverage-assessment.md#cross-site-interconnect).
  Amazon MSK stores custom configurations and attaches a compatible revision
  at cluster creation. Revision 1 returns the original `server.properties`
  bytes. Tagged cluster creation also requires permission to tag the new cluster.
  The console, SDK and MSK API reference share these records.
  [Supported MSK operations and limits](docs/aws-catalog.md#msk-custom-configurations)
  `--rds-private-postgres-topology` optionally validates private standalone
  PostgreSQL configuration against native EC2 on authenticated loopback. It
  starts no database and returns no endpoint.
  Native RDS DB instances return saved parameter and option group names, not an
  applied status: the optional `ParameterApplyStatus` and option-group `Status`
  are omitted. Reading an older SQLite record does not rewrite it. An authorized
  modification drops any stale application statuses without changing unrelated
  configuration. Instance status is `creating`, `stopped` or `starting`
  (`deleting` in a successful delete response) and never `available`, with no
  database endpoint. An instance can be stopped, started and restored from a
  manual DB snapshot, which holds configuration only. An instance can also be
  renamed, and an instance or a DB cluster can be protected from deletion. A DB
  parameter group returns only the values its user changed, and DescribeEvents
  lists what the RDS operations here did, for up to 14 days.
  A CloudFormation stack with a virtual machine can also declare one PostgreSQL
  instance; that one becomes `available`, and the machine can use its endpoint.
  [States, settings, events and DB snapshots](docs/aws-rds.md)
  These do not run workloads, provide data planes or provision real cloud resources.
  AppFlow stores S3-to-S3 flow definitions. An `OnDemand` definition
  rejects schedule settings; a `Scheduled` definition requires a nonblank
  schedule expression. `StartFlow` runs an `OnDemand` flow once, between two
  local S3 buckets, and `DescribeFlowExecutionRecords` lists its runs; there is
  no scheduler or other transfer. Connector profiles store configuration only:
  credentials are checked and discarded, nothing connects, and no flow can use
  a profile. [AppFlow](docs/aws-appflow.md)
  AWS IoT FleetWise stores signal catalogs, vehicle models, decoder manifests,
  vehicles with their AWS IoT things, fleets and campaigns, and checks each
  against the others; campaigns move between approval, running and suspended.
  No vehicle connects, but the local administrator can supply telemetry samples
  of one; running campaigns collect from them into local S3 or Timestream.
  Creating a resource, and UpdateVehicle, also check the action on every
  resource the request references, as the service authorization reference lists.
  [IoT FleetWise](docs/aws-iot-fleetwise.md)
  AWS Batch validates job-queue time-limit actions against the queue family
  and allows time limits from 600 to 86,400 seconds; it does not execute them.
  A scheduling policy cannot be deleted while a saved job queue references it.
  An existing FIFO job queue cannot be assigned a fair-share scheduling policy.
  Disable a job queue before deleting it; a refused deletion leaves it unchanged.
  To delete a compute environment, disable it and remove it from every job queue in the same Region.
  Batch runs submitted jobs whose container is the official `python:3.12` image with a `python3 -c` command, in the simulator's own Python and one at a time, with retries, dependencies, exit codes and output in CloudWatch Logs. It pulls no image, and a job that it cannot run says why. [Which jobs run](docs/aws-batch.md)
  AWS Organizations creates a local organization, member accounts and OUs, moves members, and enforces a bounded SCP on actual member Organizations reads. [Organization tree, account creation and policy scope](docs/aws-organizations.md)
  AWS Application Auto Scaling changes an existing DynamoDB table’s provisioned read or write capacity using registered bounds, a custom CloudWatch metric or a one-time UTC schedule. [Supported targets, policies and schedules](docs/aws-application-auto-scaling.md)
  Service Quotas shows the AWS default and the enforced local limit for regional B2B Data Interchange Profiles. It stores account-level increase requests that you can retrieve by ID or filter by status. [Supported quota and request lifecycle](docs/aws-catalog.md#b2b-data-interchange-profile-quota).
  Resource Groups shows local ECR repository ARNs matching a named group’s tag key and value. Open the group in the service catalog to edit its saved filter.
  Policies for `CreateGroup` and `ListGroups` require `Resource: "*"`, including when all groups share an ARN pattern. All eleven supported operations return HTTP 403 `ForbiddenException` on IAM denial. Plain and tag-query groups omit `ApplicationTag`. [Resource Groups workflow and IAM requirements](docs/aws-catalog.md#ecr-repository-group-membership)
  The AWS catalog console registers a name, image name, vCPUs and memory,
  and deregisters exact revision ARNs without deleting inactive history.
  Redshift can read tags on one existing stored resource ARN; it does not
  enumerate account-wide tags or execute SQL.
- **Opt-in owned PostgreSQL:** The [local operator flag](docs/design/rds-owned-workload.md)
  admits one pinned private workload on Linux/amd64 authenticated loopback,
  separately from Battle and the metadata-only default. A qualifying,
  authorized create is still required; the API publishes no endpoint,
  credentials, guest connectivity, or readiness claim.

After signing in, open <http://127.0.0.1:4566/_simulator/docs/> for the API reference.
Examples are static; **Test Request → Send** makes a live local request.
See [API navigation](docs/api-reference.md) and [SDK connection examples](test/platform/README.md).
Use an explicit local endpoint and the guide's local authentication, never real cloud credentials.

- **Frontend Web and Mobile → AWS Amplify** reads saved [regional app metadata](docs/console.md#aws-amplify) without running builds, hosting, or deployments.
- **Analytics → Amazon Kinesis Data Streams** lists regional streams, opens their saved [configuration](docs/console.md#kinesis-data-streams), and reads and writes records in fixed local shards. The SDK and stream detail view share those records and their five-minute iterators. [Local stream records](docs/kinesis-data-streams.md)
- Kinesis Video Streams accepts bounded local Matroska/AVC uploads. Use the native media endpoint to store fragments and read back their original encoded frames across restarts. [Local video media](docs/kinesis-video-media.md)

## Before using it with others

- This is a learning simulator, not a production cloud replacement. Cloud APIs,
  IAM and console behavior are limited subsets. Unlisted services and operations
  are unsupported; roadmap entries are not working features.
- Secrets Manager values and KMS key material are stored in local SQLite, and so are the
  secrets, parameters, keys and certificate authority keys of Google Cloud, in plaintext.
  So are the secret values and private keys of Azure Key Vault, Azure App Configuration values
  and Azure Table Storage entities, without encryption.
  Do not use real secrets or treat this as production secret storage.
- Give each team its own **process, SQLite database and operator token**.
  Hosts authenticate users, authorize proxy routes and issue identity-bound
  participant tokens. Selecting an IAM identity or binding to localhost is not tenant isolation.
- Google Cloud Storage, and Azure Blob, Table Storage, App Configuration and Key Vault use local ownership, not Google IAM or Azure RBAC.
  In Cloud Storage, **Buckets → Configuration** reads [saved bucket metadata](docs/gcp-console.md#bucket-configuration)
  without editing settings or performing geographic replication.
- `--allow-remote` adds no TLS or tenant isolation. Use it only behind a trusted
  authenticated proxy or on an isolated network. The same OS user can access local files.
- Challenge support is separate from service support. Check the
  [challenge compatibility table](docs/catalog.md) before enabling a problem.

Read the [security boundaries](SECURITY.md) before hosting participants.

## Development

The native Rust CLI also serves these parts of Google Cloud and Azure for the configured owner (`--cloud-storage-owner`) and the configured project (`--gcp-project`, `--gcp-project-number`). Each part is a Cargo feature. Without its feature, a Google Cloud service answers 501.

- `gcp-storage`: 11 Cloud Storage operations on buckets and objects below `/_simulator/providers/gcp/storage/v1`. Uploads can be `media`, `multipart` or `resumable`, up to 1 MiB for each object. Batch requests, Google credentials and IAM are not supported.
- `gcp-pubsub`: 21 Pub/Sub operations on topics, subscriptions and snapshots. The Rust CLI stores snapshot labels and replaces or clears them with `updateMask=labels`. A topic lists its attached subscriptions and snapshots by name. Topic and subscription labels, topic updates and subscription detachment remain unsupported.
- `gcp-catalog`: the 43 APIs of the [Google Cloud service catalog](docs/gcp-catalog.md) with all 790 reviewed methods, such as AlloyDB, BigLake, Dataplex, Cloud Logging and Secure Web Proxy. The answers, limits and permissions are those of the Go CLI. `etag`, `requestId`, `validateOnly`, `updateMask`, pages and operations work where the API has them. Only configuration is saved. No database, job or network runs.
- `gcp-trace`, `gcp-errorreporting`, `gcp-dns`, `gcp-profiler`: all operations that the Go CLI serves of [Cloud Trace](docs/gcp-trace.md) v1, [Error Reporting](docs/gcp-error-reporting.md) with its source log, Cloud DNS v1 and [Cloud Profiler](docs/gcp-profiler.md).
- `gcp-licensemanager`: the 8 operations of [License Manager](docs/gcp-license-manager.md) after a start with `--enable-license-manager`, for `office-2021` and each `--license-manager-product`.
- `gcp-universalledger`: the 7 methods of [Universal Ledger](docs/gcp-universal-ledger.md) after one start with `--universal-ledger-operator-key-file`, with the same transactions, signatures and bounds as the Go CLI. Both programs read the same saved ledger.
- `gcp-firebasestorage`: the 4 operations of [Firebase Storage](docs/gcp-firebase-storage.md) after a start with `--enable-firebase-storage`.
- `gcp-earthengine`: all 13 operations and 22 algorithms of [Earth Engine](docs/gcp-earth-engine.md) that the Go CLI serves, over GeoTIFF objects of `gcp-storage`. Statistics and pixels have the same numbers and bytes.
- `gcp-mediacdn`: the 16 operations of [Media CDN](docs/gcp-media-cdn.md) on services, origins and keysets, and the local delivery path with routes, signed requests, ranges and the cache, which a restart empties.
- `gcp-kms`: the 24 operations of [Cloud KMS](docs/gcp-kms.md) that the Go CLI serves, with OpenSSL instead of the Go standard library. Keys and ciphertexts of either CLI work in the other one.
- `gcp-secretmanager`: the 24 operations of Secret Manager and the 11 of Parameter Manager, as in [the guide](docs/gcp-secret-manager.md). The key material and the secret values are plaintext in the state file, as with the Go CLI.
- `gcp-privateca`: the 30 operations of [Certificate Authority Service](docs/gcp-certificate-authority-service.md) that the Go CLI serves, with OpenSSL instead of the Go standard library. An authority of either CLI goes on signing in the other one. A signing request that is not valid DER gets another error text than from the Go CLI.
- `gcp-batch` reads locally saved [Batch](docs/gcp-batch.md) jobs, tasks and operations. The configured owner can cancel a queued job or delete a queued or finished job when no task is running. The changes and operation history persist together. Job details include stored script text. A job with environment settings or unsupported fields returns 501 for the requested job or page. Job creation and changes that need a worker return 501. This build never schedules or runs Batch jobs.
- `gcp-bigquery` serves `insert`, `get`, `list`, `patch` and `delete` for [BigQuery](docs/gcp-bigquery.md) datasets and table metadata in the configured project. The owner can update descriptions, labels and compatible schemas. Use `tabledata.insertAll` and `tabledata.list` to append and page through typed local rows. Queries, jobs, individual row edits and deletion of populated tables remain unsupported.
- `gcp-bigtable`: all 30 operations that the Go CLI serves of [Bigtable](docs/gcp-bigtable.md). The Admin API v2 covers instances, clusters, app profiles, tables, column families with garbage collection rules, `dropRowRange` and operations. The Data API v2 reads rows with filters, samples row keys, and changes rows, also with `checkAndMutateRow` and `readModifyWriteRow`.
- `gcp-dataflow`: all 15 operations that the Go CLI serves of [Dataflow](docs/gcp-dataflow.md) v1b3. A job of the classic template Word_Count counts the words of Cloud Storage objects and writes the result there. A job that a stop of the program interrupts runs again after the next start.
- `gcp-workflows`: all 17 operations that the Go CLI serves of [Workflows](docs/gcp-workflows.md) and Workflow Executions. Workflows really run, with their standard library, retries, parallel steps and waits. An execution goes on after a restart. HTTP requests, connectors and callbacks from a workflow are not supported. Dataflow and Workflows are not in the WebAssembly build.
- `azure-resource-groups`: list, get, create, tag and delete resource groups. Only an empty group can be deleted. The Rust CLI answers 501 for a group that still holds resources, while the Go CLI deletes them too.
- `azure-blob`: the 9 container and blob operations of [Azure Blob Storage](docs/azure-blob.md) below `/_simulator/providers/azure/tenkacloudlocal`, with conditions, ranges, MD5 and CRC64, listing with prefixes and markers, and deletion.
- `azure-queue`: 8 Queue Storage operations below `/_simulator/providers/azure-queue/tenkacloudlocal`. Create and delete queues, and put, get, peek, update, delete and clear messages. Queue metadata and the list of queues are not supported.
- `azure-table`: 10 Table Storage operations below `/_simulator/providers/azure-table/tenkacloudlocal`. Create, list and delete tables. Insert, read, query, update, merge and delete entities with filters, pages and entity tags, or change up to 100 of them in one change set.
- `azure-appconfig`: all 14 operations of [Azure App Configuration](docs/azure-app-configuration.md) on key-values, labels, locks, revisions and snapshots.
- `azure-keyvault`: the 28 operations on secrets and software keys of [Azure Key Vault](docs/azure-key-vault.md). Use dummy values only: they are stored without encryption.

These Azure services take the access token of the simulator. Shared keys and shared access signatures are not supported. With Azure ARM, Blob and Queue enabled, the Rust CLI can manage additional local StorageV2 accounts.

On Linux and macOS, the native Rust CLI also runs the synthetic Microsoft Entra commands: [`entra-graph`](docs/azure-entra-graph.md), [`entra-saml`](docs/azure-entra-local-saml.md#run-with-an-existing-service-provider) and [`entra-verification-fixture`](docs/azure-entra-verification-fixture.md). `local-sso` and `local-saml-setup` need the Go CLI.

With the Cargo feature `vmware-cloud` and `--vmware-cloud-owner`, the native Rust CLI serves the same 17 operations of [VMware Cloud on AWS](docs/vmware-cloud-on-aws.md) as the Go CLI, with its token service. SDDCs, clusters and hosts are saved configuration. No ESXi host and no vSphere runs.

With `gcp-cloudscheduler` enabled, the native Rust CLI supports only `projects.locations.list` and `projects.locations.get` for the configured project owner. Send `GET` to `/_simulator/providers/gcp/cloudscheduler/v1/projects/{project}/locations` to list locations or append `/{locationId}` to fetch one. The five IDs are `asia-northeast1`, `europe-west1`, `us-central1`, `us-east1` and `us-west1`. Lists are ordered by ID and accept `pageSize` (maximum 500) and `pageToken`. Job management, job execution and console access are unsupported.

The Rust CLI lists catalog operations by service in `services.catalog.enabledOperations` and `services.catalog.unavailableOperations` at `/_simulator/v1/capabilities`. Requests that need unavailable service logic return HTTP 501. The SDK reference also documents operations that are unavailable locally.

With AWS enabled, the native Rust CLI serves every operation that the Go CLI serves of these services. The linked guides describe both programs.

- [AWS IoT Core](docs/aws-iot-core.md): `iot` and `iot-data` with MQTT 3.1.1 over WebSocket at `/mqtt`, topic rules and their actions, [Device Management](docs/aws-iot-device-management.md) with `iot-jobs-data` and [Device Defender](docs/aws-iot-device-defender.md). Rules cannot send to AWS IoT Wireless devices yet.
- [AWS IoT FleetWise](docs/aws-iot-fleetwise.md) with the telemetry that the operator supplies, and [AWS IoT TwinMaker](docs/aws-iot-twinmaker.md).
- [AWS DevOps Agent](docs/aws-devops-agent.md), [Incident Manager](docs/aws-incident-manager.md) (`ssm-incidents` and `ssm-contacts`) and [AWS Continuum](docs/aws-continuum.md) with `--continuum-package-file`.
- [Cost and Usage Reports](docs/cost-usage-reports.md) with their delivery to S3, and Recycle Bin (`rbin`).
- [Amazon WorkMail](docs/aws-workmail.md) and [Amazon Q Business](docs/aws-qbusiness.md). A chat needs a local backend and the `--bedrock-model` of its guide. It shares the backend, its time limit and its slots with Bedrock Runtime.
- [Amazon Lightsail](docs/aws-lightsail.md) and [AWS Outposts](docs/aws-outposts.md) records.
- [Amazon MQ](docs/aws-mq.md), [Amazon Keyspaces](docs/aws-keyspaces.md) with its CQL port, [S3 Glacier](docs/aws-glacier.md), [Aurora DSQL](docs/aws-aurora-dsql.md), the RDS Data API of [Aurora](docs/aws-aurora.md), [AWS Data Exchange](docs/aws-data-exchange.md) and Timestream queries.
- [AWS HealthLake](docs/aws-healthlake.md) with its FHIR endpoint, [Amazon Personalize](docs/aws-personalize.md) and [Bedrock AgentCore](docs/aws-bedrock-agentcore.md), whose agents run in the pinned Python interpreter.

With AWS enabled, the native Rust CLI stores MediaTailor source locations. `CreateSourceLocation` and `UpdateSourceLocation` reject duplicate segment delivery names. Source and default delivery URLs must start with `http://` or `https://`. Individual segment delivery URLs may also start with `/`. Creation rejects tag keys beginning with `aws:`. Use `DescribeSourceLocation` or `ListSourceLocations` to read the settings. The CLI does not contact these URLs or serve playback sessions.

With AWS enabled, the native Rust CLI stores Network Manager device metadata in an existing global network. Use `CreateDevice`, `UpdateDevice` and `GetDevices` to create, update and list devices. Omit `SiteId`. The simulator rejects site placement and does not connect to devices.

With AWS enabled, the native Rust CLI manages IVS Chat rooms, logging configurations and tags. `CreateRoom` and `CreateLoggingConfiguration` also require `ivschat:TagResource` when tags are supplied. A destination supplied on creation or in `UpdateLoggingConfiguration` must select exactly one of S3, CloudWatch Logs or Firehose. Tag keys cannot start with `aws:`, and tags cannot contain control characters. Chat connections, token issuance and log delivery are unavailable.

The native Rust build with AWS enabled stores AWS App Mesh configuration locally. Use `CreateMesh`, `DescribeMesh`, `ListMeshes` and `DeleteMesh` for meshes, and `CreateVirtualService`, `DescribeVirtualService`, `ListVirtualServices`, `UpdateVirtualService` and `DeleteVirtualService` for their virtual services. Omit `spec.provider` on create and update. A non-null provider returns `BadRequestException`. The simulator does not resolve DNS names, configure Envoy or route traffic.

With AWS enabled, the native Rust CLI supports MediaPackage v2 channel groups, channels and tags. `CreateChannel` defaults to HLS. Both `CreateChannel` and `UpdateChannel` require CMAF input if the resulting settings enable `MQCSInputSwitching` or `PublishMQCS`. The simulator stores settings only. It provides no ingest URLs, origin endpoints or media delivery.

The native Rust CLI with `gcp-telcoautomation` exposes two read-only Telco Automation methods. Pass `--enable-telco-automation` on each start. Only the configured project owner can use them, outside a console session, in `us-central1` or `europe-west1`. Send `GET` to `/_simulator/providers/gcp/telcoautomation/v1/projects/{project}/locations/{location}/publicBlueprints` for `ListPublicBlueprints` or append `/local-example` for `GetPublicBlueprint`. The Rust CLI does not support blueprint editing, approval or revisions.

The Rust AWS catalog supports 16 IVS RealTime metadata operations. CreateEncoderConfiguration, CreateStorageConfiguration, CreateStage and TagResource validate tags. CreateStage rejects participant token requests. Each resource supports get, list and delete. Stages also support UpdateStage. Use UntagResource and ListTagsForResource to remove and inspect tags. The simulator stores up to 20 records of each type per Region. It does not access S3, issue tokens, provide media endpoints, stream or record. Ingest configurations, public keys, participants, replication, sessions and compositions are unavailable.

With AWS enabled, the native Rust CLI stores Amazon MSK provisioned cluster settings and custom configurations. You can create, describe, list and delete both kinds of records, read configuration revision 1 and manage cluster tags. Attach a compatible configuration from the same account and region when creating a cluster. Delete attached clusters before removing their configuration. Clusters remain `CREATING`. The simulator starts no brokers, creates no network interfaces and exchanges no messages. Serverless, V2 and update operations are unavailable.

With AWS enabled, the native Rust CLI stores RTB Fabric requester and responder gateways, links and tags. Both gateways see the same link status. Each side keeps its own tags, attributes and log settings. The responder can accept or reject a request within seven days. Delete links before deleting a gateway. The Rust CLI does not forward bids, provision network interfaces or support external links and module flows.

The Rust CLI supports 13 Timestream Write metadata operations. Databases and tables support create, describe, list, update and delete, plus TagResource, UntagResource and ListTagsForResource. ListTables requires DatabaseName. A fourteenth operation, WriteRecords, stores single-measure samples locally, up to 100 per batch, 128 per table and 1024 per team. A higher version replaces a sample of the same type. WriteRecords and UpdateTable prune expired samples. UpdateTable recalculates expiry for surviving samples in the same transaction. Retention defaults to 6 hours in memory and 73000 days on magnetic storage. KMS and magnetic write settings are stored locally. There is no KMS call, external delivery, DescribeEndpoints, query or batch load support. Signed SDK access has not been verified.

The Rust CLI supports 13 Athena metadata operations. Workgroups and data catalogs support create, get, list, update and delete, plus TagResource, UntagResource and ListTagsForResource. Workgroup updates change only state and description. Deleting a workgroup with execution history from the last 45 days requires RecursiveDeleteOption. Catalog parameters and output locations are local settings. Federated catalogs, provisioning, query execution, results, execution listing and external storage access are unavailable. Signed SDK access is unverified.

The Rust CLI supports 16 EventBridge Schemas operations for custom registries, schema definitions, versions and tags. It stores JSON objects locally and checks the version marker for OpenApi3. Changes to content or type create a new version. Removing the current version restores the newest remaining one without reusing numbers. SearchSchemas matches all keywords against the name, description and current content. The limits are 10 registries per region, 100 schemas per registry, 100 versions per schema and 64 KiB per stored document including metadata. AWS-provided registries, event validation, discovery, code bindings, export and resource policies are unavailable. Signed SDK access is unverified.

The Rust CLI supports 21 Oracle Database@AWS (ODB) metadata operations. It stores ODB networks, Exadata infrastructure, VM clusters, Autonomous VM clusters and tags locally. Networks and infrastructure support create, get, list, update and delete. Both cluster types support create, get, list and delete. Clusters reference a network and infrastructure in the same region, with matching zones where comparable. Each region holds up to ten records of each kind. Resources report FAILED because no OCI infrastructure, databases, listeners or network connections are provisioned. Cluster updates, managed service access, peering and onboarding are unavailable. Signed SDK access is unverified.

With AWS Amplify enabled, the native Rust CLI stores regional app and branch settings in SQLite. You can create, get, list, update and delete apps and branches, and manage their tags. The simulator allows 25 apps per Region and 50 branches per app. Delete the branches before deleting the app. `CreateApp` and `CreateBranch` reject basic authentication credentials and requests to enable basic authentication, including in automatic branch settings. The simulator does not connect to repositories, run builds, deploy or host apps, or provision domains.

The Rust CLI stores BCM Data Exports definitions locally. It supports CreateExport, GetExport, ListExports, UpdateExport, DeleteExport, TagResource, UntagResource and ListTagsForResource. UpdateExport replaces the definition, drops an omitted description and updates the name shown in lists. A nested ExportArn must match the requested ARN. Query text must start with a SELECT token followed by another token. The simulator never runs queries, refreshes exports or contacts S3. GetExecution, ListExecutions, GetTable and ListTables are unavailable.

The Rust CLI supports AWS Resource Groups metadata through CreateGroup, GetGroup, UpdateGroup, DeleteGroup, ListGroups, Tag, Untag and GetTags. GetGroupQuery and UpdateGroupQuery read and replace an existing TAG_FILTERS_1_0 query with one exact tag key and value for AWS::ECR::Repository. Use Group for a name or ARN. ListGroupResources is unavailable, so these definitions do not return repository membership. Other query types, explicit membership, search, configuration and tag sync are unsupported.

The Rust CLI stores AWS B2B Data Interchange profiles, capabilities, transformers and partnerships. Each supports create, get, list, update and delete. TagResource, UntagResource and ListTagsForResource work by ARN. Partnerships require at least one capability. Omitting capabilities during an update preserves the association. The simulator stores mapping templates and S3 locations as metadata. The Rust CLI does not run or retrieve transformer jobs, access those locations, generate mappings or test conversions, mappings or parsing.

The Rust CLI supports EventBridge custom bus metadata through CreateEventBus, DescribeEventBus, ListEventBuses, UpdateEventBus and DeleteEventBus. DescribeRule, ListRules, EnableRule and DisableRule read or change the stored state of existing custom bus rules. TagResource, UntagResource and ListTagsForResource apply to buses and rules. The default bus is unavailable. DeleteRule removes a stored rule only when the target table from Go confirms that the rule has no targets. CreateArchive and UpdateArchive validate optional patterns and store definitions alongside DescribeArchive, ListArchives and DeleteArchive. These archives collect no events. Rust cannot create rules, manage targets, test patterns or send events. Changing rule state in Rust does not run a rule.

The Rust CLI stores Resilience Hub recovery objectives through CreateResiliencyPolicy, DescribeResiliencyPolicy, ListResiliencyPolicies and UpdateResiliencyPolicy. A supplied policy must cover Software, Hardware and AZ. Description-only updates preserve existing targets. Deletion, standalone tagging, application management and assessments are unavailable.

The native Rust CLI runs 12 CodeConnections metadata operations and nine Cloud SQL Admin v1 methods under `/_simulator/providers/gcp/sqladmin/v1`. The repeatable `--code-connection name=https://example.invalid` option completes local GitHub handshakes for configured names. It does not contact a provider or accept token files.

The default native Rust CLI exposes the reviewed Azure Resource Manager catalog at `/_simulator/providers/azure-arm` via the `azure-arm` feature. The authenticated local subscription owner can manage supported configuration records (including resource groups, Log Analytics workspaces and ARM template records) using the reviewed API versions. With both `azure-blob` and `azure-queue` enabled, ARM manages local StorageV2 accounts, default service properties, containers and queues in the same SQLite transaction as the data services. Account keys and SAS issuance remain unsupported. No actual network, workload, secret or real Azure call occurs. Capabilities and limitations are described in [Azure ARM catalog](docs/azure-catalog.md); refer to the running build’s capability document for supported operations.

The [Rust port](rust/README.md) is in development. In a native build with the `console` feature, authenticated clients can read JSON reference metadata with `GET /_simulator/v1/catalog/aws`, `GET /_simulator/v1/catalog/gcp`, or `GET /_simulator/v1/catalog/azure`. Each route also requires its matching provider feature (`aws`, `gcp`, or `azure`). The entries describe the Go reference API. Check the running Rust build’s `GET /_simulator/v1/capabilities` and the [porting results](https://github.com/susumutomita/TenkaCloudSimulator/issues?q=label%3Arust-port) before using an operation.

The default native Rust CLI includes the `sakura` feature. The read-only IaaS directory requires `--enable-sakura-disks` and the configured Sakura environment, project, zone and owner. The authenticated local owner outside console scope must also send the [public local protocol marker](docs/sakura.md). Under `/_simulator/providers/sakura/cloud/zone/{zone}/api/cloud/1.1`, GET on `region`, `zone`, `product/disk` and `product/server` lists the local catalog. Append `/{id}` to read one entry. These eight operations appear in `sakuraDirectory`. Use a percent-encoded JSON query for paging, field filters, sorting by ID or name (also Region.ID for zones), Include and Exclude. Searches are limited to 100 terms and 8192 query bytes. Literal JSON across persistent connections, comparison operators, disk or server instances and VM execution are unsupported.

The default native Rust CLI enables `azure-blob` at `/_simulator/providers/azure/tenkacloudlocal` (version `2023-11-03`). Only the local account owner outside a console session can create, list and inspect containers or put, get, list and inspect blobs. Metadata can be set on creation or upload and included in listings. Deletes, separate metadata updates, block staging, SharedKey and SAS are unsupported.

The default native Rust CLI includes the `tenka-simulator` feature `azure-appconfig`. It supports two Azure App Configuration operations on a store that already exists in the local Azure Resource Manager (ARM) database. Only the configured local Azure owner outside a console session can use them. The store's public network access setting must allow the request.

- `GetKeys` lists key names with `GET /_simulator/providers/azure-appconfig/{store}/keys?api-version=2026-04-01`.
- `GetLabels` lists label names with `GET /_simulator/providers/azure-appconfig/{store}/labels?api-version=2026-04-01`.

Each page contains up to 100 names. An unlabelled entry has a null name. Both routes accept `HEAD` for headers only. The Rust API does not return configuration values or support store creation, writes, locks, filtered listings, revision history or snapshots. The [fuller App Configuration API](docs/azure-app-configuration.md) describes the Go implementation.

With `gcp-appengine` enabled, the native Rust CLI serves the same 22 App Engine Admin v1 methods as the Go CLI and runs the deployed Python 3.12 versions behind the traffic split and the firewall: see [App Engine](docs/gcp-appengine.md). The feature turns on `gcp-storage`, from which a deployment copies its sources. All services that run Python share the interpreters of the process, while the Go CLI has separate ones for App Engine.

In the native Rust build with AWS enabled, authenticated clients can read the 35 supported IAM operations and built-in managed policies under `services.iam` in `GET /_simulator/v1/capabilities`. Access keys are metadata only and cannot authenticate requests.

The native Rust AWS catalog supports seven Account Management operations for the standalone account. Use `GetAccountInformation` and `PutAccountName` for the local name, `GetContactInformation` and `PutContactInformation` for the entire primary contact, and `PutAlternateContact`, `GetAlternateContact` and `DeleteAlternateContact` for BILLING, OPERATIONS and SECURITY. The team database shares this metadata across Regions. Replacing the primary contact clears omitted optional fields. An unset contact returns `ResourceNotFoundException`. Older databases omit unknown creation dates. Omit `AccountId`. Organization accounts, primary email operations and Region management are unsupported. No contact receives a message or call.

The native Rust AWS catalog stores MediaConvert configuration in SQLite by Region. Create, get, list, update and delete on-demand queues, job templates and presets. The system queue Default is read-only. Queue counts come from local pending work, and templates can reference an existing queue ARN. ListJobTemplates and ListPresets accept a Category filter. GetJob reads existing job metadata by ID. Tags, reserved queues, policy operations, job submission, listing, search, cancellation and media conversion are unavailable in this Rust implementation.

The native Rust AWS catalog stores CodeGuru Profiler groups and their tags in SQLite by Region. CreateProfilingGroup, DescribeProfilingGroup, ListProfilingGroups, UpdateProfilingGroup and DeleteProfilingGroup manage group settings. The list returns both names and descriptions regardless of includeDescription. Describe, list and update responses include stored agent timestamps when available. ConfigureAgent, PostAgentProfile, ListProfileTimes and GetProfile are unavailable. The simulator runs no profiler agent.

The native Rust AWS build stores Amazon IVS low-latency metadata in local SQLite. You can create, get, list, update and delete playback restriction policies, create, get, list and delete recording configurations, and add, remove and list resource tags. GetChannel, BatchGetChannel and ListChannels read existing channel records only. The destination bucket name is stored locally. The simulator does not contact S3, record or stream media, change channels, manage keys or support stream sessions. IVS RealTime is separate.

The native Rust build with AWS enabled supports these individual AWS services with the same local state as the Go version. AWS KMS has 17 operations for symmetric keys, aliases, grants and scheduled deletion, and a role session can describe a key with a signed request. Secrets Manager has nine operations for secrets, versions and stages. AWS Support has seven operations for cases, communications and attachments. CodeCatalyst has 11 operations on spaces and projects that `--codecatalyst-fixture` imports once per team database. Its workflows are metadata only. CodeStar Notifications can only list and delete existing rules (`ListNotificationRules` and `DeleteNotificationRule`). Creating, updating and describing rules return HTTP 501 until the Rust build has CodeCommit.

The Rust catalog stores Amazon Chime SDK Identity app instances and their users in the local team database. Create, describe, list, update and delete app instances. Create, describe, list and delete users within an instance. Repeating the same user creation returns the same ARN. Deleting an instance removes its users. Local limits are 25 instances per Region, 100,000 users per instance and 1,024 UTF-8 bytes of metadata at creation. These records cannot sign in or send messages. User updates, expiration, tags on creation, administrators, bots and push endpoints are unsupported.

The native Rust AWS build supports Route 53 REST/XML 2013-04-01 for public zones in local SQLite. Use CreateHostedZone, GetHostedZone, ListHostedZones, DeleteHostedZone, ChangeResourceRecordSets, ListResourceRecordSets, GetChange and TestDNSAnswer. Each value has its own ResourceRecord. Batches accept up to 100 changes. TestDNSAnswer reads saved records only. Private zones, external DNS, delegation, signed SDK sessions and CloudFormation integration are unsupported.

The native Rust AWS catalog stores Kinesis Video Streams metadata in SQLite. It supports CreateStream, DescribeStream, ListStreams, UpdateStream, UpdateDataRetention and DeleteStream. The creation timestamp in the ARN distinguishes streams that reuse a name. Use the current version for updates. Retention is a setting from 0 to 87,600 hours. CreateSignalingChannel, DescribeSignalingChannel, ListSignalingChannels, UpdateSignalingChannel and DeleteSignalingChannel manage SINGLE_MASTER settings. Both resource types support TagResource, UntagResource and ListTagsForResource, with a limit of 50 resources of each type per Region. GetDataEndpoint, media transfer, fragment storage and signaling connections are unavailable in Rust.

The native Rust build with AWS enabled accepts DynamoDB requests at `POST /` using AWS JSON 1.0 and `X-Amz-Target: DynamoDB_20120810.<operation>`. The authenticated capabilities response lists seven operations under `services.dynamodb`: `CreateTable`, `ListTables`, `DescribeTable`, `DeleteTable`, `PutItem`, `GetItem`, `DeleteItem`. Tables have a partition key and an optional sort key. Secondary indexes are unsupported. Conditions support only `attribute_exists` and `attribute_not_exists` on the partition key. Local limits are 100 tables, 10,000 items per table and 400 KiB per item.

The native Rust AWS catalog stores Deadline Cloud render settings in SQLite. Create, get, list, update and delete farms, queues, fleets, storage profiles, limits and budgets. TagResource, UntagResource and ListTagsForResource apply to farms, queues and fleets only. Queue and fleet role references require the existing iam:PassRole check. These 33 operations manage settings only.

The Rust catalog also stores Deadline job metadata in SQLite. Use `CreateJob`, `GetJob`, `ListJobs`, `UpdateJob` and the get, list and update operations for steps and tasks. Jobs expire after 120 days and are deleted with their queue.

- Submit a JSON `jobtemplate-2023-09` document of at most 64 KiB. A job can define up to 50 `STRING` parameters. Each value or default must contain 1–1,024 Unicode scalar values and exclude NUL and braces. Use `{{Param.Shot}}` in a job name to substitute the value of `Shot`. The resolved name must still meet the name limits below.
- Declare 1–200 steps in dependency order. Each step may depend only on earlier steps. A step creates one task by default or one per integer in a single inclusive, ascending `INT` range such as `1-3` with nonnegative endpoints. A job can have at most 10,000 tasks.
- Update priority and task states locally. Independent tasks start `READY` and retain an explicit `PENDING` task update. Dependent tasks start `PENDING` and become `READY` when all prerequisites succeed. You can suspend, cancel, requeue or mark tasks failed or succeeded. You can archive a job in the `FAILED`, `CANCELED`, `SUCCEEDED`, `SUSPENDED` or `NOT_COMPATIBLE` state. Further updates return `ConflictException` with reason `STATUS_CONFLICT`.
- Rust returns only one page of jobs, steps or tasks. If the results exceed `maxResults` or 100 items, the request is unsupported. The Go simulator also accepts YAML, forward dependencies and paginated lists. These features are unavailable in Rust, as are other template versions, attachments and copying another job. Rust checks that `onRun.command` is nonblank and never stores or executes it. Neither simulator provisions workers or renders jobs.

Deadline job names allow 1–128 Unicode scalar values and step names allow 1–64. Static names accept ASCII letters, digits, spaces, periods, underscores and hyphens, Han, hiragana and katakana letters, the long vowel mark ー and the punctuation `・、。（）「」『』【】［］`. For example, a job named 月次・集計 can contain a step named 集計（東京）. Control characters and other symbols remain unsupported.

The Rust catalog stores local AppStream stack and fleet metadata. Use `CreateStack`, `DescribeStacks` and `UpdateStack` to manage the record. Stack creation and `TagResource` check nested text and tag keys before writing. `DeleteStack` removes an unassigned stack. `DeleteFleet` removes a stored, stopped Elastic fleet with zero capacity. Both refuse fleet–stack links with `ResourceInUseException`. Stacks with user assignments and other fleet configurations remain unsupported for deletion (HTTP 501). On a stored, stopped Elastic fleet with zero capacity, `UpdateFleet` can change `DisplayName` and `Description`. Mixing in other updates returns HTTP 501 without saving any changes. `CreateFleet` remains unsupported. No streaming session starts.

For Rekognition, `CreateProject` stores project metadata. As in Go, specifying `AutoUpdate` requires `Feature=CONTENT_MODERATION`, even when disabling updates. Creating the record does not train a model or process images.

In the Rust catalog, use WorkSpaces Secure Browser (`workspaces-web`) to create, get, list and update local portal records. Use a full portal ARN to get or update a record. The simulator does not open a browser session. Portal authentication settings, customer-managed encryption and portal deletion are outside this subset.

In AWS Telco Network Builder (`tnb`), create, get and list empty function and network packages. A new record stays in the `CREATED` onboarding state. Creation stores metadata only. It does not upload package contents or start a network instance.

The Rust CodeCommit catalog supports repository metadata. Create, get, list and delete repositories, update their descriptions, and add, list or remove tags. `CreateRepository` rejects names ending in the literal suffix `.git`. The Go simulator's file, commit and branch operations are outside this Rust subset.

The native Rust build with AWS enabled supports SimpleDB Query/XML 2009-04-15 in `us-east-1`. The authenticated capabilities response lists the eight operations under `services.simpledb`. You can create, list and delete domains, read domain metadata, read, write or delete attributes and run Select queries.

The native Rust build with AWS enabled supports eight Elastic Load Balancing v2 (ELBv2) Query/XML operations. Send a form-encoded `POST /` with `X-Simulator-Service: elasticloadbalancing` and `Version=2015-12-01`.

- Manage target groups with `CreateTargetGroup`, `DescribeTargetGroups`, `ModifyTargetGroup` and `DeleteTargetGroup`. New groups require `TargetType=lambda`.
- Manage tags with `AddTags`, `RemoveTags` and `DescribeTags`.
- List saved load balancers with `DescribeLoadBalancers`.

This API stores regional configuration in SQLite. It does not register targets, invoke Lambda functions, forward traffic or run active health checks. Signed SDK sessions are unsupported.

The Rust AWS catalog stores MediaPackage VOD metadata in SQLite. Create, describe, list and delete packaging groups and unencrypted packaging configurations. Use TagResource, UntagResource and ListTagsForResource on either resource. Each Region allows ten groups and each group allows ten configurations. Delete the configurations before deleting their group. Authorization settings, UpdatePackagingGroup, assets, log configuration, media processing and delivery are unavailable.

The native Rust catalog stores Amazon Forecast dataset definitions and group membership in SQLite. Create, describe, list and delete datasets and dataset groups. UpdateDatasetGroup replaces group membership with up to three datasets in the same Region and domain, one per type. TagResource and UntagResource apply to datasets and groups. ListTagsForResource also reads tags on existing dataset import jobs, predictors and forecasts.

For these three existing record types the native Rust catalog supports Describe and List operations, including regional filtering and pagination. They read stored metadata only. Creating and deleting import jobs, predictors and forecasts, importing data, encryption, training and inference are unavailable.

The native Rust AWS catalog stores Amazon Fraud Detector entity types, labels, outcomes, EVENT variables and list metadata by Region. Put operations on the first three resources retain omitted descriptions and merge tags. Create, update, list and delete variables and list metadata. TagResource, UntagResource and ListTagsForResource manage resource tags. PutEventType, GetEventTypes and DeleteEventType store, list and delete event type definitions with ingestion disabled and no EventBridge forwarding. Updates retain existing variable and label references. GetDetectors lists existing records only. List elements, event ingestion, detector configuration, rules, model operations and predictions are unavailable.

For an in-memory browser build with SSM, run `cargo build --locked --release --target wasm32-unknown-unknown -p tenka-sim-browser --features aws-ssm` from `rust/`. Check `GET /_simulator/v1/capabilities` after authentication for supported operations. This profile lists only SSM. Parameters support String and StringList. For large documents, reserve one request frame with `tenka_reserve` (up to 17 MiB including headers), call `tenka_send` once and copy the bytes from `tenka_reply` before the next request. Refresh the memory view after growth.

To choose a browser profile and its deferred assets, read `metadata.tenka.browser` from [Cargo metadata](rust/crates/browser/worker/README.md#selecting-a-browser-build).

For browser Lambda, build the same package with `--features aws-lambda`. Instantiate [Simulator](rust/crates/browser/worker/README.md) inside a dedicated worker. Python loads on the first invocation. The function uses its saved execution role for each local SSM call. While Python runs synchronously, new worker messages wait until control returns. The runtime checks the invocation deadline internally.

For a local REST stack, build with `--features aws-cloudformation`. This profile includes the Lambda profile and API Gateway. Check `services.cloudformation.resourceTypes` for the supported resource types. Send the template, requests to the deployed stage and the deletion request through the same worker.

With Python enabled, the native Rust build runs Lambda functions from ZIP files up to 256 KiB. Use synchronous invocation or a buffered function URL. Calls to supported S3 and SSM operations use the saved execution role in the function’s region. CloudFormation can create an `AWS::Lambda::Function`.

The native Rust build with Python also supports API Gateway REST APIs. Deploy the API to a stage to invoke its Lambda proxy. Changes to a route take effect after a new deployment.

The Rust CloudFormation Query API supports `ValidateTemplate`, `CreateStack`, `DescribeStacks`, `DescribeStackEvents`, `GetTemplate` and `DeleteStack`. Send inline JSON or YAML in `TemplateBody`. This build cannot resolve `TemplateURL`. Stacks can own `AWS::S3::Bucket`, `AWS::SSM::Parameter`, `AWS::IAM::Role`, `AWS::IAM::InstanceProfile`, `AWS::IAM::ManagedPolicy` and `AWS::Logs::LogGroup` resources. With `--battle-runtime-config` they can also own one `AWS::EC2::Instance` and its network: the instance boots as a virtual machine and runs its user data, and Run Command, the terminal of the console and the capability API of an event reach it. Its [open web ports](docs/start.md#the-instance-and-its-public-ports) answer, also through an [Application Load Balancer](docs/elb.md#instance-targets) of the stack. PostgreSQL for a [DB instance of the stack](docs/aws-rds.md#a-database-in-a-cloudformation-stack) runs in the same machine. [CloudShell](docs/cloudshell.md) and [`aws ssm start-session`](docs/ssm-terminal.md#with-the-aws-cli) open a shell on it. Roles can store [custom inventory](docs/ssm-custom-inventory.md) for it. Acknowledge IAM resources with `CAPABILITY_IAM` or `CAPABILITY_NAMED_IAM`. Explicit IAM names require `CAPABILITY_NAMED_IAM`. A participant token alone cannot read stack descriptions, events or templates. Verified SDK requests still require the corresponding identity policy permissions. The Query parser accepts up to 1 MiB. Requests signed with reserved local SDK credentials pass through a 256 KiB authentication limit first. The native CLI also invokes local Lambda functions for `AWS::CloudFormation::CustomResource` and `Custom::*` create and delete events. It resumes unfinished stacks on restart.

With Python enabled, the native Rust build also supports these CloudFormation resources on stack creation and deletion. It does not support `UpdateStack`.

- For `AWS::ApiGateway::RestApi`, explicitly set `EndpointConfiguration.Types` to `["REGIONAL"]`. Use `AWS::ApiGateway::Resource` and `AWS::ApiGateway::Method` for routes. Methods require `AuthorizationType: NONE`, no API key and a Lambda `AWS_PROXY` integration with `IntegrationHttpMethod: POST`. Create an `AWS::ApiGateway::Deployment` after its methods and point an `AWS::ApiGateway::Stage` at that deployment.
- Use `AWS::Lambda::Function` with inline Python 3.12 source. For API Gateway, grant `lambda:InvokeFunction` with `AWS::Lambda::Permission` and a scoped local `SourceArn`. An `AWS::Lambda::Url` targets an unqualified local function and supports only `AuthType: NONE` and buffered responses. Public access requires both a URL invocation grant and a function invocation grant restricted to that URL.

The native Rust SNS endpoint accepts Query/XML 2010-03-31 requests up to 1 MiB at `POST /`. Select SNS with `X-Simulator-Service: sns` or the local SDK signing scope. See `services.sns` in the authenticated capabilities response for the 11 topic, subscription and publish operations. Publication to local Standard SQS queues requires `sqs:SendMessage` on every destination. Delivery is atomic. The simulator records HTTP and HTTPS subscriptions without contacting the endpoints. FIFO publication is unsupported.

The native Rust build with AWS enabled supports Standard SQS queues through AWS JSON 1.0. Send `POST /` with `X-Amz-Target: AmazonSQS.<operation>`. The authenticated capabilities endpoint lists ten operations under `services.sqs`: `CreateQueue`, `ListQueues`, `GetQueueUrl`, `DeleteQueue`, `SendMessage`, `ReceiveMessage`, `DeleteMessage`, `DeleteMessageBatch`, `ChangeMessageVisibility`, `GetQueueAttributes`. Local limits are 1,000 queues, 320 KiB per request, 256 KiB per message and 10 entries per batch deletion. FIFO queues and the Query protocol are unsupported.

The Rust CloudWatch Logs endpoint accepts AWS JSON 1.1 requests with the `Logs_20140328.` target prefix. You can create, describe and delete log groups and streams, put and get log events, and set or remove group retention policies.

Report bugs and request features in Issues. Pull requests from outside the project are
not accepted: see [contributing](docs/CONTRIBUTING.md).

- [Working contract](AGENTS.md), [architecture](docs/design/0001-go-standalone.md),
  [parallel development](docs/contributing/parallel-development.md), [status](docs/development-status.md).
- [CI and required checks](docs/ci.md), [formal validation](formal/README.md),
  [current CI runs](https://github.com/susumutomita/TenkaCloudSimulator/actions/workflows/ci.yml).
  Results apply only to their tested revision; bounded models are not implementation proofs.
- Rebuild guides: [console](tools/console/README.md), [Scalar](tools/scalar/README.md),
  [Python/WASI](tools/python/README.md). Their development tools are not runtime dependencies.

## What the Rust program can do so far

With the full AWS catalog, sign in and read `services.catalog` in `GET /_simulator/v1/capabilities`. Its service list covers the same models as `GET /_simulator/v1/catalog/aws`. A service with zero operations is listed for reference only. Check `enabledOperations` for the operations you can call.

The Rust AWS catalog stores local metadata for these operations.

- Nova Act stores workflow definitions by name and description. You can create, read, list and delete an unused definition. Exports, workflow runs, sessions and acts are unsupported.
- WorkSpaces Web stores portal display names and labels. `TagResource` accepts portal ARNs only. `DeletePortal` returns HTTP 501 if the portal has associated settings. Portals stay incomplete and provide no browser sessions.
- WorkSpaces records image references and custom bundle definitions. `ImportWorkspaceImage` saves an identifier and metadata only. The record becomes available after two seconds on the simulator clock. You can list and delete unused images and bundles. Deleting a bundle linked to a WorkSpace returns HTTP 501. No image bytes are copied and no desktop is provisioned.
- Compute Optimizer saves an Active or Inactive flag per Region. Repeating the current status preserves its timestamp. Member enrollment and instance recommendations are unsupported.
- Lex V2 Models lists numbered versions of a saved bot and deletes unused versions. A version referenced by an alias returns HTTP 412 on deletion. Skipping the reference check returns HTTP 501. These operations require existing records and do not build or run bots.
- AWS Cloud Map supports creating, reading, listing, updating descriptions and deleting local HTTP namespaces. Namespace operation records and retry receipts last 24 hours. Apply tags separately after creation. GetService reads a saved HTTP service by ID or ARN. Service writes and listing, DNS and instance operations remain unsupported.
- Application Auto Scaling reads saved DynamoDB targets, tracking policies and scheduled action definitions in the current Region. Results must fit one page (at most 50 matches). Requests with a continuation token or more matches than the page size return HTTP 501. These reads do not create roles, run schedules or change capacity.
- IoT SiteWise supports creating, describing, listing and deleting local asset models and assets without properties. Models and assets become active after two seconds. You can associate, disassociate and list related assets through the model hierarchy. Tags on creation, property definitions and property value operations remain unsupported. Deleting an asset with stored property values returns HTTP 501.
- Fraud Detector stores detectors and model definitions for an existing event type. Draft versions reference existing local rule versions. The simulator does not evaluate rules, activate models or run predictions through these operations.
- Backup reads local vaults without recovery points, plans and saved versions. Only local vaults and plans support these tag operations. Vault reads requiring recovery point accounting and lists requiring a signed continuation token return HTTP 501.
- Amazon Location accepts create and update requests for place indexes, route calculators, trackers and geofence collections. DescribeGeofenceCollection counts rows belonging to that collection. Tracker and collection writes that specify KMS or EventBridge options return HTTP 501. These records do not start tracking, search for places or calculate routes.
- DataZone supports creating and updating project records in an existing domain. Deletion checks for asset types, assets and subscription requests that still reference the project.
- MediaLive reads saved channels by ID or as a list. Image Builder lists saved recipes, pipelines and infrastructure configurations. CodeGuru Reviewer lists saved repository associations. These reads do not start channels, builds or code reviews.
- Location stores synthetic circle definitions in a local collection. Put, batch put, get, list and batch delete operate on those records only. Polygon and MultiPolygon writes return 501. Geobuf is rejected as invalid input. No device positions are evaluated.
- Device Farm supports creating, reading, listing, editing and deleting device pool definitions within a local project. No devices are allocated.
- AWS Application Migration Service (MGN) stores up to 50 applications and 50 waves per Region. Teams can create and delete these definitions and associate applications with a wave or remove them from it. Applications with source server references and waves with applications cannot be deleted. These operations do not import data or start migrations.
- AppConfig derives environment state from saved timestamps for detail and list responses. An active record blocks deletion of the associated environment or deployment strategy. These operations never start deployments.
- AppConfig also creates local configuration profiles with `LocationUri=hosted` and an omitted type or `AWS.Freeform`. You can rename the profile, edit its description and delete it. A deployment in progress in the same application blocks deletion with 409. Deletion of profiles with stored versions returns 501 to preserve those versions. External sources, validators and key or role settings remain unsupported for these writes.
- Ground Station supports tags on saved local tracking configurations and mission profiles.
- AppFabric can create one app bundle per Region without a customer-managed key. Deletion fails if the bundle has dependent records. No applications are connected and no audit records are read or delivered.
- Connect Health supports reading and tagging saved synthetic domains and reading or listing their stored subscription metadata.
- GameLift stores terminal aliases, queues without destinations and JSON matchmaking rule sets. The rules are saved without evaluation. No fleet, placement, notification or game session starts.
- GameLift Streams accepts description edits for saved applications without log configuration. It reads saved stream groups by ID or as a paginated list. The status changes to EXPIRED at the stored expiration time without modifying the record. Tags are supported for both applications and groups. Device Farm supports project tags. MediaTailor accepts tags for stored resources and rejects reserved `aws:` keys regardless of case.
- MediaTailor can store a single prefetch schedule with retrieval and consumption times under a saved playback configuration. No fetch runs. A child schedule blocks deletion of its parent with HTTP 409. A playback session reference keeps deletion unsupported (HTTP 501).
- DataZone supports editing the name and description of a stored domain. Other domain configuration changes remain unsupported.
- ACM stores regional certificate expiry notification preferences through `GetAccountConfiguration` and `PutAccountConfiguration`. These calls send no notifications.
- Entity Resolution supports creating, revising and deleting schema mappings. Lex supports creating, describing, listing and editing locales for a stored DRAFT bot. Neither operation group runs a matching job or builds a bot.
- FSx supports renaming a stored snapshot and deleting local backup and file cache records. Storage Gateway can delete an empty custom tape pool.
- CloudSearch stores domain definitions for create, describe and delete. Discovery can remove imported records, Scheduler can delete a stored schedule and Kinesis Data Analytics can version a saved Flink runtime setting. These changes start no jobs.
- Savings Plans supports adding, listing and removing tags on existing local plans. The plan state stays unchanged.

The Rust AWS catalog has a narrower saved-metadata subset of the following five services than the Go workflows described above. The addition covers 32 catalog operation registrations, not full service parity:

- **Macie:** allow-list settings, finding-filter settings and their associated catalog records. Ordinary allow-list storage, retrieval, listing and deletion were compared using synthetic data. Creating a custom data identifier is still unavailable; the related read/list/delete sequence is not yet shown equivalent. Finding-filter operations and classification-job reads were not compared in this batch. Classification execution, scanning S3 objects and processing findings are not part of this subset.
- **Resource Explorer:** index and view metadata (including the default-view association), retrieval, listing and cleanup. The list of supported resource types is not yet available, and resource discovery across stores, Search and ListResources were not compared in this batch.
- **Security Incident Response:** membership settings and self-managed case records, including their saved status and close/cancel lifecycle. The comparison used synthetic self-managed records without adding or changing watcher recipients. AWS responders, sending notifications, attachments and incident automation are outside this subset.
- **Amazon Connect:** saved instance, hours-of-operation, queue, quick-connect and agent-status settings, with scoped reads, updates, lists and cleanup. The three tag operations are not yet available. Contact-flow or task-contact execution, real calls, chat and routing are outside this subset.
- **CodeArtifact:** domain and repository metadata, descriptions, listing, tags and cleanup. Publishing, retrieving or processing package content, package-manager endpoints, authorization tokens, upstream or external repositories are outside this subset.

The ordinary local Go/Rust comparison was limited to these synthetic metadata scenarios, including restart and cleanup; it did not establish parity for unmeasured operations. Check the Rust program's own capability list for registered operations.

The Rust CLI also supports local KMS symmetric keys, aliases, grants, encryption contexts and scheduled deletion. Use dummy data only. The simulator stores local key material in its state database.

RDS supports instance and cluster configuration, snapshots, parameter groups and events through the Query API. Add `--rds-private-postgres-topology` on authenticated loopback to validate explicitly private standalone PostgreSQL placements against native EC2 metadata. This option does not start PostgreSQL. The Aurora SQL Data API is still pending.

The Rust CLI can create and delete an `AWS::RDS::DBSubnetGroup` through CloudFormation. Declare its VPC and subnets in the same stack and use at least two Availability Zones. A stack DB instance needs an EC2 instance in the same stack, whose virtual machine runs PostgreSQL 15: see [a database in a CloudFormation stack](docs/aws-rds.md#a-database-in-a-cloudformation-stack).

To print a stack’s decoded EC2 user data offline, run `cargo run --locked -p tenkacloud-simulator --example stack-user-data -- STACK TEMPLATE [Parameter=Value ...]` in `rust/`. It resolves public AMI parameters locally and writes the script bytes to standard output without executing them.

On authenticated loopback, once a DocumentDB cluster and its instance are available, connect a MongoDB client to the cluster endpoint over TLS. Verify the certificate with the local CA and sign in with a simulator access key ID and secret. The identity needs `rds:ModifyDBCluster` on that cluster. Set `retryWrites=false` for versions before 8.0.2.

In authenticated loopback mode, the Rust CLI serves the local port list at `GET /_simulator/v1/local-ports` and the public CA certificate at `GET /_simulator/v1/local-ports/ca.pem`. ElastiCache clusters and replication groups running Redis or Valkey and MemoryDB clusters accept Redis clients on the listed ports. Use the simulator token as the password for ElastiCache and open-access MemoryDB clusters. For a custom MemoryDB ACL, use the IAM user and its signed connect token. For TLS, trust the local CA for this connection.

With Git on the operator’s PATH, `--code-connection demo=https://example.invalid` marks a GitHub connection named `demo` as available on creation or restart. This step does not fetch a repository.

## License and thanks to Kumo

This project is [MIT licensed](LICENSE). Bundled components' original notices are
available at `/_simulator/licenses/` and must be preserved on redistribution.

Thank you to [Kumo](https://github.com/sivchari/kumo)'s maintainers and contributors.
Its MIT-licensed work informed service registration, routing and SDK endpoints;
Kumo is not a runtime backend. Earlier adapted portions are recorded for
[IAM](third_party/kumo-iam.json), [API Gateway](third_party/kumo-apigateway.json),
[CloudWatch Logs](third_party/kumo-cloudwatch-logs.json) and [KMS](third_party/kumo-kms.json).
The identified runtime portions were independently reimplemented against public
AWS contracts. We retain the [original MIT notice](third_party/KUMO-LICENSE.txt)
and [reviewed replacement scope](third_party/independent-native-source.json).
These records are not a clean-room or legal certification.

The local SimpleDB Query reference also offers explicit PutAttributes and
DeleteDomain practice examples. Put replaces one named attribute; whole-domain
cleanup must target only a disposable domain owned by the caller.

AWS Cloud Map supports regional HTTP namespaces, services, instance registration, native discovery with attribute and health filters, and deregistration. The service detail shows the instances returned by the same discovery API. See [Cloud Map HTTP discovery](docs/cloud-map.md).

The normal browser console is built into the standalone binary. An opt-in [embedding build](tools/console/README.md#optional-browser-embedding-build) is also available for hosts that provide their own scoped authenticated transport.

The operator's console [lists the resources](docs/aws-service-routing.md#see-delegated-resources-in-the-console) that the AWS Emulator stores for delegated services. A list of stacks waits up to 25 seconds while another request uses stacks that the emulator shares with Tenka, and then answers with HTTP 503. So does the list of user pools while a sign-in has changed a pool. The console follows the events of a stack during its deployment. If only the CodeBuild projects are delegated, it also follows the phases and the log of each build that Tenka runs for them.

[Isolated browser endpoints](docs/aws-service-routing.md#isolated-browser-endpoints) support local service discovery, hosted sign-in navigation, and public-client PKCE code exchange in a disposable test profile. Inventoried REST and HTTP APIs can receive authenticated GET and DELETE requests, and POST, PUT and PATCH requests with JSON or without a body, from the originating viewer. The delegated services verify the code and enforce resource permissions. Tenka can also [accept SAML sign-ins](docs/aws-service-routing.md#saml-sign-in-for-emulator-pools) for user pools that the AWS Emulator owns.
