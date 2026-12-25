# Data Studio

Issue #392 covers the [Data Studio API v1](https://developers.google.com/data-studio/integrate/api/reference) (formerly Looker Studio) over synthetic reports and data sources. The API has no method that creates an asset, so the operator supplies the assets in a file. The simulator renders no report and connects no data source.

Start the simulator with `--data-studio-assets-file assets.json`. It checks the whole file before it opens the database, and does not start with a file that has an error.

```json
{
  "user": "ana@example.com",
  "assets": [
    {
      "name": "sales-report",
      "assetType": "REPORT",
      "title": "Sales by region",
      "description": "Weekly numbers",
      "owner": "ben@example.com",
      "creator": "ben@example.com",
      "createTime": "2026-11-01T09:00:00Z",
      "updateTime": "2026-11-02T09:00:00Z",
      "permissions": {"EDITOR": {"members": ["user:ana@example.com"]}}
    }
  ]
}
```

- `user` is the Data Studio user as whom the owner of the configured project calls the API. Google offers this API only to users of a Google Workspace or Cloud Identity organization.
- An asset has the fields of the [Asset](https://developers.google.com/data-studio/integrate/api/reference/types#Asset) message. `name`, `assetType`, `title`, `owner`, `creator`, `createTime` and `updateTime` are required, and only a `REPORT` has a `description`.
- `permissions` holds the roles beside the owner, in the form of the API: `VIEWER`, `EDITOR`, and one of `LINK_VIEWER` or `LINK_EDITOR`.

The database keeps the assets with their trash state and sharing. A later start adds only assets whose name the database has never had, so a purged asset does not come back, and a changed entry of a known asset is ignored. A start without the file keeps everything. Without a file ever loaded, every method returns 403 with the reason, and the capabilities do not list the service.

## Methods

The REST base is `/_simulator/providers/gcp/datastudio/v1`. Google publishes no client library or discovery document of this API; send the documented REST requests with the simulator's token.

| Method | Result | Role |
| --- | --- | --- |
| [`GET assets:search`](https://developers.google.com/data-studio/integrate/api/reference/assets/search) | Assets of one type that the user owns, or that are shared with the user's address or domain. `includeTrashed=true` finds only assets in the trash | any |
| `DELETE assets/{name}` | Moves the asset to the trash | `EDITOR` |
| `POST assets/{name}:undelete` | Restores it from the trash | `EDITOR` |
| `POST assets:purge` | With `force: true`, deletes the named asset for good. Otherwise returns only what it would delete | `OWNER` |
| `GET assets/{name}/permissions` | Members by role, and an `etag` | `EDITOR` |
| `PATCH assets/{name}/permissions` | Replaces all roles except `OWNER`. An `etag` that is not current gives 409 `ABORTED` | `EDITOR` |
| `POST assets/{name}/permissions:addMembers` | Gives members one role other than `OWNER` | `EDITOR` |
| `POST assets/{name}/permissions:revokeAllPermissions` | Removes members from every role. The owner and the calling user stay | `EDITOR` |

An owner can do all that an editor can. The [role table](https://docs.cloud.google.com/data-studio/roles-and-permissions) of Data Studio decides who may remove, restore, delete and share. Only the owner of the configured project may call the API; everyone else gets 403. An asset out of the user's reach gives the same 404 as one that does not exist.

`title` takes words that must all occur in the title or the description, and the filters `owner:` and `creator:` with an address or `me`. The filters `from:`, `to:`, `projectNumber:` and `parentWorkspace:` return 501, because the simulator does not have those facts.

## Choices of the simulator

Google does not document these points:

- Search order is ascending, and by `id` without `orderBy`. Letter case matters in the order of titles, but not in search words.
- An asset that is shared only by link is not in search results. Its name still opens it with the role of the link.
- The members of groups are unknown, so a `group:` member gives the user of the file no access.
- A viewer does not see an asset in the trash.
- `delete` and `undelete` of an asset already in that state succeed. The times of an asset never change.
- A member that already has another role is refused with 400. Remove it first.
- An editor can remove itself with `PATCH`, and then the asset gives 404 like any other out of reach. The API has one user here, so nobody can share it again. Google documents only for `revokeAllPermissions` that the calling user stays.

## Limits

The file has at most 1 MiB and 1,000 assets, and the database at most 1,000 assets that are not purged. An asset has at most 100 members besides its owner, a title at most 1,000 and a description at most 10,000 characters. A request body has at most 64 KiB. A search takes at most 50 words and filters in `title`, and returns at most 1,000 assets per page.

There is no console page. The [API reference](/_simulator/docs/gcp-data-studio.html) sends the same requests in the browser.
