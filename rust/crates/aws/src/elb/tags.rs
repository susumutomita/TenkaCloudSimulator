//! Tag updates rewrite the outer object in sorted order while retaining the
//! original nested document order, just like a map of json.RawMessage.
use super::*;
use serde_json::value::RawValue;
pub(super) fn process(
    tx: &Transaction<'_>,
    region: &str,
    op: &str,
    f: &mut form::Form,
    auth: &mut Authorize<'_>,
) -> Result<String> {
    let mut add = Tags::new();
    let mut remove = Vec::new();
    let describe = op == "DescribeTags";
    if op == "AddTags" {
        add = f.tags()?;
        if add.is_empty() {
            return Err(invalid("Tags must contain at least one tag."));
        }
    } else if op == "RemoveTags" {
        remove = f.strings("TagKeys", 50)?;
        if remove.is_empty() {
            return Err(invalid("TagKeys must contain at least one key."));
        }
    }
    let keys = f.strings("ResourceArns", 20)?;
    if keys.is_empty() {
        return Err(invalid("ResourceArns must name 1 to 20 resources."));
    }
    let mut out = String::new();
    if describe {
        auth("elasticloadbalancing:DescribeTags", "*")?;
        out.push_str("<TagDescriptions>");
    } else {
        f.finish()?;
        for key in &keys {
            auth(&format!("elasticloadbalancing:{op}"), key)?;
        }
    }
    for key in keys {
        let (table, missing) = if arn_region(&key, "target group") == Some(region) {
            ("aws_elb_target_groups", store::no_tg())
        } else if arn_region(&key, "listener") == Some(region) {
            ("aws_elb_listeners", store::no_listener())
        } else {
            arn(region, &key, "load balancer, target group or listener")?;
            ("aws_elb_load_balancers", store::no_lb())
        };
        let data = tx
            .query_row(
                &format!("SELECT document FROM {table} WHERE arn=? AND region=?"),
                [key.as_str(), region],
                |r| r.get::<_, String>(0),
            )
            .optional()?
            .ok_or(missing)?;
        let mut doc: BTreeMap<String, Box<RawValue>> =
            serde_json::from_str(&data).map_err(|_| internal())?;
        let mut tags: Tags = doc
            .get("Tags")
            .map(|v| serde_json::from_str(v.get()))
            .transpose()
            .map_err(|_| internal())?
            .unwrap_or_default();
        if describe {
            let _ = write!(
                out,
                "<member><ResourceArn>{}</ResourceArn><Tags>",
                escape(&key)
            );
            for (k, v) in tags {
                let _ = write!(
                    out,
                    "<member><Key>{}</Key><Value>{}</Value></member>",
                    escape(&k),
                    escape(&v)
                );
            }
            out.push_str("</Tags></member>");
            continue;
        }
        tags.extend(add.clone());
        for k in &remove {
            tags.remove(k);
        }
        if tags.len() > 50 {
            return Err(err("TooManyTags", "A resource can have at most 50 tags."));
        }
        doc.insert(
            "Tags".into(),
            RawValue::from_string(encode(&tags)).map_err(|_| internal())?,
        );
        tx.execute(
            &format!("UPDATE {table} SET document=? WHERE arn=?"),
            params![encode(&doc), key],
        )?;
    }
    if describe {
        out.push_str("</TagDescriptions>");
    }
    Ok(out)
}
