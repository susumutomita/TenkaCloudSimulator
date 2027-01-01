//! Regional index and default view records. Searching the inventory is separate.
use crate::{
    attach::{self, Attachment, Checked, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, read},
    value::Failure,
};
use rusqlite::OptionalExtension;
use serde_json::json;

const MODEL: &str = "resource-explorer-2";
pub(crate) const HOOKS: &[Attachment] = &[
    ("resource-explorer-2.CreateView.check", Hook::Check(create)),
    ("resource-explorer-2.UpdateView.check", Hook::Check(view)),
    (
        "resource-explorer-2.UpdateIndexType",
        Hook::Handle(update_index),
    ),
    ("resource-explorer-2.GetIndex.handle", Hook::Handle(index)),
    (
        "resource-explorer-2.GetDefaultView.handle",
        Hook::Handle(default_view),
    ),
    (
        "resource-explorer-2.AssociateDefaultView.handle",
        Hook::Handle(default_view),
    ),
    (
        "resource-explorer-2.DisassociateDefaultView.handle",
        Hook::Handle(default_view),
    ),
];

fn update_index(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    let res = attach::resource(q, "index")?;
    let (row, parent) = q.lookup(res)?;
    let row = crate::prepare::update(q, res, row, parent.as_ref())?;
    let tx = mutation::begin(q.call.request, q.db)?;
    if attach::text(&row.document, "Type") == "AGGREGATOR"
        && read::list_kind(&tx, MODEL, "index")?.iter().any(|other| {
            other.arn != row.arn && attach::text(&other.document, "Type") == "AGGREGATOR"
        })
    {
        return Err(attach::fault(
            "conflict",
            "",
            "The account already has an aggregator index; demote it to LOCAL first.",
        )
        .into());
    }
    store::write::update_row(&tx, &row)?;
    let answer = out.output(&row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(answer)
}

fn index(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &[])?;
    q.auth.authorize("*")?;
    let indexes = read::list_kind(q.db, MODEL, "index")?;
    let this = indexes
        .iter()
        .find(|r| r.region == q.call.region)
        .ok_or_else(|| attach::missing("This Region has no index."))?;
    let aggregator = attach::text(&this.document, "Type") == "AGGREGATOR";
    let mut peers: Vec<_> = indexes
        .iter()
        .filter(|r| {
            r.region != this.region
                && (aggregator || attach::text(&r.document, "Type") == "AGGREGATOR")
        })
        .map(|r| &r.region)
        .collect();
    peers.sort();
    let mut out = attach::plain(&this.document)?;
    out["Arn"] = json!(this.arn);
    if !this.tags.is_empty() {
        out["Tags"] = json!(this.tags);
    }
    if !peers.is_empty() {
        out[if aggregator {
            "ReplicatingFrom"
        } else {
            "ReplicatingTo"
        }] = json!(peers);
    }
    attach::reply(q, &out)
}

fn default_view(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let associate = q.call.name == "AssociateDefaultView";
    attach::only(q, if associate { &["ViewArn"] } else { &[] })?;
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let absent = || attach::missing("This Region has no default view.");
    if q.call.name == "GetDefaultView" {
        let arn: String =
            q.db.query_row(
                "SELECT d.view_arn FROM aws_resource_explorer_defaults d
            JOIN aws_catalog_resources v ON v.arn=d.view_arn AND v.region=d.region
            WHERE d.region=? AND v.service=? AND v.kind='view' AND v.parent=''",
                [region.as_str(), MODEL],
                |r| r.get(0),
            )
            .optional()
            .map_err(store::Error::from)?
            .ok_or_else(absent)?;
        return attach::reply(q, &json!({"ViewArn":arn}));
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let out = if associate {
        let arn = attach::text(q.input, "ViewArn");
        let exists:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE region=? AND service=? AND kind='view' AND parent='' AND arn=?)",
        [region.as_str(),MODEL,arn],|r|r.get(0)).map_err(store::Error::from)?;
        if !exists {
            return Err(attach::missing("The view does not exist in this Region.").into());
        }
        tx.execute(
            "INSERT INTO aws_resource_explorer_defaults(region,view_arn) VALUES(?,?)
          ON CONFLICT(region) DO UPDATE SET view_arn=excluded.view_arn",
            [region.as_str(), arn],
        )
        .map_err(store::Error::from)?;
        attach::reply(q, &json!({"ViewArn":arn}))?
    } else {
        if tx
            .execute(
                "DELETE FROM aws_resource_explorer_defaults WHERE region=?",
                [region],
            )
            .map_err(store::Error::from)?
            == 0
        {
            return Err(absent().into());
        }
        Fields::new()
    };
    mutation::commit(q.call.request, tx)?;
    Ok(out)
}

