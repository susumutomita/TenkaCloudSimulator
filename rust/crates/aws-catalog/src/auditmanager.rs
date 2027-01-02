//! Standalone manual questionnaires. No framework, assessment or collection.
use crate::{
    attach::{Attachment, Hook, Input, fault, generic, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store,
};
pub(crate) const HOOKS: &[Attachment] = &[
    ("auditmanager.CreateControl", Hook::Handle(control)),
    (
        "auditmanager.CreateControl.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
    ("auditmanager.GetControl", Hook::Handle(control)),
    ("auditmanager.ListControls", Hook::Handle(control)),
    ("auditmanager.UpdateControl", Hook::Handle(control)),
    ("auditmanager.DeleteControl", Hook::Handle(control)),
    ("auditmanager.TagResource", Hook::Handle(control)),
    ("auditmanager.UntagResource", Hook::Handle(control)),
    ("auditmanager.ListTagsForResource", Hook::Handle(control)),
];

fn manual(doc: &Fields) -> bool {
    match doc.get("controlMappingSources") {
        None => true,
        Some(Raw::Array(items)) => items
            .iter()
            .all(|item| matches!(item,Raw::Object(source) if text(source,"sourceType")=="MANUAL")),
        _ => false,
    }
}

fn control(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    let prefix = format!("arn:aws:auditmanager:{region}:{}:control/", q.env.account);
    let unsupported = || {
        fault(
            "unimplemented",
            "",
            "Only standalone manual controls are supported.",
        )
    };
    if !manual(q.input)
        || (q.input.contains_key("resourceArn")
            && !text(q.input, "resourceArn").starts_with(&prefix))
    {
        return Err(unsupported().into());
    }
    if let Some(Raw::Object(tags)) = q.input.get("tags") {
        for key in tags.keys() {
            // Match Go's [a-zA-Z+-=._:/], including the range '+' through '='.
            if key.is_empty()
                || key.starts_with("aws:")
                || !key
                    .bytes()
                    .all(|b| b.is_ascii_alphabetic() || matches!(b, b'+'..=b'=' | b'_'))
            {
                return Err(fault(
                    "validation",
                    "ValidationException",
                    format!("Tag key {key:?} must match ^(?!aws:)[a-zA-Z+-=._:/]+$."),
                )
                .into());
            }
        }
    }
    let standalone = |db: &rusqlite::Connection| -> Result<()> {
        // Without assessments there is no target for automatic evidence.
        let linked: bool = db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='auditmanager'
                AND region=? AND kind IN ('assessmentFramework','assessment'))",
            [region],
            |r| r.get(0),
        )?;
        if linked
            || store::read::list_region(db, "auditmanager", region, "control")?
                .iter()
                .any(|row| !manual(&row.document))
        {
            return Err(unsupported().into());
        }
        Ok(())
    };
    if q.call.name != "DeleteControl" {
        standalone(q.db)?;
        return generic(q, input, out);
    }
    let id = text(q.input, "controlId");
    q.auth.authorize(&format!("{prefix}{id}"))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    standalone(&tx)?;
    let row = match store::read::find_by(&tx, "auditmanager", region, "control", "", id, "id") {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let mut missing = fault(
                "notfound",
                "ResourceNotFoundException",
                format!("The control {id} does not exist in this Region."),
            );
            missing
                .fields
                .insert("resourceType".into(), Raw::String("control".into()));
            missing
                .fields
                .insert("resourceId".into(), Raw::String(id.into()));
            return Err(missing.into());
        }
        Err(error) => return Err(error.into()),
    };
    store::write::delete_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
