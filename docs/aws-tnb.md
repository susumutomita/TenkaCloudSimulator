# AWS Telco Network Builder packages and network instances

Issue #212 asked for network packages, network instances and operations: onboard a local package and track deployment and termination state. This page records what is implemented. Packages are onboarded from a CSAR archive and network instances are kept as records. Instantiation, update and termination are not implemented, because they deploy Amazon EKS clusters, VPCs and Helm charts that the simulator does not run. The pull request therefore says "Part of #212".

The API follows the pinned botocore 1.41.6 `tnb` model (REST-JSON, ETSI SOL paths). Each team runs its own process, SQLite database and token authority. Package archives and descriptors are kept in the table `aws_tnb_package_content` beside the package records.

## Operations

| Area | Implemented | Refused with HTTP 501 `UnknownOperationException` |
| --- | --- | --- |
| Function packages | Create, Get, List, Update (operational state), Delete, PutSolFunctionPackageContent, ValidateSolFunctionPackageContent, GetSolFunctionPackageContent, GetSolFunctionPackageDescriptor | none |
| Network packages | Create, Get, List, Update (operational state), Delete, PutSolNetworkPackageContent, ValidateSolNetworkPackageContent, GetSolNetworkPackageContent, GetSolNetworkPackageDescriptor | none |
| Network instances | CreateSolNetworkInstance, GetSolNetworkInstance, ListSolNetworkInstances, DeleteSolNetworkInstance | InstantiateSolNetworkInstance, UpdateSolNetworkInstance, TerminateSolNetworkInstance |
| Operations and function instances | none | GetSolNetworkOperation, ListSolNetworkOperations, CancelSolNetworkOperation, GetSolFunctionInstance, ListSolFunctionInstances |
| Tags | TagResource, UntagResource, ListTagsForResource | none |

## Official sources and the rules taken from them

| Rule | Source |
| --- | --- |
| Quotas per supported Region: 200 function packages, 40 network packages, 800 network service instances. Exceeding one returns `ServiceQuotaExceededException` (HTTP 402) | [Service quotas for AWS TNB](https://docs.aws.amazon.com/tnb/latest/ug/quotas.html), botocore error shapes |
| A VNFD and an NSD use `tosca_definitions_version: tnb_simple_yaml_1_0`; a VNFD holds an `AWS.VNF` node (descriptor_id, descriptor_version, descriptor_name, provider, `requirements.helm`) and `AWS.Artifacts.Helm` nodes whose `implementation` names the chart directory | [VNFD template](https://docs.aws.amazon.com/tnb/latest/ug/vnfd-template.html), [AWS.VNF](https://docs.aws.amazon.com/tnb/latest/ug/node-vnf.html), [AWS.Artifacts.Helm](https://docs.aws.amazon.com/tnb/latest/ug/node-helm.html) |
| An NSD holds an `AWS.NS` node, lists the VNFDs it deploys under `vnfds` (descriptor_id and namespace), and uses only the node types the template page lists | [Network service descriptor template](https://docs.aws.amazon.com/tnb/latest/ug/nsd-template.html), [AWS.NS](https://docs.aws.amazon.com/tnb/latest/ug/node-ns.html) |
| A network package is created after its function packages | [Create a network package](https://docs.aws.amazon.com/tnb/latest/ug/create-network-package.html) |
| A package must be disabled to be deleted | botocore documentation of DeleteSolFunctionPackage and DeleteSolNetworkPackage |
| A network instance must be stopped or terminated to be deleted | botocore documentation of DeleteSolNetworkInstance; [Terminate and delete a network instance](https://docs.aws.amazon.com/tnb/latest/ug/terminate-network-instance.html) |
| IAM actions are `tnb:<Operation>`; resources are `function-package/<id>`, `network-package/<id>` and `network-instance/<id>`. CreateSolNetworkInstance is authorized on the new instance and on its network package | [Service reference tnb.json v1.5](https://servicereference.us-east-1.amazonaws.com/v1/tnb/tnb.json) |

## Simulator decisions the documentation leaves open

These were not verified against AWS and are the simulator's reading.

- The descriptor is the `Entry-Definitions` file named in `TOSCA-Metadata/TOSCA.meta`, or else the only `.yaml` or `.yml` file of the archive. The exact CSAR layout rule of the service was not found.
- `vnfProductName` is the VNFD `descriptor_name`; `topology_template.inputs` defaults become the package `overrides`.
- A VNFD `descriptor_id` is carried by one function package per Region, so every NSD reference resolves to one function package. Every `vnfds` entry must name an onboarded function package of the Region.
- Only an ONBOARDED package can be ENABLED. A network instance needs an ONBOARDED and ENABLED network package.
- A function package is IN_USE while an onboarded network package names its VNFD; a network package is IN_USE while a network instance refers to it. DeleteSol*Package also needs NOT_IN_USE, in addition to the documented DISABLED rule.
- Network instances stay NOT_INSTANTIATED and can be deleted, following the ETSI SOL005 rule that a non-instantiated instance is deleted.
- A refused upload changes nothing; no ERROR onboarding state is recorded. Onboarded content cannot be replaced.
- An archive is at most the 256 KiB catalog request bound, holds at most 1000 entries and no absolute or parent paths, and its descriptor is at most 64 KiB of UTF-8 text in one YAML mapping.
- Lists return at most 100 items per page by default. Regions are labels on one local store.
- Tag keys starting with `aws:` and control characters in tags, `nsName` and `nsDescription` are refused with `ValidationException`.

## Limits and what is not done

- Nothing is deployed: no EKS cluster, VPC, subnet, Helm release, hook or SSM parameter is created, and the descriptor properties that would configure them are stored but not checked.
- Network operations are never recorded, so `lcmOpInfo` stays absent and the operation APIs answer 501.
- Function instances do not exist.
- The TLA+ model `formal/TNBPackageOnboarding.tla` checks the onboarding, usage, enablement, quota and deletion rules in a bounded single-request abstraction; it is not a proof of the Go code.

## Console and SDK

Open **AWS service catalog** and select **AWS Telco Network Builder**. The **Telco Network Builder packages** panel lists function packages, network packages and network instances with every page, creates packages, validates or uploads a `.zip` file, enables and disables packages, shows the VNFD or NSD text, creates a network instance from an onboarded and enabled network package and deletes a network instance. The generic catalog views and the API reference use the same API and state as boto3.

`test/e2e/catalog_fixtures/tnb.json` exercises every bound operation through boto3 with archives built at run time by `test/e2e/tnb_packages.py`. `test/e2e/tnb_packages_console.py` drives the console and boto3 across a restart; it is run by hand against `dist/tenkacloud-simulator`.
