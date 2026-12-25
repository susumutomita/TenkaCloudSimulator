# Amazon Elastic VMware Service (EVS)

The simulator keeps Amazon EVS environments in the team's SQLite database. What it can really provide depends on the deployment mode, which is `vcfVersion` in CreateEnvironment:

- **Self-deployed** (`SELF_DEPLOYED`): in AWS, "environment creation provisions the Amazon Elastic VMware Service VLAN subnets that you specify. It doesn't deploy VMware Cloud Foundation (VCF) or create hosts". The simulator does the same: it creates the ten VLAN subnets in its Amazon EC2, and the environment is `CREATED`.
- **EVS-deployed** (`VCF-5.2.1`, `VCF-5.2.2`): in AWS, CreateEnvironment also validates DNS records, provisions bare-metal ESX hosts and installs VCF over several hours. None of that can be done locally, so the request is stored as configuration metadata, the environment stays `CREATING`, and the host and VLAN operations answer what AWS documents for an environment that is still initializing.

An ESX host is an EC2 bare-metal instance, which the simulator does not have. A host that a request adds to a self-deployed environment is therefore recorded as `CREATE_FAILED`, the official state of a host that could not be created. No VMware software ever runs.

This page records what the official model (botocore 1.45.8, API version 2023-07-27) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked. The pinned SDK of `scripts/requirements-test.txt` has an older model without `SELF_DEPLOYED`; use `test/e2e/requirements-newer-models.txt`.

## Operations

The JSON 1.0 service signs as `evs` with target prefix `AmazonElasticVMwareService`. An environment ARN is `arn:aws:evs:<region>:<account>:environment/<environmentId>`, and an environment ID is `env-` followed by 10 letters and digits.

| Operation | Status | Behaviour |
| --- | --- | --- |
| CreateEnvironment | Served | Validates and stores the request and answers `CREATING`. With `SELF_DEPLOYED` it creates the VLAN subnets in the same transaction, for which the caller also needs `ec2:CreateSubnet`, and every later read answers `CREATED` with `environmentStatus` `UNKNOWN`. |
| GetEnvironment, ListEnvironments | Served | Read the stored environments of the request's Region. |
| DeleteEnvironment | Served | Removes the environment and its VLAN subnets at once and answers it with `environmentState` `DELETED`. Route table associations of the VLAN subnets end with them. `ValidationException` while it has hosts, or while something else in the VPC, such as an endpoint, still uses a VLAN subnet. |
| ListEnvironmentVlans, ListEnvironmentHosts | Served | The VLANs and hosts of a self-deployed environment. `ValidationException` for an environment with a VCF version, because it is still initializing; `ResourceNotFoundException` for a missing one. |
| CreateEnvironmentHost | Served | Records a host of a self-deployed environment as `CREATE_FAILED`, without `ec2InstanceId`, `ipAddress` or `networkInterfaces`. `ValidationException` for an environment with a VCF version. The model declares no `ResourceNotFoundException` for this operation, so a missing environment is also `ValidationException`. |
| DeleteEnvironmentHost | Served | Removes the record of a host and answers it with `hostState` `DELETED`. |
| TagResource, UntagResource, ListTagsForResource | Served | Environment ARNs only. |
| AssociateEipToVlan, DisassociateEipFromVlan | HTTP 501 `UnknownOperationException` | Not served yet. In AWS they take Elastic IP addresses from a public IPv4 block of Amazon VPC IPAM, which the simulator does not have. |
| CreateEnvironmentConnector, UpdateEnvironmentConnector, DeleteEnvironmentConnector, ListEnvironmentConnectors, CreateEntitlement, DeleteEntitlement, ListVmEntitlements | HTTP 501 | Not served yet. In AWS they connect to vCenter, SDDC Manager or VCF Operations appliances and their virtual machines, which don't exist here. |
| GetVersions, GetDepotUrl, GetAccountSettings, PutAccountSettings | HTTP 501 | GetVersions must report a default ESX build that the documentation does not state, and GetDepotUrl a download address of AWS. The account settings, the number of licensed cores, are not served yet. |

