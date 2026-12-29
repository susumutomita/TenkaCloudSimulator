//! Kinesis Video's local media routes are outside the SDK control model.
use serde_json::{Value, json};

fn header(name: &str, description: &str, required: bool, schema: &Value) -> Value {
    json!({"in":"header","name":name,"description":description,"required":required,"schema":schema})
}

fn success(media: &str, schema: Value, description: &str) -> Value {
    json!({
        "200":{"description":description,"content":{(media):{"schema":schema}}},
        "400":{"description":"InvalidArgumentException or ClientLimitExceededException."},
        "401":{"description":"NotAuthorizedException for the selected stream."},
        "404":{"description":"ResourceNotFoundException."}
    })
}

pub(super) fn add_paths(paths: &mut Value, tag: &str) {
    let string = json!({"type":"string"});
    let binary = json!({"type":"string","format":"binary"});
    let mut routing = header(
        "X-Simulator-Service",
        "Routes unsigned requests from this API reference.",
        true,
        &json!({"type":"string","enum":["kinesisvideo"],"default":"kinesisvideo"}),
    );
    routing["example"] = json!("kinesisvideo");
    let identity = json!([{"required":["StreamName"]},{"required":["StreamARN"]}]);
    let discovery = &mut paths["/getDataEndpoint"]["post"];
    discovery["parameters"] = json!([routing]);
    discovery["description"] = json!(
        "Discover the local numeric-loopback origin for PUT_MEDIA or GET_MEDIA. Select exactly one stream name or ARN."
    );
    discovery["responses"] = success(
        "application/json",
        json!({
            "type":"object","required":["DataEndpoint"],"properties":{"DataEndpoint":{"type":"string","format":"uri"}}
        }),
        "Local origin for the requested operation.",
    );
    discovery["requestBody"]["required"] = json!(true);
    let body = &mut discovery["requestBody"]["content"]["application/json"];
    body["example"] = json!({"StreamName":"workshop-video","APIName":"GET_MEDIA"});
    body["schema"]["additionalProperties"] = json!(false);
    body["schema"]["oneOf"] = identity.clone();
    body["schema"]["properties"]["APIName"] =
        json!({"type":"string","enum":["PUT_MEDIA","GET_MEDIA"]});

    let timecode = json!({"type":"string","enum":["RELATIVE"],"default":"RELATIVE"});
    paths["/putMedia"]["post"] = json!({
        "tags":[tag],"summary":"PutMedia","operationId":"kinesisvideoPutMedia",
        "description":"Send one finite Matroska segment with one AVC track. Supply exactly one stream header. Use the producer start time in seconds or RFC 3339.",
        "externalDocs":{"url":"https://docs.aws.amazon.com/kinesisvideostreams/latest/APIReference/API_dataplane_PutMedia.html"},
        "parameters":[routing,
            header("x-amzn-stream-name","Stream name.",false,&string),
            header("x-amzn-stream-arn","Stream ARN.",false,&string),
            header("x-amzn-fragment-timecode-type","The local media profile uses relative timestamps.",true,&timecode),
            header("x-amzn-producer-start-timestamp","Recording start timestamp.",true,&string)
        ],
        "requestBody":{"required":true,"content":{"application/octet-stream":{"schema":binary}}},
        "responses":success("application/json",string.clone(),"A stream of newline-delimited acknowledgement events. Retained media receives PERSISTED after commit.")
    });
    let selector = json!({
        "type":"object","additionalProperties":false,"required":["StartSelectorType"],
        "properties":{"StartSelectorType":{"type":"string","enum":["EARLIEST","CONTINUATION_TOKEN"]},"ContinuationToken":string},
        "oneOf":[
            {"properties":{"StartSelectorType":{"const":"EARLIEST"}},"not":{"required":["ContinuationToken"]}},
            {"properties":{"StartSelectorType":{"const":"CONTINUATION_TOKEN"}},"required":["ContinuationToken"]}
        ]
    });
    let get_schema = json!({
        "type":"object","additionalProperties":false,"required":["StartSelector"],
        "properties":{"StreamARN":string,"StreamName":string,"StartSelector":selector},
        "oneOf":identity
    });
    paths["/getMedia"]["post"] = json!({
        "tags":[tag],"summary":"GetMedia","operationId":"kinesisvideoGetMedia",
        "description":"Read a finite snapshot of retained local media. Resume with the continuation token returned inside a previous fragment.",
        "externalDocs":{"url":"https://docs.aws.amazon.com/kinesisvideostreams/latest/APIReference/API_dataplane_GetMedia.html"},
        "parameters":[routing],
        "requestBody":{"required":true,"content":{"application/json":{"schema":get_schema,"example":{"StreamName":"workshop-video","StartSelector":{"StartSelectorType":"EARLIEST"}}}}},
        "responses":success("video/x-matroska",binary,"Actual stored Matroska segments and fragment metadata.")
    });
}
