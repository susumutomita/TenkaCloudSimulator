# AWS Transfer Family

The simulator stores AWS Transfer Family configuration in the team's SQLite database: workflows, AS2 profiles, connectors, servers, and, below a server, service-managed users with their SSH public keys and directory-group accesses. It is control-plane metadata only. **No SFTP, FTPS, FTP or AS2 endpoint exists**: nothing listens, a server stays `OFFLINE`, nobody can log in, no key authenticates anything and no file moves.

This page covers the user, SSH public key and access operations added for issue #233. The issue's scope also names a "bounded local protocol endpoint and persisted transfer lifecycle"; those are not implemented (see "Not implemented").

## Sources

- The official service model of the pinned botocore 1.41.6 (`transfer`, API version 2018-11-05): operations, members, constraints, errors and documentation strings.
- Service authorization reference, "Actions, resources, and condition keys for AWS Transfer Family" (`https://docs.aws.amazon.com/service-authorization/latest/reference/list_transfer.html`) and `https://servicereference.us-east-1.amazonaws.com/v1/transfer/transfer.json`.
- "AWS Transfer Family endpoints and quotas" (`https://docs.aws.amazon.com/general/latest/gr/transfer-service.html`).
- API reference pages CreateUser, DescribeUser, DeleteUser, CreateAccess, CreateServer, UpdateServer, DeleteServer, CreateWorkflow, DeleteWorkflow and "Common Error Types" (`https://docs.aws.amazon.com/transfer/latest/APIReference/`).
- User guide page "Managing servers" (`https://docs.aws.amazon.com/transfer/latest/userguide/configuring-servers.html`).

All were read on 2026-12-10; the CreateServer, UpdateServer, CreateWorkflow, DeleteWorkflow and DescribeUser pages on 2026-12-11. No request was sent to AWS; nothing here was observed on a real account.

## Operations

| Operation | IAM action and resource | Other checked actions | Errors returned |
| --- | --- | --- | --- |
| CreateUser | `transfer:CreateUser` on the server | `iam:PassRole` on `Role`; `transfer:TagResource` on the user when `Tags` is sent | InvalidRequestException, ResourceNotFoundException (server), ResourceExistsException |
| DescribeUser | `transfer:DescribeUser` on the user | | ResourceNotFoundException (server, user) |
| ListUsers | `transfer:ListUsers` on the server | | ResourceNotFoundException, InvalidNextTokenException, InvalidRequestException |
| UpdateUser | `transfer:UpdateUser` on the user | `iam:PassRole` on `Role` when sent | InvalidRequestException, ResourceNotFoundException |
| DeleteUser | `transfer:DeleteUser` on the user | | ResourceNotFoundException |
| ImportSshPublicKey | `transfer:ImportSshPublicKey` on the user | | InvalidRequestException, ResourceNotFoundException, ResourceExistsException |
| DeleteSshPublicKey | `transfer:DeleteSshPublicKey` on the user | | ResourceNotFoundException (server, user, key) |
| CreateAccess | `transfer:CreateAccess` on the server | `iam:PassRole` on `Role` | InvalidRequestException, ResourceNotFoundException, ResourceExistsException |
| DescribeAccess | `transfer:DescribeAccess` on the server | | ResourceNotFoundException (server, access) |
| ListAccesses | `transfer:ListAccesses` on the server | | ResourceNotFoundException, InvalidNextTokenException, InvalidRequestException |
| UpdateAccess | `transfer:UpdateAccess` on `*` | `iam:PassRole` on `Role` when sent | InvalidRequestException, ResourceNotFoundException |
| DeleteAccess | `transfer:DeleteAccess` on the server | | ResourceNotFoundException |

