service! {
    name: "directory",
    requires: &[],
    owns: |_| false,
    capabilities: |sim, out| {
        if let Some(scope) = &sim.sakura {
            out["sakuraDirectory"] = scope.capabilities();
        }
    },
    before: None,
    handle: |sim, actor, request, db| {
        let Some(scope) = &sim.sakura else { return Ok(None); };
        Ok(scope.handle(db.get()?, &actor.selected, actor.console_scope.is_some(), request))
    },
}
