# Cloud Profiler v2

Issue #375. The simulator serves the four methods of `cloudprofiler.v2` from the discovery document in the pinned `google-api-python-client==2.199.0` (revision 20240624). It stores the profiles that agents or programs send and does not collect profiles itself. The base path is `/_simulator/providers/gcp/cloudprofiler/v2`.

| Method | Request | IAM permission |
| --- | --- | --- |
| [`projects.profiles.create`](https://docs.cloud.google.com/profiler/docs/reference/v2/rest/v2/projects.profiles/create) | `POST /projects/{project}/profiles` | `cloudprofiler.profiles.create` |
| [`projects.profiles.createOffline`](https://docs.cloud.google.com/profiler/docs/reference/v2/rest/v2/projects.profiles/createOffline) | `POST /projects/{project}/profiles:createOffline` | `cloudprofiler.profiles.create` |
| [`projects.profiles.list`](https://docs.cloud.google.com/profiler/docs/reference/v2/rest/v2/projects.profiles/list) | `GET /projects/{project}/profiles` | `cloudprofiler.profiles.list` |
| [`projects.profiles.patch`](https://docs.cloud.google.com/profiler/docs/reference/v2/rest/v2/projects.profiles/patch) | `PATCH /projects/{project}/profiles/{profile}` | `cloudprofiler.profiles.update` |

As in the other Google Cloud services of the simulator, the owner of the configured project holds these permissions and every other caller is refused with the missing permission in the message. `deployment.projectId` must be that project too. Google IAM roles are not evaluated. Each team has its own process and database. [Permissions](https://docs.cloud.google.com/profiler/docs/iam)

## Online mode

An agent calls `create` with its deployment and the types it supports. The answer names the type to collect and the duration: 10 seconds, or none for `HEAP` and `THREADS`. The agent then sends the same profile back with `profileBytes` through `patch`.

A deployment is its project, target and labels. It gets one session a minute for each type; the type that has waited longest comes first. When none is due, the answer is HTTP 409 `ABORTED`, and `google.rpc.RetryInfo` in `error.details` holds the time to wait. Google holds such a request open for up to about a minute first and adds some randomness. The simulator answers at once and exactly. [Profile collection](https://docs.cloud.google.com/profiler/docs/concepts-profiling#profile_collection)

`patch` changes only `profileBytes` and `labels`. Without `updateMask` it overwrites both, and other members of the body must equal the stored profile. A profile from `createOffline` cannot be updated: 400 `FAILED_PRECONDITION`. The reference states the rule but not the code. A session without a profile ends after one hour (a rule of the simulator), and `patch` then answers 404.

## Profile data

`profileBytes` is a gzip-compressed [pprof profile](https://github.com/google/pprof/blob/main/proto/profile.proto). The simulator decompresses it up to the limit below and checks the wire format, the string table, the IDs of mappings, locations and functions, every reference between them, and that each sample has one value for each sample type. It stores the bytes unchanged. It does not compare the sample types with `profileType`.

`list` returns collected profiles with `profileBytes` and `labels`, which Google's [export sample](https://docs.cloud.google.com/profiler/docs/downloading-profiles) reads from this answer. The other methods leave them out. `name` and `startTime` are output only, so `createOffline` ignores them. `startTime` is the collection time recorded in the profile. If the profile records none, it is the time when `create` or `createOffline` was called.

The newest `startTime` comes first. The reference does not document an order; this one is the simulator's choice. `nextPageToken` works only with the same `pageSize` and stays valid after a restart.

| Limit | Value |
| --- | --- |
| One profile | 1 MiB compressed, 8 MiB decompressed |
| Project | 1,024 profiles and open sessions, 64 MiB compressed; then 429 `RESOURCE_EXHAUSTED` |
| Page | `pageSize` up to 1,000 (default 1,000); a page also ends after 4 MiB of compressed profiles |
| Retention | [30 days](https://docs.cloud.google.com/profiler/quotas) after `create` or `createOffline` |
| Labels | Names of 1 to 63 lowercase letters, digits or hyphens; values up to 512 bytes; 1,024 bytes together |

The local limits for sizes and counts are not Google's quotas. The API has no method to get or delete one profile, so a full project answers 429 until its oldest profile is 30 days old, also after a restart. An agent that profiles two types every minute fills it in about nine hours; start with a new state file to empty it.

## Use

With the Python discovery client, set `api_endpoint` to the simulator's address followed by `/_simulator/providers/gcp/cloudprofiler/` and send the local token in `X-Simulator-Token`. No unmodified Google agent connects: the Go agent uses gRPC, which is not served, and the Python and Node.js agents use REST but cannot send the simulator's token.

**Google Cloud → Profiler** in the console lists the collected profiles with type, service, start time and size. The [API reference](/_simulator/docs/gcp-profiler.html) can send all four methods. Flame graphs, comparison and filters of the Google Cloud console are not implemented.
