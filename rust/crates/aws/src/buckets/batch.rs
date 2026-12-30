//! DeleteObjects uses one policy snapshot and one request transaction.
//! An individual refusal rolls back only the current savepoint.
use super::Authorization;
use super::{Call, Failure, Host, Reply, attributes, internal, value, versions, xml};
use rusqlite::Transaction;
use tenka_sim_rules::buckets::batch::{self as rules, Object};

mod document;
#[cfg(test)]
mod tests;

fn identify(body: &mut String, object: &Object) {
    body.push_str(&format!("<Key>{}</Key>", xml::escape(&object.key)));
    if !object.version.is_empty() {
        body.push_str(&format!(
            "<VersionId>{}</VersionId>",
            xml::escape(&object.version)
        ));
    }
}

fn deleted(body: &mut String, object: &Object, version: &versions::Version) {
    body.push_str("<Deleted>");
    identify(body, object);
    if version.marker {
        body.push_str(&format!(
            "<DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>{}</DeleteMarkerVersionId>",
            xml::escape(&version.id)
        ));
    }
    body.push_str("</Deleted>");
}

impl Call<'_> {
    pub(super) fn batch(
        &mut self,
        tx: Transaction<'_>,
        host: &dyn Host,
        snapshot: &Authorization,
    ) -> Result<Reply, Failure> {
        let h = self.request.headers();
        let body = self.request.body();
        rules::body(body.len(), |name| value(h, name))?;
        attributes::checksums(h, body)?;
        let (objects, quiet) = document::parse(body)?;
        let mut plan = rules::authorize(self.name, objects, |action, resource| {
            snapshot.decision(action, resource)
        });
        self.decision = Some(plan.summary);
        let mut result = format!("{}<DeleteResult xmlns=\"{}\">", xml::HEADER, document::NS);
        // No lookup when every key was refused. The first permitted delete
        // checks the bucket, before importing or removing the requested row.
        for object in plan.allowed {
            tx.execute_batch("SAVEPOINT s3_delete")
                .map_err(|_| internal())?;
            match versions::delete_request(
                &tx,
                host,
                self.name,
                &object.key,
                &object.version,
                self.request.extensions().get(),
            ) {
                Ok(version) => {
                    if !quiet {
                        deleted(&mut result, &object, &version);
                    }
                }
                Err(e) if matches!(e.code, "InternalError" | "NoSuchBucket") => return Err(e),
                Err(e) => {
                    tx.execute_batch("ROLLBACK TO s3_delete")
                        .map_err(|_| internal())?;
                    plan.errors.push((object, e));
                }
            }
            tx.execute_batch("RELEASE s3_delete")
                .map_err(|_| internal())?;
        }
        tx.commit().map_err(|_| internal())?;
        for (object, err) in plan.errors {
            result.push_str("<Error>");
            identify(&mut result, &object);
            result.push_str(&format!(
                "<Code>{}</Code><Message>{}</Message></Error>",
                xml::escape(err.code),
                xml::escape(&err.message)
            ));
        }
        result.push_str("</DeleteResult>");
        Ok(xml::xml(200, result))
    }
}
