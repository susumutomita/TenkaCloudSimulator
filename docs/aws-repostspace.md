# AWS re:Post Private access records

The simulator stores private re:Post spaces and channels in each team's database, together with the administrators and roles granted on them. No private re:Post site, domain, sign-in, IAM Identity Center application, question or answer exists. [AWS re:Post Private](https://docs.aws.amazon.com/repostprivate/latest/adminguide/what-is.html)

## Administer a space

1. Create a space with `CreateSpace` and a channel with `CreateChannel`.
2. `RegisterAdmin` and `DeregisterAdmin` add or remove one administrator ID. `GetSpace` lists the IDs in `userAdmins`.
3. `BatchAddRole` and `BatchRemoveRole` grant or revoke one of `EXPERT`, `MODERATOR`, `ADMINISTRATOR` and `SUPPORTREQUESTOR` for up to 1000 accessor IDs. `GetSpace` lists them in `roles`.
4. `BatchAddChannelRoleToAccessors` and `BatchRemoveChannelRoleFromAccessors` do the same in a channel with `ASKER`, `EXPERT`, `MODERATOR` and `SUPPORTREQUESTOR`. `GetChannel` lists them in `channelRoles`.

The Console shows the administrators and roles of a space under **Administrators** and **Roles** on its detail page and calls the same routes. The Scalar reference serves them at the same REST endpoint. Official API pages: [RegisterAdmin](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_RegisterAdmin.html), [BatchAddRole](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddRole.html), [BatchAddChannelRoleToAccessors](https://docs.aws.amazon.com/repostprivate/latest/APIReference/API_BatchAddChannelRoleToAccessors.html).

## What decides who may read or administer a space

The boundary that is enforced is IAM evaluation of the calling exercise identity, before the space is read and before anything changes:

- Space operations and the administrator and space role operations are evaluated as `repostspace:<Operation>` on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID`. An identity allowed on one space cannot read or administer another space, and a denied caller receives `AccessDeniedException` whether or not the space exists.
- Channel operations, including the channel role operations, are evaluated on `arn:aws:repostspace:REGION:ACCOUNT:space/SPACE_ID/channel/CHANNEL_ID`. This channel ARN is a simulator convention. A channel that belongs to another space or Region is `ResourceNotFoundException`.
- The stored administrators and roles do not decide what a caller may do. They are IAM Identity Center user and group IDs, and no local identity maps to them. A refused call changes nothing.

## Limits

- Administrator and accessor IDs are 1 to 128 characters without white space or control characters, at most 100 administrators per space and 1000 accessors per space or channel hold a role. These are simulator bounds. Exceeding one returns `ValidationException`.
- The simulator has no identity store, so it cannot tell a user from a group. Every administrator is reported in `userAdmins`, `groupAdmins` is never reported, and `userCount` and `groupCount` stay 0. Registering an administrator does not grant the `ADMINISTRATOR` role.
- Granting a role already held, removing a role not held, registering an administrator twice and deregistering one that is not registered succeed. The batch operations report every requested accessor as updated and an empty `errors` list. How the service reports these cases is unverified.
- Access records are accepted while a space is still `CREATING`; the service documentation neither allows nor forbids this. They survive a restart, stay inside their Region and are deleted with the space.
- `SendInvites` sends email. The simulator sends none, stores no invitation and reports no delivery, so it returns `UnknownOperationException` with HTTP 501. There is no `DeleteChannel` operation in the pinned model.
