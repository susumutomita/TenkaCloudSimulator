//! Operator-selected local model IDs only.
#[derive(Debug, PartialEq)]
pub(super) enum Error {
    InvalidArn,
    NotFound,
}
#[derive(Debug, PartialEq)]
pub(super) struct Model {
    pub id: String,
    pub arn: String,
}
#[derive(Debug, PartialEq)]
pub(super) enum Reply {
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
const PREFIX: &str = "foundation-model/";
fn prefix(region: &str) -> String {
    format!("arn:aws:bedrock:{region}::{PREFIX}")
}
/// The ID of a read, which may also be an ARN of the request's Region.
fn plain<'a>(region: &str, id: &'a str) -> Result<&'a str, Error> {
    if id.starts_with("arn:") {
        return id
            .strip_prefix(prefix(region).as_str())
            .ok_or(Error::InvalidArn);
    }
    Ok(id)
}
/// What IAM is asked about. A read asks before the models are looked up.
pub(super) fn target(region: &str, id: Option<&str>) -> Result<String, Error> {
    match id {
        Some(id) => Ok(prefix(region) + plain(region, id)?),
        None => Ok("*".into()),
    }
}
pub(super) fn inventory(region: &str, id: Option<&str>, models: &[String]) -> Result<Reply, Error> {
    let wanted = id.map(|id| plain(region, id)).transpose()?;
    let mut rows = models.iter().filter(|id| local(id)).map(|id| Model {
        arn: prefix(region) + id,
        id: id.clone(),
    });
    match wanted {
        Some(id) => rows
            .find(|row| row.id == id)
            .map(Reply::Details)
            .ok_or(Error::NotFound),
        None => Ok(Reply::Summaries(rows.collect())),
    }
}
