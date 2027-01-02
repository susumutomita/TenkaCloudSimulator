//! WorkSpaces image references and bundle definitions only. The image ID
//! supplied by the caller is metadata. No image or desktop is accessed.
use super::*;
use crate::{
    mutation,
    store::write::exactly_one,
    value::{Failure, stamp},
};
use rusqlite::{OptionalExtension, params};
use serde_json::json;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "workspaces.ImportWorkspaceImage.handle",
        Hook::Handle(import),
    ),
    (
        "workspaces.DescribeWorkspaceImages.handle",
        Hook::Handle(describe),
    ),
    (
        "workspaces.DeleteWorkspaceImage.handle",
        Hook::Handle(delete),
    ),
    (
        "workspaces.CreateWorkspaceBundle.handle",
        Hook::Handle(create),
    ),
    (
        "workspaces.DescribeWorkspaceBundles.handle",
        Hook::Handle(describe),
    ),
    (
        "workspaces.DeleteWorkspaceBundle.handle",
        Hook::Handle(delete),
    ),
];

fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "InvalidParameterValuesException", message)
}

fn resource_error(id: &str, kind: &str, code: &str, msg: String) -> Failure {
    let mut failure = attach::fault(kind, code, msg);
    failure
        .fields
        .insert("ResourceId".into(), Raw::String(id.into()));
    failure
}

fn missing(kind: &str, id: &str) -> Failure {
    resource_error(
        id,
        "notfound",
        "ResourceNotFoundException",
        format!("The {kind} {id} does not exist."),
    )
}

fn arn(q: &Lookup, kind: &str, id: &str) -> String {
    format!(
        "arn:aws:workspaces:{}:{}:{kind}/{id}",
        q.call.region, q.env.account
    )
}

fn now(q: &Lookup) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

fn state(q: &Lookup, changed: i64) -> &'static str {
    if now(q).saturating_sub(changed) >= 2000 {
        "AVAILABLE"
    } else {
        "PENDING"
    }
}

fn no_tags(q: &Lookup) -> Result<()> {
    if matches!(q.input.get("Tags"),Some(Raw::Array(tags)) if !tags.is_empty()) {
        return Err(invalid(
            "The simulator does not implement the WorkSpaces tag APIs, so tags cannot be stored.",
        )
        .into());
    }
    Ok(())
}

fn admit(tx: &rusqlite::Transaction, region: &str, name: &str, image: bool) -> Result<()> {
    let (sql, kind, limit, plural) = if image {
        (
            "SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM aws_wsp_images WHERE region=?",
            "An image",
            40,
            "images",
        )
    } else {
        (
            "SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM aws_wsp_bundles WHERE region=?",
            "A bundle",
            50,
            "custom bundles",
        )
    };
    let (count, named) = tx.query_row(sql, [name, region], |r| {
        Ok((r.get::<_, i64>(0)?, r.get::<_, i64>(1)?))
    })?;
    if named > 0 {
        return Err(attach::fault(
            "conflict",
            "ResourceAlreadyExistsException",
            format!("{kind} named {name} already exists in this Region."),
        )
        .into());
    }
    if count >= limit {
        return Err(attach::fault(
            "limit",
            "ResourceLimitExceededException",
            format!("This Region already has {limit} {plural}, the documented quota."),
        )
        .into());
    }
    Ok(())
}

