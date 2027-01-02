use super::*;
use crate::sdk::digest_text;
use serde_json::value::RawValue;
use std::collections::BTreeMap;

#[derive(Default, serde::Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Answer {
    reason: Option<String>,
    physical_resource_id: String,
    no_echo: bool,
    data: Option<BTreeMap<String, Box<RawValue>>>,
}
impl Answer {
    fn attributes(self) -> BTreeMap<String, String> {
        self.data
            .unwrap_or_default()
            .into_iter()
            .filter_map(|(key, value)| {
                let raw = value.get();
                let text = match raw.as_bytes().first()? {
                    b'"' => serde_json::from_str(raw).ok()?,
                    b't' | b'f' | b'-' | b'0'..=b'9' => raw.to_string(),
                    _ => return None,
                };
                Some((key, text))
            })
            .collect()
    }
}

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
        if let Some(c) = &mut r.custom {
            c.state = if called { "FAILED" } else { "GONE" }.into();
        }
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
/// Saves how the start or the stop of the instance ended.
pub(super) fn machine(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    last: &Last,
) -> Result<()> {
    let Some(i) = machines::of(stack) else {
        return Ok(());
    };
    match (stack.resources[i].launch.as_str(), last) {
        (STARTING, Last::Called(last)) => {
            stack.resources[i].launch = LIVE.into();
            #[cfg(feature = "stack-rds")]
            crate::cloudformation::rds::settled(tx, host, stack)?;
            if last.started {
                let r = Some(&stack.resources[i]);
                return events::append(tx, host, stack, r, "CREATE_COMPLETE", "");
            }
            let message = if last.interrupted {
                "The simulator stopped before the instance was ready."
            } else {
                &last.reason
            };
            failed(tx, host, stack, i, message, true, true)
        }
        (LIVE, Last::Stop(Ok(()))) => {
            stack.resources[i].launch = machines::STOPPED.into();
            Ok(())
        }
        (LIVE, Last::Stop(Err(message))) => failed(tx, host, stack, i, message, true, false),
        _ => Ok(()),
    }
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
    let body: Answer = saved
        .response
        .as_deref()
        .and_then(|v| serde_json::from_slice(v).ok())
        .unwrap_or_default();
    let message = match saved.state.as_str() {
        callback::FAILED => format!(
            "The function answered FAILED: {}",
            body.reason.as_deref().unwrap_or_default()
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
    r.physical_id = body.physical_resource_id.clone();
    if success {
        c.state = "COMPLETE".into();
        c.no_echo = body.no_echo;
        c.attributes = body.attributes();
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

#[test]
fn callback_attributes_retain_number_spelling() {
    let answer:Answer=serde_json::from_str(r#"{"PhysicalResourceId":"a","Data":{"Amount":1.2300,"Big":18446744073709551619,"Other":[1],"Infinity":1e400}}"#).unwrap();
    assert_eq!(answer.physical_resource_id, "a");
    let attributes = answer.attributes();
    assert_eq!(attributes.len(), 3);
    assert_eq!(attributes["Amount"], "1.2300");
    assert_eq!(attributes["Big"], "18446744073709551619");
    assert_eq!(attributes["Infinity"], "1e400");
}
