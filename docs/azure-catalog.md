# Azure Resource Manager catalog

The Azure Resource Manager (ARM) catalog serves bounded configuration metadata
for Azure resource providers through the official ARM REST paths. Contracts come
from documentation-free subsets of the stable swagger files at commit
`8254fa29b6360b48084554122a7c49f6c4237d84` of
[github.com/Azure/azure-rest-api-specs](https://github.com/Azure/azure-rest-api-specs)
(MIT). For each provider the api-version is the default of the pinned
`azure-mgmt-*` package in `scripts/requirements-test.txt`. The extraction tool is
`tools/azuremodels/extract.py`; the reviewed operations are
`internal/azure/arm/selection.json`. The original license ships as
[`third_party/AZURE-REST-API-SPECS-NOTICES.txt`](../third_party/AZURE-REST-API-SPECS-NOTICES.txt)
and is served at `/_simulator/licenses/AZURE-REST-API-SPECS-NOTICES.txt`.

Every listed operation is implemented against provider-owned SQLite state. Every
other official operation of the same api-version returns HTTP 501
`NotImplemented`. Request members outside the official definition are refused
with `InvalidRequestContent`. The catalog itself has no workload, network, secret,
Entra ID token or real Azure call. Storage accounts are those of the local Blob and
Queue services. The [key-values of App Configuration stores](azure-app-configuration.md)
and the [secrets and keys of key vaults](azure-key-vault.md) are separate APIs over the
resources of this catalog. Issue #316 indexes the
product plans; this catalog is the P0 engine and its first products, not
the completion of #316.

## Rust implementation

The native Rust CLI uses the `azure-arm` feature for the configuration-only
ARM catalog. The product table below describes the Go reference. With both
`azure-blob` and `azure-queue` enabled, Rust supports the Storage accounts row
below. ARM stores account and default service settings. Containers and queues
use the local services' own records. Deleting a managed account also removes
its local containers and queues. The configured account stays outside ARM.
Storage account operations return HTTP 501 without both services.
The Rust capability document, not this table, determines the supported set.
No real Azure call, workload, network forwarding, secret access or external
identity is introduced.

## Products

| Product | Namespace and api-version | Bound operations | Bounds |
| --- | --- | --- | --- |
| Resource groups | `Microsoft.Resources` 2025-04-01 | `ResourceGroups_{CreateOrUpdate,Get,CheckExistence,Update,Delete,List}` | One synthetic subscription. Deleting a group synchronously deletes its catalog resources unless a resource outside it still references one. `forceDeletionTypes`, `$filter`, export, move and the generic `Resources_*` operations are refused or 501 |
| Template deployments | `Microsoft.Resources` 2026-06-01 (deployments) | `Deployments_{CreateOrUpdate,Validate,WhatIf,Get,CheckExistence,ListByResourceGroup,Delete,ExportTemplate,CalculateTemplateHash}`, `DeploymentOperations_{List,Get}` | Resource group scope and incremental mode only. A template deploys only the types of this table, each at its listed api-version. See [ARM template deployments](#arm-template-deployments) |
| Key Vault | `Microsoft.KeyVault` 2026-05-15 | `Vaults_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,ListBySubscription}` | The secrets and keys of a vault are in the [data plane](azure-key-vault.md); nothing listens at the `vaultUri` of the resource. `tenantId` and access-policy tenants must be the simulator tenant. `createMode` `recover` is refused; deleting a vault is immediate and permanent, with its secrets and keys. `enableSoftDelete`, `enablePurgeProtection` and `softDeleteRetentionInDays` cannot be taken back or changed after creation |
| Virtual Network | `Microsoft.Network` 2026-03-01 | `VirtualNetworks_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `Subnets_{CreateOrUpdate,Get,Delete,List}`, `NetworkSecurityGroups_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `PublicIPAddresses_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}` | Address metadata only: nothing is routed or filtered and no public address is allocated (`ipAddress` stays absent). Valid non-overlapping CIDRs; subnets inside the address space and not overlapping. Subnets are child resources and are not embedded in the virtual network; security rules are inline with unique names and priorities. A group or NAT gateway referenced by a subnet cannot be deleted, nor can a subnet or public IP address that another resource uses. A public IP address serves one resource. The prefixes of a subnet cannot change while it is in use. Peering, route tables and `$expand` are refused or 501 |
| Load Balancer | `Microsoft.Network` 2026-03-01 | `LoadBalancers_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `LoadBalancerBackendAddressPools_{CreateOrUpdate,Get,Delete,List}`, `InboundNatRules_{CreateOrUpdate,Get,Delete,List}`, `LoadBalancerFrontendIPConfigurations_{Get,List}`, `LoadBalancerLoadBalancingRules_{Get,List}`, `LoadBalancerProbes_{Get,List}`, `LoadBalancerOutboundRules_{Get,List}` | Records only: no connection is accepted, forwarded or probed. Standard SKU, Regional tier, with either public or internal frontends. References between frontends, pools, probes and rules must resolve inside the load balancer; two rules cannot use the same frontend port. Backend addresses must be in one virtual network. A static private address must be free for assignment in its subnet range; a dynamic one stays absent. At most 50 elements of each kind. The Basic SKU, gateway and cross-region load balancers, NAT pools, public IP prefixes and the state of health are refused or 501 |
| NAT Gateway | `Microsoft.Network` 2026-03-01 | `NatGateways_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}` | Records only: no address is translated. Standard SKU, at most 16 public IPv4 addresses, idle timeout of 4–120 minutes, subnets of one virtual network and never `GatewaySubnet`. `StandardV2` and public IP prefixes are refused |
| Application Gateway | `Microsoft.Network` 2026-03-01 | `ApplicationGateways_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `WebApplicationFirewallPolicies_{CreateOrUpdate,Get,Delete,List,ListAll}` | Records only: no request is served, forwarded or inspected, and `operationalState` stays absent. SKUs `Standard_v2` and `WAF_v2`. Checked: references between listeners, rules, path maps, pools, settings, probes and redirections, priorities, host names, paths, and the subnet, which is only for application gateways. HTTPS listeners name a Key Vault secret that nothing reads; certificate data and passwords are refused. WAF custom rules are checked but not evaluated; managed rule sets are stored as written. TCP and TLS proxy, advanced routing, private link, start, stop and backend health are refused or 501 |
| Azure Firewall and Firewall Manager | `Microsoft.Network` 2026-03-01 | `AzureFirewalls_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `FirewallPolicies_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `FirewallPolicyRuleCollectionGroups_{CreateOrUpdate,Get,Delete,List}`, `IpGroups_{CreateOrUpdate,Get,UpdateGroups,Delete,ListByResourceGroup,List}` | Records only: no packet is filtered. The firewall is in `AzureFirewallSubnet` (at least /26) of a virtual network in its resource group; the Basic tier also needs `managementIpConfiguration`. Rules are in policies: rule types, addresses, ports, priorities, tiers, IP groups and the chain of base policies are checked. Virtual WAN hubs, rules in the firewall itself, intrusion detection, TLS inspection, the explicit proxy, drafts and packet capture are refused or 501 |
| DDoS Protection | `Microsoft.Network` 2026-03-01 | `DdosProtectionPlans_{CreateOrUpdate,Get,UpdateTags,Delete,ListByResourceGroup,List}` | Records only: no attack is measured or mitigated. A plan lists the virtual networks and public IP addresses that name it, and cannot be deleted while one does |
| Private Link | `Microsoft.Network` 2026-03-01 | `PrivateEndpoints_{CreateOrUpdate,Get,Delete,List,ListBySubscription}`, `PrivateDnsZoneGroups_{CreateOrUpdate,Get,Delete,List}`, `PrivateLinkServices_{CreateOrUpdate,Get,Delete,List,ListBySubscription,ListPrivateEndpointConnections,GetPrivateEndpointConnection,UpdatePrivateEndpointConnection,DeletePrivateEndpointConnection}` | Records with a real approval state: no private address or network interface is allocated, and nothing is reachable through an endpoint. An endpoint has one connection, to a private link service or to a sub-resource (`groupIds`) of a key vault, container registry, configuration store, Cosmos DB, Event Hubs or Service Bus namespace or storage account whose SKU supports it. A manual connection to a private link service is `Pending` until the service approves, rejects or removes it; a rejected one cannot be approved. The connection becomes `Disconnected` when the service removes it or the target is deleted. DNS zone groups name one to five private DNS zones and write no record. Connections by alias, visibility and automatic approval lists are refused |
| Azure Bastion | `Microsoft.Network` 2026-03-01 | `BastionHosts_{CreateOrUpdate,Get,Update,Delete,List,ListByResourceGroup}` | Records only: no session exists and `dnsName` stays absent. The SKUs Basic, Standard and Premium need `AzureBastionSubnet` (at least /26) and a Standard public IP address, or a private-only deployment with Premium; Developer names a virtual network. One host for each virtual network, in the same resource group. Settings that need a higher SKU and downgrades are refused, as are shareable links and session recording |
| VPN Gateway | `Microsoft.Network` 2026-03-01 | `VirtualNetworkGateways_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListConnections}`, `LocalNetworkGateways_{CreateOrUpdate,Get,UpdateTags,Delete,List}`, `VirtualNetworkGatewayConnections_{CreateOrUpdate,Get,UpdateTags,Delete,List}` | Records only: there is no tunnel and `connectionStatus` is always `NotConnected`. Checked: `GatewaySubnet` (at least /27, or /29 for Basic), SKU and generation, one gateway for each virtual network, one or two public IP addresses, at most 10, 30 or 100 connections for each gateway by its SKU, reserved autonomous system numbers, address prefixes that overlap at the two ends, protocols and IPsec policies. Shared keys are refused and none is generated. ExpressRoute, point-to-site settings, NAT rules, BGP peering addresses, reset, routes and packet capture are refused or 501 |
| DNS zones | `Microsoft.Network` 2018-05-01 | `Zones_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `RecordSets_{CreateOrUpdate,Get,Update,Delete,ListByType,ListByDnsZone,ListAllByDnsZone}` | Records only: no name server answers. A new zone has an SOA and an NS record set at `@`, which cannot be deleted; the name servers are `ns1`–`ns4.tenkacloud.invalid`, a domain that can never be delegated. Record values, TTL, name rules and the CNAME rule (alone with its name, never at `@`) are checked. `If-Match` and `If-None-Match` work. 500 record sets for each zone. Alias record sets (`targetResource`), DNSSEC and zones of type `Private` are refused or 501 |
| Private DNS zones | `Microsoft.Network` 2024-06-01 | `PrivateZones_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `RecordSets_{CreateOrUpdate,Get,Update,Delete,ListByType,List}`, `VirtualNetworkLinks_{CreateOrUpdate,Get,Update,Delete,List}` | Records only: nothing resolves a name through a zone. The record rules are those of DNS zones, without CAA and NS. Azure's reserved zone names are refused. A link names a virtual network of the catalog, once for each zone, and goes away with the network; a zone with links cannot be deleted. Automatic registration is refused, because there is no virtual machine |
| Managed identities | `Microsoft.ManagedIdentity` 2024-11-30 | `UserAssignedIdentities_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,ListBySubscription}` | Generated `principalId` and `clientId`; no Entra service principal, token or credential. Other catalog resources may assign them through `identity.userAssignedIdentities`; deleting an assigned identity is allowed, as in Azure |
| Log Analytics | `Microsoft.OperationalInsights` 2025-07-01 | `Workspaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | No ingestion, query, table, agent or shared key. Retention 30–730 days. Deletion is immediate (`force` changes nothing) |
| App Configuration | `Microsoft.AppConfiguration` 2024-06-01 | `ConfigurationStores_{Create,Get,Update,Delete,ListByResourceGroup,List}` | Key-values have [their own API](azure-app-configuration.md). No endpoint, access key or connection string is returned. `Recover` and customer-managed keys are refused |
| Container Registry | `Microsoft.ContainerRegistry` 2025-11-01 | `Registries_{Create,Get,Update,Delete,ListByResourceGroup,List}` | No image, repository, login server, token or admin credential, even with `adminUserEnabled`. Classic SKU and non-Premium network rules are refused |
| Event Hubs | `Microsoft.EventHub` 2026-01-01 | `Namespaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `EventHubs_{CreateOrUpdate,Get,Delete,ListByNamespace}` | No endpoint, event, consumer group, authorization rule, SAS key or connection string. Generated partition IDs; 1–32 partitions that cannot decrease. Capture, geo-replication and customer-managed keys are refused |
| Service Bus | `Microsoft.ServiceBus` 2026-01-01 | `Namespaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `Queues_{CreateOrUpdate,Get,Delete,ListByNamespace}` | No endpoint, message, session, topic, authorization rule, SAS key or connection string; message counts stay 0. Forwarding must name another queue in the namespace; partitioning cannot change |
| Azure Cosmos DB | `Microsoft.DocumentDB` 2026-03-15 | `DatabaseAccounts_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | No database engine, endpoint, database, container, key or connection string. Distinct simulator regions with failover priorities 0..n-1. `Restore`, restore parameters and customer-managed keys are refused |
| App Service | `Microsoft.Web` 2025-05-01 | `AppServicePlans_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | Plan metadata only: no worker, site or deployment; `numberOfSites` stays 0. The official plan PATCH has no tags. App Service Environments, Kubernetes environments, registry adapters, storage mounts and install scripts are refused |
| Storage accounts | `Microsoft.Storage` 2026-09-01 | `StorageAccounts_{CheckNameAvailability,Create,GetProperties,Update,Delete,List,ListByResourceGroup}`, `BlobServices_{SetServiceProperties,GetServiceProperties,List}`, `QueueServices_{SetServiceProperties,GetServiceProperties}`, `BlobContainers_{Create,Get,Update,Delete,List}`, `Queue_{Create,Get,Delete,List}` | Real local storage: the containers and queues are those of the [Blob](azure-blob.md) and [Queue](acceptance/azure-queue.md) services at the addresses in `primaryEndpoints`, and deleting an account deletes its data. Kind `StorageV2` with a Standard SKU. There are no account keys and no shared access signatures (501); the services accept the local access token of the owner. Redundancy, access tier, TLS and encryption settings are recorded and change nothing. Settings that would change how data is served are refused: network rules, hierarchical namespaces, public containers, versioning, soft delete and CORS. The account that the simulator starts with is not in the catalog, but its name is taken |

The capability document lists the same providers under `azureCatalog` as compact
summaries (namespace, api-version, title, issue, operation counts and types).
`GET /_simulator/v1/catalog/azure` serves the full descriptors: every bound
operation with its official path, query parameters, list item and nextLink
names, console form fields, defaults, references, bounds and source files.

## Routing and authorization

- SDK clients set `base_url` to `<endpoint>/_simulator/providers/azure-arm` and send
  the official `/subscriptions/...` paths. The registered provider is `azure-arm`;
  Blob Storage remains `azure`.
- The subscription is `00000000-0000-4000-8000-000000000001` and the tenant
  `00000000-0000-4000-8000-000000000000`, fixed per environment. Their binding to
  the environment and owner is persisted; a different owner on the same database
  is refused at startup.
- Only the configured Azure owner (`--cloud-storage-owner`, default
  `simulator-admin`) may call an operation. Any other subject or subscription
  receives 403 `AuthorizationFailed`, and the response does not reveal whether the
  resource exists. This is local owner authority, not Azure RBAC or Entra ID, and
  AWS identity policies grant nothing. A missing access token returns 401
  `AuthenticationFailed` in the ARM error envelope.
- `api-version` is required and must equal the provider's reviewed version
  (`MissingApiVersionParameter`, `InvalidApiVersionParameter`). Resource groups
  and deployments share a namespace but have separate versions, as their SDK
  packages do. Generic official
  routes without a namespace literal, such as `Resources_GetById`, apply only to
  requests that carry their own api-version.
- Literal path segments and resource names are case-insensitive, as in ARM. A
  resource keeps the casing it was created with.
- Supported regions are `eastus`, `eastus2`, `westus2`, `westeurope`,
  `northeurope`, `japaneast`, `japanwest` and `southeastasia`; display names such
  as `Japan East` normalize.

## Request semantics

- Create-or-update returns 201 on create (or 200 when the operation declares no
  201) and 200 on update. Long-running operations complete synchronously with
  `properties.provisioningState` `Succeeded`, so `azure-mgmt` pollers finish
  without polling. Delete returns 200, 204 or 202 as the operation declares; a
  missing resource returns 204 where declared, otherwise 404.
- Bodies are validated against the official definitions: unknown members,
  wrong types, enum values (case-insensitive, stored canonically), patterns,
  lengths, ranges, formats, discriminators and required members. Read-only
  members are dropped, write-only members are never returned, create-only
  members cannot change (`PropertyChangeNotAllowed`), and responses are
  projected onto the official response definition. `x-ms-secret` and
  password-format members are refused and never stored; the official
  operations that return or accept keys remain unbound.
- PATCH merges objects member by member and replaces maps such as `tags`,
  arrays and scalars, then revalidates the result.
- Server members are generated: `id`, `name`, `type`, `systemData`, read-only
  `etag`, `provisioningState`, and per-type identifiers such as identity
  principals or Log Analytics `customerId`. System-assigned identities receive a
  principal in the simulator tenant; user-assigned identities must name live
  `Microsoft.ManagedIdentity` resources.
- Where the operation declares `If-Match` or `If-None-Match`, the header is
  compared with the stored `etag`, and a mismatch returns 412
  `PreconditionFailed`. An `etag` in a request body is ignored.
- DNS zones and virtual network links have the location `global`; another
  location is refused.
- Reviewed references must name live catalog resources
  (`InvalidResourceReference`). A blocking reference, such as a subnet's network
  security group, refuses deletion of its target with 409.
- Errors use the ARM envelope `{"error":{"code","message"}}`, for example
  `ResourceNotFound`, `ResourceGroupNotFound`, `ParentResourceNotFound`,
  `InvalidRequestContent`, `LocationNotAvailableForResourceType`, `Conflict` and
  `QuotaExceeded`.
- Containers and queues are not copies: the catalog reads and writes the rows of
  the Blob and Queue services in one transaction, so a failure leaves both sides
  as they were.
- Lists page with absolute `nextLink` URLs carrying an opaque `$skiptoken` bound to
  the list scope; `$top` and `$skip` are honoured where the operation declares
  them. Pages default to 100 items.

## ARM template deployments

`Deployments_CreateOrUpdate` evaluates a template, orders its resources and
writes them one at a time. Each resource goes through the same create operation,
owner check, validation and limits as a direct request, so a template can do
nothing that a request cannot.

**Supported.** Parameters with types, `allowedValues`, lengths and ranges;
variables; user-defined functions; `condition`; `dependsOn`; `copy` for resources,
properties, variables and outputs; child resources up to five levels; `existing`
resources and symbolic names in `languageVersion` 2.0; outputs. As in Azure,
`reference()` works only in the `properties` of a resource and in outputs, and an
implicit dependency follows from one with a name of the same template. The
functions are the array, comparison, date, logical, numeric, object, string,
lambda and CIDR functions, `resourceId`, `subscriptionResourceId`,
`tenantResourceId`, `extensionResourceId`, `reference`, `references`,
`resourceGroup`, `subscription`, `deployment`, `environment`, `parameters`,
`variables` and `copyIndex`. `utcNow` and `newGuid` work only in a parameter's
default value.

**Validate and what-if.** Both write the resources in a transaction and roll it
back, so they report what the deployment would report. Bodies that use
`reference()` see the resources that the deployment writes before them, with what
later writes changed in them.
Validate and what-if do not evaluate outputs that use `reference()`, so a mistake
in such an output appears only in the deployment. What-if returns `Create`,
`Modify`, `NoChange`, `Ignore` and property changes. Both stop with a refusal
after 10 seconds. When the changes are too many
or the names above them too long, it reports the change of the object that holds
them. `validationLevel` `Template` makes validate skip this step; the member is
accepted and has no effect anywhere else.

**Failure.** As in Azure, there is no rollback. When a resource fails, the
resources written before it stay, those that depend on it are not attempted, the
deployment becomes `Failed` with the error `DeploymentFailed`, and
`DeploymentOperations_List` shows each step. That independent resources continue
after a failure is a choice of the simulator. A deployment that the simulator's
shutdown interrupted reads as `Failed`. The create response names
`Azure-AsyncOperation`, where SDK pollers read the final state and the error.

**Refused**, before any resource is written: `Complete` mode, `templateLink`,
`parametersLink`, `onErrorDeployment`, `debugSetting`,
`expressionEvaluationOptions`, `location`, Key Vault references in parameters,
`list*` functions, nested deployments, deployment scripts, resource groups as
template resources, types outside the table above, another api-version, `scope`,
`apiProfile`, `definitions`, `imports` and `extensions`. Subscription,
management group and tenant deployments and `Deployments_Cancel` return 501.

**Choices of the simulator.** Azure does not publish the algorithms of
`uniqueString` and of the template hash. Both are stable here, but the values differ
from Azure's. Members of an object
are visited in name order. Values of parameters
and outputs declared as `securestring` or `secureobject` are neither stored nor
returned, and an exported template leaves out their default and allowed values. An
ordinary output or default value that uses one is stored and returned, as in Azure. Error messages name members, types and the text
of the template, but never repeat a computed value. When a provider refuses a
resource whose body uses a secure parameter, the error keeps its code and leaves
out the provider's message. A resource name is not a secret: a secure value used
as a name appears in resource IDs, as in Azure.

Access is the owner check of every other operation. There is no Azure RBAC, so
there are no separate permissions for deploying and for creating the resources.

Limits: 1 MiB for a request, 100 resources, 256 parameters, 256 variables, 64
outputs, 1,024 characters for a resource name and 24,576 for an expression.
Everything that is known before the deployment shares 100,000 evaluation steps,
4 MiB of text and 5 seconds, and names are checked as their provider checks them. A
template that exceeds one of these limits is refused before anything is written.
The result of `reference()` is known only later, so each resource body that uses it,
and the outputs that use it, have a further 20,000 steps, 1 MiB of text and 5
seconds of their own; exceeding those fails that resource or the outputs only. The
newest 50 deployments of a resource group are kept, and
8 MiB of deployment history in total; older deployments are deleted first, so
finished deployments never block new ones.

## Limits

Requests are limited to 256 KiB and 32 nesting levels or 4,096 JSON nodes, except
that a template deployment may have 1 MiB. Stored resource documents are limited to
64 KiB, all ARM catalog metadata to 32 MiB and 10,000 resources. Each type also has a per-parent limit, such as 100 resource groups or
25 key vaults per group. Names that are DNS-global in Azure (key vaults,
registries, App Configuration stores, messaging namespaces, Cosmos DB and storage
accounts)
are unique within the environment. These are local limits, not Azure quotas.

## Console and API reference

Choose **Azure → Services → Resource Manager**. The Azure-styled view lists
resource groups and every reviewed type, selects the resource group and parent,
creates resources from the official form fields, shows the stored JSON, and
deletes with an inline confirmation. Application gateways, private endpoints and
their DNS zone groups, private link services, Bastion hosts, VPN gateways and VPN connections need lists
of nested settings, so the view shows and deletes them but does not create them. It uses the same native ARM requests and
descriptors. At 390 px the type menu collapses behind a disclosure button.
Complex official members remain available through SDKs and the API reference.

For **Key vaults**, open a saved vault to see **Configured network settings**.
The section uses the existing [Vaults Get](https://github.com/Azure/azure-rest-api-specs/blob/8254fa29b6360b48084554122a7c49f6c4237d84/specification/keyvault/resource-manager/Microsoft.KeyVault/KeyVault/stable/2026-05-15/openapi.json)
metadata read at `2026-05-15`. It shows the saved public network access mode,
firewall default action, and firewall bypass from Azure's
[Networking settings](https://learn.microsoft.com/en-us/azure/key-vault/general/network-security).
Omitted fields read **Not set**, not an Azure default. The section neither lists
rule members nor evaluates network access, and does not access the vault data
plane. The existing resource JSON stays available below.

In **Network security groups**, opening a saved group shows **Inbound security
rules** and **Outbound security rules**, ordered by numeric priority within
each direction. These read-only tables show the custom rules from the selected
group's existing [Network Security Groups Get](https://learn.microsoft.com/en-us/rest/api/virtualnetwork/network-security-groups/get?view=rest-virtualnetwork-2025-09-01)
response at the catalog's `2026-03-01` API version, including saved source and
destination addresses and port ranges. An
empty section means no custom rule was saved for that direction. The raw resource
JSON remains available below. The view neither edits rules nor displays Azure's
default or effective rules, and no packets are filtered by the simulator.

For **Azure Cosmos DB accounts**, opening a saved account shows **Configured
regions**, a read-only view of the `properties.locations` returned by the
existing [Database Accounts Get](https://learn.microsoft.com/en-us/rest/api/cosmos-db-resource-provider/database-accounts/get?view=rest-cosmos-db-resource-provider-2026-03-15).
This corresponds to reviewing saved regional configuration in Azure's
[Replicate data globally](https://learn.microsoft.com/en-gb/azure/cosmos-db/how-to-manage-database-account#set-failover-priorities-for-your-azure-cosmos-db-account)
journey. It shows explicit numeric priorities and optional zone redundancy
settings, not effective roles. Omitted values remain **Not set**. The existing
JSON stays available; there is no replication, failover, or region editing in
this view.

For **Service Bus** queues, open **Queues**, select the resource group and
namespace, then open a saved queue to see **Delivery settings**. The view
uses just the existing [Queues Get](https://learn.microsoft.com/en-us/rest/api/servicebus/controlplane/queues/get?view=rest-servicebus-controlplane-2026-01-01)
response to show saved delivery count, lock and expiry durations, session and
dead-letter declarations, and configured forwarding names. A missing field
is **Not set**, not an inferred Azure default. The
[Azure portal queue journey](https://learn.microsoft.com/azure/service-bus-messaging/service-bus-create-namespace-portal#create-a-queue-in-the-azure-portal)
uses the same namespace-to-queue scope. This local view does not deliver or
forward messages, enable sessions, or add topics or a data plane; raw resource
JSON is still available.

The [Azure catalog API reference](/_simulator/docs/azure-catalog.html) serves one
OpenAPI 3.1 document per provider, generated from the same embedded subsets.

## Design

ARM resources are addressed by hierarchical IDs, versioned per provider and
described by swagger definitions, so the engine binds reviewed operations to
roles (create-or-update, get, head, patch, delete, list) on resource types and
derives behaviour from the official paths and definitions. Two alternatives were
considered:

1. A hand-written handler per resource type. It gives full control but repeats
   routing, validation, paging and persistence for every product of #316.
2. A schema-less generic ARM store that accepts any provider, type and body. It
   would invent operations and silently accept unsupported members, which the
   working contract forbids.

The chosen model-driven engine keeps official contracts and explicit 501
refusals while adding products through reviewed specifications and small
per-type hooks for semantics the definitions cannot express (address spaces,
references, tenants, partitions).

## Verification

- `go test ./internal/azure/expression` checks template functions against the values
  in the official documentation and the evaluation budget.
- `go test ./internal/azure/arm` covers every product hook, routing and
  api-version rule, decoder rule, reference, identity, paging, budget, storage
  fault and fail-closed specification check, plus the selection and notice
  mirror.
- `test/e2e/azure_catalog_fixtures.py` drives every bound operation through the
  pinned `azure-mgmt-*` SDKs against two binaries with separate databases and
  token authorities. A local azure-core policy adds `X-Simulator-Token` and
  refuses non-loopback origins; the credential is a dummy. The response header
  `X-Simulator-Azure-Operation` proves which official operation each call
  reached. Another subject, a wrong api-version and an unbound operation are
  refused, a second team stays empty, state survives restart and cleanup
  removes everything.
- `test/e2e/azure_catalog_console.py` checks the console and the served reference
  in Chromium at 1440 px and 390 px with axe, and confirms the SDK sees
  console-made state.

Unverified: authenticated Azure portal parity, live Azure differential
behaviour, Azure RBAC, Azure Policy, real quotas, other SDK languages and every
unlisted official operation. The finite model `CatalogResourceLifecycle` covers the
store's authorization, quota, generation and reference rules, not the products,
templates or expressions.

## Adding a provider

1. Add a reviewed specification in `internal/azure/arm/providers_*.go`, then run
   `CATALOG_WRITE_SELECTION=1 go test ./internal/azure/arm -run TestSelection`
   and add the swagger files of the api-version to `selection.json`.
   A product whose api-version differs from another one of its namespace sets
   `Model` to its own subset name. Actions and collections that are not a resource
   life cycle are `Handlers`.
2. Check out the pinned commit (sparse, blobless) outside the repository and run
   `python -I tools/azuremodels/extract.py <checkout>`.
3. Add native tests, an SDK fixture under `test/e2e/azure_catalog_fixtures/`, pin
   the SDK in `scripts/requirements-test.txt` and document the bounds here.

The API reference needs no step: the simulator renders
`/_simulator/docs/azure-catalog/` from the running engine.
