# Amazon WorkSpaces Applications

Amazon WorkSpaces Applications (formerly Amazon AppStream 2.0) keeps the `appstream` API: JSON 1.1 protocol, target prefix `PhotonAdminProxyService`, signing name and IAM prefix `appstream`. The simulator stores stacks, app blocks, applications, Elastic fleets, fleet-stack associations, a user pool and user-stack assignments. It streams nothing: starting a fleet fails, no streaming instance, streaming URL or session exists, and no email is sent.

Issue: #143. Sources read on 2026-12-13: the pinned botocore 1.41.6 model; the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/appstream/appstream.json`); the API reference pages CreateFleet, UpdateFleet, StartFleet, StopFleet, DeleteFleet, AssociateFleet, DisassociateFleet, DescribeSessions, ExpireSession, CreateUser, DeleteUser, EnableUser, DisableUser, DescribeUsers, BatchAssociateUserStack, DescribeUserStackAssociations, the data types Fleet, ComputeCapacityStatus, UserStackAssociation and UserStackAssociationError, and Common Errors; the administration guide pages "Amazon WorkSpaces Applications Service Quotas", "Amazon WorkSpaces Applications User Pools", "User Pool Administration in Amazon WorkSpaces Applications", "Creating a User in Amazon WorkSpaces Applications", "Disabling Users in Amazon WorkSpaces Applications", "Deleting a User in Amazon WorkSpaces Applications" and "WorkSpaces Applications Fleet Types"; and "Amazon AppStream 2.0 endpoints and quotas". The administration guide page on Elastic fleets (`elastic-fleets.html`) returned no content and was not read. Read on 2026-12-23 for fleet starts and sessions: the API reference pages StartFleet, StopFleet, CreateStreamingURL, ExpireSession, DescribeSessions, Session and FleetError, the service authorization reference, and the administration guide pages "Session Context" and "Troubleshooting Notification Codes".

## Why fleets are Elastic only

Always-On and On-Demand fleets run an image. The simulator has no images or image builders (`DescribeImages` and `CreateImageBuilder` answer 501), so such fleets, and any `ImageName` or `ImageArn`, are refused. Elastic fleets "rely on applications that are stored on app blocks" ("WorkSpaces Applications Fleet Types") and take no image, so they can be created. Application-fleet associations, app block builders, entitlements, directory configurations, themes and usage reports answer 501.

## Starting a fleet, streaming URLs and sessions

The simulator runs no streaming instance, so it uses the states and errors the API has for that case instead of inventing a desktop.

- **A start fails and says why.** `StartFleet` answers HTTP 200 with an empty result, as the official operation does, and the outcome is on the fleet: `State` stays `STOPPED`, `ComputeCapacityStatus` reports 0 and `FleetErrors` holds one entry, `FLEET_INSTANCE_PROVISIONING_FAILURE`, whose message names the simulator. AWS reports fleet errors in the same place ("You can also get fleet notifications by using the WorkSpaces Applications API operation DescribeFleets"). The fleet is never `STARTING` or `RUNNING`, so the boto3 waiter `fleet_started` reports a failure at once: it treats `STOPPED` as one. The entry stays until the fleet is stopped or deleted; an update keeps it.
- **A stop returns the fleet to its created state.** `StopFleet` leaves `State` at `STOPPED` and empties `FleetErrors`. AWS does not document what a stop does to the errors or to a stopped fleet; this is a simulator choice.
- **No streaming URL is issued.** `CreateStreamingURL` needs a running fleet ("After the fleet is running, you can call create-streaming-url"). The simulator checks `Validity` (1 to 604800 seconds), the permissions, that the fleet and the stack exist (`ResourceNotFoundException`) and that they are associated (`InvalidParameterCombinationException`), and then always answers `ResourceNotAvailableException` ("The specified resource exists and is not in use, but isn't available"). A URL would lead nowhere, and the pages do not name the error AWS uses for a stopped fleet, so that code is a simulator choice.
- **No session exists.** A session belongs to a user on a streaming instance, so none is recorded, not even as `PENDING`. `DescribeSessions` answers an empty list, and `ExpireSession` answers `ResourceNotFoundException` for every `SessionId`: an empty success would claim that a session was stopped. The model declares no error for `ExpireSession`, so this too is a simulator choice.

## Operations

