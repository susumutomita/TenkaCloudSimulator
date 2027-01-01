# GCP catalog export

This offline development command reads the reviewed bindings from
`internal/gcp/catalog.APIs()`. Run from the repository root. The comparison
source is Go main `a1349057781508aaa796b991dfedb4e5663f1b3e`. Verify the
catalog and module files against that commit before generating files.

```sh
git diff --exit-code a1349057781508aaa796b991dfedb4e5663f1b3e -- internal/gcp/catalog go.mod go.sum
go run ./tools/gcpcatalogspec > rust/generated/gcp-catalog/bindings.json
go run ./tools/gcpcatalogspec -fixture > rust/generated/gcp-catalog/steps.json
go test ./tools/gcpcatalogspec
```

Each API's Key selects the existing pinned
`internal/gcp/catalog/models/<Key>.json`. Look up each Bindings key in that
model's methods. The output preserves Go field names, omits zero values
and represents regular expressions as text. Hook names are diagnostic.
Use the API key, method ID and hook field to identify a dependency.
DefinitionOnly is true only for bindings without function fields on the
binding or its directly named collection. The 43 APIs have 790 bindings.
616 in 42 APIs meet this criterion. The remaining 174 have binding hooks
alone (146), collection hooks alone (17), or both (11).

`rust/crates/gcp/src/catalog` serves these bindings. Each name in Hooks and
in a collection's hooks needs its counterpart in `hooks/`; a test there fails
for a name without one. Order keeps the order of the methods in the Go review,
which the API descriptors show. A method outside the bindings returns 501.

The fixture uses Go's catalog HTTP handler with the synthetic owner,
a fixed UTC clock (2026-11-06T12:00:00Z), and fresh in-memory SQLite.
Paths are relative to `/_simulator/providers/gcp`. Replay the seven
steps in order with the same clock and project. A null Body means no
request body. Compare status, JSON response and sorted resource rows
after each request. Five distinct Cloud Logging exclusion configuration
methods cover creation, reading, listing, editing and deletion. No log
entries are involved. This does not test the CLI or Rust integration.
