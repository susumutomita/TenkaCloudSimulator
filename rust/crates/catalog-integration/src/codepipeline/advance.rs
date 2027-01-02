//! Bring the executions of a pipeline to rest under their stage locks.
use super::{
    Result, broken,
    execution::{Execution, detail},
    job::{Failed, Job, record},
    plan::{Plan, Stage},
    stored,
};
use rusqlite::params;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach,
    references::Error,
    store::{Row, write::exactly_one},
};
use tenka_sim_rules::aws::codepipeline::flow::{self, Step};

fn cannot_run() -> Error {
    broken("an execution is open in a pipeline that cannot run")
}

impl Job<'_, '_> {
    /// Fail the approvals that expired, end the actions of ended builds, move
    /// every execution as far as it goes and trim the history.
    pub fn advance(&self, pipeline: &Row) -> Result<()> {
        let (arn, now) = (pipeline.arn.as_str(), self.millis());
        self.expire(arn, now)?;
        self.end_builds(pipeline, now)?;
        let declaration = attach::plain(&pipeline.document)?;
        let plan = Plan::of(&declaration, self.region).ok();
        loop {
            let active = self.active(arn)?;
            let mut waiting = BTreeMap::<usize, Vec<&Execution>>::new();
            let mut moved = false;
            for execution in &active {
                if execution.place == "waiting" {
                    waiting.entry(execution.stage).or_default().push(execution);
                } else {
                    moved |= self.run_stage(plan.as_ref(), execution, now)?;
                }
            }
            if moved {
                continue;
            }
            for (place, queue) in waiting {
                let plan = plan.as_ref().ok_or_else(cannot_run)?;
                let stage = plan.stages.get(place).ok_or_else(cannot_run)?;
                moved |= self.enter(arn, &stage.name, flow::queue(!plan.queued, &queue), now)?;
            }
            if !moved {
                return self.prune(arn);
            }
        }
    }

    /// A stage holds one execution at a time.
    fn enter(
        &self,
        arn: &str,
        stage: &str,
        (older, next): (&[&Execution], Option<&&Execution>),
        now: i64,
    ) -> Result<bool> {
        for execution in older {
            exactly_one(self.tx.execute(
                "UPDATE aws_codepipeline_executions SET status='Superseded',place='done',update_ms=? WHERE seq=? AND place='waiting'",
                params![now, execution.seq],
            ))?;
        }
        let locked: i64 = self.tx.query_row(
            "SELECT count(*) FROM aws_codepipeline_stage_runs WHERE pipeline=? AND stage=? AND status IN ('InProgress','Stopping')",
            params![arn, stage],
            |row| row.get(0),
        )?;
        let Some(next) = next.filter(|_| locked == 0) else {
            return Ok(!older.is_empty());
        };
        exactly_one(self.tx.execute(
            "INSERT INTO aws_codepipeline_stage_runs(execution,pipeline,stage,status) VALUES(?,?,?,'InProgress')",
            params![next.seq, arn, stage],
        ))?;
        exactly_one(self.tx.execute(
            "UPDATE aws_codepipeline_executions SET place='stage',update_ms=? WHERE seq=? AND place='waiting'",
            params![now, next.seq],
        ))?;
        Ok(true)
    }