fn import(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(
        q,
        &[
            "Ec2ImageId",
            "ImageName",
            "ImageDescription",
            "IngestionProcess",
            "Tags",
            "Applications",
        ],
    )?;
    no_tags(q)?;
    if q.input.contains_key("Applications") {
        return Err(invalid(
            "Microsoft Office subscriptions are not modelled, so Applications is refused.",
        )
        .into());
    }
    let process = attach::text(q.input, "IngestionProcess");
    if !matches!(
        process,
        "BYOL_REGULAR" | "BYOL_REGULAR_WSP" | "BYOL_GRAPHICS_G4DN" | "BYOL_GRAPHICS_G4DN_WSP"
    ) {
        return Err(invalid(format!("IngestionProcess {process} is not served: the Graphics and GraphicsPro bundles are retired and the bring-your-own-protocol values belong to Amazon WorkSpaces Core.")).into());
    }
    q.auth.authorize("*")?;
    let id = attach::issue(q, "alnum:9:wsi-")?;
    let name = attach::text(q.input, "ImageName");
    let doc = json!({
        "Description": attach::text(q.input,"ImageDescription"),
        "OperatingSystem": {"Type":"WINDOWS"},
        "RequiredTenancy": "DEDICATED",
        "Created": stamp::format(q.env.now),
        "OwnerAccountId": q.env.account,
        "Ec2ImageId": attach::text(q.input,"Ec2ImageId"),
        "IngestionProcess": process,
    });
    let tx = mutation::begin(q.call.request, q.db)?;
    admit(&tx, &q.call.region, name, true)?;
    exactly_one(tx.execute(
        "INSERT INTO aws_wsp_images(region,id,name,state,changed,doc) VALUES(?,?,?,'PENDING',?,?)",
        params![q.call.region, id, name, now(q), doc.to_string()],
    ))?;
    let reply = attach::reply(q, &json!({"ImageId":id}))?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

fn bundle(mut doc: Value, id: &str, name: &str, image: &str) -> Value {
    doc["BundleId"] = id.into();
    doc["Name"] = name.into();
    doc["ImageId"] = image.into();
    doc["State"] = "AVAILABLE".into();
    doc["BundleType"] = "REGULAR".into();
    doc
}

fn create(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(
        q,
        &[
            "BundleName",
            "BundleDescription",
            "ComputeType",
            "UserStorage",
            "RootStorage",
            "ImageId",
            "Tags",
        ],
    )?;
    no_tags(q)?;
    let input = attach::plain(q.input)?;
    let compute = input["ComputeType"]["Name"].as_str().unwrap_or_default();
    if compute.is_empty() {
        return Err(invalid("ComputeType must name a compute type.").into());
    }
    if matches!(compute, "GRAPHICS" | "GRAPHICSPRO") {
        return Err(invalid(format!(
            "The {compute} compute type is retired and no longer offered."
        ))
        .into());
    }
    let now = stamp::format(q.env.now);
    let mut doc = json!({
        "ComputeType": {"Name":compute},
        "Description": input["BundleDescription"],
        "Owner": q.env.account,
        "CreationTime": now,
        "LastUpdatedTime": now,
    });
    for key in ["UserStorage", "RootStorage"] {
        if let Some(storage) = input.get(key) {
            let n = storage["Capacity"].as_str().unwrap_or_default();
            if n.is_empty()
                || n.len() > 5
                || n.starts_with('0')
                || !n.bytes().all(|b| b.is_ascii_digit())
            {
                return Err(
                    invalid(format!("{key} Capacity must be a whole number of GiB.")).into(),
                );
            }
            doc[key] = json!({"Capacity":n});
        }
    }
    let id = attach::issue(q, "alnum:9:wsb-")?;
    let image = attach::text(q.input, "ImageId");
    let name = attach::text(q.input, "BundleName");
    q.auth.authorize(&arn(q, "workspacebundle", &id))?;
    q.auth.authorize(&arn(q, "workspaceimage", image))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    admit(&tx, &q.call.region, name, false)?;
    let (changed, process) = tx
        .query_row(
            "SELECT changed,json_extract(doc,'$.IngestionProcess')
         FROM aws_wsp_images WHERE region=? AND id=?",
            params![q.call.region, image],
            |r| Ok((r.get(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing("image", image))?;
    if state(q, changed) != "AVAILABLE" {
        return Err(resource_error(
            image,
            "conflict",
            "ResourceUnavailableException",
            format!(
                "The image {image} is PENDING; create the bundle once its import has finished."
            ),
        )
        .into());
    }
    if process.contains("G4DN") != compute.ends_with("_G4DN") {
        return Err(invalid(format!("The image {image} was imported with {process}, which does not serve the {compute} compute type.")).into());
    }
    exactly_one(tx.execute(
        "INSERT INTO aws_wsp_bundles(region,id,name,image,doc) VALUES(?,?,?,?,?)",
        params![q.call.region, id, name, image, doc.to_string()],
    ))?;
    let reply = attach::reply(q, &json!({"WorkspaceBundle":bundle(doc,&id,name,image)}))?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let images = q.call.name == "DescribeWorkspaceImages";
    q.auth.authorize("*")?;
    let (sql, ids, key, member) = if images {
        attach::only(q, &["ImageIds", "ImageType", "MaxResults", "NextToken"])?;
        (
            "SELECT id,name,doc,changed FROM aws_wsp_images WHERE region=? AND id>? ORDER BY id",
            "ImageIds",
            "ImageId",
            "Images",
        )
    } else {
        attach::only(q, &["BundleIds", "Owner", "NextToken"])?;
        if let Some(owner) = q.input.get("Owner") {
            return Err(invalid(if matches!(owner,Raw::String(s) if s=="AMAZON") {
                "The simulator does not serve the bundles provided by Amazon Web Services; omit Owner to describe the bundles of this account."
            }else{"Owner must be AMAZON or omitted."}).into());
        }
        (
            "SELECT id,name,doc,image FROM aws_wsp_bundles WHERE region=? AND id>? ORDER BY id",
            "BundleIds",
            "BundleId",
            "Bundles",
        )
    };
    let input = attach::plain(q.input)?;
    let size = input["MaxResults"].as_u64().unwrap_or(25) as usize;
    let after = if let Some(token) = input["NextToken"].as_str() {
        static VALID: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
            regex::Regex::new(r"\A(ws|wsb|wsi|wsd)-[0-9a-z]{8,63}\z").unwrap()
        });
        token
            .strip_prefix("wsp1.")
            .filter(|id| VALID.is_match(id))
            .ok_or_else(|| invalid("The NextToken was not returned by this operation."))?
    } else {
        ""
    };
    let mut stmt = q.db.prepare(sql)?;
    let mut rows = stmt.query(params![q.call.region, after])?;
    let mut items: Vec<Value> = vec![];
    let mut result = json!({});
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        if input["ImageType"] == "SHARED"
            || input[ids]
                .as_array()
                .is_some_and(|v| !v.is_empty() && !v.iter().any(|i| i == &id))
        {
            continue;
        }
        if items.len() == size {
            let last = items
                .last()
                .and_then(|v| v[key].as_str())
                .ok_or_else(attach::internal)?;
            result["NextToken"] = format!("wsp1.{last}").into();
            break;
        }
        let name: String = row.get(1)?;
        let mut doc: Value =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| attach::internal())?;
        if !doc.is_object() {
            return Err(attach::internal().into());
        }
        if images {
            doc["ImageId"] = id.into();
            doc["Name"] = name.into();
            doc["State"] = state(q, row.get(3)?).into();
            items.push(doc);
        } else {
            items.push(bundle(doc, &id, &name, &row.get::<_, String>(3)?));
        }
    }
    result[member] = Value::Array(items);
    attach::reply(q, &result)
}