fn invalid(message: impl Into<String>) -> Failure {
    attach::refuse("ValidationException", message)
}
fn create(input: &mut Fields) -> Checked {
    if input.contains_key("Scope") {
        return Err(invalid(
            "The simulator account is standalone, so every view has the account scope; omit Scope.",
        ));
    }
    view(input)
}
fn view(input: &mut Fields) -> Checked {
    if let Some(Raw::Object(filters)) = input.get("Filters") {
        query(attach::text(filters, "FilterString"))?;
    }
    if let Some(Raw::Array(items)) = input.get("IncludedProperties")
        && items
            .iter()
            .any(|v| !matches!(v,Raw::Object(m) if attach::text(m,"Name")=="tags"))
    {
        return Err(invalid(
            "The only included property the simulator can report is tags.",
        ));
    }
    Ok(())
}
const SPACE: &str = " \t\r\n";
fn syntax(message: impl std::fmt::Display) -> Failure {
    invalid(format!(
        "{message} The simulator supports only terms of the form [-]filter:value[,value] with the filters accountid, id, region, resourcetype, service, tag, tag.key and tag.value; free-form keywords, quoted phrases, other filters and a * anywhere but at the end of a value are not supported."
    ))
}
fn query(text: &str) -> Checked {
    let mut chars = text.chars().peekable();
    let mut terms = 0;
    while chars.peek().is_some() {
        while chars.next_if(|c| SPACE.contains(*c)).is_some() {}
        if chars.peek().is_none() {
            break;
        }
        terms += 1;
        if terms > 50 {
            return Err(syntax("A query holds at most 50 terms."));
        }
        chars.next_if_eq(&'-');
        let start = text.chars().count() - chars.clone().count() + 1;
        let mut name = String::new();
        while let Some(c) = chars.next_if(|c| c.is_ascii_alphabetic() || *c == '.') {
            name.push(c.to_ascii_lowercase());
        }
        if chars.next() != Some(':')
            || !matches!(
                name.as_str(),
                "accountid"
                    | "id"
                    | "region"
                    | "resourcetype"
                    | "service"
                    | "tag"
                    | "tag.key"
                    | "tag.value"
            )
        {
            return Err(syntax(format!(
                "The term starting at position {start} is not a supported filter."
            )));
        }
        let mut count = 0;
        loop {
            count += 1;
            if count > 50 {
                return Err(syntax("A filter holds at most 50 values."));
            }
            value(&mut chars, &name)?;
            if chars.next_if_eq(&',').is_none() {
                break;
            }
        }
        if chars.peek().is_some_and(|c| !SPACE.contains(*c)) {
            return Err(syntax(format!(
                "Unexpected text after the value of filter {name}."
            )));
        }
    }
    Ok(())
}

fn value(chars: &mut std::iter::Peekable<std::str::Chars<'_>>, name: &str) -> Checked {
    let quoted = chars.next_if_eq(&'"').is_some();
    let mut prefix = false;
    let mut text = String::new();
    let mut split = None;
    loop {
        if !quoted && chars.peek().is_none_or(|c| *c == ',' || SPACE.contains(*c)) {
            break;
        }
        let Some(c) = chars.next() else {
            return Err(syntax("A quoted value is not closed."));
        };
        if quoted && c == '"' {
            break;
        }
        if prefix {
            return Err(syntax("A * is allowed only at the end of a value."));
        }
        match c {
            '\\' => text.push(
                chars
                    .next_if(|v| " *\"-:=\\,".contains(*v))
                    .ok_or_else(|| {
                        syntax("A backslash must precede one of the characters  *\"-:=\\,")
                    })?,
            ),
            '*' => prefix = true,
            '"' => return Err(syntax("A quote must open a value.")),
            '=' if name == "tag" && split.is_none() => split = Some(text.len()),
            _ => text.push(c),
        }
    }
    if text.is_empty() && !prefix {
        return Err(syntax(format!("Filter {name} has an empty value.")));
    }
    if name == "tag" {
        match split {
            Some(0) => return Err(syntax("A tag filter needs a key before =.")),
            Some(_) => (),
            None if !matches!(text.to_ascii_lowercase().as_str(), "all" | "none") => {
                return Err(syntax(
                    "A tag filter is tag:key=value, tag:all or tag:none.",
                ));
            }
            None if prefix || quoted => {
                return Err(syntax("tag:all and tag:none take no wildcard or quotes."));
            }
            None => (),
        }
    }
    Ok(())
}
#[test]
fn view_filter_syntax() {
    for text in [
        "service:s3,ec2 -region:us-west-*",
        r#"tag:"project=sample name" tag:none"#,
        r"tag.key:a\,b",
        "",
    ] {
        assert!(query(text).is_ok(), "{text}")
    }
    for text in [
        "service:",
        "a",
        "tag:abc",
        "region:*a",
        "tag:all*",
        "tag:=abc",
        "service:x,",
    ] {
        assert!(query(text).is_err(), "{text}")
    }
    assert!(query(&"id:a ".repeat(51)).is_err());
    assert!(query(&format!("id:{}a", "a,".repeat(50))).is_err());
}
