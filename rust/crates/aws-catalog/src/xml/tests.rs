use super::*;
use serde_json::json;

fn example(protocol: &str) -> Model {
    serde_json::from_value(json!({
        "source":{"package":"botocore","version":"fixture","file":"","license":"","sha256":"0".repeat(64)},
        "metadata":{"apiVersion":"1","endpointPrefix":"sample","serviceId":"sample","serviceFullName":"sample","protocol":protocol,"xmlNamespace":{"uri":"sample&x"}},
        "operations":{"Show":{"http":{"method":"POST","requestUri":"/","responseCode":202},"errors":[],"output":"Out"}},
        "routes":{"Show":{"http":{"method":"POST","requestUri":"/","responseCode":202}}},
        "shapes":{
            "Out":{"type":"structure","members":{
                "A":{"shape":"Sub","locationName":"z"},
                "B":{"shape":"Items","flattened":true},
                "C":{"shape":"Map","locationName":"attribute"},
                "D":{"shape":"Regular"}
            }},
            "Sub":{"type":"structure","members":{"Text":{"shape":"Text","locationName":"content"}}},
            "Items":{"type":"list","member":{"shape":"Text","locationName":"item"}},
            "Map":{"type":"map","flattened":true,"key":{"shape":"Text","locationName":"k"},"value":{"shape":"Text","locationName":"v"}},
            "Regular":{"type":"map","key":{"shape":"Text"},"value":{"shape":"Text"}},
            "Text":{"type":"string"}
        }
    })).unwrap()
}

fn check(response: Response<Vec<u8>>, status: u16, xml: &str) {
    let body = format!("{HEADER}{xml}");
    assert_eq!(response.status(), status);
    assert_eq!(response.headers()["content-type"], "text/xml");
    assert_eq!(response.headers()["x-amzn-requestid"], "abc");
    assert_eq!(response.headers()["content-length"], body.len().to_string());
    assert_eq!(response.body(), body.as_bytes());
}

#[test]
fn ec2_names_order_flattening_and_escaping() {
    let m = example("ec2");
    m.validate().unwrap();
    let projected = json!({"D":{"x":"ok"},"C":{"z":true,"a":1e-5},"B":["x","y"],"A":{"content":"界\t\r\n&<>\"'\u{1}","Text":"ignored"}});
    check(
        output(&m, "Show", &m.operations["Show"], &projected, "abc"),
        202,
        concat!(
            r#"<ShowResponse xmlns="sample&amp;x/"><requestId>abc</requestId>"#,
            "<z><content>界&#x9;&#xD;&#xA;&amp;&lt;&gt;&#34;&#39;�</content></z>",
            "<item>x</item><item>y</item><attribute><k>a</k><v>1e-05</v></attribute>",
            "<attribute><k>z</k><v>true</v></attribute><D><entry><key>x</key><value>ok</value></entry></D></ShowResponse>"
        ),
    );
    check(
        error(&m, "Failed", 500, "bad&", "abc"),
        500,
        "<Response><Errors><Error><Code>Failed</Code><Message>bad&amp;</Message></Error></Errors><RequestID>abc</RequestID></Response>",
    );
}

#[test]
fn no_output_and_receiver_fault() {
    let mut m = example("query");
    m.metadata.xml_namespace = None;
    m.operations.get_mut("Show").unwrap().output = None;
    check(
        output(&m, "Show", &m.operations["Show"], &json!({}), "abc"),
        202,
        r#"<ShowResponse xmlns=""><ResponseMetadata><RequestId>abc</RequestId></ResponseMetadata></ShowResponse>"#,
    );
    check(
        error(&m, "E<", 503, "busy", "abc"),
        503,
        r#"<ErrorResponse xmlns=""><Error><Type>Receiver</Type><Code>E&lt;</Code><Message>busy</Message></Error><RequestId>abc</RequestId></ErrorResponse>"#,
    );
}

#[cfg(any(feature = "service-rds", feature = "all-services"))]
#[test]
fn rds_uses_modeled_error_and_result_wrapper() {
    let service = crate::load("rds").unwrap();
    let m = service.model();
    let name = "DescribeDBParameterGroups";
    let projected = json!({"Marker":"next","DBParameterGroups":[{"DBParameterGroupName":"demo"}]});
    check(
        output(m, name, &m.operations[name], &projected, "abc"),
        200,
        concat!(
            r#"<DescribeDBParameterGroupsResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/">"#,
            "<DescribeDBParameterGroupsResult><DBParameterGroups><DBParameterGroup>",
            "<DBParameterGroupName>demo</DBParameterGroupName></DBParameterGroup></DBParameterGroups>",
            "<Marker>next</Marker></DescribeDBParameterGroupsResult>",
            "<ResponseMetadata><RequestId>abc</RequestId></ResponseMetadata></DescribeDBParameterGroupsResponse>"
        ),
    );
    check(
        error(m, "DBParameterGroupNotFoundFault", 404, "missing", "abc"),
        404,
        concat!(
            r#"<ErrorResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/">"#,
            "<Error><Type>Sender</Type><Code>DBParameterGroupNotFound</Code><Message>missing</Message></Error>",
            "<RequestId>abc</RequestId></ErrorResponse>"
        ),
    );
}
