service! {
    name: "sts",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_sts_"),
    capabilities: |_, _, _| {},
    before: None,
    handle: |sim, _, request, db| {
        Ok(aws::sts::sts(
            db.get()?,
            &sim.host,
            sim.access.as_ref().map(|a| &a.authority),
            request,
            &sim.sequence,
        ))
    },
}
