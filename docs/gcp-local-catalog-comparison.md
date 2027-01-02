# Local GCP comparison fixtures

The base is develop at `402d545a`. Count each method once per service. The
candidate adds 25 methods across five services when their features are enabled.
The first three rows cover 19 methods. Review and compare the last six catalog
reads separately. These counts describe registrations, not Go comparison results.

| Rust feature | New methods | Count |
| --- | --- | ---: |
| gcp-cloudtasks | projects.locations.{list,get}, projects.locations.queues.{create,list,get,patch,delete} | 7 |
| gcp-datastudio | assets.search, assets.delete, assets.undelete | 3 |
| gcp-telcoautomation | ListBlueprints, CreateBlueprint, GetBlueprint, UpdateBlueprint, DeleteBlueprint, ProposeBlueprint, RejectBlueprint, ApproveBlueprint, ListBlueprintRevisions | 9 |
| gcp-cloudfunctions | projects.locations.list, projects.locations.runtimes.list | 2 |
| gcp-eventarc | projects.locations.{list,get}, projects.locations.providers.{list,get} | 4 |

The two Telco public blueprint reads already existed. Cloud SQL labels and
maintenance windows, Storage bucket validation and Scheduler calendar rules
are regression coverage with zero additional registrations. Default feature
selection is unchanged.

## Synthetic requests for the comparison owner

Use the local simulator provider prefix `/_simulator/providers/gcp/` and
project `tenkacloud-local`. Use a fresh isolated state per service. The named
tests under `rust/crates/simulator/tests/` contain request bodies and assertions.
Follow each simulator's own page tokens. Record any differences in raw responses.

* `gcp_cloudtasks.rs` starts empty at `cloudtasks/v2`. List locations and get
  `us-central1`. List empty queues, get missing `jobs`, create it with
  `minBackoff=1s` and `maxAttempts=3`, repeat creation and get the definition.
  Check rejected limits (-2 attempts, 501 dispatches per second), then patch
  the rate to 5. Upsert `test`, page the two definitions one at a time, delete
  `jobs` and repeat the missing lookup. Only use empty queues in Go.
* `gcp_datastudio.rs` checks a 403 on an unconfigured Rust database. Compare
  positive requests only with equivalent synthetic user and report fixtures on
  both sides. Use analyst@example.invalid and the budget and sales reports
  from the test. Search REPORT with page size 1, trash sales, search including
  trashed assets, undelete and search again. If fixture support is absent,
  mark these requests pending.
* `gcp_telcoautomation.rs` requires the existing local Telco option. Under
  `telcoautomation/v1` use the us-central1 lab blueprint collection. Create
  training from local-example with the inert north text fixture, propose,
  reject, propose again, approve the local revision, update files to south,
  read draft and revision 1, list drafts and revisions, delete and check 404.
  No deployment or cluster creation is involved.
* `gcp_cloudfunctions.rs` starts empty at `cloudfunctions/v2`. List five
  locations with and without paging and list runtimes in each. Check the
  Python 3.12 dates. Individual location GET remains unsupported.
* `gcp_eventarc.rs` starts empty at `eventarc/v1`. List and get seven
  locations including us and eu. List providers and get the Cloud Storage
  provider in each. Compare all three event descriptions as text only.
  Use negative page size for a validation error in both catalogs.

## Error text and exclusions

Static source inspection of `internal/gcp/cloudtasks/queues.go` agrees with
the Rust missing and duplicate queue messages and the retry and rate limits.
For an unknown Eventarc provider, `internal/gcp/eventarc/http.go` says
“It delivers the events of storage.googleapis.com.” Rust returns 404 with
“The catalog lists storage.googleapis.com.” Record the wording difference.
This catalog does not deliver events.

The two queue guards are Rust-only preservation tests. One database contains
a retained name and another contains only an inert task row. PATCH and DELETE
must return 501 without changing either queue. Never send the task fixture to
Go. Exclude task operations, functions, deployments, triggers, delivery,
sharing, credentials and external calls from these comparisons.