An operation that the model does not have answers HTTP 400 `UnknownOperationException`. The [Common Errors](https://docs.aws.amazon.com/evs/latest/APIReference/CommonErrors.html) page gives `UnknownOperationException` HTTP 404; the simulator keeps its catalog-wide 501 for unserved operations and 400 for unknown names.

## VLAN subnets of a self-deployed environment

The VLAN subnets are ordinary subnets of [the simulator's EC2](ec2-native-subnet.md), so DescribeSubnets lists them, no other subnet of the VPC can take their CIDR blocks, and, as the [AWS guide](https://docs.aws.amazon.com/evs/latest/userguide/self-deployed-create-env.html) asks for next, AssociateRouteTable associates them with a route table.

- The VPC, the service access subnet and up to two security groups must exist in the Region, belong together and be managed by EC2 rather than by a CloudFormation stack. The VLAN subnets are in the Availability Zone of the service access subnet.
- A CIDR block must be inside the VPC and must not overlap another subnet of it. vMotion, vSan and vTep have the size of vmkManagement ([VLAN subnet reference](https://docs.aws.amazon.com/evs/latest/userguide/vlan-subnet-reference.html)). Otherwise the create is a `ValidationException` and leaves nothing.
- While the environment exists, DeleteSubnet refuses its VLAN subnets and the service access subnet, and DeleteSecurityGroup its security groups, with `DependencyViolation`. DeleteEnvironment removes the VLAN subnets with their route table associations and releases the others, so the order of the [AWS cleanup](https://docs.aws.amazon.com/evs/latest/userguide/cleanup.html) works: first the environment, then the route tables.
- A VPC has at most one self-deployed environment: "A VPC can't be used by more than one deployed Amazon EVS environment" ([network sizing](https://docs.aws.amazon.com/evs/latest/userguide/plan-network-sizing.html)). An environment that stays `CREATING` does not count, because nothing of it is deployed. The documented minimum size /22 of the VPC is not checked.
- `functionName` is the name of the member in `initialVlans`, and `vlanId` is 10, 20 up to 100 in that order. AWS says only that the VLAN IDs can differ for each environment; both are the simulator's choice.
- `isHcxPublic` true and `hcxNetworkAclId` are refused with `ValidationException`: a public HCX VLAN needs a public block of VPC IPAM as a secondary CIDR block of the VPC, and the simulator would not apply the network ACL.
- `licenseInfo`, `hosts`, `vcfHostnames`, `siteId` and `connectivityInfo` "cause a validation error" in this mode, as the guide says.
- The VLAN subnets do not get the tag `AmazonEVSManaged`. The [policy example of the user guide](https://docs.aws.amazon.com/evs/latest/userguide/security-iam-id-based-policy-examples.html) gives it the value `true` for Secrets Manager secrets, but for a subnet it only tests with the condition operator `Null` that the tag exists. The simulator's IAM [does not support that operator](iam-policy-conditions.md), so the example can't be used here as it is.

The default quota of 5 hosts counts none of these records, because no host was created. An environment keeps at most 20 of them (a simulator choice). A failed host keeps the environment from being deleted until DeleteEnvironmentHost removes it: "you can't delete an environment that still has hosts" ([cleanup of a self-deployed environment](https://docs.aws.amazon.com/evs/latest/userguide/self-deployed-cleanup.html)); the guide makes no exception for failed ones. `esxVersion` is checked for its length only: no operation returns it, and there is no host to install it on.

## IAM

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/evs/evs.json) (version v1.5 when read): one `evs:<Operation>` action per operation on the environment ARN, and CreateEnvironment and ListEnvironments on `*`. The reference lists `evs:TagResource` as a second authorized action of CreateEnvironment, so a create with tags also needs `evs:TagResource` on the new environment ARN; a create without tags does not. No operation lists `iam:PassRole` or another service's action. Condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) are not evaluated. Authorization comes before any lookup, so a denied caller does not learn whether an environment exists. `AccessDeniedException` is HTTP 403, as the [Common Errors](https://docs.aws.amazon.com/evs/latest/APIReference/CommonErrors.html) page states.

CreateEnvironment with `SELF_DEPLOYED` also needs `ec2:CreateSubnet` on `vpc/<vpcId>` and on `subnet/*`. The AWS sources disagree: the service authorization reference lists no `ec2` action, while the [policy example of the user guide](https://docs.aws.amazon.com/evs/latest/userguide/security-iam-id-based-policy-examples.html) for creating an environment gives the caller `ec2:CreateSubnet`, and the [policy of the service-linked role](https://docs.aws.amazon.com/aws-managed-policy/latest/reference/AmazonEVSServiceRolePolicy.html) has `ec2:DeleteSubnet` but not `ec2:CreateSubnet`. The simulator takes the narrower reading, its own choice, so that `evs:CreateEnvironment` alone never creates subnets; it answers `AccessDeniedException`. Deleting the environment needs no `ec2` permission. The simulator creates no service-linked role.

## Rules fixed from the official model and documentation

| Rule | Source |
| --- | --- |
| Required members of CreateEnvironment: vpcId, serviceAccessSubnetId, vcfVersion, termsAccepted and initialVlans; with a VCF version also licenseInfo, hosts, connectivityInfo, vcfHostnames and siteId. | model; [deployment modes](https://docs.aws.amazon.com/evs/latest/userguide/deployment-mode-differences.html) and [CreateEnvironment](https://docs.aws.amazon.com/evs/latest/APIReference/API_CreateEnvironment.html) |
| With a VCF version, instanceType `i4i.metal`, `i7i.metal-24xl` or `i7i.metal-48xl`, and exactly 4 hosts, 1 licence and 2 route server peers. Diskless instance types such as `r7i.metal-24xl` are only for self-deployed environments. | model; [deployment modes](https://docs.aws.amazon.com/evs/latest/userguide/deployment-mode-differences.html) |
| 0 to 2 service access security groups; tags 1 to 200 per request; the ID and name patterns. | model |
| Each initial VLAN CIDR is an IPv4 block from /24 to /28, and the ten blocks do not overlap (compared as masked networks). | model documentation of `initialVlans` and `Cidr` |
| `isHcxPublic` true requires `hcxNetworkAclId` and a /28 `hcx` block. `hcxNetworkAclId` without `isHcxPublic` is accepted. | [InitialVlans](https://docs.aws.amazon.com/evs/latest/APIReference/API_InitialVlans.html) |
| `dedicatedHostId` and `placementGroupId` are not used together, on CreateEnvironment and CreateEnvironmentHost. | CreateEnvironment and CreateEnvironmentHost documentation |
| environmentName starts with an alphanumeric character and is unique in the Region and account. | model documentation of `environmentName` |
| The nine VCF appliance hostnames are unique ("Each hostname must be unique"); the simulator compares them without case, as DNS names. | model documentation of `VcfHostnames`, [VcfHostnames](https://docs.aws.amazon.com/evs/latest/APIReference/API_VcfHostnames.html) |
| Host DNS hostnames are unique across environments and within VCF: the simulator refuses a name repeated in one request or used by another environment of the Region, compared without case as DNS names are. | [HostInfoForCreate](https://docs.aws.amazon.com/evs/latest/APIReference/API_HostInfoForCreate.html) |
| At most 3 environments per account and Region, the default "Environment count per AWS account" quota. The quota is adjustable in AWS; the simulator keeps the default. CreateEnvironment models only `ValidationException`, so that is the refusal. | [Amazon EVS endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/evs.html) |
| At most 200 tags per environment, refused with `ServiceQuotaExceededException`: the TagResource reference marks `TooManyTagsException` ("more than 200 tags") deprecated in favour of `ServiceQuotaExceededException`. | [TagResource](https://docs.aws.amazon.com/evs/latest/APIReference/API_TagResource.html) |
| A list operation on an environment that is still initializing answers `ValidationException`. | ValidationException in every operation's API reference |
| `maxResults` 1 to 100. A pagination token expires after 24 hours; an expired token is the HTTP 400 `InvalidToken` error. | model documentation of `nextToken` |
| `clientToken` "is not used in Amazon EVS currently" and has no effect. | model documentation |
| `ResourceNotFoundException`, `ValidationException` and `ServiceQuotaExceededException` are HTTP 400. | API reference "Errors" sections |
| `ValidationException` requires `message` and `reason`; `ResourceNotFoundException` requires `message`, `resourceId` and `resourceType`. | model |
| Tag keys beginning with `aws:` are refused with `ValidationException`. The model pattern does not exclude them; the AWS tagging guide says tags that begin with `aws:` are reserved for AWS use and cannot be edited or deleted. The simulator also refuses other letter cases (`AWS:`), its own choice. | ["Best practices and strategies"](https://docs.aws.amazon.com/tag-editor/latest/userguide/best-practices-and-strats.html), section "Tag naming limits and requirements"; the EVS pages read here do not state it |

## What the simulator decides for itself

- An environment with a VCF version stays `CREATING` whatever time passes and across restarts, and so does every environment that an earlier version of the simulator stored. `stateDetails` says that nothing is deployed, and `environmentStatus` is not reported.
- A self-deployed environment is `CREATED` at the first read; in AWS its creation takes about 25 to 30 minutes. Its `environmentStatus` is `UNKNOWN`, the documented status of an environment without a connector.
- `checks` and `credentials` are never reported: no check runs and no Secrets Manager secret is created.
- DeleteEnvironment removes the row in the same request instead of passing through `DELETING`, and keeps nothing, so a later GetEnvironment is `ResourceNotFoundException` and a `DELETED` state filter matches nothing. The same holds for hosts. Deletion frees the name and host names.
- ListEnvironments returns environments in creation order, 100 per page when `maxResults` is omitted. An empty `state` list filters nothing. ListEnvironmentHosts and ListEnvironmentVlans page in the same way, and an item that is deleted between two pages moves no other. A token is bound to the operation, Region, caller, environment and `state` filter; a token that is altered, belongs to another request or is older than 24 hours on the engine clock answers `InvalidToken`, which the model defines no shape for, so it carries only a message.
- Error members: `reason` is `fieldValidationFailed` for refused input, including refusals of the shared input decoder and an `environmentName` or host name that another environment of the Region already uses (the simulator counts uniqueness as an input rule; the API reference does not say which `reason` AWS gives for it), and `other` for state and quota refusals (an environment that is still initializing or not deployed, and the environment quota); `fieldList` is never sent. `resourceId` is the environment ID, or the ARN as given for the tag operations, and `resourceType` is `environment`, or `host` with the host name for a missing host; AWS does not document the values of `resourceType`.
- Tag operations compare the Region and account of the ARN with the request. An ARN of another Region or account is authorized as given and then answers `ResourceNotFoundException`, even when its environment ID matches an environment of the request's Region.
- The hosts and VLANs of a request with a VCF version are stored with the environment, but no operation returns them: AWS returns them only through the host and VLAN lists, which are refused while the environment initializes.

## Not verified or not checked

- termsAccepted `false` is stored as sent; whether AWS refuses it is not documented. Licence key reuse is not refused: AWS reports it through the `KEY_REUSE` check of a deployed environment. Whether a host name may equal a VCF appliance hostname is not documented and not checked. An empty host name (the model pattern `([a-zA-Z0-9\-]*)` admits it) and a VLAN CIDR with host bits set (for example `10.6.7.5/24`; overlap is computed on the masked network) are accepted; what AWS answers for them is unverified.
- With a VCF version, the VPC, subnet, security groups, route server peers and network ACL are checked for shape only, because the environment never uses them. The KMS key, key pairs, placement groups and Dedicated Hosts are checked for shape only in both modes. The rule that a VPC serves one environment is not applied to them. When no security group is given, AWS uses the default one of the VPC; the simulator reports none.
- VCF 5.2.1 is restricted in AWS, and access is requested through AWS Support; the simulator accepts it.
- The AWS error messages are not documented; the simulator's messages are its own.
- No end-of-support or deprecation notice for Amazon EVS appears in the pages read for this page (the API reference pages linked here, Common Errors, and the endpoints and quotas pages); a separate deprecation page was not found or read.

## Console and checks

Open **AWS service catalog** and select **Amazon Elastic VMware Service**. The panel lists the Region's environments (following every `nextToken`), shows the selected environment with its status, its hosts with the reason why each failed, and its VLAN subnets, shows the documented host-list refusal for an environment that is still initializing (a `ValidationException` with `reason` `other`; any other host-list failure, such as a malformed environment ID, is shown as an error), and deletes a host or an environment through the same HTTP API as the SDK. Environments are created with an SDK or the API reference, because a request needs at least ten CIDR blocks.

Evidence: `go test ./internal/aws/catalog ./internal/aws -run TestEVS`, `node --test tools/console/test/evs-environments.test.mjs`, the fixture `test/e2e/catalog_fixtures/evs.json`, and the finite models `formal/EVSEnvironments.tla` and `formal/EVSSelfDeployed.tla` with their mutants, which are not a proof of the implementation. `test/e2e/evs_environment.py` drives both modes with boto3 against the built binary: the quota, pagination, the EC2 view of the VLAN subnets, a participant without access, a second team and a restart. The script and the fixture need the newer SDK, which a step of its own installs in the manual full CI run ([CI](ci.md)).
