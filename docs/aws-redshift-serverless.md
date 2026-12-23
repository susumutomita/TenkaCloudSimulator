# Amazon Redshift Serverless

The simulator stores Redshift Serverless namespaces and workgroups (`redshift-serverless`, JSON protocol, target prefix `RedshiftServerless`, pinned botocore 1.41.6 shapes) in the team's SQLite database. A stored workgroup accepts the bounded SQL statement of the [Redshift Data API](aws-redshift-data.md). **No endpoint listens**: nothing is provisioned, and no SQL client or driver can connect. [Workgroups and namespaces](https://docs.aws.amazon.com/redshift/latest/mgmt/serverless-workgroup-namespace.html)

## Operations

| Operation | Local behaviour |
| --- | --- |
| [CreateNamespace](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_CreateNamespace.html) | Stores namespaceName, adminUsername, dbName (default `dev`), kmsKeyId, logExports, iamRoles, defaultIamRoleArn and tags. |
| [GetNamespace](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_GetNamespace.html), [ListNamespaces](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_ListNamespaces.html) | Return the stored namespaces; a list has pages of at most 100. |
| [UpdateNamespace](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_UpdateNamespace.html) | Changes kmsKeyId, logExports, or iamRoles together with defaultIamRoleArn: one of the three per request, as documented. |
| [DeleteNamespace](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_DeleteNamespace.html) | Answers `ConflictException` while the namespace has a workgroup. A final snapshot is refused. |
| [CreateWorkgroup](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_CreateWorkgroup.html) | Needs an existing namespace without a workgroup. Stores the capacities, configuration parameters, routing, address type, subnets, security groups, price-performance target, track and tags. |
| [GetWorkgroup](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_GetWorkgroup.html), [ListWorkgroups](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_ListWorkgroups.html) | Return the stored workgroups, never with an endpoint or port. |
| [UpdateWorkgroup](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_UpdateWorkgroup.html) | Changes one setting per request, as documented. trackName cannot be updated. |
| [DeleteWorkgroup](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_DeleteWorkgroup.html) | Deletes the workgroup. Its statements stay readable for their 24 hours. |
| [TagResource](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/API_ListTagsForResource.html) | Tags of a namespace or workgroup, at most 50. |

Every other official operation answers HTTP 501 `UnknownOperationException`.

## Run a statement on a workgroup

```sh
aws redshift-serverless create-namespace --namespace-name sales-ns --db-name sales
aws redshift-serverless create-workgroup --workgroup-name sales-wg --namespace-name sales-ns
aws redshift-data execute-statement --workgroup-name sales-wg --database sales --sql 'SELECT 1 AS answer'
```

Read the result with `aws redshift-data get-statement-result --id <Id>`. The [Data API page](aws-redshift-data.md#the-supported-statement) describes the one supported statement form.

## Passwords

`adminUserPassword`, `manageAdminPassword` and `adminPasswordSecretKmsKeyId` are refused with `ValidationException`, as the matching members of a Redshift cluster are. No password or secret is accepted, stored or returned. adminUsername cannot be updated, because AWS updates it only together with adminUserPassword.

## Limits

- Status is `AVAILABLE` as soon as a namespace or workgroup is stored and after each update, because there is nothing to provision; `CREATING` and `MODIFYING` are never reported. This is a simulator choice.
- `port` is refused, and `endpoint`, `patchVersion` and `workgroupVersion` are never returned.
- KMS keys, log exports, capacities, configuration parameters, subnets, security groups and the other settings are stored without being resolved. None of them changes how a statement runs.
- baseCapacity is 4, a multiple of 8 from 8 to 512 or a multiple of 32 up to 1024 RPUs, and 128 by default. [Compute capacity](https://docs.aws.amazon.com/redshift/latest/mgmt/serverless-capacity.html)
- 25 namespaces and 25 workgroups per Region, the published default quotas; one more answers `ValidationException`. [Quotas](https://docs.aws.amazon.com/redshift/latest/mgmt/amazon-redshift-limits.html)

## Authorization

Each operation checks its own `redshift-serverless` action on `arn:aws:redshift-serverless:<region>:<account>:namespace/<namespaceId>` or `...:workgroup/<workgroupId>`; ListNamespaces and ListWorkgroups check `*`. CreateNamespace and UpdateNamespace also check `iam:PassRole` on every role in iamRoles (the condition key `iam:PassedToService` is not evaluated), and a create with tags also checks `redshift-serverless:TagResource`. A denied call answers `AccessDeniedException` with HTTP 403. [Service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonredshiftserverless.html)

## Console

Open **AWS service catalog** and select **Amazon Redshift Serverless**. The generic page creates, lists, edits, tags and deletes namespaces and workgroups.
