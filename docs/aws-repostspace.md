# AWS re:Post Private access records

The simulator stores private re:Post spaces and channels in each team's database, together with the administrators and roles granted on them. No private re:Post site, domain, sign-in, IAM Identity Center application, question or answer exists. [AWS re:Post Private](https://docs.aws.amazon.com/repostprivate/latest/adminguide/what-is.html)

AWS ends support for re:Post Private on June 30, 2027 and announced it on June 30, 2026 ([services in sunset](https://docs.aws.amazon.com/general/latest/gr/sunset_services.html)). The service is available until then, so the simulator serves it without a notice in its API.

## Administer a space

1. Create a space with `CreateSpace` and a channel with `CreateChannel`.
2. `RegisterAdmin` and `DeregisterAdmin` add or remove one administrator ID. `GetSpace` lists the IDs in `userAdmins`.
3. `BatchAddRole` and `BatchRemoveRole` grant or revoke one of `EXPERT`, `MODERATOR`, `ADMINISTRATOR` and `SUPPORTREQUESTOR` for up to 1000 accessor IDs. `GetSpace` lists them in `roles`.
4. `BatchAddChannelRoleToAccessors` and `BatchRemoveChannelRoleFromAccessors` do the same in a channel with `ASKER`, `EXPERT`, `MODERATOR` and `SUPPORTREQUESTOR`. `GetChannel` lists them in `channelRoles`.

The Console shows the administrators and roles of a space under **Administrators** and **Roles** on its detail page, and the roles of a channel under **Roles** on the detail page of the channel. Both call the same routes. The Scalar reference serves them at the same REST endpoint. Official API pages: [RegisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_RegisterAdmin.html), [BatchAddRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddRole.html), [BatchAddChannelRoleToAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddChannelRoleToAccessors.html).

## What decides who may read or administer a space

The boundary that is enforced is IAM evaluation of the calling exercise identity, before anything about the space is disclosed and before anything changes:

- Every operation is evaluated as `repostspace:<Operation>` on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID` (`space/*` for `ListSpaces`), the only resource type in the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_repostspace.html). An identity allowed on one space cannot read or administer another space, and a denied caller receives `AccessDeniedException` whether or not the space exists.
- The channel operations, including the channel role operations, are evaluated on the ARN of the space too. A policy therefore cannot tell the channels of one space apart. A channel that belongs to another space or Region is `ResourceNotFoundException`.
- A caller who sends `roleArn` to `CreateSpace` or `UpdateSpace` also needs `iam:PassRole` on that role, and one who sends tags to `CreateSpace` needs `repostspace:TagResource`. The condition key `iam:PassedToService` is not evaluated.
- The stored administrators and roles do not decide what a caller may do. They are IAM Identity Center user and group IDs, and no local identity maps to them. They act inside the private re:Post site, which does not exist here. A membership boundary, in the sense of roles deciding who may read or administer a space, is therefore not demonstrated. A refused call changes nothing.

## Limits

- At most 3 spaces exist per Region, the [official quota](https://docs.aws.amazon.com/repostprivate/latest/caguide/quotas.html). At most 20 channels exist per space, a bound of the simulator. The `ServiceQuotaExceededException` names the resource and the service, but not the `quotaCode` that the model requires, because the quotas page gives no code.
- Administrator and accessor IDs are 1 to 128 characters without white space or control characters, and not `.` or `..`. At most 100 administrators per space and 1000 accessors per space or channel hold a role. One record of a space or channel holds at most 64 KiB. With IDs of 47 characters, the longest that the model of the Identity Store allows, about 900 accessors with one role each fit, and fewer with more roles. These are simulator bounds. Exceeding one returns `ValidationException`, and a batch that would pass a bound is refused as a whole.
- The [administrator guide](https://docs.aws.amazon.com/repostprivate/latest/caguide/manage-channel-users.html) adds only users and groups of the private re:Post to its channels, and takes one that is removed from the private re:Post out of all its channels. The simulator does neither: a channel accepts any ID, and channel roles stay when the space roles go. No operation tells it who is a member, and a member may hold no role.
- The simulator serves re:Post Private in each of its Regions, also where AWS has [no endpoint](https://docs.aws.amazon.com/general/latest/gr/repostprivate.html), such as `ap-northeast-1`.
- A change to the same space or channel record between the read and the write refuses the call and changes nothing. The error is `ValidationException`, because the pinned model declares no `ConflictException` for these operations.
- The simulator has no identity store, so it cannot tell a user from a group. Every administrator is reported in `userAdmins`, `groupAdmins` is never reported, `userCount` stays 0 on spaces, and `userCount` and `groupCount` stay 0 on channels, which report them only through `ListChannels` (`ChannelData`): they are not derived from `roles` or `channelRoles`, because users and groups cannot be told apart. Registering an administrator does not grant the `ADMINISTRATOR` role.
- Granting a role already held, removing a role not held, registering an administrator twice and deregistering one that is not registered succeed. The model defines `BatchError` but lists no error code values and the simulator cannot resolve accessor IDs, so the batch operations report no per-accessor error: every requested ID, including one that no identity resolves, is returned as updated and `errors` is empty. How the service reports these cases is unverified.
- Access records are accepted while a space is still `CREATING`; the service documentation neither allows nor forbids this. They survive a restart, stay inside their Region and are deleted with the space.
- `SendInvites` sends email. The simulator sends none, stores no invitation and reports no delivery, so it returns `UnknownOperationException` with HTTP 501. There is no `DeleteChannel` operation in the pinned model.

## Checks

- `test/e2e/repostspace_access.py` (SDK) and `test/e2e/repostspace_console.py` (browser) drive the built simulator. `test/e2e/service_scripts.py` starts both in the `service-scripts` job, which runs only when a person starts the workflow.
- The browser script grants and revokes a channel role, a space role and an administrator at 1440 and 390 pixels, reads each change back with the SDK, sends `GetChannel` from the Scalar reference, grants a role as an identity that a policy denies, and reads the roles again after a restart.

## Not done for issue 121

The issue asks to demonstrate membership boundaries. This is not done: nothing shows that a role or a membership decides what a caller may do. The accessors sign in to the private re:Post site through IAM Identity Center, and the simulator has neither. The public API can only record who holds a role.
