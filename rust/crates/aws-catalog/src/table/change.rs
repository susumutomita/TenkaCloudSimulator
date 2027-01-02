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
fn refs(db: &Connection, account: &str, call: &Context<'_>, res: &Value, row: &Row) -> Result<()> {
    if row.service == "groundstation" && row.kind == "missionProfile" {
        crate::inventory::settings::local_profile(row, account)?;
    }
    references::check_refs_in(
        db,
        call.service,
        &call.region,
        res,
        &row.document,
        || Ok(()),
        |target| {
            if let Some(Hook::Reference(check)) = call.service.attached(res, "CheckRef") {
                check(row, target)?;
            } else if row.service == "kafka" && msk::resource_hook(res, "CheckRef") {
                msk::check_configuration(account, row, target)?;
            }
            Ok(())
        },
    )
}
/// Run the attached function of a site on the row of this transaction.
pub(crate) fn stored(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &rusqlite::Transaction<'_>,
    spec: &Value,
    key: &str,
    row: &mut Row,
) -> Result<()> {
    if let Some(Hook::Stored(run)) = q.call.service.attached(spec, key) {
        run(q, tx, row)?;
    }
    Ok(())
}
/// The stored row, unless another request has changed it meanwhile. The write
/// then fails on its generation, never on a check of a row it did not read.
pub(crate) fn unchanged(
    tx: &rusqlite::Transaction<'_>,
    res: &Value,
    q: &Lookup<'_, '_, '_, '_>,
    row: &Row,
) -> Result<Option<Row>> {
    let mut found = match store::read::find_arn(tx, &row.service, &row.arn) {
        Ok(found) => found,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Ok(None),
        Err(err) => return Err(err.into()),
    };
    if (found.seq, found.generation) != (row.seq, row.generation) {
        return Ok(None);
    }
    if let Some(Hook::At(at)) = q.call.service.attached(res, "At") {
        at(&mut found.document, q.env.now);
    }
    Ok(Some(found))
}
pub(crate) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let spec = q.call.spec;
    let (mut row, parent) = prepare::create(q, res, 0)?;
    let now = q.env.now.unix_timestamp();
    let video = row.service == "kinesisvideo" && q.call.name == "CreateStream";
    let mut attempts = 0;
    let tx = loop {
        let ms = if video {
            Some(crate::kinesisvideo::candidate(q.db, &mut row, q.env.now)?)
        } else {
            None
        };
        if row.service == "kafka" && q.call.name == "CreateCluster" {
            q.auth.msk_create(&row)?;
        } else {
            q.authorize_target(&row.arn, parent.as_ref())?;
        }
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
        if row.service == "deadline"
            && matches!(row.kind.as_str(), "queue" | "fleet")
            && let Some(crate::raw::Raw::String(role)) = row.document.get("roleArn")
        {
            q.auth.action("iam:PassRole", role)?;
        }
        refs(q.db, q.env.account, q.call, res, &row)?;

        let tx = crate::mutation::begin(q.call.request, q.db)?;

        if let Some(ms) = ms
            && !crate::kinesisvideo::claim(&tx, ms)?
        {
            attempts += 1;
            if attempts >= 8 {
                return Err(store::Error::Modeled(
                    Fault::invalid("Concurrent stream creation is busy."),
                    "ClientLimitExceededException",
                )
                .into());
            }
            row.arn = q.env.arn(text(res, "ARN"), &row, parent.as_ref(), q.input);
            continue;
        }
        break tx;
    };
    if let Some(request) = intent(q.call, &row, input)? {
        match request.create_replay(&tx, now)? {
            Replay::Current(found) => return Ok(out.output(&found)?),
            Replay::Miss => {}
            Replay::CheckBillingConflict(_) => {
                return Err(store::Error::Invalid("billing hook required").into());
            }
        }
    }
    refs(&tx, q.env.account, q.call, res, &row)?;
    let mut source = None;
    if row.service == "rds" {
        source = crate::rds::write::create(q, &tx, &mut row)?;
    } else if rtb::handles(q.call.service, q.call.spec) && q.call.name == "CreateLink" {
        rtb::request(&tx, q, res, &row)?;
    } else if q.call.name == "CreateSchema" && schemas::handles(q.call.service, q.call.spec) {
        schemas::record(&tx, q, &mut row)?;
    } else if let Some(Hook::Stored(_)) = q.call.service.attached(q.call.spec, "Record") {
        // Recorded below, after the checks of the new row.
    } else if let Some(record) = q
        .call
        .spec
        .get("Record")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        && !q
            .call
            .service
            .hooks
            .is_some_and(|h| h.record == record && (h.insert)(q.call.request, &mut row))
    {
        return Err(store::Error::Invalid("record hook required").into());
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
    stored(q, &tx, res, "CheckCreate", &mut row)?;
    stored(q, &tx, spec, "Record", &mut row)?;
    admit::insert(&tx, res, &mut row, parent.as_ref())?;
    if let Some(Hook::Stored(complete)) = q.call.service.completion(q.call.name) {
        complete(q, &tx, &mut row)?;
    }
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
    let spec = q.call.spec;
    let (row, parent) = q.lookup(res)?;
    if row.service == "deadline"
        && matches!(row.kind.as_str(), "queue" | "fleet")
        && let Some(crate::raw::Raw::String(role)) = q.input.get("roleArn")
    {
        q.auth.action("iam:PassRole", role)?;
    }
    let replay = q.call.spec["Replay"] == true;
    let now = q.env.now.unix_timestamp();
    if replay
        && let Some(request) = intent(q.call, &row, input)?
        && let Replay::Current(current) = request.update_replay(q.db, now)?
    {
        return Ok(out.output(&current)?);
    }
    let answering = rtb::handles(q.call.service, q.call.spec)
        && matches!(q.call.name, "AcceptLink" | "RejectLink");
    if answering {
        rtb::answerable(&row)?;
    }
    // update_row checks the same sequence and generation at commit.
    if resource_groups::replacement(q.call.service, q.call.spec) {
        resource_groups::require_query(&row.document)?;
    }
    let mut row = prepare::update(q, res, row, parent.as_ref())?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    refs(&tx, q.env.account, q.call, res, &row)?;
    if timestream::table_update(&q.call.service.definition().model, q.call.spec) {
        timestream::update_retention(&tx, &row, q.env.now)?;
    }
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
        let update = q.call.service.attached(q.call.spec, "CheckUpdate");
        let replacement = q.call.service.attached(q.call.spec, "CheckReplacement");
        if (update.is_some() || replacement.is_some())
            && let Some(previous) = unchanged(&tx, res, q, &row)?
        {
            match update {
                Some(Hook::Update(check)) => check(q, &tx, &previous, &row)?,
                Some(Hook::Amend(check)) => check(q, &tx, &previous, &mut row)?,
                _ => {}
            }
            if let Some(Hook::Replacement(check)) = replacement {
                check(&previous.document, &row.document)?;
            }
        }
        admit::rename(&tx, res, q.call.spec, &mut row, q.env, q.input)?;
        if replay
            && let Some(request) = intent(q.call, &row, input)?
            && let Replay::Current(current) = request.update_token(&tx, now)?
        {
            return Ok(out.output(&current)?);
        }
        if answering {
            rtb::answer(&tx, &row)?;
        }
        if q.call.name == "UpdateSchema" && schemas::handles(q.call.service, q.call.spec) {
            schemas::record(&tx, q, &mut row)?;
        }
        if row.service == "rds" {
            crate::rds::write::update(q, &tx, &mut row)?;
        }
        stored(q, &tx, spec, "Record", &mut row)?;
        write::update_row(&tx, &row)?;
    }
    let fields = out.output(&row)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(fields)
}

