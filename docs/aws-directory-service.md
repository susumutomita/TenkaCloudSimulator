# AWS Directory Service

The simulator records AWS Managed Microsoft AD directories, the trusts between them, and their users, groups and memberships (AWS Directory Service Data). Each team keeps them in its SQLite database, and nothing leaves the process. Shapes and errors come from the pinned botocore 1.41.6 models `ds` and `ds-data`.

**No domain controller runs.** The simulator serves no LDAP, Kerberos, DNS or SMB, so nothing can join a domain, sign in, or query a directory other than through the operations below. DescribeDirectories says so in `StageReason` and leaves out `DnsIpAddrs`, `SecurityGroupId`, `AccessUrl`, `OsVersion` and `DesiredNumberOfDomainControllers`.

## Directories and trusts (`ds`)

Every operation is authorized on `arn:aws:ds:<region>:<account>:directory/<directory ID>`, except those marked `*`.

| Operation | IAM action | Behaviour |
| --- | --- | --- |
| [CreateMicrosoftAD](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_CreateMicrosoftAD.html) | `ds:CreateMicrosoftAD` on `*`, `ds:AddTagsToResource` with `Tags` | Checks in native EC2 that the two subnets exist, are in `VpcId` and are in different Availability Zones. The directory is `Active` at once and has one enabled user, `Admin`. |
| [DescribeDirectories](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DescribeDirectories.html) | `ds:DescribeDirectories` on `*` | Lists directories, or those in `DirectoryIds`. |
| [DeleteDirectory](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DeleteDirectory.html) | `ds:DeleteDirectory` | Deletes the directory with its trusts, users, groups and memberships in one transaction. The trust that another directory holds with it stays, and fails its next verification. |
| [CreateAlias](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_CreateAlias.html) | `ds:CreateAlias` | Sets the alias once. It stays reserved in every Region after the directory is deleted. |
| [AddTagsToResource](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_AddTagsToResource.html), [RemoveTagsFromResource](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_RemoveTagsFromResource.html), [ListTagsForResource](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_ListTagsForResource.html) | the action of the same name | Tags of a directory; `ResourceId` is the directory ID. |
| [CreateTrust](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_CreateTrust.html) | `ds:CreateTrust` | Records this directory's side of a trust in the state `Created`. A directory holds one trust for each remote domain. |
| [DescribeTrusts](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DescribeTrusts.html) | `ds:DescribeTrusts` on `*` | Filters by `DirectoryId` and `TrustIds`. |
| [VerifyTrust](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_VerifyTrust.html) | `ds:VerifyTrust` | Compares the two sides, as described below. |
| [DeleteTrust](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DeleteTrust.html) | `ds:DeleteTrust` | Deletes this directory's side. `DeleteAssociatedConditionalForwarder` true is refused. |
| [EnableDirectoryDataAccess](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_EnableDirectoryDataAccess.html), [DisableDirectoryDataAccess](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DisableDirectoryDataAccess.html), [DescribeDirectoryDataAccess](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_DescribeDirectoryDataAccess.html) | the action of the same name | Switches the `ds-data` operations on and off. The change is immediate. |
| [ResetUserPassword](https://docs.aws.amazon.com/directoryservice/latest/devguide/API_ResetUserPassword.html) | `ds:ResetUserPassword` | Checks the password and enables the user. |

### How a trust is verified

VerifyTrust answers `Verified` only when all of these are true:

- A directory of this simulator, in any Region, has the remote domain name and holds a trust with this directory's domain.
- The directions complement each other: `One-Way: Outgoing` with `One-Way: Incoming`, or `Two-Way` with `Two-Way`.
- Both sides have the same trust type and the same trust password.
- The two NetBIOS names differ.

Otherwise the state is `VerifyFailed`, and `TrustStateReason` says which condition failed. This is the simulator's own comparison of two records, and `TrustStateReason` says so for a verified trust too. A domain outside the simulator never verifies. The state changes only when you call VerifyTrust. AWS cannot verify an incoming trust, so `One-Way: Incoming` answers `UnsupportedOperationException`.

### Passwords

No operation returns a password, and the database never holds one.

- The administrator's password and the passwords of ResetUserPassword are checked against the default domain policy and then dropped. Nothing can sign in with them.
- A trust keeps a PBKDF2-HMAC-SHA256 digest of its password with a random salt and 600,000 iterations. The trusts between the same two domains share the salt so that VerifyTrust can compare them.

## Users, groups and memberships (`ds-data`)

Call EnableDirectoryDataAccess first. Every operation needs `ds:AccessDSData` and the `ds-data` action of its own name, both on the directory. `AccessDeniedException` gives the documented `Reason`: `IAM_AUTH`, `DIRECTORY_AUTH` (no such directory) or `DATA_DISABLED`.

| Operations | Behaviour |
| --- | --- |
| [CreateUser](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_CreateUser.html), [DescribeUser](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_DescribeUser.html), [ListUsers](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_ListUsers.html), [DeleteUser](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_DeleteUser.html) | A new user is disabled until ds ResetUserPassword. Account names are compared without regard to case and are unique across users and groups. |
| [UpdateUser](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_UpdateUser.html), [DisableUser](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_DisableUser.html) | `UpdateType` `ADD` refuses an attribute that has a value, `REMOVE` clears the named attribute, and `REPLACE` (also the default here) sets it. |
| [CreateGroup](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_CreateGroup.html), [DescribeGroup](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_DescribeGroup.html), [ListGroups](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_ListGroups.html), [UpdateGroup](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_UpdateGroup.html), [DeleteGroup](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_DeleteGroup.html) | A new group is `Global` and `Security` unless the request says otherwise. A scope change must keep every existing membership valid. |
| [AddGroupMember](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_AddGroupMember.html), [RemoveGroupMember](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_RemoveGroupMember.html), [ListGroupMembers](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_ListGroupMembers.html), [ListGroupsForMember](https://docs.aws.amazon.com/directoryservicedata/latest/DirectoryServiceDataAPIReference/API_ListGroupsForMember.html) | Direct memberships only. A Global group holds users and Global groups, a Universal group also Universal groups, and a DomainLocal group also DomainLocal groups. |

## Limits

- A Region holds 20 directories, a directory 100 users and 100 groups, and a group 100 members.
- `Edition` is `Enterprise` or `Standard`, and `NetworkType` is `IPv4`.
- CreateMicrosoftAD does not evaluate the caller's EC2 permissions, and EC2 does not know that a directory uses the subnets.
- `Realm` and `MemberRealm` accept the directory's own domain only: accounts of a trusted domain are not read.
- `OtherAttributes` is refused, and `DistinguishedName` is left out.
- The built-in and AWS Delegated groups are not created, so `GroupScope` `BuiltinLocal` is refused.
- `ClientToken` is compared for 8 hours, the documented lifetime, on CreateUser, CreateGroup and AddGroupMember. A repeated request answers `ConflictException` when the account it created is gone, also when another kind of account has taken the name. If an account of the same kind was created again under that name, the answer is that account and its SID. The other operations do not compare it.
- An IAM policy with a `ds-data:*` condition key is refused, so it never grants access without the condition.
- Amazon WorkSpaces and other services of the simulator do not use these directories.

## Not served

These answer HTTP 501 `UnknownOperationException`: Simple AD, AD Connector, hybrid and shared directories, snapshots, further Regions, domain controllers, conditional forwarders, IP routes, LDAPS, RADIUS, client authentication, log forwarding, event topics, schema extensions, settings, single sign-on, UpdateTrust and GetDirectoryLimits, and the ds-data operations SearchUsers and SearchGroups.

IAM actions and resources follow the service authorization references of [Directory Service](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsdirectoryservice.html) and [Directory Service Data](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ds-data.html).
