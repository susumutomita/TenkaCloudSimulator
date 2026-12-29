use super::text;
use serde_json::{Value, json};

const MODELED: &str = "Modeled exception named by X-Amzn-ErrorType.";

fn description(message: &str) -> Value {
    json!({"description":message})
}

pub(super) fn descriptions(model: &str, name: &str, operation: &Value, shapes: &Value) -> Value {
    let mut responses = json!({
        "200":description("Projected official output shape."),
        "400":description(MODELED),
        "403":description("AccessDeniedException."),
        "404":description("Not found or no matching official route."),
    });
    let errors = operation["errors"]
        .as_array()
        .into_iter()
        .flatten()
        .map(text);
    if matches!(
        model,
        "resource-groups"
            | "kafka"
            | "mq"
            | "chime-sdk-meetings"
            | "chime-sdk-messaging"
            | "medialive"
            | "mediapackage"
            | "mediapackage-vod"
            | "mediaconnect"
            | "pinpoint"
    ) && errors.clone().any(|code| code == "ForbiddenException")
    {
        responses["403"] = description("ForbiddenException.");
    }
    match model {
        "securityhub" | "fis" => {
            for code in errors {
                let Some(status) = shapes[code]["error"]["httpStatusCode"].as_u64() else {
                    continue;
                };
                if status == 0 || model == "securityhub" && !(400..500).contains(&status) {
                    continue;
                }
                let status = status.to_string();
                if responses[&status].is_null() {
                    responses[status] = if model == "fis" {
                        description(&format!("{code}."))
                    } else {
                        description(MODELED)
                    };
                }
            }
        }
        "quicksight" => {
            responses.as_object_mut().unwrap().remove("403");
            responses["401"] = description("AccessDeniedException.");
            responses["409"] = description(
                "ResourceExistsException, ConflictException or LimitExceededException named by X-Amzn-ErrorType.",
            );
        }
        "medialive" => match name {
            "StartChannel" | "StopChannel" | "DeleteChannel" | "UpdateInput" => {
                responses["409"] = description(
                    "ConflictException: the operation does not fit the state of the channel.",
                );
            }
            "CreateChannel" | "UpdateChannel" | "BatchUpdateSchedule" => {
                responses["422"] = description(
                    "UnprocessableEntityException with ValidationErrors: an input attachment or schedule action the simulator refuses.",
                );
                if name == "UpdateChannel" {
                    responses["409"] = description("ConflictException: the channel is running.");
                }
            }
            "DeleteInput" => {
                responses["409"] =
                    description("ConflictException: the input is attached to a channel.")
            }
            _ => {}
        },
        _ => {}
    }
    responses
}
