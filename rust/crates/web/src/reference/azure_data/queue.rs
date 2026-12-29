//! Queue Storage's XML operations and schemas (internal/azure/queue/openapi.go).
use serde_json::{Value, json};

const VERSION: &str = "2023-11-03";
const WEEK: u32 = 7 * 24 * 60 * 60;
const MAX_REQUEST: usize = 512 << 10;
const MAX_MESSAGE: usize = 64 << 10;
const QUEUES: &str = "/{account}/{queue}";
const MESSAGES: &str = "/{account}/{queue}/messages";
const MESSAGE: &str = "/{account}/{queue}/messages/{messageId}";

fn parameter(
    name: &str,
    location: &str,
    description: &str,
    required: bool,
    schema: Value,
) -> Value {
    json!({"name":name,"in":location,"description":description,"required":required,"schema":schema})
}
fn integer(minimum: u32, maximum: u32) -> Value {
    json!({"type":"integer","minimum":minimum,"maximum":maximum})
}
fn schema(name: &str) -> Value {
    json!({"$ref":format!("#/components/schemas/{name}")})
}
fn xml(description: &str, schema: Value) -> Value {
    json!({"description":description,"content":{"application/xml":{"schema":schema}}})
}
fn body(required: bool) -> Value {
    json!({"required":required,"content":{"application/xml":{
        "schema":schema("MessageInput"),"example":"<QueueMessage><MessageText>local example</MessageText></QueueMessage>"
    }}})
}

struct Queue<'a> {
    account: &'a str,
}
impl Queue<'_> {
    fn operation(
        &self,
        id: &str,
        summary: &str,
        description: &str,
        mut responses: Value,
        specific: Vec<Value>,
    ) -> Value {
        let mut parameters = vec![
            parameter(
                "account",
                "path",
                "Fixed host-configured storage account.",
                true,
                json!({"type":"string","enum":[self.account],"default":self.account}),
            ),
            parameter(
                "queue",
                "path",
                "Queue name: 3 to 63 lowercase letters, digits or hyphens; no consecutive hyphens.",
                true,
                json!({"type":"string","pattern":"^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$","not":{"pattern":"--"},"example":"example-queue"}),
            ),
            parameter(
                "x-ms-version",
                "header",
                "Only this version is supported.",
                true,
                json!({"type":"string","enum":[VERSION],"default":VERSION}),
            ),
            parameter(
                "X-Simulator-Token",
                "header",
                "Host-issued local token for clients without a console session. Not an Azure credential.",
                false,
                json!({"type":"string","writeOnly":true}),
            ),
        ];
        parameters.extend(specific);
        let size = format!("Request body exceeds {MAX_REQUEST} bytes.");
        for (status, text) in [
            (
                "400",
                "Invalid request (for example, API version, queue name, XML, query parameter or pop receipt).",
            ),
            ("401", "Valid local session or token is required."),
            (
                "403",
                "Authenticated local subject does not own this account.",
            ),
            ("404", "Account, queue or message does not exist."),
            ("413", &size),
            ("500", "Local storage operation failed."),
            (
                "501",
                "Operation or request option is outside the supported subset.",
            ),
        ] {
            responses[status] = match status {
                "401" | "403" => json!({"description":text}),
                _ => xml(text, schema("QueueError")),
            };
        }
        json!({"operationId":id,"summary":summary,"description":description,"parameters":parameters,"responses":responses})
    }
    fn paths(&self) -> Value {
        let id = parameter(
            "messageId",
            "path",
            "Message UUID returned by the service.",
            true,
            json!({"type":"string","format":"uuid"}),
        );
        let receipt = parameter(
            "popreceipt",
            "query",
            "Current opaque receipt for the message. Send the replacement receipt after a receive or update; do not reuse the previous one.",
            true,
            json!({"type":"string","minLength":1}),
        );
        let create = self.operation("CreateQueue","Create queue","Create the named queue in the local account. Calling again leaves the existing queue unchanged.",json!({
            "201":{"description":"Created."},"204":{"description":"Already exists."},"409":xml("Local queue count quota exceeded.",schema("QueueError"))
        }), vec![]);
        let mut send = self.operation("PutMessage","Send message","Enqueue UTF-8 message content; visibility delay must be shorter than its lifetime.",json!({
            "201":xml("Message accepted; identity and initial receipt returned.",schema("SentMessages")),
            "409":xml("Local account message count or storage quota exceeded.",schema("QueueError"))
        }),vec![
            parameter("messagettl","query","Default 604800 seconds; bounded local values are 1 to 604800, or -1 for no expiry.",false,json!({"type":"integer","anyOf":[{"const":-1},{"minimum":1,"maximum":WEEK}]})),
            parameter("visibilitytimeout","query","Seconds before the message can be seen. Default 0.",false,integer(0,WEEK)),
        ]);
        send["requestBody"] = body(true);
        let get = self.operation("GetOrPeekMessages","Receive or peek messages","Leave peekonly unset to receive and reserve messages. To peek without incrementing the dequeue count or changing visibility, send peekonly=true and omit visibilitytimeout. Peek does not return a pop receipt or next visibility time.",json!({
            "200":xml("Visible messages, or an empty QueueMessagesList.",json!({"anyOf":[schema("ReceivedMessages"),schema("PeekedMessages")]}))
        }),vec![
            parameter("peekonly","query","Set true to peek; omit to receive.",false,json!({"type":"boolean","enum":[true]})),
            parameter("numofmessages","query","Maximum number of messages. Default 1.",false,integer(1,32)),
            parameter("visibilitytimeout","query","Reserve for this many seconds on receive (default 30). Not valid with peekonly=true.",false,integer(1,WEEK)),
        ]);
        let mut update = self.operation("UpdateMessage","Update message","Use the message ID and its current receipt. Leave the body empty to change only visibility; with an XML body, replace the message text as well. The new deadline cannot exceed the message expiry.",json!({
            "204":{"description":"Updated. Replace the old pop receipt with the response header.","headers":{
                "x-ms-popreceipt":{"description":"Replacement opaque receipt.","schema":{"type":"string"}},
                "x-ms-time-next-visible":{"description":"UTC next visibility time in RFC 1123 format.","schema":{"type":"string"}}
            }},
            "409":xml("Local account storage quota exceeded.",schema("QueueError"))
        }),vec![id.clone(),receipt.clone(),parameter("visibilitytimeout","query","Seconds before the updated message becomes visible.",true,integer(0,WEEK))]);
        update["requestBody"] = body(false);

        let deleted = json!({"204":{"description":"Deleted."}});
        json!({
            (QUEUES):{"put":create,"delete":self.operation("DeleteQueue","Delete queue","Delete the named queue and all of its messages. This is permanent.",deleted.clone(),vec![])},
            (MESSAGES):{"get":get,"post":send,"delete":self.operation("ClearMessages","Clear messages","Delete all visible and reserved messages in the named queue without deleting the queue.",json!({"204":{"description":"Cleared."}}),vec![])},
            (MESSAGE):{"put":update,"delete":self.operation("DeleteMessage","Delete message","Delete using the current receipt, not an old receipt from a previous receive or update.",deleted,vec![id,receipt])},
        })
    }
}

