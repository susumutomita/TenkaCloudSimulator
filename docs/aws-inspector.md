# Amazon Inspector

The simulator serves Lambda standard scanning: it reads the package metadata in the ZIP of each function that the team keeps in the simulator's own Lambda, and compares the versions with a vulnerability file that the operator supplies. It includes no vulnerability database and calls nothing outside. A finding is a finding of the simulator, not of AWS. Operations, members and errors come from the pinned botocore 1.41.6 model `inspector2`. The generated [service table](aws-catalog-services.md) lists every served operation.

## The operator's vulnerability file

```
tenkacloud-simulator --inspector-vulnerability-file vulnerabilities.json
```

```json
{
  "version": "2026-12-exercise",
  "vulnerabilities": [
    {
      "id": "LOCAL-2026-0001",
      "source": "exercise",
      "sourceUrl": "https://example.com/LOCAL-2026-0001",
      "severity": "HIGH",
      "description": "A synthetic vulnerability for the exercise.",
      "affected": [
        {"package": "flask", "introduced": "2.0", "fixed": "2.2.5"}
      ]
    }
  ]
}
```

- `version`, `id`, `source`, `description`, `affected` and `package` are required. `severity` is an official [Severity](https://docs.aws.amazon.com/inspector/v2/APIReference/API_Finding.html) value; without it the finding is `UNTRIAGED`.
- A range starts at `introduced` (inclusive; without it, at the first version) and ends before `fixed` (without it, no fixed version is known). Versions follow [PEP 440](https://peps.python.org/pep-0440/), and package names are compared after [PEP 503](https://peps.python.org/pep-0503/) normalization. `package` is the bare [PEP 508](https://peps.python.org/pep-0508/#names) name: a name with extras, a version, a space or a colon stops the start. Only Python packages can be named, because the simulator's Lambda runs Python only.
- The file is one JSON object of at most 1 MiB in a regular file. It is read once. An invalid file, or a member that the format does not have, stops the start. Participants cannot supply or change it through any API.
- Every finding's `description` names the file, its `version` and its SHA-256, and says that it is not a finding of the AWS vulnerability database.
- Without the file nothing is found. Coverage then says `PENDING_INITIAL_SCAN`, and BatchGetAccountStatus explains why.

## What a scan reads

A function's ZIP may hold Python sources and package metadata: files named `requirements.txt` and files in a `*.dist-info` directory, as `pip install --target` writes them. The metadata is never loaded as code; other files are still refused.

- `*.dist-info/METADATA`: the `Name` and `Version` headers (`packageManager` is `PYTHONPKG`).
- `requirements.txt`: the lines of the form `name==version`, with optional extras and hashes (`PIP`). Other lines name no exact version, so they are not compared. Environment markers are not evaluated.

Both files are read as UTF-8, or as UTF-16 when they start with its byte-order mark, as PowerShell writes them. A file that then still holds a NUL, such as UTF-16 without the mark, is unreadable.

While scanning is enabled, ListCoverage and ListFindings first scan each function whose code, configuration, role or tags changed since its last scan. A different vulnerability file, after a restart, scans every function again. Nothing runs in the background, so times are those of the scan.

## Operations

Every action needs the resource `*`, as in the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazoninspector2.html).

| Operation | IAM action | Behavior |
| --- | --- | --- |
| [Enable](https://docs.aws.amazon.com/inspector/v2/APIReference/API_Enable.html) | `inspector2:Enable` | Enables `LAMBDA` in the Region. `EC2`, `ECR`, `LAMBDA_CODE` or `CODE_REPOSITORY` in the request is refused by name with `ValidationException`, and nothing is enabled. |
| [Disable](https://docs.aws.amazon.com/inspector/v2/APIReference/API_Disable.html) | `inspector2:Disable` | Disables the named scan types, or all without `resourceTypes`. Without `LAMBDA` Amazon Inspector is deactivated, which [deletes](https://docs.aws.amazon.com/inspector/latest/user/deactivating-best-practices.html) coverage, findings and filters; the simulator does it at once. |
| [BatchGetAccountStatus](https://docs.aws.amazon.com/inspector/v2/APIReference/API_BatchGetAccountStatus.html) | `inspector2:BatchGetAccountStatus` | The state of the account and of each scan type. |
| [ListCoverage](https://docs.aws.amazon.com/inspector/v2/APIReference/API_ListCoverage.html) | `inspector2:ListCoverage` | One entry for each function, with its scan status and reason. |
| [ListFindings](https://docs.aws.amazon.com/inspector/v2/APIReference/API_ListFindings.html) | `inspector2:ListFindings` | One finding for each function and vulnerability, with every affected package. |

An account other than the simulator's is returned in `failedAccounts` with `ACCESS_DENIED`. The official `State` requires an `errorCode`, and `ErrorCode` has no value for a state without an error. BatchGetAccountStatus therefore returns `ALREADY_ENABLED` for an enabled scan type and `RESOURCE_NOT_FOUND` for a disabled one, and `errorMessage` says what the state is.

## Coverage

| Status and reason | When |
| --- | --- |
| `ACTIVE`, `SUCCESSFUL` | The function was scanned. |
| `INACTIVE`, `PENDING_INITIAL_SCAN` | The operator supplied no vulnerability file. |
| `INACTIVE`, `EXCLUDED_BY_TAG` | The function has the tag `InspectorExclusion` with the value `LambdaStandardScanning`. |
| `INACTIVE`, `UNSUPPORTED_CODE_ARTIFACTS` | The package metadata is unreadable, has a version outside PEP 440, or lists more than 1,000 packages. |
| `INACTIVE`, `INTERNAL_ERROR` | The simulator could not store the result, for example beyond 1,000 findings in a Region. The next list tries again. |

`UNSUPPORTED_CODE_ARTIFACTS` and the runtime `PYTHON_3_12` are values of the current API reference that the pinned model does not list yet.

## Findings

- A finding is `ACTIVE` while the last scan of its function finds it. It becomes `CLOSED` when a later scan does not, or when the function is deleted, excluded or unsupported. The [documented periods](https://docs.aws.amazon.com/inspector/latest/user/findings-understanding.html) apply: a closed finding is deleted after 30 days, or after 3 days in the second case, and one that is found again within 7 days is reopened.
- When a scan cannot run because the file is missing or the result cannot be stored, the findings of the last completed scan stay as they are.
- A filter with the action `SUPPRESS` makes the open findings it matches `SUPPRESSED`. After the filter changes or is deleted, they are `ACTIVE` again.
- `inspectorScore`, EPSS and exploit members are absent, because the file does not supply them.

`filterCriteria` of both lists and of filters is evaluated by one rule, which is the simulator's because AWS documents none: every attribute must match, and an attribute matches when one of its `EQUALS`, `PREFIX`, range or tag conditions holds and none of its `NOT_EQUALS` values is present. Attributes that a function or its findings do not have, such as `ec2InstanceVpcId`, match nothing. `sortCriteria` is refused; lists are in creation order.

## Not implemented

- Amazon EC2, Amazon ECR, Lambda code and code repository scanning. GetConfiguration and UpdateConfiguration hold only Amazon EC2 and Amazon ECR settings, so they answer HTTP 501 `UnknownOperationException`.
- ListCoverageStatistics, ListFindingAggregations, BatchGetFindingDetails, CIS scans, SBOM exports, findings reports, encryption keys, members, delegated administrators and organization configuration answer HTTP 501.
- Node.js packages (`package.json`), because no Node.js function can be stored; layers and published versions; the rule that a function idle for 90 days is no longer scanned; the service-linked role; and EventBridge events.
