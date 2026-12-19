# Amazon Elastic VMware Service (EVS)

The simulator stores Amazon EVS environment requests as configuration metadata in the team's SQLite database. It does not deploy anything. In AWS, CreateEnvironment validates DNS records, provisions VLAN subnets and bare-metal ESX hosts and deploys VMware Cloud Foundation (VCF) over several hours. None of that can be done locally, so every environment stays `CREATING`, and the host and VLAN operations answer what AWS documents for an environment that is still initializing. This page records what the pinned official model (botocore 1.41.6, API version 2023-07-27) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked.

Issue #230 asks for "environments, hosts and network associations". Hosts and VLANs, with their Elastic IP associations, exist in AWS only after VCF is deployed, so they cannot exist here without inventing them. The issue therefore stays open: the pull request says "Part of #230".

## Operations

The JSON 1.0 service signs as `evs` with target prefix `AmazonElasticVMwareService`. An environment ARN is `arn:aws:evs:<region>:<account>:environment/<environmentId>`, and an environment ID is `env-` followed by 10 letters and digits.

| Operation | Status | Behaviour |
| --- | --- | --- |
| CreateEnvironment | Served | Validates and stores the request; the environment is `CREATING`. |
| GetEnvironment, ListEnvironments | Served | Read the stored environments of the request's Region. |
| DeleteEnvironment | Served | Removes the environment at once and answers it with `environmentState` `DELETED`. |
| TagResource, UntagResource, ListTagsForResource | Served | Environment ARNs only. |
| ListEnvironmentHosts, ListEnvironmentVlans | Bound | `ValidationException` for an existing environment, because it is still initializing; `ResourceNotFoundException` for a missing one. |
| CreateEnvironmentHost | Bound | `ValidationException`: a host can only be added after the environment is deployed. The model declares no `ResourceNotFoundException` for this operation, so a missing environment is also `ValidationException`. |
| DeleteEnvironmentHost, AssociateEipToVlan, DisassociateEipFromVlan | HTTP 501 `UnknownOperationException` | They act on hosts and VLANs that are never provisioned. |

Operations listed in the current service authorization reference but absent from the pinned model (for example GetVersions and the connector and entitlement operations) answer HTTP 400 `UnknownOperationException`, like every operation the model does not have. The [Common Errors](https://docs.aws.amazon.com/evs/latest/APIReference/CommonErrors.html) page gives `UnknownOperationException` HTTP 404; the simulator keeps its catalog-wide 501 for bound-but-unserved operations and 400 for unknown names.

## IAM

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/evs/evs.json) (version v1.5 when read): one `evs:<Operation>` action per operation on the environment ARN, and CreateEnvironment and ListEnvironments on `*`. The reference lists `evs:TagResource` as a second authorized action of CreateEnvironment, so a create with tags also needs `evs:TagResource` on the new environment ARN; a create without tags does not. No operation lists `iam:PassRole` or another service's action. Authorization comes before any lookup, so a denied caller does not learn whether an environment exists. `AccessDeniedException` is HTTP 403, as the [Common Errors](https://docs.aws.amazon.com/evs/latest/APIReference/CommonErrors.html) page states.

## Rules fixed from the official model and documentation

