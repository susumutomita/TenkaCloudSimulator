use super::*;
use crate::sdk::digest_text;
use serde_json::Value;

pub(super) fn failed(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    i: usize,
    message: &str,
    called: bool,
    creating: bool,
) -> Result<()> {
    let r = &mut stack.resources[i];
    let key = r.logical_id.clone();
    if creating {
        let c = r.custom.as_mut().ok_or_else(internal)?;
        c.state = if called { "FAILED" } else { "GONE" }.into();
        if called && r.physical_id.is_empty() {
            let digest = digest_text(format!("{}\0{key}", stack.id).as_bytes());
            r.physical_id = format!("{}-{key}-{}", stack.name, &digest[..12]);
        }
    }
    let status = if creating {
        "CREATE_FAILED"
    } else {
        "DELETE_FAILED"
    };
    events::append(
        tx,
        host,
        stack,
        Some(&stack.resources[i]),
        status,
        &reason(message),
    )?;
    if creating {
        if stack.status == "CREATE_IN_PROGRESS" {
            change(
                tx,
                host,
                stack,
                "ROLLBACK_IN_PROGRESS",
                &format!("The following resource failed to create: {key}."),
            )?
        }
    } else {
        let status = if stack.status == "ROLLBACK_IN_PROGRESS" {
            "ROLLBACK_FAILED"
        } else {
            "DELETE_FAILED"
        };
        change(
            tx,
            host,
            stack,
            status,
            &format!("The following resource failed to delete: {key}."),
        )?;
    }
    Ok(())
}
pub(super) fn settle(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    i: usize,
    last: &Outcome,
) -> Result<()> {
    let r = &mut stack.resources[i];
    let c = r.custom.as_mut().ok_or_else(internal)?;
    let reference = reference(&c.request.take().ok_or_else(internal)?);
    let saved = callback::inspect(tx, host, &reference).map_err(|_| internal())?;
    if saved.state == callback::PENDING {
        callback::cancel(tx, host, &reference).map_err(|_| internal())?;
    }
    callback::retire(tx, &reference).map_err(|_| internal())?;
    let body: Value = saved
        .response
        .as_deref()
        .and_then(|v| serde_json::from_slice(v).ok())
        .unwrap_or_default();
    let message = match saved.state.as_str() {
        callback::FAILED => format!(
            "The function answered FAILED: {}",
            body["Reason"].as_str().unwrap_or_default()
        ),
        callback::CANCELLED => "DeleteStack cancelled the request.".into(),
        callback::EXPIRED if last.started => {
            format!("The function did not answer within {} seconds.", c.timeout)
        }
        callback::EXPIRED if !last.interrupted => {
            "The function did not start within one hour.".into()
        }
        _ => last.reason.clone(),
    };
    let success = saved.state == callback::SUCCEEDED;
    if saved.request.request_type == "Delete" {
        if success {
            custom_s3::confirm_delete(tx, &request::writer(&saved.request))?;
            c.state = "GONE".into();
            return events::append(
                tx,
                host,
                stack,
                Some(&stack.resources[i]),
                "DELETE_COMPLETE",
                "",
            );
        }
        if last.interrupted && saved.response.is_none() {
            return Ok(());
        }
        return failed(tx, host, stack, i, &message, false, false);
    }
    r.physical_id = body["PhysicalResourceId"]
        .as_str()
        .unwrap_or_default()
        .into();
    if success {
        c.state = "COMPLETE".into();
        c.no_echo = body["NoEcho"].as_bool().unwrap_or_default();
        c.attributes = body["Data"]
            .as_object()
            .into_iter()
            .flatten()
            .filter_map(|(k, v)| {
                Some((
                    k.clone(),
                    match v {
                        Value::String(s) => s.clone(),
                        Value::Bool(_) | Value::Number(_) => v.to_string(),
                        _ => return None,
                    },
                ))
            })
            .collect();
        return events::append(
            tx,
            host,
            stack,
            Some(&stack.resources[i]),
            "CREATE_COMPLETE",
            "",
        );
    }
    failed(
        tx,
        host,
        stack,
        i,
        &message,
        last.started || last.interrupted,
        true,
    )
}
