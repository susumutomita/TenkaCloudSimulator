# Amazon Q Developer in chat applications (AWS Chatbot)

AWS Chatbot was renamed Amazon Q Developer in chat applications on February 19, 2025; the API, the `chatbot` IAM prefix, the endpoints and the service model keep the old name ([rename summary](https://docs.aws.amazon.com/chatbot/latest/adminguide/service-rename.html)). The simulator serves the API at `chatbot` with the pinned botocore model and never contacts a chat client: nothing is posted to Amazon Chime, Slack or Microsoft Teams.

## What works

| Area | Operations | Behaviour |
| --- | --- | --- |
| Amazon Chime webhook configurations | `CreateChimeWebhookConfiguration`, `DescribeChimeWebhookConfigurations`, `UpdateChimeWebhookConfiguration`, `DeleteChimeWebhookConfiguration` | Stored in the team's database; `State` is `ENABLED`. `WebhookUrl` must match the model pattern and is neither stored nor contacted, as AWS never returns it. |
| Slack channel configurations | [`DescribeSlackWorkspaces`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_DescribeSlackWorkspaces.html), [`CreateSlackChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_CreateSlackChannelConfiguration.html), [`DescribeSlackChannelConfigurations`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_DescribeSlackChannelConfigurations.html), [`UpdateSlackChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_UpdateSlackChannelConfiguration.html), [`DeleteSlackChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_DeleteSlackChannelConfiguration.html) | Stored, only in a workspace the operator declared. See [below](#slack-and-microsoft-teams-channels). |
| Microsoft Teams channel configurations | [`ListMicrosoftTeamsConfiguredTeams`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_ListMicrosoftTeamsConfiguredTeams.html), [`CreateMicrosoftTeamsChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_CreateMicrosoftTeamsChannelConfiguration.html), [`GetMicrosoftTeamsChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_GetMicrosoftTeamsChannelConfiguration.html), [`ListMicrosoftTeamsChannelConfigurations`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_ListMicrosoftTeamsChannelConfigurations.html), [`UpdateMicrosoftTeamsChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_UpdateMicrosoftTeamsChannelConfiguration.html), [`DeleteMicrosoftTeamsChannelConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_DeleteMicrosoftTeamsChannelConfiguration.html) | Stored, only in a team and tenant the operator declared. |
| Associations | [`AssociateToConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_AssociateToConfiguration.html), [`DisassociateFromConfiguration`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_DisassociateFromConfiguration.html), [`ListAssociations`](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_ListAssociations.html) | Links a custom action to a Slack or Teams channel configuration. |
| Custom actions | `CreateCustomAction`, `GetCustomAction`, `ListCustomActions`, `UpdateCustomAction`, `DeleteCustomAction` | Stored definitions; no command runs. |
| Account preferences | `GetAccountPreferences`, `UpdateAccountPreferences` | Stored; preferences never updated are omitted. |
| Tags | `TagResource`, `UntagResource`, `ListTagsForResource` | On configurations and custom actions. |
| Local notification sink | (SNS `Publish`) | See below. |

### Authorization

Each operation checks `chatbot:<Operation>` as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/chatbot/chatbot.json) lists. It also lists dependent actions, which the simulator checks:

- `CreateChimeWebhookConfiguration`, `CreateSlackChannelConfiguration`, `CreateMicrosoftTeamsChannelConfiguration`: `iam:PassRole` on `IamRoleArn`, and `chatbot:TagResource` when `Tags` are given.
- `UpdateChimeWebhookConfiguration`, `UpdateSlackChannelConfiguration`, `UpdateMicrosoftTeamsChannelConfiguration`: `iam:PassRole` on `IamRoleArn` when it is given.
- `CreateCustomAction`: `chatbot:TagResource` when `Tags` are given.

Updating and deleting a configuration, and `ListAssociations`, check the configuration ARN. `AssociateToConfiguration` and `DisassociateFromConfiguration` check their action on the configuration ARN and on the custom action ARN. The reference lists no resource type for the create, describe, get and list actions of Slack and Teams, so they are checked on `*`.

The role is not assumed. A denied request answers `AccessDeniedException` with HTTP 403, as the [Common Errors](https://docs.aws.amazon.com/chatbot/latest/APIReference/CommonErrors.html) page lists, and changes nothing.

## Slack and Microsoft Teams channels

AWS accepts a channel only in a workspace or team that was authorized through OAuth with Slack or Microsoft. The simulator contacts neither. The team operator declares synthetic workspaces and teams in a file instead; no API call and no participant can add one:

```
tenkacloud-simulator --chatbot-workspaces-file workspaces.json
```

```json
{"SlackWorkspaces": [{"SlackTeamId": "T0LOCAL", "SlackTeamName": "Local workspace"}],
 "ConfiguredTeams": [{"TenantId": "11111111-1111-4111-8111-111111111111",
                      "TeamId": "22222222-2222-4222-8222-222222222222", "TeamName": "Local team"}]}
```

The members are those of the `DescribeSlackWorkspaces` and `ListMicrosoftTeamsConfiguredTeams` answers. The file is one JSON document of at most 1 MiB, a regular file, read once at start-up; an unknown or repeated member, an ID that does not match the model's pattern or is used twice, or a missing name stops the start. Without the file both lists are empty.

- Creating a channel configuration in a workspace, team or tenant that is not declared answers `InvalidRequestException` and stores nothing. The check comes after authorization.
- `SlackTeamName` comes from the file, and `TeamName` too when the caller leaves it out. The channel is not looked up: its ID and name are stored as given, and a name that was never given is left out of the answer. An update that moves to another channel without a name drops the old name.
- A stored configuration stays, and keeps receiving, when a later start no longer declares its workspace.
- `State` is `ENABLED`: organization chat applications policies are not evaluated.
- The ARN of a Teams configuration is `arn:aws:chatbot::<account>:chat-configuration/ms-teams-channel/<name>`. AWS documents the types `chime-webhook` and `slack-channel`; no page read for this change shows the Teams type, so it is taken from the API paths and is unverified.
- At most 50 configurations of each type (a simulator choice).

**Guardrail policies.** `GuardrailPolicyArns` is stored and returned. A create without it stores `arn:aws:iam::aws:policy/AdministratorAccess`, which the API reference says is applied by default. An ARN that is not an IAM ARN, or that names an AWS service role policy, answers `InvalidParameterException`; the policy need not exist. Guardrails restrict what channel members run. The simulator has no channel members and runs no command, so guardrails and `UserAuthorizationRequired` are never evaluated.

**Associations.** `AssociateToConfiguration` needs a stored custom action and a stored Slack or Teams configuration; an Amazon Chime configuration is refused because the [custom actions page](https://docs.aws.amazon.com/chatbot/latest/adminguide/custom-actions.html) says custom actions are available for Microsoft Teams and Slack. Linking a linked pair again succeeds and changes nothing, unlinking a pair that is not linked answers `InvalidRequestException`, and deleting the custom action or the configuration removes the link. The API reference states none of these three rules.

## Local notification sink

In AWS, a chat configuration receives the notifications published to the SNS topics in its `SnsTopicArns` and posts them to the chat room. In the simulator, when the native SNS service records a `Publish` to a topic, the same database transaction records one delivery for every stored chat configuration (Amazon Chime webhook, Slack channel or Microsoft Teams channel) whose `SnsTopicArns` names that exact topic ARN, in any Region.

- A refused or failed publication records no delivery; a recorded delivery always has its SNS message.
- A stored configuration whose document cannot be read fails the publication instead of being skipped.
- No SNS subscription is created, so `ListSubscriptionsByTopic` does not show one, and nothing is posted to a chat client.
- Deliveries start when the topic is named (create or update) and stop when an update removes it.
- Each delivery holds its own copy of the message, subject, topic ARN and publication time. Deleting the topic, which deletes its SNS messages, does not remove what a configuration received.
- A configuration keeps its newest 100 deliveries; older ones are discarded (a simulator choice). Deleting the configuration removes all of them, and a new configuration with the same name starts empty.
- A database written by the first release of the sink, whose deliveries only referenced the SNS message, is upgraded at start-up: each delivery whose message still exists is copied with it, and one whose message was deleted with its topic is counted as discarded.
- The kept copies of all configurations hold at most 64 MiB of message and subject bytes, the same bound the simulator's SNS store sets on its own messages. A `Publish` that would exceed it fails with `LimitExceededException` and records neither the message nor any delivery.
- Topic ARNs are not checked for existence: the [CreateChimeWebhookConfiguration](https://docs.aws.amazon.com/chatbot/latest/APIReference/API_CreateChimeWebhookConfiguration.html) reference does not say they must exist. A topic that does not exist, or one of another account, never delivers.
- The deliveries are not formatted as Chatbot would format them for a chat room; the SNS message and subject are recorded as published.

The team operator reads the kept deliveries of a configuration:

```
GET /_simulator/v1/chatbot/sink/{type}/{ConfigurationName}/notifications
```

`{type}` is the configuration type of the ARN: `chime-webhook`, `slack-channel` or `ms-teams-channel`.

The answer is `{"notifications": [{"sequence", "messageId", "topicArn", "subject", "message", "published"}], "truncated": <older deliveries exist>}`, newest first, with `published` in epoch seconds; `truncated` is true when older deliveries were discarded. The endpoint is a simulator endpoint, not an AWS API. It needs the team operator (a participant identity gets 403), takes no query or body, answers 404 for an unknown configuration and 405 for any method but GET. In the console, **Service catalog → AWS Chatbot** has a **Local chat notifications** panel that reads the same endpoint for Amazon Chime webhook configurations; read those of Slack and Teams configurations from the endpoint.

## Not implemented

These operations of the pinned model return `UnknownOperationException` with HTTP 501:

- User identities: `DescribeSlackUserIdentities`, `DeleteSlackUserIdentity`, `ListMicrosoftTeamsUserIdentities`, `DeleteMicrosoftTeamsUserIdentity`. A chat user maps an IAM role to itself inside the chat client, and no chat user exists here.
- Removing an authorization: `DeleteSlackWorkspaceAuthorization`, `DeleteMicrosoftTeamsConfiguredTeam`. The authorizations are the operator's file.

Amazon Chime: the Chatbot admin guide still documents Chime webhook configurations ([Tutorial: Get started with Amazon Chime](https://docs.aws.amazon.com/chatbot/latest/adminguide/chime-setup.html)). The Chime User Guide's end-of-support page (`chime-end-of-support.html`) now redirects to "What is Amazon Chime?", which states no date. Whether AWS still accepts new Chime webhook configurations is unverified.

## Try it

`test/e2e/chatbot_sink.py` drives the workflow with boto3 against the built binary. It runs two teams in separate processes, with an SNS topic, a configuration, publications, identity allow and deny, a restart, Scalar Send and the console panel. It is run by hand; no CI step runs it.
