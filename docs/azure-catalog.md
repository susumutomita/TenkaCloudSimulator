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
with `InvalidRequestContent`. No workload, data plane, network, secret, Entra ID
token or real Azure call is executed or simulated. Issue #316 indexes the
product plans; this catalog is the P0 engine and its first products, not
the completion of #316.

## Products

| Product | Namespace and api-version | Bound operations | Bounds |
| --- | --- | --- | --- |
| Resource groups | `Microsoft.Resources` 2025-04-01 | `ResourceGroups_{CreateOrUpdate,Get,CheckExistence,Update,Delete,List}` | One synthetic subscription. Deleting a group synchronously deletes its catalog resources unless a resource outside it still references one. `forceDeletionTypes`, `$filter`, export, move and the generic `Resources_*` operations are refused or 501 |
| Template deployments | `Microsoft.Resources` 2026-06-01 (deployments) | `Deployments_{CreateOrUpdate,Validate,WhatIf,Get,CheckExistence,ListByResourceGroup,Delete,ExportTemplate,CalculateTemplateHash}`, `DeploymentOperations_{List,Get}` | Resource group scope and incremental mode only. A template deploys only the types of this table, each at its listed api-version. See [ARM template deployments](#arm-template-deployments) |
| Azure Policy | `Microsoft.Authorization` 2026-06-01 (policy) | `PolicyDefinitions_{CreateOrUpdate,Get,List,Delete}`, `PolicySetDefinitions_{CreateOrUpdate,Get,List,Delete}`, `PolicyAssignments_{Create,Get,Delete,List,ListForResourceGroup}` | Custom definitions and initiatives of the subscription, assigned to the subscription, a resource group or a resource. They apply to every write of a catalog resource. See [Azure Policy](#azure-policy) |
| Policy compliance | `Microsoft.PolicyInsights` 2024-10-01 | `PolicyStates_{ListQueryResults,Summarize}For{Subscription,ResourceGroup,Resource,PolicyDefinition,PolicySetDefinition,SubscriptionLevelPolicyAssignment,ResourceGroupLevelPolicyAssignment}`, `PolicyStates_Trigger{Subscription,ResourceGroup}Evaluation`, `PolicyRestrictions_CheckAt{Subscription,ResourceGroup}Scope` | Only `latest` states, computed from the current resources at each query. No history, events, component states, remediation or attestation |
| Key Vault | `Microsoft.KeyVault` 2026-05-15 | `Vaults_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,ListBySubscription}` | No vault data plane: no keys, secrets, certificates or `vaultUri` endpoint. `tenantId` and access-policy tenants must be the simulator tenant. `createMode` `recover` is refused; deletion is immediate (no soft delete or purge) |
| Virtual Network | `Microsoft.Network` 2026-03-01 | `VirtualNetworks_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `Subnets_{CreateOrUpdate,Get,Delete,List}`, `NetworkSecurityGroups_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}`, `PublicIPAddresses_{CreateOrUpdate,Get,UpdateTags,Delete,List,ListAll}` | Address metadata only: nothing is routed or filtered and no public address is allocated (`ipAddress` stays absent). Valid non-overlapping CIDRs; subnets inside the address space and not overlapping. Subnets are child resources and are not embedded in the virtual network; security rules are inline with unique names and priorities. A group referenced by a subnet cannot be deleted. Peering, gateways, NAT, route tables, DDoS plans and `$expand` are refused or 501 |
| Managed identities | `Microsoft.ManagedIdentity` 2024-11-30 | `UserAssignedIdentities_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,ListBySubscription}` | Generated `principalId` and `clientId`; no Entra service principal, token or credential. Other catalog resources may assign them through `identity.userAssignedIdentities`; deleting an assigned identity is allowed, as in Azure |
| Log Analytics | `Microsoft.OperationalInsights` 2025-07-01 | `Workspaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | No ingestion, query, table, agent or shared key. Retention 30–730 days. Deletion is immediate (`force` changes nothing) |
| App Configuration | `Microsoft.AppConfiguration` 2024-06-01 | `ConfigurationStores_{Create,Get,Update,Delete,ListByResourceGroup,List}` | No key-value data plane, endpoint, access key or connection string. `Recover` and customer-managed keys are refused |
| Container Registry | `Microsoft.ContainerRegistry` 2025-11-01 | `Registries_{Create,Get,Update,Delete,ListByResourceGroup,List}` | No image, repository, login server, token or admin credential, even with `adminUserEnabled`. Classic SKU and non-Premium network rules are refused |
| Event Hubs | `Microsoft.EventHub` 2026-01-01 | `Namespaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `EventHubs_{CreateOrUpdate,Get,Delete,ListByNamespace}` | No endpoint, event, consumer group, authorization rule, SAS key or connection string. Generated partition IDs; 1–32 partitions that cannot decrease. Capture, geo-replication and customer-managed keys are refused |
| Service Bus | `Microsoft.ServiceBus` 2026-01-01 | `Namespaces_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}`, `Queues_{CreateOrUpdate,Get,Delete,ListByNamespace}` | No endpoint, message, session, topic, authorization rule, SAS key or connection string; message counts stay 0. Forwarding must name another queue in the namespace; partitioning cannot change |
| Azure Cosmos DB | `Microsoft.DocumentDB` 2026-03-15 | `DatabaseAccounts_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | No database engine, endpoint, database, container, key or connection string. Distinct simulator regions with failover priorities 0..n-1. `Restore`, restore parameters and customer-managed keys are refused |
| App Service | `Microsoft.Web` 2025-05-01 | `AppServicePlans_{CreateOrUpdate,Get,Update,Delete,ListByResourceGroup,List}` | Plan metadata only: no worker, site or deployment; `numberOfSites` stays 0. The official plan PATCH has no tags. App Service Environments, Kubernetes environments, registry adapters, storage mounts and install scripts are refused |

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
- Reviewed references must name live catalog resources
  (`InvalidResourceReference`). A blocking reference, such as a subnet's network
  security group, refuses deletion of its target with 409.