The resource of each action and the additional actions are the ones the service authorization reference lists; it gives UpdateAccess no resource type. ARNs are `arn:aws:transfer:<region>:<account>:server/<ServerId>` and `arn:aws:transfer:<region>:<account>:user/<ServerId>/<UserName>`. Condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`, `iam:PassedToService`) are not evaluated by these operations.

Authorization happens on ARNs derived from the request, before any row is read, so a denied caller cannot learn whether a server, user or access exists. A refused request changes nothing. Every write reads the server and the user or access inside its own transaction.

`AccessDeniedException` is answered with HTTP 403, the status of the "Common Error Types" page, on every operation whose model does not list the exception, which includes all twelve above. CreateServer, UpdateServer, DeleteServer, CreateWorkflow and DeleteWorkflow list it, their API reference pages give it HTTP 400, and the simulator answers 400 on those five; the served API reference says the same.

`ResourceNotFoundException` and `ResourceExistsException` carry the modeled `Resource` and `ResourceType` members (`Server`, `User`, `Access`, `SshPublicKey`). The `ResourceType` values and all message texts are the simulator's; AWS's values were not verified.

## Rules

| Rule | Source |
| --- | --- |
| A user can be created only on a server whose `IdentityProviderType` is `SERVICE_MANAGED`. | Model, CreateUser documentation. |
| An access can be created only on a server whose `IdentityProviderType` is `AWS_DIRECTORY_SERVICE`. | Simulator reading of the CreateAccess documentation ("groups in the directory"). The reference does not state the rule or the error. |
| `UserName`, `Role`, `ExternalId`, `HomeDirectory`, mapping `Entry` and `Target`, `PosixProfile` ranges, `Policy` length, `SshPublicKeyBody` pattern, `MaxResults` 1 to 1,000. | Model constraints. |
| `HomeDirectoryMappings` is required when `HomeDirectoryType` is `LOGICAL` and refused otherwise. | Model: "If HomeDirectoryType is LOGICAL, you must provide mappings", "This value can be set only when HomeDirectoryType is set to LOGICAL". |
| `HomeDirectory` is accepted together with mappings. | Model: "You can use the HomeDirectory parameter for HomeDirectoryType when it is set to either PATH or LOGICAL". The same documentation also says "You cannot have both HomeDirectory and HomeDirectoryMappings in your template"; the simulator follows the first statement. |
| A mapping without `Type` is stored and returned as `DIRECTORY`. | Model, MapType documentation. |
| An update to `HomeDirectoryType` `PATH` without mappings drops the stored mappings. | Simulator decision: the list cannot be sent empty. Not verified against AWS. |
| `Policy` must be one JSON object; an empty string removes the stored policy. | Simulator decision. The model says the policy is stored "as a JSON blob"; how AWS validates it was not verified. |
| `Policy` and `PosixProfile` are accepted whatever the server's `Domain`. | The model says each "applies only" to one domain; it states no refusal. |
| The key type is `ssh-rsa`, `ssh-ed25519`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384` or `ecdsa-sha2-nistp521`. | Model, SshPublicKeyBody documentation. |
| The key body must decode to a key of that type: an RSA exponent and non-zero modulus, a 32-byte ED25519 key, or an uncompressed ECDSA point of the named curve's size. | Simulator check of well-formedness. RSA key length and curve membership are not checked; which malformed keys AWS refuses was not verified. |
| Importing a key the user already has is ResourceExistsException; the comment is ignored in the comparison. | Simulator reading: ImportSshPublicKey models ResourceExistsException; the reference does not say when. |
| DeleteServer deletes the server's users. | User guide, "Managing servers": "Deleting a server results in all its users being deleted." |
| DeleteServer deletes the server's accesses. | Simulator decision; not stated on that page. |
| `UserCount` of a server is the number of its users. | Model, DescribedServer. |
| Users can be tagged, untagged and listed by ARN; an access has no ARN and no tags. | Service authorization reference resource types. |

DescribeUser returns `Tags` as an empty list for an untagged user, as the DescribeUser API reference example shows.

Documented defaults that are not reported because no source states them: `HomeDirectoryType` and `HomeDirectory` are returned only when the caller set them.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Service-managed users per server | 10,000 | Quotas page. |
| SSH keys per service-managed user | 50 | Quotas page. The model's `SshPublicKeys` output list says at most 5; the simulator follows the quotas page. |
| Logical directory mappings per user or access | 1,000 | Simulator limit. The quotas page allows 2,000 per service-managed user (the model allows 50,000 for an access), but the simulator's 4,096-node request bound cannot carry that many. This limit answers a request with 1,001 up to 1,022 typed or 1,363 untyped mappings (counted with only the required members of CreateUser besides); a larger request, such as the 2,000 the quotas page allows, or one that also carries tags, reaches the node bound first, which answers the same InvalidRequestException with its own message. |
| Accesses per server | 100 | Quotas page ("Maximum number of AD Groups for access"). |
| Default page size of ListUsers and ListAccesses | 100 | Simulator choice; the reference states none. |
| Stored size of one user or access | 64 KiB | Simulator limit, answered with InvalidRequestException. The documented 2,100,000-byte mapping document does not fit; long mapping paths fill it before 1,000 mappings, and about 42 RSA-4096 keys fill it before the 50-key quota. |
| Decoded request nodes | 4,096 | Simulator limit of the engine for every service, answered with InvalidRequestException. 1,000 typed mappings fit, also with the 16 secondary group IDs the model allows; the same request with 30 tags as well exceeds it. |
| Request body | 256 KiB | Simulator limit. |

