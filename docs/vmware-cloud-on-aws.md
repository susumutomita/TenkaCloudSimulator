# VMware Cloud on AWS

The optional provider `vmware-cloud` serves a part of the VMware Cloud on AWS API as saved configuration: the organization, its connected AWS account and compatible subnets, SDDCs with their clusters and hosts, and tasks. **No ESXi host, vCenter Server or NSX runs here.** An SDDC is therefore `FAILED` and never `READY`, it has no vCenter or NSX address, and the task that would provision it ends as `FAILED` with this reason. Amazon Elastic VMware Service (`evs`) is a different product.

## Start

```bash
tenkacloud-simulator --vmware-cloud-owner participant
```

The flag names the exercise identity that owns the organization. Without it the provider does not exist. The flag needs authentication, so it cannot be combined with `--unsafe-no-auth`. Each team has its own process, state file and organization. The state survives a restart.

## Connect the official client

The [official Go client](https://github.com/vmware/vsphere-automation-sdk-go) and [terraform-provider-vmc](https://github.com/vmware/terraform-provider-vmc) take an address for the service and one for the token service. Both are the same here:

```text
http://127.0.0.1:4566/_simulator/providers/vmware-cloud
```

The client sends an API token to `/csp/gateway/am/api/auth/api-tokens/authorize` as the form field `refresh_token`. **Send an access token of this simulator there, never a token of VMware.** The answer is an access token that the client sends as `csp-auth-token`. It has the same identity, opens only the paths of this provider, and ends after 30 minutes or with the token it came from. At most 20 from one token are in use: the next one ends the oldest. All identities together have at most 1,000. Without `--vmware-cloud-owner` there is no token service. The exchange with a client ID and secret is not served.

`X-Simulator-Token` works too, for the console and the API reference. Another identity gets an empty list of organizations and `403` for everything else. The roles of the VMware Cloud services are not modeled.

Terraform waits for the task to finish. By its source, `vmc_sddc` therefore ends with the reason of the failed task, and the SDDC stays in the simulator. Terraform itself was not run.

## Operations

The names are those of the Go client.

| Operations | What happens |
|---|---|
| `Orgs.List`, `Orgs.Get` | One organization with a random ID. |
| `ConnectedAccounts.Get` | One account, `000000000000`, which is the AWS account of this simulator. It is `ACTIVE` from the start. |
| `CompatibleSubnets.Get` | The subnets that were made with the EC2 API in the Region. Subnets of a CloudFormation stack are left out. A subnet is compatible with a CIDR block of `/26` or larger; the others have a note. |
| `SddcConnections.Get` | The subnets that the SDDCs name. Nothing is created in the VPC, so each one is `BROKEN`. |
| `Sddcs.Create` | Saves the configuration. The task is `FAILED`. With `validateOnly=true` nothing is saved and the task is `FINISHED`. |
| `Sddcs.List`, `Get`, `Patch`, `Delete` | A new name and a deletion really happen. A deleted SDDC is `DELETED` and is listed with `includeDeleted=true`. |
| `Clusters.Create`, `Clusters.Delete`, `Primarycluster.Get` | A new cluster is `FAILED` like its SDDC. The primary cluster goes only with the SDDC. |
| `Esxs.Create` | The actions `add` and `remove` change the number of hosts. A host is a record with an ID, a type and an Availability Zone. |
| `Tasks.List`, `Get`, `Update` | Every task has ended when it is made, so `cancel` is refused. |

The other operations of the client answer `501` with the error of the service. Those for DNS, credentials, connectivity tests, conversion, licences and cluster settings need a running vCenter Server, NSX or host. Those for billing, subscriptions, reservations, templates and the link template need VMware's own systems. Direct Connect, SDDC groups, NSX and vSphere have APIs of their own, and none of them is served.

## Checks

* **Hosts.** A cluster has 2 to 16 hosts. One host needs the type `1NODE`, which has one cluster and cannot grow. A `MultiAZ` cluster has the same number of hosts in both Availability Zones.
* **Management network.** `vpc_cidr` is a private network of the size `/16`, `/20` or `/23` (up to 4091, 251 and 27 hosts), outside `10.0.0.0/15` and `172.31.0.0/16`. It overlaps neither `vxlan_subnet` nor the VPC of the connected subnet. The default is `10.2.0.0/16`.
* **Account link.** A `SingleAZ` SDDC names one compatible subnet, a `MultiAZ` SDDC two of one VPC in different Availability Zones. Only `1NODE` can leave it out, with `delay_account_link`.
* **Body.** An unknown or repeated member is refused with `400`. An empty text and `null` mean that a member is not there. `storage_capacity`, `sddc_template_id`, `existing_vpc_id`, `outpost_id`, `billing_account_id` and `sddc_id` are refused with `501` when they have a value.

Free capacity, the Regions and Availability Zones that VMware offers, and which host types and core counts fit together are not checked.

## Limits and choices of the simulator

* 10 SDDCs that are not deleted, 20 clusters per SDDC, 16 hosts per cluster. The newest 10 deleted SDDCs and the newest 500 tasks are kept. A body has at most 64 KiB.
* The service changes clusters and hosts only of an SDDC that is `READY`. No SDDC is `READY` here, so a `FAILED` one takes these changes.
* The model does not list the values of `error_code` and `task_type`; those here are the simulator's.
* The size of a compatible subnet is that of the [VMware documentation](https://docs.vmware.com/en/VMware-Cloud-on-AWS/services/com.vmware.vmc-aws-operations/GUID-BC0EC6C5-9283-4679-91F8-87AADFB9E116.html). An older VMware blog says `/27`.

The console has the page **VMware Cloud on AWS**, and the [API reference](/_simulator/docs/vmware-cloud.html) sends requests. Both are made from the same description as the checks.

## Availability of the product

Checked on 2026-12-26. The service has not ended. AWS and its partners have not resold it since 2024-04-30; [Broadcom sells it](https://www.broadcom.com/company/news/articles/cloud/vmware-cloud-on-aws-here-today-here-tomorrow). terraform-provider-vmc 1.15.11 is from 2026-11-10. VMware [plans the end of the host type `i3.metal`](https://blogs.vmware.com/cloud/?p=16005) for 2026-12-31; the simulator still takes the name.

## Sources and licence

The paths, members, enumerations and error body follow the Go client, module `services/vmc` v0.14.0, and terraform-provider-vmc v1.15.11 (MPL-2.0). The limits of clusters are those of [Cluster types and sizes](https://www.vmware.com/docs/feature-brief-cluster-types-and-sizes). The files of the Go client say `SPDX-License-Identifier: BSD-2-Clause`. No code and no model file of either is in this repository or in the binary; the field descriptions are written for the simulator.

## Verification

`go test ./internal/vmwarecloud` covers the decisions and `go test ./internal/server -run TestVMwareCloud` the token exchange. The end-to-end script drives the built binary with the official Go client at the versions above, for two teams, with a restart, a denied token and the console:

```bash
make build
(cd test/sdk/vmware-cloud && go build -mod=readonly -o "$HOME/.local/state/tenka-test/vmc-client" .)
python3 test/e2e/vmware_cloud.py --client "$HOME/.local/state/tenka-test/vmc-client"
```

No request went to VMware, Broadcom or AWS.