fn delete(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let image = q.call.name == "DeleteWorkspaceImage";
    let (key, kind, sql) = if image {
        (
            "ImageId",
            "workspaceimage",
            "DELETE FROM aws_wsp_images WHERE region=? AND id=?",
        )
    } else {
        (
            "BundleId",
            "workspacebundle",
            "DELETE FROM aws_wsp_bundles WHERE region=? AND id=?",
        )
    };
    attach::only(q, &[key])?;
    if !q.input.contains_key(key) {
        return Err(invalid(format!("{key} is required.")).into());
    }
    let id = attach::text(q.input, key);
    q.auth.authorize(&arn(q, kind, id))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let args = params![q.call.region, id];
    if image {
        let changed = tx
            .query_row(
                "SELECT changed FROM aws_wsp_images WHERE region=? AND id=?",
                args,
                |r| r.get(0),
            )
            .optional()?
            .ok_or_else(|| missing("image", id))?;
        if state(q, changed) != "AVAILABLE" {
            return Err(attach::fault(
                "conflict",
                "InvalidResourceStateException",
                format!(
                    "The image {id} is PENDING; it can be deleted once its import has finished."
                ),
            )
            .into());
        }
        let n: i64 = tx.query_row(
            "SELECT count(*) FROM aws_wsp_bundles WHERE region=? AND image=?",
            args,
            |r| r.get(0),
        )?;
        if n > 0 {
            return Err(attach::fault(
                "dependents",
                "ResourceAssociatedException",
                format!("The image {id} is used by {n} bundles; delete them first."),
            )
            .into());
        }
    } else {
        // Never cascade through the WorkSpace foreign key or run a lifecycle purge.
        if tx
            .prepare("SELECT 1 FROM aws_wsp_workspaces WHERE region=? AND bundle=?")?
            .exists(args)?
        {
            return Err(attach::fault(
                "unimplemented",
                "",
                "Only bundles without WorkSpaces can be deleted.",
            )
            .into());
        }
        if !tx
            .prepare("SELECT 1 FROM aws_wsp_bundles WHERE region=? AND id=?")?
            .exists(args)?
        {
            return Err(missing("bundle", id).into());
        }
    }
    exactly_one(tx.execute(sql, args))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
