# Amazon WorkSpaces Secure Browser

The simulator serves the WorkSpaces Secure Browser (API name WorkSpaces Web) control plane as configuration. It stores portals, user settings, network settings, browser settings and IP access settings in the team's SQLite database, validates them against the pinned official model (botocore 1.41.6, API 2020-07-08, REST JSON, signing name `workspaces-web`), and keeps the associations between portals and user settings or network settings on both sides.

**No browser session exists.** No streaming instance is started, no network interface is created in the VPC, no IAM Identity Center application or SAML identity provider is created, and the portal endpoint (`<id>.workspaces-web.com`) is not served. Portals always report `portalStatus` `Incomplete`. User settings (clipboard, file transfer, printing, timeouts, cookie synchronization, toolbar) and network settings are stored and returned but never act on a session. `ListSessions`, `GetSession` and `ExpireSession` return `UnknownOperationException` with HTTP 501.

Thirty-two of the 75 operations of the model are bound:

| Resource | Operations |
| --- | --- |
| Portal | `CreatePortal`, `GetPortal`, `ListPortals`, `UpdatePortal`, `DeletePortal` |
| User settings | `CreateUserSettings`, `GetUserSettings`, `ListUserSettings`, `UpdateUserSettings`, `DeleteUserSettings`, `AssociateUserSettings`, `DisassociateUserSettings` |
| Network settings | `CreateNetworkSettings`, `GetNetworkSettings`, `ListNetworkSettings`, `UpdateNetworkSettings`, `DeleteNetworkSettings`, `AssociateNetworkSettings`, `DisassociateNetworkSettings` |
| Browser settings | `CreateBrowserSettings`, `GetBrowserSettings`, `ListBrowserSettings`, `UpdateBrowserSettings`, `DeleteBrowserSettings` |
| IP access settings | `CreateIpAccessSettings`, `GetIpAccessSettings`, `ListIpAccessSettings`, `UpdateIpAccessSettings`, `DeleteIpAccessSettings` |
| Tags | `TagResource`, `UntagResource`, `ListTagsForResource` |

Every other operation, including `AssociateBrowserSettings`, `AssociateIpAccessSettings`, their `Disassociate*` operations, identity providers, trust stores, data protection settings, session loggers, user access logging settings and `GetPortalServiceProviderMetadata`, returns `UnknownOperationException` with HTTP 501.

## Associations

| Operation | Request | Result |
| --- | --- | --- |
| `AssociateUserSettings`, `AssociateNetworkSettings` | `PUT /portals/{portalArn}/userSettings?userSettingsArn=` (or `networkSettings?networkSettingsArn=`) | The portal records the settings ARN (`userSettingsArn`, `networkSettingsArn` in `GetPortal` and `ListPortals`) and the settings record the portal in `associatedPortalArns`, in one transaction. Returns both ARNs. |
| `DisassociateUserSettings`, `DisassociateNetworkSettings` | `DELETE /portals/{portalArn}/userSettings` (or `networkSettings`) | Both sides drop the association. Returns an empty body. |

Rules:

- A settings resource can serve several portals; each portal is released on its own.
- A portal holds one user settings resource and one network settings resource. Associating the one it already has succeeds without a change. Associating a different one while it has one is refused with `ConflictException` (`resourceType` `portal`): disassociate first. Whether AWS replaces the association in this case is not documented in the API reference and was not checked against AWS; the simulator refuses rather than guessing.
- Disassociating settings a portal does not have returns `ResourceNotFoundException` (HTTP 404) with `resourceType` naming the settings kind. The API reference models the error but does not say when it is returned; this case was not checked against AWS.
- `DeleteUserSettings` and `DeleteNetworkSettings` refuse settings that a portal uses with `ConflictException` (HTTP 409) naming the settings. This was not checked against AWS either; the operations model `ConflictException`.
- `DeletePortal` releases the portal from its user settings and network settings in its delete transaction.
- A portal or settings ARN of another Region, account or resource type is not found (HTTP 404); an ARN of the wrong kind in the member (for example a network settings ARN as `userSettingsArn`) is a `ValidationException`.
- A stored association that is one-sided (an earlier release never wrote one, so only a damaged database has it) is reported as HTTP 500 and left unchanged.

A refused or canceled request changes nothing: the association, its release and the portal deletion run in one SQLite transaction that is bound to the request and committed only if the request is still live.

## Network settings

`CreateNetworkSettings`, and `UpdateNetworkSettings` when it names `vpcId`, `subnetIds` or `securityGroupIds`, check the resulting settings in the native EC2 store of the request's Region, in the transaction that writes:

| Member | Rule | Source |
| --- | --- | --- |
| `vpcId` | A VPC that exists. | Simulator check of the reference. |
| `subnetIds` | 2 to 5 (model), each named once, each an existing subnet of that VPC, in at least two Availability Zones. | The model documents "At least two of these subnets must be in different availability zones." |
| `securityGroupIds` | 1 to 5 (model), each named once, each an existing security group of that VPC. | Simulator check of the reference. |