| Rule | Source |
| --- | --- |
| Required members of CreateEnvironment: vpcId, serviceAccessSubnetId, vcfVersion, termsAccepted, licenseInfo, initialVlans, hosts, connectivityInfo, vcfHostnames, siteId. | pinned model |
| vcfVersion `VCF-5.2.1` only; instanceType `i4i.metal` only; exactly 4 hosts, 1 licence and 2 route server peers; 0 to 2 service access security groups; tags 1 to 200 per request; the ID and name patterns. | pinned model |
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
| `ValidationException` requires `message` and `reason`; `ResourceNotFoundException` requires `message`, `resourceId` and `resourceType`. | pinned model |
| Tag keys beginning with `aws:` are refused with `ValidationException`. The model pattern does not exclude them; the AWS tagging guide says tags that begin with `aws:` are reserved for AWS use and cannot be edited or deleted. The simulator also refuses other letter cases (`AWS:`), its own choice. | ["Best practices and strategies"](https://docs.aws.amazon.com/tag-editor/latest/userguide/best-practices-and-strats.html), section "Tag naming limits and requirements"; the EVS pages read here do not state it |

## What the simulator decides for itself

- Environments stay `CREATING` whatever time passes and across restarts. `stateDetails` says that nothing is deployed. `environmentStatus`, `checks` and `credentials` are never reported: no check runs and no Secrets Manager secret is created.
- DeleteEnvironment removes the row in the same request instead of passing through `DELETING`, and keeps nothing, so a later GetEnvironment is `ResourceNotFoundException` and a `DELETED` state filter matches nothing. Deletion frees the name and host names.
- ListEnvironments returns environments in creation order, 100 per page when `maxResults` is omitted. An empty `state` list filters nothing. A token is bound to the operation, Region, caller and `state` filter; a token that is altered, belongs to another request or is older than 24 hours on the engine clock answers `InvalidToken`, which the model defines no shape for, so it carries only a message.
- Error members: `reason` is `fieldValidationFailed` for refused input, including refusals of the shared input decoder and an `environmentName` or host name that another environment of the Region already uses (the simulator counts uniqueness as an input rule; the API reference does not say which `reason` AWS gives for it), and `other` for state and quota refusals (an environment that is still initializing or not deployed, and the environment quota); `fieldList` is never sent. `resourceId` is the environment ID, or the ARN as given for the tag operations, and `resourceType` is `environment`; AWS does not document the values of `resourceType`.
- Tag operations compare the Region and account of the ARN with the request. An ARN of another Region or account is authorized as given and then answers `ResourceNotFoundException`, even when its environment ID matches an environment of the request's Region.
- Hosts and VLANs from the request are stored with the environment, but no operation returns them: AWS returns them only through the host and VLAN lists, which are refused while the environment initializes.

## Not verified or not checked

- The current API reference has moved on from the pinned model: it lists `VCF-5.2.2` and `SELF_DEPLOYED`, the instance types `i7i.metal-24xl`, `i7i.metal-48xl`, `r7i.metal-24xl` and `r7i.metal-48xl`, and makes licenceInfo, hosts, vcfHostnames, siteId and connectivityInfo optional. The simulator follows the pinned model and refuses these.
- termsAccepted `false` is stored as sent; whether AWS refuses it is not documented. Licence key reuse is not refused: AWS reports it through the `KEY_REUSE` check of a deployed environment. Whether a host name may equal a VCF appliance hostname is not documented and not checked. An empty host name (the model pattern `([a-zA-Z0-9\-]*)` admits it) and a VLAN CIDR with host bits set (for example `10.6.7.5/24`; overlap is computed on the masked network) are accepted; what AWS answers for them is unverified.
- The VPC, subnet, security groups, KMS key, key pairs, placement groups, Dedicated Hosts, route server peers and network ACL are checked for shape only, not against the native EC2, KMS or VPC state. The rules that a VPC serves one deployed environment, that VLAN blocks must not overlap other subnets of the VPC, and that a public HCX block comes from an IPAM pool are therefore not checked.
- The host quota (5 per environment, documented) is never reached, because no host can be added.
- The AWS error messages are not documented; the simulator's messages are its own.
- No end-of-support or deprecation notice for Amazon EVS or VCF 5.2.1 appears in the pages read for this page (the API reference pages linked here, Common Errors, and the endpoints and quotas pages); a separate deprecation page was not found or read.

## Console and checks

Open **AWS service catalog** and select **Amazon Elastic VMware Service**. The panel lists the Region's environments (following every `nextToken`), shows the selected environment, shows the documented host-list refusal for an environment that is still initializing (a `ValidationException` with `reason` `other`; any other host-list failure, such as a malformed environment ID, is shown as an error), and deletes an environment through the same HTTP API as the SDK. Environments are created with an SDK or the API reference, because a request needs four hosts, ten CIDR blocks, licence keys and nine hostnames.

Evidence: `go test ./internal/aws/catalog -run TestEVS`, `node --test tools/console/test/evs-environments.test.mjs`, the fixture `test/e2e/catalog_fixtures/evs.json` (run by `test/e2e/aws_catalog_fixtures.py evs` in CI), and the finite model `formal/EVSEnvironments.tla` with thirteen mutants, which is not a proof of the implementation. `test/e2e/evs_environment.py` drives the SDK workflow, the quota, pagination, a participant without access, a second team and a restart against the built binary; no CI step runs it, so it is run by hand.
