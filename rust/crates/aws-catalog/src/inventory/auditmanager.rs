//! Regional custom control and framework definitions. No assessment execution,
//! evidence collection, settings or report access.
use super::*;
use crate::{
    admit,
    generate::Generator,
    mutation, prepare,
    store::{Row, read, write},
};
use rusqlite::Connection;
use std::collections::BTreeSet;

const MODEL: &str = "auditmanager";
const FRAMEWORK: &str = "assessmentFramework";
const CONTROL: &str = "control";
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "auditmanager.CreateControl.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
    ("auditmanager.CreateControl", Hook::Handle(control)),
    ("auditmanager.UpdateControl", Hook::Handle(control)),
    ("auditmanager.GetControl", Hook::Handle(attach::generic)),
    ("auditmanager.ListControls", Hook::Handle(attach::generic)),
    ("auditmanager.DeleteControl.handle", Hook::Handle(delete)),
    (
        "auditmanager.CreateAssessmentFramework.check",
        Hook::Check(|f| check_tags(f)),
    ),
    (
        "auditmanager.CreateAssessmentFramework.handle",
        Hook::Handle(save),
    ),
    (
        "auditmanager.UpdateAssessmentFramework.handle",
        Hook::Handle(save),
    ),
    (
        "auditmanager.GetAssessmentFramework.handle",
        Hook::Handle(get),
    ),
    (
        "auditmanager.ListAssessmentFrameworks.handle",
        Hook::Handle(list),
    ),
    (
        "auditmanager.DeleteAssessmentFramework.handle",
        Hook::Handle(delete),
    ),
    ("auditmanager.TagResource", Hook::Handle(tags)),
    ("auditmanager.UntagResource", Hook::Handle(tags)),
    ("auditmanager.ListTagsForResource", Hook::Handle(tags)),
];

fn invalid(message: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(message).into()
}

fn check_tags(fields: &Fields) -> attach::Checked {
    static KEY: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"^[a-zA-Z+-=._:/]+$").unwrap());
    if let Some(Raw::Object(tags)) = fields.get("tags") {
        for key in tags.keys() {
            if key.starts_with("aws:") || !KEY.is_match(key) {
                return Err(invalid(format!(
                    "Tag key {key:?} must match ^(?!aws:)[a-zA-Z+-=._:/]+$."
                )));
            }
        }
    }
    Ok(())
}

fn arn(q: &Lookup, kind: &str, id: &str) -> String {
    format!(
        "arn:aws:auditmanager:{}:{}:{kind}/{id}",
        q.call.region, q.env.account
    )
}

fn unavailable() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only standalone Audit Manager control and framework definitions are supported.",
    )
}

fn tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    check_tags(q.input)?;
    let target = text(q.input, "resourceArn");
    if ![CONTROL, FRAMEWORK]
        .iter()
        .any(|k| target.starts_with(&arn(q, k, "")))
    {
        return Err(unavailable().into());
    }
    attach::generic(q, input, out)
}

// The Go assessment workflow can collect evidence before a mutation. Never
// change the definitions in a Region with assessments that need that workflow.
pub(crate) fn standalone(db: &Connection, region: &str) -> Result<()> {
    if read::count_kind(db, MODEL, region, "assessment", "")? != 0 {
        return Err(unavailable().into());
    }
    Ok(())
}

fn authorize_tags(q: &mut Lookup, r: &Row) -> Result<()> {
    if !r.tags.is_empty() {
        q.auth.action("auditmanager:TagResource", &r.arn)?;
    }
    Ok(())
}

fn control(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    let res = attach::resource(q, CONTROL)?;
    let creating = q.call.name == "CreateControl";
    let mut row = if creating {
        check_tags(q.input)?;
        let (row, _) = prepare::create(q, res, 0)?;
        q.authorize_target(&row.arn, None)?;
        authorize_tags(q, &row)?;
        row
    } else {
        let (old, _) = q.lookup(res)?;
        prepare::update(q, res, old, None)?
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    standalone(&tx, &q.call.region)?;
    if creating {
        admit::insert(&tx, res, &mut row, None)?;
    } else {
        admit::rename(&tx, res, q.call.spec, &mut row, q.env, q.input)?;
        write::update_row(&tx, &row)?;
    }
    let response = out.output(&row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(response)
}

fn find(db: &Connection, region: &str, kind: &str, id: &str) -> Result<Row> {
    match read::find_by(db, MODEL, region, kind, "", id, "id") {
        Ok(r) => Ok(r),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let mut err = attach::fault(
                "notfound",
                "ResourceNotFoundException",
                format!("The {kind} {id} does not exist in this Region."),
            );
            err.fields = attach::document(&json!({"resourceId":id,"resourceType":kind}))?;
            Err(err.into())
        }
        Err(e) => Err(e.into()),
    }
}

fn uuid(q: &mut Lookup) -> Result<String> {
    Ok(Generator::parse("uuid")
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| attach::internal())?)
}

