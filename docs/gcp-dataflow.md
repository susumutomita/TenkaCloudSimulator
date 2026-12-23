# Google Cloud Dataflow

Issue [#395](https://github.com/susumutomita/TenkaCloudSimulator/issues/395). A job of the classic template [Word_Count](https://github.com/GoogleCloudPlatform/DataflowTemplates/blob/main/v1/README_Word_Count.md) reads objects from the simulated Cloud Storage, counts their words and writes the counts there, for real. The states, messages and metrics of a job come from that run. The pipeline is Go code of the simulator, written after the [published source of the template](https://github.com/GoogleCloudPlatform/DataflowTemplates/blob/main/v1/src/main/java/com/google/cloud/teleport/templates/WordCount.java). There is no template file, job graph, container image or worker VM.

The endpoint is `/_simulator/providers/gcp/dataflow/v1b3/`. Names, members and states follow `dataflow.v1b3`, revision 20260807, of `google-api-python-client` 2.199.0. The [release notes](https://docs.cloud.google.com/dataflow/docs/release-notes) call the Dataflow service generally available since August 12, 2015. The [reference of the API](https://docs.cloud.google.com/dataflow/docs/reference/rest) gives no release stage for `v1b3`.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.locations.templates.launch`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.templates/launch) | `dataflow.jobs.create` |
| [`projects.locations.templates.create`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.templates/create), which `gcloud dataflow jobs run` calls | `dataflow.jobs.create` |
| [`projects.locations.jobs.list`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs/list) and [`projects.jobs.aggregated`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.jobs/aggregated) | `dataflow.jobs.list` |
| [`projects.locations.jobs.get`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs/get) | `dataflow.jobs.get` |
| [`projects.locations.jobs.update`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs/update), only to cancel | `dataflow.jobs.cancel` |
| [`projects.locations.jobs.messages.list`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs.messages/list) | `dataflow.messages.list` |
| [`projects.locations.jobs.getMetrics`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs/getMetrics) | `dataflow.metrics.get` |

The same methods without `locations` in the path are served for `us-central1` only. The permissions are those of the [permission reference](https://docs.cloud.google.com/iam/docs/roles-permissions/dataflow). The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the job. The locations are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

## Launch a job

Create a bucket and upload the input with the [Cloud Storage API](gcp-storage.md) of the simulator first. `POST projects/PROJECT/locations/us-central1/templates:launch?gcsPath=gs://dataflow-templates/latest/Word_Count` then takes:

```json
{"jobName": "count-words", "parameters": {"inputFile": "gs://texts/in/*.txt", "output": "gs://texts/out/counts"}}
```

- `gcsPath` is `gs://dataflow-templates/latest/Word_Count` or the same path in `dataflow-templates-REGION` for a location above.
- `environment` can hold `tempLocation`, which is stored but not used, and `additionalUserLabels`.
- `validateOnly=true` checks the request, starts nothing and returns `{}`. It does not look at the names of other jobs. Whether the input exists shows only when a job runs.
- If an active job of the location already has the name, the launch returns `409 ALREADY_EXISTS` with the name, ID and state of that job, whether or not the parameters differ. A job in `JOB_STATE_CANCELLING` is still active.

The last rule is a choice between sources that differ:

- The [release note of July 28, 2015](https://docs.cloud.google.com/dataflow/docs/release-notes) says that a new job with the name of an active job can no longer be created. The [upgrade guide](https://docs.cloud.google.com/dataflow/docs/guides/upgrade-guide) says that concurrent jobs with the same name are disallowed, except in automated updates of streaming jobs. A [reply of `jobs.create` that was reported to Apache Beam in 2021](https://issues.apache.org/jira/browse/BEAM-12673) is `409` with `ALREADY_EXISTS`.
- The reference of [`Job.name`](https://docs.cloud.google.com/dataflow/docs/reference/rest/v1b3/projects.locations.jobs#Job) says that the attempt returns the existing job. The simulator does not do that, because the reply would report success for a launch that never runs.

No source above shows a reply of `templates.launch` itself.

## What the job does

1. It lists the objects that match `inputFile`. `*` and `?` do not match a slash, `**` does, and `[...]` is a set of characters, as in [Apache Beam](https://github.com/apache/beam/blob/v2.68.0/sdks/java/core/src/main/java/org/apache/beam/sdk/io/FileSystemUtils.java). If none matches, the job fails with `No files matched spec`. Public buckets such as `gs://dataflow-samples` do not exist here.
2. It splits each object into lines at `\n`, `\r` or `\r\n`. A line of white space only adds to the counter `emptyLines`.
3. It takes every run of the ASCII letters `a-z` and `A-Z` and the apostrophe as a word. `Stop` and `stop` are two words, and `café` gives `caf`.
4. It writes a line `WORD: COUNT` for each word to `output-00000-of-00001` and so on. Beam leaves the order of the lines and the number of files to the runner. The simulator sorts the words and starts another file after 16 KiB. An input without words gives one empty file.

The output, the metrics and the state `JOB_STATE_DONE` are stored in one transaction, so a job is done exactly when its output is there. An object of the same name is replaced.

## States, messages and metrics

A job is `JOB_STATE_QUEUED` until its turn, then `JOB_STATE_RUNNING`, and ends as `JOB_STATE_DONE`, `JOB_STATE_FAILED` or `JOB_STATE_CANCELLED`. One job of the whole simulator runs at a time, the oldest first. In the reference `JOB_STATE_QUEUED` is the state of a job whose launch is delayed.

- `jobs.update` with `{"requestedState": "JOB_STATE_CANCELLED"}` ends a queued job at once. A running job becomes `JOB_STATE_CANCELLING`, then `JOB_STATE_CANCELLED`, and writes no output.
- A job is saved before the launch is answered, so queued work continues after a restart with `--state`. A run that a stop interrupts wrote nothing and starts again. After four interrupted runs the job fails.
- `jobs.messages.list` returns what happened, with the reason of a failure as `JOB_MESSAGE_ERROR`. `minimumImportance`, `startTime`, `endTime` and paging work.
- `jobs.getMetrics` returns the counters of a job that is done: `emptyLines` of the template with the origin `user`, `ElementCount` for the output of each step with the origin `dataflow/v1b3`, and the objects and bytes read and written with the origin `simulator`. The names of the outputs follow the steps of the template source. Any other job has no metrics.
- `jobs.list` returns summaries. `filter`, `name` and paging work.

## Limits

| Item | Limit |
| --- | --- |
| Active jobs | 25, the [quota of a project](https://docs.cloud.google.com/dataflow/quotas) |
| Stored jobs | 100. A launch removes the job that ended first; there is no method to delete a job |
| Input and output of a job | 16 MiB and 1 MiB, within the [limits of the simulated Cloud Storage](gcp-storage.md) |
| One run | 60 seconds |
| Request body, `gs://` path | 64 KiB, 1,200 bytes |

A job that goes over a limit fails with the reason and writes nothing.

## What is refused

- Another template and `dynamicTemplate`.
- Streaming jobs and what belongs to them: drain, update and `updateMask`.
- Members of `environment` for workers, networks, service accounts, encryption keys and experiments. There is nothing that they could configure.
- Compressed input, by the ending of its name. Beam would decompress it. The job fails.
- A backslash in `inputFile`.

A member that the simulator does not read returns `400 INVALID_ARGUMENT` with its path.

These methods of `v1b3` are not served and return `501 UNIMPLEMENTED`. The same holds for their forms without `locations`.

| Methods | Why |
| --- | --- |
| `jobs.create` | Its steps come from a pipeline SDK and need workers |
| `flexTemplates.launch` | It starts a container image |
| `templates.get` | There is no template file to describe |
| `jobs.getExecutionDetails`, `jobs.stages.getExecutionDetails` | They report stages and workers, which a job here does not have |
| `jobs.debug.getConfig`, `jobs.debug.getWorkerStacktraces`, `jobs.debug.sendCapture` | They debug workers |
| `jobs.workItems.lease`, `jobs.workItems.reportStatus`, `workerMessages` | Workers call them |
| `jobs.snapshot`, `jobs.snapshots.list`, `snapshots.get`, `snapshots.list`, `snapshots.delete`, `projects.deleteSnapshots` | Snapshots hold the state of a streaming job |

## Console

Select **Google Cloud → Dataflow** as the project owner. The page lists the jobs of a location, launches Word_Count from a form, and shows the state, messages and metrics of a job. **Cancel job** uses `jobs.update`. The page does not refresh by itself; choose **Refresh**. The [API reference](/_simulator/docs/gcp-dataflow.html) can send the same requests.
