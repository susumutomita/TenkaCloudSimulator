# Google Cloud Run functions

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Python 3.12 functions are deployed through the Cloud Functions API v2 from a source in the local Cloud Storage, and run in the built-in interpreter: CPython 3.12 on WASI with 128 MiB of memory, without files, processes, environment variables or network of the host. No container is built and Cloud Run itself is not there.

The endpoint is `/_simulator/providers/gcp/cloudfunctions/v2/`. Names, members and states follow the discovery document of [`cloudfunctions.v2`](https://cloudfunctions.googleapis.com/$discovery/rest?version=v2), revision 20261210.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.locations.functions.create`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions/create) | `cloudfunctions.functions.create` |
| [`projects.locations.functions.get`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions/get), [`list`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions/list) | `cloudfunctions.functions.get`, `list` |
| [`projects.locations.functions.patch`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions/patch) | `cloudfunctions.functions.update` |
| [`projects.locations.functions.delete`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions/delete) | `cloudfunctions.functions.delete` |
| [`projects.locations.runtimes.list`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.runtimes/list) | None |
| `projects.locations.operations.get`, `list` | `cloudfunctions.operations.get`, `list` |
| `projects.locations.list` | `cloudfunctions.locations.list` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method and call every function. Any other identity receives `403`. The locations are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

## Deploy a function

1. Save this as `main.py` and put it at the root of a `.zip` or `.tar.gz` file:

   ```python
   import functions_framework

   @functions_framework.http
   def hello(request):
       return f"Hello {request.args.get('name', 'World')}"
   ```

2. Upload the file to a bucket of the project, with the console or the Cloud Storage API.
3. Send `POST projects/PROJECT/locations/us-central1/functions?functionId=hello`:

   ```json
   {"buildConfig": {"runtime": "python312", "entryPoint": "hello",
     "source": {"storageSource": {"bucket": "BUCKET", "object": "hello.zip"}}}}
   ```

- The simulator copies the source, so a later change of the object does not change the function. `generation` must be the one that the object has now. `sourceProvenance` shows the generation that was read.
- The function is loaded once before anything is stored. If `main.py` cannot be loaded or has no such function, the reply is `400 INVALID_ARGUMENT` with the Python error. Otherwise it is an operation that is already done. Both are choices of the simulator; the service builds the function after its reply.
- `entryPoint` is the function ID when it is not given. If `main.py` does not have it, the function named `function` is taken, as in the reference.
- `patch` changes `description`, `labels`, `buildConfig`, `serviceConfig` and `eventTrigger`, or the fields of `updateMask`. A change of `buildConfig` reads the source again. Every change of the two configurations or of `eventTrigger` makes a new `revision`.

## Call a function

The `url` of a function is `https://REGION-PROJECT.cloudfunctions.net/NAME`. The simulator serves it at `/_simulator/providers/gcp/cloudfunctions/REGION-PROJECT.cloudfunctions.net/NAME`, with any path after it. The request needs the token of the project owner.

- The function gets the method, path, query, headers and body. The tokens and cookies of the simulator, `Authorization` and the headers of the connection are removed.
- The reply keeps the status, the body and the headers `Content-Type`, `Content-Language`, `Content-Disposition`, `ETag`, `Last-Modified` and `Vary`.
- An exception is a `500` with its type and message. The service does not send them to the caller; the simulator does, because it has no Cloud Logging for functions. What the function prints is not kept.
- A function that does not answer in `timeoutSeconds` is a `504`. The time includes loading `main.py`.
- Every request starts a new interpreter, so global variables do not last. Functions run one at a time and share that turn with Batch jobs, which leaves an interpreter to Lambda. A request that does not get its turn in 10 seconds, or that finds ten others before it, is a `429`. One that has no answer after 25 seconds, with its wait, is a `504`. The same holds for `create` and `patch`, which load the function. The interpreter starts with the first run, which takes some seconds more.

## Modules for the source

No packages are installed. The simulator has its own small versions of what the [documentation](https://docs.cloud.google.com/run/docs/write-functions) uses. They are not the packages of those names.

| Module | Members |
| --- | --- |
| `functions_framework` | `http`, `cloud_event` |
| `flask` | `Request`, `Response`, `jsonify`, `make_response`, `abort` |
| The request | `method` `path` `full_path` `url` `base_url` `host` `scheme` `args` `form` `values` `cookies` `headers` `data` `json` `is_json` `mimetype` `content_type` `content_length` `query_string` `remote_addr` `get_json` `get_data`. A form is read only as `application/x-www-form-urlencoded` |
| `markupsafe` | `escape` |
| `cloudevents.http` | `CloudEvent` |

`requirements.txt` can name `functions-framework`, `flask`, `markupsafe` and `cloudevents`. Any other line is refused when the function is deployed.

A function with `@functions_framework.cloud_event` takes a CloudEvent, which a request brings in the binary mode (`ce-id`, `ce-source`, `ce-type`, `ce-specversion`) or in the structured mode (`application/cloudevents+json`). With an `eventTrigger`, the function also receives the events of a local bucket: see [Eventarc](gcp-eventarc.md#send-events-to-a-function).

The environment has the variables of `serviceConfig.environmentVariables` and `FUNCTION_TARGET`, `FUNCTION_SIGNATURE_TYPE`, `K_SERVICE`, `K_REVISION`, `K_CONFIGURATION` and `PORT`, which cannot be set.

## Limits

| Item | Limit |
| --- | --- |
| Functions | 50 |
| Source | 256 KiB, 63 files, 992 KiB expanded; only `.py` files and `requirements.txt` |
| Request | 64 KiB of body, 32 KiB of headers, 8 KiB of path and query |
| Reply | About 190 KiB |
| Environment variables | 50, 7 KiB in all |
| `timeoutSeconds` | 1 to 20, 20 without it |
| `availableMemory` | Only `128Mi` |
| `maxInstanceRequestConcurrency` | Only 1 |
| `maxInstanceCount` | Stored; there is never more than one instance |
| Operations | The newest 50 |

These limits belong to the simulator.

## What is refused

- Other runtimes, `GEN_1`, source repositories and Docker or build settings.
- Service accounts, secrets, VPC settings, CPU settings, minimum instances, Binary Authorization, `kmsKeyName` and an `ingressSettings` other than `ALLOW_ALL`.
- `serviceAccountEmail`, `pubsubTopic`, `channel` and `service` of `eventTrigger`, and events other than the ones of Cloud Storage.
- `generateUploadUrl`, `generateDownloadUrl`, the methods of the 1st gen upgrade and `detachFunction` return `501 UNIMPLEMENTED`, and so do the IAM policy methods. There is no public (`allUsers`) access.
- `filter` and `orderBy` of `list`.

A member that the simulator does not read returns `400 INVALID_ARGUMENT` with its path.

## Reference

The project owner can send the same requests from the [API reference](/_simulator/docs/gcp-functions.html). There is no console page.
