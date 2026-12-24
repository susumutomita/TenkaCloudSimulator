# Amazon WorkSpaces Thin Client

The simulator stores WorkSpaces Thin Client environments and devices in the team's SQLite database and issues each environment a local activation code. In AWS a device registers when its user enters that code on WorkSpaces Thin Client hardware. **The simulator has no such hardware.** Its operator registers synthetic devices through a control that is not an AWS API. The official operations then read, update, deregister and delete them. Software set operations are refused.

The decisions below come from the pinned botocore 1.41.6 model (`workspaces-thin-client` 2023-08-22), the [API reference](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/Welcome.html) pages Environment, Device and of every operation below, the [administrator guide](https://docs.aws.amazon.com/workspaces-thin-client/latest/ag/what-is-thin-client.html) pages "Devices" and its subpages, "Using tags", "Deleting an environment", "Step 1: Enter your environment details" and "Step 3: Send the activation code to your device users", the [end of support page](https://docs.aws.amazon.com/workspaces-thin-client/latest/ag/workspacesthinclient-end-of-support.html) and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/thinclient/thinclient.json), read on 2026-12-11 and, for devices, on 2026-12-23. The AWS General Reference endpoint page and a service quotas page for the service could not be read; anything that depends on them is marked unverified.

## End of support

The end of support page says: AWS ends support for Amazon WorkSpaces Thin Client on March 31, 2027, and the service no longer accepts new customers beginning April 20, 2026. Existing customers can keep using it until March 31, 2027. The simulator does not change its behaviour at either date; the API reference documents no error for requests after the end of support.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Environments | [CreateEnvironment](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_CreateEnvironment.html), [GetEnvironment](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_GetEnvironment.html), [ListEnvironments](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_ListEnvironments.html), [UpdateEnvironment](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_UpdateEnvironment.html), [DeleteEnvironment](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_DeleteEnvironment.html) | Stored configuration with an ID of nine lowercase letters and digits and an ARN `environment/<id>`. CreateEnvironment answers HTTP 201 and issues an `activationCode` of the documented pattern `[a-z]{2}[a-z0-9]{6}`, drawn at random. GetEnvironment counts the `REGISTERED` devices in `registeredDevicesCount`. `softwareSetComplianceStatus` is `NO_REGISTERED_DEVICES` without one and absent otherwise, because no device reports its software. UpdateEnvironment changes only the members it sends and keeps the activation code. ListEnvironments pages with `maxResults` 1 to 50 (the model's range) and `nextToken`. |
| Devices | [GetDevice](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_GetDevice.html), [ListDevices](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_ListDevices.html), [UpdateDevice](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_UpdateDevice.html), [DeregisterDevice](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_DeregisterDevice.html), [DeleteDevice](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_DeleteDevice.html) | Stored records of synthetic devices with an ID of 24 letters and digits and an ARN `device/<id>`; see "Devices". UpdateDevice changes `name` and `softwareSetUpdateSchedule`. ListDevices pages like ListEnvironments. |
| Tags | [TagResource](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_ListTagsForResource.html) | Work on environment and device ARNs of the Region. An ARN of another Region answers `ResourceNotFoundException`. |
| Software sets | [GetSoftwareSet](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_GetSoftwareSet.html), [ListSoftwareSets](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_ListSoftwareSets.html), [UpdateSoftwareSet](https://docs.aws.amazon.com/workspaces-thin-client/latest/api/API_UpdateSoftwareSet.html) | HTTP 501 `UnknownOperationException`. Software sets are software releases that AWS publishes. The administrator guide lists their versions and dates, but not their IDs, components or end of support, so the simulator would have to invent them. |

## Devices

Two operator controls stand in for the hardware. Only the team operator acting as the administrator may call them. A participant token, an operator who selected a participant identity and a console session get HTTP 403. Each takes one strict JSON object and answers `{"id", "arn", "environmentId", "status"}`.

| Control | Body | Effect |
| --- | --- | --- |
| `POST /_simulator/v1/thinclient/devices` | `{"activationCode": "ab12cd34", "serialNumber": "SYN-0001", "model": "TC-1"}` | Registers a synthetic device in the environment that has the code. The serial number, and the optional model, are 1 to 64 letters, digits, spaces, dots, underscores or hyphens. An unknown code answers 404, and a serial number that a stored device already has 409. |
| `POST /_simulator/v1/thinclient/resets` | `{"deviceId": "<id>"}` | Reports that a `DEREGISTERING` device has reset itself. In any other status it answers 409. |

| Status | Reached by | Then |
| --- | --- | --- |
| `REGISTERED` | Registration by the operator | DeregisterDevice. DeleteDevice answers `ConflictException`. |
| `DEREGISTERING` | DeregisterDevice (HTTP 202) | The operator's reset control, or DeleteDevice. |
| `DEREGISTERED`, `ARCHIVED` | The reset control, as `targetDeviceStatus` asked; `DEREGISTERED` when it was omitted | DeleteDevice. |

- A new device takes the environment's `deviceCreationTags` as its tags, as the guide's tagging page describes.
- A synthetic device never connects. `lastConnectedAt`, `lastPostureAt`, `lastUserId`, `kmsKeyArn`, `softwareSetUpdateStatus` and the current and pending software set members are absent, and `softwareSetComplianceStatus` is `NONE`.
- The guide allows deleting a deregistering or deregistered device on its "Devices" page, and a deregistered or archived one on its "Summary" page. The simulator allows all three.
- Deregistering a device that is not `REGISTERED` answers `ConflictException`. The reference does not describe this case (unverified).
- DeleteEnvironment answers `ConflictException` while a device of any status is stored in the environment. The guide says: "First, you must deregister and delete all devices in an environment."

## Validation

- `desktopArn` must be a WorkSpaces directory (`workspaces`, `directory/`), WorkSpaces Applications stack (`appstream`, `stack/`) or WorkSpaces Secure Browser portal (`workspaces-web`, `portal/`) ARN; `desktopType` is derived from it. The desktop is neither looked up nor contacted. `desktopEndpoint` is documented as only for WorkSpaces Applications; it is accepted and stored for every desktop type.
- `desiredSoftwareSetId` (also on UpdateDevice) and `softwareSetUpdateMode` `USE_DESIRED` answer `ResourceNotFoundException`, because no software set exists. `kmsKeyArn` is stored without resolving the key.
- A `CUSTOM` maintenance window needs its start and end hours and minutes.
- Environment names follow the model pattern `$|^[0-9\p{IsAlphabetic}+:,.@'" -][0-9\p{IsAlphabetic}+=:,.@'" -]*`, up to 64 characters: empty, or letters (Unicode letters, letter numbers and other alphabetic characters), digits, spaces and `+:,.@'"-`, with `=` allowed after the first character. Device names follow the same pattern without `=`. RE2 cannot compile `\p{IsAlphabetic}`, so the simulator checks the classes itself.
- `deviceCreationTags` keys follow `(?!aws:)[A-Za-z0-9 _=@:.+-/]+`: no `aws:` prefix, and only letters, digits, space, `_=@:` and the range `+` to `/` (`+,-./`). RE2 cannot compile the lookahead, so the simulator checks it itself. Values follow `[A-Za-z0-9 _=@:.+-/]+`; at most 50 entries.
- Resource tag keys that begin with `aws:` are refused on CreateEnvironment and TagResource. The pinned TagsMap has no key pattern, but the Tagging AWS Resources guide ("Best practices and strategies") says tags that begin with `aws:` are reserved for AWS use and cannot be edited or deleted. Tag keys are case sensitive, so the check matches the prefix as written; `AWS:k` is accepted (unverified). A stored key with the prefix can still be removed with UntagResource.
- U+0000 is refused in every string member, because SQLite text functions stop at it and no pattern of the model asks for it.

Refusals answer HTTP 400 `ValidationException` and change nothing.

## Client tokens

CreateEnvironment, DeleteEnvironment, DeregisterDevice and DeleteDevice record their `clientToken` for 24 hours, per Region. A retry with the same token and parameters answers the first result: the same environment for a create, and success again for a delete or deregistration that the token already made. The same token with different parameters answers HTTP 409 `ConflictException`. The API reference calls that error IdempotentParameterMismatch, but the pinned model declares no such exception for these operations. When the simulator-wide budget of recorded tokens is full, a delete or deregistration with a token answers `ThrottlingException` and changes nothing. The SDKs generate a token when the caller gives none.

## Authorization and errors

Every operation checks the actions the service authorization reference lists as its authorized actions, before reading or changing anything. For every operation except CreateEnvironment and UpdateEnvironment that is only `thinclient:<Operation>`. CreateEnvironment, ListEnvironments and ListDevices are authorized on `*`, because the reference lists no resource type for them. The other operations are authorized on the environment or device ARN, also when the resource does not exist. The reference lists `thinclient:TagResource` as a second authorized action of CreateEnvironment and UpdateEnvironment. The simulator checks it on the environment ARN, after the operation's own action, when the request sets tags: non-empty `tags` or `deviceCreationTags` on CreateEnvironment, and non-empty `deviceCreationTags` on UpdateEnvironment, which cannot change resource tags. A request that sets neither needs only its own action. The reference does not say when TagResource applies, so this reading is the simulator's (unverified). A denied request answers HTTP 403 `AccessDeniedException` and changes nothing. Tag condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) are not evaluated. A missing environment or device answers HTTP 404 `ResourceNotFoundException`.

## Regions and limits

The service answers only in the Regions of the pinned botocore endpoint data (ap-south-1, ca-central-1, eu-central-1, eu-west-1, eu-west-2, us-east-1 and us-west-2). Of the simulator's Regions, that is us-east-1, us-west-2 and eu-west-1. In ap-northeast-1, callers can still list, read and delete environments saved by earlier versions. An empty list and other operations return HTTP 400 `ValidationException` naming the Region. A device belongs to the Region of its environment. Each Region keeps its own client tokens. The limits of 50 environments and 100 devices per Region are simulator choices, not documented quotas (unverified). CreateEnvironment beyond the limit answers `ServiceQuotaExceededException`, and the registration control 409.

SDK clients must disable host-prefix injection (botocore `inject_host_prefix=False`), because the official `api.` host prefix cannot address the loopback endpoint.

## Console and clients

The catalog page for Amazon WorkSpaces Thin Client lists environments with their ID, desktop type, activation code, software update mode and creation time. It reads every page of ListEnvironments and deletes the selected environment with a fresh client token. Creating and editing go through the generic catalog forms, which also list, edit and delete devices. Deregistering goes through the API reference or an SDK. The embedded API reference documents the same operations.

`test/e2e/thinclient_environments.py` drives the workflow with boto3 and the console against `dist/tenkacloud-simulator`, including a restart, a participant identity policy and a Region without an endpoint. No CI step runs it; run it by hand. Chromium refuses its sandbox for root, so run it as an unprivileged user, with `CHROMIUM_EXECUTABLE` pointing at the preinstalled browser. The catalog fixture `test/e2e/catalog_fixtures/workspaces-thin-client.json` runs with the other fixtures.

## Formal model

`formal/ThinClientEnvironments.tla` checks, for two Regions, two environment IDs and one client token, that every live environment has an activation code, that a replayed create answers the environment its token created, that refused, replayed and not-found requests change nothing, that a recorded delete token names an environment that is gone, and that a request changes only its own Region. Devices are not in the model. It is a bounded model, not a proof of the implementation.
