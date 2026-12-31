use super::store::Resource;
use std::fmt::Write;
pub(super) fn escape(s: &str) -> String {
    let text: String = s
        .chars()
        .map(|c| match c {
            '\t' | '\n' | '\r' => c,
            '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}' => '\u{fffd}',
            c => c,
        })
        .collect();
    crate::roles::xml::escape(&text)
}
pub(super) fn record(v: &Resource) -> String {
    let mut out = format!(
        "<vpcId>{}</vpcId><ownerId>000000000000</ownerId><state>available</state><cidrBlock>{}</cidrBlock><dhcpOptionsId>{}</dhcpOptionsId><instanceTenancy>default</instanceTenancy><isDefault>false</isDefault><cidrBlockAssociationSet>",
        escape(&v.id),
        escape(&v.cidr),
        escape(&v.dhcp_options)
    );
    for (id, cidr) in &v.ipv4 {
        let _ = write!(
            out,
            "<item><associationId>{}</associationId><cidrBlock>{}</cidrBlock><cidrBlockState><state>associated</state></cidrBlockState></item>",
            escape(id),
            escape(cidr)
        );
    }
    out.push_str("</cidrBlockAssociationSet><ipv6CidrBlockAssociationSet>");
    for (id, cidr) in &v.ipv6 {
        let _ = write!(
            out,
            "<item><associationId>{}</associationId><ipv6CidrBlock>{}</ipv6CidrBlock><ipv6CidrBlockState><state>associated</state></ipv6CidrBlockState><networkBorderGroup>{}</networkBorderGroup><ipv6Pool>Amazon</ipv6Pool><ipv6AddressAttribute>public</ipv6AddressAttribute><ipSource>amazon</ipSource></item>",
            escape(id),
            escape(cidr),
            escape(&v.region)
        );
    }
    out.push_str("</ipv6CidrBlockAssociationSet><tagSet>");
    for (k, value) in &v.tags {
        let _ = write!(
            out,
            "<item><key>{}</key><value>{}</value></item>",
            escape(k),
            escape(value)
        );
    }
    let by = if v.stack_id == "ec2:native" {
        "ec2"
    } else {
        "cloudformation"
    };
    let _ = write!(
        out,
        "</tagSet><simulatorManagedBy>{by}</simulatorManagedBy>"
    );
    out
}
pub(super) fn list(items: &[Resource], token: &str) -> String {
    let mut out = String::from("<reservationSet></reservationSet><vpcSet>");
    for v in items {
        let _ = write!(out, "<item>{}</item>", record(v));
    }
    out.push_str("</vpcSet>");
    if !token.is_empty() {
        let _ = write!(out, "<nextToken>{}</nextToken>", escape(token));
    }
    out
}
