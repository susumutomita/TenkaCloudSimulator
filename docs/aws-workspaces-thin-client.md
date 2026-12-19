# Amazon WorkSpaces Thin Client

The simulator stores WorkSpaces Thin Client environments in the team's SQLite database and issues each a local activation code. **No device can register.** A device registers only when physical WorkSpaces Thin Client hardware is activated with an environment's activation code; the simulator has no such hardware and does not invent devices. Device and software set operations stay refused, so issue #145 is only partly met: its device registration lifecycle is not implemented.

The decisions below come from the pinned botocore 1.41.6 model (`workspaces-thin-client` 2023-08-22), the [API reference](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/Welcome.html) pages Environment, CreateEnvironment, UpdateEnvironment, DeleteEnvironment, ListEnvironments and DeregisterDevice, the [administrator guide](https://docs.aws.amazon.com/workspaces-thin-client/latest/ag/what-is-thin-client.html) pages "Devices", "Deleting an environment", "Step 1: Enter your environment details" and "Step 3: Send the activation code to your device users", the [end of support page](https://docs.aws.amazon.com/workspaces-thin-client/latest/ag/workspacesthinclient-end-of-support.html) and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/thinclient/thinclient.json), all read on 2026-12-11. The AWS General Reference endpoint page and a service quotas page for the service could not be read; anything that depends on them is marked unverified.

## End of support

The end of support page says: AWS ends support for Amazon WorkSpaces Thin Client on March 31, 2027, and the service no longer accepts new customers beginning April 20, 2026. Existing customers can keep using it until March 31, 2027. The simulator does not change its behaviour at either date; the API reference documents no error for requests after the end of support.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Environments | CreateEnvironment, GetEnvironment, ListEnvironments, UpdateEnvironment, DeleteEnvironment | Stored configuration with an ID of nine lowercase letters and digits and an ARN `environment/<id>`. CreateEnvironment answers HTTP 201 and issues an `activationCode` of the documented pattern `[a-z]{2}[a-z0-9]{6}`, drawn at random; no device can use it. `registeredDevicesCount` stays 0 and `softwareSetComplianceStatus` stays `NO_REGISTERED_DEVICES`. UpdateEnvironment changes only the members it sends and keeps the activation code. ListEnvironments pages with `maxResults` 1 to 50 (the model's range) and `nextToken`. |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on environment ARNs of the Region. An ARN of another Region answers `ResourceNotFoundException`. |
| Devices and software sets | GetDevice, ListDevices, UpdateDevice, DeregisterDevice, DeleteDevice, GetSoftwareSet, ListSoftwareSets, UpdateSoftwareSet | HTTP 501 `UnknownOperationException`. Devices exist only when hardware registers, and software sets are AWS-published device software releases; the simulator has neither. |

## Validation

- `desktopArn` must be a WorkSpaces directory (`workspaces`, `directory/`), WorkSpaces Applications stack (`appstream`, `stack/`) or WorkSpaces Secure Browser portal (`workspaces-web`, `portal/`) ARN; `desktopType` is derived from it. The desktop is neither looked up nor contacted. `desktopEndpoint` is documented as only for WorkSpaces Applications; it is accepted and stored for every desktop type.
- `desiredSoftwareSetId` and `softwareSetUpdateMode` `USE_DESIRED` answer `ResourceNotFoundException`, because no software set exists. `kmsKeyArn` is stored without resolving the key.
- A `CUSTOM` maintenance window needs its start and end hours and minutes.
- Environment names follow the model pattern `$|^[0-9\p{IsAlphabetic}+:,.@'" -][0-9\p{IsAlphabetic}+=:,.@'" -]*`, up to 64 characters: empty, or letters (Unicode letters, letter numbers and other alphabetic characters), digits, spaces and `+:,.@'"-`, with `=` allowed after the first character. RE2 cannot compile `\p{IsAlphabetic}`, so the simulator checks the classes itself.
- `deviceCreationTags` keys follow `(?!aws:)[A-Za-z0-9 _=@:.+-/]+`: no `aws:` prefix, and only letters, digits, space, `_=@:` and the range `+` to `/` (`+,-./`). RE2 cannot compile the lookahead, so the simulator checks it itself. Values follow `[A-Za-z0-9 _=@:.+-/]+`; at most 50 entries.
- Resource tag keys that begin with `aws:` are refused on CreateEnvironment and TagResource. The pinned TagsMap has no key pattern, but the Tagging AWS Resources guide ("Best practices and strategies") says tags that begin with `aws:` are reserved for AWS use and cannot be edited or deleted. Tag keys are case sensitive, so the check matches the prefix as written; `AWS:k` is accepted (unverified). A stored key with the prefix can still be removed with UntagResource.
- U+0000 is refused in every string member, because SQLite text functions stop at it and no pattern of the model asks for it.

Refusals answer HTTP 400 `ValidationException` and change nothing.

## Client tokens

CreateEnvironment and DeleteEnvironment record their `clientToken` for 24 hours, per Region. A retry with the same token and parameters answers the first result: the same environment for a create, and HTTP 204 again for a delete of an environment the token already deleted. The same token with different parameters answers HTTP 409 `ConflictException`. The API reference calls that error IdempotentParameterMismatch, but the pinned model declares no such exception for these operations. When the simulator-wide budget of recorded tokens is full, a delete with a token answers `ThrottlingException` and deletes nothing. The SDKs generate a token when the caller gives none.

## Authorization and errors

Every operation checks the actions the service authorization reference lists as its authorized actions, before reading or changing anything. For every operation except CreateEnvironment and UpdateEnvironment that is only `thinclient:<Operation>`. CreateEnvironment and ListEnvironments are authorized on `*`, because the reference lists no resource type for them. The other environment operations are authorized on the environment ARN, also when the environment does not exist. The reference lists `thinclient:TagResource` as a second authorized action of CreateEnvironment and UpdateEnvironment. The simulator checks it on the environment ARN, after the operation's own action, when the request sets tags: non-empty `tags` or `deviceCreationTags` on CreateEnvironment, and non-empty `deviceCreationTags` on UpdateEnvironment, which cannot change resource tags. A request that sets neither needs only its own action. The reference does not say when TagResource applies, so this reading is the simulator's (unverified). A denied request answers HTTP 403 `AccessDeniedException` and changes nothing. Tag condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) are not evaluated. A missing environment answers HTTP 404 `ResourceNotFoundException`.

DeleteEnvironment would answer `ConflictException` for an environment with registered devices, as the administrator guide says such an environment cannot be deleted. No environment can have a registered device in the simulator.

## Regions and limits

The service answers only in the Regions of the pinned botocore endpoint data (ap-south-1, ca-central-1, eu-central-1, eu-west-1, eu-west-2, us-east-1 and us-west-2). Of the simulator's Regions, that is us-east-1, us-west-2 and eu-west-1. In ap-northeast-1, callers can still list, read and delete environments saved by earlier versions. An empty list and other operations return HTTP 400 `ValidationException` naming the Region. Each Region keeps its own environments and client tokens. The limit of 50 environments per Region is a simulator choice, not a documented quota (unverified). It answers `ServiceQuotaExceededException`.

SDK clients must disable host-prefix injection (botocore `inject_host_prefix=False`), because the official `api.` host prefix cannot address the loopback endpoint.

## Console and clients

The catalog page for Amazon WorkSpaces Thin Client lists environments with their ID, desktop type, activation code, software update mode and creation time. It reads every page of ListEnvironments and deletes the selected environment with a fresh client token. Creating and editing go through the generic catalog forms. The embedded API reference documents the same operations.

`test/e2e/thinclient_environments.py` drives the workflow with boto3 and the console against `dist/tenkacloud-simulator`, including a restart, a participant identity policy and a Region without an endpoint. No CI step runs it; run it by hand. Chromium refuses its sandbox for root, so run it as an unprivileged user, with `CHROMIUM_EXECUTABLE` pointing at the preinstalled browser. The catalog fixture `test/e2e/catalog_fixtures/workspaces-thin-client.json` runs with the other fixtures.

## Formal model

`formal/ThinClientEnvironments.tla` checks, for two Regions, two environment IDs and one client token, that every live environment has an activation code, that a replayed create answers the environment its token created, that refused, replayed and not-found requests change nothing, that a recorded delete token names an environment that is gone, and that a request changes only its own Region. It is a bounded model, not a proof of the implementation.
