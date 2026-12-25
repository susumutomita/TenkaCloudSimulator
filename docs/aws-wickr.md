# AWS Wickr

The simulator serves the directory and the settings of AWS Wickr: networks, security groups, users and bots. It is not a messaging service. No Wickr client can connect, so there are no messages, calls, files or devices, and nothing is encrypted. No invitation is sent by e-mail. A new user or bot is pending (status 1) and stays so, and a setting is stored without an effect.

Issue: #99. Model: `wickr` (rest-json) of botocore 1.45.8, because the pinned botocore 1.41.6 does not have it (see [Model-driven AWS catalog](aws-catalog.md)). Code: `internal/aws/catalog/wickr*.go`. A caller needs a boto3 or AWS CLI version that knows Wickr.

## Operations

| Operations | What the simulator does |
| --- | --- |
| CreateNetwork, GetNetwork, ListNetworks, UpdateNetwork, DeleteNetwork | Keep networks with their name, access level and tags. A network starts with the default security group. DeleteNetwork deletes everything in the network. |
| GetNetworkSettings, UpdateNetworkSettings | Keep the settings of a network. The answer has each setting as a name, a type and a text. |
| CreateSecurityGroup, GetSecurityGroup, ListSecurityGroups, ListSecurityGroupUsers, UpdateSecurityGroup, DeleteSecurityGroup | Keep groups and their settings. Members of a deleted group move to the default group. |
| BatchCreateUser, BatchDeleteUser, BatchToggleUserSuspendStatus, BatchLookupUserUname, GetUser, GetUsersCount, ListUsers, UpdateUser | Keep the users of a network. |
| ListDevicesForUser | Always empty: a device appears when a client signs in. |
| CreateBot, GetBot, GetBotsCount, ListBots, UpdateBot, DeleteBot | Keep the records of bots. The password (`challenge`) is checked to be present and is not kept. |
| ListGuestUsers, GetGuestUserHistoryCount, ListBlockedGuestUsers | Always empty: a guest is a user of another network who sent a message to this one. |
| UpdateGuestUser | Answers `ResourceNotFoundError`, because there is no guest. |
| TagResource, UntagResource, ListTagsForResource | Tags of a network. |

Every other operation answers `UnknownOperationException` with HTTP 501. These operations need another party that does not exist here:

- An identity provider: GetOidcInfo, RegisterOidcConfig, RegisterOidcConfigTest.
- A key access server: GetOpentdfConfig, RegisterOpentdfConfig.
- A data retention bot: CreateDataRetentionBot, CreateDataRetentionBotChallenge, DeleteDataRetentionBot, GetDataRetentionBot, GetServerlessDataRetentionResources, PutServerlessDataRetentionResources, RegisterServerlessDataRetentionPortfolio, StartServerlessDataRetentionBotDevice, StopDataRetentionBotDevice, UpdateDataRetention.
- An e-mail or a client: BatchReinviteUser, BatchResetDevicesForUser.

These inputs answer `ValidationError`:

- `enablePremiumFreeTrial` true: there is no billing.
- `encryptionKeyArn`: no customer key encrypts anything.
- `inviteCode`, `inviteCodeTtl` and `codeValidation`: the API reference restricts them to networks under preview.
- The settings `dataRetention` and `enableTrustedDataFormat` true: they need a data retention bot and a key access server.

## Rules and where they come from

