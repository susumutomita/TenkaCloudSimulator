# Amazon Cloud Directory

The simulator serves 32 of the 66 operations of the Amazon Cloud Directory REST JSON API (`/amazonclouddirectory/2017-01-11`, signing name `clouddirectory`): development and published schemas with typed facets, directories created from a published schema, objects with typed attribute values, named parent-child links, and the graph reads that walk them by path or by object identifier. Everything is stored per Region in the team's SQLite database and survives a restart. Nothing runs in the background. The other 34 operations answer HTTP 501 `UnknownOperationException`.

AWS closed Amazon Cloud Directory to new customers and ends its support on July 24, 2027 (the notice at the top of every page of the developer guide, for example "What Is Amazon Cloud Directory?"). The simulated account behaves as an existing customer's account.

## Sources

Read for this contract (issue #257, stage P0):

* The official service model of the pinned botocore 1.41.6: operations, members, enumerations, errors and the documentation strings it carries, among them the `ObjectReference` selector forms, the `ObjectType` meanings (a node has one parent, a leaf node has no children and may have several parents), the directory states and `DeleteObject` ("Only objects with no children and no parents can be deleted").
* The AWS service authorization reference for `clouddirectory`, `https://servicereference.us-east-1.amazonaws.com/v1/clouddirectory/clouddirectory.json`: the authorized actions of each operation and the four resource ARN formats (development schema, published schema, applied schema, directory).
* "Amazon Cloud Directory Limits" in the developer guide (per Region): 30 facets per schema, 1,000 attributes per facet, 30 required attributes and 10 attributes with default values per facet, 5 facets per object, 20 development and 20 published schemas, 100 directories, 30 page elements, a path depth of 15, link names of at most 64 UTF-8 bytes and values of non-indexed attributes of at most 2 KB.
* "Amazon Cloud Directory endpoints and quotas" in the AWS General Reference: the ten Regions with an endpoint; its quota section links to the limits page.
* API Reference pages "CreateDirectory", "AttachObject" and "ListObjectChildren" (Errors sections) and "Common Error Types": `AccessDeniedException` is HTTP 403, `ResourceNotFoundException` HTTP 404, `RetryableConflictException` HTTP 409, `InternalServiceException` HTTP 500 and every other modeled error HTTP 400.
* "Access Objects" in the developer guide: objects are reached by a path of link names from the root or by their object identifier.

Not read or not verifiable from these sources, and therefore marked as the simulator's choice below: the format of directory IDs and object identifiers, the published schema ARN when `MinorVersion` is given, what AWS answers to `EnableDirectory` on an enabled directory or `DisableDirectory` on a disabled one, how long a deleted directory stays listed, the error of a missing directory on `GetDirectory` (the operation models no not-found error), whether `CreateObject` accepts a published schema ARN in `SchemaFacets`, the exact messages of errors, and the IAM behaviour of condition keys.

## Operations

| Area | Operations | IAM action and resource |
| --- | --- | --- |
| Schemas | CreateSchema, ListDevelopmentSchemaArns, ListPublishedSchemaArns | the operation's action on `*` |
| Schemas | PublishSchema, DeleteSchema | the operation's action on the schema ARN given |
| Facets | CreateFacet, GetFacet, ListFacetNames, ListFacetAttributes, UpdateFacet, DeleteFacet | the operation's action on the schema ARN given (development, published or applied) |
| Directories | CreateDirectory | `clouddirectory:CreateDirectory` on the published schema ARN |
| Directories | ListDirectories | `clouddirectory:ListDirectories` on `*` |
| Directories | GetDirectory, EnableDirectory, DisableDirectory, DeleteDirectory, ListAppliedSchemaArns | the operation's action on the directory ARN |
| Objects | CreateObject | `clouddirectory:CreateObject` on the directory ARN, and `clouddirectory:AttachObject` on it when the request attaches the new object to a parent |
| Objects | AttachObject, DetachObject, DeleteObject, GetObjectInformation, GetObjectAttributes, ListObjectAttributes, UpdateObjectAttributes, ListObjectChildren, ListObjectParents, ListObjectParentPaths | the operation's action on the directory ARN |
| Tags | TagResource, UntagResource, ListTagsForResource | the operation's action on the directory ARN |

These are the authorized actions the service authorization reference lists. It lists `clouddirectory:AttachObject` as a second action of `CreateObject`; the simulator checks it only when the new object is attached, as other services check a dependent tagging action only when tags are sent. Authorization comes first and uses the ARN as sent, so a denied caller gets `AccessDeniedException` (HTTP 403) whether or not the schema, directory or object exists, and a denied request changes nothing.

An ARN of another Region or account is `ResourceNotFoundException` and reads or changes nothing; a malformed ARN, or an ARN of the wrong kind (a schema where a directory is expected), is `InvalidArnException`.

Unbound operations answer HTTP 501 `UnknownOperationException`: indexes (`CreateIndex`, `AttachToIndex`, `DetachFromIndex`, `ListIndex`, `ListAttachedIndices`), policies (`AttachPolicy`, `DetachPolicy`, `ListObjectPolicies`, `ListPolicyAttachments`, `LookupPolicy`), typed links and typed link facets, `BatchRead`, `BatchWrite`, `AddFacetToObject`, `RemoveFacetFromObject`, `ApplySchema`, `UpgradeAppliedSchema`, `UpgradePublishedSchema`, `GetAppliedSchemaVersion`, `UpdateSchema`, `GetSchemaAsJson`, `PutSchemaFromJson` and `ListManagedSchemaArns`.

## Schemas and facets

A development schema holds up to 30 facets. `CreateFacet`, `UpdateFacet` and `DeleteFacet` change development schemas only; for a published or applied schema they answer `ValidationException` (AWS also lets `CreateFacet` and `UpdateFacet` add to an applied schema). A facet attribute is a typed definition:

| Member | Accepted |
| --- | --- |
| `Type` | `STRING`, `BINARY`, `BOOLEAN`, `NUMBER`, `DATETIME`; `VARIANT` is refused with `ValidationException` |
| `DefaultValue` | one value of the attribute's type (`FacetValidationException` otherwise) |
| `IsImmutable`, `RequiredBehavior` | stored and enforced on objects |
| `Rules`, `AttributeReference` | refused with `ValidationException` |

Per facet at most 1,000 attributes, 30 required and 10 with a default value (`LimitExceededException`). A development facet is also one catalog row of at most 64 KiB, the simulator's metadata limit, so long attribute names or many default values reach `LimitExceededException` before 1,000 attributes. `UpdateFacet` changes `ObjectType` and applies `AttributeUpdates` in order: `CREATE_OR_UPDATE` replaces an attribute in place or appends it, `DELETE` removes it (`InvalidFacetUpdateException` when it is not there). `FacetStyle` is stored as given; a `DYNAMIC` facet can be stored and read, but no object can be created from it. A missing facet is `FacetNotFoundException`.

`GetFacet`, `ListFacetNames` and `ListFacetAttributes` read development, published and applied schemas. `ListFacetAttributes` pages by position, and its token is bound to the facet's version: a facet changed between two pages refuses the old token with `InvalidNextTokenException` instead of skipping or repeating attributes.

`PublishSchema` copies the development schema's facets into an immutable published schema `arn:aws:clouddirectory:<region>:<account>:schema/published/<name>/<version>`, with `Name` replacing the schema name when given. A second publication of the same ARN is `SchemaAlreadyPublishedException`; at most 20 published schemas exist per Region. `MinorVersion` is refused with `ValidationException`, because schemas are never upgraded in place. `DeleteSchema` deletes a development schema with its facets, or a published schema (directories keep their applied copy), and refuses an applied schema with `ValidationException`. `CreateSchema` keeps its existing behaviour: at most 20 development schemas, `SchemaAlreadyExistsException` for a taken name.

## Directories

`CreateDirectory` takes a published schema ARN (`ValidationException` for another kind, `ResourceNotFoundException` when it does not exist) and a name that is unique among the Region's directories that are not deleted (`DirectoryAlreadyExistsException`). At most 100 such directories exist (`LimitExceededException`). It copies the published schema into the directory as the applied schema `arn:aws:clouddirectory:<region>:<account>:directory/<id>/schema/<name>/<version>`, creates the root node (a node with no facets) and returns `DirectoryArn`, `Name`, `ObjectIdentifier` (the root) and `AppliedSchemaArn`. Directory IDs are 26 lowercase letters and digits and object identifiers 43 characters of unpadded base64url, both the simulator's format.

| Operation | `ENABLED` | `DISABLED` | `DELETED` |
| --- | --- | --- | --- |
| DisableDirectory | becomes `DISABLED` | stays (simulator choice) | `DirectoryDeletedException` |
| EnableDirectory | stays (simulator choice) | becomes `ENABLED` | `DirectoryDeletedException` |
| DeleteDirectory | `DirectoryNotDisabledException` | becomes `DELETED` | `DirectoryDeletedException` |
| object operations | served | `DirectoryNotEnabledException` | `ResourceNotFoundException` |

Deleting a directory removes its objects, attributes, links, applied schema and tags at once; the directory stays readable through `GetDirectory` and listed by `ListDirectories` with state `DELETED`. The simulator keeps the 100 most recently deleted directories per Region and removes older ones (a simulator bound). `GetDirectory` models no not-found error, so an unknown directory answers `ValidationException` (HTTP 400). `ListDirectories` filters by `state`. `ListAppliedSchemaArns` returns the directory's one applied schema, or nothing for a deleted directory or a `SchemaArn` filter that names neither the applied schema nor the published schema it came from.

Tags apply to directories only (`InvalidTaggingRequestException` for other ARNs, for a tag without a key and for a key or value with the NUL character), at most 50 per directory (`LimitExceededException`, as the `ListTagsForResource` documentation states). `ListTagsForResource` returns every tag in one page and refuses a `NextToken`. A deleted directory has no tags and cannot be tagged.

## Objects and links

`CreateObject` takes 1 to 5 facets of the directory's applied schema (`LimitExceededException` beyond 5), each named by the applied schema ARN and a facet name (`FacetValidationException` for another schema or an unknown facet). The facets must be `STATIC` and share one object type, `NODE` or `LEAF_NODE`; `DYNAMIC` facets, facets without an object type and `POLICY` and `INDEX` objects are refused with `ValidationException`.

Attribute values are checked against the facet attribute's type (`FacetValidationException`) and must set exactly one member (`ValidationException`):

| Type | Rule |
| --- | --- |
| `STRING` | at most 2,048 bytes, no NUL character |
| `BINARY` | at most 2,048 bytes |
| `NUMBER` | a decimal number such as `-1.5e10` (no leading zero, no trailing dot) |
| `DATETIME` | within the years 0001 to 9999, kept to the millisecond |
| `BOOLEAN` | true or false |

Omitted attributes take their default value; a required attribute without value or default is `FacetValidationException`. `UpdateObjectAttributes` applies `CREATE_OR_UPDATE` and `DELETE` per attribute and refuses immutable attributes and the deletion of required ones (`FacetValidationException`). Simulator bounds: 10,000 objects per directory and 16 MiB of attribute values per Region (`LimitExceededException`).

An `ObjectReference` selector is `$` followed by an object identifier (also accepted in double quotes) or a path of link names that starts at the root with `/`. `#` batch references are refused with `ValidationException`, because `BatchRead` and `BatchWrite` are not served, and an object of another directory is never found.

| Rule | Answer |
| --- | --- |
| a second parent of a node | `InvalidAttachmentException` |
| a leaf node as parent | `InvalidAttachmentException` (`ValidationException` from `CreateObject`, which models no `InvalidAttachmentException`) |
| the root as child | `InvalidAttachmentException` |
| a node below itself | `InvalidAttachmentException` |
| a link name already used under the parent | `LinkNameAlreadyInUseException` |
| a chain of more than 15 links | `LimitExceededException` |
| a link name with a control character or longer than 64 UTF-8 bytes | `ValidationException` |
| `DetachObject` from a leaf node | `NotNodeException` |
| `DetachObject` of a link name that is not there | `ResourceNotFoundException` |
| `DeleteObject` of an object with a parent or children | `ObjectNotDetachedException` |
| `DeleteObject` of the root | `ValidationException` |

A leaf node may be linked to several parents and to one parent under several link names. `ListObjectChildren` lists a node's links (`NotNodeException` for a leaf). `ListObjectParents` lists each parent once with its first link, or every link with `IncludeAllLinksToEachParent` (`CannotListParentOfRootException` for the root). `ListObjectParentPaths` returns one path per link into the object whose chain of parents reaches the root, with the object identifiers from the root to the object; an object that is not attached below the root has no path. `ConsistencyLevel` is accepted and every read is serializable.

Lists page in insertion order and hold at most 30 elements, the documented maximum page size, also when `MaxResults` is larger; 30 is the default. A `NextToken` is bound to the operation, Region and request, and any other token is `InvalidNextTokenException`.

## Upgrade

The previous release stored development schemas and facets (without attributes, with any `ObjectType` and `FacetStyle`) as catalog rows. Those rows are read unchanged: their facets list no attributes, can gain attributes with `UpdateFacet` and can be published; a facet whose object type or style the simulator does not create objects from stays stored and readable. The new tables are created empty at start-up, and start-up stores no row.

## Console and SDK

Open **AWS service catalog** and select **Amazon Cloud Directory**. The panel lists the Region's directories with their state, creates a directory from a published schema, enables and disables the selected directory, and browses its object graph from the root: the children of the current path, then the facets, attributes and paths from the root of the selected child, with **Open** and **Up** to move along the path. Every list follows its `NextToken`, each section reports its own error, and a selection change aborts the load of the previous one. The **Schemas** and **Facets** tabs keep the schema and facet forms.

`test/e2e/catalog_fixtures/clouddirectory.json` runs in the catalog fixture suite (`test/e2e/aws_catalog_fixtures.py`) against the built binary with the pinned boto3: every bound operation, a participant without permissions, a second team, a restart and cleanup. `test/e2e/clouddirectory_graph.py` is a longer boto3 workflow (an org chart with a member in two units, a reader allowed only `Get*` and `List*`, a participant without permissions, a second team and Region, a restart and cleanup) that no CI step runs; run it by hand with `python3 -B test/e2e/clouddirectory_graph.py`.

## Formal model

`formal/CloudDirectoryGraph.tla` is a bounded TLA+ model of one directory with a root, three nodes and one leaf node, one link name and a path depth bound of three links. It checks that a node has at most one parent, a leaf node no children and the root no parent, that no node is below itself, that link names are unique per parent, that only live objects are linked, that the path depth stays bounded, that the graph changes only in an enabled directory, that a directory is deleted only when disabled and is then empty, and that a denied or refused request changes nothing. It measures the depth of a new link the way the handlers do, from the links stored before it. It does not model facets, attributes, schemas, pagination, Regions or the wire, and it is not a proof of the Go code.
