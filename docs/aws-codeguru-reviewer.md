# Amazon CodeGuru Reviewer

The simulator reviews the tip of a branch in a local CodeCommit repository with a few line rules of its own and keeps the recommendations. It does not contain, call or imitate an Amazon CodeGuru detector. Each team keeps its associations, reviews and recommendations in its SQLite database, and nothing leaves the process. Shapes and errors come from the pinned botocore 1.41.6 model `codeguru-reviewer`.

## What AWS still offers

AWS says on the [availability change page](https://docs.aws.amazon.com/codeguru/latest/reviewer-ug/codeguru-reviewer-availability-change.html): "As of November 7, 2025, you can't create new repository associations in Amazon CodeGuru Reviewer. You can only use CodeGuru Reviewer with existing repository associations." The simulator follows this: AssociateRepository answers `UnknownOperationException` (HTTP 501), and the simulator operator supplies an existing association with the administrator token:

`POST /_simulator/v1/codeguru-reviewer/associations` with `{"region": "us-east-1", "repositoryName": "shop"}`

The repository must exist in the local CodeCommit of that Region. The control answers with the `associationArn` and tags the repository `codeguru-reviewer=enabled`, the tag with which the service role of AWS may read it. A second association of the same repository is refused with HTTP 409.

[CodeGuru Profiler](aws-codeguru-profiler.md) is a separate service. CodeGuru Security ended on November 20, 2025 and is not served.

## Operations

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| [DescribeRepositoryAssociation](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_DescribeRepositoryAssociation.html) | `codeguru-reviewer:DescribeRepositoryAssociation` on the association | Reads one association. |
| [ListRepositoryAssociations](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_ListRepositoryAssociations.html) | `codeguru-reviewer:ListRepositoryAssociations` on `*` | Filters by `ProviderTypes`, `States`, `Names` and `Owners`. |
| [DisassociateRepository](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_DisassociateRepository.html) | `codeguru-reviewer:DisassociateRepository` on the association | Answers with the state `Disassociating`. The association and the repository's `codeguru-reviewer` tag are gone at once. Reviews and recommendations stay readable until they are deleted (see the limits below), a simulator choice. |
| [CreateCodeReview](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_CreateCodeReview.html) | `codeguru-reviewer:CreateCodeReview` on the association | Reviews the branch in `Type.RepositoryAnalysis.RepositoryHead.BranchName` within the request. The state is `Completed` or `Failed`; `Pending` and `Deleting` never appear. A review name is unique in a Region. |
| [DescribeCodeReview](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_DescribeCodeReview.html) | `codeguru-reviewer:DescribeCodeReview` on the association | Reads one review by its ARN, `<association ARN>:codereview:<name>`, the form of the service authorization reference. |
| [ListCodeReviews](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_ListCodeReviews.html) | `codeguru-reviewer:ListCodeReviews` on `*` | Lists the reviews of the last 90 days. `Type` `PullRequest` is always empty, because no pull request starts a review. |
| [ListRecommendations](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_ListRecommendations.html) | `codeguru-reviewer:ListRecommendations` on the association | Lists the stored recommendations by file and line. |
| [TagResource](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/codeguru/latest/reviewer-api/API_ListTagsForResource.html) | `codeguru-reviewer:TagResource`, `UnTagResource` (the reference's spelling) and `ListTagsForResource` on the association | Tags of associations. |

IAM actions and resources follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/codeguru-reviewer/codeguru-reviewer.json). A list page holds at most 100 items.

## Rules

Every rule ID is `tenkacloud-simulator/<rule>@v1.0`, and every description begins with "Simulator rule, not an Amazon CodeGuru detector." A rule matches one line. Comments are ignored, and the content of string literals is neither matched nor repeated. There is no data flow or type analysis, so a rule can miss a problem or report harmless code.

| Rule | Files | Analysis type | Severity | Reports |
| --- | --- | --- | --- | --- |
| `hardcoded-credential` | both | Security | High | A string literal assigned to a name that contains password, passwd, secret or api key |
| `python-eval` | `.py` | Security | High | A call of `eval` or `exec` |
| `python-shell-true` | `.py` | Security | High | `shell=True` |
| `python-bare-except` | `.py` | CodeQuality | Medium | `except:` without a type |
| `python-mutable-default` | `.py` | CodeQuality | Medium | An empty list or dictionary as a default argument |
| `java-runtime-exec` | `.java` | Security | High | `getRuntime().exec(` |
| `java-string-identity` | `.java` | CodeQuality | Medium | `==` or `!=` beside a string literal, unless a method is called on the literal after the operator |
| `java-print-stack-trace` | `.java` | CodeQuality | Low | `.printStackTrace()` |

As the [user guide](https://docs.aws.amazon.com/codeguru/latest/reviewer-ug/create-code-reviews.html) says, only the language with more files is reviewed, and Java when both have the same number. Both analysis types run unless `AnalysisTypes` names one, a simulator choice. `MeteredLinesOfCodeCount` counts the reviewed lines that are neither blank nor only comment.

## Failed reviews and limits

A review is stored as `Failed` with a `StateReason` and without recommendations when:

- the repository was deleted, lost the tag `codeguru-reviewer=enabled` or has a customer KMS key, or the branch does not exist;
- `aws-codeguru-reviewer.yml` is at the repository root (`ConfigFileState` is `Present`), because its exclusions are not implemented;
- a reviewed file is not UTF-8 text;
- the branch exceeds a simulator limit: 100 files of the reviewed language, 1 MiB of their text, or 100 recommendations.

A Region holds at most 100 associations and 100 reviews. Failed reviews count. No operation deletes a review, so CreateCodeReview first deletes the reviews older than 90 days, which ListCodeReviews no longer lists, with their recommendations; their names are free again. This is a simulator choice.

## Not implemented

- PutRecommendationFeedback, DescribeRecommendationFeedback and ListRecommendationFeedback answer HTTP 501.
- `SourceCodeType` (S3 build artifacts, branch and commit differences, request metadata) is refused with ValidationException.
- GitHub, Bitbucket and S3 repositories, pull request reviews and the suppression file.
