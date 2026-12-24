# AWS CloudHSM

**No HSM exists here, and a cluster protects no key.** The simulator serves the control plane of CloudHSM (`cloudhsmv2`): clusters, the inventory of their HSMs, and backups. It performs no cryptographic operation, runs no client endpoint (PKCS #11, JCE, OpenSSL, KSP or the CloudHSM CLI), and stores no key material or HSM user, also not in a backup. Each team keeps its records in its SQLite database, and nothing leaves the process. Shapes and errors come from the pinned botocore 1.41.6 model `cloudhsmv2` (JSON 1.1, target prefix `BaldrApiService`, signing name `cloudhsm`). The pages linked below were read on 2026-12-23.

Where AWS runs hardware, the simulator stops in an honest state: an HSM stays `CREATE_IN_PROGRESS`, and a cluster stops at `INITIALIZED`. AWS makes it `ACTIVE` when the owner [activates it with the CloudHSM CLI](https://docs.aws.amazon.com/cloudhsm/latest/userguide/activate-cluster.html) on a real HSM. The `StateMessage` of every cluster and HSM says that no HSM exists.

## Operations

15 of the 18 operations are served.

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| [CreateCluster](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_CreateCluster.html) | `cloudhsm:CreateCluster` on the backup it restores, or `*`; also `cloudhsm:TagResource` on the new cluster when tags are given | Places the cluster in native EC2 subnets. `UNINITIALIZED` at once, or `INITIALIZED` with `SourceBackupId`. |
| [DescribeClusters](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DescribeClusters.html) | `cloudhsm:DescribeClusters` on `*` | Filters `clusterIds`, `vpcIds` and `states`; at most 25 per page. |
| [ModifyCluster](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_ModifyCluster.html) | `cloudhsm:ModifyCluster` on the cluster | Changes `BackupRetentionPolicy` only. |
| [InitializeCluster](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_InitializeCluster.html) | `cloudhsm:InitializeCluster` on the cluster | Verifies the certificates (see below), then the cluster is `INITIALIZED`. |
| [DeleteCluster](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DeleteCluster.html) | `cloudhsm:DeleteCluster` on the cluster | Refused while the cluster has an HSM. Answers `DELETE_IN_PROGRESS`; the cluster is gone at once. Its backups stay. |
| [CreateHsm](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_CreateHsm.html) | `cloudhsm:CreateHsm` on the cluster | Adds an inventory entry in an Availability Zone of the cluster. |
| [DeleteHsm](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DeleteHsm.html) | `cloudhsm:DeleteHsm` on `*` | Removes the entry that `HsmId` names. |
| [DescribeBackups](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DescribeBackups.html) | `cloudhsm:DescribeBackups` on `*` | Filters `backupIds`, `sourceBackupIds`, `clusterIds`, `states` and `neverExpires`; at most 50 per page. |
| [CopyBackupToRegion](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_CopyBackupToRegion.html) | `cloudhsm:CopyBackupToRegion` on the backup; also `cloudhsm:TagResource` on the copy when it gets tags | Copies a `READY` backup to another Region of the simulator at once. |
| [DeleteBackup](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DeleteBackup.html), [RestoreBackup](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_RestoreBackup.html) | the action of the same name on the backup | `PENDING_DELETION` for seven days, and back to `READY`. |
| [ModifyBackupAttributes](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_ModifyBackupAttributes.html) | `cloudhsm:ModifyBackupAttributes` on the backup | Sets `NeverExpires` of a `READY` backup. |
| [TagResource](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_UntagResource.html), [ListTags](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_ListTags.html) | the action of the same name on the cluster or backup | Take the ID of a cluster or backup. `ListTags` answers every tag and refuses `MaxResults` and `NextToken`. |

Actions and resources follow the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cloudhsm.html). It also lists `ec2:DescribeSubnets` for CreateCluster, which is not checked although the simulator reads the subnets, and EC2 actions for security groups and network interfaces and `cloudhsm:UntagResource` for a copy, which are not checked because the simulator creates no such resource and removes no tag. The condition keys `aws:RequestTag`, `aws:ResourceTag` and `aws:TagKeys` are not passed to the policy evaluator.

[PutResourcePolicy](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_PutResourcePolicy.html), [GetResourcePolicy](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_GetResourcePolicy.html) and [DeleteResourcePolicy](https://docs.aws.amazon.com/cloudhsm/latest/APIReference/API_DeleteResourcePolicy.html) share a backup with another account. A team has one account, so they answer `UnknownOperationException` (HTTP 501), and DescribeBackups with `Shared` true answers an empty list.

## Clusters and HSMs

- `HsmType` is `hsm2m.medium` only. AWS [accepts no new `hsm1.medium` cluster since April 2025 and ended its support on March 31, 2026](https://docs.aws.amazon.com/cloudhsm/latest/userguide/compliance-dep-notif.html). `HsmType` of ModifyCluster only moves clusters away from `hsm1.medium`, so it is refused.
- `Mode` (`FIPS` or `NON_FIPS`) is [required for this type](https://docs.aws.amazon.com/cloudhsm/latest/userguide/create-cluster.html).
- The one to ten subnets must exist in the native EC2 store, belong to one VPC and lie in different Availability Zones. `NetworkType` `DUALSTACK` is refused, because the simulator gives an HSM no IPv6 address.
- No security group and no elastic network interface is created. `SecurityGroup`, `EniId`, `EniIp` and `PreCoPassword` are never reported, `IpAddress` of CreateHsm and `EniId` and `EniIp` of DeleteHsm are refused, and the EC2 store does not see the cluster when a subnet is deleted.
- An `UNINITIALIZED` cluster takes [one HSM](https://docs.aws.amazon.com/cloudhsm/latest/userguide/create-hsm.html); add others after initialization.
- The console shows the HSMs of a cluster in the details of the cluster. Its Hsm tab only adds one, because no official operation lists HSMs.
- [Quotas](https://docs.aws.amazon.com/cloudhsm/latest/userguide/limits.html): 4 clusters and 6 HSMs per Region. The page names no error code; the simulator answers `CloudHsmInvalidRequestException`.

## Initialization

The first HSM of an uninitialized cluster gives it a certificate signing request in `Certificates.ClusterCsr`. In AWS the HSM holds the private key. Here the simulator signs the request with a new ECDSA P-256 key and discards the key, so nobody can ever prove possession of the cluster certificate. Removing that HSM removes the request.

Sign the request with your own authority as in [Initialize the cluster](https://docs.aws.amazon.com/cloudhsm/latest/userguide/initialize-cluster.html), for example with `openssl x509 -req`. InitializeCluster then verifies for real, at the simulator time, that:

- `SignedCert` is one certificate of at most 8,192 bytes that carries the public key of the request;
- `TrustAnchor` is the self-signed root, or a chain in issuing order that ends with it: at most four certificates in 16,384 bytes;
- every signature, validity period and CA constraint of the path holds;
- the authorities use RSA 2048, 3072 or 4096, or ECDSA P-256, P-384 or P-521, and every certificate is signed with SHA-256, SHA-384 or SHA-512 (RSA with PKCS #1 v1.5 or PSS). AWS also lists SHA-224; Go cannot verify it in a certificate, so it is refused.

The HSM, AWS hardware and manufacturer hardware certificates are not reported: they would attest hardware. The trust anchor is not stored.

## Backups

AWS backs up a cluster [at least every 24 hours, when it is activated, and when an HSM is added to or removed from an active cluster](https://docs.aws.amazon.com/cloudhsm/latest/userguide/manage-backups.html). No cluster becomes active here, so an `INITIALIZED` one takes its place: removing an HSM, or adding one beside another, creates a backup in the same transaction. It is `READY` at once and holds the cluster certificate, type and mode. There is no periodic backup.

Time passes on the simulator clock, and the rules are applied when a CloudHSM request arrives in the Region:

- A `READY` backup older than the [retention policy](https://docs.aws.amazon.com/cloudhsm/latest/userguide/manage-backup-retention.html) of its cluster (7 to 379 days, 90 by default) becomes `PENDING_DELETION`. The newest backup of a cluster and one with `NeverExpires` stay. As AWS advises, change the policy before you restore such a backup; otherwise the next request marks it again.
- A `PENDING_DELETION` backup [can be restored for seven days](https://docs.aws.amazon.com/cloudhsm/latest/userguide/delete-restore-backup.html). Then it is gone; the state `DELETED` is never reported.
- A copy and the backups of a deleted cluster have no retention policy. A copy reports the cluster of its source as `ClusterId` and as `SourceCluster`, so the filter `clusterIds` finds it; it never counts as the newest backup of that cluster.

CreateCluster with `SourceBackupId` (ID or ARN) needs a `READY` backup of the same Region and the [same mode](https://docs.aws.amazon.com/cloudhsm/latest/userguide/cluster-hsm-types.html). DescribeBackups lists backups in the order in which the Region received them; `SortAscending` is refused.

A Region holds at most 200 backups, a simulator bound. In a full Region a new backup or copy replaces the `PENDING_DELETION` backup that is nearest to its deletion, which can then no longer be restored. Without such a backup the request is refused, also DeleteHsm; delete a backup and send it again.
