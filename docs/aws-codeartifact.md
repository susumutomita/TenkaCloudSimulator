# AWS CodeArtifact generic packages

The local account `000000000000` stores CodeArtifact domains, repositories and generic package versions in the team's SQLite database. Twenty-three of the 48 operations of the pinned REST JSON model are bound, and every other operation returns HTTP 501 `UnknownOperationException`. Everything belongs to the Region that signed the request and survives a restart. Nothing is sent to AWS and no package is fetched from a public registry. [AWS CodeArtifact User Guide](https://docs.aws.amazon.com/codeartifact/latest/ug/welcome.html)

| Data | Operations | Local state |
| --- | --- | --- |
| Domain | CreateDomain, DescribeDomain, ListDomains, DeleteDomain | A domain holds repositories; it cannot be deleted while it has one. `DescribeDomain` reports `repositoryCount` and `assetSizeBytes` computed from the stored repositories and assets. The encryption key is stored without being resolved. |
| Repository | CreateRepository, DescribeRepository, ListRepositoriesInDomain, UpdateRepository, DeleteRepository | Deleting a repository deletes its packages, versions and assets in the same transaction. `upstreams` are refused. |
| Package | ListPackages, DescribePackage, DeletePackage | Only generic packages exist, so a package is identified by a required namespace and a name. A package exists while it has a version; deleting its last version removes it. |
| Package version | PublishPackageVersion, DescribePackageVersion, ListPackageVersions, UpdatePackageVersionsStatus, DeletePackageVersions, DisposePackageVersions | See the status rules below. |
| Asset | GetPackageVersionAsset, ListPackageVersionAssets | The bytes are stored as uploaded and returned unchanged. |
| Tags | TagResource, UntagResource, ListTagsForResource | On domains and repositories. |

## Publish and read an asset

