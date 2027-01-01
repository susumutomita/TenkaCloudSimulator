//! Operator-selected local model IDs only. The registry is read after IAM.
#[derive(Debug, PartialEq)]
pub enum Error {
    InvalidInput,
    InvalidArn,
    Denied,
    NotFound,
}
#[derive(Debug, PartialEq)]
pub struct Model {
    pub id: String,
    pub arn: String,
}
#[derive(Debug, PartialEq)]
pub enum Reply {
    Summaries(Vec<Model>),
    Details(Model),
}
fn local(id: &str) -> bool {
    if id.len() > 140 {
        return false;
    }
    let Some(name) = id.strip_prefix("local.") else {
        return false;
    };
    name.split(':').enumerate().all(|(index, part)| {
        index < 3
            && ((if index == 0 { 2 } else { 1 })..=63).contains(&part.len())
            && part
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    })
}
pub fn inventory(
    region: &str,
    identifier: Option<&str>,
    allow: impl FnOnce(&str, &str) -> bool,
    registry: impl FnOnce() -> Vec<String>,
) -> Result<Reply, Error> {
    let prefix = format!("arn:aws:bedrock:{region}::foundation-model/");
    let selected = match identifier {
        Some("") => return Err(Error::InvalidInput),
        Some(arn) if arn.starts_with("arn:") => {
            Some(arn.strip_prefix(&prefix).ok_or(Error::InvalidArn)?)
        }
        other => other,
    };
    let granted = match selected {
        Some(id) => allow("bedrock:GetFoundationModel", &format!("{prefix}{id}")),
        None => allow("bedrock:ListFoundationModels", "*"),
    };
    if !granted {
        return Err(Error::Denied);
    }
    let mut rows = Vec::new();
    for id in registry().into_iter().filter(|id| local(id)) {
        if selected.is_some_and(|want| want != id) {
            continue;
        }
        let row = Model {
            arn: format!("{prefix}{id}"),
            id,
        };
        if selected.is_some() {
            return Ok(Reply::Details(row));
        }
        rows.push(row);
    }
    if selected.is_some() {
        Err(Error::NotFound)
    } else {
        Ok(Reply::Summaries(rows))
    }
}