fn array(value: &Value) -> Result<&Vec<Value>> {
    value.as_array().ok_or_else(|| attach::internal().into())
}
fn string(value: &Value) -> Result<&str> {
    value.as_str().ok_or_else(|| attach::internal().into())
}

// Persist only control IDs. A framework read joins the live definitions.
fn sets(
    q: &mut Lookup,
    input: &Value,
    known: &BTreeSet<&str>,
) -> Result<(Vec<Value>, Vec<String>)> {
    let mut names = BTreeSet::new();
    let mut ids = BTreeSet::new();
    let mut seen = BTreeSet::new();
    let mut controls = vec![];
    let mut result = vec![];
    for set in array(input)? {
        let name = string(&set["name"])?;
        if !names.insert(name) {
            return Err(invalid(format!("Control set name {name:?} is repeated; an assessment identifies a control set by its name.")).into());
        }
        let id = if let Some(id) = set["id"].as_str() {
            if !known.contains(id) || !ids.insert(id) {
                return Err(invalid(format!(
                    "Control set id {id:?} is not a distinct control set of this framework."
                ))
                .into());
            }
            id.to_owned()
        } else {
            uuid(q)?
        };
        let mut members = vec![];
        let mut unique = BTreeSet::new();
        // Create allows an empty set by omitting controls. Update requires it.
        let entries = set.get("controls").map(array).transpose()?;
        for member in entries.into_iter().flatten() {
            let c = string(&member["id"])?;
            if !unique.insert(c) {
                return Err(
                    invalid(format!("Control {c} is repeated in control set {name:?}.")).into(),
                );
            }
            members.push(c);
            if seen.insert(c) {
                controls.push(c.to_owned());
            }
        }
        result.push(json!({"id":id,"name":name,"controls":members}));
    }
    Ok((result, controls))
}

fn metadata(r: &Row, doc: &Value) -> Value {
    let mut value = json!({"arn":r.arn,"id":r.id,"type":"Custom"});
    for key in [
        "name",
        "description",
        "complianceType",
        "createdAt",
        "lastUpdatedAt",
    ] {
        if let Some(v) = doc.get(key) {
            value[key] = v.clone();
        }
    }
    value
}

fn view(q: &Lookup, db: &Connection, r: &Row) -> Result<Fields> {
    let doc = attach::plain(&r.document)?;
    let mut value = metadata(r, &doc);
    value["tags"] = json!(r.tags);
    let mut result = vec![];
    for set in array(&doc["controlSets"])? {
        let mut controls = vec![];
        for id in array(&set["controls"])? {
            let control = find(db, &r.region, CONTROL, string(id)?)?;
            let mut item = attach::plain(&control.document)?;
            item["id"] = json!(control.id);
            item["arn"] = json!(control.arn);
            controls.push(item);
        }
        result.push(json!({"name":set["name"],"id":set["id"],"controls":controls}));
    }
    value["controlSets"] = Value::Array(result);
    attach::reply(q, &json!({"framework":value}))
}

