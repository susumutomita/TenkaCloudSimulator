# AWS Elemental Inference

The simulator serves 35 of the 37 operations of the API `elementalinference`, which AWS signs as `elemental-inference`: dictionaries, question sets and their versions, functions, feeds with their association, schedule and policy, and tags.

**They are settings only.** The simulator receives no video and runs no model. It answers no question, calls no function and writes no subtitle, so a feed never has metadata, events or metrics. A feed that is `ACTIVE` only has the name of a resource.

Sources read on 2026-12-25: the botocore 1.45.8 model `elementalinference/2018-11-14`, the [API reference](https://docs.aws.amazon.com/elemental-inference/latest/APIReference/Welcome.html), the [user guide](https://docs.aws.amazon.com/elemental-inference/latest/userguide/what-is.html), the [endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/elemental-inference.html), and the [service authorization data](https://servicereference.us-east-1.amazonaws.com/v1/elemental-inference/elemental-inference.json).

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
- `SearchFixtures` and `GetFixture` return `UnknownOperationException` with HTTP 501. The games belong to a sports data source.
- `dataSourceConfiguration` of a clipping output, and `updateClippingDataSourceConfiguration` of a schedule action, answer `ValidationException`, because no `fixtureId` can be found.
- AWS Elemental MediaLive and AWS Elemental MediaConvert of the simulator do not associate a feed.

## Permissions

The IAM actions have the prefix `elemental-inference` and the names of the operations. The resource is `arn:aws:elemental-inference:<region>:<account>:<type>/<id>` with the type `dictionary`, `question-set`, `function` or `feed`.

| Operation | Resource |
| --- | --- |
| `ListDictionaries`, `ListQuestionSets`, `ListFunctions`, `ListFeeds`, `ListTagsForResource` | `*` |
| Every `Create…` of a dictionary, question set, function or feed | The ARN of the new resource, so a policy needs `<type>/*` or `*`. Tags also need `elemental-inference:TagResource`. |
| Operations on versions | The question set |
| Operations on associations, schedule actions and policies | The feed |

`CreateFeed` and `UpdateFeed` with `accessRoleArn` also need `iam:PassRole` on that role. The condition keys are not evaluated: a statement that allows with a condition allows nothing.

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

**The simulator does not evaluate the JSONata expressions.** It refuses only strings, comments and brackets that do not end. AWS also checks the syntax and runs the expression on sample media. The simulator finds the paths that the expression writes out, and not a path through a variable or a block.

While a feed uses a function, its name, its target and its `contextTypes` cannot change, and `eventBridgeDelivery` cannot become `ENABLED`.

## Feeds

`CREATING` → `AVAILABLE` → `ACTIVE` (`AssociateFeed`) → `ARCHIVED` (`DisassociateFeed`). There is no way back.

- `UpdateFeed` replaces all outputs and the role. An omitted `accessRoleArn` removes the role. The type of an output cannot change, and `fromAssociation` must be sent as it is.
- `AssociateFeed` only adds outputs. `dryRun` of `AssociateFeed` and `DisassociateFeed` runs every check and changes nothing.
- `DisassociateFeed` disables every output and deletes the schedule. The feed still refers to its dictionaries, question sets and functions until it is deleted.
- The outputs are checked with the rules of the user guide: the trigger of a function output, the output that it reads from, the role, the language of a dictionary, and the settings that custom questions need.

Not checked: that the role exists and trusts the service, that a model or a template image exists, and that the frames of a function output fit one model request.

## Schedule and policy

A schedule action runs 1 hour to 3 years ahead, in whole seconds. The simulator applies a due action before the next request about its feed, in the order of the times, with all of its operations or none. AWS takes some minutes. If the feed no longer fits the action, the action becomes `FAILED` with `INVALID_ACTION_TARGET`. A finished action is deleted 48 hours after its time and counts for the quota until then.

`PutFeedPolicy` checks a policy: at most 2,048 characters, a `Sid` of its own for each statement, only the action `elemental-inference:GetMetadata`, no `NotAction`, `NotPrincipal` or `NotResource`, and no IAM group. **The policy has no effect**, because there is no `GetMetadata` to protect.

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

One more answers `ServiceQuotaExceededException` with HTTP 402. Request rates are not limited.

## Choices of the simulator

AWS does not document these, so they can differ from AWS:

- `CREATING` is only in the answer of a create request. Every later request finds the resource `AVAILABLE`. A deletion answers `DELETING` and the record is gone at once.
- Names need not be unique.
- An empty string as `entries` means no entries. The language of a dictionary cannot change while a feed uses it.
- `AssociateFeed` answers `ConflictException` for a second resource, for an `ARCHIVED` feed and for an output name that the feed has. The same resource again is allowed.
- A second clipping output answers `ValidationException`.
- `GetFeedPolicy` and `DeleteFeedPolicy` answer `ResourceNotFoundException` for a feed without a policy. `GetFeedPolicy` answers the text as it was sent; AWS changes its spaces.

## Checks

`test/e2e/catalog_fixtures/elementalinference.json` runs every served operation with boto3 1.45.8 through `test/e2e/aws_catalog_fixtures.py`: the refusals, a restart, a second team and the cleanup. `internal/aws/catalog/elemental_inference_test.go` moves the clock across the times of a schedule and checks the versions, the references, the quotas and the permissions.
