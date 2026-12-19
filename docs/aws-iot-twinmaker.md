# AWS IoT TwinMaker

The simulator serves AWS IoT TwinMaker workspaces, scenes, component types and entities, and a bounded entity-property query. Each team keeps its own data in its SQLite database, separately per Region and workspace, and nothing leaves the process. The operations, members, enums and errors below come from the botocore 1.41.6 model that `tools/awsmodels/extract.py` pins. The API reference pages are linked per operation.

SDK clients must disable host-prefix injection (botocore `Config(inject_host_prefix=False)`). The official `api.` and `data.` host prefixes cannot address the loopback endpoint.

## Operations

| Operation | IAM resources checked, in order | Behaviour |
| --- | --- | --- |
| CreateWorkspace, GetWorkspace, ListWorkspaces, UpdateWorkspace, DeleteWorkspace | workspace (none for Create and List) | Stored records. Workspace buckets and IAM roles are neither read nor checked. DeleteWorkspace is refused with ValidationException while the workspace has scenes, component types or entities. |
| CreateScene, ListScenes | workspace | Stored records; scene files in Amazon S3 are not read. |
| GetScene, UpdateScene, DeleteScene | workspace, scene | |
| [CreateComponentType](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_CreateComponentType.html), [ListComponentTypes](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_ListComponentTypes.html) | workspace | See [Component types](#component-types). |
| [GetComponentType](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_GetComponentType.html), [UpdateComponentType](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_UpdateComponentType.html), [DeleteComponentType](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_DeleteComponentType.html) | workspace, component type | |
| [CreateEntity](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_CreateEntity.html), [ListEntities](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_ListEntities.html) | workspace | See [Entities](#entities). |
| [GetEntity](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_GetEntity.html), [UpdateEntity](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_UpdateEntity.html), [DeleteEntity](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_DeleteEntity.html), [ListComponents](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_ListComponents.html), [ListProperties](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_ListProperties.html) | workspace, entity | |
| [GetPropertyValue](https://docs.aws.amazon.com/iot-twinmaker/latest/apireference/API_GetPropertyValue.html) | workspace, entity, component type | See [Property values](#property-values). |
| TagResource, UntagResource, ListTagsForResource | the resource ARN | Workspaces, scenes, component types and entities. An ARN of another Region or account answers ResourceNotFoundException. ListTagsForResource paging members are refused. |

IAM actions and resource types follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/iottwinmaker/iottwinmaker.json). It lists no dependent action for these operations. Every resource listed for an action is checked, workspace first, before any row is read. A denial of any one of them answers AccessDeniedException (HTTP 403) and changes nothing. GetPropertyValue reads the entity first to learn the component's type. It then checks the component type ARN after closing its read, and returns nothing until that check passes.

The following operations return `UnknownOperationException` with HTTP 501:

- BatchPutPropertyValues, GetPropertyValueHistory and ExecuteQuery. They need a time-series store or the knowledge-graph query engine.
- The sync job, metadata transfer job and pricing plan operations.

## Quotas

The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/iot-twinmaker.html) sets these defaults. Each refusal is ServiceQuotaExceededException with HTTP 402.

| Quota | Default |
| --- | --- |
| Workspaces per Region | 15 (previously 50 in the simulator; existing rows stay readable) |
| Scenes per workspace | 100 |
| Component types per workspace | 1,000 |
| Entities per workspace | 50,000 |
| Components per entity | 30 |
| Properties per component type or component | 800, counting inherited ones |
| Parent component types per child (extendsFrom) | 10 |
| Depth of the component type hierarchy | 10 |
| Depth of the entity hierarchy | 30 |

## Component types

A component type holds static property definitions. Each definition has a `dataType` (required by the simulator), `defaultValue`, `isRequiredInEntity`, `isExternalId`, `isStoredExternally`, `configuration` and `displayName`.

**Abstract types.** The ["Using and creating component types"](https://docs.aws.amazon.com/iot-twinmaker/latest/guide/twinmaker-component-types.html) page of the user guide describes the rule the simulator applies:

> A component type that contains a property with a value that is stored externally but that doesn't have a corresponding function to retrieve the values is an abstract component type. [...] You can't add abstract component types to an entity.

The simulator accepts no functions. A property with `isStoredExternally` therefore makes the type abstract, and so does inheriting one. `isAbstract` reports this, and an abstract type cannot be added to an entity.

**Refused members.** The following are refused with ValidationException, because they need a data connector, a time-series store or a feature the simulator does not serve:

- `functions` (data connectors);
- `compositeComponentTypes`;
- `propertyGroups`;
- `isTimeSeries: true`;
- parameter `expression` values.

**Inheritance.** `extendsFrom` inherits property definitions from up to 10 parents. Inherited definitions report `isInherited: true`. A property name declared by two different component types on one inheritance path is refused. A diamond through one ancestor is one definition. Cycles are also refused.

**Constant response flags.** `isFinal`, `isImported` and `isSchemaInitialized` are always false. AWS's built-in component types (`com.amazon.*`) are not present in a workspace.

**Values.** Property values (defaults, entity values and `allowedValues`) are checked against the data type:

- A value sets exactly one member: the one that matches the type.
- `INTEGER` must lie in the 32-bit range. `LONG` keeps its full precision.
- Every element of a `LIST` or `MAP` is checked against `nestedType` when it is given. Data types may nest at most 8 levels, a simulator limit.
- A value must be one of `allowedValues` when they are given.
- Text must not contain control characters.

**Updates and deletes.** UpdateComponentType replaces each member it is given. It is refused with ValidationException if any existing entity would no longer validate, for example because it removes a property that has a value, changes its type, adds a required property without a default, or makes the type abstract. DeleteComponentType is refused with ValidationException while an entity component uses the type or another type extends it.

**Filters.** ListComponentTypes takes one filter; the filter list holds at most one item, as the `ListComponentTypesFilter` page notes. The simulator reads the filters as follows: `extendsFrom` matches direct parents, and `namespace` matches the component type ID up to its last period.

## Entities

**Create.** An entity has an `entityId` (a UUID when omitted), a name, a description, a parent (`$ROOT` by default) and up to 30 components. Each component names a concrete component type and sets property values. The following are refused with ValidationException:

- a missing required property without a default;
- an undefined property;
- a value of the wrong type;
- a second component of an `isSingleton` type;
- component property definitions of their own (`PropertyRequest.definition`), composite components and property groups.

**Relationships.** A `RELATIONSHIP` value must name an entity of the workspace when it is stored. With `targetComponentName`, it must also name one of that entity's components. Deleting the target later leaves the stored value as it is.

**UpdateEntity.** It changes the name and description. `componentUpdates` work as follows:

- `CREATE` adds a component.
- `DELETE` removes one.
- `UPDATE`, or no `updateType`, changes the description and applies `propertyUpdates`. In `propertyUpdates`, `UPDATE`/`CREATE` set a value and `DELETE`/`RESET_VALUE` remove the stored value so the default applies again. A component cannot change its component type.

`parentEntityUpdate` `UPDATE` moves the entity under another one; a parent that is the entity itself or one of its descendants is refused. `DELETE` makes it a root entity. Every update is validated in full before it is stored.

**DeleteEntity.** It is refused with ValidationException while the entity has children, unless `isRecursive` is set; then the whole subtree is deleted.

**States.** Create, update and delete responses report `CREATING`, `UPDATING` and `DELETING`. The change is complete when the response is sent, and every later read reports `ACTIVE`.

**ListEntities filters.** Several filters must all match, which is the simulator's reading. `parentEntityId` matches the parent and `componentTypeId` matches a component's own type. `externalId` matches the string value of a property defined with `isExternalId`.

## Property values

GetPropertyValue answers entity-specific queries: `entityId` and `componentName` with up to 10 `selectedProperties`. Each property returns its stored value, or else its definition's default, or no value when it has neither. If `componentTypeId` is given, it must name the component's type.

The following are refused with ValidationException, because the simulator has no tabular connector and serves no composite components:

- cross-entity queries by `componentTypeId` alone;
- `componentPath`, `propertyGroupName` and `tabularConditions`;
- `maxResults` and `nextToken`.

ListProperties needs `componentName`. It returns each property's definition and its stored value.

## Paging

ListEntities, ListComponentTypes, ListComponents and ListProperties use the documented default page size of 25, and `maxResults` up to 200. The opaque `nextToken` is bound to the operation, the Region and the filters, and continues after the last item returned. ListComponentTypes echoes `maxResults`.

## Console

Open **AWS service catalog** and select **AWS IoT TwinMaker**. The **Digital twin** panel works as follows:

- It lists the Region's workspaces.
- It pages the chosen workspace's entities, 25 at a time, with Previous and Next.
- It shows the selected entity's components with each property's data type and value, marking defaults.
- It lists the workspace's component types.

The tables below the panel create, edit, tag and delete workspaces and scenes.

## Verification

- `go test ./internal/aws/catalog -run TestIoTTwinMaker` covers:
  - wire shapes, including epoch-second timestamps with milliseconds;
  - every refusal above, each without side effects;
  - quotas, inheritance, revalidation, the hierarchy and paging;
  - IAM allow, explicit deny on each listed resource, and implicit deny;
  - Region and tag isolation, restart, rows stored by the previous release, concurrency, storage faults and damaged rows.
- `test/e2e/catalog_fixtures/iottwinmaker.json` runs in `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/iottwinmaker_entities.py` drives the workflow through the built binary with boto3, including a restart, another Region and a second team. No CI step runs it, so run it by hand: `python -B test/e2e/iottwinmaker_entities.py` with the pinned boto3 and `dist/tenkacloud-simulator`.
- `formal/TwinMakerEntityGraph.tla` is a bounded model with two component types, two entities and a peer Region. It checks refused-write rollback, component validity after type changes, parent existence and acyclicity, Region isolation and denied reads. It is not a proof of the implementation.