fn save(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let input = attach::plain(q.input)?;
    let creating = q.call.name == "CreateAssessmentFramework";
    let now = stamp::format(q.env.now);
    let (mut row, mut doc, groups, controls, tx) = if creating {
        let (groups, controls) = sets(q, &input["controlSets"], &BTreeSet::new())?;
        let id = uuid(q)?;
        let row = Row {
            service: MODEL.into(),
            region: q.call.region.clone(),
            kind: FRAMEWORK.into(),
            arn: arn(q, FRAMEWORK, &id),
            id,
            tags: attach::requested_tags(q, "tags"),
            ..Default::default()
        };
        q.auth.authorize(&row.arn)?;
        for id in &controls {
            q.auth.authorize(&arn(q, CONTROL, id))?;
        }
        authorize_tags(q, &row)?;
        let tx = mutation::begin(q.call.request, q.db)?;
        if read::count_kind(&tx, MODEL, &row.region, FRAMEWORK, "")? >= 100 {
            return Err(attach::fault(
                "limit",
                "ServiceQuotaExceededException",
                "The Region already has 100 custom frameworks, the default quota.",
            )
            .into());
        }
        (row, json!({"createdAt":now}), groups, controls, tx)
    } else {
        let id = string(&input["frameworkId"])?;
        q.auth.authorize(&arn(q, FRAMEWORK, id))?;
        for set in array(&input["controlSets"])? {
            for entry in array(&set["controls"])? {
                q.auth.authorize(&arn(q, CONTROL, string(&entry["id"])?))?;
            }
        }
        let tx = mutation::begin(q.call.request, q.db)?;
        let row = find(&tx, &q.call.region, FRAMEWORK, id)?;
        let doc = attach::plain(&row.document)?;
        let known = array(&doc["controlSets"])?
            .iter()
            .map(|v| string(&v["id"]))
            .collect::<Result<BTreeSet<_>>>()?;
        let (groups, controls) = sets(q, &input["controlSets"], &known)?;
        (row, doc, groups, controls, tx)
    };
    standalone(&tx, &row.region)?;
    for id in controls {
        find(&tx, &row.region, CONTROL, &id)?;
    }
    for key in ["name", "description", "complianceType"] {
        if let Some(v) = input.get(key) {
            doc[key] = v.clone();
        }
    }
    doc["controlSets"] = Value::Array(groups);
    doc["lastUpdatedAt"] = json!(now);
    row.document = attach::document(&doc)?;
    if creating {
        row.seq = write::next_seq(&tx)?;
        write::insert_row(&tx, &row)?;
    } else {
        write::update_row(&tx, &row)?;
    }
    let result = view(q, &tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

fn get(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let id = text(q.input, "frameworkId");
    q.auth.authorize(&arn(q, FRAMEWORK, id))?;
    let tx = q.db.unchecked_transaction()?;
    view(q, &tx, &find(&tx, &q.call.region, FRAMEWORK, id)?)
}

fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let scope = text(q.input, "frameworkType");
    let region = &q.call.region;
    let after = match q.input.get("nextToken") {
        Some(Raw::String(t)) => page::page_after(t, q.call.name, region, scope)
            .ok_or_else(|| invalid("The nextToken does not belong to this request."))?,
        _ => 0,
    };
    q.auth.authorize("*")?;
    let mut result = json!({"frameworkMetadataList":[]});
    if scope == "Custom" {
        let mut items = vec![];
        let mut last = 0;
        for row in read::list(q.db, MODEL, region, FRAMEWORK, "")?
            .iter()
            .filter(|r| r.seq > after)
        {
            if items.len() == limit(input, 100) {
                result["nextToken"] = json!(page::page_token(q.call.name, region, scope, last));
                break;
            }
            last = row.seq;
            let doc = attach::plain(&row.document)?;
            let mut item = metadata(row, &doc);
            let groups = array(&doc["controlSets"])?;
            let mut n = 0;
            for set in groups {
                n += array(&set["controls"])?.len();
            }
            item["controlsCount"] = json!(n);
            item["controlSetsCount"] = json!(groups.len());
            items.push(item);
        }
        result["frameworkMetadataList"] = Value::Array(items);
    }
    attach::reply(q, &result)
}

fn delete(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let (kind, key) = if q.call.name == "DeleteControl" {
        (CONTROL, "controlId")
    } else {
        (FRAMEWORK, "frameworkId")
    };
    let id = text(q.input, key);
    let region = &q.call.region;
    q.auth.authorize(&arn(q, kind, id))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    standalone(&tx, region)?;
    let row = find(&tx, region, kind, id)?;
    write::delete_row(&tx, &row)?;
    if kind == CONTROL {
        for mut frame in read::list(&tx, MODEL, region, FRAMEWORK, "")? {
            let mut changed = false;
            let Some(Raw::Array(groups)) = frame.document.get_mut("controlSets") else {
                return Err(attach::internal().into());
            };
            for group in groups {
                let Raw::Object(group) = group else {
                    return Err(attach::internal().into());
                };
                let Some(Raw::Array(ids)) = group.get_mut("controls") else {
                    return Err(attach::internal().into());
                };
                let n = ids.len();
                ids.retain(|v| !matches!(v,Raw::String(s) if s==id));
                changed |= ids.len() != n;
            }
            if changed {
                frame.document.insert(
                    "lastUpdatedAt".into(),
                    Raw::String(stamp::format(q.env.now)),
                );
                write::update_row(&tx, &frame)?;
            }
        }
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
