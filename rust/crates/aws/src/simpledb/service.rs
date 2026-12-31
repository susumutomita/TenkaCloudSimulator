service! {
    name: "simpledb",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_simpledb_"),
    capabilities: |_, _, out| out["services"]["simpledb"] = aws::simpledb::capabilities(),
    before: None,
    handle: |sim, actor, request, _| {
        Ok(aws::simpledb::matches(request).then(|| {
            aws::simpledb::handle(
                &sim._state,
                &sim.host,
                &sim.simpledb_key,
                &actor.selected,
                actor.console_scope.is_some(),
                request,
            )
        }))
    },
}
