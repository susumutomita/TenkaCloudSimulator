# AWS re:Post Private access records

The simulator stores private re:Post spaces and channels in each team's database, together with the administrators and roles granted on them. No private re:Post site, domain, sign-in, IAM Identity Center application, question or answer exists. [AWS re:Post Private](https://docs.aws.amazon.com/repostprivate/latest/adminguide/what-is.html)

## Administer a space

1. Create a space with `CreateSpace` and a channel with `CreateChannel`.
2. `RegisterAdmin` and `DeregisterAdmin` add or remove one administrator ID. `GetSpace` lists the IDs in `userAdmins`.
3. `BatchAddRole` and `BatchRemoveRole` grant or revoke one of `EXPERT`, `MODERATOR`, `ADMINISTRATOR` and `SUPPORTREQUESTOR` for up to 1000 accessor IDs. `GetSpace` lists them in `roles`.
4. `BatchAddChannelRoleToAccessors` and `BatchRemoveChannelRoleFromAccessors` do the same in a channel with `ASKER`, `EXPERT`, `MODERATOR` and `SUPPORTREQUESTOR`. `GetChannel` lists them in `channelRoles`.

The Console shows the administrators and roles of a space under **Administrators** and **Roles** on its detail page and calls the same routes. The Scalar reference serves them at the same REST endpoint. Official API pages: [RegisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_RegisterAdmin.html), [BatchAddRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddRole.html), [BatchAddChannelRoleToAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddChannelRoleToAccessors.html).

## What decides who may read or administer a space

The boundary that is enforced is IAM evaluation of the calling exercise identity, before anything about the space is disclosed and before anything changes:

- Space operations and the administrator and space role operations are evaluated as `repostspace:<Operation>` on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID`. An identity allowed on one space cannot read or administer another space, and a denied caller receives `AccessDeniedException` whether or not the space exists.
- Channel operations, including the channel role operations, are evaluated on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID/channel/CHANNEL_ID`. This channel ARN is a simulator convention. A channel that belongs to another space or Region is `ResourceNotFoundException`.
- The stored administrators and roles do not decide what a caller may do. They are IAM Identity Center user and group IDs, and no local identity maps to them, and the official API has no operation whose result depends on membership. A membership boundary, in the sense of roles deciding who may read or administer a space, is therefore not demonstrated and cannot be shown truthfully with local means. A refused call changes nothing.

## Limits

- Administrator and accessor IDs are 1 to 128 characters without white space or control characters, at most 100 administrators per space and 1000 accessors per space or channel hold a role. These are simulator bounds. Exceeding one returns `ValidationException`, and a batch that would pass the accessor limit is refused as a whole.
- A change to the same space or channel record between the read and the write refuses the call and changes nothing. The error is `ValidationException`, because the pinned model declares no `ConflictException` for these operations.
- The simulator has no identity store, so it cannot tell a user from a group. Every administrator is reported in `userAdmins`, `groupAdmins` is never reported, `userCount` stays 0 on spaces, and `userCount` and `groupCount` stay 0 on channels, which report them only through `ListChannels` (`ChannelData`): they are not derived from `roles` or `channelRoles`, because users and groups cannot be told apart. Registering an administrator does not grant the `ADMINISTRATOR` role.
- Granting a role already held, removing a role not held, registering an administrator twice and deregistering one that is not registered succeed. The model defines `BatchError` but lists no error code values and the simulator cannot resolve accessor IDs, so the batch operations report no per-accessor error: every requested ID, including one that no identity resolves, is returned as updated and `errors` is empty. How the service reports these cases is unverified.
- Access records are accepted while a space is still `CREATING`; the service documentation neither allows nor forbids this. They survive a restart, stay inside their Region and are deleted with the space.
- `SendInvites` sends email. The simulator sends none, stores no invitation and reports no delivery, so it returns `UnknownOperationException` with HTTP 501. There is no `DeleteChannel` operation in the pinned model.

## Not done for issue 121

The change closes the issue only in part. The issue's P2 asks for the following, which this change does not provide:

- The Console panel covers administrators and space roles only. It has no channel role operations.
- No browser check of the panel at desktop and mobile width, and no Scalar Send, was run.
- `make e2e` was not run, and `test/e2e/repostspace_access.py` is not wired into any CI step; it was run by hand against the built binary.
- Nothing shows that a role decides what a caller may do, for the reasons given above.
