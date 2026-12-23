# Amazon WorkMail

The simulator keeps Amazon WorkMail organizations, their users and the mailbox metadata of those users in each team's SQLite database. No mail service runs: nothing is received, stored, sent or delivered, and no SMTP, IMAP, EWS or ActiveSync endpoint exists. A mailbox is its state, its address and its quota, and its size is always 0 MB. The service is regional: every Region keeps its own organizations and users, and a team's process, database and token authority are its own.

The behaviour below follows the pinned botocore 1.41.6 model, the [Amazon WorkMail API reference](https://docs.aws.amazon.com/workmail/latest/APIReference/Welcome.html), the administrator guide pages "Creating an organization" and "Amazon WorkMail quotas", and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/workmail/workmail.json). Where those pages do not decide a case, this page says so.

## End of support

The page "Amazon WorkMail end of support" states that AWS ends support for WorkMail on March 31, 2027 and stopped accepting new customers on April 30, 2026; existing customers keep using it until the end of support. The simulator does not enforce either date.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Organizations | CreateOrganization, DescribeOrganization, ListOrganizations, DeleteOrganization | A new organization is `Active` at once, with `CompletedDate` set to its creation time, and reports `DefaultMailDomain` `<alias in lower case>.awsapps.com`, the format the administrator guide gives for the free test domain. AWS documents the states (Requested, Validating, Creating, Active, Failed, Impaired, Inactive) but not how long creation takes. `DirectoryId`, `DirectoryType` and `MigrationAdmin` are not reported: an organization uses the simulator's user table, not the directories of AWS Directory Service. CreateOrganization refuses an `Alias` that is not runs of letters and digits joined by single hyphens, or that starts with `d-` (`InvalidParameterException`). This is the model's `OrganizationName` pattern, checked by hand because its lookahead does not compile in Go. The pattern has no end anchor, but the simulator requires the whole alias to match; this was not verified against AWS. DeleteOrganization deletes the organization's users and the other records it owns. |
| Users | CreateUser, DescribeUser, ListUsers, UpdateUser, DeleteUser | See below. |
| Mailboxes | RegisterToWorkMail, DeregisterFromWorkMail, GetMailboxDetails, UpdateMailboxQuota | See below. |
| Access and configuration | impersonation roles, mobile device access rules, access control rules, availability configurations | Stored records, unchanged by this page. |
| Tags | TagResource, UntagResource, ListTagsForResource | Organizations only, by ARN. |

Every other official operation returns `UnknownOperationException` with HTTP 501: groups, resources, aliases, mail domains, mailbox permissions and exports, delegates, retention policies, passwords and personal access tokens, identity provider and Identity Center configuration, and the effect and test operations.

### Users

- A new user has a UUID `UserId`, state `DISABLED` (the RegisterToWorkMail reference registers "an existing and disabled user") and role `USER` unless `Role` is given. The CreateUser reference says the `SYSTEM_USER` and `RESOURCE` roles cannot be passed; CreateUser and UpdateUser refuse them with `InvalidParameterException`.
- `Password` is refused with `InvalidParameterException`: the simulator never stores a password. A non-empty `IdentityProviderUserId` is refused the same way, because no IAM Identity Center configuration exists; UpdateUser accepts an empty one.
- Control characters in a stored text member are refused with `InvalidParameterException`.
- Names are unique per organization and compared exactly (`NameAvailabilityException`). The reference does not say whether the comparison ignores case. `ReservedNameException` is never returned: the reference does not list the reserved names.
- Users are looked up by `UserId`, by user name (exactly) or by email address (case-insensitively), the identifier forms the references document. DeleteUser documents only the ID and the name; since only an enabled user has an address and DeleteUser refuses enabled users, the address form never selects a user to delete.
- DeleteUser requires state `DISABLED` (`EntityStateException`) and removes the user. Deleting a user that does not exist changes nothing and succeeds, because DeleteUser declares no not-found error.
- At most 1,000 users exist per organization, the default quota on the quotas page; CreateUser beyond it is refused with `InvalidParameterException`.

### Mailboxes

- RegisterToWorkMail (the console's Enable) enables a `DISABLED` user. The address must be on the organization's mail domain (`MailDomainNotFoundException`) and not held by another user (`EmailAddressInUseException`). Domains and addresses are compared case-insensitively; this is the simulator's choice, the reference states no rule. An `ENABLED` user is refused with `EntityAlreadyRegisteredException` and nothing changes: the reference says the operation "performs no change" for an enabled user and lists that error. It sets `EnabledDate` and `MailboxProvisionedDate` and clears the disable dates.
- DeregisterFromWorkMail (the console's Disable) disables an `ENABLED` user (`EntityStateException` otherwise), sets `DisabledDate` and `MailboxDeprovisionedDate` and releases the address, which another user can then take. The reference's 30-day mailbox retention has nothing to keep, because no mail is stored; the quota is kept and applies again after a new Enable.
- GetMailboxDetails reports `MailboxSize` 0 and `MailboxQuota`, 51,200 MB until changed: the quotas page gives 50 GB as the maximum mailbox size, taken as 51,200 MB. A user without a mailbox answers `EntityNotFoundException`, the only entity error the operation declares.
- UpdateMailboxQuota sets the quota from 1 to 51,200 MB (`InvalidParameterException` above); a user without a mailbox answers `EntityStateException`.

## Lists and pagination

ListUsers returns users in creation order. A page holds at most `MaxResults` (1 to 100) and 100 without it; the default is the simulator's choice. `NextToken` is bound to the organization, Region and filters that issued it, and a token from another request is refused with `InvalidParameterException`. The prefix filters (`UsernamePrefix`, `DisplayNamePrefix`, `PrimaryEmailPrefix`) compare case-sensitively, `State` keeps users in that state, the filters combine with AND, and `IdentityProviderUserIdPrefix` matches no user.

## Authorization

The nine user and mailbox operations check exactly their own `workmail:` action, the only action the service authorization reference lists for each, on the organization ARN (`arn:aws:workmail:<region>:<account>:organization/<id>`), the only resource it lists. The ARN is formed from `OrganizationId` before anything is read, so a denied caller gets `AccessDeniedException` (HTTP 403, as the Common Errors page states) whether or not the organization or the user exists. Then the organization must exist in the Region (`OrganizationNotFoundException`) and be `Active` (`OrganizationStateException`). A refused call changes nothing.

## Earlier versions

An organization stored by an earlier release stays in state `Creating`, as stored, with no mail domain. Its users cannot be managed (`OrganizationStateException`), and it can still be described and deleted. Nothing is written at start-up.

## Console and checks

Open **AWS service catalog** and select **Amazon WorkMail**. The **WorkMail users** panel takes an organization ID, lists its users through ListUsers (following every `NextToken`), creates a user, and for the selected user enables or disables the mailbox, reads and sets the quota, or deletes the user. The list, the mailbox and the last change each keep their own error; loading another organization or selecting another user drops answers for the previous one, and the selection cannot move while a change runs.

- `test/e2e/aws_catalog_fixtures.py workmail` runs the catalog fixture, including a user's mailbox across a restart.
- `test/e2e/workmail_mailboxes.py` drives users and mailboxes with boto3 against the built binary: paging, a participant with a narrowed policy and an explicit deny, a second team with its own process, database and token, a client that disconnects in the middle of a request body, and a restart.
- `test/e2e/workmail_console.py` drives the panel at 1440x960 and 390x844 and a Scalar Send of ListUsers, and reads the same state back with boto3.

These scripts are run by hand; no CI step runs them. `formal/WorkMailMailboxes.tla` is a bounded model of address ownership, the delete rule, the refusal frame, the organization gate and authorization before disclosure; it is not a proof of the implementation.
