# AWS Launch Wizard

Launch Wizard deployments provision real workloads (EC2 instances, CloudFormation stacks, resource groups and software such as SAP HANA), and its workloads and deployment patterns are an AWS-owned catalog that no API operation lets a caller author. The simulator therefore provisions nothing and has no workloads of its own. The operator supplies local workload definitions in a JSON file named at start-up; the simulator validates deployment specifications against the selected pattern, records each accepted deployment as `FAILED` with the events that say why, and removes it on delete. The scope of [issue #199](https://github.com/susumutomita/TenkaCloudSimulator/issues/199) is this validation and the record of errors and cleanup. No deployment is ever provisioned.

All twelve operations of the pinned official model (botocore 1.41.6, API version 2018-05-10, REST JSON, `POST /<operation>` and `/tags/{resourceArn}`) are served. `GetDeploymentPatternVersion`, `ListDeploymentPatternVersions` and `UpdateDeployment` appear in the current API reference but not in the pinned model, so they are not served (a request to their paths answers HTTP 404 `UnknownOperationException`, as any path that names no pinned operation does). Deployments are regional: they are stored per Region in the team's SQLite database, an ARN is `arn:aws:launchwizard:<region>:<account>:deployment/<id>`, and a request signed for another Region neither sees nor changes them.

## Operator-supplied workload definitions

```
tenkacloud-simulator --launchwizard-workloads-file workloads.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up and used for every Region. It is validated whole and a bad file stops the start; nothing is half loaded. Without the flag `ListWorkloads` returns an empty list, and every workload name answers `ResourceNotFoundException`.

```json
{"workloads": [{
  "workloadName": "LocalApp", "displayName": "Local application", "status": "ACTIVE",
  "deploymentPatterns": [{
    "deploymentPatternName": "Single", "status": "ACTIVE", "workloadVersionName": "v2026-01",
    "specifications": [
      {"name": "KeyPairName", "required": "Yes", "description": "EC2 key pair name."},
      {"name": "EnableEbsVolumeEncryption", "required": "Yes", "allowedValues": ["Yes", "No"]},
      {"name": "EbsKmsKeyArn", "required": "Yes",
       "conditionals": [{"name": "EnableEbsVolumeEncryption", "comparator": "Equal", "value": "Yes"}]}]}]}]}
```

Members follow the official output shapes (`WorkloadData`, `WorkloadDeploymentPatternData`, `DeploymentSpecificationsField`, `DeploymentConditionalField`); optional text members are `displayName`, `description`, `documentationUrl`, `iconUrl`, `statusMessage` and `workloadVersionName`. A member name must be exact (letter case included) and appear once per object, and exactly one document may follow. Checks from the pinned model: `workloadName` 1 to 100 characters matching `^[A-Za-z][a-zA-Z0-9-_]*$`; `deploymentPatternName` 1 to 256 matching `^[A-Za-z0-9][a-zA-Z0-9-]*$`; `workloadVersionName` 5 to 30; `status` one of `ACTIVE`, `INACTIVE`, `DISABLED`, `DELETED`; 1 to 100 specification fields, each named like a specification key (3 to 256 characters of `[a-zA-Z0-9-:]`); allowed and condition values 1 to 1,500 characters; 1 to 5 conditionals with comparator `Equal` or `NotEqual` (as `DeploymentConditionalField` documents) naming another field of the same pattern. The model leaves the values of `required` undocumented; the file uses `Yes` and `No`, the vocabulary of the Launch Wizard for SAP specification tables. Local limits (the simulator's choice): 100 workloads, 100 patterns per workload, 1,000 allowed values per field, text members of at most 2,048 bytes. Names and values must be unique where they identify something.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| ListWorkloads, GetWorkload, ListWorkloadDeploymentPatterns, GetWorkloadDeploymentPattern | Read the operator file. A missing workload or pattern answers `ResourceNotFoundException` (HTTP 404). |
| CreateDeployment | Authorizes first. The workload and pattern must exist (`ResourceNotFoundException`) and be `ACTIVE` (`ValidationException`). Each specification name must be a field of the pattern, a value must be one of `allowedValues` when the field has them, and a field with `required` `Yes` must be present when all of its conditionals hold (`Equal`: the named field carries the value; `NotEqual`: it is absent or carries another value). Every problem is listed in one `ValidationException`. Content inside stringified JSON values is not checked, as the SAP guide says the dry run does not check it either. A valid request stores the deployment with status `FAILED` and two events: `SpecificationValidation` (`COMPLETED`) and `ResourceProvisioning` (`FAILED`, reason "The simulator does not provision Launch Wizard workloads; no resources were created."). |
| CreateDeployment with `dryRun` | After authorization and the same checks, answers `DryRunOperation` and stores nothing. A caller denied `launchwizard:CreateDeployment` (or `launchwizard:TagResource` for a tagged request) receives `UnauthorizedOperation`. Both answer HTTP 400 like the simulator's Migration Hub dry run; AWS documents the codes but not their status. |
| GetDeployment | Returns `createdAt` (epoch seconds), `deploymentArn`, `id`, `name`, `patternName`, `specifications` (as given, passwords included; whether AWS masks them is not verified), `status`, `tags` and `workloadName`. `resourceGroup` and `deletedAt` are never reported. |
| ListDeployments | Filters `WORKLOAD_NAME` and `DEPLOYMENT_STATUS`; values of one filter are joined with OR as documented, several filters with AND (the simulator's choice). A filter without a name answers `ValidationException`; one without values matches nothing. |
| ListDeploymentEvents | The two events of the deployment, in order, with `timestamp` in epoch seconds. |
| DeleteDeployment | Removes the deployment and its events at once, because nothing was provisioned to clean up, and answers `status` `DELETED`. Later reads answer `ResourceNotFoundException` (AWS would keep the deployment as `DELETED`; see below). |
| TagResource, UntagResource, ListTagsForResource | By deployment ARN. At most 200 tags per deployment (the model's map limit applied to the stored total; `ValidationException`). Keys must match the model's `TagKey` pattern `^(?!aws:)[a-zA-Z+-=._:/]+$` (the simulator applies its character class and the `aws:` refusal separately, because the engine cannot compile the lookahead). An ARN of another account, Region or resource type answers `ResourceNotFoundException` after authorization. |

The statuses `COMPLETED`, `CREATING`, `IN_PROGRESS`, `VALIDATING` and the `DELETE_` statuses are never stored. Event names are the simulator's own, because AWS documents none. Deployment IDs are UUIDs (the AWS format is not documented), and deployment names need not be unique (no rule is documented; the SAP guide's advice to use alphanumeric names only is not enforced beyond the model pattern). Lists default to 100 items per page (no default is documented) and their `nextToken` is bound to the operation, Region and filters.

## Quotas, storage and IAM

The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/launchwizard.html) lists three quotas per account and Region. Active deployments (75, status other than `DELETED`) is counted inside the write transaction and answers `ResourceLimitException` (HTTP 400). In-progress deployments (10) cannot be reached because no deployment is ever in progress.

Deleted deployments are a difference from AWS. AWS keeps a deleted deployment with status `DELETED` and counts it toward the Deployments quota (300, all deployments). The simulator removes a deleted deployment at once, so it never reports `deletedAt`, a `DEPLOYMENT_STATUS` filter of `DELETED` matches nothing, and the Deployments quota of 300 cannot be reached.

Deployments live in `aws_lw_deployments` and `aws_lw_events` of the team's SQLite database and survive a restart; start-up writes no row. A damaged stored row answers HTTP 500 and is left as it was. This is a new service, so no rows of an earlier release exist to upgrade.

IAM follows the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/launchwizard/launchwizard.json): `launchwizard:<Operation>` for each operation. CreateDeployment, DeleteDeployment, GetDeployment, TagResource, UntagResource and ListTagsForResource are checked on the deployment ARN; a CreateDeployment that carries tags is also checked for `launchwizard:TagResource` on the new deployment, which the reference lists as an authorized action of CreateDeployment. ListDeployments, ListDeploymentEvents and the four workload operations have no resource type and are checked on `*`. Authorization comes before any lookup, so a denied caller cannot tell whether a deployment or workload exists. AccessDeniedException answers HTTP 403, as the API reference's common errors list it. The condition keys `aws:RequestTag`, `aws:ResourceTag` and `aws:TagKeys` are not evaluated. No other AWS service is called: Launch Wizard's dependencies (EC2, CloudFormation, Resource Groups, S3 media, IAM roles) are not used because nothing is provisioned.

## Console and SDK

Open **AWS service catalog** and select **AWS Launch Wizard**. The panel lists the operator's workloads and patterns (following `nextToken`), shows the selected pattern's specification fields, runs a dry run or creates a deployment from a name and a JSON object of specifications, lists deployments ten per page, shows the events of the selected deployment and deletes one after confirmation. Each list keeps its own error, and changing a selection aborts the load of the previous one. It calls the same API as boto3. `test/e2e/catalog_fixtures/launch-wizard.json` runs with the catalog fixtures (SDK lifecycle, a second team's isolation and a restart); `test/e2e/launch_wizard_workflow.py` drives the SDK and the console through a restart and is run by hand.

Official references: [API reference](https://docs.aws.amazon.com/launchwizard/latest/APIReference/API_Operations.html) · [CreateDeployment](https://docs.aws.amazon.com/launchwizard/latest/APIReference/API_CreateDeployment.html) · [DeleteDeployment](https://docs.aws.amazon.com/launchwizard/latest/APIReference/API_DeleteDeployment.html) · [GetWorkloadDeploymentPattern](https://docs.aws.amazon.com/launchwizard/latest/APIReference/API_GetWorkloadDeploymentPattern.html) · [DeploymentConditionalField](https://docs.aws.amazon.com/launchwizard/latest/APIReference/API_DeploymentConditionalField.html) · [Common errors](https://docs.aws.amazon.com/launchwizard/latest/APIReference/CommonErrors.html) · [Launch Wizard for SAP API details (dry run)](https://docs.aws.amazon.com/launchwizard-sap/latest/userguide/lw-sap-deploy-api-reference.html) · [Endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/launchwizard.html) · [Service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/launchwizard/launchwizard.json)
