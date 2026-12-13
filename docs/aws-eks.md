# Amazon Elastic Kubernetes Service

The simulator serves the Amazon EKS control-plane API for clusters, managed node groups and access entries. It is metadata only. No Kubernetes API server runs, so nothing can be deployed. No EC2 instance, Auto Scaling group, network interface or add-on exists. Each team has its own process, SQLite database and token authority. Every Region keeps separate state. The wire protocol is the rest-json protocol of the pinned botocore 1.41.6 model (`eks` 2017-11-01).

## Operations

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Cluster | CreateCluster, DescribeCluster, ListClusters, DeleteCluster | A new cluster is `CREATING` and becomes `ACTIVE` five seconds later on the engine clock. DeleteCluster moves it to `DELETING`. Five seconds after that it is gone. Status is evaluated when a cluster is read. No background process runs. The next EKS write in the Region removes finished deletions from the database. |
| Managed node group | CreateNodegroup, DescribeNodegroup, ListNodegroups, DeleteNodegroup | Node groups follow the same CREATING, ACTIVE, DELETING timeline. A node group can be created only on an `ACTIVE` cluster and only at the cluster's Kubernetes version. |
| Access entry | CreateAccessEntry, DescribeAccessEntry, ListAccessEntries, UpdateAccessEntry, DeleteAccessEntry | Entries can be created only on an `ACTIVE` cluster whose authentication mode is `API` or `API_AND_CONFIG_MAP`. Each principal ARN has one entry per cluster. |
| Access policy | ListAccessPolicies, AssociateAccessPolicy, DisassociateAccessPolicy, ListAssociatedAccessPolicies | Policies are associated with `STANDARD` entries at `cluster` or `namespace` scope. Associating a policy again changes its scope and keeps `associatedAt`. Nothing evaluates these policies against a Kubernetes request. |
| Tags | TagResource, UntagResource, ListTagsForResource | These work on clusters, node groups and access entries of the request's Region. A resource of another Region, or one whose deletion has finished, returns `NotFoundException`. |

Every other operation of the model returns HTTP 501 `UnknownOperationException`. These include UpdateClusterConfig, UpdateClusterVersion, DescribeUpdate, ListUpdates, the node group update operations, Fargate profiles, add-ons, capabilities, identity provider configs, pod identity associations, insights, RegisterCluster and EKS Anywhere subscriptions.

The five-second creation and deletion time is the simulator's choice. AWS documents no duration. The botocore waiters poll every 30 seconds (`ClusterActive`, `NodegroupActive`), so a waiter succeeds on its second poll.

## Official sources and decisions

All pages below were read on 2026-12-13.