    /// Fail every open approval whose deadline has passed, at its deadline.
    fn expire(&self, arn: &str, now: i64) -> Result<()> {
        let mut statement = self.tx.prepare(
            "SELECT seq,deadline_ms,detail FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND deadline_ms<=? ORDER BY seq",
        )?;
        let due = statement
            .query_map(params![arn, now], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?))
            })?
            .collect::<rusqlite::Result<Vec<(i64, i64, String)>>>()?;
        for (seq, deadline, text) in due {
            let mut detail = detail(&text)?;
            let status = record(
                &mut detail,
                Err(Failed {
                    code: "JobFailed",
                    message: "The approval action timed out before a response was submitted."
                        .into(),
                }),
            );
            self.end_action(seq, status, deadline, &detail)?;
        }
        Ok(())
    }

    /// Store how an action in progress ended.
    pub fn end_action(
        &self,
        seq: i64,
        status: &str,
        at: i64,
        detail: &serde_json::Value,
    ) -> Result<()> {
        exactly_one(self.tx.execute(
            "UPDATE aws_codepipeline_actions SET status=?,update_ms=?,detail=? WHERE seq=? AND status='InProgress'",
            params![status, at, stored(detail)?, seq],
        ))?;
        Ok(())
    }

    /// Move one execution inside its stage. The answer tells whether it moved.
    fn run_stage(&self, plan: Option<&Plan>, execution: &Execution, now: i64) -> Result<bool> {
        let (run, name): (i64, String) = self.tx.query_row(
            "SELECT seq,stage FROM aws_codepipeline_stage_runs WHERE execution=? AND status IN ('InProgress','Stopping')",
            [execution.seq],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        let ran = self
            .tx
            .prepare(
                "SELECT action,status FROM aws_codepipeline_actions WHERE execution=? AND stage=?",
            )?
            .query_map(params![execution.seq, name], |row| {
                Ok((row.get(0)?, row.get(1)?))
            })?
            .collect::<rusqlite::Result<Vec<(String, String)>>>()?;
        let ran: Vec<_> = ran
            .iter()
            .map(|(name, status)| (name.as_str(), status.as_str()))
            .collect();
        // An execution that is neither stopped nor cancelled runs the current
        // declaration, which its start accepted.
        let stage = plan.and_then(|plan| plan.stages.get(execution.stage));
        let declared: Vec<_> = stage.map_or_else(Vec::new, |stage| {
            let actions = stage.actions.iter();
            actions.map(|a| (a.name.as_str(), a.run_order)).collect()
        });
        let step = flow::step(&flow::Stage {
            ending: &execution.ending,
            ran: &ran,
            declared: &declared,
            retry: match stage {
                Some(stage) => !stage.retry.is_empty() && !self.retried(execution.seq, &name)?,
                None => false,
            },
            last: plan.is_some_and(|plan| execution.stage + 1 == plan.stages.len()),
        });
        let leave = |status: &str| {
            exactly_one(self.tx.execute(
                "UPDATE aws_codepipeline_stage_runs SET status=? WHERE seq=?",
                params![status, run],
            ))
        };
        match step {
            Step::Wait => return Ok(false),
            Step::End(status) => {
                leave(status)?;
                exactly_one(self.tx.execute(
                    "UPDATE aws_codepipeline_executions SET status=?,place='done',update_ms=? WHERE seq=? AND place='stage'",
                    params![status, now, execution.seq],
                ))?;
            }
            Step::Leave => {
                // Without a plan there are no declared actions to end.
                stage.ok_or_else(cannot_run)?;
                leave("Succeeded")?;
                exactly_one(self.tx.execute(
                    "UPDATE aws_codepipeline_executions SET place='waiting',stage=stage+1,update_ms=? WHERE seq=? AND place='stage'",
                    params![now, execution.seq],
                ))?;
            }
            Step::Retry => {
                self.retry(execution.seq, stage.ok_or_else(cannot_run)?)?;
                self.touch(execution.seq, now)?;
            }
            Step::Run(places) => {
                let (plan, stage) = plan.zip(stage).ok_or_else(cannot_run)?;
                for place in places {
                    self.run_action(plan, execution, &stage.name, &stage.actions[place])?;
                }
            }
        }
        Ok(true)
    }

    fn retried(&self, execution: i64, stage: &str) -> Result<bool> {
        Ok(self.tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_codepipeline_retried_actions WHERE execution=? AND stage=?)",
            params![execution, stage],
            |row| row.get(0),
        )?)
    }

    /// Take the actions that a failed stage runs again out of its way.
    fn retry(&self, execution: i64, stage: &Stage) -> Result<()> {
        const AGAIN: &str = "aws_codepipeline_actions WHERE execution=? AND stage=? AND (?='ALL_ACTIONS' OR status<>'Succeeded')";
        const COLUMNS: &str = "seq,id,execution,pipeline,stage,action,status,start_ms,update_ms,deadline_ms,token,answered,summary,updated_by,detail";
        for statement in [
            format!(
                "INSERT INTO aws_codepipeline_retried_actions({COLUMNS}) SELECT {COLUMNS} FROM {AGAIN}"
            ),
            format!("DELETE FROM {AGAIN}"),
        ] {
            self.tx
                .execute(&statement, params![execution, stage.name, stage.retry])?;
        }
        Ok(())
    }
}