/// The reference implementation also has transaction guards and side
/// effects outside the generated declarations. Never commit a generic
/// row in place of an absent workflow.
pub(super) fn requires_workflow(model: &str, action: &str, kind: &str, name: &str) -> bool {
    match action {
        "create" if model == "mediapackage-vod" => {
            (kind, name) != ("packagingGroup", "CreatePackagingGroup")
        }
        "create" => matches!(
            (model, kind),
            (
                "billingconductor"
                    | "budgets"
                    | "mwaa"
                    | "m2"
                    | "workspaces-thin-client"
                    | "grafana"
                    | "appflow",
                _
            ) | (
                "chatbot",
                "chimeWebhookConfiguration"
                    | "slackChannelConfiguration"
                    | "teamsChannelConfiguration"
            ) | ("route53-recovery-control-config", "cluster")
                | ("cloud9", "environment")
                | ("macie2", "classificationJob")
                | ("wellarchitected", "workload")
                | ("workspaces-web", "networkSettings")
        ),
        "update" => {
            matches!(
                (model, name),
                ("resource-explorer-2", "UpdateIndexType")
                    | ("budgets", "UpdateBudget")
                    | ("timestream-write", "UpdateTable")
                    | (
                        "kinesis",
                        "IncreaseStreamRetentionPeriod" | "DecreaseStreamRetentionPeriod"
                    )
                    | ("m2", "UpdateApplication")
                    | (
                        "appflow" | "billingconductor" | "grafana" | "mediapackage-vod",
                        _
                    )
            ) || matches!(
                (model, kind),
                ("workspaces-web", "networkSettings" | "userSettings")
                    | (
                        "chatbot",
                        "chimeWebhookConfiguration"
                            | "slackChannelConfiguration"
                            | "teamsChannelConfiguration"
                    )
                    | ("entityresolution", "schemaMapping" | "matchingWorkflow")
            )
        }
        "delete" => matches!(
            (model, kind),
            ("billingconductor" | "elasticbeanstalk" | "sso-admin", _)
                | ("route53-recovery-control-config", "cluster")
                | ("workspaces-web", "portal")
                | (
                    "appconfig",
                    "environment" | "configurationProfile" | "deploymentStrategy"
                )
        ),
        _ => false,
    }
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
    refs(q.db, q.env.account, call, res, &row)?;
    let tx = crate::mutation::begin(call.request, q.db)?;
    refs(&tx, q.env.account, call, res, &row)?;
    write::update_row(&tx, &row)?;
    let fields = out.output(&row)?;
    crate::mutation::commit(call.request, tx)?;
    Ok(fields)
}
