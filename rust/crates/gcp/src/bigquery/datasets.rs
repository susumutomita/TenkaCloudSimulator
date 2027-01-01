//! Read metadata from one project's dataset snapshot.
use super::{Collection, Error, Record, Result, Value, describe, list_page};
use crate::{
    front::{first, parameters},
    text::{clip, quote},
};

/// The caller supplies the configured project and its datasets. A path ID
/// selects datasets.get, and the collection path selects datasets.list.
pub fn read_datasets(
    project: &str,
    records: &[Record],
    id: Option<&str>,
    raw_query: &str,
) -> Result<Value> {
    let params =
        parameters(raw_query).ok_or_else(|| Error::invalid("Malformed query parameters."))?;
    for (name, values) in &params {
        let supported = match name.as_str() {
            "prettyPrint" | "fields" => true,
            "alt" => first(&params, name) == "json",
            "all" | "maxResults" | "pageToken" => id.is_none(),
            _ => false,
        };
        if !supported {
            return Err(Error::invalid(format!(
                "Query parameter {} is not supported by this method of the simulator.",
                quote(&clip(name))
            )));
        }
        if values.len() != 1 {
            return Err(Error::invalid(format!(
                "Query parameter {name} must appear once."
            )));
        }
    }
    let fields = first(&params, "fields");
    let select_fields = !matches!(fields, "" | "*");
    if select_fields
        && fields
            .split(',')
            .any(|key| key.is_empty() || !key.bytes().all(|c| c.is_ascii_alphabetic() || c == b'_'))
    {
        return Err(Error::invalid(
            "The simulator accepts only the names of top-level members in fields.",
        ));
    }
    let datasets = Collection {
        project,
        dataset: None,
        records,
    };
    let mut reply = if let Some(id) = id {
        describe(&datasets, datasets.get(id)?, true)
    } else {
        let all = match first(&params, "all").to_ascii_lowercase().as_str() {
            "true" => true,
            "false" | "" => false,
            _ => {
                return Err(Error::invalid(
                    "Invalid value for all: it must be true or false.",
                ));
            }
        };
        let size = page_size(first(&params, "maxResults"));
        list_page(&datasets, all, first(&params, "pageToken"), size)?
    };
    if select_fields && let Value::Object(object) = &mut reply {
        object.retain(|key, _| fields.split(',').any(|field| field == key));
    }
    Ok(reply)
}

fn page_size(text: &str) -> Result<Option<usize>> {
    if text.is_empty() {
        return Ok(None);
    }
    let n = text
        .parse::<i64>()
        .ok()
        .filter(|n| *n >= 0)
        .ok_or_else(|| Error::invalid("Invalid value for maxResults."))?;
    Ok(Some(usize::try_from(n).unwrap_or(usize::MAX)))
}
