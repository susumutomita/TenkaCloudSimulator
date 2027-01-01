//! The objects of pipelines in the S3 of the emulator.
use super::Stock;
use crate::{
    emulator::{Call, dot_segment},
    form::Form,
    forward::objects::store,
    sign::header,
    stacks::{text_at, xml},
};
use http::{HeaderMap, Method, header::LAST_MODIFIED};
use tenka_sim_aws_catalog::{
    attach::{ObjectFault, PipelineObject},
    authorize::internal,
};
use tenka_sim_rules::aws::codepipeline::object_key;
use time::{
    OffsetDateTime, PrimitiveDateTime, format_description::BorrowedFormatItem,
    macros::format_description,
};

/// The largest object that an action or a build can have.
const LARGEST: usize = 256 << 20;
const DATE: &[BorrowedFormatItem<'_>] = format_description!(
    "[weekday repr:short], [day] [month repr:short] [year] [hour]:[minute]:[second] GMT"
);

fn date(text: &str) -> Option<OffsetDateTime> {
    Some(PrimitiveDateTime::parse(text, DATE).ok()?.assume_utc())
}

fn failed() -> ObjectFault {
    ObjectFault::Failed(internal())
}

impl Stock {
    /// Sends one request as the operator. The policy of the role was evaluated before.
    fn object(
        &self,
        region: &str,
        method: Method,
        path: &str,
        query: Form,
        body: Vec<u8>,
    ) -> Result<(HeaderMap, Vec<u8>), ObjectFault> {
        let ctx = self.ctx();
        let send = |method: Method, query: Form, headers: HeaderMap, body: Vec<u8>| {
            let mut call = Call::new(region, "s3", method, path)
                .query(query)
                .body(body);
            call.headers = headers;
            let request = call.compose(&self.emulator.host, self.emulator.operator())?;
            self.emulator.send(&ctx, request, LARGEST)
        };
        let answer = if method == Method::PUT {
            store(&send, HeaderMap::new(), body)
        } else {
            send(method, query, HeaderMap::new(), body)
        };
        let (head, data) = answer.map_err(|_| failed())?.into_parts();
        let home = header(&head.headers, "x-amz-bucket-region");
        if !home.is_empty() && home != region {
            return Err(ObjectFault::NoBucket);
        }
        if head.status == 200 {
            return Ok((head.headers, data));
        }
        let code = xml(&data, |root| text_at(root, "Code")).unwrap_or_default();
        Err(match code.as_str() {
            "NoSuchBucket" => ObjectFault::NoBucket,
            "NoSuchKey" => ObjectFault::NoObject,
            _ => failed(),
        })
    }

    pub fn versioned(&self, region: &str, bucket: &str) -> Result<bool, ObjectFault> {
        let query = Form::of([("versioning", "")]);
        let path = format!("/{bucket}");
        let (_, data) = self.object(region, Method::GET, &path, query, Vec::new())?;
        let status = xml(&data, |root| text_at(root, "Status"));
        Ok(status.map_err(|_| failed())? == "Enabled")
    }

    pub fn read(
        &self,
        region: &str,
        bucket: &str,
        key: &str,
    ) -> Result<PipelineObject, ObjectFault> {
        if dot_segment(key) {
            return Err(ObjectFault::NoObject);
        }
        let path = format!("/{bucket}/{key}");
        let (headers, data) =
            self.object(region, Method::GET, &path, Form::default(), Vec::new())?;
        let text = |name: &str| header(&headers, name).to_owned();
        Ok(PipelineObject {
            data,
            version: text("x-amz-version-id"),
            etag: text("etag"),
            modified: date(&text(LAST_MODIFIED.as_str())).ok_or_else(failed)?,
        })
    }

    pub fn write(
        &self,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> Result<(), ObjectFault> {
        if !object_key(key) || dot_segment(key) {
            return Err(ObjectFault::Key);
        }
        let path = format!("/{bucket}/{key}");
        self.object(region, Method::PUT, &path, Form::default(), data.to_vec())?;
        Ok(())
    }
}

#[test]
fn a_date_of_http_is_read() {
    let at = date("Thu, 01 Jan 1970 00:01:00 GMT").unwrap();
    assert_eq!(at.unix_timestamp(), 60);
    assert!(date("1970-01-01").is_none());
}
