# AWS re:Post Private access and channel questions

The simulator stores private re:Post spaces and channels in each team's database, together with the administrators and roles granted on them. An optional local board lets mapped participants read and ask questions in their channels. It uses the stored grants and the existing simulator login. [AWS re:Post Private](https://docs.aws.amazon.com/repostprivate/latest/adminguide/what-is.html)

AWS ends support for re:Post Private on June 30, 2027 and announced it on June 30, 2026 ([services in sunset](https://docs.aws.amazon.com/general/latest/gr/sunset_services.html)). The service is available until then, so the simulator serves it without a notice in its API.

## Read and post as a member

Run the simulator with a separate database and token file per team. To enable
the local question board, bind each participant principal to a single
accessor ID. For example, start a team with two local participants.

```sh
dist/tenkacloud-simulator --listen 127.0.0.1:4566 --state ./team.sqlite \
  --token-file ./team-token --repostspace-member alice=user-1 \
  --repostspace-member bob=user-2
```

1. As the operator, use **AWS service catalog** → **AWS re:Post Private** or the
   boto3 client to create a space and a channel. Select the same Region in both
   the management and member consoles.
2. Grant `user-1` the space role `EXPERT` and the channel role `ASKER`.
   Register `user-2` as a space administrator and grant that ID the channel
   role `EXPERT`.
3. Use the operator's `POST /_simulator/v1/access` to issue a participant
   token for each principal, for example with `{"Principal":"alice"}`.
   In separate browser sessions sign in as each participant and open
   `/_simulator/console/#/repostspace-member`. Selecting Alice's exercise
   identity from an operator session cannot open her board.
4. As Alice, post a question. Bob can read it. He cannot write a question
   without the channel's `ASKER` role and cannot delete Alice's question.
   Open **Member API reference** to make the same requests in Scalar.
5. Revoke Alice's channel role through the management API. Requests to
   that channel now return 403. Refresh the member view to clear the
   previously displayed content. Removing Bob's space administrator entry
   hides the space from him if he holds no other space grant.
6. Delete the space through the management API to remove its channels
   and their questions together. A failed deletion rolls back all three.

These are local exercise rules for [channel membership](https://docs.aws.amazon.com/repostprivate/latest/caguide/manage-channel-users.html)
and [asking a question](https://docs.aws.amazon.com/repostprivate/latest/userguide/ask-question.html).
The public AWS management API has no question routes. There is no
Identity Center sign-in, directory synchronization, user invitation,
group expansion, answer generation, moderation or support case creation.
The operator supplies the bindings, and the caller's authenticated
participant credential supplies the principal. No accessor ID in a
member request can select another author.

- Each database accepts up to 1,000 distinct one-to-one bindings over its
  lifetime. Principal names use 1–64 letters, digits, hyphens or underscores.
  The reserved operator name is refused. Mapped accessor IDs follow the bounds
  below and cannot contain `=`. Removing a flag disables access on restart.
  Restoring the same pair re-enables evaluation against the stored roles.
  Trying to reassign either half of a pair fails startup. Without any flag
  the local member endpoints are disabled.
- A space role or an entry in `userAdmins` makes a space visible. A channel
  additionally requires a role in that channel. A space role alone reveals
  no channel list entries or content. A channel role alone reveals no space.
  Neither membership nor authorship grants management permissions.
- The server reads roles in the same SQLite transaction as each question
  operation. A revoke applies to subsequent requests. Previously rendered
  text remains visible until refresh or navigation. Channel role records
  survive a space role change, so restoring the space grant can restore
  access. Revoke the channel grants separately for permanent removal.
- All four local routes use the authenticated participant cookie or
  `X-Simulator-Token`. No SigV4 signature applies to these local requests.
  In the table, `S` means `/_simulator/v1/repostspace/{region}/spaces`
  and `Q` means `S/{spaceId}/channels/{channelId}/questions`.

| Member request | Result |
| --- | --- |
| GET `S` | 200. The member's spaces with only the visible channels and a `canAsk` flag. |
| GET `Q` | 200. The complete list, newest first, with an author-specific `canDelete` flag. |
| POST `Q` | 201. Channel `ASKER` only. Send JSON strings `title` (1–160 characters) and `body` (1–4,000). |
| DELETE `Q/{questionId}` | 204. Only the author while still entitled to read that channel. |

Use nonblank Unicode text. Titles must fit on one line. Control characters
except a line feed in the body, malformed Unicode and the replacement
character are refused. A post is limited to 64 KiB of JSON. Each channel
holds up to 50 questions and returns 409 at capacity. Invalid input returns
400. The existing authentication perimeter returns 401 for missing or
foreign tokens. A member without access gets 403 even if the requested
channel does not exist. A member who can read a channel gets 404 for a
missing question. Question creation has no idempotency token. After an
uncertain response, read the channel before retrying.

## Native management contract

The SDK uses REST JSON and signing name `repostspace`. The table lists
the required inputs for each supported operation in botocore 1.41.6.

| Official operation | Required inputs |
| --- | --- |
| [CreateSpace](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_CreateSpace.html) | name, subdomain, tier |
| [GetSpace](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_GetSpace.html) | spaceId |
| [ListSpaces](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_ListSpaces.html) | None |
| [UpdateSpace](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_UpdateSpace.html) | spaceId |
| [DeleteSpace](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_DeleteSpace.html) | spaceId |
| [CreateChannel](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_CreateChannel.html) | spaceId, channelName |
| [GetChannel](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_GetChannel.html) | spaceId, channelId |
| [UpdateChannel](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_UpdateChannel.html) | spaceId, channelId, channelName |
| [ListChannels](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_ListChannels.html) | spaceId |
| [RegisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_RegisterAdmin.html) | spaceId, adminId |
| [DeregisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_DeregisterAdmin.html) | spaceId, adminId |
| [BatchAddRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddRole.html) | spaceId, accessorIds, role |
| [BatchRemoveRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchRemoveRole.html) | spaceId, accessorIds, role |
| [BatchAddChannelRoleToAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddChannelRoleToAccessors.html) | spaceId, channelId, accessorIds, channelRole |
| [BatchRemoveChannelRoleFromAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchRemoveChannelRoleFromAccessors.html) | spaceId, channelId, accessorIds, channelRole |
| [TagResource](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_TagResource.html) | resourceArn, tags |
| [UntagResource](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_UntagResource.html) | resourceArn, tagKeys |
| [ListTagsForResource](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_ListTagsForResource.html) | resourceArn |

`ListSpaces` and `ListChannels` accept `maxResults` from 1 to 100 and
`nextToken`. The operations do not accept client idempotency tokens.
An unauthorized management action returns `AccessDeniedException`.
Missing resources return `ResourceNotFoundException`. An invalid grant
returns `ValidationException`. No extra AWS service runs for a question.
The existing local IAM implementation evaluates the management policies.
A customer role is optional, and the simulator checks permission to pass
it without assuming it. The simulator does not use the supplied KMS key
to encrypt local questions. Use synthetic data only.

## Administer a space

1. Create a space with `CreateSpace` and a channel with `CreateChannel`.
2. `RegisterAdmin` and `DeregisterAdmin` add or remove one administrator ID. `GetSpace` lists the IDs in `userAdmins`.
3. `BatchAddRole` and `BatchRemoveRole` grant or revoke one of `EXPERT`, `MODERATOR`, `ADMINISTRATOR` and `SUPPORTREQUESTOR` for up to 1000 accessor IDs. `GetSpace` lists them in `roles`.
4. `BatchAddChannelRoleToAccessors` and `BatchRemoveChannelRoleFromAccessors` do the same in a channel with `ASKER`, `EXPERT`, `MODERATOR` and `SUPPORTREQUESTOR`. `GetChannel` lists them in `channelRoles`.

The Console shows the administrators and roles of a space under **Administrators** and **Roles** on its detail page, and the roles of a channel under **Roles** on the detail page of the channel. Both call the same routes. The Scalar reference serves them at the same REST endpoint. Official API pages: [RegisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_RegisterAdmin.html), [BatchAddRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddRole.html), [BatchAddChannelRoleToAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddChannelRoleToAccessors.html).

## What decides who may read or administer a space

The management API evaluates the exercise identity through IAM before disclosing or changing a space.

- Every operation is evaluated as `repostspace:<Operation>` on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID` (`space/*` for `ListSpaces`), the only resource type in the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_repostspace.html). An identity allowed on one space cannot read or administer another space, and a denied caller receives `AccessDeniedException` whether or not the space exists.
- The channel operations, including the channel role operations, are evaluated on the ARN of the space too. A policy therefore cannot tell the channels of one space apart. A channel that belongs to another space or Region is `ResourceNotFoundException`.
- A caller who sends `roleArn` to `CreateSpace` or `UpdateSpace` also needs `iam:PassRole` on that role, and one who sends tags to `CreateSpace` needs `repostspace:TagResource`. The condition key `iam:PassedToService` is not evaluated.
- Roles on the board are independent of a participant's IAM grants. The mapping is local to the team database. An IAM allow on the management API cannot substitute for a channel role, and holding that role cannot substitute for an IAM allow.

## Limits

- At most 3 spaces exist per Region, the [official quota](https://docs.aws.amazon.com/repostprivate/latest/caguide/quotas.html). At most 20 channels exist per space, a bound of the simulator. The `ServiceQuotaExceededException` names the resource and the service, but not the `quotaCode` that the model requires, because the quotas page gives no code.
- Administrator and accessor IDs are 1 to 128 characters without white space or control characters, and not `.` or `..`. At most 100 administrators per space and 1000 accessors per space or channel hold a role. One record of a space or channel holds at most 64 KiB. With IDs of 47 characters, the longest that the model of the Identity Store allows, about 900 accessors with one role each fit, and fewer with more roles. These are simulator bounds. Exceeding one returns `ValidationException`, and a batch that would pass a bound is refused as a whole.
- The [administrator guide](https://docs.aws.amazon.com/repostprivate/latest/caguide/manage-channel-users.html) adds only users and groups of the private re:Post to its channels, and takes one that is removed from the private re:Post out of all its channels. The management API accepts arbitrary accessor IDs and retains channel roles after space role changes. The board checks the current grants at both levels. Membership without a role or administrator entry cannot be represented on the board.
- The simulator serves re:Post Private in us-east-1, us-west-2, eu-west-1 and ap-northeast-1, including Regions where AWS has [no endpoint](https://docs.aws.amazon.com/general/latest/gr/repostprivate.html), such as `ap-northeast-1`.
- A change to the same space or channel record between the read and the write refuses the call and changes nothing. The error is `ValidationException`, because the pinned model declares no `ConflictException` for these operations.
- The simulator has no identity store, so it cannot tell a user from a group. Every administrator is reported in `userAdmins`, `groupAdmins` is never reported, `userCount` stays 0 on spaces, and `userCount` and `groupCount` stay 0 on channels, which report them only through `ListChannels` (`ChannelData`): they are not derived from `roles` or `channelRoles`, because users and groups cannot be told apart. Registering an administrator does not grant the `ADMINISTRATOR` role.
- Granting a role already held, removing a role not held, registering an administrator twice and deregistering one that is not registered succeed. The model defines `BatchError` but lists no error code values and the simulator cannot resolve accessor IDs, so the batch operations report no per-accessor error: every requested ID, including one that no identity resolves, is returned as updated and `errors` is empty. How the service reports these cases is unverified.
- Access records are accepted while a space is still `CREATING`; the service documentation neither allows nor forbids this. They survive a restart, stay inside their Region and are deleted with the space.
- [SendInvites](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_SendInvites.html) sends email. The simulator sends none, stores no invitation and reports no delivery, so it returns `UnknownOperationException` with HTTP 501. There is no `DeleteChannel` operation in the pinned model.

## Checks

- `test/e2e/repostspace_access.py` (SDK) and `test/e2e/repostspace_console.py` (browser) drive the built simulator. `test/e2e/service_scripts.py` starts both in the `service-scripts` job, which runs only when a person starts the workflow.
- The browser script grants and revokes a channel role, a space role and an administrator at 1440 and 390 pixels, reads each change back with the SDK, sends `GetChannel` from the Scalar reference, grants a role as an identity that a policy denies, and reads the roles again after a restart.
- [Member acceptance](../test/e2e/repostspace_member.py) grants and revokes roles via boto3, exercises posting and deletion in the participant console and reads the memberships from Scalar. It also verifies cross-team refusal and restart. [The finite model](../formal/RePostMemberQuestions.tla) checks a single question slot and two participants.
