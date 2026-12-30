use super::*;
use crate::lambda::store::{Function, arn, execution_role, get};
use serde_json::json;
use tenka_sim_core::id::random_text;
use tenka_sim_rules::cfn::VALUES_LIMIT_ERROR;

pub(crate) struct Work {
    pub function: Function,
    pub request: callback::Request,
    pub sink: callback::Sink,
    pub event: Vec<u8>,
    pub limit: std::time::Duration,
    pub writer: custom_s3::Request,
}
pub(crate) fn writer(req: &callback::Request) -> custom_s3::Request {
    custom_s3::Request {
        stack_id: req.reference.stack_id.clone(),
        request_id: req.reference.request_id.clone(),
        invocation_id: req.reference.invocation_id.clone(),
        request_type: req.request_type.clone(),
        logical_id: req.logical_id.clone(),
    }
}
pub(super) fn prepare(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    i: usize,
    kind: &str,
) -> Result<std::result::Result<Work, String>> {
    let creating = kind == "Create";
    let r = &stack.resources[i];
    events::append(
        tx,
        host,
        stack,
        Some(r),
        if creating {
            "CREATE_IN_PROGRESS"
        } else {
            "DELETE_IN_PROGRESS"
        },
        "",
    )?;
    let c = r.custom.as_ref().ok_or_else(internal)?;
    let name = c
        .function
        .strip_prefix(&arn(&stack.region, ""))
        .ok_or_else(internal)?;
    let function = match get(tx, &stack.region, name) {
        Ok(f) => f,
        Err(e) if e.0 == "ResourceNotFoundException" => {
            return Ok(Err("The function of ServiceToken does not exist.".into()));
        }
        Err(_) => return Ok(Err("The saved function of ServiceToken is corrupt.".into())),
    };
    if let Err(e) = execution_role(tx, &function.role) {
        return Ok(Err(format!(
            "The function cannot use its execution role: {}",
            e.1
        )));
    }
    if creating {
        let raw = c.declared.clone();
        match custom::resolve(stack, &raw, false, 192 << 10) {
            Ok(value) => stack.resources[i].properties = super::super::compile::json(&value),
            Err(e) if e == VALUES_LIMIT_ERROR => {
                return Ok(Err(
                    "The resolved properties exceed 192 KiB, or all values of the stack 4 MiB."
                        .into(),
                ));
            }
            Err(e) => return Ok(Err(format!("The properties cannot be resolved: {e}."))),
        }
    }
    let r = &mut stack.resources[i];
    let reference = callback::Ref {
        stack_id: stack.id.clone(),
        request_id: random_text(host).map_err(|_| internal())?,
        invocation_id: random_text(host).map_err(|_| internal())?,
    };
    let request = callback::Request {
        reference: reference.clone(),
        request_type: kind.into(),
        logical_id: r.logical_id.clone(),
        physical_id: r.physical_id.clone(),
        deadline: host
            .unix_millis()
            .saturating_add(3600000)
            .saturating_mul(1000000),
    };
    let sink = match callback::issue(tx, host, request.clone()) {
        Ok(s) => s,
        Err(e @ (callback::Error::Invalid | callback::Error::CannotIssue)) => {
            return Ok(Err(format!("The request cannot be saved: {e}.")));
        }
        Err(_) => return Err(internal()),
    };
    let mut body = json!({"RequestType":kind,"ResponseURL":sink.response_url(),"StackId":stack.id,"RequestId":reference.request_id,"ResourceType":r.kind,"LogicalResourceId":r.logical_id,"ResourceProperties":r.properties});
    if !r.physical_id.is_empty() {
        body["PhysicalResourceId"] = json!(r.physical_id);
    }
    let c = r.custom.as_mut().ok_or_else(internal)?;
    c.request = Some(Pending {
        stack_id: reference.stack_id,
        request_id: reference.request_id,
        invocation_id: reference.invocation_id,
    });
    let event = crate::parameters::wire::encode(&body).into_bytes();
    Ok(Ok(Work {
        function,
        writer: writer(&request),
        request,
        sink,
        event,
        limit: std::time::Duration::from_secs(c.timeout),
    }))
}
