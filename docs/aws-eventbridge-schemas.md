# Amazon EventBridge Schemas

Custom schema registries, their schemas and every version of a schema are stored in the team's SQLite database. 16 operations of the pinned model (`schemas` 2019-12-02, botocore 1.41.6) are served. State belongs to one Region of the local account `000000000000` and survives a restart.

## Operations

The IAM action has the name of the operation. Creating a registry or a schema with tags also needs `schemas:TagResource`.

| Operation | Resource |
| --- | --- |
| [CreateRegistry, DescribeRegistry, UpdateRegistry, DeleteRegistry](https://docs.aws.amazon.com/eventbridge/latest/schema-reference/v1-registries-name-registryname.html) | `registry/{registry}` |
| [ListRegistries](https://docs.aws.amazon.com/eventbridge/latest/schema-reference/v1-registries.html) | `registry/*` |
| [CreateSchema, DescribeSchema, UpdateSchema, DeleteSchema](https://docs.aws.amazon.com/eventbridge/latest/schema-reference/v1-registries-name-registryname-schemas-name-schemaname.html), ListSchemaVersions, DeleteSchemaVersion | `schema/{registry}/{schema}` |
| ListSchemas, SearchSchemas | `schema/{registry}/*` |
| TagResource, UntagResource, ListTagsForResource | the registry or the schema |

## Versions

- CreateSchema stores version 1. UpdateSchema stores the next version when the content or the type changes, and only edits the description otherwise.
- DescribeSchema returns the current version, or the one that `SchemaVersion` names.
- DeleteSchemaVersion of the current version makes the newest remaining one current. A number is not used again.
- DeleteSchema deletes every version. DeleteRegistry is refused while the registry has schemas.

## Limits

| Limit | Value |
| --- | --- |
| Registries per Region, schemas per registry, versions per schema | 10, 100 and 100, the [default quotas](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-quota.html) |
| Size of a schema | 64 KiB with its metadata and version list; the API allows 100000 characters |
| `Content` | One JSON object; for `OpenApi3` its `openapi` member must name a 3.x version. It is not checked further against either specification. |

## Not implemented

- Discoverers, GetDiscoveredSchema, code bindings, ExportSchema and resource policies return HTTP 501.
- The registries that AWS provides (`aws.events` and `discovered-schemas`): ListRegistries with the scope `AWS` is refused.
- No event is validated against a schema.

## Decisions that are not sourced from an official page

- Identical content makes no new version, and the only version of a schema cannot be deleted.
- A registry with schemas cannot be deleted.
- Registry names have at most 64 of `0-9 A-Z a-z . _ -`, schema names at most 385 of the same characters and `@`.
- SearchSchemas returns a schema when every keyword occurs in its name, its description or its current content, without regard to case.
