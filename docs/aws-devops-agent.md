# AWS DevOps Agent

AWS DevOps Agent, now called AWS Ops Agent, supports local CloudWatch alarm investigations, agent spaces, versioned assets and files, triggers and backlog tasks in this simulator. The investigation reads local metric samples. No external agent runs or triggers a real workflow.

Issue: #197. Model: `devops-agent` (rest-json) of botocore 1.45.8, because the pinned botocore 1.41.6 does not have it (see [Model-driven AWS catalog](aws-catalog.md)). Code: `internal/aws/catalog/devops_agent*.go`. A caller needs a boto3 or AWS CLI version that knows the service. SDK clients must turn off host-prefix injection (`botocore.config.Config(inject_host_prefix=False)`), because the official `cp.` and `dp.` host prefixes cannot address the loopback endpoint.

## Investigate a local alarm

A local investigation compares a metric with the threshold of one [CloudWatch alarm](https://docs.aws.amazon.com/AmazonCloudWatch/latest/APIReference/API_PutMetricAlarm.html). Use the simulator's CloudWatch Query API (#58) to create the alarm and [publish samples](https://docs.aws.amazon.com/AmazonCloudWatch/latest/APIReference/API_PutMetricData.html). In the **AWS DevOps Agent** console, enter an agent space ID and the name of an alarm in that Region. Choose **Investigate alarm**. Keep the task ID to reopen the result with **View investigation**.

The following example assumes a local alarm named `latency` and an existing agent space. Use the endpoint and local credentials supplied by your simulator.

```python
import boto3
from botocore.config import Config

agent = boto3.client("devops-agent", region_name="us-east-1",
                     endpoint_url="http://127.0.0.1:4566",
                     config=Config(inject_host_prefix=False))
space = agent.list_agent_spaces()["agentSpaces"][0]["agentSpaceId"]
alarm = "arn:aws:cloudwatch:us-east-1:000000000000:alarm:latency"
task = agent.create_backlog_task(
    agentSpaceId=space, taskType="INVESTIGATION", priority="MEDIUM",
    title="Check latency", description="Investigate " + alarm,
)["task"]
runs = agent.list_executions(agentSpaceId=space, taskId=task["taskId"])
journal = agent.list_journal_records(
    agentSpaceId=space, executionId=runs["executions"][0]["executionId"],
    order="ASC",
)
for record in journal["records"]:
    print(record["recordType"], record["content"])
```

The native SDK sends the task. The convention for `description`, the single-minute calculation and the two record types are simulator choices. Only descriptions starting with the exact prefix `Investigate arn:` request this operation. The rest must identify one local CloudWatch alarm in the same account and Region. Other descriptions remain ordinary text. No component executes instructions from the text or reads an external URL.

| Operation | Request and observable result |
| --- | --- |
| [CreateBacklogTask](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_CreateBacklogTask.html) | Supply the four required task fields and description as above. The local investigation completes synchronously at version 1 with an execution ID. The task and both records commit together. Reuse the same `clientToken` and input within 24 hours for an exact retry, even after an alarm change or deletion. A changed request with the same token conflicts. |
| [GetBacklogTask](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_GetBacklogTask.html) | Read by space ID and task ID. The description identifies the source. Measurements appear only in the journal. |
| [ListExecutions](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_ListExecutions.html) | Supply the space and task IDs. The single [execution](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_Execution.html) has subtask `CloudWatchAlarm` and status `STOPPED`. A pending or canceled task has no execution. |
| [ListJournalRecords](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_ListJournalRecords.html) | Supply the space and execution IDs. In Scalar, select this operation and send the same IDs. With `order=ASC`, the [records](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_JournalRecord.html) are `EVIDENCE` followed by `FINDING`. Default `DESC` reverses that order. Filter by `recordType` and follow `nextToken` with the same filters and order. The page limit is 1–100. |
| [UpdateBacklogTask](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_UpdateBacklogTask.html) | Cancel an ordinary pending task. Completed investigations cannot be canceled. |
| [DeleteAgentSpace](https://docs.aws.amazon.com/devopsagent/latest/APIReference/API_DeleteAgentSpace.html) | Delete the space, tasks and investigation records together. CloudWatch owns its alarm and samples independently. |

**Evidence.** The clock is the task creation time in UTC. The window starts at the beginning of the previous minute and excludes the start of the current minute. The evaluator uses only samples matching the Region, namespace, metric, dimensions and unit. The evidence records the alarm ARN, namespace, metric, statistic, unit, window, count and value. The finding compares that value with the alarm threshold using its comparison operator. Results are `ALARM`, `OK` or `INSUFFICIENT_DATA`. In the last case the count is zero and the value is null. Changing the source cannot change the recorded result. This read does not transition the alarm, dispatch an action or start an incident.

**Access.** Each operation needs its `aidevops` permission on the space ARN. In addition, creation including retries and every journal read require [cloudwatch:DescribeAlarms](https://docs.aws.amazon.com/AmazonCloudWatch/latest/APIReference/API_DescribeAlarms.html) on the exact source ARN. Revoking it prevents reading saved results. Missing permissions return 403. Invalid task types for the reserved prefix, invalid local alarm ARNs and cancellation of a completed investigation return 400. An absent source during a new investigation or a missing space, task or execution returns 404. A failed transaction leaves no partial result. The existing 1,000-task limit applies to the whole space. There is no new background worker, model, AWS service role, service association or event target. This comparison cannot identify a root cause, recommend or apply a fix, run a release test or execute uploaded assets.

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
| CreateBacklogTask, GetBacklogTask, ListBacklogTasks, UpdateBacklogTask | Run a local alarm investigation or keep a pending task for cancellation. |
| ListGoals, ListRecommendations, ListAssociations | Empty. No service is connected and no goals or recommendations are produced. |
| ListExecutions, ListJournalRecords | Return the saved local execution and its journal for an alarm investigation. |
| GetAccountUsage | 0 hours in the current calendar month (UTC), with the limit -1, which means that no limit is enforced. |

Every other operation answers `UnknownOperationException` with HTTP 501. They need an agent or another party that does not exist here: chats and messages, services and associations, private connections, webhooks, the operator app, approval actions, GetRecommendation, and changes to goals and recommendations.

These inputs answer `ValidationException`:

- `kmsKeyArn`: no customer key encrypts anything.
- `content.sourceUrl`: the simulator fetches nothing from a repository.
- The trigger types other than `TIME_BASED`: an event trigger needs a webhook. Also a prompt in the action, because AWS does not document its member.
- `status` of a trigger other than `Inactive`: the user guide has `Active` and `Inactive`, and an active trigger would run its agent ([Managing assets](https://docs.aws.amazon.com/devopsagent/latest/userguide/about-aws-devops-agent-managing-assets.html)). A create without a status makes an `Inactive` trigger. AWS documents no default.
- `taskStatus` other than `CANCELED`, or a cancellation after local completion.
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
- A new task without a local alarm investigation has the status `PENDING_START`.
- A `target_url` with a user name or a password in its host is refused, because everyone who can read the space sees the metadata. `credentials_secret_arn` is the documented place for credentials.
- A request that is repeated with its client token after its resource, or its version of an asset, is gone answers `ConflictException`.
- `agentSpaceId` is meant to be the ID of a space. The operations that the shared catalog engine answers (for example GetTrigger and ListAssets) also find the space by its ARN, and the others (for example CreateAsset and GetAsset) answer `ResourceNotFoundException`. IAM is asked first in both cases.

## Authorization

An operation in an agent space is authorized on the ARN of the space, as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/aidevops/aidevops.json) says, before the simulator tells whether the space or anything in it exists. ListAgentSpaces, ListAssetTypes and GetAccountUsage are authorized on `*`. CreateAgentSpace with tags also needs `aidevops:TagResource`. IAM condition keys are not evaluated.

## Checks

- `internal/aws/cloudwatchmetrics/alarm_observation_test.go` verifies the observation window and that a read leaves the alarm and samples untouched. `internal/aws/catalog/devops_agent_investigations_test.go` checks cancellation, expiry, rollback, retry, access revocation and cleanup.
- `test/e2e/devops_investigations.py` uses the newer DevOps Agent SDK with the CloudWatch Query model. Set `AWS_DATA_PATH` to the botocore 1.41.6 data directory and run with botocore 1.45.8, Playwright and Chromium. The test reads native measurements, compares the console and Scalar journal, and checks two teams, restarts and cleanup.
- `internal/aws/catalog/devops_agent_test.go`: versions and files, unsafe archives, the rules of the asset types, triggers and tasks, and the deletion of a space with its files.
- `test/e2e/devops_agent_spaces.py`: the same with boto3 against the binary, with denied callers, a second team, a restart, and the deleted rows in the state file. The service-scripts job of a manual CI run starts it with the newer SDK of `test/e2e/requirements-newer-models.txt`.