fn list_schema(receipt: bool, payload: bool) -> Value {
    let datetime = json!({"type":"string","description":"UTC HTTP-date (RFC 1123)."});
    let mut properties = json!({"MessageId":{"type":"string","format":"uuid"},"InsertionTime":datetime,"ExpirationTime":datetime});
    let mut required = vec!["MessageId", "InsertionTime", "ExpirationTime"];
    if receipt {
        properties["PopReceipt"] = json!({"type":"string"});
        properties["TimeNextVisible"] = datetime;
        required.extend(["PopReceipt", "TimeNextVisible"]);
    }
    if payload {
        properties["DequeueCount"] = json!({"type":"integer","minimum":0});
        properties["MessageText"] = json!({"type":"string"});
        required.extend(["DequeueCount", "MessageText"]);
    }
    json!({"type":"object","xml":{"name":"QueueMessagesList"},"properties":{
        "QueueMessage":{"type":"array","items":{"type":"object","properties":properties,"required":required}}
    }})
}

pub(super) fn openapi(account: &str) -> Value {
    let queue = Queue { account };
    json!({
        "openapi":"3.1.0",
        "info":{"title":"Azure Queue Storage (local simulator)","version":VERSION,"description":"Bounded Azure Queue Storage REST operations for this local account, not Microsoft Azure. Sign in to the simulator first; Scalar Test Request uses the same-origin session cookie. SDKs and curl use the optional X-Simulator-Token header in place of that cookie. Only the configured local owner is authorized. Do not enter Azure credentials. Examples are static; send a request to inspect live state. Queue listing, metadata, ARM provisioning and Azure identities are not supported."},
        "externalDocs":{"description":"Microsoft Queue Storage REST API","url":"https://learn.microsoft.com/en-us/rest/api/storageservices/queue-service-rest-api"},
        "servers":[{"url":"/_simulator/providers/azure-queue","description":"This simulator only"}],
        "paths":queue.paths(),
        "components":{"schemas":{
            "MessageInput":{"type":"object","xml":{"name":"QueueMessage"},"required":["MessageText"],"additionalProperties":false,
                "properties":{"MessageText":{"type":"string","description":format!("UTF-8 XML text, at most {MAX_MESSAGE} bytes.")}}},
            "SentMessages":list_schema(true,false),"ReceivedMessages":list_schema(true,true),"PeekedMessages":list_schema(false,true),
            "QueueError":{"type":"object","xml":{"name":"Error"},"required":["Code","Message"],"properties":{"Code":{"type":"string"},"Message":{"type":"string"}}}
        }}
    })
}