`PublishPackageVersion` accepts only `format` `generic` and requires a `namespace`, as the model's documentation does for generic packages. The asset is the request body. The `x-amz-content-sha256` header, which the SDK sends from `assetSHA256`, must equal the SHA-256 of the body; otherwise the call is refused with `ValidationException` and stores nothing. The response reports the asset's size and its MD5, SHA-1, SHA-256 and SHA-512 hashes, computed from the stored bytes. [Publishing generic packages](https://docs.aws.amazon.com/codeartifact/latest/ug/publishing-using-generic-packages.html)

Republishing follows the user guide: an asset that already exists with identical content succeeds without change (the operation is idempotent), and the same asset name with different content is `ConflictException` (HTTP 409). With the `unfinished` flag a version stays `Unfinished` and takes more assets; the call without the flag makes it `Published`, and no asset can be added after that (`ConflictException`). A `Disposed` version cannot be published again until it is deleted.

`GetPackageVersionAsset` returns exactly the stored bytes as `application/octet-stream`, with `X-AssetName`, `X-PackageVersion` and `X-PackageVersionRevision`. A `packageVersionRevision` that is not the current revision is `ResourceNotFoundException`.

## Version status

| Status | Assets downloadable | How it is reached |
| --- | --- | --- |
| `Published` | yes | Publish without `unfinished`, or UpdatePackageVersionsStatus |
| `Unfinished` | no (`ConflictException`, an unverified simulator choice) | Publish with `unfinished` |
| `Unlisted` | yes | UpdatePackageVersionsStatus |
| `Archived` | no (`ConflictException`) | UpdatePackageVersionsStatus |
| `Disposed` | no, the assets are deleted | DisposePackageVersions |

`UpdatePackageVersionsStatus` accepts the target statuses `Archived`, `Published` and `Unlisted` that the API documents. A version moves freely among these three, only an `Unfinished` version can become `Published`, and a `Disposed` version cannot change status. Dispose deletes the assets and keeps the version listed as `Disposed`. `DeletePackageVersions` removes the version, which can then be published again; the response reports the status `Deleted` and the deleted version is not listed afterwards. [Package version status](https://docs.aws.amazon.com/codeartifact/latest/ug/packages-overview.html#package-version-status)

The three batch operations take up to 100 versions and run as one transaction. They are all or nothing, as the user guide documents for status updates ([Update package version status](https://docs.aws.amazon.com/codeartifact/latest/ug/update-package-version-status.html)): when any version cannot change, no version changes. Each version that cannot change is reported in `failedVersions` with `NOT_FOUND` (it does not exist), `MISMATCHED_REVISION` (a `versionRevisions` entry is not the current revision), `MISMATCHED_STATUS` (`expectedStatus` is not the current status) or `NOT_ALLOWED` (a transition the rules above do not allow), and every other listed version is reported with `SKIPPED` and is left unchanged. `successfulVersions` is then empty. The guide says all-or-nothing is not guaranteed by the API contract, and it describes it for status updates only: applying it to dispose and delete is an assumption. The other modeled code, `ALREADY_EXISTS`, is never returned. `versionRevisions` may name only versions that `versions` lists; anything else is `ValidationException`. It does not have to name every listed version: a listed version without a `versionRevisions` entry changes without a revision check, so `versions` `["0", "1"]` with `versionRevisions` `{"0": <current revision>}` changes both. The guide says the versions passed to `versionRevisions` must be the same as those passed to `versions`; how the service answers when they differ is unverified. A revision is an opaque 32-character string that names the set of assets: publishing a new asset changes it, and a status change does not. Disposing a version also gives it a new revision. That is a simulator choice and unverified: the guide's dispose example returns the revision the version had before.

## Lists

`ListPackages` filters by `format`, `namespace` prefix and `packagePrefix` and refuses the `publish` and `upstream` filters, because no package has an origin configuration. `ListPackageVersions` filters by `status` and `originType` (every version is `INTERNAL`, so the other origin types match nothing) and refuses `Deleted`. `ListPackageVersionAssets` lists one version's assets. All three follow `maxResults` (1 to 1,000) and `nextToken`; a token continues only the listing it came from. Packages and assets are listed in creation order and versions newest published first. `sortBy` accepts only `PUBLISHED_TIME`, the one value the model lists, and the order is the same with or without it. The documentation states neither a default page size nor a sort order or direction: 100 and these orders are simulator choices. Only members the stored data can support are returned: `originConfiguration`, `displayName`, `summary`, `homePage`, `sourceCodeRepository`, `licenses` and `defaultDisplayVersion` are omitted.

## Limits

These are simulator limits, not AWS quotas (AWS allows 5 GB per asset and 350 assets per version [CodeArtifact quotas](https://docs.aws.amazon.com/codeartifact/latest/ug/service-limits.html)). A request beyond one is refused with `ServiceQuotaExceededException` (an asset over the size limit with `ValidationException`) and changes nothing.

| Limit | Value |
| --- | --- |
| Asset size | at most 4 MiB |
| Assets per version | 20 |
| Versions per package | 50 |
| Packages per repository | 50 |
| Assets per Region | 32 MiB |

A request body of up to 4 MiB is read into memory before the request is authorized, so memory use grows with the number of in-flight uploads.

## Permissions

Package operations are authorized as `codeartifact:<Operation>` on the package ARN `arn:aws:codeartifact:<region>:000000000000:package/<domain>/<repository>/generic/<namespace>/<package>`, and `ListPackages` on the repository ARN, before anything is looked up. A denied caller receives HTTP 403 `AccessDeniedException` whether or not the repository, package or version exists, and the request changes nothing. [IAM actions and resource types](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awscodeartifact.html) `domainOwner` must be the simulator account.

Domain and repository permissions policies are neither stored nor evaluated: their operations return HTTP 501. Only the caller's identity policies decide access.

## Console

Open **AWS service catalog**, select **AWS CodeArtifact**, and open a repository. **Packages** lists the generic packages with `ListPackages`, following every page, and **Show versions** lists a package's versions with `ListPackageVersions` and their status and revision. The panel is read only; publish and download with an SDK.

## Not included

- `GetRepositoryEndpoint` and `GetAuthorizationToken` return 501, because the simulator serves no npm, PyPI, Maven or other package manager endpoint. A token or endpoint that leads nowhere is not returned.
- Upstream repositories and external connections are refused (`AssociateExternalConnection` returns 501), so nothing is resolved through an upstream and nothing is fetched from a public registry.
- Package formats other than generic cannot be published, so they do not exist.
- `CopyPackageVersions`, package dependencies and readmes, package origin configuration, package groups, `ListRepositories` across domains and domain and repository permissions policies return 501.

The documentation does not fix every behavior. These local choices have not been compared with a live AWS account: that an `Unfinished` version cannot be downloaded, `ConflictException` for downloading an `Archived` version, `ResourceNotFoundException` for a stale revision, `NOT_ALLOWED` for a disposed or repeated dispose and for leaving `Unfinished` other than to `Published`, a status update to the current status succeeding without a new revision, a status change keeping the revision (the guide's samples keep it; the exact rule is not stated), disposing an `Unfinished` version, `UpdatePackageVersionsStatus` refusing `expectedStatus` `Disposed` (its reference does not list it), the all-or-nothing batch rule for dispose and delete, a package disappearing with its last version, the 32-character revision form, the list orders and the default page size, and the error text.
