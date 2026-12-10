# Amazon EMR

The `emr` service serves security configurations, the Regional block public access setting, and clusters with S3DistCp steps. Everything is stored in the team's SQLite database. The API is AWS JSON 1.1 (`X-Amz-Target: ElasticMapReduce.<Operation>`, signing name `elasticmapreduce`). No instance, Hadoop, Spark or JVM exists: a step copies S3 objects inside the simulator and does nothing else. Remote Hadoop execution is unsupported.

Pinned model: botocore 1.41.6, 60 operations; 14 are bound (the six security-configuration and block-public-access operations plus the eight below). Every other official operation answers HTTP 501 `UnknownOperationException`. Operations the pinned model does not have answer HTTP 400 `Unknown operation`.

| Operation | Behaviour | IAM (resource) |
| --- | --- | --- |
| [RunJobFlow](https://docs.aws.amazon.com/emr/latest/APIReference/API_RunJobFlow.html) | Creates a cluster and optional initial steps in one transaction. Not idempotent. | `elasticmapreduce:RunJobFlow` (`*`), `iam:PassRole` on the ServiceRole role and on the role named like the JobFlowRole instance profile |
| [ListClusters](https://docs.aws.amazon.com/emr/latest/APIReference/API_ListClusters.html) | `ClusterStates`, `CreatedAfter`, `CreatedBefore`, `Marker`. Newest first, 50 per page. | `elasticmapreduce:ListClusters` (`*`) |
| [DescribeCluster](https://docs.aws.amazon.com/emr/latest/APIReference/API_DescribeCluster.html) | Id, Name, ClusterArn, Status, ReleaseLabel, ServiceRole, AutoTerminate, Ec2InstanceAttributes.IamInstanceProfile, Tags and the fixed values the simulator enforces. | `elasticmapreduce:DescribeCluster` (cluster) |
| [AddJobFlowSteps](https://docs.aws.amazon.com/emr/latest/APIReference/API_AddJobFlowSteps.html) | 1 to 16 steps in STARTING, RUNNING or WAITING clusters. `ExecutionRoleArn` is refused. | `elasticmapreduce:AddJobFlowSteps` (cluster) |
| [ListSteps](https://docs.aws.amazon.com/emr/latest/APIReference/API_ListSteps.html) | `StepStates`, up to 10 `StepIds`, `Marker`. Newest first, 50 per page. | `elasticmapreduce:ListSteps` (cluster) |
| [DescribeStep](https://docs.aws.amazon.com/emr/latest/APIReference/API_DescribeStep.html) | Config (Jar, Args), ActionOnFailure, Status with Timeline and FailureDetails. | `elasticmapreduce:DescribeStep` (cluster) |
| [CancelSteps](https://docs.aws.amazon.com/emr/latest/APIReference/API_CancelSteps.html) | One SUBMITTED or FAILED (with Reason) result per ID. A step that has not started becomes CANCEL_PENDING, then CANCELLED. Both cancellation options behave alike. | `elasticmapreduce:CancelSteps` (cluster) |
| [TerminateJobFlows](https://docs.aws.amazon.com/emr/latest/APIReference/API_TerminateJobFlows.html) | Every ID is validated before any change; repeating it changes nothing. Pending steps become CANCELLED. | `elasticmapreduce:TerminateJobFlows` (cluster) |

The action names and resource types were compared with the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/elasticmapreduce/elasticmapreduce.json) (cluster ARN `arn:aws:elasticmapreduce:REGION:000000000000:cluster/j-XXXXXXXXXXXXX`). RunJobFlow with tags asks for no `elasticmapreduce:AddTags`; AddTags is not bound. A denial is answered before existence is checked, and a refused call changes nothing.

## Accepted input

- `ReleaseLabel` must be `emr-6.15.0`. `Instances` holds exactly one `InstanceGroups` entry: `MASTER`, `m5.xlarge`, count 1, Market absent or `ON_DEMAND`; `KeepJobFlowAliveWhenNoSteps` defaults to false; `TerminationProtected` must be false; `StepConcurrencyLevel` must be 1. Up to 8 tags (a simulator limit), unique keys, no `aws:` prefix.
- Every other member (Applications, Configurations, LogUri, BootstrapActions, SecurityConfiguration, subnets, keys, Spot, fleets, scaling and so on) is refused with `ValidationException` instead of being ignored.
- `ServiceRole` is the name or ARN of an existing native IAM role trusting `elasticmapreduce.amazonaws.com`. `JobFlowRole` is the name of a native instance profile holding exactly one role of the same name that trusts `ec2.amazonaws.com` (the [EC2 role convention](https://docs.aws.amazon.com/emr/latest/ManagementGuide/emr-iam-role-for-ec2.html)). Names match exactly, including case. A cluster remembers the role and profile IDs: replacing the profile or the role afterwards makes later steps fail with `InvalidInstanceProfile`.
- A step is `Name`, `ActionOnFailure: CONTINUE` and a `HadoopJarStep` with `Jar: command-runner.jar` and `Args: [s3-dist-cp, --src=s3://BUCKET/PREFIX/, --dest=s3://BUCKET/PREFIX/]` ([S3DistCp](https://docs.aws.amazon.com/emr/latest/ReleaseGuide/UsingEMR_s3distcp.html)). Prefixes are literal, non-empty, end in `/`, have no empty, `.` or `..` segments and no `*`, `?` or backslash. In one bucket they must not overlap. MainClass, Properties, other options, `hdfs://`, patterns and compression are refused.

## Execution

Nothing runs in the background. A step is executed by the first request that reads its cluster after the step is due; the engine clock decides. The delays are simulator choices (AWS publishes none): STARTING 2 s, a step starts at least 3 s after submission, CANCEL_PENDING 1 s, TERMINATING 1 s. A step that runs gets its Start and End time from the request that executed it.

A step copies every current object under the source prefix to the destination, keeping relative keys, bytes and Content-Type, writing a new S3 version per file. Zero-byte keys ending in `/` are directory markers and are skipped. The copy uses only the permissions of the instance profile role (`s3:ListBucket` on the source bucket, `s3:GetObject` per source key, `s3:PutObject` per destination key; an explicit deny wins). The caller's and the service role's permissions are never used. Both buckets must exist in the cluster's Region when the step runs. At most 16 files and 8 MiB per step (simulator limits). A step fails with `FailureDetails.Reason` `AccessDenied`, `NoSuchBucket`, `NoInput`, `LimitExceeded`, `InvalidInstanceProfile` or `KeyTooLong`; later steps still run because ActionOnFailure is CONTINUE. AWS can leave a partial copy after a failure; the simulator is stricter: a step writes all of its files or none. A storage error aborts the request with HTTP 500 and leaves the step PENDING.

Cluster states: STARTING, then RUNNING while a step waits, WAITING otherwise; a cluster that is not kept alive terminates by itself (`ALL_STEPS_COMPLETED`) when its queue is empty; TerminateJobFlows gives `USER_REQUEST`. Step states: PENDING, CANCEL_PENDING, CANCELLED, COMPLETED, FAILED. RUNNING and INTERRUPTED steps are not observable.

## Limits

64 live clusters per Region, 256 steps per cluster, 16 steps per request, 256 step IDs for CancelSteps and 10 cluster IDs for TerminateJobFlows (both documented by the [CancelSteps](https://docs.aws.amazon.com/emr/latest/APIReference/API_CancelSteps.html) and [TerminateJobFlows](https://docs.aws.amazon.com/emr/latest/APIReference/API_TerminateJobFlows.html) pages), 50 results per page. The newest 256 terminated clusters per Region are kept and older ones are deleted when the next RunJobFlow arrives. These are simulator limits. `Marker` values are bound to the operation, caller, Region, cluster and filters; another request answers `InvalidRequestException`. Clusters of another Region or team do not exist: reads answer `InvalidRequestException`, and RunJobFlow, AddJobFlowSteps and TerminateJobFlows answer `ValidationException`. The exact error code AWS uses for those three is not confirmed from an official page; the simulator uses the common `ValidationException`.

Not verified against official sources: the `ValidationException` code above, the 8-tag limit, and AWS's own start-up and step timings.

## Console and checks

Open **AWS service catalog**, select **Amazon EMR**: the Clusters tab lists clusters (paged by `Marker`), the detail view lists steps, and it can add an S3DistCp step, cancel a step and terminate a cluster with the same API boto3 uses. The model `formal/EmrClusterSteps.tla` checks step order, single execution, cancellation, termination and rollback on a finite state space; it is not a proof of the implementation. `test/e2e/emr_cluster_steps.py` drives the copy, a cancelled step, a failed step, restart and isolation against the built binary with boto3; CI does not run it, run it by hand with `SIMULATOR_BINARY=dist/tenkacloud-simulator python3 -B test/e2e/emr_cluster_steps.py`.

EMR Serverless and EMR on EKS keep their own stored-record behaviour. EMR Studio, notebooks, instance groups and fleets, managed scaling, tags and `DescribeJobFlows` are unsupported.
