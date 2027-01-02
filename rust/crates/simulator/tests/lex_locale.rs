//! Lex locale metadata and rejected settings through the local HTTP entry point.
#![cfg(feature = "aws")]
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn locale_errors_leave_the_draft_unchanged() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    db.execute(
        "INSERT INTO aws_catalog_resources
         (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
         VALUES ('lexv2-models','us-east-1','bot','','SAMPLE0001','Sample',
         'arn:aws:lex:us-east-1:000000000000:bot/SAMPLE0001',?,'{}',101,1)",
        [json!({"botId":"SAMPLE0001","botName":"Sample","botStatus":"Available"}).to_string()],
    )
    .unwrap();
    // A stored snapshot is outside metadata-only deletion.
    db.execute(
        "INSERT INTO aws_lex_builds(region,bot_id,locale,definition)
         VALUES ('us-east-1','SAMPLE0001','fr_FR','{}')",
        [],
    )
    .unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let send = |method: &str, suffix: &str, body: Value, status: u16| {
        let request = http::Request::builder()
            .method(method)
            .uri(format!(
                "/bots/SAMPLE0001/botversions/DRAFT/botlocales/{suffix}"
            ))
            .header("host", "127.0.0.1:9000")
            .header("x-simulator-service", "lex")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
            .unwrap();
        let reply = sim.handle(request);
        assert_eq!(
            reply.status(),
            status,
            "{method} {suffix} {body}: {}",
            String::from_utf8_lossy(reply.body())
        );
        match status {
            400 => assert_eq!(reply.headers()["x-amzn-errortype"], "ValidationException"),
            501 => assert_eq!(
                reply.headers()["x-amzn-errortype"],
                "UnknownOperationException"
            ),
            _ => {}
        }
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    let unsupported = [
        ("voiceSettings", json!({"voiceId":"Sample"})),
        (
            "unifiedSpeechSettings",
            json!({"speechFoundationModel":{"modelArn":"arn:aws:bedrock:us-east-1::foundation-model/sample.voice"}}),
        ),
        ("speechRecognitionSettings", json!({})),
        ("generativeAISettings", json!({})),
    ];
    let mut create =
        json!({"localeId":"en_US","description":"original","nluIntentConfidenceThreshold":0.4});
    send(
        "PUT",
        "",
        json!({"localeId":"en_us","nluIntentConfidenceThreshold":0.4}),
        400,
    );
    for (key, setting) in &unsupported {
        create[*key] = setting.clone();
        send("PUT", "", create.clone(), 501);
        create.as_object_mut().unwrap().remove(*key);
    }
    assert_eq!(
        send("POST", "", json!({}), 200)["botLocaleSummaries"],
        json!([])
    );
    assert_eq!(send("PUT", "", create, 202)["botLocaleStatus"], "NotBuilt");
    let before = send("GET", "en_US/", Value::Null, 200);
    assert_eq!(before["description"], "original");
    send(
        "PUT",
        "en_US/",
        json!({"nluIntentConfidenceThreshold":2.0}),
        400,
    );
    assert_eq!(send("GET", "en_US/", Value::Null, 200), before);
    for (key, setting) in unsupported {
        send(
            "PUT",
            "en_US/",
            json!({(key):setting,"description":"rejected","nluIntentConfidenceThreshold":0.8}),
            501,
        );
        assert_eq!(send("GET", "en_US/", Value::Null, 200), before);
    }
    send(
        "PUT",
        "en_US/",
        json!({"description":"changed","nluIntentConfidenceThreshold":0.5}),
        202,
    );
    assert_eq!(
        send("GET", "en_US/", Value::Null, 200)["description"],
        "changed"
    );
    let list = send("POST", "", json!({}), 200);
    assert_eq!(list["botLocaleSummaries"][0]["localeId"], "en_US");
    assert_eq!(list["botLocaleSummaries"][0]["description"], "changed");

    let locale = |id: &str| {
        send(
            "PUT",
            "",
            json!({"localeId":id,"nluIntentConfidenceThreshold":0.4}),
            202,
        )
    };
    locale("fr_FR");
    for path in ["en_US/intents/", "fr_FR/intents/"] {
        send("PUT", path, json!({"intentName":"SampleIntent"}), 200);
    }
    let sibling = send("POST", "fr_FR/intents/", json!({}), 200);
    send("DELETE", "fr_FR/", Value::Null, 501);
    assert_eq!(
        send("DELETE", "en_US/", Value::Null, 202),
        json!({"botId":"SAMPLE0001","botVersion":"DRAFT","localeId":"en_US","botLocaleStatus":"Deleting"})
    );
    send("GET", "en_US/", Value::Null, 404);
    assert_eq!(send("POST", "fr_FR/intents/", json!({}), 200), sibling);
    locale("en_US");
    let fresh = send("POST", "en_US/intents/", json!({}), 200);
    assert_eq!(fresh["intentSummaries"].as_array().unwrap().len(), 1);
    assert_eq!(fresh["intentSummaries"][0]["intentName"], "FallbackIntent");
}
