# Amazon Fraud Detector

The simulator stores Amazon Fraud Detector resources and evaluates the rules of a detector version locally. It trains no model and stores no event. Each team runs its own process, SQLite database and token authority, and every Region keeps its own resources. The operations use the AWS JSON 1.1 protocol of the pinned botocore 1.41.6 model (`AWSHawksNestServiceFacade`).

Amazon Fraud Detector stopped accepting new customers on November 7, 2025; existing customers keep using it. [Amazon Fraud Detector availability change](https://docs.aws.amazon.com/frauddetector/latest/ug/frauddetector-availability-change.html). The simulator behaves like the account of an existing customer. AWS lists endpoints in us-east-1, us-east-2, us-west-2, ap-southeast-1, ap-southeast-2 and eu-west-1 ([endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/fraud-detector.html)); the simulator serves the service in each of its own Regions, including ap-northeast-1, where AWS has no endpoint.

## Operations

| Data | Operations | Local state |
| --- | --- | --- |
| Entity types, labels, outcomes | PutEntityType, GetEntityTypes, DeleteEntityType, PutLabel, GetLabels, DeleteLabel, PutOutcome, GetOutcomes, DeleteOutcome | Name, description and tags. A Region holds 100 entity types, 100 labels and 5,000 outcomes (documented quotas). A delete fails with `ConflictException` while an event type (entity type, label) or a rule version (outcome) names the record. |
| Variables | CreateVariable, UpdateVariable, GetVariables, DeleteVariable | `dataSource` must be `EVENT`. The default value must match the data type ([Variables](https://docs.aws.amazon.com/frauddetector/latest/ug/variables.html)); an empty default is accepted for STRING and DATETIME. A Region holds 5,000 variables. A variable named by an event type cannot be deleted. |
| Lists | CreateList, UpdateList, GetListsMetadata, DeleteList | Metadata only. Elements are refused, and a rule cannot use a list. |
| Event types | PutEventType, GetEventTypes, DeleteEventType | Variables, labels and entity types must exist. Variables and labels cannot be removed once added ([Event type](https://docs.aws.amazon.com/frauddetector/latest/ug/event-type.html)). `eventIngestion` must be sent as `DISABLED` and `eventOrchestration.eventBridgeEnabled` must be false or absent. A Region holds 100 event types. An event type used by a detector or a model cannot be deleted. |
| Detectors | PutDetector, GetDetectors, DescribeDetector, DeleteDetector | A detector names one existing event type. A Region holds 100 detectors. A detector with detector versions or rule versions cannot be deleted. |
| Rules | CreateRule, GetRules, UpdateRuleMetadata, UpdateRuleVersion, DeleteRule | CreateRule stores version 1; UpdateRuleVersion stores the version after the newest stored one, so after the newest version is deleted its number is used again. Whether AWS reuses the number was not verified. The expression is checked when the rule is written. A Region holds 5,000 rules. A rule version used by an ACTIVE or INACTIVE detector version cannot be deleted ([delete a rule version](https://docs.aws.amazon.com/frauddetector/latest/ug/delete-detector.html)). |
| Detector versions | CreateDetectorVersion, GetDetectorVersion, UpdateDetectorVersion, UpdateDetectorVersionMetadata, UpdateDetectorVersionStatus, DeleteDetectorVersion | A version starts as DRAFT with at least one rule version of its detector and takes the number after the newest stored one, so the number of a deleted newest version is used again (not verified against AWS). Only a DRAFT version can be updated. The status changes are DRAFT to ACTIVE, ACTIVE to INACTIVE and INACTIVE to ACTIVE ([UpdateDetectorVersionStatus](https://docs.aws.amazon.com/frauddetector/latest/api/API_UpdateDetectorVersionStatus.html)). A detector holds 100 DRAFT versions. An ACTIVE version cannot be deleted. |
| Models | CreateModel, GetModels, UpdateModel, DeleteModel | Metadata only: ID, type, description and event type. A Region holds 50 models. No model version can be created. |
| Predictions | GetEventPrediction | Evaluates the rules of the named detector version, or of the ACTIVE version, and returns the matched rules with their outcomes. `modelScores` and `externalModelOutputs` are always empty. Nothing is stored. |
| Tags | TagResource, UntagResource, ListTagsForResource | Every stored kind, by ARN. At most 50 tags per resource (simulator limit). A key that begins with `aws:`, in any letter case, is refused with `ValidationException` here and by every operation that takes tags, as in other catalog services; the model's pattern allows it, and what AWS answers was not verified. |

Every other official operation answers HTTP 501 `UnknownOperationException`: CreateModelVersion and the other model version operations, PutExternalModel, SendEvent, GetEvent, DeleteEvent, UpdateEventLabel, the batch import and batch prediction jobs, GetEventPredictionMetadata, ListEventPredictions, BatchCreateVariable, BatchGetVariable, GetListElements, DeleteEventsByEventType, PutKMSEncryptionKey and GetKMSEncryptionKey.

## Rule expressions

A rule expression follows the [Rule language reference](https://docs.aws.amazon.com/frauddetector/latest/ug/rule-language-reference.html): `$variable`, numbers, double-quoted strings, `null`, the comparisons `==`, `!=`, `>`, `>=`, `<`, `<=`, `in` and `not in` with a bracketed list, `+ - * / %`, `!`, `and`, `or`, parentheses, `#` comments, and the functions `regex_match`, `uppercase`, `lowercase`, `getcurrentdatetime`, `isbefore`, `isafter` and `getepochmilliseconds`. The expression must evaluate to a Boolean value, use only variables of the detector's event type and be shorter than 4,000 characters ([Rules](https://docs.aws.amazon.com/frauddetector/latest/ug/rules.html)). Anything else is refused with `ValidationException` when the rule is written: lists (`@name`), single-quoted strings, `true` and `false` literals and other functions.

The reference leaves these points open. The simulator's choices are its own and were not verified against AWS.

- `>`, `>=`, `<` and `<=` compare numbers only. `==` and `!=` compare two numbers, two strings, two Booleans, two DateTime values, or anything with `null`.
- An Integer and a Float compare exactly. `/` always yields a Float. `%` keeps the sign of the dividend.
- A Boolean is compared with the strings `"True"` and `"False"`, as in the examples of the reference.
- A DateTime is compared with a string literal in the form `2019-11-30T13:01:01Z`, with optional fractional seconds.
- `regex_match(pattern, value)` needs a string literal as its pattern and matches the whole value with Go's RE2 syntax. In a string, `\"` is a quotation mark and every other backslash stays as written.
- `getcurrentdatetime()` is the clock of the simulator. `getepochmilliseconds` returns milliseconds, as its description says; the example value on the page is not in milliseconds.
- An Integer overflow, a division by zero, a Float that is not finite, or a `null` operand of anything but `==` and `!=` fails the prediction with `ValidationException`. `or` stops at the first true value and `and` at the first false one, as documented.

## Predictions

GetEventPrediction requires `eventTypeName` to be the detector's event type and each entity type to belong to it. Every variable that is sent must belong to the event type and match its data type: an INTEGER is a 64-bit whole number, a FLOAT a finite decimal, a BOOLEAN `true` or `false` in any letter case, and a DATETIME and `eventTimestamp` have the form `2020-07-13T23:18:21Z` with optional fractional seconds. A variable that is not sent takes its default value. A DATETIME variable with an empty default that is not sent is `null`. These checks are the simulator's reading of the API reference.

`FIRST_MATCHED` returns the first rule, in the order of the detector version, whose expression is true. `ALL_MATCHED` returns every such rule in that order. Without `detectorVersionId` the ACTIVE version is used. A detector that does not exist answers `ResourceNotFoundException`. A detector without an ACTIVE version answers `ResourceNotFoundException` only when the caller may call GetEventPrediction on `detector-version/<detectorId>/*`, and `AccessDeniedException` otherwise, so that a caller refused the detector's versions cannot tell whether one is ACTIVE (a simulator rule). A named version is evaluated in any status. AWS documents that only one version can be ACTIVE at a time ([Create a detector version](https://docs.aws.amazon.com/frauddetector/latest/ug/create-a-detector-version.html)); the simulator moves the previously ACTIVE version to INACTIVE when another one is activated, which was not verified against AWS.

The request body is limited to 256 KiB, the documented size of a prediction request. `eventId`, entity IDs and `eventTimestamp` are validated and not stored, and `externalModelEndpointDataBlobs` must be empty.

## Errors, IAM and ARNs

Every modeled client error is HTTP 400, `AccessDeniedException` included, as the Errors section of each operation in the API reference states (for example [GetEventPrediction](https://docs.aws.amazon.com/frauddetector/latest/api/API_GetEventPrediction.html)). Operations that model no `ResourceNotFoundException` answer `ValidationException` for a missing resource: the delete operations other than DeleteDetectorVersion, UpdateDetectorVersionMetadata, CreateRule, PutDetector and CreateModel. A refused quota answers `ValidationException`, because no operation models a limit exception. A refused, denied or failed request changes nothing.

Each operation is authorized as `frauddetector:<Operation>` on the resource types the service authorization reference lists for it ([machine-readable reference](https://servicereference.us-east-1.amazonaws.com/v1/frauddetector/frauddetector.json)). PutDetector checks the detector and its event type. CreateRule, CreateDetectorVersion and UpdateDetectorVersion check the detector. CreateModel checks the model and its event type. GetEventPrediction checks the detector, the event type and the detector version. A list is authorized on the type's ARN with a `*` path. The reference lists no dependent action for any of these operations.

ARNs have the form `arn:aws:frauddetector:<region>:000000000000:<type>/<path>`. The reference documents the type prefixes. The paths `rule/<detectorId>/<ruleId>/<version>`, `detector-version/<detectorId>/<version>` and `model/<modelType>/<modelId>` are the simulator's and were not verified against AWS.

## Upgrades

Rows stored by the previous release (entity types, labels, outcomes, variables and lists) load unchanged. That release accepted any default value for a variable. Such a variable is listed as it is; UpdateVariable refuses to change it until a matching `defaultValue` is sent, and a prediction that needs the default fails with `ValidationException` and names the variable.

## Console and verification

Open **AWS service catalog** and select **Amazon Fraud Detector**. The detector page lists its detector versions and rule versions from DescribeDetector and GetRules and has a form that calls GetEventPrediction. The event type page lists the models of that event type from GetModels. The catalog pages also create and edit variables and lists and delete entity types, labels, outcomes, variables, lists, event types and detectors. Every other write (the Put operations, rules, detector versions and models) is made with the SDK or the API reference page.

`test/e2e/catalog_fixtures/frauddetector.json` runs in `make e2e` through `test/e2e/aws_catalog_fixtures.py`. `test/e2e/frauddetector_rules.py` drives the rule workflow with boto3, including a restart; no CI step runs it, so it is run by hand with `python -B test/e2e/frauddetector_rules.py` against `dist/tenkacloud-simulator`. The finite model `formal/FraudDetectorVersions.tla` covers the status changes, deletion guards and rule selection; it is not a proof of the Go code.