| Operation | IAM (service authorization reference) | Behaviour |
| --- | --- | --- |
| `CreateFleet` | `appstream:CreateFleet` on the fleet; `iam:PassRole` on `IamRoleArn`; `appstream:TagResource` on the fleet when tags are sent | Elastic fleet, `STOPPED`. |
| `DescribeFleets` | `appstream:DescribeFleets` | `Names` filter and the catalog's pagination. |
| `UpdateFleet` | `appstream:UpdateFleet` on the fleet; `iam:PassRole` on a new `IamRoleArn` | See fleets. |
| `DeleteFleet` | `appstream:DeleteFleet` on the fleet | `ResourceInUseException` while associated. |
| [`StartFleet`](https://docs.aws.amazon.com/appstream2/latest/APIReference/API_StartFleet.html) | `appstream:StartFleet` on the fleet | Fails: `STOPPED` with one `FleetErrors` entry. |
| [`StopFleet`](https://docs.aws.amazon.com/appstream2/latest/APIReference/API_StopFleet.html) | `appstream:StopFleet` on the fleet | `STOPPED`, no `FleetErrors`. |
| [`CreateStreamingURL`](https://docs.aws.amazon.com/appstream2/latest/APIReference/API_CreateStreamingURL.html) | `appstream:CreateStreamingURL` on the fleet and on the stack | Checks the request, then `ResourceNotAvailableException`. |
| [`ExpireSession`](https://docs.aws.amazon.com/appstream2/latest/APIReference/API_ExpireSession.html) | `appstream:ExpireSession`, no resource (`*`) | `ResourceNotFoundException`. |
| `AssociateFleet`, `DisassociateFleet` | the action on the fleet and on the stack | Idempotent; both must exist (`ResourceNotFoundException`). |
| `ListAssociatedStacks`, `ListAssociatedFleets` | the action on the fleet, or on the stack | Every name in one page; an unknown name answers an empty list. |
| [`DescribeSessions`](https://docs.aws.amazon.com/appstream2/latest/APIReference/API_DescribeSessions.html) | `appstream:DescribeSessions` on the fleet and on the stack | Always `{"Sessions": []}`. |
| `CreateUser`, `DescribeUsers`, `EnableUser`, `DisableUser`, `DeleteUser` | the action, no resource (`*`) | User pool; see users. |
| `BatchAssociateUserStack`, `BatchDisassociateUserStack` | the action on each named stack | Per-item `STACK_NOT_FOUND` and `USER_NAME_NOT_FOUND`. |
| `DescribeUserStackAssociations` | the action, no resource | See users. |
| `CreateStack`, `CreateAppBlock`, `CreateApplication` | the action, plus `appstream:TagResource` when tags are sent | Unchanged otherwise; the quota of stacks is now the documented 10. |

The reference lists `iam:PassRole` for `CreateFleet` and `UpdateFleet` and `appstream:TagResource` for the four creates; each is checked only when the request carries the role or tags. Denials answer HTTP 403 `AccessDeniedException`, which "Common Errors" lists with status 403, and come before any read, so a denied caller cannot tell whether a fleet, stack or user exists. Every resource is Regional: names in another Region are other resources.

## Fleets

CreateFleet requires, as the API reference documents for Elastic fleets: `FleetType` `ELASTIC`; an Elastic instance type (`stream.standard.small`, `medium`, `large`, `xlarge`, `2xlarge`); `Platform` `WINDOWS_SERVER_2019` or `AMAZON_LINUX2` (the reference also names `UBUNTU_PRO_2404`, which the pinned model's enum does not have); `MaxConcurrentSessions` from 1 to the documented per-instance-type quota "Max concurrent sessions for Elastic fleets" (10, 10, 5, 2, 2), above which it answers `LimitExceededException`; a `VpcConfig` with at least two distinct subnets ("Elastic fleets require that you specify at least two subnets in different availability zones"; the simulator does not look subnets or their Availability Zones up); no `ComputeCapacity` or `DomainJoinInfo`. Documented ranges are checked: `MaxUserDurationInSeconds` 600 to 432000, `DisconnectTimeoutInSeconds` 60 to 36000, `IdleDisconnectTimeoutInSeconds` 0 or 60 to 36000, `RootVolumeConfig.VolumeSizeInGb` 200 to 500. Documented defaults are returned: `StreamView` `APP`, `IdleDisconnectTimeoutInSeconds` 0. `MaxSessionsPerInstance` ("only applies to multi-session fleets") is accepted and echoed. `SessionScriptS3Location` is stored; nothing is read from Amazon S3. These refusals answer `InvalidParameterCombinationException` (the image refusals `ResourceNotFoundException`); the exact AWS messages were not verified.

UpdateFleet: "If the fleet is in the STOPPED state, you can update any attribute except the fleet name." The merged fleet must still satisfy the Elastic rules, so an update that lowers the quota below `MaxConcurrentSessions` is refused. `AttributesToDelete` removes the named attributes except `VPC_CONFIGURATION`, which an Elastic fleet requires; `DeleteVpcConfig` ("This parameter has been deprecated") is refused when true.

DeleteFleet and DeleteStack answer `ResourceInUseException` while the fleet and stack are associated (a simulator rule: both operations model that exception, but the reference does not say when it applies).

## Users

- `AuthenticationType` must be `USERPOOL` ("You must specify USERPOOL"), otherwise `InvalidParameterCombinationException`.
- CreateUser needs `MessageAction` `SUPPRESS`: "If the value is null, the email is sent", and the simulator sends no email, so a create that would send the welcome email (or `RESEND`) answers `OperationNotPermittedException`. For the same reason `SendEmailNotification` true ("Specifies whether a welcome email is sent to a user") in BatchAssociateUserStack is refused.
- User names are email addresses and case-sensitive, as documented. A new user is enabled ("By default, the new user's status is Enabled") with `Status` `UNCONFIRMED` (the user has not signed in; the reference describes UNCONFIRMED as "The user is created but not confirmed"). The user ARN format is not documented, so `Arn` is not returned. First and last names follow the model pattern.
- Disabled users keep their stack assignments ("Stack assignments for the users are retained"). Deleting a user or a stack removes its assignments (simulator choice; not documented).
- BatchAssociateUserStack takes 1 to 25 items (model), authorizes every named stack first, then reports `STACK_NOT_FOUND` or `USER_NAME_NOT_FOUND` per item and applies the rest. Repeated items are idempotent. Users can't be assigned to stacks whose fleets join a directory; Elastic fleets cannot join one, so this case does not arise.
- DescribeUserStackAssociations needs the stack name, or the user name with `USERPOOL`, or both. A response holds at most 25 associations, as the reference states for the list, so `MaxResults` above 25 or 0 gives pages of 25. DescribeUsers returns every user unless `MaxResults` is set. Tokens are the simulator's offsets.

## Quotas

From "Amazon WorkSpaces Applications Service Quotas", per Region: 10 stacks, 10 fleets, 50 users in the user pool (`LimitExceededException`). Stacks stored by the previous release, which allowed 100, still load; new stacks are refused until fewer than 10 remain. App blocks and applications keep the previous simulator limit of 100. Request rates are not enforced.

## Tags and text

Tag keys follow the model pattern `^(?!aws:).[\p{L}\p{Z}\p{N}_.:/=+\-@]*`, whose lookahead Go cannot compile; the simulator restores it for every create and TagResource. Text with control characters other than tab and line breaks is refused.

## State, restart and teams

Fleets are catalog rows; fleet-stack associations, users and user-stack assignments are SQLite tables (`aws_appstream_fleet_stacks`, `aws_appstream_users`, `aws_appstream_user_stacks`) that reference their rows with `ON DELETE CASCADE`, so they survive a restart and belong to the team's own process and database. Nothing is written at start-up. Region is part of every key.

## Verification

- `internal/aws/catalog/appstream_fleet_test.go` and `appstream_users_test.go`: wire shapes and epoch timestamps, every refusal without side effects, quotas, PassRole and TagResource allow, deny and explicit deny, the resources each action is authorized on, denial before disclosure, associations and their delete guards, cascades, pagination tokens, Region isolation, restart, stack rows of the previous release, concurrent writes, the failed start with the refused streaming URL and session, and 501 for unbound operations.
- `test/e2e/catalog_fixtures/appstream.json` (run by `test/e2e/aws_catalog_fixtures.py`) and `test/e2e/appstream_fleets.py` drive the built binary with boto3, including two teams, a participant's PassRole and TagResource policies and a restart. `appstream_fleets.py` is run by hand; no CI step runs it.
- `formal/AppStreamProvisioning.tla` is a finite model of the no-streaming rule (without the fleet errors), live associations, refusals that change nothing and Region isolation. It is not a proof of the implementation.
- `tools/console/test/appstream-users.test.mjs` covers the console panel's paging, selection changes and per-section errors.
