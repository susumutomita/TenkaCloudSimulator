# Optional provider for delegated CloudFormation

This builds a separate AWS Emulator process for an isolated test environment.
It does not change the default simulator binary or install a Docker image on
startup. The stock AWS Emulator image does not include these extensions.

A CloudFormation stack and the resources it creates have one owner. Internal
calls never traverse the SDK router. The build uses the CC0-1.0 source of
[aws/aws-emulator](https://github.com/aws/aws-emulator/tree/bd45c90f7aaec118ad3a9e0261669980a0a3e365)
and applies scoped changes to a fresh export. The router still validates and
forwards the original signed request. No rewriting of signed templates, side
table of stack results or additional operator credentials is required.

* The IAM catalog includes the [published v1 document](https://docs.aws.amazon.com/aws-managed-policy/latest/reference/CloudWatchLambdaInsightsExecutionRolePolicy.html)
  for CloudWatchLambdaInsightsExecutionRolePolicy. Policy identity is synthetic.
  Other unrecognized policies stay unavailable.
* For a [user pool](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cognito-userpool.html)
  declaring only SOFTWARE_TOKEN_MFA with ON or OPTIONAL, CloudFormation sets
  the factor and mode together through [SetUserPoolMfaConfig](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_SetUserPoolMfaConfig.html).
  It reads the result before returning the pool ID. It attempts to delete a
  new pool if this fails. Updates can preserve the existing software factor.
  This does not implement enrollment or change direct SMS requirements.
* The operator can embed a trusted, versioned public Lambda layer archive
  for function creation. No downloads, default layer, version substitution
  or change to the account's own list of layers. The operator is responsible
  for provenance, licensing and runtime compatibility.

* CloudFormation records a dispatched custom resource request before
  invocation. An early, verified response can be delivered to its pending
  barrier once. The existing signature and request checks still apply.
  Custom resources wait up to 3,600 seconds for a callback by default.
  An explicit [ServiceTimeout](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-customresource.html)
  must be between 1 and 3,600 seconds. The 90-second window for ordinary
  resource stabilisation and Lambda function deadlines are independent.
  Deferred resources start their own 90-second window when claimed for
  creation. Waiting for a predecessor does not consume that window.
  Polling cannot extend a claim or dispatch the same creation twice.
* Node guests use an invocation-scoped store for bundled SDKs and the
  existing guest timer queue for AbortSignal.timeout. Python timers are
  cooperative. A caller may cancel a timer before it runs. This is not
  a wall-clock or parallel scheduling guarantee.
* Scalable targets receive the tag map on registration. Updates reconcile
  managed keys on the target ARN, preserving unrelated tags.

* A scalar CodeBuild phase command emitted by a generator is treated as one
  shell block rather than silently becoming an empty phase. The acceptance
  check asserts both an exported value and a nonzero exit on a later line.
  The existing bounded shell and service-role authorization are unchanged.
  This does not add support for new shell commands or complete provisioning.

## Build outside the source tree

Use Python 3.12+, Git, the pinned upstream checkout, an offline Cargo cache
and a Linux Rust toolchain for the target architecture. Keep the output in a
new private directory. The 33 mounted services are in Cargo.toml.
dependencies.txt lists additional source crates needed by the selected
services, not additional exposed APIs. Other service manifests, embedded Smithy models and library
roots are needed for Cargo workspace discovery.

A layer descriptor is a JSON file next to its ZIP with fields
`arn` (full versioned ARN), `filename` (basename only), and `sha256`
(independently verified lowercase hex). Supply --layer once per archive or
omit the option for no additional layers. Never package credentials.

```sh
python3 -m unittest
python3 prepare.py "$UPSTREAM" "$WORK" --layer "$DESCRIPTOR"
export EMULATOR_TELEMETRY=off CARGO_INCREMENTAL=0 CARGO_PROFILE_DEV_DEBUG=0
export CARGO_TARGET_DIR="$WORK/target"
cargo metadata --offline --format-version 1 --manifest-path "$WORK/provider-plus/Cargo.toml" >/dev/null
python3 verify-lock.py "$WORK"
cargo build --offline --locked -j1 --manifest-path "$WORK/provider-plus/Cargo.toml"
mkdir "$WORK/image"
strip -o "$WORK/image/aws-emulator" "$CARGO_TARGET_DIR/debug/aws-emulator"
docker build --network=none --pull=false --build-arg BASE="$LOCAL_BASE" \
  -f Dockerfile -t "$TAG" "$WORK/image"
```

Size the test container for the live set of services and guest workloads.
A deployment with several Python layer consumers can exceed 2 GiB even
with one asynchronous worker. Check the container memory limit and
`State.OOMKilled` separately from CloudFormation callback deadlines.

Use a matching, already cached Linux base. Publish only to numeric loopback
on an isolated Docker network. Follow the [routing guide](../../docs/aws-service-routing.md)
for the emulator home and SDK profile. Delegate the relevant services to
the same backend. The separate pool-only inline extension retains its original
scope. Use an S3 TemplateURL with delegated CloudFormation for mixed stacks.
No test depends on an external account.

## Exercise the SDK route

From a writable private directory outside both repositories, run the check
with Bash, Python, Docker, AWS CLI, curl and jq. Use a disposable local
image built with the supplied archive. Only use synthetic test data. Set
TEST_NETWORK to an isolated Docker bridge if available.

```sh
bash "$TOOLS/check-stack.sh" "$SIMULATOR" "$TAG" "$DESCRIPTOR"
```

The check starts both processes with fresh state and tests the policy
document and attachment, mandatory and optional TOTP, a dependent client,
Lambda function creation and rollback for an unknown layer. It also checks
that an unknown policy and direct MFA without a factor still fail. A final
callback test waits 95 seconds to distinguish the provider default from
the ordinary resource window and checks short and invalid timeouts. It
does not claim that a particular Lambda runtime can import a specific ZIP.

### Guest layer tools

To exercise Python commands shipped inside a Lambda layer, add
`--guest-compiler /path/to/rustpython-compiler-0.6.0.crate` to prepare.py.
The build verifies the supplied archive against the upstream lock and
applies a parser fix for comments in keyword arguments. It uses that
single local package instead of the registry copy. Other registry
dependencies still have to match the lock.

This profile separates ZIP directory counts from file limits, implements
guest-only Python path lookup, process and HTTP behavior, CloudFront
waiters, and the origin-leg SecureTransport condition for S3. The guest
uses emulated services. It does not execute a host CLI. The sample image
serializes asynchronous Lambda workers and limits retained environments
to one. Parallel execution and independent cloud latencies cannot be
inferred from these tests. Use only a dedicated local development image.

The guest compiler option also raises the host execution ceiling for
interpreted work from 30 to 120 seconds. The declared function timeout,
instruction budget and separate cap on real sleeps are still enforced.
The standard build retains the upstream ceiling.

For user pool identity provider creation and update, the CloudFormation
adapter serializes Boolean IDPInit, IDPSignout and EncryptedResponses
as lowercase strings for the Cognito ProviderDetails map. It preserves
other data and leaves the SDK's string-map validation in place.
