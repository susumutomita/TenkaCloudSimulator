# AWS Transfer Family

The simulator stores AWS Transfer Family workflows, AS2 profiles, connectors and servers in the team's SQLite database, and, below a server, service-managed users with their SSH public keys and directory-group accesses. A server that uses SFTP with service-managed users and Amazon S3 also has [an SFTP endpoint](#sftp-clients) on `127.0.0.1`, through which its users read and write the objects of the simulator's S3. No FTPS, FTP or AS2 endpoint exists, connectors transfer nothing and no workflow step runs.

## Sources

- The official service model of the pinned botocore 1.41.6 (`transfer`, API version 2018-11-05): operations, members, constraints, errors and documentation strings.
- Service authorization reference, "Actions, resources, and condition keys for AWS Transfer Family" (`https://docs.aws.amazon.com/service-authorization/latest/reference/list_transfer.html`) and `https://servicereference.us-east-1.amazonaws.com/v1/transfer/transfer.json`.
- "AWS Transfer Family endpoints and quotas" (`https://docs.aws.amazon.com/general/latest/gr/transfer-service.html`).
- API reference pages CreateUser, DescribeUser, DeleteUser, CreateAccess, CreateServer, UpdateServer, DeleteServer, CreateWorkflow, DeleteWorkflow and "Common Error Types" (`https://docs.aws.amazon.com/transfer/latest/APIReference/`).
- User guide page "Managing servers" (`https://docs.aws.amazon.com/transfer/latest/userguide/configuring-servers.html`).
- For the endpoint, read on 2026-12-24: the user guide pages "Transferring files using a client" (`transfer-file.html`), "Configure an Amazon S3 bucket" (`configure-storage.html`), "Creating a session policy for an Amazon S3 bucket" (`users-policies-session.html`), "Using logical directories" (`logical-dir-mappings.html`, `implement-log-dirs.html`), "Working with service-managed users" (`create-user.html`, `service-managed-users.html`), and the API reference pages StartServer, StopServer, DescribedServer and ProtocolDetails.

The others were read on 2026-12-10; the CreateServer, UpdateServer, CreateWorkflow, DeleteWorkflow and DescribeUser pages on 2026-12-11. No request was sent to AWS; nothing here was observed on a real account.

## SFTP clients

1. Create a bucket, and an IAM role that trusts `transfer.amazonaws.com` and allows the S3 actions of the table below.
2. Create a server and a user with an SSH public key. The defaults of CreateServer fit: `SFTP`, `PUBLIC`, `SERVICE_MANAGED` and `S3`.
3. Wait until DescribeServer returns `ONLINE`, which takes about a second, and read the port. The simulator invents no host name, and no member of the official answer carries a port, so it is in [the list of local ports](local-ports.md).

```bash
curl -s -H "X-Simulator-Token: $TOKEN" http://127.0.0.1:4566/_simulator/v1/local-ports
sftp -i ./user-key -P 40123 alice@127.0.0.1
```

`HostKeyFingerprint` of DescribeServer is the fingerprint that the client shows for the first connection.

### Which servers have an endpoint

Only a server whose `Protocols` is `SFTP` alone, with the `EndpointType` `PUBLIC`, the `IdentityProviderType` `SERVICE_MANAGED` and the `Domain` `S3`. Its `State` is `ONLINE` exactly while clients can connect. Every other server stays `OFFLINE`, and StartServer refuses it with InvalidRequestException:

- FTP and FTPS need a VPC endpoint in AWS, and AS2 is another protocol.
- A `VPC` endpoint would need an address inside a VPC, which a port on `127.0.0.1` is not.
- The simulator has no directory and calls no custom identity provider.
- `IdentityProviderDetails.SftpAuthenticationMethods` `PASSWORD` and `PUBLIC_KEY_AND_PASSWORD` demand a password, which no user has here. AWS documents the member for custom identity providers only; the simulator does not come online with less than it asks for.
- The endpoint serves S3 objects only. For Amazon EFS, AWS decides by the POSIX profile of the user, which the simulator stores but does not apply.

