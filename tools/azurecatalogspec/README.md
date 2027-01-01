# Azure catalog export

This offline development command reads the reviewed definitions from
`internal/azure/arm.Providers()`. Run it from the repository root. The
comparison source is Go main `a1349057781508aaa796b991dfedb4e5663f1b3e`.

```sh
git diff --exit-code a1349057781508aaa796b991dfedb4e5663f1b3e -- internal/azure/arm go.mod go.sum
go run ./tools/azurecatalogspec > rust/generated/azure-catalog/bindings.json
go test ./tools/azurecatalogspec
```

The output keeps the Go field names and leaves out zero values. A function
cannot be exported: `Hooks` lists the names of the function fields that a type
has, and `Derived` the members that a function computes. A value of `Generate`
that only a new resource gets is written as `{"$initially": value}`.

`rust/crates/azure/src/arm` serves these definitions together with the pinned
models in `internal/azure/arm/models`. Each name in `Hooks` and `Derived` needs
its counterpart in `arm/hooks/`; a type without one answers 501, and a test
there names the types that are still missing.
