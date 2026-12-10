# EC2 Image Builder

The simulator stores Image Builder components, image recipes, infrastructure configurations, image pipelines and images in the team's SQLite database, and tracks a local build lifecycle for each image. **Nothing is built.** No instance is launched, no component document runs, no distribution happens and no AMI or container image exists. An image reaches `AVAILABLE` with no `outputResources` and a `state.reason` that says so. Issue #106 stays open for the real build, the workflow, container and import operations.

The decisions below come from the pinned botocore 1.41.6 model, the [API reference](https://docs.aws.amazon.com/imagebuilder/latest/APIReference/Welcome.html), the [AWSTOE component document schema](https://docs.aws.amazon.com/imagebuilder/latest/userguide/image-builder-application-documents.html) and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/imagebuilder/imagebuilder.json). Anything marked unverified could not be checked in those sources.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Components | CreateComponent, GetComponent, ListComponents, ListComponentBuildVersions, DeleteComponent | A name and a semantic version `major.minor.patch` (each node 0 to 2^30-1, no leading zero) can be created once; the build number is always 1. ARN `component/<name>/<version>/1`. A version ARN without a build resolves to the newest build. Deleting a component that a recipe lists, by build or version ARN, answers `ResourceDependencyException`. |
| Image recipes | CreateImageRecipe, GetImageRecipe, ListImageRecipes, DeleteImageRecipe | One to 20 components of one platform, at least one of type BUILD. The recipe platform comes from its components. A duplicate name and version answers `ResourceAlreadyExistsException`. A recipe used by a pipeline cannot be deleted. |
| Infrastructure configurations | CreateInfrastructureConfiguration, GetInfrastructureConfiguration, ListInfrastructureConfigurations, DeleteInfrastructureConfiguration | Stored configuration only. Instance profiles, subnets, security groups, SNS topics and keys are not checked against other services. Used by a pipeline, it cannot be deleted. |
| Image pipelines | CreateImagePipeline, GetImagePipeline, ListImagePipelines, DeleteImagePipeline, StartImagePipelineExecution, ListImagePipelineImages | A pipeline names an image recipe, an infrastructure configuration and optionally an existing distribution configuration. Schedules, workflows, scanning, execution roles, logging configuration and container recipes are refused. A DISABLED pipeline refuses StartImagePipelineExecution (unverified). |
| Images | CreateImage, GetImage, ListImages, ListImageBuildVersions, CancelImageCreation, DeleteImage | ARN `image/<recipe name>/<recipe version>/<build>`; the build number counts up per recipe version. ListImages returns one entry per version and ListImageBuildVersions one per build. |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on every ARN above. |

Distribution configurations and lifecycle policies keep the behaviour of the earlier release. A distribution configuration or infrastructure configuration that a pipeline names cannot be deleted. Every other operation of the model, among them the Update operations, workflows, container recipes, imports, resource policies, scan findings, lifecycle executions and DistributeImage, answers HTTP 501 `UnknownOperationException`.

## Image lifecycle

The status is computed on each read from the engine clock and the creation time. No background process runs, so a restart changes nothing. Each stage lasts two seconds of the engine clock, which is a simulator choice and not an AWS timing: `PENDING`, `CREATING`, `BUILDING`, `TESTING`, `DISTRIBUTING`, `INTEGRATING`, then `AVAILABLE`. `TESTING` is skipped when `imageTestsConfiguration.imageTestsEnabled` is false. The documented rule is that a new image moves through build, test and distribution statuses and ends in AVAILABLE, FAILED or CANCELLED; the order and the skipping of TESTING are the simulator's reading of that rule (unverified). FAILED appears only for a stored creation time that cannot be read.

CancelImageCreation takes effect at once on a non-terminal image and answers `InvalidRequestException` for a terminal one (unverified code). The documented asynchrony of the real service is not simulated. DeleteImage is refused with `ResourceDependencyException` while the image is not AVAILABLE, CANCELLED or FAILED, as documented. An image keeps copies of the recipe, infrastructure configuration and distribution configuration it started from.

## Component documents

`data` is parsed as YAML and checked against the documented AWSTOE schema: `schemaVersion` 1.0 or 1, a non-empty `phases` list of uniquely named phases (3 to 128 letters, digits, hyphens or underscores) with at least one named build, validate or test, non-empty `steps` with unique names, an `action` and `inputs`, `timeoutSeconds` a positive integer or -1, `onFailure` Abort, Continue or Ignore and `maxAttempts` at least 1. Action modules, `{{ }}` references and the contents of `inputs` are not checked. Documents with `parameters`, `constants`, loops or conditions are refused because the simulator would ignore them. The component type is TEST when the document has no build or validate phase and BUILD otherwise (unverified). `uri` (Amazon S3), `kmsKeyId` and `dryRun` are refused.

## Authorization and errors

Each operation checks only its own IAM action `imagebuilder:<Operation>` on the resource the service authorization reference lists: the component, image recipe, infrastructure configuration, pipeline or image ARN; `component/<name>/<version>/*` and `image/<name>/<version>/*` for the two build-version lists; `*` for the other lists. CreateImage is checked on the build ARN the new image would receive. A missing resource is answered only after that decision, and a refused call changes nothing. Tag condition keys are not evaluated. Names must be lowercase letters, digits, hyphens and underscores so the ARN keeps the name, and a name needs at least three characters as in the model. A missing resource answers `InvalidRequestException` where the pinned model lists no `ResourceNotFoundException` for the operation. Idempotency uses `clientToken` for 24 hours; a different request with the same token answers `IdempotentParameterMismatchException`.

## Limits chosen by the simulator

100 components, image recipes, infrastructure configurations and image pipelines and 200 images per Region; a component document of at most 16000 characters as in the model; lists return 25 items by default (the model gives only the maximum of `maxResults`) and always return a `nextToken` when more remain. The tokens are bound to the operation, Region and request. Lists accept no filters, `byName` or owners other than `Self`, and `latestVersionReferences` is not returned. Lists show new resources at once.

## Console and clients

Open **AWS service catalog**, select **EC2 Image Builder**, and use **Image builds**: **Load builds** lists the Region's images with their status and reason, **Start build** starts the selected pipeline, **Cancel build** cancels a running image and **Delete image** removes a finished one. `test/e2e/imagebuilder_build.py` drives the same workflow with boto3 and the panel against `dist/tenkacloud-simulator`, with a restart. It is run by hand; no CI step runs it. The catalog fixture `test/e2e/catalog_fixtures/imagebuilder.json` runs in the fixture job.
