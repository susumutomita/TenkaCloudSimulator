//! Execute the bundled, network-free visitor against a Python program.
use super::*;
use crate::Execution;
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::{Deserialize, Serialize};
const SERVER: &[u8] = include_bytes!("../../../../../internal/workload/python/run_server.py");

#[derive(Serialize)]
pub struct HealthCheck {
    pub healthy: i64,
    pub unhealthy: i64,
    pub timeout: i64,
}
pub struct Visit {
    pub port: i64,
    pub request: Vec<u8>,
    pub limit: i64,
    pub check: Option<HealthCheck>,
}
pub struct Served {
    pub answer: Vec<u8>,
    pub healthy: bool,
    pub note: String,
}
impl Program {
    pub fn serve(&self, visit: Visit) -> Result<Bundle> {
        #[derive(Serialize)]
        struct Message<'a> {
            port: i64,
            #[serde(skip_serializing_if = "Option::is_none")]
            request: Option<String>,
            limit: i64,
            #[serde(skip_serializing_if = "Option::is_none")]
            check: Option<HealthCheck>,
            argv: &'a Option<Vec<String>>,
        }
        let event = Message {
            port: visit.port,
            request: (!visit.request.is_empty()).then(|| STANDARD.encode(visit.request)),
            limit: visit.limit,
            check: visit.check,
            argv: &self.argv,
        };
        let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
        add(&mut writer, "run_program.py", RUN_PROGRAM)?;
        add(&mut writer, "script.py", self.source.as_bytes())?;
        add(&mut writer, "run_server.py", SERVER)?;
        Ok(Bundle {
            code: writer.finish()?.into_inner(),
            handler: "run_server.visit".into(),
            event: event_bytes(&event)?,
        })
    }
}
pub fn read_served(run: &Execution) -> Result<Served> {
    const INVALID: &str = "the program damaged the interpreter that ran it";
    #[derive(Deserialize, Default)]
    #[serde(default)]
    struct Reply {
        answer: Option<String>,
        healthy: bool,
        note: String,
    }
    ensure!(!run.function_error, INVALID);
    let reply: Reply = serde_json::from_slice(&run.payload).map_err(|_| anyhow!(INVALID))?;
    let answer = STANDARD
        .decode(reply.answer.unwrap_or_default())
        .map_err(|_| anyhow!(INVALID))?;
    Ok(Served {
        answer,
        healthy: reply.healthy,
        note: reply.note,
    })
}

#[test]
fn server_arguments_follow_go_json_escaping() {
    let visit = Visit {
        port: 80,
        request: vec![],
        limit: 1000,
        check: None,
    };
    let bundle = Program {
        source: String::new(),
        argv: Some(vec!["<>&\u{2028}\u{2029}".into()]),
    }
    .serve(visit)
    .unwrap();
    assert_eq!(
        bundle.event,
        br#"{"port":80,"limit":1000,"argv":["\u003c\u003e\u0026\u2028\u2029"]}"#
    );
}
