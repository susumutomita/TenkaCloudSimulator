service! {
    name: "s3",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_s3_"),
    capabilities: |_, out| {
        out["provider"] = serde_json::json!("aws");
        out["service"] = serde_json::json!("s3");
        let operations = aws::s3::OPERATIONS;
        out["services"]["s3"] = serde_json::json!({"operations":operations});
        out["operations"] = serde_json::json!(operations);
        // The console offers several pages only in a Region of this list.
        out["regions"] = serde_json::json!(tenka_sim_rules::aws::REGIONS);
        use tenka_sim_rules::store;
        out["limits"] = serde_json::json!({
            "objectBytes": store::MAX_OBJECT_BYTES,
            "storedBytes": store::MAX_STORED_BYTES,
            "buckets": store::MAX_BUCKETS,
            "objects": store::MAX_OBJECTS,
        });
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() {
            return Ok(Some(error(
                StatusCode::FORBIDDEN,
                "Request outside console session scope",
            )));
        }
        Ok(Some(
            aws::s3::handle(db.get()?, &sim.host, &actor.selected, "us-east-1", request)
                .unwrap_or_else(|| handle_public(request)),
        ))
    },
}