StopServer closes the port, ends its connections and is remembered over a restart. In between, the state is `STOPPING` for up to a second. StartServer opens the port again. Without local ports (see [which ports are open](local-ports.md#which-ports-are-open)) every server is `OFFLINE`.

### Signing in

A client signs in with the name of a user of the server and the private key of one of its imported SSH public keys. Passwords and every other method are refused, and an unknown user and a wrong key get the same answer. As in AWS, `root` cannot sign in. The user name, the key and the server are checked again for each request, in the same transaction as the request itself. A deleted key, user or server and a stopped server therefore end an open connection at its next request.

Each server has one Ed25519 host key (the type is the simulator's choice). It is made when it is first needed, is the same after a restart, and is deleted with the server. Like the keys of AWS KMS and AWS Private CA, the private key is in the team's database file; no operation returns it.

Only the SFTP subsystem is served. Commands, shells, SCP and port, agent and X11 forwarding are refused. The algorithms are the defaults of the Go SSH library; `SecurityPolicyName` does not change them.

### What a user may do

Each request, also one that reads from an open file, uses the role of the user, which must exist in the account and trust `transfer.amazonaws.com` without a condition, and the session `Policy` of the user when it has one. Both must allow the action:

| Request | IAM action |
| --- | --- |
| read a file, or look up its size and time | `s3:GetObject` on the key |
| list or look up a directory | `s3:ListBucket` on the bucket; `s3:prefix` is the key of the directory with its last slash, or empty for the bucket itself |
| write a file | `s3:PutObject` on the key |
| delete a file | `s3:DeleteObject` on the key |
| rename a file | `s3:GetObject` and `s3:DeleteObject` on the old key, `s3:PutObject` on the new key |
| make a directory | `s3:PutObject` on the key with a last slash, and `s3:ListBucket` |
| remove an empty directory | `s3:DeleteObject` on the key with a last slash, and `s3:ListBucket` |

A name that does not exist is reported as missing only to a user who may list its directory, and as denied otherwise. That AWS needs `s3:GetObject` on the directory objects as well, unless `DirectoryListingOptimization` is on, is not modelled.

In a session policy, `${transfer:UserName}`, `${transfer:HomeBucket}`, `${transfer:HomeFolder}` and `${transfer:HomeDirectory}` are replaced by the values of the user, without a first or last slash and as the path that the home directory leads to (`/bucket/a/../b/` is `bucket/b`; AWS does not document this). As documented, the last three are not available with logical directories, and a value is not searched for further variables. `StringLike` and `StringEquals` conditions on `s3:prefix` are evaluated for listings. A policy with anything that the simulator's IAM cannot evaluate allows nothing, and the client gets a message that says so. CreateUser and UpdateUser accept it, as before. A home directory with `*`, `?` or `$` in it makes a policy that uses it unusable.

### Paths

- With `HomeDirectoryType` `PATH`, a path is `/bucket/key`, and a relative path starts at `HomeDirectory`. The user may leave the home directory; only the role and the session policy keep it out of other places. The root, which would be the list of buckets, cannot be listed (the simulator's choice).
- With `LOGICAL`, only the mappings exist, and `..` does not lead out of them. The entry with the longest matching path decides, so an entry may lie below another one. `${transfer:UserName}` is replaced in a target. A directory above entries lists them and nothing can be written into it. An entry of the type `FILE` is that one object.
- A home directory and the target of a mapping count as directories even without an object. AWS needs a zero-byte object there unless `DirectoryListingOptimization` is on.
- A mapping to a file always needs the type `FILE`, as in AWS with that option on.
- S3 has no directories. One exists while a key continues its name after a slash, so a directory without an object of its own disappears with its last file. `mkdir` stores a zero-byte object whose key ends with a slash.
- A file hides a directory of the same name. A key with an empty, `.` or `..` part cannot be reached.

### Files

- A file that is read is taken as it was when it was opened, for as long as the user may read it.
- A file that is written becomes one object when it is closed, if the user may write it then as when it was opened, with the user metadata `user-agent: AWSTransfer` and `user-agent-id: <user>@<server>`, as AWS documents, and the content type `application/octet-stream`. Its parts may arrive in any order. If a part is missing or was refused, the close fails and nothing is stored.
- **A connection that is lost stores nothing.** AWS stores the part that arrived, which can start a workflow with the status `PARTIAL_CLOSE`.
- Appending, reading and writing through one handle, and writing into an existing object without replacing it are refused: AWS does not support random access writes to S3 objects.
- A rename works for files only and does not replace an existing file, both as in AWS. It keeps the content type, the metadata and the checksum, and takes the old object away in the same transaction. In a versioned bucket the old key gets a delete marker.
- Changing permissions, owners or times, which `put -p` and some graphical clients do, fails as "operation unsupported". With `ProtocolDetails.SetStatOption` `ENABLE_NO_OP` it succeeds and does nothing. The documented log entry is not written.
- Links and all extensions are refused as unsupported.
- Listings show `-rw-r--r--` for files and `drwxr-xr-x` for directories, no owner, and 1970 as the time of a directory without an object. These are the simulator's choices.

`PreAuthenticationLoginBanner` is shown before the sign-in. The post-authentication banner is not: SFTP cannot show one. `LoggingRole`, `StructuredLogDestinations` and `WorkflowDetails` are stored, but no session is logged and no upload starts a workflow. `IpAddressType` `DUALSTACK` and `S3StorageOptions.DirectoryListingOptimization` are stored without an effect: the port is on the IPv4 address `127.0.0.1` only, and listings always work as described above.

### Limits of the endpoint

One connection carries at most 10 SFTP sessions, as in AWS. The others are limits of the simulator: a file of 8 MiB, the limit of its S3; open files and sessions together with everything else that the simulator keeps for the clients of its ports, 128 MiB; two seconds of the database at a time, after which a long listing goes on in another turn and any other request is refused, as is a listing in which a single name takes that long; 64 open files and directories in a session; a request of 256 KiB; a path of 4,096 bytes; 100 names in an answer to a directory read; and 1,000 separate parts of a file that arrive out of order. The connection limits of [local ports](local-ports.md#limits) apply as well. A connection without activity ends after five minutes, because the simulator keeps memory for every session; AWS ends it after 30 minutes.

## Operations

| Operation | IAM action and resource | Other checked actions | Errors returned |
| --- | --- | --- | --- |
| StartServer, StopServer | `transfer:StartServer`, `transfer:StopServer` on the server | | InvalidRequestException (StartServer), ResourceNotFoundException |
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

`AccessDeniedException` is answered with HTTP 403, the status of the "Common Error Types" page, on every operation whose model does not list the exception, which includes all those above. CreateServer, UpdateServer, DeleteServer, CreateWorkflow and DeleteWorkflow list it, their API reference pages give it HTTP 400, and the simulator answers 400 on those five; the served API reference says the same.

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
| `Policy` must be one JSON object; an empty string removes the stored policy. What it allows is decided for each SFTP request. | Simulator decision. The model says the policy is stored "as a JSON blob"; how AWS validates it was not verified. |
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

Users and accesses are rows of the shared catalog table, per Region, below their server. They survive a restart and are isolated per Region and per team database. An SSH public key keeps its body as sent, a generated `key-` identifier and its import time (`DateImported`, epoch seconds with milliseconds on the wire). The host key of a server is a row of a table of its own. A stored user row that is damaged is reported as InternalServiceError and left unchanged.

Servers stored by an earlier release accept users and SFTP clients without migration.

## Not implemented

Every official operation without a binding answers HTTP 501 `UnknownOperationException`, including:

- StartFileTransfer, ListFileTransferResults, StartDirectoryListing, StartRemoteDelete, StartRemoteMove and TestConnection. A connector never becomes `ACTIVE` and no transfer record exists.
- TestIdentityProvider, ImportHostKey, DescribeHostKey, ListHostKeys, UpdateHostKey, DeleteHostKey, the certificate, agreement, web app, security policy and workflow execution operations.

Also not done: the workflow, profile, connector and server operations check neither `iam:PassRole` nor `transfer:TagResource` on create; the settings of accesses, POSIX profiles and group SIDs are stored and never evaluated or resolved; changing a server's identity provider type does not touch its users or accesses, so after UpdateServer a server can hold users under `AWS_DIRECTORY_SERVICE` or accesses under `SERVICE_MANAGED`, and further users or accesses follow the new type.

Known limits of this change:

- `UserCount` is stored on the server row, so every CreateUser and DeleteUser rewrites it. A concurrent UpdateServer, TagResource or DeleteServer on the same server can then fail with ConflictException or InvalidRequestException ("The resource changed concurrently"); a retry succeeds. No request answers 5xx and nothing is written partly.
- Tag keys starting with `aws:` are accepted on CreateUser and TagResource. The model gives `TagKey` no pattern, and whether AWS refuses such keys for Transfer Family was not verified.

## Verification

- Go: `go test -race -count=1 -run 'TestTransfer' ./internal/aws/catalog/`.
- Catalog fixture through boto3 and the built binary: `test/e2e/catalog_fixtures/transfer.json`, run by `test/e2e/aws_catalog_fixtures.py transfer` (part of `make e2e` through `test/e2e/check.py`).
- `go test -run TestTransferSFTP ./internal/server/` signs in with a Go SSH client and covers the sign-in, the order of writes, mappings, roles and session policies, a restart and the end of a login.
- `test/e2e/transfer_sftp.py` drives the SFTP endpoint of the built binary with boto3, paramiko and, when it is installed, the OpenSSH `sftp` client. It is run by hand.
- `test/e2e/transfer_users.py` drives users, keys, accesses, paging, a restart, a second team and the 501 refusals through boto3. No CI step runs it; it is run by hand.
- Console: the catalog's Users and Accesses tabs list, show, create, edit and delete through ten of the twelve operations (all but ImportSshPublicKey and DeleteSshPublicKey), per server, and the server detail page lists the server's users and accesses read-only, following every NextToken (`tools/console/test/transfer-principals.test.mjs`). Checked by hand in Chromium at 1440x960 and 390x844 against the built binary: both lists with 120 users, a user detail page and a user created through the form. The edit and delete forms were not driven in a browser. SSH public keys have no console form; use an SDK.
- Finite model `formal/TransferServerPrincipals.tla` with 17 mutants. It is bounded model checking of an abstraction, not a proof of the Go code, and does not model the SFTP endpoint.
