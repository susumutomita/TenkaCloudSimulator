# Amazon CodeCatalyst projects in a local team

Use the console, the embedded API reference or boto3 to create a project in
an existing space, edit its description and inspect workflow metadata. AWS
[closed new customer access on November 7, 2025](https://docs.aws.amazon.com/codecatalyst/latest/userguide/migration.html).
The service still supports existing customers. This simulator models that
starting point with operator-supplied synthetic data.

## Start with an existing space

Save this example as `spaces.json`. Use a separate database and token file
for each team. The file holds metadata only. The simulator never reads
the repository, branch or YAML file named in a workflow.

```json
{
  "spaces": [{
    "name": "demo",
    "displayName": "Demo",
    "regionName": "us-west-2",
    "projects": [{
      "displayName": "Sample",
      "workflows": [{
        "id": "ea19b496-a377-4501-9f34-946fe5eae154",
        "name": "Build",
        "sourceRepositoryName": "repo",
        "sourceBranchName": "main",
        "definition": { "path": ".codecatalyst/workflows/build.yaml" },
        "status": "ACTIVE",
        "runMode": "QUEUED"
      }]
    }]
  }]
}
```

```sh
dist/tenkacloud-simulator --listen 127.0.0.1:4566 --state ./team.sqlite \
  --token-file ./team-token --codecatalyst-fixture ./spaces.json
```

Open `/_simulator/console/#/codecatalyst` as the local operator. Select **Sample**
and **Build** to inspect the imported metadata. Select **Create project**, enter
a name and save. The **CodeCatalyst API reference** link opens
`/_simulator/docs/codecatalyst.html`. Choose **ListProjects**, set
`spaceName` to `demo` and send the request. The new project appears in
the same space. The reference uses the signed-in local session.

A new database starts with no spaces unless supplied with a fixture. The
operator can omit `projects`, `workflows` and the descriptions. The
first import and its receipt commit together. Invalid input aborts the
whole import. On restart, omit the flag or supply the same data. The
simulator refuses a different import for that database. Deleting a space
or project is permanent even when the flag remains set.

## Use the SDK

Use an unsigned local client. Send the existing simulator operator token
in `X-Simulator-Token` and the routing hint `X-Simulator-Service: codecatalyst`.
Never enter a personal access token or AWS credentials. Here `operator_token`
is the operator's existing local token.

```python
from contextlib import closing
import boto3
from botocore import UNSIGNED
from botocore.config import Config

def list_projects(operator_token):
    client = boto3.client("codecatalyst", endpoint_url="http://127.0.0.1:4566",
                          region_name="us-west-2",
                          config=Config(signature_version=UNSIGNED, proxies={}))
    def local(request, **kwargs):
        request.headers["X-Simulator-Service"] = "codecatalyst"
        request.headers["X-Simulator-Token"] = operator_token
    client.meta.events.register("before-sign.codecatalyst", local)
    with closing(client):
        return client.list_projects(spaceName="demo")["items"]
```

## REST JSON contract

The API version is `2022-09-28`. All paths start with `/v1/spaces`.
Operations return HTTP 200 except for project creation, which returns 201.
In the table, `S` means the space name, `P` the canonical project name and
`W` the workflow UUID.

| Operation | Method and suffix | Input and effect |
| --- | --- | --- |
| [ListSpaces](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_ListSpaces.html) | POST, no suffix | Optional JSON `nextToken`. Up to 25 spaces per page. |
| [GetSpace](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_GetSpace.html) | GET `/S` | Read the space, including its home region. |
| [UpdateSpace](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_UpdateSpace.html) | PATCH `/S` | Supply `description` to replace or clear it. |
| [DeleteSpace](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_DeleteSpace.html) | DELETE `/S` | Local restriction to empty spaces. |
| [CreateProject](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_CreateProject.html) | PUT `/S/projects` | Required `displayName`, optional `description`. Returns the project name to use in subsequent calls. |
| [ListProjects](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_ListProjects.html) | POST `/S/projects` | Optional JSON `nextToken` and `maxResults`. No filters. |
| [GetProject](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_GetProject.html) | GET `/S/projects/P` | Read a project in this space only. |
| [UpdateProject](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_UpdateProject.html) | PATCH `/S/projects/P` | Supply `description` to replace or clear it. |
| [DeleteProject](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_DeleteProject.html) | DELETE `/S/projects/P` | Atomically removes the project and imported workflow metadata. Reusing the name starts an empty project. |
| [ListWorkflows](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_ListWorkflows.html) | POST `/S/projects/P/workflows` | Optional **query** `nextToken` and `maxResults`. No `sortBy`. |
| [GetWorkflow](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_GetWorkflow.html) | GET `/S/projects/P/workflows/W` | Read the definition path, source, mode, status and timestamps. |

Lists use name order for spaces and projects, UUID order for workflows.
`maxResults` accepts 1–100 and defaults to 25. Each opaque cursor belongs
to one row in its team's parent collection. Deleting that row invalidates
the cursor. There is no snapshot across calls. These operations do not
take an idempotency token. After an uncertain write, read the state before
retrying. Repeating a create with a conflicting name returns 409.

## Bounds and authorization

- The [global endpoint](https://docs.aws.amazon.com/general/latest/gr/codecatalyst.html)
  covers `us-west-2` and `eu-west-1`. The imported space determines the region.
  The simulator enforces [100 projects per space](https://docs.aws.amazon.com/codecatalyst/latest/userguide/projects-quotas.html).
  Its own bounds are a 1 MiB regular fixture file, 100 spaces, 100 workflows per
  project and 16 KiB per request body. [Per-user space quotas](https://docs.aws.amazon.com/codecatalyst/latest/userguide/spaces-quotas-limits.html)
  and throttling are outside this scope.
- Names and display names take 3–63 ASCII letters and digits, with single
  hyphens, dots or underscores between groups. Display names can also use
  single spaces. The local project name lowercases the display name and
  replaces spaces with hyphens. A nonempty description begins with a letter
  or digit and allows up to 200 characters in the API's ASCII character set.
- An imported workflow requires all fields shown in the example. Its status
  is `ACTIVE` or `INVALID` and its mode is `QUEUED`, `PARALLEL` or
  `SUPERSEDED`. Creation and modification times both record the first local
  import. Workflow, repository and branch names are limited to 100 bytes each.
  A relative YAML path under `.codecatalyst/workflows/` is limited to 256 bytes.
- The public API uses bearer authentication and [CodeCatalyst roles](https://docs.aws.amazon.com/codecatalyst/latest/userguide/ipa-roles.html).
  The local gate requires a trusted operator credential and the selected
  `simulator-admin` identity. It rejects participants, temporary SDK identities
  and the Authorization header. An IAM allow cannot grant this access. No
  SigV4 action or ARN mapping is asserted for these bearer operations.
- Required local dependencies are the existing team token authority and
  SQLite database. No other AWS service is called. [Connected account roles](https://docs.aws.amazon.com/codecatalyst/latest/userguide/ipa-iam-roles.html),
  personal access tokens, sign-in, repositories, developer environments,
  billing, CloudFormation and Lambda integration are outside this scope.
  The API has no direct CreateSpace or CreateWorkflow operation. Reading
  imported metadata never starts a workflow or claims a successful run.

The local perimeter returns 401 for missing or foreign authentication.
The service reports `AccessDeniedException` (403), `ValidationException`
(400), `ResourceNotFoundException` (404), `ConflictException` (409)
and `ServiceQuotaExceededException` (402). Unsupported routes, including
[StartWorkflowRun](https://docs.aws.amazon.com/codecatalyst/latest/APIReference/API_StartWorkflowRun.html),
return the local `UnsupportedOperationException` (501). The SDK and browser
acceptance flow is in [test/e2e/codecatalyst.py](../test/e2e/codecatalyst.py).
