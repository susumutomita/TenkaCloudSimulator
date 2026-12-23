# AWS Elemental MediaConvert

The simulator serves queues, presets, job templates, the account policy and jobs of MediaConvert (`mediaconvert`, rest-json, paths under `/2017-08-29/`) from the pinned botocore 1.41.6 model. A job really converts audio, in Go and without a codec library: one PCM WAV object of the local Amazon S3 becomes up to four WAV objects. Nothing else is transcoded. Issue: #221.

## Job operations

| Operation | IAM check | Local behaviour |
| --- | --- | --- |
| [CreateJob](https://docs.aws.amazon.com/mediaconvert/latest/apireference/jobs.html) | `iam:PassRole` on `Role`; `mediaconvert:CreateJob` on the queue and on every job template and preset the job names | Checks every setting, stores the job as `SUBMITTED` and returns. `Queue`, `JobTemplate` and `Preset` take a name or an ARN of the Region; the default is the queue `Default`. |
| [GetJob](https://docs.aws.amazon.com/mediaconvert/latest/apireference/jobs-id.html) | `mediaconvert:GetJob` on the job | Returns the job as it is now. |
| [ListJobs](https://docs.aws.amazon.com/mediaconvert/latest/apireference/jobs.html), [SearchJobs](https://docs.aws.amazon.com/mediaconvert/latest/apireference/search.html) | the operation on the queue of the filter, else on `queues/*` | Newest first unless `Order` is `ASCENDING`, 20 jobs a page. Filters `Status` and `Queue`, and in SearchJobs `InputFile` (a part of the input location). |
| [CancelJob](https://docs.aws.amazon.com/mediaconvert/latest/apireference/jobs-id.html) | `mediaconvert:CancelJob` on the job | A `SUBMITTED` or `PROGRESSING` job becomes `CANCELED` and writes nothing. A job that has ended answers `ConflictException`. |

The actions and resource types are those of the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awselementalmediaconvert.html). The operations that existed before need no more permissions than they did. A second CreateJob with the same `ClientRequestToken` [within one minute](https://docs.aws.amazon.com/mediaconvert/latest/apireference/idempotency.html) returns the first job; with other settings it answers `ConflictException`, which AWS does not document.

## How a job runs

- `SUBMITTED` → `PROGRESSING` → `COMPLETE` or `ERROR`, or `CANCELED`. One job runs at a time in the whole simulator: the highest `Priority` first, then the order of submission. `ConcurrentJobs` has no effect.
- A `PAUSED` queue [holds its jobs back](https://docs.aws.amazon.com/mediaconvert/latest/ug/updating-queue-status.html); a job that already runs is finished. A queue with unprocessed jobs [cannot be deleted](https://docs.aws.amazon.com/mediaconvert/latest/ug/deleting-a-queue.html). Every Region has the `SYSTEM` queue `Default`, which cannot be changed or deleted.
- The job acts as its `Role`, which must exist, trust `mediaconvert.amazonaws.com` without a condition and allow `s3:GetObject` on the input and `s3:PutObject` on every output. This is decided when the job runs, and again when it writes.
- The input and the output buckets must be in the Region of the job.
- All outputs of a job are written together or not at all. An existing object at the location is overwritten, or gets a new version in a versioned bucket.
- A job that the end of the simulator interrupts has written nothing and starts again with the next start; `RetryCount` counts this. After three attempts that did not finish it ends in `ERROR` 1999.
- `Timing`, `OutputGroupDetails` (`DurationInMs`) and `JobPercentComplete` (100, only on `COMPLETE`) are reported when they are known. MediaConvert has [no progress for audio-only outputs](https://docs.aws.amazon.com/mediaconvert/latest/ug/feature-limitations-for-audio-only.html); `CurrentPhase` and `Warnings` are never reported.

## Conversion

- Input: RIFF/WAVE with integer PCM of 8, 16, 24 or 32 bits, mono or stereo, as `WAVE_FORMAT_PCM` or as `WAVE_FORMAT_EXTENSIBLE` with the PCM subformat. Other chunks before the audio are skipped, with the pad byte after an odd size. The size in the RIFF header is not used.
- Output: `ContainerSettings.Container` `RAW` and `Codec` `WAV`, the setting for a [WAV file](https://docs.aws.amazon.com/mediaconvert/latest/ug/reference-codecs-containers.html). `Format` `RIFF` (default) or `EXTENSIBLE`; `BitDepth` 16 or 24; `Channels` 1 or 2; `SampleRate` of the input. The reference names no defaults for the last three. Here an omitted value is the one of the input; for the bit depth 8-bit input becomes 16 bits and 32-bit input 24.
- Samples (the simulator's rule; AWS publishes none): more bits multiply by a power of two, which is exact. Fewer bits divide and round to the nearest integer, a tie to the even one, and saturate at the largest sample. **No dither** is added. Stereo to mono is `(left + right) / 2`, rounded once together with the change of bit depth. Mono to stereo repeats the channel. The same input always gives the same bytes.
- Location: `Destination` + `NameModifier` + `.` + `Extension` (default `wav`). A `Destination` that ends in `/` or names only a bucket takes the file name of the input without its extension. `NameModifier` is required when a group has several outputs. Format identifiers (`$dt$`, `$fn$`, ... and `$$`) are refused in these three members; a `$` in the file name of the input is kept as it is.

## What is refused, and where

| Request or input | Answer |
| --- | --- |
| Output groups HLS, DASH ISO, CMAF and Microsoft Smooth Streaming; any container but `RAW`; any codec but `WAV` (AAC, MP2, MP3, AIFF, AC3, FLAC, Opus, ...); `VideoDescription`, captions | CreateJob: `BadRequestException` that names the member |
| `Format` `RF64`, `BitDepth` other than 16 and 24, more than 2 `Channels`, remix, normalization, pitch correction, channel tags | the same |
| Several inputs, `http(s)://` inputs, `InputClippings` (a timecode needs a frame rate, which audio does not have), image and motion inserts, decryption, DRM, watermarks, ESAM, S3 encryption, ACL and storage class | the same |
| Acceleration `ENABLED` or `PREFERRED`, `HopDestinations`, `SimulateReservedQueue` `ENABLED`, `StatusUpdateInterval`, `BillingTagsSource`, `JobEngineVersion`, `Tags`, format identifiers, two outputs with one location, a `Preset` beside its own settings | the same |
| A member that is in the job and in the `Settings` of its template, or a template with `Inputs` | the same: the simulator does not merge the two |
| Input is not RIFF/WAVE | job `ERROR` 1010 |
| Audio is not integer PCM (float, ADPCM, A-law, ...) | `ERROR` 1030 |
| No audio, a selected track other than 1, more than 2 channels, a `SampleRate` other than the input's (no resampling), a rate outside 8000 to 192000 Hz, an output over 8 MiB, an output at the location of the input | `ERROR` 1040 |
| Header fields that do not agree, audio that ends inside a frame | `ERROR` 1075 |
| A chunk longer than the file | `ERROR` 1076 |
| Role lacks `s3:GetObject` or `s3:PutObject` | `ERROR` 1401 |
| Input or output bucket is missing, or the input is over 8 MiB | `ERROR` 1404 |
| Role is missing, malformed or does not trust MediaConvert | `ERROR` 1433 |
| Local S3 refuses an output | `ERROR` 1517 |
| Account policy has `S3Inputs` `DISALLOWED` | `ERROR` 3457 |

What a request alone shows is refused at once; what only the input, the role or S3 shows ends the job, as in the service. The codes are those of the [error code page](https://docs.aws.amazon.com/mediaconvert/latest/ug/mediaconvert_error_codes.html); the messages are the simulator's. AWS accepts most of the refused settings, so a refusal is a limit of the simulator and not an answer of AWS.

Values that ask for nothing are accepted: `TimecodeSource` and `TimecodeConfig` `EMBEDDED` or `ZEROBASED`, an empty `VideoSelector`, `FollowSource` 1, `AdAvailOffset` 0, `AccelerationSettings` `DISABLED`, `FOLLOW_INPUT` controls and `StreamName`, which MediaConvert ignores in file outputs.

## Limits of the simulator

8 MiB for the input and for each output; 4 outputs in a job; 16 KiB for the settings and metadata of a job, where `UserMetadata` has the [documented bounds](https://docs.aws.amazon.com/mediaconvert/latest/ug/user-metadata-tags.html) (10 tags, keys of 128 and values of 256 characters); 100 jobs of a Region that have not ended (`ServiceQuotaExceededException`); of the jobs that have ended, a new job leaves the newest 100 of its Region in place (AWS keeps [three months](https://docs.aws.amazon.com/mediaconvert/latest/ug/viewing-job-history.html)); 10 custom queues, 100 presets and 100 job templates.

## Not implemented

MediaConvert events on EventBridge (the simulator has no default bus that receives service events), tags, StartJobsQuery, GetJobsQueryResults, Probe, DescribeEndpoints, ListVersions, certificates and resource shares. These operations answer HTTP 501 `UnknownOperationException`.
