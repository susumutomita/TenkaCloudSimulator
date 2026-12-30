//! A deployment freezes the complete, path-ordered resource tree. Stage
//! creation reads the stored deployment and its snapshot before accepting it.
use super::*;

pub(crate) fn create_deployment(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    api_id: &str,
    description: &str,
    id_override: &str,
) -> Result<Deployment> {
    if description.len() > 1024 {
        return Err(bad("Deployment description exceeds1024bytes."));
    }
    let generated = random(host)?;
    api(tx, region, api_id)?;
    let mut snapshot = Vec::new();
    let mut methods = 0;
    {
        let mut stmt = tx.prepare(
            "SELECT document FROM aws_apigateway_resources
            WHERE region=? AND api_id=? ORDER BY path",
        )?;
        let mut rows = stmt.query([region, api_id])?;
        while let Some(row) = rows.next()? {
            let item: Resource = decode(&row.get::<_, String>(0)?)?;
            for method in item.resource_methods.values() {
                if method.method_integration.is_none() {
                    return Err(bad("Every deployed method needs an integration."));
                }
                methods += 1;
            }
            snapshot.push(item);
        }
    }
    if methods == 0 {
        return Err(bad("The API contains no methods."));
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_apigateway_deployments WHERE region=? AND api_id=?",
        [region, api_id],
        |r| r.get(0),
    )?;
    if count >= 100 {
        return Err(limit("Local deployments are limited to100perAPI."));
    }
    let item = Deployment {
        id: provisioned(&generated, id_override, false)?,
        created_date: timestamp(host),
        description: description.into(),
    };
    tx.execute(
        "INSERT INTO aws_apigateway_deployments(region,api_id,id,document,snapshot)
        VALUES(?,?,?,?,?)",
        params![region, api_id, item.id, encode(&item), encode(&snapshot)],
    )?;
    Ok(item)
}

pub(crate) fn deployment(
    db: &Connection,
    region: &str,
    api_id: &str,
    id: &str,
) -> Result<(Deployment, Vec<Resource>)> {
    let (raw, frozen): (String, String) = db
        .query_row(
            "SELECT document,snapshot FROM aws_apigateway_deployments
        WHERE region=? AND api_id=? AND id=?",
            [region, api_id, id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing("Deployment does not exist."))?;
    Ok((decode(&raw)?, decode(&frozen)?))
}

pub(crate) fn create_stage(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    api_id: &str,
    name: &str,
    deployment_id: &str,
    variables: &BTreeMap<String, String>,
) -> Result<Stage> {
    if !stage_name(name) || variables.len() > 20 {
        return Err(bad("Use a local stage name and at most20variables."));
    }
    let mut bytes = 0;
    for (key, value) in variables {
        if key.is_empty()
            || !key.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
            || value.is_empty()
            || !value
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-._~:/?#&=,".contains(&b))
        {
            return Err(bad("Invalid stage variable name."));
        }
        bytes += key.len() + value.len();
    }
    if bytes > 4096 {
        return Err(bad("Stage variables exceed4096bytes."));
    }
    deployment(tx, region, api_id, deployment_id)?;
    let (count, exists): (i64, bool) = tx.query_row(
        "SELECT count(*),count(CASE WHEN name=? THEN 1 END)
        FROM aws_apigateway_stages WHERE region=? AND api_id=?",
        [name, region, api_id],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if exists {
        return Err(conflict("Stage already exists."));
    }
    if count >= 10 {
        return Err(limit("Local stages are limited to10perAPI."));
    }
    let now = timestamp(host);
    let item = Stage {
        stage_name: name.into(),
        deployment_id: deployment_id.into(),
        created_date: now,
        last_updated_date: now,
        variables: variables.clone(),
    };
    tx.execute(
        "INSERT INTO aws_apigateway_stages(region,api_id,name,deployment_id,document)
        VALUES(?,?,?,?,?)",
        params![region, api_id, name, deployment_id, encode(&item)],
    )?;
    Ok(item)
}

pub(crate) fn stage(db: &Connection, region: &str, api_id: &str, name: &str) -> Result<Stage> {
    one(
        db,
        "SELECT document FROM aws_apigateway_stages WHERE region=? AND api_id=? AND name=?",
        [region, api_id, name],
        "Stage does not exist.",
    )
}

pub(crate) fn delete_stage(
    tx: &Transaction<'_>,
    region: &str,
    api_id: &str,
    name: &str,
) -> Result<()> {
    let n = tx
        .execute(
            "DELETE FROM aws_apigateway_stages WHERE region=? AND api_id=? AND name=?",
            [region, api_id, name],
        )
        .map_err(waf_error)?;
    if n == 0 {
        return Err(missing("Stage does not exist."));
    }
    Ok(())
}
