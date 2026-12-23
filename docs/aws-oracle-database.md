# Oracle Database@AWS

Oracle Database@AWS runs Oracle Exadata in Oracle Cloud Infrastructure (OCI) data centers inside AWS; AWS hosts the network and infrastructure resources while OCI provisions and runs them ([Getting started](https://docs.aws.amazon.com/odb/latest/UserGuide/getting-started.html)). The simulator has no OCI backend. It serves the AWS control-plane records of [issue #129](https://github.com/susumutomita/TenkaCloudSimulator/issues/129) (ODB networks, Exadata infrastructures, Exadata VM clusters and Autonomous VM clusters) with a bounded lifecycle in which nothing is ever provisioned, and refuses every operation that would need OCI. Operation names, members, enumerations and errors come from the pinned botocore 1.41.6 model (API version 2024-08-20). Rules the simulator chose itself are marked as simulator choices.

## Regions

The [user guide](https://docs.aws.amazon.com/odb/latest/UserGuide/getting-started.html) lists 23 supported Regions, including the four the simulator serves (us-east-1, us-west-2, ap-northeast-1, eu-west-1), so all four are served. The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/odb-service.html) lists only us-east-1 and us-west-2; the simulator follows the user guide. Each Region is isolated: an ID or ARN of another Region is ResourceNotFoundException.

## Lifecycle

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| ODB network | CreateOdbNetwork, GetOdbNetwork, ListOdbNetworks, UpdateOdbNetwork (displayName only), DeleteOdbNetwork | Generic catalog row. Client subnet IPv4 /16 to /27, backup subnet /16 to /28, no overlap with each other or with the OCI reserved ranges (100.106.0.0/16, 100.107.0.0/16, 169.254.0.0/16, 224.0.0.0/4, 240.0.0.0/4), as "Planning IP address space" documents. Managed service access, policy documents, cross-Region restore sources and peered CIDR changes are refused. |
| Exadata infrastructure | CreateCloudExadataInfrastructure, GetCloudExadataInfrastructure, ListCloudExadataInfrastructures, UpdateCloudExadataInfrastructure (maintenanceWindow), DeleteCloudExadataInfrastructure | Generic catalog row; capacity, versions and OCI identifiers are not reported. |
| Exadata VM cluster | CreateCloudVmCluster, GetCloudVmCluster, ListCloudVmClusters, DeleteCloudVmCluster | Native; ID `vmc_` plus 10 characters, ARN `arn:aws:odb:<region>:<account>:cloud-vm-cluster/<id>`. |
| Autonomous VM cluster | CreateCloudAutonomousVmCluster, GetCloudAutonomousVmCluster, ListCloudAutonomousVmClusters, DeleteCloudAutonomousVmCluster | Native; ID `avmc_` plus 10 characters. |

Every resource is recorded with status FAILED and the statusReason "Not provisioned: the simulator has no Oracle Cloud Infrastructure backend, so no OCI resource was created." No resource ever becomes AVAILABLE, and no OCID, OCI URL, DNS name, SCAN address, node, database server, capacity or maintenance run is reported. Networks and infrastructures that an earlier release stored as PROVISIONING are reported FAILED the same way when read; the stored row is not rewritten. A delete removes the resource at once (nothing is terminated in OCI). Marketplace registration and OCI onboarding are not modeled and not required, although AWS requires an accepted offer before resources can be created.

VM clusters (both kinds):

- The Exadata infrastructure and the ODB network are named by ID or ARN and must exist in the Region (ResourceNotFoundException). "You can deploy a VM cluster only into the AZ where you created your ODB network and Oracle Exadata infrastructure": the zones are compared by AZ ID when both resources carry one and by AZ name when both carry one; a name and an ID cannot be compared without the account's zone mapping, so that pair is accepted (ValidationException otherwise).
- AWS creates a VM cluster on an available infrastructure. The simulator never makes one available, so it records the cluster FAILED instead of refusing it (a simulator choice).
- `dbServers` is refused with ValidationException because no database server exists (ListDbServers is not implemented).
- Exadata VM cluster host names are unique within the ODB network, compared without regard to case (ConflictException), and can't be `localhost` or `hostname` or contain `-version` (ValidationException), as the API reference documents. The 63-character limit of host name plus domain is not checked. `scanListenerPortTcp` refuses 2484, 6100, 6200, 7060, 7070, 7085 and 7879 and defaults to 1521, returned as `listenerPort`; `licenseModel` defaults to LICENSE_INCLUDED and `timeZone` to UTC.
- `giVersion`, `systemVersion`, SSH public keys, CPU, memory and storage sizes are stored as given: ListGiVersions, ListSystemVersions and the infrastructure's capacity are not available to check them against.
- A `clientToken` returns the first result for 24 hours ("The client token is valid for up to 24 hours after it's first used") and is refused with ConflictException when the other parameters differ or the cluster it created was deleted.
- Display names must begin with a letter or underscore, hold only letters, digits, underscores and hyphens, and never two hyphens in a row (the model's ResourceDisplayName pattern, which Go's regular expressions cannot compile with its lookahead, is checked by hand). Control characters are refused in every string member.

Deletion: "You can't delete an ODB network that is currently in use by a VM cluster" ([Managing](https://docs.aws.amazon.com/odb/latest/UserGuide/managing.html)) — DeleteOdbNetwork answers ValidationException with reason `other`, the only refusal it models. DeleteCloudExadataInfrastructure answers ConflictException while a VM cluster or Autonomous VM cluster uses the infrastructure ("make sure to delete all of the VM clusters that are hosted on this Exadata infrastructure"). `deleteAssociatedResources` is accepted because no OCI resource exists.

## Quotas and paging

"AWS doesn't set or enforce quotas for Oracle Database@AWS resources. Quotas are enforced by Oracle Cloud Infrastructure" ([Quotas](https://docs.aws.amazon.com/odb/latest/UserGuide/quotas.html)). The simulator keeps at most 10 networks, 10 infrastructures, 10 VM clusters and 10 Autonomous VM clusters per Region (a simulator choice) and answers ServiceQuotaExceededException with quotaCode `simulator-limit`. The List operations return 10 items by default, as the model documents, accept maxResults 1 to 1000 and continue with a nextToken bound to the operation, Region and infrastructure filter.

## Authorization and errors

Each operation evaluates the actions the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/odb/odb.json) lists under its `AuthorizedActions`, before anything is read:

| Operation | Actions and resources |
| --- | --- |
| CreateCloudVmCluster | `odb:CreateCloudVmCluster` on the infrastructure ARN and on the network ARN, `odb:CreateDbNode` on `db-node/*`, and `odb:TagResource` on the new cluster ARN when tags are given |
| CreateCloudAutonomousVmCluster | `odb:CreateCloudAutonomousVmCluster` on the infrastructure and network ARNs, and `odb:TagResource` when tags are given |
| CreateOdbNetwork, CreateCloudExadataInfrastructure | the create action and `odb:TagResource` when tags are given |
| ListCloudVmClusters, ListCloudAutonomousVmClusters | the list action on the infrastructure ARN when `cloudExadataInfrastructureId` is given, otherwise on `*` |
| DeleteCloudVmCluster | `odb:DeleteCloudVmCluster` on the cluster ARN and `odb:DeleteDbNode` on `db-node/*` |
| Get and other Delete operations | their own action on the resource's ARN |

Each operation's Errors section in the [API reference](https://docs.aws.amazon.com/odb/latest/APIReference/API_CreateCloudVmCluster.html) gives AccessDeniedException HTTP 400, and the simulator answers a denial with 400 (the Common Errors page lists 403; the per-operation sections are followed). Every modeled client error is HTTP 400. Refusals carry the members their modeled exceptions require: `reason` on ValidationException (`fieldValidationFailed` for input, `other` for a network in use), `resourceId` and `resourceType` on ResourceNotFoundException and ConflictException (the resource type is the simulator's kind name, such as `cloudVmCluster`, because AWS does not document the values), and `quotaCode` on ServiceQuotaExceededException. A refused request changes nothing.

## What is not implemented

HTTP 501 UnknownOperationException: VM cluster updates, database servers and nodes (ListDbServers, GetDbServer, ListDbNodes, GetDbNode, StartDbNode, StopDbNode, RebootDbNode), ListAutonomousVirtualMachines, ODB peering connections, AssociateIamRoleToResource and DisassociateIamRoleFromResource, InitializeService, AcceptMarketplaceRegistration, GetCloudExadataInfrastructureUnallocatedResources, ListDbSystemShapes, ListGiVersions, ListSystemVersions and GetOciOnboardingStatus. These need OCI capacity, OCI-issued versions or cross-account onboarding the simulator does not have.

## Console and tests

In **AWS service catalog**, select **Oracle Database@AWS**. The generic tables list and create networks and infrastructures; the **VM clusters** panel lists the Exadata VM clusters and Autonomous VM clusters of the selected Region, following every nextToken, shows each status and statusReason, and deletes clusters. A failed list or delete is reported under its own name, and a list is shown only for the Region it was read in.

`internal/aws/catalog/odb_test.go` covers wire shapes, refusals without side effects, host names, IAM allow, deny and explicit deny including the dependent actions, client tokens over two token lifetimes, paging, Region isolation, the limits, in-use deletes, restart, rows stored by the previous release, concurrency and storage faults. `test/e2e/odb_clusters.py` drives the workflow with boto3 against the built binary with two teams and a restart, and reads the clusters in the console and through the API reference; the `service-scripts` job of a manual CI run starts it. `test/e2e/catalog_fixtures/odb.json` runs under `test/e2e/aws_catalog_fixtures.py`. The finite model `formal/OdbClusterLifecycle.tla` checks live parents, the FAILED-only lifecycle, the shared Availability Zone, host name uniqueness, one cluster per token, the limit and denial frames; it is not a proof of the implementation.

## Official pages of the operations

Operations that the sections above name without a link:

[CreateCloudAutonomousVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_CreateCloudAutonomousVmCluster.html), [CreateCloudExadataInfrastructure](https://docs.aws.amazon.com/odb/latest/APIReference/API_CreateCloudExadataInfrastructure.html), [CreateCloudVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_CreateCloudVmCluster.html), [CreateOdbNetwork](https://docs.aws.amazon.com/odb/latest/APIReference/API_CreateOdbNetwork.html), [DeleteCloudAutonomousVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_DeleteCloudAutonomousVmCluster.html), [DeleteCloudExadataInfrastructure](https://docs.aws.amazon.com/odb/latest/APIReference/API_DeleteCloudExadataInfrastructure.html), [DeleteCloudVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_DeleteCloudVmCluster.html), [DeleteOdbNetwork](https://docs.aws.amazon.com/odb/latest/APIReference/API_DeleteOdbNetwork.html), [GetCloudAutonomousVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_GetCloudAutonomousVmCluster.html), [GetCloudExadataInfrastructure](https://docs.aws.amazon.com/odb/latest/APIReference/API_GetCloudExadataInfrastructure.html), [GetCloudVmCluster](https://docs.aws.amazon.com/odb/latest/APIReference/API_GetCloudVmCluster.html), [GetOdbNetwork](https://docs.aws.amazon.com/odb/latest/APIReference/API_GetOdbNetwork.html), [ListCloudAutonomousVmClusters](https://docs.aws.amazon.com/odb/latest/APIReference/API_ListCloudAutonomousVmClusters.html), [ListCloudExadataInfrastructures](https://docs.aws.amazon.com/odb/latest/APIReference/API_ListCloudExadataInfrastructures.html), [ListCloudVmClusters](https://docs.aws.amazon.com/odb/latest/APIReference/API_ListCloudVmClusters.html), [ListOdbNetworks](https://docs.aws.amazon.com/odb/latest/APIReference/API_ListOdbNetworks.html), [ListTagsForResource](https://docs.aws.amazon.com/odb/latest/APIReference/API_ListTagsForResource.html), [TagResource](https://docs.aws.amazon.com/odb/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/odb/latest/APIReference/API_UntagResource.html), [UpdateCloudExadataInfrastructure](https://docs.aws.amazon.com/odb/latest/APIReference/API_UpdateCloudExadataInfrastructure.html), [UpdateOdbNetwork](https://docs.aws.amazon.com/odb/latest/APIReference/API_UpdateOdbNetwork.html).
