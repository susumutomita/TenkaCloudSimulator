service! {
    name: "ec2",
    requires: &["iam", "cloudformation"],
    owns: |name: &str| name.starts_with("aws_ec2_") || name.starts_with("aws_ebs_"),
    // The console of one instance shows that instance.
    visible: |actor: &Principal| actor.console_scope.as_ref().is_none_or(|scope| {
        matches!(scope.target, tenka_sim_rules::handoff::Target::InstanceId(_))
    }),
    capabilities: |_, out| {
        out["services"]["ec2"] = aws::ec2::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        // The security groups decide, not the caller. The instance may ask
        // this simulator before it answers, so nothing holds the database.
        if aws::ec2::web::matches(request) {
            db.release();
            let machines = sim.machines.as_deref();
            return Ok(Some(aws::ec2::web::serve(machines, request)));
        }
        if !aws::ec2::matches(request) {
            return Ok(None);
        }
        let role = if actor.is_operator() { "operator" } else { "participant" };
        let handle = |db: &mut Connection<'_>| {
            Ok(aws::ec2::handle(
                db.get()?,
                &sim.host,
                &actor.selected,
                actor.console_scope.as_ref(),
                request,
                &sim.sequence,
                aws::ec2::RoutePages {
                    key: &sim.route_key,
                    gateway_key: &sim.gateway_key,
                    actor: [&actor.authenticated, &actor.selected, role],
                },
            ))
        };
        let behind = sim.machines.as_deref().zip(aws::ec2::revokes(db.get()?, request));
        let Some((machines, (region, stack))) = behind else {
            return handle(db).map(Some);
        };
        // A packet on its way into the machine may need the database first.
        db.release();
        let mut reply = Ok(aws::ec2::busy());
        machines.follow(&region, &stack, &mut || {
            reply = handle(db);
            db.release();
        });
        reply.map(Some)
    },
}
