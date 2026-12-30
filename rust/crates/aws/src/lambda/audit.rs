//! Both REST code uploads and console edits are UpdateFunctionCode calls.
//! Capture only persisted names before the operation. Finalize the record
//! after the handler's transaction has ended and before sending the response.
use crate::parameters::{
    audit::{NativeEvent, uuid},
    wire::encode,
};
use http::{HeaderValue, Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::{Host, policy::ADMINISTRATOR};

pub(super) struct Audit {
    region: String,
    function: Option<String>,
}

impl Audit {
    pub(super) fn begin(db: &Connection, region: &str, name: &str) -> Self {
        let function = db
            .query_row(
                "SELECT name FROM aws_lambda_functions WHERE region=? AND name=?",
                [region, name],
                |row| row.get(0),
            )
            .ok();
        Self {
            region: region.into(),
            function,
        }
    }

    pub(super) fn finish(
        self,
        db: &mut Connection,
        host: &dyn Host,
        request: &Request<Vec<u8>>,
        principal: &str,
        response: &mut Response<Vec<u8>>,
    ) {
        if response.status().as_u16() >= 500 {
            return;
        }
        let existing = ["x-amzn-requestid", "x-amz-request-id"]
            .into_iter()
            .filter_map(|key| response.headers().get(key)?.to_str().ok())
            .find(|id| !id.is_empty());
        let id = if let Some(id) = existing {
            id.to_owned()
        } else {
            let Ok(id) = uuid(host) else {
                return;
            };
            response.headers_mut().insert(
                "x-amzn-requestid",
                HeaderValue::from_str(&id).expect("ASCII UUID"),
            );
            id
        };
        let (fields, resources) = match self.function {
            Some(name) => (
                json!({"functionName":name}),
                format!(
                    r#"[{{"ResourceType":"AWS::Lambda::Function","ResourceName":{}}}]"#,
                    encode(&name)
                ),
            ),
            None => (Value::Null, "[]".into()),
        };
        let error = response.status().is_client_error().then(|| {
            response
                .headers()
                .get("x-amzn-errortype")
                .and_then(|value| value.to_str().ok())
                .unwrap_or_default()
        });
        NativeEvent {
            request,
            region: &self.region,
            principal: if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            },
            error,
            source: "lambda.amazonaws.com",
            name: "UpdateFunctionCode20150331v2",
            fields,
            resources,
        }
        .record(db, host, &id);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use rusqlite::Connection;
    use serde_json::Value;
    use std::{
        sync::atomic::{AtomicU8, Ordering},
        time::Duration,
    };
    use tenka_sim_core::{Host, Task};

    #[derive(Default)]
    struct Fixture(AtomicU8);
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            1_700_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
            bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
            Ok(())
        }
        fn log(&self, _: &str) {}
        fn sleep(&self, _: Duration) -> Task {
            panic!("unexpected sleep")
        }
        fn spawn(&self, _: Task) {
            panic!("unexpected task")
        }
    }

    fn event(db: &Connection) -> (Value, String) {
        let (record, resources): (String, String) = db
            .query_row(
                "SELECT record,resources FROM aws_cloudtrail_events ORDER BY seq DESC LIMIT 1",
                [],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .unwrap();
        assert!(!record.contains("private"));
        assert!(!resources.contains("private"));
        (serde_json::from_str(&record).unwrap(), resources)
    }

    #[test]
    fn uploads_and_console_edits_record_only_the_existing_name_and_error_code() {
        let mut db = crate::schema::test_db().unwrap();
        let host = Fixture::default();
        db.execute(
            "INSERT INTO aws_lambda_functions VALUES('us-east-1','checkout','{}',0)",
            [],
        )
        .unwrap();
        for (uri, status, error) in [
            ("/2015-03-31/functions/checkout/code", 200, None),
            (
                "/_simulator/v1/lambda/checkout/source",
                403,
                Some("AccessDeniedException"),
            ),
            (
                "/_simulator/v1/lambda/checkout/source",
                412,
                Some("PreconditionFailedException"),
            ),
        ] {
            let req = Request::put(uri).body(b"private code".to_vec()).unwrap();
            let audit = Audit::begin(&db, "us-east-1", "checkout");
            let mut response = Response::builder().status(status);
            if let Some(code) = error {
                response = response.header("x-amzn-errortype", code);
            }
            let mut response = response.body(b"private details".to_vec()).unwrap();
            audit.finish(&mut db, &host, &req, "developer", &mut response);
            let (record, resources) = event(&db);
            assert_eq!(record["eventSource"], "lambda.amazonaws.com");
            assert_eq!(record["eventName"], "UpdateFunctionCode20150331v2");
            assert_eq!(record["awsRegion"], "us-east-1");
            assert_eq!(record["userIdentity"]["userName"], "developer");
            assert_eq!(
                record["requestID"],
                response.headers()["x-amzn-requestid"].to_str().unwrap()
            );
            assert_eq!(
                record["requestParameters"],
                json!({"functionName":"checkout"})
            );
            assert_eq!(record.get("errorCode").and_then(Value::as_str), error);
            assert!(record.get("errorMessage").is_none());
            assert_eq!(
                resources,
                r#"[{"ResourceType":"AWS::Lambda::Function","ResourceName":"checkout"}]"#
            );
        }
    }

    #[test]
    fn unknown_name_is_not_copied_or_looked_up_again_after_dispatch() {
        let mut db = crate::schema::test_db().unwrap();
        let req = Request::put("/2015-03-31/functions/private/code")
            .body(vec![])
            .unwrap();
        let audit = Audit::begin(&db, "eu-west-1", "private");
        db.execute(
            "INSERT INTO aws_lambda_functions VALUES('eu-west-1','private','{}',0)",
            [],
        )
        .unwrap();
        let mut response = Response::builder()
            .status(404)
            .header("x-amz-request-id", "fixed")
            .header("x-amzn-errortype", "ResourceNotFoundException")
            .body(vec![])
            .unwrap();
        audit.finish(&mut db, &Fixture::default(), &req, "", &mut response);
        let (record, resources) = event(&db);
        assert_eq!(record["requestID"], "fixed");
        assert!(!response.headers().contains_key("x-amzn-requestid"));
        assert_eq!(record["userIdentity"]["userName"], ADMINISTRATOR);
        assert_eq!(record["requestParameters"], Value::Null);
        assert_eq!(record["errorCode"], "ResourceNotFoundException");
        assert_eq!(resources, "[]");
    }

    #[test]
    fn server_failures_skip_audit_and_failed_audit_does_not_change_result() {
        let mut db = crate::schema::test_db().unwrap();
        let host = Fixture::default();
        let req = Request::put("/2015-03-31/functions/job/code")
            .body(vec![])
            .unwrap();
        for status in [500, 501, 200] {
            if status == 200 {
                db.execute_batch("CREATE TRIGGER reject_audit BEFORE INSERT ON aws_cloudtrail_events BEGIN SELECT RAISE(ABORT,'test'); END").unwrap();
            }
            let mut response = Response::builder().status(status).body(vec![1]).unwrap();
            Audit::begin(&db, "us-east-1", "job").finish(
                &mut db,
                &host,
                &req,
                "user",
                &mut response,
            );
            assert_eq!(response.status().as_u16(), status);
            assert_eq!(response.body(), &[1]);
            assert_eq!(
                response.headers().contains_key("x-amzn-requestid"),
                status < 500
            );
            assert_eq!(
                db.query_row("SELECT count(*) FROM aws_cloudtrail_events", [], |r| r
                    .get::<_, i64>(0))
                    .unwrap(),
                0
            );
        }
    }
}
