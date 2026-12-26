# Amazon Nova Act

The simulator serves 14 of the 16 operations of the `nova-act` API: workflow definitions, workflow runs, sessions and acts. They are the records that a client keeps about its browser automation, and the client itself moves them from start to end.

**No model and no browser runs.** `InvokeActStep` asks the Nova Act model for the next browser action. The simulator has no such model and invents no answer: the operation returns `UnknownOperationException` with HTTP 501 and changes nothing. A real agent therefore stops at its first step; a program that creates the records and reports their result works.

Sources read on 2026-12-25: the botocore 1.45.8 model `nova-act/2025-08-22`, the [API reference](https://docs.aws.amazon.com/nova-act/latest/APIReference/API_Operations.html), the user guide pages on [availability](https://docs.aws.amazon.com/nova-act/latest/userguide/what-is-nova-act.html), [quotas](https://docs.aws.amazon.com/nova-act/latest/userguide/load-balancer-limits.html) and [IAM](https://docs.aws.amazon.com/nova-act/latest/userguide/security-iam-service-with-iam.html), the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_nova-act.html), and the official Python SDK `nova-act` 4.0.304.0.

## A run from start to end

```python
import boto3  # 1.45.8, see test/e2e/requirements-newer-models.txt

nova = boto3.client('nova-act', region_name='us-east-1', endpoint_url='http://127.0.0.1:4566')
nova.create_workflow_definition(name='shop')
run = nova.create_workflow_run(workflowDefinitionName='shop', modelId='nova-act-latest', clientInfo={'compatibilityVersion': 1})
where = {'workflowDefinitionName': 'shop', 'workflowRunId': run['workflowRunId']}
session = nova.create_session(**where)['sessionId']
act = nova.create_act(**where, sessionId=session, task='Put milk in the cart')['actId']
nova.update_act(**where, sessionId=session, actId=act, status='SUCCEEDED')
nova.update_workflow_run(**where, status='SUCCEEDED')
```

Use the endpoint and the credentials that the simulator shows. The Python SDK `nova-act` writes the address of AWS into its code, so it cannot be pointed at the simulator; use boto3.

## Operations and permissions

`<definition>` is `arn:aws:nova-act:us-east-1:<account>:workflow-definition/<name>` and `<run>` is `<definition>/workflow-run/<id>`. An operation with two resources must be allowed on both. The service has no condition keys and no tags.

| Operation | Resources of the IAM action of the same name |
| --- | --- |
| `CreateWorkflowDefinition`, `GetWorkflowDefinition`, `DeleteWorkflowDefinition`, `CreateWorkflowRun`, `ListWorkflowRuns`, `ListActs` | `<definition>` |
| `GetWorkflowRun`, `UpdateWorkflowRun`, `DeleteWorkflowRun`, `CreateSession`, `ListSessions`, `CreateAct`, `UpdateAct` | `<definition>` and `<run>` |
| `ListWorkflowDefinitions` | `*` |
| `InvokeActStep`, `ListModels` | Not served: HTTP 501. AWS does not document the compatibility versions that `ListModels` must report. |

## States

| Record | States |
| --- | --- |
| Workflow definition | `ACTIVE` |
| Workflow run | `RUNNING`, then `SUCCEEDED`, `FAILED` or `TIMED_OUT` |
| Act | `RUNNING`, `PENDING_CLIENT_ACTION`, `PENDING_HUMAN_ACTION`, then `SUCCEEDED`, `FAILED` or `TIMED_OUT` |

- `UpdateWorkflowRun` and `UpdateAct` set the status. The first final status sets `endedAt` and stays. The same status again succeeds, because the model marks both operations as idempotent.
- A run is `TIMED_OUT` one week after its start and an act after 24 hours. These are the documented quotas.
- A deletion answers `DELETING` with HTTP 202, and the record is gone at once. With a definition go its runs, sessions and acts; with a run its sessions and acts.

## Choices of the simulator

AWS does not document these, so they can differ from AWS:

- Another status after a final one: `ValidationException` with the reason `InvalidStatus`. The status `DELETING` in `UpdateWorkflowRun` gets the same answer.
- `CreateSession` or `CreateAct` in a run that has ended: `ConflictException`. An act can still be updated after its run has ended, and the end of a run does not change its acts.
- `ListActs` with a run or session ID that does not exist: an empty list. An unknown workflow definition is `ResourceNotFoundException`.
- Lists without `sortOrder` ascend by creation.
- `resourceType` in an error is `workflowDefinition`, `workflowRun`, `session` or `act`.
- `modelId` is stored as sent. No list of models exists to compare it with.
- At most 1,000 workflow definitions (AWS: 100,000), 1,000 runs per definition, 100 sessions per run and 200 acts per session. One more definition, session or act answers `ServiceQuotaExceededException` with the `quotaCode` `simulator-limit`, which is not a code of AWS. One more run answers `ValidationException`, because `CreateWorkflowRun` has no quota error in the model. A request has at most 256 KiB, so the AWS quota of 350 KB for tool specifications is never reached. Request rates are not limited.
- The simulator keeps at most 10,000 client tokens of all catalog services for 24 hours, and boto3 sends one with every creation. One more creation gets the errors of the previous point.

## What is refused or not kept

| Input | Behaviour |
| --- | --- |
| `exportConfig` | `ValidationException`: nothing would be exported to Amazon S3. |
| `logGroupName` | `ValidationException`: no log would be written. |
| `task`, `toolSpecs`, `clientInfo`, `error` of `UpdateAct` | Checked against the model, then discarded. No operation of the API returns them, and the simulator keeps no prompts. |
| Another Region than us-east-1 | `ValidationException`: the user guide names US East (N. Virginia) only. |

No answer has a `traceLocation`.

## Console

The service catalog has a tab for each of the four records. `ListActs` lists the acts of a workflow definition, whatever their run and session, so the **Acts** tab asks for the name of the definition. The form that creates an act asks for the IDs of the run and the session, which the other two tabs show. An act that is opened from the list is edited under its own run and session.

## Checks

`test/e2e/catalog_fixtures/nova-act.json` runs every served operation with boto3 1.45.8 through `test/e2e/aws_catalog_fixtures.py`: the refusals, a restart, a second team and the cleanup. `internal/aws/catalog/nova_act_test.go` moves the clock to the timeouts and checks both IAM resources. `test/e2e/catalog_panel_transitions.py` creates a definition, a run, a session and an act in the console and ends the act.
