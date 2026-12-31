//! Read existing local stack results. Interrupted requests are projected at read
//! time only, so a reader never changes the stored outcome.
use super::*;
const INTERRUPTED: &str = "The request was interrupted before the simulator recorded its outcome; terminate the provisioned product to remove it.";
fn string(row: &rusqlite::Row<'_>, key: &str) -> Result<String> {
    Ok(row.get(key)?)
}
fn list(row: &rusqlite::Row<'_>, key: &str) -> Result<Vec<Value>> {
    Ok(serde_json::from_str::<Option<Vec<Value>>>(&string(row, key)?)?.unwrap_or_default())
}
impl Request<'_> {
    fn detail(&self, r: &rusqlite::Row<'_>) -> Result<Value> {
        let id = string(r, "id")?;
        let name = string(r, "name")?;
        let mut status = string(r, "status")?;
        let mut message = string(r, "status_message")?;
        if status == "UNDER_CHANGE" && !(self.busy)(self.region, &id) {
            status = "ERROR".into();
            message = INTERRUPTED.into();
        }
        let arn = format!(
            "arn:aws:servicecatalog:{}:{}:stack/{name}/{id}",
            self.region, self.account
        );
        let mut out = json!({"Name":name,"Arn":arn,"Type":"CFN_STACK","Id":id,"Status":status,
            "CreatedTime":timestamp(r.get("created_ms")?),"IdempotencyToken":string(r,"token")?,
            "LastRecordId":string(r,"last_record")?,"LastProvisioningRecordId":string(r,"last_provisioning_record")?,
            "ProductId":string(r,"product")?,"ProvisioningArtifactId":string(r,"artifact")?});
        if !message.is_empty() {
            out["StatusMessage"] = json!(message)
        }
        let success = string(r, "last_success_record")?;
        if !success.is_empty() {
            out["LastSuccessfulProvisioningRecordId"] = json!(success)
        }
        Ok(out)
    }
    fn record(&self, tx: &Transaction<'_>, input: &Value) -> Result<Value> {
        if input.get("PageToken").is_some_and(|v| v != "") {
            return Err(INVALID);
        }
        self.authorize("DescribeRecord", "*")?;
        let mut stmt = tx.prepare("SELECT * FROM aws_sc_records WHERE region=? AND id=?")?;
        let mut rows = stmt.query([self.region, text(input, "Id")?])?;
        let r = rows.next()?.ok_or(MISSING)?;
        let pp = string(r, "pp_id")?;
        let mut status = string(r, "status")?;
        let mut errors = list(r, "errors")?;
        if status == "IN_PROGRESS" && !(self.busy)(self.region, &pp) {
            status = "FAILED".into();
            errors.push(json!({"Code":"Interrupted","Description":INTERRUPTED}));
        }
        Ok(json!({"RecordOutputs":[],"RecordDetail":{
            "RecordId":string(r,"id")?,"ProvisionedProductName":string(r,"pp_name")?,
            "Status":status,"CreatedTime":timestamp(r.get("created_ms")?),"UpdatedTime":timestamp(r.get("updated_ms")?),
            "ProvisionedProductType":"CFN_STACK","RecordType":string(r,"record_type")?,
            "ProvisionedProductId":pp,"ProductId":string(r,"product")?,"ProvisioningArtifactId":string(r,"artifact")?,
            "PathId":string(r,"path_id")?,"RecordErrors":errors,"RecordTags":list(r,"tags")?}}))
    }

    pub(super) fn history(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if op == "DescribeRecord" {
            return self.record(tx, input);
        }
        if op == "DescribeProvisionedProduct" {
            let (id, name) = match (input.get("Id"), input.get("Name")) {
                (Some(_), None) => (text(input, "Id")?, ""),
                (None, Some(_)) => ("", text(input, "Name")?),
                _ => return Err(INVALID),
            };
            // Only TerminateProvisionedProduct accepts a stack ARN as a name.
            if name.starts_with("arn:") {
                return Err(INVALID);
            }
            self.authorize(op, "*")?;
            let mut stmt = tx.prepare(
                "SELECT * FROM aws_sc_provisioned WHERE region=?1 AND
                CASE WHEN ?2!='' THEN id=?2 ELSE name=?3 END",
            )?;
            let mut rows = stmt.query([self.region, id, name])?;
            return Ok(
                json!({"ProvisionedProductDetail":self.detail(rows.next()?.ok_or(MISSING)?)?,"CloudWatchDashboards":[]}),
            );
        }
        let level = match input.get("AccessLevelFilter") {
            None => "User",
            Some(v)
                if v["Value"] == "self"
                    && matches!(v["Key"].as_str(), Some("Account" | "User")) =>
            {
                text(v, "Key")?
            }
            _ => return Err(INVALID),
        };
        self.authorize(op, "*")?;
        let page = Page::new(op, self.region, level, input)?;
        let mut stmt = tx.prepare(
            "SELECT * FROM aws_sc_provisioned WHERE region=? AND
            (?='Account' OR owner=?) AND seq>? ORDER BY seq LIMIT ?",
        )?;
        let mut rows = stmt.query(params![
            self.region,
            level,
            self.principal,
            page.after,
            page.limit as i64 + 1
        ])?;
        let mut out = Vec::new();
        while let Some(r) = rows.next()? {
            out.push((r.get("seq")?, self.detail(r)?))
        }
        Ok(page.output("ProvisionedProducts", out))
    }
}
