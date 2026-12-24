# Amazon Managed Grafana

The simulator stores Amazon Managed Grafana workspaces, their configuration string, their Grafana version and the roles of IAM Identity Center users and groups in the team's SQLite database. It does not run Grafana: no workspace URL, dashboard or data source object exists. One path of its own, described under [Metrics panel](#metrics-panel), draws a chart from the samples the local Amazon Managed Service for Prometheus stores. This page records what the pinned official model (botocore 1.41.6, API version 2020-08-18), the API reference and the user guide fix, and what the simulator decides for itself.

## Scope of issue #201

The issue asks for "workspaces, permissions and data source configuration; bounded lifecycle and one actual local data visualization path".

| Part | Status |
| --- | --- |
| Workspaces, bounded lifecycle | Served: create, read, list, update, delete, tags, the version list and an upgrade. A workspace is `ACTIVE` at once and is returned once with `DELETING` when it is deleted. |
| Permissions | Served: `UpdatePermissions` and `ListPermissions`. |
| Data source configuration | Served as stored configuration: `workspaceDataSources` and `workspaceNotificationDestinations` of `CreateWorkspace` and `UpdateWorkspace`, and the configuration string of `DescribeWorkspaceConfiguration` and `UpdateWorkspaceConfiguration`. The model documents `workspaceDataSources` as a list AWS uses to create IAM roles for service-managed workspaces; the simulator creates no role. Data sources inside a workspace are objects of the Grafana HTTP API, which is not served; the metrics panel names the Prometheus workspace in its request instead. |
| One actual local data visualization path | Served for one data source: a [metrics panel](#metrics-panel) in the console over stored Prometheus samples. It is this simulator's own path and drawing. Dashboards, saved panels, the other data sources, alerting and the Grafana HTTP API of a workspace URL are not served, and `endpoint` is never returned. |

## Operations

The REST JSON service signs as `grafana`; its IAM prefix is `grafana` and a workspace ARN is `arn:aws:grafana:<region>:<account>:/workspaces/<id>`.

| Operation | Status | Notes |
| --- | --- | --- |
| [CreateWorkspace](https://docs.aws.amazon.com/grafana/latest/APIReference/API_CreateWorkspace.html), DescribeWorkspace, ListWorkspaces, UpdateWorkspace, DeleteWorkspace | Served | HTTP 202 for create, update and delete, as the model states. A workspace is found by its ID only. |
| [ListPermissions](https://docs.aws.amazon.com/grafana/latest/APIReference/API_ListPermissions.html), [UpdatePermissions](https://docs.aws.amazon.com/grafana/latest/APIReference/API_UpdatePermissions.html) | Served | Rules below. |
| DescribeWorkspaceConfiguration, [UpdateWorkspaceConfiguration](https://docs.aws.amazon.com/grafana/latest/APIReference/API_UpdateWorkspaceConfiguration.html) | Served | The update answers HTTP 202 with an empty JSON object. |
| [ListVersions](https://docs.aws.amazon.com/grafana/latest/APIReference/API_ListVersions.html) | Served | Rules below. |
| TagResource, UntagResource, ListTagsForResource | Served | 0 to 50 tags (model). |
| DescribeWorkspaceAuthentication, UpdateWorkspaceAuthentication | HTTP 501 `UnknownOperationException` | SAML and IAM Identity Center sign-in need a Grafana server. `CreateWorkspace` stores `authenticationProviders`, and `samlConfigurationStatus` stays `NOT_CONFIGURED`. |
| AssociateLicense, DisassociateLicense | HTTP 501 `UnknownOperationException` | No license exists. |
| CreateWorkspaceApiKey, DeleteWorkspaceApiKey, CreateWorkspaceServiceAccount, DeleteWorkspaceServiceAccount, ListWorkspaceServiceAccounts, CreateWorkspaceServiceAccountToken, DeleteWorkspaceServiceAccountToken, ListWorkspaceServiceAccountTokens | HTTP 501 `UnknownOperationException` | Keys and tokens are secrets only a Grafana server accepts; none is generated, stored or returned. |

Errors use the status codes of the API reference "Errors" sections: `ValidationException` 400, `AccessDeniedException` 403, `ResourceNotFoundException` 404, `ConflictException` 409, `ServiceQuotaExceededException` 402 (the status in the pinned model). A refused call changes nothing.

## Metrics panel

`GET /_grafana/panel` evaluates one PromQL query over a time range and answers the points of each series. It is a control of this simulator, not an AWS operation and not part of the Grafana HTTP API. Send it with `X-Simulator-Service: grafana` (or dummy SigV4 credentials for `grafana`) and the simulator's access token; the Region of the request is the Region of both workspaces.

```sh
curl --get -H "X-Simulator-Token: $TOKEN" -H 'X-Simulator-Service: grafana' -H 'X-Simulator-Region: us-east-1' \
  http://127.0.0.1:$PORT/_grafana/panel -d workspaceId=g-0123456789 -d userId=1a2b3c4d5e-11112222-3333-4444-5555-666677778888 \
  -d prometheusWorkspaceId=ws-... --data-urlencode 'query=sum(up)' -d start=2026-12-23T11:00:00Z -d end=2026-12-23T12:00:00Z -d step=30
```

All seven parameters are required, each once. The answer names the user's role, the data source and the query, and lists `series` with `labels` and `points` of `[Unix seconds, "value"]`. Every point is what the [instant query](aws-managed-prometheus.md#queries) of the Prometheus workspace answers at that time, with the same PromQL subset and 5-minute lookback; a step without a sample has no point. The panel is not stored. As every query of the Prometheus workspace, it first has the [due rules](aws-managed-prometheus.md#rules-and-alerts) evaluated, so it also shows what recording rules made.

| Check, in order | Refusal |
| --- | --- |
| The caller's IAM policy allows `grafana:DescribeWorkspace` and `grafana:ListPermissions` on the workspace and `aps:QueryMetrics` on the Prometheus workspace | 403 `AccessDeniedException` |
| The Grafana workspace exists | 404 `ResourceNotFoundException` |
| The user has a role in the workspace. Any role is enough: "a user with the Viewer role can issue any possible query to a data source" ([Using permissions](https://docs.aws.amazon.com/grafana/latest/userguide/Grafana-permissions.html)) | 403 `AccessDeniedException` |
| `workspaceDataSources` lists `PROMETHEUS` | 400 `ValidationException` |
| `workspaceRoleArn` is an existing local IAM role that trusts `grafana.amazonaws.com` and allows `aps:QueryMetrics` on the Prometheus workspace ([Permissions and policies for AWS data sources](https://docs.aws.amazon.com/grafana/latest/userguide/AMG-manage-permissions.html)) | 403 `AccessDeniedException` |
| The Prometheus workspace exists | 404 `ResourceNotFoundException` |

Simulator rules and limits:

- The request names the user, because no identity store or sign-in exists here. Naming proves nothing, so the caller's own policy must allow everything the answer discloses. AWS asks only the signed-in user's Grafana role and the workspace role.
- Only a role given to the user itself (`SSO_USER`) counts. A role held through a group is not known, since no group membership is stored.
- A trust policy statement with a condition, such as `aws:SourceAccount`, is not evaluated and does not count as trust.
- At most 300 points per series and 8 series; more is refused, not cut. So is a query whose evaluation would take too much work: the bound grows with the points, the operators and the series the query selects with their labels, and is about three seconds of one core. Finding those series comes first, once for the whole panel, under the [limits of a query](aws-managed-prometheus.md#queries) in the Prometheus workspace: at most 5 seconds. A query that selects no series, such as `1`, is refused because it shows no stored data.
- `PROMETHEUS` is the only data source that can be queried. A workspace may list the others; nothing reads them, including `CLOUDWATCH`.

In the console, the **Metrics panel** of a workspace sends this request for the last 15 minutes, hour, 6 hours or 24 hours and draws the points as a line chart, with the newest value of each series in a table. The line joins neighbouring points, also across steps without a sample and across values that cannot be drawn (`NaN`, `+Inf` and `-Inf`); the table shows such a value when it is the newest.

## IAM

Actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/grafana/grafana.json), read on 2026-12-10.

| Operation | Evaluated |
| --- | --- |
| CreateWorkspace | `grafana:CreateWorkspace` on `*` (the reference lists no resource type), `iam:PassRole` on `workspaceRoleArn`, and `grafana:TagResource` on the new workspace when the request carries tags |
| UpdateWorkspace | `grafana:UpdateWorkspace` on the workspace, and `iam:PassRole` on a `workspaceRoleArn` the request supplies |
| ListVersions | With `workspace-id`: `grafana:DescribeWorkspace` and `grafana:ListVersions` on the workspace, the two actions the reference lists. Without it: `grafana:ListVersions` on `*`; `grafana:DescribeWorkspace` has no workspace to apply to and is not evaluated, which is the simulator's reading |
| ListWorkspaces | `grafana:ListWorkspaces` on `*` |
| Every other served operation | Its own action on the workspace ARN |

Authorization is evaluated before the workspace is looked up, so a denied caller gets the same HTTP 403 for a live and a missing workspace. Not evaluated: the `iam:PassedToService` condition (`grafana.amazonaws.com`) of `iam:PassRole` and the tag condition keys `aws:RequestTag`, `aws:ResourceTag` and `aws:TagKeys`, because the local IAM subset has no conditions. The user guide says managing IAM Identity Center users also needs `sso` permissions; the reference lists none for `UpdatePermissions`, so none is evaluated.

## Rules fixed from the official sources

| Subject | Rule | Source |
| --- | --- | --- |
| Workspaces per Region | 5, the default of the adjustable quota "Number of workspaces"; the sixth create answers `ServiceQuotaExceededException` | [Amazon Managed Grafana endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/grafana-service.html) |
| `workspaceName`, `clientToken`, `workspaceId`, tags, VPC lists | The model's patterns, lengths and list sizes | model |
| `workspaceDescription` | Letters, numbers, punctuation and separators only: the character class `^[\p{L}\p{Z}\p{N}\p{P}]{0,2048}$` that botocore 1.41.6 documents for `CreateWorkspaceRequest.workspaceDescription`. UpdateWorkspace applies the same rule; that is a simulator rule, because the model documents no pattern for the UpdateWorkspace description, so a description one operation accepts is never refused by the other | model documentation (CreateWorkspace); simulator rule (UpdateWorkspace) |
| `permissionType` | `CUSTOMER_MANAGED` only, with a `workspaceRoleArn`: "Use only the CUSTOMER_MANAGED permission type when creating a workspace with the API" | model documentation |
| `accountAccessType` `ORGANIZATION` | Needs `workspaceOrganizationalUnits` | model documentation |
| `networkAccessControl` | At most 5 prefix lists and 5 VPC endpoints per workspace; prefix list IDs look like `pl-1a2b3c4d` | endpoints and quotas page; model documentation |
| `removeVpcConfiguration`, `removeNetworkAccessConfiguration` | Refused together with the setting they remove | model documentation |
| `updateInstructionBatch` | 0 to 20 instructions; `action` ADD or REVOKE; `role` ADMIN, EDITOR or VIEWER; user `type` SSO_USER or SSO_GROUP | model |
| User and group `id` | 1 to 47 characters matching `^([0-9a-fA-F]{10}-|)[A-Fa-f0-9]{8}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{12}$` | [User](https://docs.aws.amazon.com/grafana/latest/APIReference/API_User.html) |
| ListPermissions | `maxResults` 1 to 100; `userId` and `groupId` cannot be combined ("you can specify only one userId or one groupId") | model |
| Configuration string | 2 to 65536 characters in the model, but the simulator stores the configuration in the workspace record, which must fit its 64 KiB metadata limit once encoded as JSON. The longest accepted configuration is therefore shorter than 65536 characters, by the size of the other workspace members and of JSON escaping; a longer one answers HTTP 400 `ValidationException` and changes nothing. Documented options `plugins.pluginAdminEnabled` and `unifiedAlerting.enabled` | model; [Configure a workspace](https://docs.aws.amazon.com/grafana/latest/userguide/AMG-configure-workspace.html) |
| Version change | Upgrade only: "Can only be used to upgrade (for example, from 8.4 to 9.4), not downgrade" | model documentation, [Update your workspace version](https://docs.aws.amazon.com/grafana/latest/userguide/AMG-workspace-version-update.html) |

## Grafana versions

AWS supports Grafana versions 9, 10, 12 and 13 ([Differences between Grafana versions](https://docs.aws.amazon.com/grafana/latest/userguide/version-differences.html)). The document history records that Grafana version 8 is no longer supported and that its documentation was removed on 2026-10-01, that version 12 was added on 2026-04-02 with in-place upgrade to 12.4 on 2026-05-15, and that version 13 was added on 2026-09-17.

- `ListVersions` serves `9.4`, `10.4` and `12.4`. These are the version strings the pages that were read state: 9.4 and 10.4 in the model and the CloudFormation reference, 12.4 in the document history.
- `8.4` is refused on create and as an upgrade target, because AWS no longer lets customers use version 8.
- Version 13 is refused: none of the pages read (API reference, user guide, CloudFormation reference, CLI reference) states its version string, and the simulator does not guess one. This is stricter than AWS and is the first thing to correct once the string is confirmed.
- `CreateWorkspace` without `grafanaVersion` stores `12.4`, the latest listed version. AWS documents "defaults to the latest version", which is version 13 today.
- `ListVersions` with `workspace-id` lists the listed versions later than the workspace's. The pages read state no restriction on the source version, so every later version is offered, including 9.4 to 12.4 directly.
- `UpdateWorkspaceConfiguration` with the workspace's stored version keeps it. AWS's answer to an unchanged version was not verified; accepting it is a simulator choice.
- An upgrade is applied at once. The status never shows `UPGRADING` or `VERSION_UPDATING`, which the user guide says can last up to 10 minutes.

## What the simulator decides for itself

- A workspace is `ACTIVE` as soon as it is created and changed. `CREATING`, `UPDATING` and the failure statuses of the model are never entered.
- `DescribeWorkspaceConfiguration` returns the string exactly as it was last sent, or `{}` when none was. What AWS returns for a workspace without a configuration was not verified.
- The configuration must be one JSON object without duplicate keys that holds only the two documented options with boolean values. AWS's handling of other keys was not verified, so they are refused with `ValidationException` instead of stored. The options have no effect, on the metrics panel either. The user guide says the alerting toggle is unavailable in version 12; the API behaviour for it is not documented and is not enforced.
- `UpdatePermissions` answers HTTP 200 with an `errors` list, as the API documents, but AWS does not document the codes. The simulator uses: `409` for ADD when the user or group has another role (it must be revoked first; adding the role already held changes nothing and reports nothing), `404` for REVOKE of a role that is not held (a user named twice in one REVOKE is revoked once, as a user named twice in one ADD is added once), and `400` when the workspace would hold more than 10000 entries. Instructions run in order in one transaction, and an instruction applies to all of its users or to none.
- 10000 entries per workspace is the number of the documented quota "Users: 10,000 provisioned ... per workspace". Whether AWS counts groups against that quota was not verified.
- `ListPermissions` returns 100 entries per page when `maxResults` is omitted (the model's maximum; AWS documents no default) and always returns a `nextToken` when more entries exist. `userType` together with `userId` or `groupId` narrows the result further.
- User and group IDs are stored as given and compared exactly. They are not resolved against IAM Identity Center, and the workspace's `authenticationProviders` are not consulted: AWS's answer for a workspace without `AWS_SSO` was not found.
- The same ID may be stored once as a user and once as a group.

## Rows of the earlier release

The earlier release allowed 10 workspaces per Region, accepted any dotted `grafanaVersion` and stored no configuration. Such rows stay readable, updatable and deletable and are returned as stored. A stored version is compared numerically, so `9.4.7` can go to 10.4 or 12.4 but not to 9.4. A Region with more than 5 stored workspaces keeps them and refuses new ones. A stored version that is not a dotted number makes `ListVersions` with that workspace and an upgrade fail with HTTP 500 and leaves the row unchanged.

## Console and checks

Open **AWS service catalog**, select **Amazon Managed Grafana**, then choose a workspace. The generic form creates, edits and deletes workspaces. The **Metrics panel** draws stored Prometheus samples as described above. The **Workspace configuration** panel shows the stored string and version, sets the two options and upgrades the version. The **Workspace permissions** panel lists the entries the API lists, 20 per page with the API's `nextToken`, and adds or revokes one role; an instruction error is shown as the API reports it.

Evidence: `go test ./internal/aws/catalog -run TestGrafana`, `node --test tools/console/test/grafana-workspace.test.mjs`, the fixture `test/e2e/catalog_fixtures/grafana.json` (run by `test/e2e/aws_catalog_fixtures.py grafana`), and the finite model `formal/GrafanaWorkspacePermissions.tla` with ten mutants. `test/e2e/grafana_workspace.py` drives the SDK workflow, a participant policy, two teams and a restart against the built binary; no CI step runs it, so it is run by hand. The finite model is not a proof of the implementation.