- **Names of networks** ([CreateNetwork](https://docs.aws.amazon.com/wickr/latest/APIReference/API_CreateNetwork.html)): 1 to 20 characters.
- **Client tokens** (CreateNetwork): the same token and request within eight hours give the first answer again. The reference gives the time for this operation only. The simulator uses it for every operation with a token, and answers `ValidationError` for the token with another request.
- **Batches** ([BatchCreateUser](https://docs.aws.amazon.com/wickr/latest/APIReference/API_BatchCreateUser.html)): at most 50 users in a request.
- **One group for a user** ([BatchCreateUserRequestItem](https://docs.aws.amazon.com/wickr/latest/APIReference/API_BatchCreateUserRequestItem.html), [UpdateUserDetails](https://docs.aws.amazon.com/wickr/latest/APIReference/API_UpdateUserDetails.html)): more than one security group is an error. The reference does not name the error. The simulator answers with a failed item in BatchCreateUser and `ValidationError` in UpdateUser.
- **Pages** ([ListUsers](https://docs.aws.amazon.com/wickr/latest/APIReference/API_ListUsers.html)): 1 to 100 items, 10 by default.
- **Status** ([GetUser](https://docs.aws.amazon.com/wickr/latest/APIReference/API_GetUser.html)): 1 is a pending invitation and 2 is active. `activeMembers` of a group counts users with status 2, so it is 0.
- **`remaining`** ([GetUsersCount](https://docs.aws.amazon.com/wickr/latest/APIReference/API_GetUsersCount.html), [premium free trial](https://docs.aws.amazon.com/wickr/latest/adminguide/manage-plan.html)): the users that the network can add and still get the premium free trial, which is for up to 30 users.
- **Deletion of a group** ([administration guide](https://docs.aws.amazon.com/wickr/latest/adminguide/delete-security-group.html)): its users move to the default group. The simulator moves its bots too.
- **Settings of a group** ([UpdateSecurityGroup](https://docs.aws.amazon.com/wickr/latest/APIReference/API_UpdateSecurityGroup.html)): a setting that needs another one is refused without it, for example `forceOpenAccess` without `enableOpenAccessOption`. The rules are checked on the stored settings together with the change. `maxAutoDownloadSize` has no value for off, so the simulator removes it when `enableFileDownload` is turned off.
- **Regions** ([endpoints](https://docs.aws.amazon.com/general/latest/gr/wickr.html)): of the Regions that a simulator may serve, only those where AWS has an endpoint for Wickr.

Choices of the simulator, because AWS does not document them:

- A Region holds 20 networks, a network 50 security groups, 1000 users and 100 bots. A text has at most 1024 characters.
- A user name is unique among the users and bots of a network, whatever its letter case.
- A new user with a wrong group or with a name that is taken is a failed item of BatchCreateUser, and the other users are created. The official shape requires a `userId` in a failed item: it is that of the user or bot that has the name, or else empty. A bad value, such as a name with a space, refuses the whole request.
- `uname` is a SHA-256 hash of the name in lower case.
- A filter of a list matches the whole value.
- The API reference gives `federationMode` two different meanings. The simulator takes 0 to 2.
- A setting that nobody has set is left out of the answers, except `dataRetention` and `enableTrustedDataFormat`, which are false.

## Console

The service catalog of the console lists networks, groups, users and bots, and edits networks, groups and bots. Suspend and resume a bot with an SDK: the edit form of a bot always shows `suspend` as off, also for a suspended bot, so it cannot resume one. The form shows the password of a bot (`challenge`) as plain text while you type it.

## Authorization

The network is the only resource type in the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/wickr/wickr.json). An operation is authorized on the ARN of its network, before the simulator says whether the network exists. ListNetworks is authorized on `*`. CreateNetwork is authorized on the new ARN, and with tags also as `wickr:TagResource`.

The reference has no action for UpdateNetwork. The simulator checks `wickr:UpdateNetworkDetails`, which the reference lists and which is the name of no operation.

A denial answers `ForbiddenError` with HTTP 403. Condition keys are not evaluated: a policy with a condition allows nothing, and a Deny with one always applies.

## Checks

`TestWickr*` in `internal/aws/catalog/wickr_test.go` covers each group of operations. `test/e2e/wickr_networks.py` calls all 35 operations through boto3 with two teams, IAM denials and a restart. It needs the packages of `test/e2e/requirements-newer-models.txt`. The service-scripts job of a manual CI run starts it with them (see [CI](ci.md)); the checks of a pull request do not.
