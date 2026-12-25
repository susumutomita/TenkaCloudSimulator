# Amazon Elastic Kubernetes Service

The simulator serves the Amazon EKS control-plane API for clusters, managed node groups, Fargate profiles and access entries. Each cluster also answers a [small part of the Kubernetes API](#kubernetes-api), and a [Pod](#pods) that matches a Fargate profile runs its Python program. Node groups are metadata only: no EC2 instance, Auto Scaling group, network interface or add-on exists. Each team has its own process, SQLite database and token authority. Every Region keeps separate state. The wire protocol is the rest-json protocol of the pinned botocore 1.41.6 model (`eks` 2017-11-01).

## Operations

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Cluster | CreateCluster, DescribeCluster, ListClusters, DeleteCluster | A new cluster is `CREATING` and becomes `ACTIVE` five seconds later on the engine clock. DeleteCluster moves it to `DELETING`. Five seconds after that it is gone. Status is evaluated when a cluster is read. No background process runs. The next EKS write in the Region removes finished deletions from the database. |
| Managed node group | CreateNodegroup, DescribeNodegroup, ListNodegroups, DeleteNodegroup | Node groups follow the same CREATING, ACTIVE, DELETING timeline. A node group can be created only on an `ACTIVE` cluster and only at the cluster's Kubernetes version. |
| Fargate profile | CreateFargateProfile, DescribeFargateProfile, ListFargateProfiles, DeleteFargateProfile | Profiles follow the same timeline and also need an `ACTIVE` cluster. An `ACTIVE` profile schedules new [Pods](#pods). |
| Access entry | CreateAccessEntry, DescribeAccessEntry, ListAccessEntries, UpdateAccessEntry, DeleteAccessEntry | Entries can be created only on an `ACTIVE` cluster whose authentication mode is `API` or `API_AND_CONFIG_MAP`. Each principal ARN has one entry per cluster. |
| Access policy | ListAccessPolicies, AssociateAccessPolicy, DisassociateAccessPolicy, ListAssociatedAccessPolicies | Policies are associated with `STANDARD` entries at `cluster` or `namespace` scope. Associating a policy again changes its scope and keeps `associatedAt`. The policies decide what a role may do in the [Kubernetes API](#kubernetes-api). |
| Tags | TagResource, UntagResource, ListTagsForResource | These work on clusters, node groups, Fargate profiles and access entries of the request's Region. A resource of another Region, or one whose deletion has finished, returns `NotFoundException`. |

Every other operation of the model returns HTTP 501 `UnknownOperationException`. These include UpdateClusterConfig, UpdateClusterVersion, DescribeUpdate, ListUpdates, the node group update operations, add-ons, capabilities, identity provider configs, pod identity associations, insights, RegisterCluster and EKS Anywhere subscriptions.

The five-second creation and deletion time is the simulator's choice. AWS documents no duration. The botocore waiters poll every 30 seconds (`ClusterActive`, `NodegroupActive`), so a waiter succeeds on its second poll.

## Official sources and decisions

All pages below were read on 2026-12-13.

- **Kubernetes versions.** The release calendar comes from "Understand the Kubernetes version lifecycle on EKS" (https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions.html). A version can be created from its Amazon EKS release date until its end of extended support, at 00:00 UTC on the engine clock. On the reading date that allowed 1.32 to 1.37: standard support covers 1.35 to 1.37 and extended support covers 1.32 to 1.34. 1.32 ends extended support on 2027-03-23 and 1.37 is available from 2026-10-01. A cluster created before its version ended can still be described. CreateCluster says "the default version available in Amazon EKS is used" but names no version, so the simulator requires `version`. Clusters are never auto-upgraded.
- **Quotas.** The values come from "Amazon Elastic Kubernetes Service endpoints and quotas" (https://docs.aws.amazon.com/general/latest/gr/eks.html). Exceeding one returns `ResourceLimitExceededException`.
  - 100 clusters per Region
  - 30 managed node groups per cluster
  - 450 nodes per managed node group (enforced as `maxSize`)
  - 10 Fargate profiles per cluster, 5 selectors per profile and 5 label pairs per selector
  - 3,000 access entries per cluster
  - 40 public endpoint access CIDR ranges per cluster

  The same page lists 4 control plane security groups per cluster. The CreateCluster documentation in the model says "You can specify up to five security groups". The simulator uses five.
- **CreateCluster.** The rules come from the model's documentation strings and "VpcConfigRequest".
  - At least two subnets are required.
  - `endpointPublicAccess` defaults to true and `endpointPrivateAccess` to false.
  - `publicAccessCidrs` defaults to `0.0.0.0/0`, plus `::/0` for `ipv6` clusters. An IPv6 block is refused on an IPv4 cluster ("Cluster API server endpoint").
  - Turning off both public and private access is refused. "Cluster API server endpoint" lists only three supported combinations, and this is not one of them.
  - `serviceIpv4Cidr` must be inside 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16, with a prefix between /24 and /12. It is refused for `ipv6`. When it is omitted, AWS picks 10.100.0.0/16 or 172.20.0.0/16 depending on the VPC. The simulator does not know the VPC, so it reports no `serviceIpv4Cidr`.
  - `authenticationMode` defaults to `CONFIG_MAP` and `bootstrapClusterCreatorAdminPermissions` to true. `upgradePolicy.supportType` defaults to `EXTENDED`.
- **Requests that need the caller's identity.** With `bootstrapClusterCreatorAdminPermissions` true in the `API` or `API_AND_CONFIG_MAP` mode, AWS creates an admin access entry for the caller. The simulator's AWS catalog does not know the caller's IAM ARN, so it refuses that combination with `InvalidParameterException`. Send `false` and create the entry with CreateAccessEntry. In the `CONFIG_MAP` mode the creator would be added to the `aws-auth` ConfigMap. The simulator has no ConfigMaps, so this is accepted and has no effect, and nobody can use the Kubernetes API of such a cluster. `bootstrapSelfManagedAddons` is accepted for the same reason. No add-ons are installed in either case.
- **Refused CreateCluster members.** These return `InvalidParameterException`, because the simulator cannot honour them. Sending a member with the feature turned off (for example `enabled: false`) is accepted and echoed.
  - Enabled log export to CloudWatch Logs
  - `encryptionConfig` (KMS)
  - `outpostConfig`
  - `remoteNetworkConfig`
  - EKS Auto Mode (`computeConfig`, `storageConfig.blockStorage`, `kubernetesNetworkConfig.elasticLoadBalancing` enabled)
  - Enabled `zonalShiftConfig`
  - Control plane tiers other than `standard`
  - `deletionProtection` true. Without UpdateClusterConfig a protected cluster could never be deleted.
- **CreateNodegroup.** The node group name rule comes from "Create a managed node group for your cluster": at most 63 characters, starting with a letter or digit, then letters, digits, hyphens and underscores.
  - "You must specify all or none" of `scalingConfig`. AWS publishes no defaults, so the simulator requires all three, with `minSize <= desiredSize <= maxSize`.
  - `instanceTypes` defaults to `t3.medium`. `diskSize` defaults to 20 GiB, or 50 GiB for `WINDOWS_*` AMI types.
  - No default is documented for `amiType` or `capacityType`, so they are reported only when given.
  - `updateConfig` needs exactly one of `maxUnavailable` (at most 100) and `maxUnavailablePercentage`.
  - Refused: `launchTemplate`, `remoteAccess`, `releaseVersion`, `nodeRepairConfig`, the `CUSTOM` AMI type and the `CAPACITY_BLOCK` capacity type. The simulator launches no EC2 instances and keeps no AMI release catalog.
  - CreateNodegroup models no `ResourceNotFoundException`, so a missing cluster answers its validation error `InvalidParameterException`.
- **CreateFargateProfile.** The rules come from "Define which Pods use AWS Fargate when launched" (https://docs.aws.amazon.com/eks/latest/userguide/fargate-profile.html), read on 2026-12-24.
  - A selector has a namespace and optional labels, both with `*` and `?` as wildcards. The simulator requires at least one selector.
  - `podExecutionRoleArn` is stored and checked with `iam:PassRole`. It is not looked up in IAM, and no program gets its credentials.
  - `subnets` are stored as given. AWS takes the private subnets of the cluster when none are given; the simulator does not know which are private and reports none.
  - The page allows only one profile of a cluster to be `DELETING`. Until it is gone, creating another profile returns `InvalidRequestException` and deleting another one returns `ClientException`. No page names these errors; they are the simulator's choice.
  - AWS creates an access entry for the Pod execution role. The simulator does not, because no kubelet joins the cluster.
- **DeleteCluster.** "Delete a cluster" says node groups must be deleted first. A cluster with node groups or Fargate profiles, including deleting ones, returns `ResourceInUseException` (HTTP 409). Access entries and their associations, namespaces and Pods are deleted with the cluster. The documentation does not say this; it is the simulator's choice. Deleting a cluster or node group that is already `DELETING` also returns `ResourceInUseException`.
- **Access entries.** The rules come from "Create access entries", "Grant IAM users access to Kubernetes with EKS access entries" and "Migrating existing aws-auth ConfigMap entries to access entries".
  - `principalArn` must be an IAM user or role ARN. STS session principals and service-linked roles are refused.
  - The simulated types are `STANDARD`, `EC2_LINUX` and `EC2_WINDOWS`. `EC2` (Auto Mode), `HYBRID_LINUX` and `HYPERPOD_LINUX` are refused, because those features are not simulated, and so is `FARGATE_LINUX`, because no kubelet of a Fargate Pod joins the cluster.
  - The EC2 types need a role of the cluster's account and take no `username`, `kubernetesGroups` or access policy.
  - Usernames and Kubernetes groups can't start with `system:`, `amazon:`, `aws:`, `eks:` or `iam:`.
  - Default usernames are the user ARN for an IAM user, `arn:aws:sts::<account>:assumed-role/<role>/{{SessionName}}` for a role, and `system:node:{{EC2PrivateDNSName}}` for the EC2 types.
  - No page names the error for an access entry operation on a `CONFIG_MAP` cluster. The simulator answers `InvalidRequestException`. Principals are not resolved in IAM.
- **Access policies.** ListAccessPolicies returns, in page order, the 25 policies of "Review access policy permissions" (`arn:aws:eks::aws:cluster-access-policy/<name>`). The page marks seven of them as designated for AWS service-linked roles only, and AssociateAccessPolicy refuses those seven. Namespaces follow Kubernetes naming: lowercase letters, digits and hyphens, at most 63 characters. A scope has at most 100 of them, which is a limit of the simulator. They may contain `*` as a wildcard, which "Associate access policies with access entries" allows (for example `dev-*`). Associations are allowed only on `STANDARD` entries ("You can assign one or more access policies to access entries of type STANDARD"). Two differences from AWS output are known. The page's example `aws eks list-access-policies` output is in alphabetical order, while the simulator serves page order. That example (abbreviated, "Additional policies omitted") also shows AmazonAIOpsAssistantPolicy and AmazonARCRegionSwitchScalingPolicy, which have no section on the page. The ListAccessPolicies API reference sample (dated 2023) shows AmazonEMRJobPolicy, which no page read lists. The simulator does not serve these three, and AssociateAccessPolicy refuses them like any other ARN outside its list.
- **Tags.** The model's TagMap documentation reserves the `aws:` prefix in any letter case for keys and values. CreateCluster, CreateNodegroup, CreateFargateProfile and CreateAccessEntry refuse such a tag with `InvalidParameterException`, and TagResource refuses it with `BadRequestException`. UntagResource still removes any stored key. At most 50 tags are kept per resource.
- **Client tokens.** A `clientRequestToken` on CreateCluster, CreateNodegroup, CreateFargateProfile, CreateAccessEntry or UpdateAccessEntry is kept for 24 hours in the Region. Repeating the same request returns the resource it created. A different request with the same token returns `InvalidParameterException`, as does a repeat after the resource was deleted. The simulator keeps at most 10,000 EKS tokens. A new token beyond that returns `ResourceLimitExceededException`.
- **Paging.** List operations accept `maxResults` from 1 to 100 and default to 100, as the model documents. A `nextToken` is bound to the operation, the Region and the listed cluster or entry. Any other token returns `InvalidParameterException`. ListAccessPolicies models no client error, so it returns the common `ValidationError` (HTTP 400). ListClusters accepts `include=all`. The simulator has no connected clusters, so the result is the same.
- **Errors.** HTTP statuses come from the model and the API reference "Errors" sections: `InvalidParameterException` 400, `InvalidRequestException` 400, `ResourceLimitExceededException` 400, `ResourceInUseException` 409, `ResourceNotFoundException` 404, `BadRequestException` 400 and `NotFoundException` 404 for tags. "Common Error Types" gives `AccessDeniedException` HTTP 403. Error bodies carry `clusterName` and `nodegroupName` where the modeled shape has them.

## Kubernetes API

DescribeCluster of an `ACTIVE` cluster returns an `endpoint` such as `http://127.0.0.1:8080/_eks/us-east-1/demo`. It is a path of the simulator's own HTTP listener, so it opens no port and is reachable only where the simulator is. `endpointPublicAccess`, `endpointPrivateAccess` and `publicAccessCidrs` of the cluster are stored and reported, but they do not restrict this endpoint: it answers a caller from any address that reaches the simulator, even when `endpointPublicAccess` is false. Only the token and the access entry decide.

| Path below the endpoint | Methods |
| --- | --- |
| `/version`, `/api`, `/apis`, `/api/v1` | GET |
| `/api/v1/namespaces`, `/api/v1/namespaces/{name}` | POST and GET, GET and DELETE |
| `/api/v1/pods` | GET |
| `/api/v1/namespaces/{namespace}/pods`, `…/pods/{name}` | POST and GET, GET and DELETE |
| `…/pods/{name}/status`, `…/pods/{name}/log` | GET |

Everything else answers a Kubernetes `Status`: 404 for an unknown path, and 405 for watch, PUT, PATCH and the deletion of a collection. Lists take `labelSelector` and `fieldSelector` with `key=value`, `key!=value` and `key`, at most 50 of them; `limit` has no effect, because a list is always complete. A query parameter that the simulator does not read, such as `dryRun`, answers 400. A request body is JSON of at most 32 KiB. An object has at most 50 labels. A cluster starts with the namespaces `default`, `kube-node-lease`, `kube-public` and `kube-system`, which cannot be deleted, and has at most 50. All clusters together have at most 300 others. Deleting a namespace deletes its Pods at once.

### Who may call it

The only credential is the bearer token that [`aws eks get-token`](https://docs.aws.amazon.com/cli/latest/reference/eks/get-token.html) prints: `k8s-aws-v1.` and the base64url form of a presigned `sts:GetCallerIdentity` URL that also signs the cluster name as `x-k8s-aws-id`. Sign it with the [temporary credentials of a local role](sts-native.md). The URL can name an STS endpoint of AWS, a loopback address, or the host that the request itself uses. The simulator sends no request to it. It checks the signature against the credentials that its own STS issued, the way it checks other signed requests, and refuses a token 15 minutes after its `X-Amz-Date`. The simulator token, the console login, the operator key and an unsigned request answer 401. A token opens only the Kubernetes API of the cluster name that it signs.

1. The [access entry](#operations) whose `principalArn` is the ARN of the role lets the caller in. Without one, or on a cluster in the `CONFIG_MAP` mode, the answer is 401.
2. The access policies of the entry allow verbs on resources, as ["Review access policy permissions"](https://docs.aws.amazon.com/eks/latest/userguide/access-policy-permissions.html) lists them. Where the page says "read access" to a resource without a table, that is `get`, `list` and `watch`. AmazonEKSAutoNodePolicy allows nothing here, because the page names no verbs for its components. A policy with the `namespace` scope allows only requests inside a namespace that matches. A request that no policy allows answers 403 with the message of Kubernetes. No IAM policy is needed for it, as in AWS.

Differences from AWS: `kubernetesGroups` grant nothing, because there are no RBAC objects. AWS ties an entry to the ID of a role, so a role that is deleted and created again loses access; here the ARN alone decides. Impersonation headers answer 403.

### Clients

The endpoint is plain HTTP, unless the simulator is started with `--aws-sdk-dir`: then its listener uses TLS, the endpoint is an `https://` URL, and `ca.pem` in that directory is the CA. DescribeCluster never returns `certificateAuthority`. The official Python client works with `Configuration.host` set to the endpoint and the token as its bearer token, and so does `curl -H "Authorization: Bearer $TOKEN"`. kubectl does not send a bearer token over plain HTTP. Over TLS, kubectl 1.36 with `--server`, `--certificate-authority` and `--token` gets, describes and runs Pods and shows their logs. `aws eks update-kubeconfig` needs `certificateAuthority`, so it does not work. `kubectl create -f` needs `--validate=false`, because there is no OpenAPI document. `kubectl create namespace` sends protobuf, which answers 415, and `--watch` answers 405.

## Pods

A Pod that matches an `ACTIVE` Fargate profile when it is created gets the label `eks.amazonaws.com/fargate-profile` and runs once in the simulator's contained Python, like a [task of Amazon ECS on Fargate](aws-ecs.md). When several profiles match, the first by name takes it, unless the Pod has that label itself. A Pod without a matching profile stays `Pending`: its `PodScheduled` condition has the reason `Unschedulable` and the message `no nodes available to schedule pods`. A profile that is created later does not take it.

| Member | Supported |
| --- | --- |
| `metadata` | `name`, `namespace`, `labels`, `annotations` |
| `spec.containers` | Exactly one |
| `image` | The official image `python:3.12` in the forms that [Amazon ECS](aws-ecs.md) lists |
| `command` followed by `args` | `["python3", "-c", "<source>", "<argument>"...]`, without `$(NAME)` and `$$` |
| `env` | `name` and `value`, at most 50 variables with 7 KiB in all |
| `resources` | `cpu` and `memory`, which have no effect |
| `imagePullPolicy` | `Always` and `IfNotPresent` |
| `restartPolicy` | `Never`. It has to be given, because Kubernetes uses `Always` otherwise |

Any other member, such as `volumes`, `initContainers`, probes, `ports`, `serviceAccountName` or `valueFrom`, answers 422 and names the field. Six such members are accepted when they have the default value of Kubernetes: `dnsPolicy`, `schedulerName`, `terminationGracePeriodSeconds`, `enableServiceLinks`, `terminationMessagePath` and `terminationMessagePolicy`. An empty, false or null value is accepted too, because it changes nothing.

- `status` holds the real result. A program that ends with 0 makes the Pod `Succeeded` with the reason `Completed`; any other exit code makes it `Failed` with `Error`. A program that the simulator stops has the exit code 137 and a message that names the limit.
- A run has 30 seconds, 128 MiB of memory and 64 KiB of log. One Pod runs at a time and takes turns with the other background programs. It has no network, no service account token and no AWS credentials.
- The log is there when the program has ended. Until then it answers 400 for a waiting Pod and 503 for a running one. `tailLines`, `limitBytes` and `container` work; `follow` and `previous` are refused.
- Pods stay until they are deleted, at most 100 for a cluster and 300 for all clusters. Deleting a Pod ends its program at once, without a grace period.
- When a Fargate profile is deleted, a new Pod with a new UID takes the place of each of its Pods that has not ended. It has no conditions until the simulator has looked for another profile. Then it runs there, or stays pending.
- A Pod that waits while the simulator is updated can name a Python release that the new version does not have, such as `python:3.12.1`. It then ends as `Failed` with the reason `StartError`.
- After a restart with `--state` a waiting Pod still runs. A run that the stop interrupted is not repeated: the Pod is `Failed` with the exit code 137, and the message says so.
- There are no nodes, events, IP addresses, services or controllers such as Deployments and Jobs.

## Authorization

The actions come from the service authorization reference (https://servicereference.us-east-1.amazonaws.com/v1/eks/eks.json). Every request is authorized before the simulator reads or changes state.

| Operation | Checks |
| --- | --- |
| CreateCluster | `eks:CreateCluster` on `*`, `iam:PassRole` on `roleArn`, and `eks:TagResource` on the new cluster ARN when tags are sent. The reference also lists `eks:CreateAccessEntry` for the bootstrap admin entry. The simulator never creates that entry, so it does not check this action. |
| CreateNodegroup | `eks:CreateNodegroup` on the cluster ARN, `iam:PassRole` on `nodeRole`, and `eks:TagResource` on the new node group ARN when tags are sent. |
| CreateFargateProfile | `eks:CreateFargateProfile` on the cluster ARN, `iam:PassRole` on `podExecutionRoleArn`, and `eks:TagResource` on the new profile ARN when tags are sent. |
| CreateAccessEntry | `eks:CreateAccessEntry` on the cluster ARN, and `eks:TagResource` on the new entry ARN when tags are sent. For `EC2_LINUX` and `EC2_WINDOWS` it also checks `iam:PassRole` on the principal, as "Create access entries" requires. |
| ListClusters, ListAccessPolicies | The action on `*`. |
| DescribeCluster, DeleteCluster, ListNodegroups, ListFargateProfiles, ListAccessEntries | The action on the cluster ARN. |
| Node group, Fargate profile and access entry reads and changes | The action on the resource ARN. A missing resource is authorized on the ARN pattern of the requested name first, with `*` for the identifier. A denial on that pattern returns `AccessDeniedException` before the simulator says whether the resource exists. |

A refused or failed request changes nothing. Deleting a node group or changing an access entry re-checks inside the write transaction that the row it authorized is still the same one. If the row was replaced, the request returns `ResourceNotFoundException`.

## Upgrade

The earlier release stored clusters through the generic catalog, with status `CREATING`. Such rows still load. They keep the stored status, because they were never checked against these rules. They can be described, listed, tagged and deleted, but they take no node groups, Fargate profiles or access entries.

## Console and tests

Open **AWS service catalog** and select **Amazon Elastic Kubernetes Service**. The panel lists the Region's clusters with ListClusters and follows `nextToken` one page at a time. For a selected cluster it shows:

- the DescribeCluster values
- its node groups (ListNodegroups and DescribeNodegroup)
- its Fargate profiles (ListFargateProfiles and DescribeFargateProfile)
- its access entries (ListAccessEntries)
- the policies associated with a selected entry (ListAssociatedAccessPolicies)
- its [namespaces and Pods](#namespaces-and-pods-in-the-console)

Each list keeps its own error. A new selection drops answers that were still loading for the old one. The panel creates and deletes Fargate profiles with CreateFargateProfile and DeleteFargateProfile; tags of a profile need the SDK. Everything else is created and changed through the SDK, the API reference or the Kubernetes API.

### Namespaces and Pods in the console

The panel reads them from the [Kubernetes API](#kubernetes-api) of the cluster, and only the token of a role opens that API. The console session cannot sign one, so you paste the output of this command, which you run with the [temporary credentials of a local role](sts-native.md):

```sh
aws eks get-token --cluster-name demo --query status.token --output text
```

The page keeps the token in its memory only. It is gone when you choose **Discard token**, select another cluster or leave the page, and when the cluster refuses it. The page sends it to the `/_eks/` path of that cluster and nowhere else, without the console session. The access policies of the role decide what you see. A role with a namespace scope cannot list the namespaces, so the panel asks for the name of one.

Each Pod is shown with its phase, reason, exit code, message and Fargate profile, and with its log once its program has ended. The panel only reads Pods and does not follow them: refresh the list to see a change. The AWS console shows them to the signed-in principal, which needs `eks:AccessKubernetesApi` and permissions in Kubernetes ([View Kubernetes resources](https://docs.aws.amazon.com/eks/latest/userguide/view-kubernetes-resources.html), read on 2026-12-25). The simulator does not evaluate that action, because the token alone opens its Kubernetes API.

Go tests are in `internal/aws/catalog/eks_test.go`, `eks_nodegroup_test.go`, `eks_fargate_test.go`, `eks_access_test.go` and `eks_pods_test.go`, and in `internal/server/eks_kubernetes_test.go` for the token. The boto3 fixture `test/e2e/catalog_fixtures/eks.json` runs through `aws_catalog_fixtures.py`. `test/e2e/eks_lifecycle.py` drives the workflow across a restart, and `test/e2e/eks_pods.py` runs Pods with tokens of local roles. `test/e2e/service_scripts.py` runs both against `dist/tenkacloud-simulator`. The finite model is `formal/EKSClusterLifecycle.tla`.
