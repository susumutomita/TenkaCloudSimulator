use super::*;
use http::Response;
const NS: &str = "http://elasticloadbalancing.amazonaws.com/doc/2015-12-01/";
const XML: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
pub(super) fn reply(
    result: Result<(String, String)>,
    seq: u64,
    decision: Option<&'static str>,
) -> Response<Vec<u8>> {
    let request = format!("elb-local-{seq:016x}");
    let (status, content, body) = match result {
        Ok((op, value)) => (
            200,
            "text/xml",
            format!(
                "{XML}<{op}Response xmlns=\"{NS}\"><{op}Result>{value}</{op}Result><ResponseMetadata><RequestId>{request}</RequestId></ResponseMetadata></{op}Response>"
            ),
        ),
        Err(e) => {
            let kind = if e.status >= 500 {
                "Receiver"
            } else {
                "Sender"
            };
            (
                e.status,
                "application/xml",
                format!(
                    "{XML}<ErrorResponse xmlns=\"{NS}\"><Error><Type>{kind}</Type><Code>{}</Code><Message>{}</Message></Error><RequestId>{request}</RequestId></ErrorResponse>",
                    e.code,
                    escape(&e.message)
                ),
            )
        }
    };
    let mut builder = Response::builder()
        .status(status)
        .header("content-type", content);
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d);
    }
    builder
        .body(body.into_bytes())
        .expect("fixed ELB response headers")
}
fn field(out: &mut String, key: &str, value: &str) {
    let _ = write!(out, "<{key}>{}</{key}>", escape(value));
}
fn optional(out: &mut String, key: &str, value: &str) {
    if !value.is_empty() {
        field(out, key, value);
    }
}
fn number(out: &mut String, key: &str, n: i64) {
    if n != 0 {
        field(out, key, &n.to_string());
    }
}
pub(super) trait Wire {
    const LIST: &'static str;
    fn write(&self, out: &mut String);
}
impl Wire for LoadBalancer {
    const LIST: &'static str = "LoadBalancers";
    fn write(&self, out: &mut String) {
        optional(out, "VpcId", &self.vpc_id);
        field(out, "LoadBalancerArn", &self.arn);
        field(out, "DNSName", &self.dns_name);
        field(out, "CreatedTime", &self.created);
        field(out, "LoadBalancerName", &self.name);
        field(out, "Scheme", &self.scheme);
        out.push_str("<State><Code>active</Code></State>");
        field(
            out,
            "Type",
            if self.kind.is_empty() {
                "application"
            } else {
                &self.kind
            },
        );
        out.push_str("<AvailabilityZones>");
        for id in &self.subnets {
            out.push_str("<member>");
            field(out, "SubnetId", id);
            if let Some(zone) = self.subnet_zones.get(id) {
                optional(out, "ZoneName", zone);
            }
            out.push_str("</member>");
        }
        out.push_str("</AvailabilityZones><SecurityGroups>");
        for id in &self.security_groups {
            field(out, "member", id);
        }
        out.push_str("</SecurityGroups><IpAddressType>ipv4</IpAddressType>");
    }
}
impl Wire for TargetGroup {
    const LIST: &'static str = "TargetGroups";
    fn write(&self, out: &mut String) {
        field(out, "TargetGroupArn", &self.arn);
        field(out, "TargetGroupName", &self.name);
        let target = match self.kind.as_str() {
            "instance" => {
                out.push_str("<Protocol>HTTP</Protocol><ProtocolVersion>HTTP1</ProtocolVersion>");
                "instance"
            }
            "alb" => {
                out.push_str("<Protocol>TCP</Protocol>");
                "alb"
            }
            _ => "lambda",
        };
        if target != "lambda" {
            number(out, "Port", self.port);
            optional(out, "VpcId", &self.vpc_id);
            out.push_str("<HealthCheckProtocol>HTTP</HealthCheckProtocol><HealthCheckPort>traffic-port</HealthCheckPort>");
        }
        let h = &self.health;
        let _ = write!(
            out,
            "<HealthCheckEnabled>{}</HealthCheckEnabled><HealthCheckIntervalSeconds>{}</HealthCheckIntervalSeconds><HealthCheckTimeoutSeconds>{}</HealthCheckTimeoutSeconds><HealthyThresholdCount>{}</HealthyThresholdCount><UnhealthyThresholdCount>{}</UnhealthyThresholdCount>",
            h.enabled, h.interval, h.timeout, h.healthy, h.unhealthy
        );
        field(out, "HealthCheckPath", &h.path);
        out.push_str("<Matcher>");
        field(out, "HttpCode", &h.matcher);
        out.push_str("</Matcher><LoadBalancerArns>");
        for lb in &self.load_balancer_arns {
            field(out, "member", lb);
        }
        out.push_str("</LoadBalancerArns>");
        field(out, "TargetType", target);
    }
}
impl Wire for Listener {
    const LIST: &'static str = "Listeners";
    fn write(&self, out: &mut String) {
        field(out, "ListenerArn", &self.arn);
        field(out, "LoadBalancerArn", &self.load_balancer_arn);
        field(out, "Port", &self.port.to_string());
        field(out, "Protocol", &self.protocol);
        out.push_str("<DefaultActions><member>");
        let a = &self.action;
        field(out, "Type", &a.kind);
        if a.kind == "forward" {
            optional(out, "TargetGroupArn", &a.target_group_arn);
        }
        number(out, "Order", a.order);
        if a.kind == "forward" {
            out.push_str("<ForwardConfig><TargetGroups><member>");
            field(out, "TargetGroupArn", &a.target_group_arn);
            field(out, "Weight", &a.weight.to_string());
            out.push_str("</member></TargetGroups><TargetGroupStickinessConfig><Enabled>false</Enabled></TargetGroupStickinessConfig></ForwardConfig>");
        } else {
            out.push_str("<FixedResponseConfig>");
            optional(
                out,
                "MessageBody",
                &a.fixed_body.replace(['\u{fffe}', '\u{ffff}'], "�"),
            );
            field(out, "StatusCode", &a.fixed_status);
            optional(out, "ContentType", &a.fixed_content_type);
            out.push_str("</FixedResponseConfig>");
        }
        out.push_str("</member></DefaultActions>");
    }
}
impl Wire for store::TargetHealth {
    const LIST: &'static str = "TargetHealthDescriptions";
    fn write(&self, out: &mut String) {
        out.push_str("<Target>");
        field(out, "Id", &self.target);
        number(out, "Port", self.port);
        out.push_str("</Target><TargetHealth>");
        field(out, "State", &self.state);
        optional(out, "Reason", &self.reason);
        optional(out, "Description", &self.description);
        out.push_str("</TargetHealth>");
    }
}
pub(super) fn list<T: Wire>(items: &[T], marker: &str) -> String {
    let mut out = format!("<{}>", T::LIST);
    for item in items {
        out.push_str("<member>");
        item.write(&mut out);
        out.push_str("</member>");
    }
    let _ = write!(out, "</{}>", T::LIST);
    optional(&mut out, "NextMarker", marker);
    out
}
