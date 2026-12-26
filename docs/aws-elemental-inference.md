# AWS Elemental Inference

The simulator serves all 37 operations of the API `elementalinference`, which AWS signs as `elemental-inference`: dictionaries, question sets and their versions, functions, feeds with their association, schedule and policy, sports fixtures, and tags.

**They are settings only.** The simulator receives no video and runs no model. It answers no question, calls no function and writes no subtitle, so a feed never has metadata, events or metrics. A feed that is `ACTIVE` only has the name of a resource.

The "processing job" of [issue #219](https://github.com/susumutomita/TenkaCloudSimulator/issues/219) has no public API: `CreateFeed` with its outputs, `AssociateFeed` and `CreateScheduleAction` stand in for it, because they say what is processed, for which resource and when.

Sources read on 2026-12-25: the botocore 1.45.8 model `elementalinference/2018-11-14`, the [API reference](https://docs.aws.amazon.com/elemental-inference/latest/APIReference/Welcome.html), the [user guide](https://docs.aws.amazon.com/elemental-inference/latest/userguide/what-is.html), the [endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/elemental-inference.html), and the [service authorization data](https://servicereference.us-east-1.amazonaws.com/v1/elemental-inference/elemental-inference.json). The rules for feed policies and fixtures were read on 2026-12-26 through a search engine that quotes the [policy requirements](https://docs.aws.amazon.com/elemental-inference/latest/userguide/feed-policies-requirements.html) and the API reference, because the documentation host was not reachable.

## A feed with a dictionary and a schedule

```python
from datetime import datetime, timedelta, timezone

import boto3  # 1.45.8, see test/e2e/requirements-newer-models.txt

inference = boto3.client('elementalinference', region_name='us-east-1', endpoint_url='http://127.0.0.1:4566')
dictionary = inference.create_dictionary(name='terms', language='eng', entries='[{"content": "Kubernetes"}]')['id']
feed = inference.create_feed(name='match', outputs=[
    {'name': 'words', 'status': 'ENABLED', 'outputConfig': {'subtitling': {'language': 'eng', 'dictionary': dictionary}}}])['id']
inference.associate_feed(id=feed, associatedResourceName='my-channel', outputs=[])
inference.create_schedule_action(
    id=feed, actionName='stop',
    startConfiguration={'fixedModeScheduleActionStartSettings': {
        'scheduledAt': (datetime.now(timezone.utc) + timedelta(hours=2)).replace(microsecond=0)}},
    operations=[{'updateOutputStatus': {'outputName': 'words', 'status': 'DISABLED'}}])
```

Use the endpoint and the credentials that the simulator shows. The service answers in us-east-1, us-west-2 and eu-west-1, the Regions that both AWS and the simulator serve. Another Region gets `ValidationException`.

## What does not work

- **`dataEndpoints` of a feed does not work.** The API requires the member, so the simulator answers a name below `.invalid`, which never resolves. `PutMedia` and `GetMetadata` are not in the AWS SDKs and have no entrance here.
- **A feed policy gives nobody access.** It can only allow or deny `GetMetadata`, so the simulator checks it, stores it and never evaluates it.
- **A game reports no plays.** A clipping output can name a game, but no clip or callback follows from it.
- AWS Elemental MediaLive and AWS Elemental MediaConvert of the simulator do not associate a feed.

## Permissions

The IAM actions have the prefix `elemental-inference` and the names of the operations. The resource is `arn:aws:elemental-inference:<region>:<account>:<type>/<id>` with the type `dictionary`, `question-set`, `function` or `feed`.

| Operation | Resource |
| --- | --- |
| `ListDictionaries`, `ListQuestionSets`, `ListFunctions`, `ListFeeds`, `ListTagsForResource` | `*` |
| Every `Create…` of a dictionary, question set, function or feed | The ARN of the new resource, so a policy needs `<type>/*` or `*`. Tags also need `elemental-inference:TagResource`. |
| Operations on versions | The question set |
| Operations on associations, schedule actions and feed policies | The feed |
| `SearchFixtures`, `GetFixture` | `*` |

The service authorization data (version 1.5) does not list `SearchFixtures` and `GetFixture`. The simulator asks for `elemental-inference:SearchFixtures` and `elemental-inference:GetFixture`, a simulator choice.

`CreateFeed` and `UpdateFeed` with `accessRoleArn` also need `iam:PassRole` on that role. The condition keys of the service are not evaluated: a statement that allows with a condition allows nothing, and a policy with a condition that the simulator does not know, such as `iam:PassedToService`, is refused when it is stored. Leave out the `Condition` for an exercise.

## Dictionaries

The entries must be a JSON array of objects with a `content` and an optional list `sounds_like`, at most 40,960 characters. Each `sounds_like` must be in the script of the language: Arabic for `ara`, Latin for the others. `UpdateDictionary` replaces all entries.

`references` lists the feeds that use the dictionary. While there is one, the status is `REFERENCED` and `DeleteDictionary` answers `ConflictException`. Question sets, versions and functions are kept in the same way.

## Question sets

- `CreateQuestionSet` and `UpdateQuestionSet` write the `DRAFT`. `CreateQuestionSetVersion` publishes it under the next number. If the draft equals the latest version, it answers that version.
- With `sha256`, `CreateQuestionSetVersion` publishes only the draft that has this digest. Otherwise it answers `ConflictException`.
- **The simulator computes `sha256` in its own way.** Compare it with other values of the simulator only.
- The number of a deleted version is not used again.
- A set has 1 to 100 scored items: one for each question of `yesNo` and `chooseOne`, and one for each option of `yesNoPerOption`. A question text has at most 256 bytes and an option text 16 bytes in UTF-8.

## Functions

`contextTypes` lists what the request expression reads: `media.frames`, `media.transcript`, `media.contextual` or `media.clip`. A function reads at most one of the last three, and a passthrough function cannot read `media.frames`.

**The simulator does not evaluate the JSONata expressions.** It refuses only strings, comments and brackets that do not end. AWS also checks the syntax and runs the expression on sample media. For example, the simulator stores the request expression `1` for a Bedrock target, and AWS refuses it, because the result is not a JSON object. The simulator finds the paths that the expression writes out, and not a path through a variable or a block.

While a feed uses a function, its name, its target and its `contextTypes` cannot change, and `eventBridgeDelivery` cannot become `ENABLED`.

## Feeds

`CREATING` → `AVAILABLE` → `ACTIVE` (`AssociateFeed`) → `ARCHIVED` (`DisassociateFeed`). There is no way back.

- `UpdateFeed` replaces all outputs and the role. An omitted `accessRoleArn` removes the role. The type of an output cannot change, and `fromAssociation` must be sent as it is.
- `AssociateFeed` only adds outputs. `dryRun` of `AssociateFeed` and `DisassociateFeed` runs every check and changes nothing.
- `DisassociateFeed` disables every output and deletes the schedule. The feed still refers to its dictionaries, question sets and functions until it is deleted.
- The outputs are checked with the rules of the user guide: the trigger of a function output, the output that it reads from, the role, the language of a dictionary, and the settings that custom questions need.

Not checked: that the role exists and trusts the service, that a model or a template image exists, and that the frames of a function output fit one model request.

## Schedule

A schedule action runs 1 hour to 3 years ahead, in whole seconds. The simulator applies a due action before the next request about its feed, in the order of the times, with all of its operations or none. AWS takes some minutes. If the feed no longer fits the action, the action becomes `FAILED` with `INVALID_ACTION_TARGET`. A finished action is deleted 48 hours after its time and counts for the quota until then.

## Feed policies

A feed has at most one policy, a JSON text of at most 2,048 characters. `PutFeedPolicy` replaces it, and it goes with the feed. `PutFeedPolicy` answers `ValidationException` unless:

- `Version` is `2012-10-17` or `2008-10-17`, and there is at least one statement.
- Every statement has a `Sid` of its own, `Effect`, `Principal`, `Action` and `Resource`. Only `Condition` can come with them.
- `Action` is `elemental-inference:GetMetadata`.
- `Principal` names accounts, identities or services. `*` and IAM groups are refused.

The simulator does not check that `Resource` is the ARN of the feed, that a principal exists, or that a condition key is known.

## Sports fixtures

The API calls a game a fixture. In AWS the games come from a sports data source. The simulator has none, so the operator can start it with a file of synthetic games:

```bash
./dist/tenkacloud-simulator serve --elemental-inference-fixtures-file games.json
```

```json
{"fixtures": [
  {"fixtureId": "game-1", "sport": "soccer", "name": "Blue - Red", "fixtureGroup": "Example Cup",
   "scheduledStart": "2030-06-01T18:00:00Z", "status": "Scheduled",
   "competitors": [{"name": "Blue", "isHome": true}, {"name": "Red", "isHome": false}]}
]}
```

`sport` is a value of `DataSourceSport`. The other members are those of `FixtureSummary`, and `scheduledStart` is required. The file has at most 500 games and 1 MiB. A file with a mistake stops the start. Do not put games of a real data provider in it.

- `SearchFixtures` finds the games of one sport on at most seven days in UTC. A `COMPETITOR` filter compares the whole name and ignores the case. Every filter must match.
- `GetFixture` answers `ValidationException` for an unknown `fixtureId`.
- `dataSourceConfiguration` of a clipping output and `updateClippingDataSourceConfiguration` of a schedule action accept a `fixtureId` of the file. `removeClippingDataSourceConfiguration` takes it away.
- The games are not stored. After a start without the file, a feed keeps its `fixtureId`, but `UpdateFeed` with it is refused, and a scheduled action that leaves it there becomes `FAILED`.

## Quotas

| Quota | Value |
| --- | --- |
| Dictionaries per Region | 10 |
| Question sets per Region | 50 |
| Versions per question set | 99 with the `DRAFT` |
| Feeds per Region | 1,000 |
| `ACTIVE` feeds per Region | 2, in eu-west-1 1 |
| Outputs per feed | 30, of which 5 enabled |
| Enabled function outputs per feed | 2 |
| Schedule actions per feed | 100 |
| Functions per Region | 100, a simulator limit |
| Settings of one feed | 64 KiB as JSON, a simulator limit. 30 cropping outputs with many long template URIs can exceed it. |

One more answers `ServiceQuotaExceededException` with HTTP 402. Request rates are not limited.

## Choices of the simulator

AWS does not document these, so they can differ from AWS:

- `CREATING` is only in the answer of a create request. Every later request finds the resource `AVAILABLE`. A deletion answers `DELETING` and the record is gone at once.
- Names need not be unique.
- An empty string as `entries` means no entries. The language of a dictionary cannot change while a feed uses it.
- `AssociateFeed` answers `ConflictException` for a second resource, for an `ARCHIVED` feed and for an output name that the feed has. The same resource again is allowed.
- A second `AssociateFeed` with the same new outputs and a second `DisassociateFeed` answer `ConflictException`, also when an SDK sends the request again after a lost answer.
- The template URIs of one output must differ, also within one template group. The user guide says so only for different groups.
- A second clipping output answers `ValidationException`.

## The console

**AWS service catalog** → **AWS Elemental Inference** lists, creates and deletes dictionaries, question sets, functions, feeds and schedule actions, and edits all but the schedule actions. It lists and deletes the versions of a question set. Use an SDK or the API reference to publish a version, to export the entries of a dictionary, and to associate or disassociate a feed.

`UpdateFeed` replaces the feed, so the edit form sends every value that it shows. The edit of a feed that has an access role therefore needs `iam:PassRole` on that role, also when only the name changes. Empty the field of the access role to remove the role.

## Checks

`test/e2e/catalog_fixtures/elementalinference.json` runs the operations with boto3 1.45.8 through `test/e2e/aws_catalog_fixtures.py`: the refusals, a restart, a second team and the cleanup. `internal/aws/catalog/elemental_inference_test.go` moves the clock across the times of a schedule and checks the versions, the references, the quotas and the permissions.
