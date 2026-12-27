# Telecom Network Automation blueprint reviews

Use this exercise to edit a file, propose it for review and keep an immutable
copy of each approved version. The local Google Cloud console, the v1 API
reference and the Google Python SDK use the same data in the team's SQLite
database. The example does not provision a cluster or deploy a workload.

## Try it

1. Start the simulator with `--enable-telco-automation`. Use the flag on every
   launch. The default project is `tenkacloud-local`. Sign in as the project
   owner and choose **Google Cloud → Services → Telecom Network Automation**.
2. In `us-central1`, choose **Import from library** and enter `training` as
   the blueprint ID. The local source `local-example` contains an editable
   ConfigMap named `config.yaml`. The orchestration cluster name `lab`
   identifies a local workspace. It has no GKE control plane.
3. Edit the file and choose **Save file**, then **Propose**. The editor is
   read-only until you **Reject** the proposal or **Approve** it. Approval
   creates revision 1. Editing the approved copy starts another draft.
4. Choose **Revision 1** to compare the saved contents with the new draft.
   Open **API reference → Get blueprint** and use **Send** to read the
   current metadata. Request `view=BLUEPRINT_VIEW_FULL` to include the file.
5. **Delete blueprint** and confirmation remove the working copy and every
   revision. Creating the same ID again starts with no saved revisions.

The workflow follows Google's [blueprint instructions](https://docs.cloud.google.com/telecom-network-automation/docs/control-blueprints).
The local page uses the simulator's Google Cloud shell. We compared the steps
with the public guide and did not sign into the hosted console.

## Native API and boundaries

Google [announced general availability in 2024](https://cloud.google.com/blog/topics/telecommunications/google-cloud-ai-and-mwc24).
The service endpoint is `telcoautomation.googleapis.com`. The pinned discovery
corpus lacks this service. The contract comes from the [v1 RPC definitions,
messages and HTTP bindings](https://github.com/googleapis/googleapis/blob/172e6463a2dfae51c381cbeff940454b04f62bff/google/cloud/telcoautomation/v1/telcoautomation.proto).
The [Python client](https://docs.cloud.google.com/python/docs/reference/google-cloud-telcoautomation/latest)
uses its REST transport on local HTTP. The simulator has no gRPC listener.

The local base path is `/_simulator/providers/gcp/telcoautomation/v1`.
Under `projects/{project}/locations/{location}`, let `P` denote
`publicBlueprints` and `B` denote `orchestrationClusters/lab/blueprints`.
The [Google permissions](https://docs.cloud.google.com/iam/docs/roles-permissions/telcoautomation)
in this table have the prefix `telcoautomation.`. The permission column shows
the local mapping for a refused call. Google lists no distinct reject permission.

| RPC | Method and path | Permission | Result |
| --- | --- | --- | --- |
| ListPublicBlueprints | GET P | publicBlueprints.list | The local exercise library |
| GetPublicBlueprint | GET P/local-example | publicBlueprints.get | Source metadata |
| CreateBlueprint | POST B?blueprintId={id} | blueprints.create | A draft from `sourceBlueprint: local-example` |
| ListBlueprints | GET B | blueprints.list | Current metadata in name order |
| GetBlueprint | GET B/{id} | blueprints.get | Current copy or `{id}@{revisionId}` |
| UpdateBlueprint | PATCH B/{id}?updateMask={fields} | blueprints.update | Changes the working copy, returns DRAFT |
| ProposeBlueprint | POST B/{id}:propose | blueprints.propose | DRAFT → PROPOSED |
| RejectBlueprint | POST B/{id}:reject | blueprints.approve | PROPOSED → DRAFT |
| ApproveBlueprint | POST B/{id}:approve | blueprints.approve | PROPOSED → APPROVED and a new snapshot |
| ListBlueprintRevisions | GET B/{id}:listRevisions | blueprints.list | Approved metadata in approval order |
| DeleteBlueprint | DELETE B/{id} | blueprints.delete | Removes the named blueprint and its history in any state |

The [Google project setup](https://docs.cloud.google.com/telecom-network-automation/docs/set-up-project)
enables Compute and Telco Automation and grants IAM roles. An operator creates
an [orchestration cluster](https://docs.cloud.google.com/telecom-network-automation/docs/manage-cluster)
before importing from a library. The guide uses `roles/telcoautomation.admin`
for this workflow. The lab substitutes a fixed workspace and a local source
for those upstream resources. There is no call to Service Usage, GKE,
Cloud Logging, Google accounts or billing. Edge SLM, deployments, hydration,
rollback, revision search and discard are outside the exercise. Unsupported
methods return 501. Approval stores text without parsing YAML or running it.

The simulator checks the authenticated exercise identity against
`--cloud-storage-owner` for every operation. A different project or identity
gets 403 before resource lookup. The database binds `--gcp-project` to its
owner and `--gcp-project-number` at first enablement. A later mismatch
prevents startup. Only the project ID is a path parameter. The host selects
the project, and there is no organization, folder, IAM policy inheritance or
zone-level access. The owner can perform both review roles. The two local
locations, `us-central1` and `europe-west1`, are independent. They do not
describe Google's current regional availability. A launch without the flag
leaves saved data intact and disables the methods.

## Local limits and consistency

- Supply an explicit ID with 1–63 lowercase letters, digits and interior
  hyphens, starting with a letter. Use at most 50 blueprints per location
  and 20 revisions per blueprint. A duplicate returns 409. Missing resources
  return 404. At quota the request returns 429 and the proposal stays intact.
- A create or update body can contain up to 128 KiB. Allowed fields include
  `displayName` (one line up to 128 characters), up to 64 Google-style labels
  and the one editable file (16 KiB UTF-8). An update must supply exactly the
  fields in its comma-separated mask. Existing revisions cannot be changed.
  Use an empty object for actions. Bad input and illegal transitions return 400.
- Lists accept `pageSize` (default 20, capped at 100) and `pageToken`.
  Blueprint lists accept `filter=state = DRAFT` or equality clauses joined by
  ` OR `. Tokens belong to a list, location and filter. Each page reflects
  current records after the cursor. A listing omits file contents.
- Immediate SQLite transactions serialize competing updates. The last
  accepted edit wins. A proposal freezes edits, so two approvals of one
  proposal can commit only one revision. The change of state and the insert
  commit together. A foreign key removes all revisions on deletion.

## Verification

Run `go test ./internal/gcp/telcoautomation` for input, quota, concurrency
and failed-commit checks. [The SDK and browser test](../test/e2e/gcp_telco_automation.py)
uses `google-cloud-telcoautomation==0.5.2`, Playwright and the repository's
pinned axe-core bundle. With those test dependencies installed, run from the
repository root after `make build` and preparing the audit tools.

```sh
python3 -B scripts/get-audit-tools.py /tmp/simulator-audit
SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator" AXE_SCRIPT=/tmp/simulator-audit/axe.min.js \
  python3 -B test/e2e/gcp_telco_automation.py
```

The [finite model](../formal/TelcoBlueprints.tla) checks review transitions,
ownership, isolation, revision retention and atomic failures for two file
values and two revisions. It cannot establish full implementation correctness
or equivalence to a live cloud service.