A request over one of the three documented quotas or the mapping limit is refused with InvalidRequestException. The error AWS returns was not verified. Each quota is counted inside the write transaction. The quotas are adjustable in AWS; the simulator has no quota increase.

Lists return creation order. A `NextToken` is bound to its operation, server and Region; any other token is InvalidNextTokenException.

## State

Users and accesses are rows of the shared catalog table, per Region, below their server. They survive a restart and are isolated per Region and per team database. An SSH public key keeps its body as sent, a generated `key-` identifier and its import time (`DateImported`, epoch seconds with milliseconds on the wire). Nothing is time-dependent and nothing runs in the background. A stored user row that is damaged is reported as InternalServiceError and left unchanged.

Servers stored by the previous release accept users without migration.

## Not implemented

Every official operation without a binding answers HTTP 501 `UnknownOperationException`, including:

- StartServer and StopServer. A server is never `ONLINE`, because the simulator has no SFTP, FTPS, FTP or AS2 listener.
- StartFileTransfer, ListFileTransferResults, StartDirectoryListing, StartRemoteDelete, StartRemoteMove and TestConnection. A connector never becomes `ACTIVE` and no transfer record exists.
- TestIdentityProvider, ImportHostKey, DescribeHostKey, ListHostKeys, UpdateHostKey, DeleteHostKey, the certificate, agreement, web app, security policy and workflow execution operations.

Also not done: the workflow, profile, connector and server operations check neither `iam:PassRole` nor `transfer:TagResource` on create; roles, session policies, home directories, POSIX profiles and group SIDs are stored and never evaluated or resolved; changing a server's identity provider type does not touch its users or accesses, so after UpdateServer a server can hold users under `AWS_DIRECTORY_SERVICE` or accesses under `SERVICE_MANAGED`, and further users or accesses follow the new type.

Known limits of this change:

- `UserCount` is stored on the server row, so every CreateUser and DeleteUser rewrites it. A concurrent UpdateServer, TagResource or DeleteServer on the same server can then fail with ConflictException or InvalidRequestException ("The resource changed concurrently"); a retry succeeds. No request answers 5xx and nothing is written partly.
- Tag keys starting with `aws:` are accepted on CreateUser and TagResource. The model gives `TagKey` no pattern, and whether AWS refuses such keys for Transfer Family was not verified.

## Verification

- Go: `go test -race -count=1 -run 'TestTransfer' ./internal/aws/catalog/`.
- Catalog fixture through boto3 and the built binary: `test/e2e/catalog_fixtures/transfer.json`, run by `test/e2e/aws_catalog_fixtures.py transfer` (part of `make e2e` through `test/e2e/check.py`).
- `test/e2e/transfer_users.py` drives users, keys, accesses, paging, a restart, a second team and the 501 refusals through boto3. No CI step runs it; it is run by hand.
- Console: the catalog's Users and Accesses tabs list, show, create, edit and delete through ten of the twelve operations (all but ImportSshPublicKey and DeleteSshPublicKey), per server, and the server detail page lists the server's users and accesses read-only, following every NextToken (`tools/console/test/transfer-principals.test.mjs`). Checked by hand in Chromium at 1440x960 and 390x844 against the built binary: both lists with 120 users, a user detail page and a user created through the form. The edit and delete forms were not driven in a browser. SSH public keys have no console form; use an SDK.
- Finite model `formal/TransferServerPrincipals.tla` with 17 mutants. It is bounded model checking of an abstraction, not a proof of the Go code.
