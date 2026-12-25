# AWS DevOps Agent

The simulator serves the configuration of AWS DevOps Agent, which AWS now calls AWS Ops Agent: agent spaces, their assets with versions and files, triggers, and backlog tasks. It has no agent. Nothing is investigated, evaluated or tested, no trigger fires, and no task starts. What only an agent can produce is an empty list, never made-up text.

Issue: #197. Model: `devops-agent` (rest-json) of botocore 1.45.8, because the pinned botocore 1.41.6 does not have it (see [Model-driven AWS catalog](aws-catalog.md)). Code: `internal/aws/catalog/devops_agent*.go`. A caller needs a boto3 or AWS CLI version that knows the service. SDK clients must turn off host-prefix injection (`botocore.config.Config(inject_host_prefix=False)`), because the official `cp.` and `dp.` host prefixes cannot address the loopback endpoint.

## Operations

| Operations | What the simulator does |
| --- | --- |
| CreateAgentSpace, GetAgentSpace, ListAgentSpaces, UpdateAgentSpace, DeleteAgentSpace | Keep agent spaces. DeleteAgentSpace deletes everything in the space, and succeeds for a space that is gone. |
| TagResource, UntagResource, ListTagsForResource | Tags of an agent space. |
| ListAssetTypes | The eight asset types of the user guide, with descriptions of the simulator. |
| CreateAsset, GetAsset, ListAssets, UpdateAsset, DeleteAsset | Keep skills, agent instructions, attachments, custom agents, memory stores, memories, test profiles and feedback. The content is one file or, for a skill, a zip archive. |
| CreateAssetFile, GetAssetFile, ListAssetFiles, UpdateAssetFile, DeleteAssetFile | Change and read single files of an asset. |
| ListAssetVersions, GetAssetContent | The versions of an asset, and the files of a version as a zip archive. GetAsset, GetAssetFile and ListAssetFiles take a version too. |
| CreateTrigger, GetTrigger, ListTriggers, UpdateTrigger, DeleteTrigger | Keep triggers with a checked schedule. **A trigger never fires**, so its status is always `Inactive`. |
| CreateBacklogTask, GetBacklogTask, ListBacklogTasks, UpdateBacklogTask | Keep tasks. A task stays `PENDING_START` until it is canceled. |
| ListExecutions, ListGoals, ListRecommendations, ListAssociations | Always empty: no agent has worked and no service is connected. |
| ListJournalRecords | Answers `ResourceNotFoundException`, because there is no execution. |
| GetAccountUsage | 0 hours in the current calendar month (UTC), with the limit -1, which means that no limit is enforced. |

Every other operation answers `UnknownOperationException` with HTTP 501. They need an agent or another party that does not exist here: chats and messages, services and associations, private connections, webhooks, the operator app, approval actions, GetRecommendation, and changes to goals and recommendations.

These inputs answer `ValidationException`:

- `kmsKeyArn`: no customer key encrypts anything.
- `content.sourceUrl`: the simulator fetches nothing from a repository.
- The trigger types other than `TIME_BASED`: an event trigger needs a webhook. Also a prompt in the action, because AWS does not document its member.
- `status` of a trigger other than `Inactive`: the user guide has `Active` and `Inactive`, and an active trigger would run its agent ([Managing assets](https://docs.aws.amazon.com/devopsagent/latest/userguide/about-aws-devops-agent-managing-assets.html)). A create without a status makes an `Inactive` trigger. AWS documents no default.
- `taskStatus` other than `CANCELED`: another status would say that an agent has worked.
- `reference` of a task: its `associationId` would have to name an association.

`elevatedActionsEnabled` and `awsSourceMode` are recorded and have no effect. `includedData` is accepted and changes nothing.

## Uploads

A file or an archive is kept in the SQLite state. Nothing in it is run, and nothing is written to the disk under its name. The checks run in this order, and a refused upload leaves nothing behind:

1. An archive and a file are at most 6 MB (6,291,456 bytes, as the official model writes it), and a text at most 1.5 MB (1,572,864 bytes): `ContentSizeExceededException`. A request of more than 8,650,752 bytes is refused before anything reads it: `ValidationException`.
2. An archive has at most 100 files, and at most 200 entries with its folders. The names and the stated sizes of all entries are checked before any is expanded: no `..`, no `.`, no absolute path, no backslash, no path twice, no link, no encrypted entry.
3. The entries are expanded in memory. The limit of 6,291,456 bytes for all files together holds whatever sizes the archive states.
4. A skill has `SKILL.md` at the root with a name and a description in its frontmatter, and no `scripts/` directory.

The files and the versions of all assets together take at most 64 MiB. Files of an asset with the same content share it, so a change of the metadata alone takes little.

## Rules and where they come from

- **Metadata** ([Managing assets](https://docs.aws.amazon.com/devopsagent/latest/userguide/about-aws-devops-agent-managing-assets.html)): the required and optional keys, their forms and lengths, `GENERIC` alone, no `LEARNED` or `MANAGED` skills, `status` only for skills, and `RELEASE_TESTING` not as the only agent type. UpdateAsset and UpdateAssetFile replace the keys that they get and keep the others. `execution_id` of feedback cannot be changed.
- **Custom agents**: each entry of `skills` and `memory_stores` must be the `assetId` of an asset of that type in the same space, and is named once. An agent has at most 200 skills ([Quotas](https://docs.aws.amazon.com/devopsagent/latest/userguide/quotas.html)).
- **Content**: a single file adds or replaces one file, and a zip archive replaces all files. For an archive, the name and the description come from `SKILL.md`. An `agents_md` file has at most 25 KB, and there is one for each agent type.
- **Quotas** ([Quotas](https://docs.aws.amazon.com/devopsagent/latest/userguide/quotas.html)): 100 agent spaces in a Region; 200 skills, 200 custom agents and 50 memory stores in a space; 200 memories of at most 100 KB in a store; a system prompt of 10 to 50,000 characters.
- **Schedules** ([Executing custom agents](https://docs.aws.amazon.com/devopsagent/latest/userguide/custom-agents-executing-custom-agents.html)): `rate(value unit)` or `cron` with six fields, of which exactly one of day-of-month and day-of-week is `?`. For a structured schedule, the response adds the expression, anchored at `startAfter`.
- **Lists of tasks** ([ListBacklogTasks](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_ListBacklogTasks.html)): the documented restrictions of filters and of the sort by priority.
- **Client tokens** ([CreateAgentSpace](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_CreateAgentSpace.html)): 8 hours for CreateAgentSpace. The simulator uses 24 hours elsewhere.
- **Regions** ([Supported Regions](https://docs.aws.amazon.com/devopsagent/latest/userguide/about-aws-devops-agent-supported-regions.html)): of the Regions that a simulator may serve, only those of the user guide.

Choices of the simulator, because AWS does not document them:

- CreateAssetFile and DeleteAssetFile make a new version, as UpdateAsset and UpdateAssetFile do. The last 50 versions are kept.
- An unknown metadata key is refused. Every type but skill holds exactly one file, and an asset keeps at least one.
- The name of a custom agent and of a memory store is unique in its space. The user guide calls both unique identifiers, but names no error. The simulator answers `ConflictException`.
- An asset that a custom agent or a trigger names cannot be deleted (`ConflictException`). DeleteAsset of a memory store deletes its memories, as the console does.
- A file of an archive is returned as text if it is UTF-8 without a NUL character, and otherwise as bytes.
- A space holds 2000 assets, 100 triggers and 1000 tasks. AWS has no operation that deletes a task, so a new task replaces the oldest canceled one in a full space.
- A new task has the status `PENDING_START`.
- A `target_url` with a user name or a password in its host is refused, because everyone who can read the space sees the metadata. `credentials_secret_arn` is the documented place for credentials.
- A request that is repeated with its client token after its resource, or its version of an asset, is gone answers `ConflictException`.
- `agentSpaceId` is meant to be the ID of a space. The operations that the shared catalog engine answers (for example GetTrigger and ListAssets) also find the space by its ARN, and the others (for example CreateAsset and GetAsset) answer `ResourceNotFoundException`. IAM is asked first in both cases.

## Authorization

An operation in an agent space is authorized on the ARN of the space, as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/aidevops/aidevops.json) says, before the simulator tells whether the space or anything in it exists. ListAgentSpaces, ListAssetTypes and GetAccountUsage are authorized on `*`. CreateAgentSpace with tags also needs `aidevops:TagResource`. IAM condition keys are not evaluated.

## Checks

- `internal/aws/catalog/devops_agent_test.go`: versions and files, unsafe archives, the rules of the asset types, triggers and tasks, and the deletion of a space with its files.
- `test/e2e/devops_agent_spaces.py`: the same with boto3 against the binary, with denied callers, a second team, a restart, and the deleted rows in the state file. The service-scripts job of a manual CI run starts it with the newer SDK of `test/e2e/requirements-newer-models.txt`.
