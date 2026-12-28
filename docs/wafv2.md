# Regional WAFv2

The bounded WAFv2 control API and Cloudscape console share native SQLite state.
POST `/` (or the AWS provider alias) with JSON 1.1 and
`X-Amz-Target: AWSWAF_20190729.Operation`. The supported operations are
CreateWebACL, GetWebACL, UpdateWebACL, DeleteWebACL, ListWebACLs,
AssociateWebACL, DisassociateWebACL, GetWebACLForResource,
ListResourcesForWebACL and ListTagsForResource. Use `Scope: REGIONAL` where the
native API requires it. SDKs use dummy TCSIM credentials plus the local access
token, or sign with [native STS credentials](sts-native.md): the operator's, or
those of an assumed role, whose policy then decides each operation.

Rules run by ascending unique priority. Count continues; the first matching
Allow or Block terminates; otherwise the default Allow/Block action applies.
Supported statements are nested AndStatement, ByteMatchStatement and
SqliMatchStatement with LOW sensitivity. Inspected fields are UriPath and Body;
transformations are NONE and URL_DECODE in ascending unique priority. ByteMatch
SearchString is base64 on the wire (bytes in boto3). The body inspection window
is 16 KiB, with explicit CONTINUE/MATCH/NO_MATCH oversize handling. Original
request bytes forwarded to Lambda remain unchanged. SQLi detection uses
libinjection-go 0.3.5, not AWS's detector, and is not a security-equivalence claim.

Only same-region API Gateway REST stages can be associated. Block returns 403
before Lambda permission/trust lookup or execution. Associated ACLs, stages and
APIs cannot be deleted until disassociated. GetWebACLForResource and
DisassociateWebACL read, authorize and use their association in one immediate
transaction, so a reassociation cannot reuse authorization for a different ACL.
Stage association changes additionally require `apigateway:SetWebACL`; reading
an associated ACL additionally requires `wafv2:GetWebACL`.

Create/Get/List return native IDs, ARNs and LockTokens; updates/deletes require
the current token. The process limit is 100 ACLs, with 100 rules per ACL and the
backend's bounded statement depth/capacity. Native JSON rejects unknown,
noncanonical, duplicate and null fields. Tags may be set on create and read but
not mutated. Metric/sampled-request flags are retained as configuration only;
there is no delivery or fabricated telemetry.

CloudFront, managed groups, CAPTCHA/Challenge, rate limits, IP sets, logging,
metrics, sampled requests, general statements/transforms and full original
Challenge lifecycle/scoring remain unsupported.
Unsupported problems stay disabled. See the [console reference and limitations](console-wafv2-reference.md).

## CloudFormation

`AWS::WAFv2::WebACL` provisions the native regional ACL described above.
Its required properties are `Scope: REGIONAL`, `DefaultAction` and
`VisibilityConfig`. The template can supply `Name`, `Description`, `Rules`
and create-time `Tags`. Omit `Name` to generate a stack-scoped name.
A byte match accepts either literal `SearchString` or encoded
`SearchStringBase64`. Both produce the same native rule bytes. Supported
attributes are `Arn`, `Id`, `Capacity` (the simulator's rule cost) and
`LabelNamespace` (the namespace string).

`AWS::WAFv2::WebACLAssociation` takes `WebACLArn` and `ResourceArn`.
For a Web ACL named `Filter` and resources named `Api` and `Stage`, use
`!GetAtt Filter.Arn` and
`!Sub 'arn:aws:apigateway:${AWS::Region}::/restapis/${Api}/stages/${Stage}'`.
The stage must exist in the same region and have no previous association.
Both resource types return `name|id|REGIONAL` through `Ref`.

The caller needs `wafv2:CreateWebACL` on `*` to create an ACL, and
`wafv2:GetWebACL` and `wafv2:DeleteWebACL` on its ARN to delete it. Association
changes require `wafv2:AssociateWebACL` or `wafv2:DisassociateWebACL` on the ACL
ARN and `apigateway:SetWebACL` on the stage ARN. Stack mutations and their
ownership records commit together.

A stack owns its ACL by name and ID, not by version. DeleteStack reads the
present LockToken and removes the ACL also after UpdateWebACL changed its rules.
This follows the published resource schema, in which `Name`, `Id` and `Scope`
identify the ACL and the delete handler calls GetWebACL and DeleteWebACL. An ACL
that somebody deleted and created again under the same name has another ID, and
DeleteStack leaves it. DeleteStack fails while the ACL is associated with a stage
outside the stack, and then removes no native resource. The functions of custom
resources have had their `Delete` by then: such a stack stays in `DELETE_FAILED`,
and the next DeleteStack goes on from there.

Moving or recreating a binding transfers ownership even if the stage eventually
uses the same ACL. DeleteStack refuses to remove that replacement. An operator
can explicitly remove it through the native API and retry stack deletion.
Deleting a pristine stack removes its association before its ACL.

[WebACL properties and return values](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-wafv2-webacl.html) · [WebACLAssociation](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-wafv2-webaclassociation.html)

## Integration verification

The current-main integration preserves its provider catalog, console and login,
API Gateway replacement implementation and required validation gates. A small
WAF-specific REST event projection replaces removed historical proxy structs.
The existing independent-source provenance record's API Gateway digest changes
only for mapping association foreign-key deletion failures to ConflictException;
its replacement-review identity remains the historical replacement evidence,
not a new independent review of this integration.

The dependency declaration is model-scoped. The existing immutable module parser
still permits only require ordering/indirect-annotation metadata with identical
dependencies, directives and go.sum, even for a model-scoped go.mod. Added or
changed dependencies remain subject to model binding; unchanged-byte, file-mode
and Git-flag tamper checks remain required.

The authorization regression fails on the original PR code: an ACL can be
replaced after authorization and then returned or disassociated without that
new ACL's permission. It passes with the single-transaction repair. The finite
WAFAssociationAuthorization model represents that lock boundary with two ACLs
and a competing writer; its controls remove the lock, ACL check or stage check.
These abstractions do not prove the concrete Go/SQL/IAM implementation.

Independent review found a WAF unmount path that could leave the parent console
locked in its saving state after browser history navigation. Cleanup now releases
that flag immediately; a delayed old completion cannot clear a new view's save.
The shipped lifecycle functions are exercised by a deterministic regression test
that fails before this fix. This is not a browser-history acceptance claim.

Focused WAF aws/server tests pass both normally and with race instrumentation.
Both WAF models and all ten sensitivity controls pass. Console rebuilding and
asset/license checks pass. An optional existing Secrets Manager locale source
test fails on its unchanged current-main source; it is not changed or suppressed.
Cloud Chromium cannot start because the executor denies its Unix socket. Real
WAF browser acceptance therefore still requires the exact-head hosted job.

Exact integrated-source full quality, E2E, model and hosted checks remain required.
Historical PR #50 CI is not evidence for this new tree. No release, deployment,
real AWS operation or expansion of playable challenges is included.
