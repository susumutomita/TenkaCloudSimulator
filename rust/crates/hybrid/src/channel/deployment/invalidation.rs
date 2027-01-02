//! Makes a distribution forget what it cached.
use super::{CLOUDFRONT_REGION, Deployment};
use crate::{
    channel::request::CustomRequest,
    clock::{Ctx, now},
    emulator::Call,
    failure::{unanswered, xml_text},
    stacks::{text_at, xml},
};
use anyhow::{Result, bail};
use http::Method;
use std::time::Duration;

const FIELD: &str = "DistributionId";

/// The ID and the status of an invalidation.
fn invalidation(data: &[u8]) -> Option<(String, String)> {
    let read = |root: roxmltree::Node<'_, '_>| {
        let named = root.tag_name().name() == "Invalidation";
        named.then(|| (text_at(root, "Id"), text_at(root, "Status")))
    };
    xml(data, read)
        .ok()
        .flatten()
        .filter(|(id, _)| !id.is_empty())
}

impl Deployment<'_> {
    pub fn invalidate(&self, ctx: &Ctx, request: &CustomRequest) -> Result<()> {
        let id = self.wanted.distribution_id.as_str();
        if id.is_empty() {
            return Ok(());
        }
        let account = request.account();
        let distribution = [format!("arn:aws:cloudfront::{account}:distribution/{id}")];
        let paths = &self.wanted.distribution_paths;
        let items: String = paths
            .iter()
            .map(|path| format!("<Path>{}</Path>", xml_text(path)))
            .collect();
        let items = match paths.len() {
            0 => String::new(),
            _ => format!("<Items>{items}</Items>"),
        };
        let reference = xml_text(&format!("{}-{}", request.id, now().unix_timestamp_nanos()));
        let body = format!(
            r#"<InvalidationBatch xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><Paths><Quantity>{}</Quantity>{items}</Paths><CallerReference>{reference}</CallerReference></InvalidationBatch>"#,
            paths.len()
        );
        let location = format!("/2020-05-31/distribution/{id}/invalidation");
        let call = |path: &str, body: Option<&str>| -> Result<(String, String)> {
            let (method, want, action) = match body {
                Some(_) => (Method::POST, 201, "cloudfront:CreateInvalidation"),
                None => (Method::GET, 200, "cloudfront:GetInvalidation"),
            };
            self.allowed(ctx, action, FIELD, &distribution)?;
            let mut call = Call::new(CLOUDFRONT_REGION, "cloudfront", method, path);
            if let Some(body) = body {
                call = call.header("content-type", "application/xml").body(body);
            }
            let (data, status) = self.emulator.call(ctx, call).unwrap_or_default();
            if status != want {
                bail!(unanswered(action, FIELD, status));
            }
            match invalidation(&data) {
                Some(found) if matches!(found.1.as_str(), "Completed" | "InProgress") => Ok(found),
                _ => bail!(unanswered(action, FIELD, 200)),
            }
        };
        let (created, mut status) = call(&location, Some(&body))?;
        let location = format!("{location}/{created}");
        while status == "InProgress" && self.wanted.wait_for_distribution_invalidation {
            ctx.pause(Duration::from_millis(500))?;
            let found = call(&location, None)?;
            if found.0 != created {
                bail!(unanswered("cloudfront:GetInvalidation", FIELD, 200));
            }
            status = found.1;
        }
        Ok(())
    }
}
