use super::*;

fn intent<'a>(call: &'a Context<'_>, row: &'a Row, input: &'a Input) -> Result<Option<Intent<'a>>> {
    let model = call.service.model();
    let key = model.operations[call.name]
        .input
        .as_ref()
        .and_then(|key| model.shapes.get(key))
        .and_then(|s| replay::member(model.metadata.protocol == "ec2", s))
        .unwrap_or_default();
    Ok(Intent::new(row, call.name, input, key, None)?)
}
fn refs(db: &Connection, call: &Context<'_>, res: &Value, row: &Row) -> Result<()> {
    references::check_refs_in(
        db,
        call.service,
        &call.region,
        res,
        &row.document,
        || Ok(()),
        |_| Ok(()),
    )
}
pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (mut row, parent) = prepare::create(q, res, 0)?;
    q.authorize_target(&row.arn, parent.as_ref())?;
    if row.service == "rds" {
        crate::rds::write::authorize_create(q, &row)?;
    }
    if !row.tags.is_empty()
        && let Some(action) = res["TagOnCreate"].as_str().filter(|s| !s.is_empty())
    {
        q.auth.action(
            &format!("{}:{action}", q.call.service.definition().iam_prefix),
            &row.arn,
        )?;
    }
    refs(q.db, q.call, res, &row)?;
    let now = q.env.now.unix_timestamp();
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    if let Some(request) = intent(q.call, &row, input)? {
        match request.create_replay(&tx, now)? {
            Replay::Current(found) => return Ok(out.output(&found)?),
            Replay::Miss => {}
            Replay::CheckBillingConflict(_) => {
                return Err(store::Error::Invalid("billing hook required").into());
            }
        }
    }
    refs(&tx, q.call, res, &row)?;
    let mut source = None;
    if row.service == "rds" {
        source = crate::rds::write::create(q, &tx, &mut row)?;
    } else if let Some(record) = q.call.spec["Record"].as_str() {
        if record != CONNECTION_RECORD {
            return Err(store::Error::Invalid("unbound create callback").into());
        }
        if let Some(config) = q
            .call
            .request
            .extensions()
            .get::<std::sync::Arc<crate::connections::Connections>>()
        {
            config.record(&mut row);
        }
    }
    match res["CheckCreate"].as_str() {
        Some("elasticache.Resources.cacheCluster.checkCreate") => {
            crate::elasticache::lifecycle::node_budget(&tx, &row)?
        }
        Some("elasticache.Resources.replicationGroup.checkCreate") => {
            crate::elasticache::lifecycle::group_budget(&tx, &row)?
        }
        _ => {}
    }
    admit::insert(&tx, res, &mut row, parent.as_ref())?;
    if row.service == "rds" {
        crate::rds::snapshots::stored(&tx, &row, source.as_ref())?;
        crate::rds::events::record(&tx, &row, q.call.name, q.env.now)?;
    }
    if let Some(request) = intent(q.call, &row, input)? {
        request.record(&tx, now)?;
    }
    let fields = out.output(&row)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(fields)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, parent) = q.lookup(res)?;
    let replay = q.call.spec["Replay"] == true;
    let now = q.env.now.unix_timestamp();
    if replay
        && let Some(request) = intent(q.call, &row, input)?
        && let Replay::Current(current) = request.update_replay(q.db, now)?
    {
        return Ok(out.output(&current)?);
    }
    let mut row = prepare::update(q, res, row, parent.as_ref())?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    refs(&tx, q.call, res, &row)?;
    if row.service == "rds" {
        crate::rds::topology::private_topology(q, &tx, &row)?;
        crate::rds::clusters::updating(&tx, &row, q.env.now)?;
    }
    if row.service == "elasticache" && q.call.spec["CheckUpdate"].is_string() {
        let old = crate::elasticache::current(&tx, &row)?;
        crate::elasticache::lifecycle::modifiable(&tx, &old, &row)?;
    }
    if row.seq == 0 {
        row.seq = write::next_seq(&tx)?;
        write::insert_row(&tx, &row)?;
    } else {
        admit::rename(&tx, res, q.call.spec, &mut row, q.env, q.input)?;
        if replay
            && let Some(request) = intent(q.call, &row, input)?
            && let Replay::Current(current) = request.update_token(&tx, now)?
        {
            return Ok(out.output(&current)?);
        }
        if row.service == "rds" {
            crate::rds::write::update(q, &tx, &mut row)?;
        }
        write::update_row(&tx, &row)?;
    }
    let fields = out.output(&row)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(fields)
}

/// Put creates on absence. A second put merges the supplied members and
/// tags into the same generation-checked resource, preserving its identity.
pub(super) fn put(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let parent = q.parent_row(res)?;
    let call = q.call;
    let mut row = match store::read::find(
        q.db,
        &call.service.definition().model,
        &call.region,
        text(res, "Kind"),
        parent.as_ref().map_or("", |p| p.id.as_str()),
        &q.identifier(res),
    ) {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return create(q, res, input, out);
        }
        Err(err) => return Err(err.into()),
    };
    q.auth
        .target(&row.arn, parent.as_ref(), q.ancestor.as_ref())?;
    members::check_token(call.spec, res, q.input, &row.document).map_err(Failure::from)?;
    let model = call.service.model();
    let shape = model.operations[call.name]
        .input
        .as_deref()
        .unwrap_or_default();
    let tag = crate::tags::tag_member(model, shape);
    for (key, value) in members::flatten(call.spec, q.input) {
        if key == tag
            || (key != text(res, "NameMember") && members::passive(call.service, call.spec, &key))
        {
            continue;
        }
        let target = members::member(res, &key);
        if !members::storable(call.service, res, target) {
            return Err(Failure::from(members::unsupported(call.spec, &key)).into());
        }
        row.document.insert(target.to_string(), value);
    }
    if !tag.is_empty()
        && let Some(value) = q.input.get(tag)
    {
        let member = &model.shapes[shape].members[tag];
        row.tags
            .extend(crate::tags::tags_from(model, &member.shape, value));
        if row.tags.len() > write::MAX_TAGS_PER_RESOURCE {
            return Err(Failure::from(Fault {
                kind: "tags".into(),
                message: format!(
                    "At most {} tags are supported per resource.",
                    write::MAX_TAGS_PER_RESOURCE
                ),
            })
            .into());
        }
    }
    prepare::touch_set(q, &mut row, parent.as_ref())?;
    prepare::rotate(q, res, &mut row)?;
    refs(q.db, call, res, &row)?;
    let tx = crate::mutation::begin(call.request, q.db)?;
    refs(&tx, call, res, &row)?;
    write::update_row(&tx, &row)?;
    let fields = out.output(&row)?;
    crate::mutation::commit(call.request, tx)?;
    Ok(fields)
}