- **Kubernetes versions.** The release calendar comes from "Understand the Kubernetes version lifecycle on EKS" (https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions.html). A version can be created from its Amazon EKS release date until its end of extended support, at 00:00 UTC on the engine clock. On the reading date that allowed 1.32 to 1.37: standard support covers 1.35 to 1.37 and extended support covers 1.32 to 1.34. 1.32 ends extended support on 2027-03-23 and 1.37 is available from 2026-10-01. A cluster created before its version ended can still be described. CreateCluster says "the default version available in Amazon EKS is used" but names no version, so the simulator requires `version`. Clusters are never auto-upgraded.
- **Quotas.** The values come from "Amazon Elastic Kubernetes Service endpoints and quotas" (https://docs.aws.amazon.com/general/latest/gr/eks.html). Exceeding one returns `ResourceLimitExceededException`.
  - 100 clusters per Region
  - 30 managed node groups per cluster
  - 450 nodes per managed node group (enforced as `maxSize`)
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
- **Requests that need the caller's identity.** With `bootstrapClusterCreatorAdminPermissions` true in the `API` or `API_AND_CONFIG_MAP` mode, AWS creates an admin access entry for the caller. The simulator's AWS catalog does not know the caller's IAM ARN, so it refuses that combination with `InvalidParameterException`. Send `false` and create the entry with CreateAccessEntry. In the `CONFIG_MAP` mode the creator would be added to the `aws-auth` ConfigMap. No Kubernetes API exists, so this is accepted and has no effect. `bootstrapSelfManagedAddons` is accepted for the same reason. No add-ons are installed in either case.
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
- **DeleteCluster.** "Delete a cluster" says node groups must be deleted first. A cluster with node groups, including deleting ones, returns `ResourceInUseException` (HTTP 409). Access entries and their associations are deleted with the cluster. The documentation does not say this; it is the simulator's choice. Deleting a cluster or node group that is already `DELETING` also returns `ResourceInUseException`.
- **Access entries.** The rules come from "Create access entries", "Grant IAM users access to Kubernetes with EKS access entries" and "Migrating existing aws-auth ConfigMap entries to access entries".
  - `principalArn` must be an IAM user or role ARN. STS session principals and service-linked roles are refused.
  - The simulated types are `STANDARD`, `EC2_LINUX` and `EC2_WINDOWS`. `FARGATE_LINUX`, `EC2` (Auto Mode), `HYBRID_LINUX` and `HYPERPOD_LINUX` are refused, because those features are not simulated.
  - The EC2 types need a role of the cluster's account and take no `username`, `kubernetesGroups` or access policy.
  - Usernames and Kubernetes groups can't start with `system:`, `amazon:`, `aws:`, `eks:` or `iam:`.
  - Default usernames are the user ARN for an IAM user, `arn:aws:sts::<account>:assumed-role/<role>/{{SessionName}}` for a role, and `system:node:{{EC2PrivateDNSName}}` for the EC2 types.
  - No page names the error for an access entry operation on a `CONFIG_MAP` cluster. The simulator answers `InvalidRequestException`. Principals are not resolved in IAM.
- **Access policies.** ListAccessPolicies returns, in page order, the 25 policies of "Review access policy permissions" (`arn:aws:eks::aws:cluster-access-policy/<name>`). The page marks seven of them as designated for AWS service-linked roles only, and AssociateAccessPolicy refuses those seven. Namespaces follow Kubernetes naming: lowercase letters, digits and hyphens, at most 63 characters. They may contain `*` as a wildcard, which "Associate access policies with access entries" allows (for example `dev-*`). Associations are allowed only on `STANDARD` entries ("You can assign one or more access policies to access entries of type STANDARD"). Two differences from AWS output are known. The page's example `aws eks list-access-policies` output is in alphabetical order, while the simulator serves page order. That example (abbreviated, "Additional policies omitted") also shows AmazonAIOpsAssistantPolicy and AmazonARCRegionSwitchScalingPolicy, which have no section on the page. The ListAccessPolicies API reference sample (dated 2023) shows AmazonEMRJobPolicy, which no page read lists. The simulator does not serve these three, and AssociateAccessPolicy refuses them like any other ARN outside its list.
- **Tags.** The model's TagMap documentation reserves the `aws:` prefix in any letter case for keys and values. CreateCluster, CreateNodegroup and CreateAccessEntry refuse such a tag with `InvalidParameterException`, and TagResource refuses it with `BadRequestException`. UntagResource still removes any stored key. At most 50 tags are kept per resource.
- **Client tokens.** A `clientRequestToken` on CreateCluster, CreateNodegroup, CreateAccessEntry or UpdateAccessEntry is kept for 24 hours in the Region. Repeating the same request returns the resource it created. A different request with the same token returns `InvalidParameterException`, as does a repeat after the resource was deleted. The simulator keeps at most 10,000 EKS tokens. A new token beyond that returns `ResourceLimitExceededException`.
- **Paging.** List operations accept `maxResults` from 1 to 100 and default to 100, as the model documents. A `nextToken` is bound to the operation, the Region and the listed cluster or entry. Any other token returns `InvalidParameterException`. ListAccessPolicies models no client error, so it returns the common `ValidationError` (HTTP 400). ListClusters accepts `include=all`. The simulator has no connected clusters, so the result is the same.
- **Errors.** HTTP statuses come from the model and the API reference "Errors" sections: `InvalidParameterException` 400, `InvalidRequestException` 400, `ResourceLimitExceededException` 400, `ResourceInUseException` 409, `ResourceNotFoundException` 404, `BadRequestException` 400 and `NotFoundException` 404 for tags. "Common Error Types" gives `AccessDeniedException` HTTP 403. Error bodies carry `clusterName` and `nodegroupName` where the modeled shape has them.

## Authorization

The actions come from the service authorization reference (https://servicereference.us-east-1.amazonaws.com/v1/eks/eks.json). Every request is authorized before the simulator reads or changes state.

| Operation | Checks |
| --- | --- |
| CreateCluster | `eks:CreateCluster` on `*`, `iam:PassRole` on `roleArn`, and `eks:TagResource` on the new cluster ARN when tags are sent. The reference also lists `eks:CreateAccessEntry` for the bootstrap admin entry. The simulator never creates that entry, so it does not check this action. |
| CreateNodegroup | `eks:CreateNodegroup` on the cluster ARN, `iam:PassRole` on `nodeRole`, and `eks:TagResource` on the new node group ARN when tags are sent. |
| CreateAccessEntry | `eks:CreateAccessEntry` on the cluster ARN, and `eks:TagResource` on the new entry ARN when tags are sent. For `EC2_LINUX` and `EC2_WINDOWS` it also checks `iam:PassRole` on the principal, as "Create access entries" requires. |
| ListClusters, ListAccessPolicies | The action on `*`. |
| DescribeCluster, DeleteCluster, ListNodegroups, ListAccessEntries | The action on the cluster ARN. |
| Node group and access entry reads and changes | The action on the resource ARN. A missing resource is authorized on the ARN pattern of the requested name first, with `*` for the identifier. A denial on that pattern returns `AccessDeniedException` before the simulator says whether the resource exists. |

A refused or failed request changes nothing. Deleting a node group or changing an access entry re-checks inside the write transaction that the row it authorized is still the same one. If the row was replaced, the request returns `ResourceNotFoundException`.

## Upgrade

The earlier release stored clusters through the generic catalog, with status `CREATING`. Such rows still load. They keep the stored status, because they were never checked against these rules. They can be described, listed, tagged and deleted, but they take no node groups or access entries.

## Console and tests

Open **AWS service catalog** and select **Amazon Elastic Kubernetes Service**. The panel lists the Region's clusters with ListClusters and follows `nextToken` one page at a time. For a selected cluster it shows:

- the DescribeCluster values
- its node groups (ListNodegroups and DescribeNodegroup)
- its access entries (ListAccessEntries)
- the policies associated with a selected entry (ListAssociatedAccessPolicies)

Each list keeps its own error. A new selection drops answers that were still loading for the old one. The panel only reads. Clusters, node groups and access entries are created and changed through the SDK or the API reference.

Go tests are in `internal/aws/catalog/eks_test.go`, `eks_nodegroup_test.go` and `eks_access_test.go`. The boto3 fixture `test/e2e/catalog_fixtures/eks.json` runs through `aws_catalog_fixtures.py`. `test/e2e/eks_lifecycle.py` drives the workflow across a restart. No CI step runs that script; run it by hand against `dist/tenkacloud-simulator`. The finite model is `formal/EKSClusterLifecycle.tla`.
