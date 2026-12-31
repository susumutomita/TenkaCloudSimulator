use super::*;
use base64::{
    Engine as _, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};

struct Page {
    scope: String,
    marker: String,
    size: usize,
}
impl Page {
    fn render<T: xml::Wire>(&self, items: &[T], key: impl Fn(&T) -> String) -> Result<String> {
        let scope = URL_SAFE_NO_PAD.encode(&self.scope);
        let prefix = format!("ELB1.{scope}.");
        let start = if self.marker.is_empty() {
            0
        } else {
            let invalid_marker = || invalid("Invalid Marker for this request.");
            let encoded = self
                .marker
                .strip_prefix(&prefix)
                .filter(|_| self.marker.len() <= 4096)
                .ok_or_else(invalid_marker)?;
            let cursor = GeneralPurpose::new(
                &alphabet::URL_SAFE,
                NO_PAD.with_decode_allow_trailing_bits(true),
            )
            .decode(encoded.replace(['\r', '\n'], ""))
            .map_err(|_| invalid_marker())?;
            if cursor.is_empty() {
                return Err(invalid_marker());
            }
            items
                .iter()
                .take_while(|v| key(v).as_bytes() <= cursor.as_slice())
                .count()
        };
        let end = items.len().min(start + self.size);
        let next = if end < items.len() {
            format!("{prefix}{}", URL_SAFE_NO_PAD.encode(key(&items[end - 1])))
        } else {
            String::new()
        };
        Ok(xml::list(&items[start..end], &next))
    }
}
pub(super) fn list(
    tx: &Transaction<'_>,
    region: &str,
    op: &str,
    f: &mut Form,
    auth: &mut Authorize<'_>,
) -> Result<String> {
    let mut scope = format!("{op}\0{region}");
    let mut lb = String::new();
    if op != "DescribeLoadBalancers" {
        let selected = f.get("LoadBalancerArn");
        if op == "DescribeTargetGroups" && selected.as_deref() == Some("") {
            return Err(invalid("LoadBalancerArn must not be empty."));
        }
        lb = selected.unwrap_or_default();
        scope.push('\0');
        scope.push_str(&lb);
    }
    let arns = f.strings(
        match op {
            "DescribeLoadBalancers" => "LoadBalancerArns",
            "DescribeTargetGroups" => "TargetGroupArns",
            _ => "ListenerArns",
        },
        20,
    )?;
    scope.push('\0');
    scope.push_str(&arns.join("\x01"));
    let mut names = Vec::new();
    if op != "DescribeListeners" {
        names = f.strings("Names", 20)?;
        scope.push('\0');
        scope.push_str(&names.join("\x01"));
    }
    match op {
        "DescribeLoadBalancers" if !arns.is_empty() && !names.is_empty() => {
            return Err(invalid("Specify LoadBalancerArns or Names, not both."));
        }
        "DescribeListeners" if lb.is_empty() == arns.is_empty() => {
            return Err(invalid("Specify either LoadBalancerArn or ListenerArns."));
        }
        "DescribeTargetGroups"
            if [!lb.is_empty(), !arns.is_empty(), !names.is_empty()]
                .iter()
                .filter(|&&v| v)
                .count()
                > 1 =>
        {
            return Err(invalid(
                "Specify at most one of LoadBalancerArn, TargetGroupArns or Names.",
            ));
        }
        _ => {}
    }
    let page = Page {
        scope,
        marker: f.text("Marker"),
        size: f.integer("PageSize", 1, 400)?.unwrap_or(400) as usize,
    };
    auth(&format!("elasticloadbalancing:{op}"), "*")?;
    match op {
        "DescribeLoadBalancers" => page
            .render(&store::balancers(tx, region, &arns, &names)?, |v| {
                v.name.clone()
            }),
        "DescribeTargetGroups" => page
            .render(&store::groups(tx, region, &lb, &arns, &names)?, |v| {
                v.name.clone()
            }),
        _ => page.render(&store::listeners(tx, region, &lb, &arns)?, |v| {
            format!("{}\0{}", v.load_balancer_arn, 100000 + v.port)
        }),
    }
}
