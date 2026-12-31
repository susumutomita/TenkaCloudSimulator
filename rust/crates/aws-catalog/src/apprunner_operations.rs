//! Catalog metadata only. The host supplies IDs and the bounded catalog writer.
//! A deployment has no terminal outcome until the worker persists one.
use super::*;

pub(super) fn record(
    tx: &Transaction<'_>,
    arn: &str,
    id: &str,
    kind: &str,
    now: i64,
) -> Result<()> {
    let seq: i64 = tx.query_row(
        "SELECT COALESCE(MAX(seq),0)+1 FROM aws_apprunner_operations WHERE service_arn=?",
        [arn],
        |r| r.get(0),
    )?;
    if tx.execute("INSERT INTO aws_apprunner_operations(service_arn,seq,id,type,started_ms) VALUES(?,?,?,?,?)",params![arn,seq,id,kind,now])?!=1{return Err(Error::Storage)}
    if !matches!(kind, "PAUSE_SERVICE" | "DELETE_SERVICE")
        && tx.execute(
            "INSERT INTO aws_apprunner_deployments(operation_id) VALUES(?)",
            [id],
        )? != 1
    {
        return Err(Error::Storage);
    }
    tx.execute(
        "DELETE FROM aws_apprunner_operations WHERE service_arn=? AND seq<=?",
        (arn, seq - 100),
    )?;
    Ok(())
}

impl Services<'_> {
    pub fn operations(
        &self,
        input: &Value,
        authorize: impl FnOnce(&str, &str) -> bool,
    ) -> Result<Value> {
        let arn = input["ServiceArn"].as_str().ok_or(Error::Storage)?;
        if !authorize("apprunner:ListOperations", arn) {
            return Err(Error::Denied);
        }
        find(self.db, self.region, arn)?;
        let prefix = prefix("ListOperations", self.region, arn);
        let before = cursor(input, &prefix, 1 << 62)?;
        let limit = input["MaxResults"].as_u64().unwrap_or(0);
        let mut query=self.db.prepare("SELECT o.seq,o.id,o.type,o.started_ms,d.operation_id IS NOT NULL,d.ended_ms,COALESCE(d.failed,0)
 FROM aws_apprunner_operations o LEFT JOIN aws_apprunner_deployments d ON d.operation_id=o.id WHERE o.service_arn=? AND o.seq<? ORDER BY o.seq DESC")?;
        let mut rows = query.query((arn, before))?;
        let mut items = Vec::new();
        let mut out = json!({});
        let mut last = 0;
        while let Some(r) = rows.next()? {
            if limit > 0 && items.len() as u64 == limit {
                out["NextToken"] = format!("{prefix}{last:016x}").into();
                break;
            }
            last = r.get::<_, i64>(0)?;
            let id: String = r.get(1)?;
            let op = Operation {
                kind: r.get(2)?,
                started: r.get(3)?,
                deployment: r.get(4)?,
                ended: r.get(5)?,
                failed: r.get(6)?,
            };
            let end = op.end(self.now_ms)?;
            let status = match end {
                None => "IN_PROGRESS",
                Some(_) if op.failed => "FAILED",
                Some(_) => "SUCCEEDED",
            };
            let mut item = json!({"Id":id,"Type":op.kind,"Status":status,"TargetArn":arn,"StartedAt":timestamp(op.started)?,"UpdatedAt":timestamp(end.unwrap_or(op.started))?});
            if let Some(at) = end {
                item["EndedAt"] = timestamp(at)?.into()
            }
            items.push(item);
        }
        out["OperationSummaryList"] = items.into();
        Ok(out)
    }

    pub fn transition(
        &mut self,
        action: &str,
        arn: &str,
        id: &str,
        authorize: impl FnOnce(&str, &str) -> bool,
    ) -> Result<Value> {
        let kind = match action {
            "PauseService" => "PAUSE_SERVICE",
            "ResumeService" => "RESUME_SERVICE",
            "DeleteService" => "DELETE_SERVICE",
            "StartDeployment" => "START_DEPLOYMENT",
            _ => return Err(Error::InvalidRequest("Unsupported App Runner transition.")),
        };
        if !authorize(&format!("apprunner:{action}"), arn) {
            return Err(Error::Denied);
        }
        let tx = self.db.transaction()?;
        let doc = find(&tx, self.region, arn)?;
        let (status, _) = Operation::latest(&tx, arn)?.state(&doc, self.now_ms)?;
        let allowed = match action {
            "DeleteService" => matches!(status, "RUNNING" | "PAUSED" | "CREATE_FAILED"),
            "ResumeService" => status == "PAUSED",
            _ => status == "RUNNING",
        };
        if !allowed {
            return Err(Error::InvalidState(format!(
                "{action} cannot run while the service status is {status}."
            )));
        }
        record(&tx, arn, id, kind, self.now_ms)?;
        let result = view(&tx, &doc, self.region, self.account, self.now_ms, false)?;
        tx.commit()?;
        if action == "StartDeployment" {
            return Ok(json!({"OperationId":id}));
        }
        Ok(json!({"Service":result,"OperationId":id}))
    }
}
