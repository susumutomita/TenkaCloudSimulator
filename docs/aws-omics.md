# AWS HealthOmics reference genome imports

Issue #173 asked for sequence, reference and variant stores, workflows and runs, with bounded synthetic import and run state. This page records what is implemented: reference genomes are imported from FASTA files in the simulator's own S3 store into a reference store, read back and deleted. The run groups, run caches and sequence and reference stores of the earlier catalog entry remain configuration records. Workflows, runs, read sets and variant and annotation stores are not implemented, for the reasons below, so the pull request says "Part of #173".

The API follows the pinned botocore 1.41.6 `omics` model (REST-JSON). Each team runs its own process, SQLite database and token authority. References and import jobs are rows of the catalog store; the FASTA bytes and the computed index are kept in `aws_omics_reference_content`.

## Operations

| Area | Implemented | Refused with HTTP 501 `UnknownOperationException` |
| --- | --- | --- |
| Reference stores | CreateReferenceStore, GetReferenceStore, ListReferenceStores, DeleteReferenceStore | none |
| References | StartReferenceImportJob, GetReferenceImportJob, ListReferenceImportJobs, GetReferenceMetadata, GetReference, ListReferences, DeleteReference | none |
| Sequence stores | CreateSequenceStore, GetSequenceStore, ListSequenceStores, UpdateSequenceStore, DeleteSequenceStore (records only) | read sets: StartReadSetImportJob, GetReadSet, GetReadSetMetadata, ListReadSets, BatchDeleteReadSet, the export, activation and multipart upload operations; GetS3AccessPolicy, PutS3AccessPolicy, DeleteS3AccessPolicy |
| Workflows | run groups and run caches (records only) | CreateWorkflow, StartRun and every other workflow, workflow version, run, run task and run batch operation |
| Analytics | none | variant stores, annotation stores, their versions and import jobs |
| Other | TagResource, UntagResource, ListTagsForResource | shares and configurations |

## Official sources read and the rules taken from them

| Rule | Source |
| --- | --- |
| A single reference store in each account and Region; reference stores take FASTA files with the extensions .fasta, .fa, .fas, .fsa, .faa, .fna, .ffn, .frn, .mpfa, .seq and .txt and their bgzip versions; the import role needs s3:GetObject on the files and a trust policy for omics.amazonaws.com; the metadata example shows a part size of 104,857,600 bytes | [Creating a HealthOmics reference store](https://docs.aws.amazon.com/omics/latest/dev/create-reference-store.html) |
| A reference store can be deleted only when it holds no references; a reference can be deleted only when no read set, variant store or annotation store uses it | [Deleting HealthOmics reference and sequence stores](https://docs.aws.amazon.com/omics/latest/dev/deleting-reference-and-sequence-stores.html) |
| Quotas per Region: 50 references per reference store, 20 sequence stores, 5 concurrent sequence or reference store import jobs | [Service quotas and endpoints for AWS HealthOmics](https://docs.aws.amazon.com/general/latest/gr/healthomics-quotas.html) |
| Variant stores and annotation stores are no longer open to new customers since November 7, 2025 | [Document history for the HealthOmics User Guide](https://docs.aws.amazon.com/omics/latest/dev/doc-history.html) |
| StartReferenceImportJob needs omics:StartReferenceImportJob on the reference store with iam:PassRole and omics:TagResource as dependent actions; CreateRunGroup, CreateRunCache, CreateSequenceStore and CreateReferenceStore list omics:TagResource as a dependent action; the other operations bound here list only their own action | [Service reference omics.json v1.5](https://servicereference.us-east-1.amazonaws.com/v1/omics/omics.json) |
| Operation shapes, statuses (job SUBMITTED to COMPLETED_WITH_FAILURES, source NOT_STARTED to FAILED, reference ACTIVE, DELETING, DELETED), errors and their HTTP status codes | botocore 1.41.6 `omics` model |

## Simulator decisions the documentation leaves open

These were not verified against AWS and are the simulator's reading.

- A job finishes inside the request that starts it. Start answers the final status (COMPLETED, COMPLETED_WITH_FAILURES or FAILED); SUBMITTED, IN_PROGRESS and CANCELLING are never observed (the model has no operation that cancels a reference import job). The concurrent import quota of 5 can therefore never be reached.
- The import role must be a local IAM role of this account. Its policies are evaluated for s3:GetObject on the object; a role that is missing, does not trust omics.amazonaws.com or may not read the object fails each source with a status message instead of refusing the request, as does a missing object, a bucket of another Region, a multipart object or a file above the bound.
- Accepted files are plain FASTA with LF line endings, at most 8 MiB and 10,000 sequences, unique sequence names, only sequence letters (A to Z, a to z, `*`, `-`) and equal line lengths within a sequence: the layout samtools faidx can index. bgzip and gzip files, other extensions and other layouts fail their source. The index returned for `file=INDEX` is the samtools `.fai` text computed from the file.
- `md5` is the MD5 of the file bytes. Every file has one part. A Range is one of `a-b`, `a-` or `-n` (the model's pattern admits only digits and punctuation); an unsatisfiable range or a part number beyond the file answers RangeNotSatisfiableException.
- A full store refuses a new job with ServiceQuotaExceededException; a job that would pass the quota fails its remaining sources.
- The clientToken of StartReferenceImportJob returns the same job for 24 hours and answers ValidationException when reused with other parameters (the operation models no ConflictException).
- Reference names need not be unique. ListReferences and ListReferenceImportJobs return 100 items per page by default; their time filters are refused.
- Deleting a reference store also deletes its import job records. Import jobs have no ARN in AWS, so tagging one answers ResourceNotFoundException.
- Reference stores created by an earlier release beyond the quota of one stay readable and deletable; a new one is refused until none remains.

## Limits and what is not done

- **Workflows and runs** need a WDL, Nextflow or CWL engine and container images; the simulator has neither, so it does not claim a run that did not execute.
- **Read sets** (FASTQ, BAM, CRAM, uBAM import, export, activation, multipart upload) are not implemented; sequence stores stay CREATING records that hold no data.
- **Variant and annotation stores** are closed to new customers and are not offered.
- References are not used by any read set, variant store or annotation store here, so that delete rule never applies.
- The TLA+ model `formal/OmicsReferenceImport.tla` checks the store quota, reference quota, deletion and job status rules in a bounded single-request abstraction; it is not a proof of the Go code.

## Console and SDK

Open **AWS service catalog** and select **AWS HealthOmics**. The **Reference genomes** panel lists every page of the Region's reference stores, references and import jobs, starts an import with a role ARN, an S3 URI and a name, shows the sources of the job it started with their status messages, shows the FASTA index of a selected reference and deletes references. Reference stores are created and deleted in the generic catalog view. The SDK, the console and the API reference use the same API and state; unsigned API reference requests need `X-Simulator-Service: omics`.

`test/e2e/catalog_fixtures/omics.json` exercises every bound operation through boto3, with an S3 bucket and an IAM role created in the same run. `test/e2e/omics_references.py` drives boto3 and the console across a restart and a second team; it is run by hand against `dist/tenkacloud-simulator`.
