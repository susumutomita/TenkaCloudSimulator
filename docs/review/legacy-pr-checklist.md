# リポジトリ固有のレビュー補足

## Result and acceptance criteria

Describe the observable behavior and the supported scope.

## Compatibility

Explain protocol, capability, schema, or cross-repository impact. State unsupported behavior and migration/recovery steps.

## Validation

- [ ] `make before-commit`
- [ ] The changed operations were run once against the built simulator
- [ ] `TLA_JAR=... make formal` for modeled transition changes
- [ ] `make cross-check` for runtime/platform changes
- [ ] UI loading, empty, error, success, and responsive states checked where relevant

Which part of the structure now prevents the same mistake (a type, one shared handler, the check at start, a build that refuses it)? If a new test was needed, say why structure could not hold the rule.

Record executed commands, evidence, and unverified conditions. A compile check is not runtime validation; bounded model checking is not a proof of the entire implementation.

## Remaining risks

List concrete limitations, attribution/license issues, security checks that could not run, and follow-up work. Do not describe unimplemented providers/APIs as supported.