- Errors use the ARM envelope `{"error":{"code","message"}}`, for example
  `ResourceNotFound`, `ResourceGroupNotFound`, `ParentResourceNotFound`,
  `InvalidRequestContent`, `LocationNotAvailableForResourceType`, `Conflict` and
  `QuotaExceeded`.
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
`reference()` are evaluated between such rounds, because evaluation never holds
the database, and see only the resources that the deployment writes before them.
Validate and what-if do not evaluate outputs that use `reference()`, so a mistake
in such an output appears only in the deployment. What-if returns `Create`,
`Modify`, `NoChange`, `Ignore` and property changes. When the changes are too many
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
are visited in name order. Values of `securestring` and `secureobject` parameters
and outputs are neither stored nor returned, and an exported template leaves out
their default and allowed values. Error messages name members, types and the text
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

## Azure Policy

Every create or update of a catalog resource passes one evaluation inside the
transaction that stores it, whether it comes from a PUT, a PATCH or a template.
The store accepts only content that this evaluation returned, so no write path can
go around it. As in Azure, deployments and policy resources are not evaluated, a
PATCH of `tags` alone meets only the rules that read tags, and deleting a resource
is not evaluated.

**Conditions.** `allOf`, `anyOf`, `not`, `field`, `value` and `count` (of an array
alias or a value, with `where` and `current()`), with all 19 documented
operators. The functions are those of templates that Azure allows in policies,
and `parameters`, `field`, `current`, `resourceGroup`, `subscription`, `utcNow`,
`addDays`, `ipRangeContains`, `policy` and `requestContext().apiVersion`.

**Aliases.** Azure publishes its aliases as a list. The simulator derives them from
the official definitions instead: `Microsoft.Network/virtualNetworks/subnets/addressPrefix`
names the member below `properties`, and `[*]` selects the members of an array. An
alias of a type outside this catalog, or of a member that the definition does not
have, is refused with `InvalidPolicyAlias`.

**Effects**, in the documented order: `disabled`; `append` and `modify`, which change
the request; `deny`; `audit`. A denied request returns 403
`RequestDisallowedByPolicy` with the assignment, the definition, custom
non-compliance messages and the conditions that matched. A denied deployment
returns `InvalidTemplateDeployment` before any resource is written. When two
policies change a member to different values, `conflictEffect` decides as
documented. `enforcementMode` `DoNotEnforce` changes and denies nothing but still
reports compliance. A rule that fails to evaluate, or that needs more work than the
limit, denies the write; for a failed evaluation Azure documents the same.

**Compliance.** A query evaluates the stored resources at that moment, so a result
is never older than the resources and `triggerEvaluation` finishes at once. This is
a choice of the simulator: Azure stores results of periodic scans.

**Refused**: built-in definitions, management groups, exemptions, definition versions,
`overrides`, `resourceSelectors`, `Enroll`, resource provider modes, other effects such
as `deployIfNotExists`, `auditIfNotExists`, `denyAction` and `manual`, `PATCH` of an
assignment (501), and `$apply`, `$orderby`, `$select`, `$expand`, `$from` and `$to` in
compliance queries, and a `$filter` on the parameters, tags or group names of a state.
A definition that an assignment or an initiative uses cannot be
deleted.

Only the owner manages policies, and policies also apply to the owner. There is no
Azure RBAC: a `modify` assignment needs a managed identity, as in Azure, but the
identity is metadata without permissions, `roleDefinitionIds` are recorded and not
checked, and there are no remediation tasks for existing resources.

Limits: 64 KiB for a definition or assignment, 100 definitions, 50 initiatives of at
most 100 policies, 50 assignments of one scope, 200 assignments that together apply
1,000 definitions, 512 conditions nested 16 deep, 20 parameters, 100 `notScopes`,
101 non-compliance messages of 1,024 characters,
100 iterations of value counts, 200,000 evaluation steps and 2 seconds for all rules of one write,
1,000,000 steps and 5 seconds for all writes that validate, what-if or the check
before a deployment tries, and 5,000,000 steps, 32 MiB of text and 10 seconds for
one compliance query of at most 20,000 states. A page of states ends at 4 MiB, and
`nextLink` continues it; with `$top`, such a page is refused.

## Limits

Requests are limited to 256 KiB and 32 nesting levels or 4,096 JSON nodes, except
that a template deployment may have 1 MiB. Stored resource documents are limited to
64 KiB, all ARM catalog metadata to 32 MiB and 10,000 resources. Each type also has a per-parent limit, such as 100 resource groups or
25 key vaults per group. Names that are DNS-global in Azure (key vaults,
registries, App Configuration stores, messaging namespaces, Cosmos DB accounts)
are unique within the environment. These are local limits, not Azure quotas.

## Console and API reference

Choose **Azure → Services → Resource Manager**. The Azure-styled view lists
resource groups and every reviewed type, selects the resource group and parent,
creates resources from the official form fields, shows the stored JSON, and
deletes with an inline confirmation. It uses the same native ARM requests and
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
behaviour, Azure RBAC, the published list of policy aliases, real quotas, other SDK languages and every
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
