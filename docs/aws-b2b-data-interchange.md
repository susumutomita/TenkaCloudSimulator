# AWS B2B Data Interchange

Profiles, capabilities, transformers and partnerships are stored records served by the generic catalog (see [the catalog reference](aws-catalog-services.md)). This page covers the two transformer job operations, which are native: `StartTransformerJob` and `GetTransformerJob`. The service uses the JSON 1.0 protocol with target prefix `B2BI`. Every other documented operation that has no implementation (`TestMapping`, `TestParsing`, `TestConversion`, `GenerateMapping`, `CreateStarterMappingTemplate`) answers HTTP 501 `UnknownOperationException`.

Sources: [StartTransformerJob](https://docs.aws.amazon.com/b2bi/latest/APIReference/API_StartTransformerJob.html), [GetTransformerJob](https://docs.aws.amazon.com/b2bi/latest/APIReference/API_GetTransformerJob.html), [the inbound tutorial that supplies the sample document and output](https://docs.aws.amazon.com/b2bi/latest/userguide/inbound-tutorial-step3-transformer.html), [IAM actions](https://servicereference.us-east-1.amazonaws.com/v1/b2bi/b2bi.json) and the pinned botocore 1.41.6 model.

## What runs

`StartTransformerJob` reads `inputFile` (an object in a bucket of the same Region), transforms it, writes one JSON object under `outputLocation`, and returns a 25-character `transformerJobId` (`tj-` plus 22 characters). The whole call is one SQLite transaction: the job row, the output object and its S3 version commit together or not at all.

The only supported document is one ASC X12 850 purchase order, version 004010, in the layout of the AWS tutorial: one `ISA` interchange, one `GS` group (`GS08` = `004010`), one `ST*850` set. The simulator checks `SE01` against the segment count, `SE02` against `ST02`, `GE`/`IEA` counts and control numbers, and the delimiters declared by the `ISA` segment. It maps:

| X12 | JSON (`purchaseOrder`) |
| --- | --- |
| `BEG03`, `BEG05` (CCYYMMDD) | `poNumber`, `orderDate` (YYYY-MM-DD) |
| `N1*ST`, then `N3`, `N4` | `shipTo` (`name`, `address`, `city`, `state`, `postalCode`, `country`); omitted without an `N1*ST` loop |
| `PO101` to `PO104` | `lineNumber`, `quantity`, `unitOfMeasure`, `unitPrice` |
| `PO106`/`PO107` pair with qualifier `BP` | `productId` |
| `PID05` of a `PID*F` after the line | `description` |

The segment terminator is whatever `ISA` declares (a newline works; a CR before it is ignored). A second `N1*ST` loop makes the job fail rather than silently replacing the first. Other segments are ignored and absent elements are omitted. The test suite checks the output byte for byte against the sample in the AWS tutorial, and maps three further orders with different data.

The mapping is built into the simulator. **The JSONata (or XSLT) template stored on the transformer is not evaluated**, so a different template does not change the output; the job message says so. A job runs only for a transformer whose `ediType.x12Details` is `X12_850` / `VERSION_4010` and whose `fileFormat` is `JSON`; any other transformer is refused. The simulator does not check the transformer's `status` because the AWS pages do not say a job needs an active transformer. The documentation gives no rule for a transformer without a mapping; the simulator does not require one.

## Results and errors

* A malformed or inconsistent X12 file creates a job with `status` `failed`, a `message`, and no `outputFiles`; nothing is written to S3. `running` is never reported because the job completes inside the start call.
* `ValidationException` (HTTP 400, nothing stored): the transformer is not X12 850 4010 JSON; the input object does not exist in the Region or exceeds 64 KiB; the input key is empty or ends with `/`; the output bucket does not exist or is in another Region (checked for every file, including one that would fail to parse); the output key is not empty and does not end with `/`; the resulting key exceeds 1,024 bytes; the S3 store is full when a valid file's output is written; or this Region already holds 500 retained jobs.
* `ResourceNotFoundException`: the transformer does not exist in the Region; for `GetTransformerJob`, also an unknown job, a job of another transformer or Region, and a job older than 30 days.
* AWS says a job older than 30 days answers HTTP 404; the model lists `ResourceNotFoundException` as a 400 error. The simulator uses the model (400) for every missing job and does not distinguish an expired one.
* The output object is `<output prefix><input file name>.<UTC start time with milliseconds>.json`, as in the AWS sample (`output/sample-214.edi.2023-11-01T10:44:03.353Z.json`). The AWS pages do not say what happens when the output key is a file name rather than a prefix, so the simulator requires an empty key or a prefix ending in `/`.
* `clientToken` is "reserved for future use" by AWS; it is accepted and ignored, so a repeated call starts another job.
* Jobs are visible for 30 days, judged against the engine clock on every read. Rows older than that are deleted by the next `StartTransformerJob` in the Region. No background task runs. At most 500 jobs are kept per Region; this is a simulator limit, not an AWS quota (the AWS quota page lists none for jobs). There is no operation that lists jobs.

## IAM

Both operations are authorized as `b2bi:StartTransformerJob` / `b2bi:GetTransformerJob` on the transformer, before the transformer, input or output is looked up, and the decision is made before anything is disclosed. The service authorization reference lists the transformer as the only resource for both actions.

Three limits to know. First, the simulator stores transformer ARNs as `arn:aws:b2bi:<region>:<account>:transformers/<id>`, while the reference spells the resource `transformer/<id>`. That spelling predates this change and applies to every transformer operation; it was not altered because existing policies and rows use it.

Second, in AWS the service reads the input and writes the output as the principal `b2bi.amazonaws.com`, so the buckets need bucket policies that allow it ([user guide, prerequisites](https://docs.aws.amazon.com/b2bi/latest/userguide/b2bi-prereq.html)). The simulator never requires or evaluates such a policy.

Third, instead, `StartTransformerJob` requires the caller's own `s3:GetObject` on the input object and `s3:PutObject` on the output object. The official reference does not list S3 actions for this operation and AWS does not check the caller's S3 rights this way. The simulator does it so that a job cannot reach objects its caller could not read or write directly. So the simulator is stricter than AWS for the caller and looser than AWS for the service principal.

## Console and tests

Open **AWS service catalog**, choose **AWS B2B Data Interchange**, and use **Transformer jobs** to start a job or look one up by transformer and job ID. The table lists the jobs started or looked up since the panel opened, because AWS has no list operation.

`test/e2e/b2bi_transform.py` drives three orders, a failed job, S3 read-back, a restart and a second team against the built binary with boto3. It is run by hand and is not part of `make e2e` or CI. The Go tests cover the wire shapes, refusals without side effects, IAM allow and deny, the 30-day clock past a second period, restart, Region isolation, the 500-job limit, concurrent starts, and the upgrade from a database that has no jobs table. `formal/B2BITransformerJob.tla` is a bounded model of the same rules, not a proof of the Go code.
