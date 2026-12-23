# AWS HealthOmics references, read sets, workflows and runs

Issue #173 asked for sequence, reference and variant stores, workflows and runs, with bounded synthetic import and run state. This page records what is implemented: reference genomes (FASTA) and read sets (gzip FASTQ) are imported from the simulator's own S3 store, read back, exported and deleted; a workflow records its checked definition; a run is stored as FAILED because no workflow engine exists. Run groups and run caches are configuration records. Variant and annotation stores are not offered, for the reason below.

The API follows the pinned botocore 1.41.6 `omics` model (REST-JSON). Each team runs its own process, SQLite database and token authority. References, read sets, jobs, workflows and runs are rows of the catalog store; the FASTA bytes and the computed index are kept in `aws_omics_reference_content` and the FASTQ files in `aws_omics_read_set_content`.

## Operations

| Area | Implemented | Refused with HTTP 501 `UnknownOperationException` |
| --- | --- | --- |
| Reference stores | CreateReferenceStore, GetReferenceStore, ListReferenceStores, DeleteReferenceStore | none |
| References | StartReferenceImportJob, GetReferenceImportJob, ListReferenceImportJobs, GetReferenceMetadata, GetReference, ListReferences, DeleteReference | none |
| Sequence stores | CreateSequenceStore, GetSequenceStore, ListSequenceStores, UpdateSequenceStore, DeleteSequenceStore | GetS3AccessPolicy, PutS3AccessPolicy, DeleteS3AccessPolicy |
| Read sets | [StartReadSetImportJob](https://docs.aws.amazon.com/omics/latest/api/API_StartReadSetImportJob.html), [GetReadSetImportJob](https://docs.aws.amazon.com/omics/latest/api/API_GetReadSetImportJob.html), [ListReadSetImportJobs](https://docs.aws.amazon.com/omics/latest/api/API_ListReadSetImportJobs.html), [GetReadSet](https://docs.aws.amazon.com/omics/latest/api/API_GetReadSet.html), [GetReadSetMetadata](https://docs.aws.amazon.com/omics/latest/api/API_GetReadSetMetadata.html), [ListReadSets](https://docs.aws.amazon.com/omics/latest/api/API_ListReadSets.html), [BatchDeleteReadSet](https://docs.aws.amazon.com/omics/latest/api/API_BatchDeleteReadSet.html), [StartReadSetExportJob](https://docs.aws.amazon.com/omics/latest/api/API_StartReadSetExportJob.html), [GetReadSetExportJob](https://docs.aws.amazon.com/omics/latest/api/API_GetReadSetExportJob.html), [ListReadSetExportJobs](https://docs.aws.amazon.com/omics/latest/api/API_ListReadSetExportJobs.html) | the activation and multipart upload operations |
| Workflows | [CreateWorkflow](https://docs.aws.amazon.com/omics/latest/api/API_CreateWorkflow.html), [GetWorkflow](https://docs.aws.amazon.com/omics/latest/api/API_GetWorkflow.html), [ListWorkflows](https://docs.aws.amazon.com/omics/latest/api/API_ListWorkflows.html), [UpdateWorkflow](https://docs.aws.amazon.com/omics/latest/api/API_UpdateWorkflow.html), [DeleteWorkflow](https://docs.aws.amazon.com/omics/latest/api/API_DeleteWorkflow.html); run groups and run caches (records only) | workflow versions |
| Runs | [StartRun](https://docs.aws.amazon.com/omics/latest/api/API_StartRun.html), [GetRun](https://docs.aws.amazon.com/omics/latest/api/API_GetRun.html), [ListRuns](https://docs.aws.amazon.com/omics/latest/api/API_ListRuns.html), [DeleteRun](https://docs.aws.amazon.com/omics/latest/api/API_DeleteRun.html) | CancelRun, run tasks and run batches |
| Analytics | none | variant stores, annotation stores, their versions and import jobs |
| Other | TagResource, UntagResource, ListTagsForResource | shares and configurations |

## Official sources read and the rules taken from them

| Rule | Source |
| --- | --- |
| A single reference store in each account and Region; reference stores take FASTA files with the extensions .fasta, .fa, .fas, .fsa, .faa, .fna, .ffn, .frn, .mpfa, .seq and .txt and their bgzip versions; the import role needs s3:GetObject on the files and a trust policy for omics.amazonaws.com; the metadata example shows a part size of 104,857,600 bytes | [Creating a HealthOmics reference store](https://docs.aws.amazon.com/omics/latest/dev/create-reference-store.html) |
| A reference store can be deleted only when it holds no references; a reference can be deleted only when no read set, variant store or annotation store uses it | [Deleting HealthOmics reference and sequence stores](https://docs.aws.amazon.com/omics/latest/dev/deleting-reference-and-sequence-stores.html) |
| Quotas per Region: 50 references per reference store, 20 sequence stores, 5 concurrent sequence or reference store import jobs, 5 concurrent export jobs | [Service quotas and endpoints for AWS HealthOmics](https://docs.aws.amazon.com/general/latest/gr/healthomics-quotas.html) |
| Variant stores and annotation stores are no longer open to new customers since November 7, 2025 | [Document history for the HealthOmics User Guide](https://docs.aws.amazon.com/omics/latest/dev/doc-history.html) |
| StartReferenceImportJob needs omics:StartReferenceImportJob on the reference store with iam:PassRole and omics:TagResource as dependent actions; CreateRunGroup, CreateRunCache, CreateSequenceStore and CreateReferenceStore list omics:TagResource as a dependent action; StartReadSetImportJob and StartRun list iam:PassRole and omics:TagResource, StartReadSetExportJob iam:PassRole, CreateWorkflow omics:TagResource; GetReadSet and GetReadSetMetadata name the read set, the other read set operations the sequence store; CreateWorkflow, ListWorkflows and ListRuns name no resource (`*`); StartRun names the run, workflow, run group and run cache; the other operations bound here list only their own action | [Service reference omics.json v1.5](https://servicereference.us-east-1.amazonaws.com/v1/omics/omics.json) |
| Sequence stores take FASTQ only as gzip | [Creating a HealthOmics sequence store](https://docs.aws.amazon.com/omics/latest/dev/create-sequence-store.html) |
| The ETag of a FASTQ read set is the MD5, SHA-256 or SHA-512 of each uncompressed file, by the eTagAlgorithmFamily of the store | [HealthOmics ETags and data provenance](https://docs.aws.amazon.com/omics/latest/dev/etags-and-provenance.html) |
| A sequence store can be deleted only when it holds no read sets | [Deleting HealthOmics reference and sequence stores](https://docs.aws.amazon.com/omics/latest/dev/deleting-reference-and-sequence-stores.html) |
| The main definition file of an archive, and the status messages "Zip file contains multiple workflow definition types" and "Zip file contains multiple top-level workflow definition files" | [Package and supply a HealthOmics workflow definition](https://docs.aws.amazon.com/omics/latest/dev/workflow-defn-packaging.html) |
| A run needs every required parameter of the template and no other parameter; the default run storage is 1200 GiB, and DYNAMIC storage ignores a capacity | [StartRun](https://docs.aws.amazon.com/omics/latest/api/API_StartRun.html) |
| Operation shapes, statuses (job SUBMITTED to COMPLETED_WITH_FAILURES, source NOT_STARTED to FAILED, reference ACTIVE, DELETING, DELETED), errors and their HTTP status codes | botocore 1.41.6 `omics` model |

## Simulator decisions the documentation leaves open

These were not verified against AWS and are the simulator's reading.

- A job finishes inside the request that starts it. Start answers the final status (COMPLETED, COMPLETED_WITH_FAILURES or FAILED); SUBMITTED, IN_PROGRESS and CANCELLING are never observed (the model has no operation that cancels a reference import job). Requests can still overlap: reference import jobs then run one after another, and at most 5 read set import and export jobs run at once, all Regions together, because each holds up to 40 MiB of files in memory. A further one is refused with ServiceQuotaExceededException before it reads a file.
- The import role must be a local IAM role of this account. Its policies are evaluated for s3:GetObject on the object; a role that is missing, does not trust omics.amazonaws.com or may not read the object fails each source with a status message instead of refusing the request, as does a missing object, a bucket of another Region, a multipart object or a file above the bound.
- Accepted files are plain FASTA with LF line endings, at most 8 MiB and 10,000 sequences, unique sequence names, only sequence letters (A to Z, a to z, `*`, `-`) and equal line lengths within a sequence: the layout samtools faidx can index. bgzip and gzip files, other extensions and other layouts fail their source. The index returned for `file=INDEX` is the samtools `.fai` text computed from the file.
- `md5` is the MD5 of the file bytes. Every file has one part. A Range is one of `a-b`, `a-` or `-n` (the model's pattern admits only digits and punctuation); an unsatisfiable range or a part number beyond the file answers RangeNotSatisfiableException.
- A full store refuses a new job with ServiceQuotaExceededException; a job that would pass the quota fails its remaining sources.
- The clientToken of StartReferenceImportJob returns the same job for 24 hours and answers ValidationException when reused with other parameters (the operation models no ConflictException).
- Reference names need not be unique. ListReferences and ListReferenceImportJobs return 100 items per page by default; their time filters are refused.
- Deleting a reference or sequence store also deletes its job records. Import and export jobs have no ARN in AWS, so tagging one answers ResourceNotFoundException.
- A read set import checks each file completely: gzip, four-line records, LF line endings, letters or periods as sequence, one quality character for each base. totalReadCount and totalBaseCount are sums over both files of a pair; the two files are not compared with each other. A file that fails, a role that may not read it or a referenceArn that names no reference of the Region fails its source. Files are read and checked outside the write transaction, and one transaction stores the job with its read sets. Every file that is read counts toward the two job bounds, also one that fails; once a bound is used up, the remaining sources fail with a message that names it.
- A sequence store is ACTIVE at once; one that an earlier release stored as CREATING reads ACTIVE.
- An export writes `<destination><read set ID>/import_source1.fastq.gz` (and `import_source2.fastq.gz`), overwriting an object of that name.
- A run is FAILED when StartRun answers. Its failureReason `SIMULATOR_HAS_NO_WORKFLOW_ENGINE` is the simulator's own name, not one of the [documented reasons](https://docs.aws.amazon.com/omics/latest/dev/workflows-run-errors.html). An ACTIVE workflow says the same in statusMessage. The role of a run is checked for iam:PassRole, must be of this account (ValidationException) and is looked up: when it does not exist or does not trust omics.amazonaws.com, the failureReason is the documented ASSUME_ROLE_FAILED and statusMessage says which. Its policies are not evaluated.
- The status messages "Zip file contains no usable workflow definition file" and "Zip file does not contain the main definition file" of a FAILED workflow are the simulator's own; the user guide documents no message for those cases.
- A workflow created without parameterTemplate has none (AWS derives one from the definition), so its runs can't have parameters.
- Reference stores created by an earlier release beyond the quota of one stay readable and deletable; a new one is refused until none remains.

## Limits and what is not done

- **Runs** need a WDL, Nextflow or CWL engine and container images; the simulator has neither, so no run starts a task or completes, and run group limits and run caches never take effect.
- **Workflow definitions** come only from definitionZip within the 256 KiB request (AWS: 4.4 MB); the archive's file list is read and its digest kept, not the archive. definitionUri, repositories, README and container registry members are refused with ValidationException.
- **Read sets** are FASTQ only: BAM, uBAM and CRAM are refused with ValidationException. Bounds: 8 MiB for each file, 32 MiB of files for each job, 128 MiB of expanded text for each import job, lines of 1 MiB, 1,000 read sets and 1,000 import and 1,000 export jobs for each store, 128 MiB of stored read set files in all. Activation is not implemented: no read set is ever archived.
- **Variant and annotation stores** are closed to new customers and are not offered.
- A reference that a read set names in referenceArn can't be deleted (ConflictException); no alignment to it is checked.
- The TLA+ model `formal/OmicsReferenceImport.tla` checks the store quota, reference quota, deletion and job status rules in a bounded single-request abstraction; it is not a proof of the Go code and covers no read set, workflow or run.

## Console and SDK

Open **AWS service catalog** and select **AWS HealthOmics**. The **Reference genomes** panel lists every page of the Region's reference stores, references and import jobs, starts an import with a role ARN, an S3 URI and a name, shows the sources of the job it started with their status messages, shows the FASTA index of a selected reference and deletes references. Stores, workflows and the other resources are in the generic catalog view; read sets are imported and exported through the SDK or the API reference. The SDK, the console and the API reference use the same API and state; unsigned API reference requests need `X-Simulator-Service: omics`.

`test/e2e/catalog_fixtures/omics.json` exercises every bound operation through boto3, with an S3 bucket and an IAM role created in the same run. `test/e2e/omics_references.py` drives boto3 and the console across a restart and a second team; it is run by hand against `dist/tenkacloud-simulator`.