If the native EC2 store is not connected, the write is refused. Later EC2 changes are not tracked: EC2 `DeleteVpc`, `DeleteSubnet` and `DeleteSecurityGroup` succeed while network settings name them, and the settings keep the identifiers. AWS creates network interfaces only for sessions, which never exist here. Rows that an earlier release stored without these checks stay readable and deletable; an update that names a network member checks the whole result.

## Other members

| Member | Treatment |
| --- | --- |
| `customerManagedKey`, `additionalEncryptionContext` (`CreatePortal`, `CreateUserSettings`) | Refused with `ValidationException`: nothing is encrypted with a customer managed key. |
| `clientToken` of `Create*` | Recorded for 24 hours; a replay with the same parameters returns the first result, other parameters are refused. |
| `clientToken` of `UpdateUserSettings`, `UpdateNetworkSettings` | Recorded for 24 hours with the update's parameters. A replay with the same parameters returns the current resource without writing again (an intervening update is not undone); the same token with other parameters is a `ValidationException`. The lookup and the purge of token rows use the same 24-hour age. AWS does not document a token lifetime; 24 hours is the simulator's. |
| `clientToken` of `UpdateBrowserSettings`, `UpdateIpAccessSettings`, `TagResource` | Accepted but not recorded; repeating the request applies it again. |
| `authenticationType`, `instanceType`, `maxConcurrentSessions`, `displayName` | Stored and returned; no Identity Center application or instance exists. |
| `browserPolicy` | Must be a JSON object. |
| `tags` of `Create*` and `TagResource` | A key that starts with `aws:` in any letter case is refused with `ValidationException`, following the AWS tagging convention for the reserved prefix; this was not checked against the service. A stored key with the prefix (written by an earlier release) stays removable with `UntagResource`. |

## IAM

Actions and resources come from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/workspaces-web/workspaces-web.json`, read 2026-12-13).

| Operation | Authorized actions (reference) | Resources the simulator evaluates |
| --- | --- | --- |
| `AssociateUserSettings` | `workspaces-web:AssociateUserSettings` | The portal ARN, then the user settings ARN, both before either is read. |
| `AssociateNetworkSettings` | `workspaces-web:AssociateNetworkSettings` | The portal ARN, then the network settings ARN. |
| `DisassociateUserSettings`, `DisassociateNetworkSettings` | The operation's action | The portal ARN only, as the reference lists. |
| `CreatePortal`, `CreateUserSettings`, `CreateNetworkSettings` (and the other `Create*`) | The operation's action and `workspaces-web:TagResource` | The new resource's ARN; `TagResource` only when the request carries tags. |
| `Get*`, `Update*`, `Delete*` | The operation's action only (the reference lists no dependent action for them) | The resource ARN. |
| `List*` | The operation's action | `*`. |

`CreateNetworkSettings` lists no EC2 action in the reference, so none is evaluated. A denied request answers `AccessDeniedException` with HTTP 403, as the API reference's Errors sections give.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Resources of each kind | 50 per Region | Simulator limit, not an AWS quota. |
| Tags | 200 per request (model) | Model. |
| Client tokens | 10000 rows across the catalog | Simulator limit. |

## Known differences

- The served API reference lists HTTP 400, 403 and 404 for these operations, while `AssociateUserSettings`, `AssociateNetworkSettings`, `DeleteUserSettings`, `DeleteNetworkSettings` and `DeletePortal` also return `ConflictException` with HTTP 409 as described above. The reference generator is shared by every catalog service and is not changed for this one.
- An `UpdateUserSettings` or `UpdateNetworkSettings` that races an `Associate*` or `Disassociate*` on the same settings can lose the compare-and-swap on the stored row and answer `ValidationException` (HTTP 400) "The resource changed concurrently; read it again before retrying." The update operations model no `ConflictException`, so the operation's validation error is used. Stored state stays consistent; retry the update. In an eight-thread race on one settings resource, 28 of 80 updates were answered this way.
- ARNs whose identifiers use uppercase hexadecimal match the model's pattern and are looked up; since the simulator generates lowercase identifiers, such an ARN answers `ResourceNotFoundException`. What AWS answers for it was not checked.

## Validation

`test/e2e/workspaces_secure_browser.py` (native EC2 networking, sharing, refusals, IAM denial, Region isolation, restart) runs in no CI job; run it by hand with the pinned boto3 against a built binary. The catalog fixture `test/e2e/catalog_fixtures/workspaces-web.json` runs with the other catalog fixtures in `make e2e`.

## Console

The catalog console's WorkSpaces Secure Browser panel lists portals with their user settings and network settings, and associates or disassociates them through the same HTTP API. Each list reports its own error, so a refused `ListNetworkSettings` leaves portals and user settings shown, and a refused association keeps its message until the next association or disassociation starts.
