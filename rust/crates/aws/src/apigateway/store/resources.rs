//! The editable resource hierarchy is separate from deployment snapshots.
use super::*;

pub(crate) fn resource(db: &Connection, region: &str, api_id: &str, id: &str) -> Result<Resource> {
    one(
        db,
        "SELECT document FROM aws_apigateway_resources WHERE region=? AND api_id=? AND id=?",
        [region, api_id, id],
        "API resource does not exist.",
    )
}

pub(crate) fn resources(
    db: &Connection,
    region: &str,
    api_id: &str,
    after: &str,
    limit: usize,
) -> Result<Vec<Resource>> {
    api(db, region, api_id)?;
    many(
        db,
        "SELECT document FROM aws_apigateway_resources
        WHERE region=? AND api_id=? AND id>? ORDER BY id LIMIT ?",
        params![region, api_id, after, limit as i64],
    )
}

pub(crate) fn create_resource(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    api_id: &str,
    parent: &str,
    part: &str,
    id_override: &str,
) -> Result<Resource> {
    if !path_part(part) || part.len() > 128 || matches!(part, "." | "..") {
        return Err(bad("Unsupported API resource path part."));
    }
    let generated = random(host)?;
    api(tx, region, api_id)?;
    let owner = resource(tx, region, api_id, parent)?;
    if owner.path_part.ends_with("+}") {
        return Err(bad("A greedy resource cannot have descendants."));
    }
    let path = format!(
        "{}/{}",
        owner.path.strip_suffix('/').unwrap_or(&owner.path),
        part
    );
    if path.len() > 1024 {
        return Err(bad("Local resource paths are limited to1024bytes."));
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_apigateway_resources WHERE region=? AND api_id=?",
        [region, api_id],
        |r| r.get(0),
    )?;
    if count >= 100 {
        return Err(limit("The local resource limit is100perAPI."));
    }
    let siblings: Vec<Resource> = many(
        tx,
        "SELECT document FROM aws_apigateway_resources WHERE region=? AND api_id=? AND parent_id=?",
        [region, api_id, parent],
    )?;
    if siblings
        .iter()
        .any(|s| s.path_part == part || s.path_part.starts_with('{') && part.starts_with('{'))
    {
        return Err(conflict(
            "A matching or variable sibling resource already exists.",
        ));
    }
    let item = Resource {
        id: provisioned(&generated, id_override, false)?,
        parent_id: parent.into(),
        path_part: part.into(),
        path,
        ..Default::default()
    };
    tx.execute(
        "INSERT INTO aws_apigateway_resources(region,api_id,id,parent_id,path,document)
        VALUES(?,?,?,?,?,?)",
        params![region, api_id, item.id, parent, item.path, encode(&item)],
    )?;
    Ok(item)
}

pub(crate) fn delete_resource(
    tx: &Transaction<'_>,
    region: &str,
    api_id: &str,
    id: &str,
) -> Result<()> {
    if resource(tx, region, api_id, id)?.parent_id.is_empty() {
        return Err(bad("The API root resource cannot be deleted."));
    }
    // Follow parent IDs instead of matching paths containing SQL wildcard characters.
    tx.execute(
        "WITH RECURSIVE subtree(id) AS (
        SELECT id FROM aws_apigateway_resources WHERE region=?1 AND api_id=?2 AND id=?3
        UNION ALL SELECT child.id FROM aws_apigateway_resources child JOIN subtree parent
        ON child.parent_id=parent.id WHERE child.region=?1 AND child.api_id=?2)
        DELETE FROM aws_apigateway_resources WHERE region=?1 AND api_id=?2
        AND id IN (SELECT id FROM subtree)",
        [region, api_id, id],
    )?;
    Ok(())
}

fn save(tx: &Transaction<'_>, region: &str, api_id: &str, id: &str, item: &Resource) -> Result<()> {
    tx.execute(
        "UPDATE aws_apigateway_resources SET document=? WHERE region=? AND api_id=? AND id=?",
        params![encode(item), region, api_id, id],
    )?;
    Ok(())
}

pub(crate) fn put_method(
    tx: &Transaction<'_>,
    region: &str,
    api_id: &str,
    id: &str,
    method: &str,
    required: &BTreeMap<String, bool>,
) -> Result<Method> {
    if !http_method(method) {
        return Err(bad("Unsupported HTTP method."));
    }
    let mut item = resource(tx, region, api_id, id)?;
    if required.iter().any(|(name, value)| {
        name != "method.request.path.proxy" || !*value || item.path_part != "{proxy+}"
    }) {
        return Err(bad(
            "Only the declared greedy path parameter binding is supported.",
        ));
    }
    if item.resource_methods.contains_key(method) {
        return Err(conflict("Method already exists."));
    }
    let definition = Method {
        http_method: method.into(),
        authorization_type: "NONE".into(),
        request_parameters: required.clone(),
        ..Default::default()
    };
    item.resource_methods
        .insert(method.into(), definition.clone());
    save(tx, region, api_id, id, &item)?;
    Ok(definition)
}

pub(crate) fn put_integration(
    tx: &Transaction<'_>,
    region: &str,
    api_id: &str,
    id: &str,
    method: &str,
    uri: &str,
) -> Result<Integration> {
    let prefix = format!("arn:aws:apigateway:{region}:lambda:path/2015-03-31/functions/");
    let target = uri
        .strip_prefix(&prefix)
        .and_then(|s| s.strip_suffix("/invocations"))
        .ok_or_else(|| bad("Only local Lambda AWS_PROXY integration URIs are supported."))?;
    if !target
        .strip_prefix(&format!("arn:aws:lambda:{region}:000000000000:function:"))
        .is_some_and(tenka_sim_rules::lambda::name)
    {
        return Err(bad(
            "Integration must target an unqualified local function in the same region.",
        ));
    }
    let mut item = resource(tx, region, api_id, id)?;
    let definition = item
        .resource_methods
        .get_mut(method)
        .ok_or_else(|| missing("Method does not exist."))?;
    let integration = Integration {
        r#type: "AWS_PROXY".into(),
        http_method: "POST".into(),
        uri: uri.into(),
        timeout_in_millis: 29000,
    };
    definition.method_integration = Some(integration.clone());
    save(tx, region, api_id, id, &item)?;
    Ok(integration)
}
