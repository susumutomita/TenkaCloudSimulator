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
    handle: |sim, actor, request, _| {
        let Some(scope) = &sim.sakura else { return Ok(None); };
        Ok(scope.handle(&actor.selected, actor.console_scope.is_some(), request))
    },
}
