# AWS Lake Formation

The simulator stores Lake Formation's configuration for each Region of the local account `000000000000` and keeps data lake permissions on the databases and tables of the local [AWS Glue](aws-glue.md) Data Catalog. **Glue GetTable enforces them; no other operation does.** Names, members and errors come from the pinned botocore 1.41.6 model (`lakeformation` 2017-03-31). LF-tags, LF-tag expressions, data lake settings and registered Amazon S3 locations are described in [the catalog table](aws-catalog-services.md). Every other official operation returns HTTP 501 `UnknownOperationException`.

## Permissions

| Operation | IAM check | Local behavior |
| --- | --- | --- |
| [GrantPermissions](https://docs.aws.amazon.com/lake-formation/latest/APIReference/API_GrantPermissions.html) | `lakeformation:GrantPermissions` on `*`, and `glue:GetDatabase` or `glue:GetTable` on the object ([required permissions](https://docs.aws.amazon.com/lake-formation/latest/dg/required-permissions-for-grant.html)) | Adds permissions for one principal on a `Database`, one `Table` or, with `TableWildcard`, every table of a database. `PermissionsWithGrantOption` must be a subset of `Permissions`. |
| [RevokePermissions](https://docs.aws.amazon.com/lake-formation/latest/APIReference/API_RevokePermissions.html) | `lakeformation:RevokePermissions` on `*`, and the same Glue read | Removes permissions, each with its grant option, or only the grant option when `Permissions` is empty. Naming one the principal does not hold on exactly that resource fails with `InvalidInputException` and changes nothing. |
| [ListPermissions](https://docs.aws.amazon.com/lake-formation/latest/APIReference/API_ListPermissions.html) | `lakeformation:ListPermissions` on `*` | Filters by `Principal`, `Resource` and `ResourceType` (`DATABASE`, `TABLE`), 100 per page by default. A principal together with a table also returns the principal's grant on every table of the database. |

The caller must pass IAM first, then Lake Formation:

- **Read.** GetTable needs any permission on the table, held by the caller or by `IAM_ALLOWED_PRINCIPALS`, because every permission [implies DESCRIBE](https://docs.aws.amazon.com/lake-formation/latest/dg/lf-permissions-reference.html). Otherwise it fails with `AccessDeniedException`. Data lake administrators and read-only administrators can always read.
- **Grant and revoke.** The caller must be a [data lake administrator](https://docs.aws.amazon.com/lake-formation/latest/dg/implicit-permissions.html) or hold the same permissions (or `ALL`) with the grant option.
- **List.** Administrators see every grant; another caller sees only the permissions it holds itself.

## Defaults

[As AWS documents](https://docs.aws.amazon.com/lake-formation/latest/dg/change-settings.html), `IAM_ALLOWED_PRINCIPALS` holds `ALL` on existing and new objects, so IAM policies alone decide until it is revoked. Databases and tables stored by an earlier simulator version have that default without a migration.

- `CreateDatabaseDefaultPermissions` and `CreateTableDefaultPermissions` of [PutDataLakeSettings](https://docs.aws.amazon.com/lake-formation/latest/APIReference/API_PutDataLakeSettings.html) accept an empty list or `ALL` for `IAM_ALLOWED_PRINCIPALS`. They apply to databases created afterwards; a table follows the setting its database was created with.
- The creator of a database or table holds `ALL` with the grant option.
- Grants are deleted with their database or table, and one created again under the same name does not get them back.

## Limits of the simulator

- GetTables, GetDatabase, GetDatabases, Glue writes, AWS Clean Rooms and AWS Entity Resolution do not evaluate Lake Formation permissions. GetTables therefore still shows the metadata of a table GetTable refuses, and a database permission is stored and listed but refuses nobody.
- A principal is `IAM_ALLOWED_PRINCIPALS` (`ALL` only, without the grant option) or the ARN of an IAM user or role of the simulator account. Its existence is not checked. A caller matches a user or role ARN with the name of its simulator identity, and the creator is recorded as an IAM user.
- The simulator's local administrator always counts as a data lake administrator.
- Refused with `InvalidInputException`: `Condition`, `IncludeRelated`, cross-account, SAML, Organizations and `IAMPrincipals` grants, and the `TableWithColumns`, `Catalog`, `DataLocation`, `DataCellsFilter`, `LFTag`, `LFTagPolicy` and `LFTagExpression` resources. There is no column, row or cell filtering.
- One database or table keeps at most 50 grants, where a grant is one principal on one resource.
- Registered locations and LF-tags do not affect any permission, and no temporary credentials are issued.
