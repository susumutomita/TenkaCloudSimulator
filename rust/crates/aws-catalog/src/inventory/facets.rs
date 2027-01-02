//! Development schema facets only. No published schemas, directory objects or policies.
use super::*;
use crate::mutation;
use std::collections::BTreeSet;
use store::{Row, read, write};

pub(crate) const HOOKS: &[Attachment] = &[
    ("clouddirectory.CreateFacet.handle", Hook::Handle(facet)),
    ("clouddirectory.UpdateFacet.handle", Hook::Handle(facet)),
    ("clouddirectory.DeleteFacet.handle", Hook::Handle(facet)),
    ("clouddirectory.GetFacet.handle", Hook::Handle(facet)),
    ("clouddirectory.ListFacetNames.handle", Hook::Handle(facet)),
    (
        "clouddirectory.ListFacetAttributes.handle",
        Hook::Handle(facet),
    ),
];

fn held() -> crate::references::Error {
    attach::fault(
        "unimplemented",
        "",
        "Only plain attributes of development facets are supported.",
    )
    .into()
}
fn invalid(message: impl Into<String>) -> crate::references::Error {
    attach::refuse("FacetValidationException", message).into()
}
fn limit(message: &str) -> crate::references::Error {
    attach::fault("limit", "LimitExceededException", message).into()
}

fn object(v: &Raw) -> Result<&Fields> {
    if let Raw::Object(o) = v {
        Ok(o)
    } else {
        Err(held())
    }
}
fn array<'a>(fields: &'a Fields, k: &str) -> Result<&'a [Raw]> {
    match fields.get(k) {
        None => Ok(&[]),
        Some(Raw::Array(items)) => Ok(items),
        _ => Err(held()),
    }
}

fn validate(doc: &Fields) -> Result<()> {
    if doc.contains_key("ObjectType") && !matches!(text(doc, "ObjectType"), "NODE" | "LEAF_NODE") {
        return Err(held());
    }
    let attrs = array(doc, "Attributes")?;
    if attrs.len() > 1000 {
        return Err(limit("A facet can have at most 1000 attributes."));
    }
    let mut seen = BTreeSet::new();
    let mut required = 0;
    for (i, attr) in attrs.iter().enumerate() {
        let attr = object(attr)?;
        let name = text(attr, "Name");
        if !seen.insert(name) {
            return Err(invalid(format!("Attribute {name} is listed twice.")));
        }
        if attr.contains_key("AttributeReference") {
            return Err(held());
        }
        let Some(Raw::Object(def)) = attr.get("AttributeDefinition") else {
            return Err(invalid(format!(
                "Attributes[{i}] needs an AttributeDefinition."
            )));
        };
        if !matches!(
            text(def, "Type"),
            "STRING" | "BOOLEAN" | "NUMBER" | "DATETIME"
        ) || def
            .keys()
            .any(|k| !matches!(k.as_str(), "Type" | "IsImmutable"))
        {
            return Err(held());
        }
        if text(attr, "RequiredBehavior") == "REQUIRED_ALWAYS" {
            required += 1;
        }
    }
    if required > 30 {
        return Err(limit("A facet can have at most 30 required attributes."));
    }
    Ok(())
}

fn update(doc: &mut Fields, input: &Fields) -> Result<()> {
    if let Some(v) = input.get("ObjectType") {
        doc.insert("ObjectType".into(), v.clone());
    }
    let mut attrs = array(doc, "Attributes")?.to_vec();
    let mut seen = BTreeSet::new();
    for (i, change) in array(input, "AttributeUpdates")?.iter().enumerate() {
        let change = object(change)?;
        let action = text(change, "Action");
        if action.is_empty() {
            return Err(Failure::from(crate::raw::Fault::invalid(format!(
                "AttributeUpdates[{i}] needs an Action."
            )))
            .into());
        }
        let attr = change.get("Attribute").ok_or_else(|| {
            Failure::from(crate::raw::Fault::invalid(format!(
                "AttributeUpdates[{i}] needs an Attribute."
            )))
        })?;
        let name = text(object(attr)?, "Name");
        if !seen.insert(name) {
            return Err(invalid(format!("Attribute {name} is updated twice.")));
        }
        let pos = attrs
            .iter()
            .position(|a| matches!(a,Raw::Object(fields) if text(fields,"Name")==name));
        match (action, pos) {
            ("DELETE", Some(n)) => {
                attrs.remove(n);
            }
            ("DELETE", None) => {
                return Err(attach::refuse(
                    "InvalidFacetUpdateException",
                    format!(
                        "Facet {} has no attribute {name} to delete.",
                        text(doc, "Name")
                    ),
                )
                .into());
            }
            ("CREATE_OR_UPDATE", Some(n)) => attrs[n] = attr.clone(),
            ("CREATE_OR_UPDATE", None) => attrs.push(attr.clone()),
            _ => return Err(held()),
        }
    }
    if attrs.is_empty() {
        doc.remove("Attributes");
    } else {
        doc.insert("Attributes".into(), Raw::Array(attrs));
    }
    validate(doc)
}

