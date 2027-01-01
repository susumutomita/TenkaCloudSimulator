service! {
    name: "codeconnections",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_catalog_")
        || name.starts_with("aws_cloudtrail_events")
        || name.starts_with("aws_ec2_prefix_list_entries"),
    catalog: tenka_sim_catalog_integration::codeconnections::service,
    configure: |sim: &Simulator<H>, extensions: &mut http::Extensions| {
        extensions.insert(sim.connections.clone());
    },
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| out["services"]["catalog"] = crate::catalog::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if !crate::catalog::owns(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        let turn = crate::catalog::turn(request, &sim.catalog);
        let reply = crate::catalog::handle(db.get()?, &sim.host, &actor.selected, request, &sim.catalog).ok_or(())?;
        let Some(turn) = turn.filter(|turn| turn.asked()) else {
            return Ok(Some(reply));
        };
        // Nobody else waits for the database while the local model generates.
        db.release();
        crate::catalog::generate(&turn, request, &sim.catalog);
        let reply = crate::catalog::handle(db.get()?, &sim.host, &actor.selected, request, &sim.catalog).ok_or(())?;
        Ok(Some(reply))
    },
}
