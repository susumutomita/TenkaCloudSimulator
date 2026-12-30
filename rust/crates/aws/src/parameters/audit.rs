//! Native SSM and IAM management events. Do not copy
//! arbitrary input, response data, failure messages, or the parameter value.
use super::*;
use std::net::SocketAddr;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
use wire::encode;

pub(crate) fn uuid(host: &dyn Host) -> Result<String> {
    let mut b = [0u8; 16];
    host.random(&mut b).map_err(|_| Failure::internal())?;
    b[6] = b[6] & 15 | 64;
    b[8] = b[8] & 63 | 128;
    let h = format!("{:032x}", u128::from_be_bytes(b));
    Ok(format!(
        "{}-{}-{}-{}-{}",
        &h[..8],
        &h[8..12],
        &h[12..16],
        &h[16..20],
        &h[20..]
    ))
}

pub(super) struct Event<'a> {
    pub request: &'a Request<Vec<u8>>,
    pub region: &'a str,
    pub principal: &'a str,
    pub input: &'a Input,
    pub known: bool,
    pub error: Option<&'a str>,
}
impl Event<'_> {
    pub fn record(&self, db: &mut Connection, host: &dyn Host) -> Option<String> {
        let request_id = uuid(host).ok()?;
        let mut fields = serde_json::Value::Null;
        let mut resources = "[]".to_owned();
        if self.known {
            fields["name"] = json!(self.input.name);
            resources = format!(
                r#"[{{"ResourceType":"AWS::SSM::Parameter","ResourceName":{}}}]"#,
                encode(&self.input.name)
            );
        }
        if rules::supported(&self.input.kind) {
            fields["type"] = json!(self.input.kind)
        }
        if self.input.overwrite {
            fields["overwrite"] = json!(true)
        }
        NativeEvent {
            request: self.request,
            region: self.region,
            principal: self.principal,
            error: self.error,
            source: "ssm.amazonaws.com",
            name: "PutParameter",
            fields,
            resources,
        }
        .record(db, host, &request_id);
        Some(request_id)
    }
}

pub(crate) struct NativeEvent<'a> {
    pub request: &'a Request<Vec<u8>>,
    pub region: &'a str,
    pub principal: &'a str,
    pub error: Option<&'a str>,
    pub source: &'static str,
    pub name: &'static str,
    pub fields: serde_json::Value,
    pub resources: String,
}
impl NativeEvent<'_> {
    pub fn record(&self, db: &mut Connection, host: &dyn Host, request_id: &str) {
        // Audit writes are best effort and cannot roll back an accepted change.
        if let Ok(event_id) = uuid(host) {
            let _ = self.store(
                db,
                host.unix_millis().div_euclid(1000),
                request_id,
                &event_id,
            );
        }
    }
    fn store(
        &self,
        db: &mut Connection,
        now: i64,
        request_id: &str,
        event_id: &str,
    ) -> rusqlite::Result<()> {
        let Some(time) = OffsetDateTime::from_unix_timestamp(now)
            .ok()
            .and_then(|t| t.format(&Rfc3339).ok())
        else {
            return Ok(());
        };
        let user = self.principal;
        let key = header(self.request, "authorization")
            .split_once("Credential=")
            .and_then(|(_, v)| v.split('/').next())
            .unwrap_or_default();
        let mut identity =
            json!({"type":"Unknown","principalId":user,"accountId":ACCOUNT,"userName":user});
        if !key.is_empty() {
            identity["accessKeyId"] = json!(key)
        }
        let address = self
            .request
            .extensions()
            .get::<SocketAddr>()
            .map(|addr| addr.ip().to_string())
            .unwrap_or_default();
        let mut record = json!({
            "eventVersion":"1.11","userIdentity":identity,"eventTime":time,"eventSource":self.source,"eventName":self.name,
            "awsRegion":self.region,"sourceIPAddress":address,"requestParameters":self.fields,"responseElements":null,
            "requestID":request_id,"eventID":event_id,"readOnly":false,"eventType":"AwsApiCall",
            "managementEvent":true,"recipientAccountId":ACCOUNT,"eventCategory":"Management"
        });
        let agent = header(self.request, "user-agent");
        if !agent.is_empty() {
            record["userAgent"] = json!(&agent[..agent.floor_char_boundary(1024)])
        }
        if let Some(code) = self.error {
            record["errorCode"] = json!(code)
        }
        let tx = db.transaction()?;
        // Per-connection counters reset on restart, just like the Go engine.
        tx.execute_batch("CREATE TEMP TABLE IF NOT EXISTS ssm_audit_counts(region TEXT PRIMARY KEY,n INTEGER NOT NULL)")?;
        if tx.execute("INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record,resources) VALUES(?,?,?,?,?,'false',?,?,?,?)",
            params![self.region,event_id,now,self.source,self.name,user,key,encode(&record),self.resources])?!=1{return Ok(())}
        let count:i64=tx.query_row("INSERT INTO temp.ssm_audit_counts VALUES(?,0) ON CONFLICT(region) DO UPDATE SET n=(n+1)%256 RETURNING n",[self.region],|r|r.get(0))?;
        if count == 0 {
            tx.execute(
                "DELETE FROM aws_cloudtrail_events WHERE region=? AND event_s<?",
                params![self.region, now - 90 * 86400],
            )?;
            tx.execute("DELETE FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 AND seq<=(SELECT seq FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 ORDER BY seq DESC LIMIT 1 OFFSET 10000)",[self.region,self.region])?;
        }
        tx.commit()
    }
}