fn list(
    q: &Lookup,
    scope: &str,
    key: &str,
    items: impl Iterator<Item = (i64, Raw)>,
) -> Result<Fields> {
    let op = q.call.name;
    let region = &q.call.region;
    let size = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n.parse::<usize>().map_err(|_| held())?.min(30),
        _ => 30,
    };
    let after = if let Some(Raw::String(token)) = q.input.get("NextToken") {
        page::page_after(token, op, region, scope).ok_or_else(|| {
            attach::fault("token", "", "The NextToken is not valid for this request.")
        })?
    } else {
        0
    };
    let mut result = Fields::new();
    let mut page_items = Vec::new();
    let mut last = after;
    for (pos, value) in items.filter(|(pos, _)| *pos > after) {
        if page_items.len() == size {
            result.insert(
                "NextToken".into(),
                Raw::String(page::page_token(op, region, scope, last)),
            );
            break;
        }
        page_items.push(value);
        last = pos;
    }
    result.insert(key.into(), Raw::Array(page_items));
    attach::output(q, result)
}

fn facet(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let arn = text(q.input, "SchemaArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let Some(id) = arn
        .strip_prefix(&attach::arn(q, "schema", "")?)
        .filter(|id| !id.is_empty() && !id.contains('/'))
    else {
        return Err(held());
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let schema = match read::find_arn(&tx, "clouddirectory", arn) {
        Ok(s) => s,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::fault(
                "notfound",
                "ResourceNotFoundException",
                format!("Development schema {arn} does not exist."),
            )
            .into());
        }
        Err(e) => return Err(e.into()),
    };
    if schema.kind != "schema"
        || schema.region != *region
        || schema.id != id
        || !schema.parent.is_empty()
    {
        return Err(held());
    }
    let rows = read::list(&tx, "clouddirectory", region, "facet", id)?;
    let name = text(q.input, "Name");
    let op = q.call.name;
    for row in &rows {
        if row.arn != format!("{arn}/facet/{}", row.name)
            || row.name != row.id
            || text(&row.document, "Name") != row.name
        {
            return Err(held());
        }
    }
    let result = if op == "ListFacetNames" {
        for row in &rows {
            validate(&row.document)?;
        }
        list(
            q,
            arn,
            "FacetNames",
            rows.into_iter().map(|r| (r.seq, Raw::String(r.name))),
        )?
    } else if op == "CreateFacet" {
        let mut document = q.input.clone();
        document.remove("SchemaArn");
        validate(&document)?;
        if array(&document, "Attributes")?.is_empty() {
            document.remove("Attributes");
        }
        if rows.iter().any(|r| r.name == name) {
            return Err(attach::fault(
                "conflict",
                "FacetAlreadyExistsException",
                format!("Facet {name} already exists in schema {arn}."),
            )
            .into());
        }
        if rows.len() >= 30 {
            return Err(limit("A schema can have at most 30 facets."));
        }
        write::insert_row(
            &tx,
            &Row {
                service: "clouddirectory".into(),
                region: region.clone(),
                kind: "facet".into(),
                parent: id.into(),
                id: name.into(),
                name: name.into(),
                arn: format!("{arn}/facet/{name}"),
                document,
                seq: write::next_seq(&tx)?,
                ..Row::default()
            },
        )?;
        Fields::new()
    } else {
        let mut row = rows.into_iter().find(|r| r.name == name).ok_or_else(|| {
            attach::fault(
                "notfound",
                "FacetNotFoundException",
                format!("Facet {name} does not exist in schema {arn}."),
            )
        })?;
        validate(&row.document)?;
        match op {
            "GetFacet" => {
                row.document.remove("Attributes");
                attach::output(
                    q,
                    Fields::from([("Facet".into(), Raw::Object(row.document))]),
                )?
            }
            "ListFacetAttributes" => {
                let scope = format!("{arn}\0{name}\0{}\0{}", row.seq, row.generation);
                list(
                    q,
                    &scope,
                    "Attributes",
                    array(&row.document, "Attributes")?
                        .iter()
                        .cloned()
                        .enumerate()
                        .map(|(i, a)| (i as i64 + 1, a)),
                )?
            }
            "UpdateFacet" => {
                update(&mut row.document, q.input)?;
                write::update_row(&tx, &row)?;
                Fields::new()
            }
            "DeleteFacet" => {
                write::delete_row(&tx, &row)?;
                Fields::new()
            }
            _ => return Err(held()),
        }
    };
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}
