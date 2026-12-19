# AWS AppConfig rollouts

AppConfig runs per team and Region in the team's own SQLite database. Applications, environments, configuration profiles and deployment strategies keep their earlier metadata behavior. This page covers the nine operations added for hosted versions, validation and rollouts. Every other official operation (account settings, extensions, `GetConfiguration`) returns HTTP 501 `UnknownOperationException`. The operation and shape definitions come from the pinned botocore 1.41.6 model.

| Operations | Behavior |
| --- | --- |
| CreateHostedConfigurationVersion, GetHostedConfigurationVersion, ListHostedConfigurationVersions, DeleteHostedConfigurationVersion | Versions belong to a profile whose `LocationUri` is `hosted`. The body is the raw content and `Content-Type`, `Description`, `VersionLabel` and `Latest-Version-Number` are request headers. Numbers start at 1 and are never reused after a delete. A stale `Latest-Version-Number` returns `ConflictException`. A label must contain a non-digit. Listing is newest first, filters on `version_label` (a trailing `*` matches by prefix, otherwise the label must match exactly) and pages with a token bound to the profile and filter. |
| ValidateConfiguration | Runs the profile's `JSON_SCHEMA` validators against one version, given by number or label, and returns 204. Without validators it only checks that the version exists. |
| StartDeployment, GetDeployment, ListDeployments, StopDeployment | One deployment runs per environment at a time ([deploy one configuration at a time](https://docs.aws.amazon.com/appconfig/latest/userguide/appconfig-deploying.html)); a second start returns `ConflictException`. Validators run first and a failing version starts nothing. Deployment numbers increase per environment. Lists are newest first ([ListDeployments](https://docs.aws.amazon.com/appconfig/2019-10-09/APIReference/API_ListDeployments.html)). |

## Rollout schedule

The deployment stores its start time and the duration, growth factor and bake time of the strategy at that moment. Later strategy changes do not alter it. The server computes everything else on each read from the engine clock; no background task exists, so a restart changes nothing.

- DEPLOYING until the deployment time ends, then BAKING for the final bake time, then COMPLETE.
- Linear growth adds the growth factor at evenly spaced steps over the deployment time, as in the [documented 10 hour, 20 percent example](https://docs.aws.amazon.com/appconfig/latest/userguide/appconfig-creating-deployment-strategy.html). `PercentageComplete` is 0 at the start and 100 when the deployment time ends. A zero deployment time is 100 at once.
- `EventLog` is derived the same way: `DEPLOYMENT_STARTED`, one `PERCENTAGE_UPDATED` per step, `BAKE_TIME_STARTED`, `DEPLOYMENT_COMPLETED`.
- StopDeployment without `AllowRevert` works only on a DEPLOYING deployment and yields ROLLED_BACK. With `AllowRevert` it also rolls back a BAKING one, and reverts the latest COMPLETE deployment within 72 hours ([StopDeployment](https://docs.aws.amazon.com/appconfig/2019-10-09/APIReference/API_StopDeployment.html)). A stopped deployment never advances again. A refused stop changes nothing.
- The environment `State` follows its latest deployment: DEPLOYING while DEPLOYING or BAKING, then READY_FOR_DEPLOYMENT, ROLLED_BACK or REVERTED.

## Validators

A `JSON_SCHEMA` validator is checked when the profile is saved. The simulator implements this draft-4 subset: `type`, `properties`, `required`, `additionalProperties`, `items` (single schema), `enum`, `minimum`, `maximum` (with boolean exclusive forms), `minLength`, `maxLength`, `pattern` (Go RE2, at most 2,000 compiled instructions), `minItems`, `maxItems`, `uniqueItems`, `minProperties`, `maxProperties`, `allOf`, `anyOf`, `oneOf`, `not`, and `$ref` to the schema's own `definitions` (recursive references are refused, and the schema expanded through its references may not exceed 2,000 nodes). Every node visited, element compared (`uniqueItems` hashes each element once), enum candidate and string scanned (its length times the compiled size of the pattern, divided by 8) is charged against a cap of one million steps, and a validation that reaches it fails with a `bound` violation instead of running on. Any other keyword is refused with `BadRequestException`, so no constraint is silently ignored. A failing version returns `BadRequestException` with `Reason` `InvalidConfiguration` and `Details.InvalidConfiguration` rows (`Constraint`, `Location` as a JSON pointer, `Reason`, `Type`, `Value`). The row texts are the simulator's own; AWS publishes none. A `LAMBDA` validator is stored but any validation that reaches it is refused, because the simulator cannot invoke Lambda.

## Authorization

Each operation is evaluated as `appconfig:<Operation>` against every resource the [Service Authorization Reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsappconfig.html) lists for it, from one policy snapshot: the application plus the profile (version operations and ValidateConfiguration), environment (ListDeployments), environment and deployment (GetDeployment, StopDeployment), or profile, environment and deployment strategy (StartDeployment). The reference gives the hosted-version ARN without a version segment, so the profile ARN stands for it. An explicit denial on any ARN wins and every ARN must be allowed. Authorization comes before any not-found answer, so a denied caller learns nothing about existence.

## Limits and refusals

- Content is at most 256 KiB per request (the official quota is 2,048 KB); a larger body returns `PayloadTooLargeException` (HTTP 413) with `Limit` 256. A profile holds 50 versions per profile and 8 MiB per team. The last two are local budgets and return `ServiceQuotaExceededException`.
- Not verified against AWS: the list order of hosted versions, the revert-only-latest rule, and the refusal to delete a version, environment, profile or strategy that an in-progress deployment uses. The last returns `ConflictException` where the operation models it and `BadRequestException` otherwise.
- Refused: external `LocationUri` profiles, feature flag profiles and profiles with a `KmsKeyIdentifier` for hosted versions, EXPONENTIAL strategies (the guide gives the step percentages but not their timing), predefined `AppConfig.*` strategies, `Tags`, `KmsKeyIdentifier` and `DynamicExtensionParameters` on StartDeployment. The live API reference also lists `LatestDeploymentNumber`, which the pinned model lacks, so it is rejected as an unknown member.
- Text members (`Description`, `VersionLabel`, `ContentType`) containing control characters are refused.
- Duplicate version labels are accepted, as the pinned model does not forbid them; a deployment that names an ambiguous label is refused and the number must be used. AWS behavior for duplicates was not verified.
- `EventLog` is oldest first. AWS's own example order for a multi-event log was not verified.
- A validator stored by an earlier release that this release refuses (an unsupported keyword, a recursive reference, or a pattern over 2,000 compiled instructions) is not an error of the simulator: ValidateConfiguration and StartDeployment answer `BadRequestException` with a `validator` row in `Details.InvalidConfiguration`, and the profile can still be read, updated or deleted.
- Content is not validated when a version is created, only by ValidateConfiguration and StartDeployment.
- Deleting a profile deletes its versions. Deleting an environment deletes its deployment history. A finished deployment survives its profile.

## Data plane

`StartConfigurationSession` and `GetLatestConfiguration` are not served. AWS decides which clients see the new version during a gradual rollout, and neither the algorithm nor the client identity is documented, so a faithful answer cannot be derived from the deployed version and the strategy. Serving only the finished state would hide the rollout. Read rollout progress through `GetDeployment`, `ListDeployments` and the environment state instead.

The console panel under **AWS service catalog** shows the versions, validation results, deployments and event log, and starts, stops (DEPLOYING or BAKING) and reverts (COMPLETE) through the same API. Use synthetic content.

`test/e2e/appconfig_rollout.py` drives the whole workflow with boto3 against a built binary, including a restart. It is a manual script (`python3 test/e2e/appconfig_rollout.py` with `SIMULATOR_BINARY` set); no CI step runs it. The `appconfig` catalog fixture, which `test/e2e/aws_catalog_fixtures.py` runs, covers every operation.
