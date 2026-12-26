# AWS Parallel Computing Service

The simulator stores AWS PCS clusters, compute node groups and queues, validates them against the pinned official model (botocore 1.41.6, API 2023-02-10, AWS JSON 1.0, signing name `pcs`), and reports a lifecycle that follows the engine clock. A cluster with the `slurmRest` mode `STANDARD` takes jobs through a subset of the Slurm REST API and runs them: see [Jobs through the Slurm REST API](#jobs-through-the-slurm-rest-api).

**This is not Slurm, and no instance is launched.** A small scheduler of the simulator answers instead. There is no `slurmctld`, `slurmd`, `slurmdbd` or `slurmrestd`, no `sbatch`, `srun` or `squeue` can connect, and the nodes are names. A cluster never reports `authKey` or `jwtAuth`. `ACTIVE` means that the configuration was accepted under the current rules and its creation interval has elapsed. `RegisterComputeNodeGroupInstance` returns `UnknownOperationException` with HTTP 501: the real operation registers a launched node with the scheduler and hands it the endpoints and a shared secret, and neither a node nor a secret exists.

Eighteen of the 19 operations of the model are bound: `CreateCluster`, `GetCluster`, `ListClusters`, `UpdateCluster`, `DeleteCluster`, `CreateComputeNodeGroup`, `GetComputeNodeGroup`, `ListComputeNodeGroups`, `UpdateComputeNodeGroup`, `DeleteComputeNodeGroup`, `CreateQueue`, `GetQueue`, `ListQueues`, `UpdateQueue`, `DeleteQueue`, `TagResource`, `UntagResource` and `ListTagsForResource`. Only `RegisterComputeNodeGroupInstance` is unbound.

## Lifecycle

| Status | When |
| --- | --- |
| `CREATING` | From creation until 2 seconds have passed on the engine clock. |
| `ACTIVE` | From then on. |

The 2 seconds are a simulator choice: AWS documents that creation takes time and gives no duration. The status is evaluated when a resource is read and stored by the next write to it, so a read never changes stored state. `UPDATING`, `DELETING`, `CREATE_FAILED`, `DELETE_FAILED`, `UPDATE_FAILED`, `SUSPENDING`, `SUSPENDED` and `DELETED` are in the model but are never reported: updates and deletions complete within their request, and nothing fails or is suspended.

Admission rules, each answered with `ConflictException` that names the resource unless stated:

- Only 1 cluster per Region can be `CREATING` (documented in `CreateCluster`): another `CreateCluster` answers `ServiceQuotaExceededException`.
- `CreateComputeNodeGroup` and `CreateQueue` need an `ACTIVE` cluster.
- `UpdateComputeNodeGroup` and `UpdateQueue` need the resource itself to be `ACTIVE`. This is a simulator rule; the model gives no condition for them.
- `UpdateCluster` needs a cluster that is `ACTIVE`, `UPDATE_FAILED` or `SUSPENDED` whose compute node groups and queues are all `ACTIVE` (documented in `UpdateCluster`).
- A cluster with compute node groups or queues cannot be deleted, and a compute node group named by a queue cannot be deleted.

A request that is refused changes nothing. Every rule is checked again in the transaction that writes.

Rows stored by an earlier release (before this lifecycle existed) carry no lifecycle mark, because nothing checked them against these rules: they may hold a scheduler version, subnet, accounting mode or network type that is refused today. They are never promoted and never admit anything, even if a row says `ACTIVE`: they read as stored (`CREATING` for every row an earlier release wrote), accept no update and no child, and do not count against the limit of one `CREATING` cluster per Region. They can be tagged and deleted (delete the queues and groups first, then the cluster), and a queue can still be detached from its groups with an `UpdateQueue` that carries only an empty `computeNodeGroupConfigurations` list (the one update an earlier-release queue takes). Recreate them to get an `ACTIVE` configuration.

## Jobs through the Slurm REST API

`CreateCluster` or `UpdateCluster` with `slurmConfiguration.slurmRest.mode` `STANDARD` turns the API on. As documented, the cluster needs Slurm 25.05 or higher, which every new cluster has. The versions of the API follow that of Slurm:

| Slurm of the cluster | API versions | HTTP status when the scheduler does not accept a job |
| --- | --- | --- |
| 25.11 | `v0.0.43`, `v0.0.44` | 500 |
| 26.05 | `v0.0.43`, `v0.0.44`, `v0.0.45` | 422 |

The sources of Slurm have the same versions, and also `v0.0.42`, which the simulator refuses by name. For the requests and members below, the versions differ in one point: a ping of `v0.0.45` has no `pinged` and no `mode`.

| Base URL | Cluster |
| --- | --- |
| `http://127.0.0.1:<port>/slurm/<version>` | The oldest cluster that is `ACTIVE` with the mode `STANDARD`. Only this cluster reports `endpoints`, with the type `SLURMRESTD` and the address and port of the simulator itself. |
| `http://127.0.0.1:<port>/_pcs/<region>/<cluster ID>/slurm/<version>` | Every cluster that is `ACTIVE` with the mode `STANDARD`. |

An endpoint of AWS PCS has an address and a port and no path, and the simulator opens no port for a cluster. So one cluster has the root path and the others have a path of their own and report no `endpoints`. `endpoints` is also absent over HTTPS and when the request did not come to a loopback address. While a cluster has the root path, an unsigned request for the objects of an S3 bucket named `slurm` goes to the cluster. A signed one and one with `X-Simulator-Service: s3`, which the console sends, go to the bucket.

```bash
curl -X POST -H "X-Simulator-Token: $TOKEN" -H "Content-Type: application/json" \
  -d '{"job": {"name": "hello", "partition": "compute", "nodes": 1, "tasks": 1,
       "script": "#!/usr/bin/env python3\nprint(\"hello\")", "environment": ["PATH=/usr/bin:/bin"]}}' \
  http://127.0.0.1:4566/slurm/v0.0.44/job/submit
```

| Request | Answer |
| --- | --- |
| `POST /job/submit` | Checks and stores a job and returns its `job_id`. IDs count up from 1 in each cluster and are not used again. |
| `GET /jobs`, `GET /job/{id}` | The tracked jobs, or one of them. |
| `DELETE /job/{id}` | Cancels a job that waits or runs. A job that already ended stays as it is, and the answer has a warning. |
| `GET /nodes`, `GET /node/{name}` | The nodes of the compute node groups that a queue names. |
| `GET /partitions`, `GET /partition/{name}` | The `ACTIVE` queues. For another name, Slurm 25.11 answers 422 and 26.05 answers 200 with a warning. |
| `GET /ping` | That the scheduler of the simulator answers. |
| `GET /_pcs/<region>/<cluster ID>/jobs/{id}/output` | The output of a job that ended, as text: stdout and then stderr, at most the first 64 KiB. `state_description` of the job says when that may not be all. **This is not part of the Slurm REST API**, which has no way to read output: Slurm writes a file on the node. |

Every other operation of the Slurm REST API, query parameters, and `/slurmdb` are refused with an entry in `errors`. The errors have the numbers and HTTP statuses of Slurm 25.11 and 26.05, with two exceptions: IAM refuses with 403, and a refusal that only the simulator makes has the number 2036 or 9001 with 400 or 501.

### Job description

| Member of `job` | Effect |
| --- | --- |
| `script` | Required, at most 64 KiB. The first line must be a `python3` shebang such as `#!/usr/bin/env python3`. A shell script or another program is refused, because the simulator has no shell. `#SBATCH` lines have no effect. `script` beside `job` works too and wins when there are two, as in Slurm. |
| `partition` | Required: the name of an `ACTIVE` queue. |
| `environment` | Required, as in Slurm: at least one `NAME=value`, at most 50 of 5 KiB together. |
| `nodes` | One number, 1 when absent. A job that needs more nodes than the queue scales to is refused. |
| `argv` | The arguments of the script, at most 8 KiB. The first entry is dropped, because Slurm puts the path of the script in its place: `["job.py", "a"]` gives `sys.argv[1:] == ["a"]`. `sys.argv[0]` is `-c`. |
| `name`, `comment` | Shown with the job; at most 64 and 1024 bytes. |
| `tasks`, `cpus_per_task` | Shown with the job and set in `SLURM_NTASKS` and `SLURM_CPUS_PER_TASK`. **They limit nothing**: the simulator does not know the vCPUs of an instance type. As with Slurm, the script itself runs once, whatever `tasks` says, and there is no `srun` to start tasks. |
| `time_limit` | Shown with the job, in minutes. **It has no effect**, because the limit of 30 seconds always comes first. It can be infinite; `nodes`, `tasks` and `cpus_per_task` cannot and are refused. |

Every other member is refused by its name, for example `standard_output` and `current_working_directory`: the program has no file system to write to.

### How a job runs

The script runs in the interpreter that AWS Batch and Amazon ECS use, CPython 3.12.16 in a WebAssembly sandbox: the standard library only, no network, no processes, no files to write, at most 30 seconds and 256 KiB of output. **One job runs at a time in the whole simulator**, in turn with the other background programs, so jobs whose nodes would allow it do not run at once. The job that was submitted first runs first. A job for which the queue has too few nodes, because a group was scaled down after the submission, waits with `PartitionNodeLimit` and holds up no other job. The nodes are checked again when the script starts.

The job has the variables of its `environment` and `SLURM_JOB_ID`, `SLURM_JOB_NAME`, `SLURM_JOB_PARTITION`, `SLURM_JOB_NODELIST`, `SLURM_JOB_NUM_NODES`, `SLURM_NNODES`, `SLURM_CLUSTER_NAME` and `SLURMD_NODENAME`.

| `job_state` | When | `state_reason` |
| --- | --- | --- |
| `PENDING` | The job waits. | `None`, `Resources` while another job runs, or `PartitionNodeLimit` |
| `RUNNING` | The script runs. | `None` |
| `COMPLETED` | The script ended with status 0. | `None` |
| `FAILED` | The script ended with another status, which `exit_code` has, or the sandbox stopped it or could not start it. | `NonZeroExitCode`, `SystemFailure` or `JobLaunchFailure` |
| `TIMEOUT` | The script ran over 30 seconds. | `TimeLimit` |
| `CANCELLED` | A request cancelled the job, or its queue was deleted. | `None` |
| `NODE_FAIL` | The simulator stopped while the job ran. The job is not run again. | `NodeDown` |

`state_description` says why in words. Waiting jobs survive a restart and run after it. `DeleteQueue` ends the jobs of the queue, as documented. `DeleteCluster` deletes the jobs of the cluster with their output. After the mode is set to `NONE`, the API does not answer, and the jobs that were already submitted still run.

A cluster of any size tracks 256 jobs, which AWS documents for `SMALL`, and all clusters together 512. The oldest job of the cluster that ended makes room for a new one, or the oldest of any cluster when all clusters together have 512. The newest job of each cluster stays, because its ID is not used again. When there is no such job, a submission is refused. AWS documents that Slurm removes ended jobs after 5 minutes by default; the simulator keeps them until then.

A node is `<compute node group name>-<number>`, as AWS documents, from 1 to `maxInstanceCount`. It is `ALLOCATED` while a job has it and otherwise `IDLE` and `POWERED_DOWN`, because no instance exists. No CPU, memory or instance is reported.

### Access

The API accepts only what the rest of the simulator accepts: its access token in `X-Simulator-Token`, or a console session. AWS PCS authenticates with a JSON Web Token that is signed with a key in AWS Secrets Manager. The simulator makes no such key, so a request with `Authorization: Bearer`, `X-SLURM-USER-TOKEN` or `X-SLURM-USER-NAME` is refused with 401.

AWS has no IAM action for the Slurm REST API. The simulator checks `pcs:RegisterComputeNodeGroupInstance` on the cluster for every request, before it reads anything. That is the action whose answer gives a node the endpoints and the shared secret of the scheduler. Whoever has it sees and cancels the jobs of every user of the cluster and reads their output; `user_name` is the principal that submitted the job.

## Scheduling limits

Every value below is stored and readable through the operations that return the resource.

| Setting | Rule | Source |
| --- | --- | --- |
| `scheduler` | Type `SLURM`. A new cluster needs the version 25.11 or 26.05. A cluster that an earlier release stored with 24.11, 24.05 or 23.11 stays usable, without the Slurm REST API. | [Slurm versions in AWS PCS](https://docs.aws.amazon.com/pcs/latest/userguide/slurm-versions.html), read on 2026-12-25; see below. |
| `size` | `SMALL` (32 compute nodes, 256 jobs), `MEDIUM` (512, 8192) or `LARGE` (2048, 16384). | `Cluster.size` documentation. The nodes bound the compute node groups; the jobs that the simulator tracks are 256 for every size. |
| `slurmConfiguration.scaleDownIdleTimeInSeconds` | 1 to 10000000; stored as 600 when a new cluster does not set it. **A record only**: there is no idle instance to stop. | Model range and documented default. |
| `slurmConfiguration.slurmRest` | `mode` must be sent: `NONE` or `STANDARD`. A stored cluster below Slurm 25.05 refuses `STANDARD`. | User guide. |
| `slurmConfiguration.accounting` | When present, `mode` must be sent and be `NONE`, because `slurmdbd` does not run (the model documents STANDARD as the default of `mode`, so an object without `mode` would mean STANDARD). `defaultPurgeTimeInDays` is -1 to 10000 and not 0. | Model range; the restriction to `NONE` is a simulator limit. |
| `slurmConfiguration.slurmCustomSettings` (cluster, group, queue) | Distinct non-empty `parameterName` values, at most 50 per list. Names are not checked against the Slurm settings PCS supports. **A record only**: the scheduler of the simulator reads none of them. | The 50-setting bound is a simulator limit; AWS documents the supported settings only in its user guide. |
| `scalingConfiguration` of a group | `minInstanceCount` is 0 and not above `maxInstanceCount`. The sum of `maxInstanceCount` over the groups of a cluster is at most the node count of its size (`ServiceQuotaExceededException`). | A positive minimum would need running instances, which do not exist. That the node count bounds the sum of maximums is the simulator's reading of the documented size. |
| `networking.subnetIds` of a cluster | Exactly 1, as documented. `networkType` is `IPV4` (the default); `IPV6` is refused. | `NetworkingRequest` documentation. |
| Resource counts | 20 clusters per Region, 50 compute node groups and 50 queues per cluster. | Simulator limits, not AWS defaults. |

AWS PCS makes no new cluster with a Slurm version after its end of life, and existing clusters run for up to 12 months more. Two official pages disagree: the user guide lists 25.05 as unsupported, and the valid values of `version` in the API reference still have 24.11 and 25.05. The simulator follows the user guide, because it says what can be created.

| Slurm | End of life in AWS PCS | New cluster |
| --- | --- | --- |
| 26.05 | 2027-11-30 | Yes |
| 25.11 | 2027-05-31 | Yes |
| 25.05 | 2026-11-30 | Refused |
| 24.11 | 2026-05-31 | Refused |
| 24.05 | 2025-11-30 | Refused |
| 23.11 | 2025-05-31 | Refused |

The simulator does not compare these dates with its clock: the list changes with a release.

**What changes:** earlier releases of the simulator made new clusters with 23.11, 24.05 and 24.11. `CreateCluster` now refuses these versions with `ValidationException` (400). A problem or a script that names one of them needs 25.11 or 26.05. The clusters that already exist keep working.

`UpdateCluster` merges its `slurmConfiguration` into the stored one. Members it does not mention keep their values, nested structures such as `accounting` are merged member by member, and `slurmCustomSettings` replaces the stored list as a whole. It changes no networking: the model's operation takes only `slurmConfiguration`. `UpdateComputeNodeGroup` and `UpdateQueue` replace each member they name as a whole.

## References

| Reference | Checked | Where |
| --- | --- | --- |
| Cluster subnet | Exists in the Region in the native EC2 store. | `CreateCluster` |
| Cluster security groups | Each exists in the Region and lies in the VPC of the subnet. | `CreateCluster` |
| Group subnets | Each exists in the Region and lies in the VPC of the cluster's subnet. | `CreateComputeNodeGroup`, and `UpdateComputeNodeGroup` when `subnetIds` is named |
| `iamInstanceProfileArn` | A native IAM instance profile of this account that carries a role whose name starts with `AWSPCS` (the documented rule also allows the path `/aws-pcs/`; native IAM roles have only the path `/`). | `CreateComputeNodeGroup`, and `UpdateComputeNodeGroup` when it is named |
| Queue's `computeNodeGroupId` | Exists in the same cluster. | `CreateQueue`, `UpdateQueue` |

All checks run in the transaction that writes. If the native stores are not connected, a write that names a subnet or a profile is refused rather than accepted unchecked.

The checks run only when PCS writes. EC2 `DeleteSubnet` and `DeleteSecurityGroup` still succeed while an ACTIVE cluster or group names the subnet or group; AWS answers `DependencyViolation` because PCS holds a network interface there. This is a difference, and a cluster whose subnet is deleted keeps its stored identifiers.

Not checked, and stored as given: the launch template (`customLaunchTemplate` id and version; the simulator has no EC2 launch template store), the AMI, instance types, the permissions of the profile's role (`pcs:RegisterComputeNodeGroupInstance`), free addresses in the subnet, and whether the Spot options suit the instance types. Nothing is launched from any of them.

## Idempotency and tokens

The simulator honors `clientToken` on creates and on [UpdateCluster](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateCluster.html), [UpdateComputeNodeGroup](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateComputeNodeGroup.html) and [UpdateQueue](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateQueue.html). It keeps tokens for 24 hours per operation and Region. After authorization, repeating the same request returns the current resource without undoing later changes. Reusing an update token with different parameters, including switching between name and ID, or for a replacement resource with the same name, returns `ConflictException` (400). Failed updates consume no token. Retention and the error choice are simulator rules.

Deletes accept `clientToken` without replay. A repeated delete answers `ResourceNotFoundException`.

## Authorization

IAM follows the official action and resource table (see [PCS queue associations](pcs-queue-associations.md)); `UpdateCluster` authorizes the exact cluster ARN. `iam:PassRole` for the instance profile and `pcs:TagResource` on tagged creation are not evaluated.

## Console

In **AWS service catalog**, **AWS Parallel Computing Service**, open a cluster. **Scheduling limits and configuration** shows the status, scheduler, size and its documented node and job limits, the sum of the maximum instance counts of its groups, the Slurm settings, the endpoint, and the names and statuses of its groups and queues. It shows no jobs. Lists follow `nextToken` for up to 5 pages of 100 and say when they are truncated. **Update Slurm configuration** sends `UpdateCluster` with the scale-down time only. The panel and the SDK show the same stored state.

Under **Compute node group scaling**, choose an active group and enter a maximum from zero up to the cluster limit minus the other groups' maxima. The editor requires a complete group list and a minimum of zero. **Save maximum** checks the group's current scaling settings with [GetComputeNodeGroup](https://docs.aws.amazon.com/pcs/latest/APIReference/API_GetComputeNodeGroup.html), sends only the identifiers and scaling configuration to [UpdateComputeNodeGroup](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateComputeNodeGroup.html), then reads the group again. Refresh the cluster if settings changed or confirmation failed. PCS has no conditional update for these settings, so a concurrent edit between the check and the write can still be overwritten.

## Differences from the recorded contract of issue #109

The issue's comment of 2026-11-28 records a contract for the earlier increment. This change departs from it in two points, and the issue stays open (`Part of #109`):

- It says no metadata rewrite or timer may call resources provisioned. Here a timer on the engine clock makes a resource `ACTIVE`, because the assignment asked for lifecycle states evaluated against the engine clock. `ACTIVE` is defined above as configuration accepted; no instance or key exists, an endpoint is reported only while it answers, and rows that were not validated are never promoted.
- It says a launch template cannot be accepted as a live dependency and no arbitrary identifier may stand in for it. Here the launch template is stored unchecked because the model requires it and no native EC2 launch template store exists.

Also open from the issue: P3 requires `make before-commit`, the relevant `make e2e` and `make formal` recorded on the exact commit. There is no instance, no Slurm accounting, no JSON Web Token, and no shell or MPI job.

## Not verified

- The Slurm REST API of a real AWS PCS cluster. The paths, members and errors follow the user guide, the reference of Slurm and the sources of 25.11 and 26.05.
- The creation interval of 2 seconds, and that update and delete statuses are never visible.
- That a CREATING group or queue refuses updates, and that a group can be updated only while ACTIVE.
- That the documented node count of a size bounds the sum of maximum instance counts.
- The supported Slurm parameter names, the service quotas of AWS (5 clusters per Region are documented by AWS; the simulator allows 20) and the exact AWS error for each refusal above. Refusals use the exceptions the operation declares in the model.
- Behavior of AWS for `iam:PassRole` and tag-on-create permissions.
- The merge rules of `UpdateCluster` (nested members merged, `slurmCustomSettings` replaced as a whole), that `parameterName` values must be distinct, and that an `UpdateCluster` without a `slurmConfiguration` member is refused.
- The default page size of the list operations: the model documents 10 for `ListClusters`; the simulator applies its shared catalog default, and the console asks for 100.
- That a CREATING resource can be deleted, and that a resource of any status can be tagged.

References: [PCS API reference](https://docs.aws.amazon.com/pcs/latest/APIReference/Welcome.html), [PCS endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/pcs.html), [launch templates for PCS](https://docs.aws.amazon.com/pcs/latest/userguide/working-with_launch-templates.html).

The Slurm REST API follows [Slurm REST API in AWS PCS](https://docs.aws.amazon.com/pcs/latest/userguide/slurm-rest-api.html) and the [Slurm REST API reference](https://slurm.schedmd.com/rest_api.html). `python3 -B test/e2e/pcs_slurm_jobs.py` runs jobs through the built binary.

Run `python3 -B test/e2e/pcs_queue_associations.py` against `dist/tenkacloud-simulator` for an SDK walk through EC2, IAM and PCS with a restart; CI does not run it.
