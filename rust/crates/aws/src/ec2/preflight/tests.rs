use super::*;
use rusqlite::params;
use serde_json::json;

const VPN: &str = "DescribeVpnGateways";
const ENDPOINT: &str = "DescribeVpcEndpoints";
const TRANSIT: &str = "DescribeTransitGatewayVpcAttachments";
const REGION: &str = "us-west-2";

fn insert(tx: &Transaction<'_>, action: &str, seq: i64, id: &str, doc: Value) -> Result<()> {
    tx.execute(
        "INSERT INTO aws_catalog_resources VALUES('ec2',?1,?2,'',?3,?3,?3,?4,?5,?6,1)",
        params![
            REGION,
            spec(action)?.kind,
            id,
            doc.to_string(),
            r#"{"Name":"blue&green"}"#,
            seq
        ],
    )?;
    Ok(())
}

fn run(tx: &Transaction<'_>, action: &str, query: &str) -> Result<String> {
    let raw = format!("Version=2016-11-15&Action={action}&{query}");
    let parsed = crate::ec2::input::parse(raw.as_bytes())?;
    let crate::ec2::input::Operation::Preflight(fields) = parsed.op else {
        panic!()
    };
    page(tx, REGION, action, &fields, || Ok(()))
}

#[test]
fn vpn_attachments_tags_and_hidden_transit_types() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    insert(
        &tx,
        VPN,
        1,
        "vgw-1",
        json!({"VpnGatewayId":"vgw-1","AmazonSideAsn":64512,"VpcAttachments":[{"VpcId":"vpc-1","State":"attached"}],"Extra":"not projected"}),
    )?;
    let result = run(
        &tx,
        VPN,
        "Filter.1.Name=attachment.vpc-id&Filter.1.Value.1=vpc-*&Filter.2.Name=tag:Name&Filter.2.Value.1=blue*&Filter.3.Name=amazon-side-asn&Filter.3.Value.1=64512",
    )?;
    assert_eq!(
        result,
        "<vpnGatewaySet><item><amazonSideAsn>64512</amazonSideAsn><tagSet><item><key>Name</key><value>blue&amp;green</value></item></tagSet><attachments><item><state>attached</state><vpcId>vpc-1</vpcId></item></attachments><vpnGatewayId>vgw-1</vpnGatewayId></item></vpnGatewaySet>"
    );
    assert_eq!(
        run(
            &tx,
            VPN,
            "VpnGatewayId.1=vgw-1&Filter.1.Name=attachment.state&Filter.1.Value.1=detached"
        )?,
        "<vpnGatewaySet></vpnGatewaySet>"
    );
    insert(
        &tx,
        TRANSIT,
        2,
        "tgw-a",
        json!({"TransitGatewayAttachmentId":"tgw-a","VpcId":"vpc-1","ResourceType":"direct-connect-gateway"}),
    )?;
    insert(
        &tx,
        TRANSIT,
        3,
        "tgw-b",
        json!({"TransitGatewayAttachmentId":"tgw-b","VpcId":"vpc-1","ResourceType":"vpc","Options":{"DnsSupport":"enable"}}),
    )?;
    let result = run(&tx, TRANSIT, "Filter.1.Name=vpc-id&Filter.1.Value.1=vpc-1")?;
    assert!(
        result.contains("<options><dnsSupport>enable</dnsSupport></options>")
            && result.contains(">tgw-b<")
            && !result.contains(">tgw-a<")
    );
    assert_eq!(
        run(&tx, TRANSIT, "TransitGatewayAttachmentIds.1=tgw-a")
            .unwrap_err()
            .code,
        "InvalidTransitGatewayAttachmentID.NotFound"
    );
    Ok(())
}

#[test]
fn endpoint_page_cursor_filter_scope_and_dry_run() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    for seq in [3, 9] {
        let id = format!("vpce-{seq}");
        insert(
            &tx,
            ENDPOINT,
            seq,
            &id,
            json!({"VpcEndpointId":id,"CreationTimestamp":"2026-06-02T13:02:13.456789Z","PrivateDnsEnabled":false,"SubnetIds":["sub-1"]}),
        )?;
    }
    let result = run(&tx, ENDPOINT, "MaxResults=1")?;
    let token = result
        .strip_prefix("<nextToken>")
        .unwrap()
        .split_once("</nextToken>")
        .unwrap()
        .0;
    assert_eq!(token, "b2ee3e53af55ce260000000000000003");
    assert!(
        result.contains("2026-06-02T13:02:13.456Z")
            && result.contains(">vpce-3<")
            && !result.contains(">vpce-9<")
    );
    let next = run(&tx, ENDPOINT, &format!("NextToken={token}&MaxResults=5"))?;
    assert!(next.contains(">vpce-9<") && !next.contains(">vpce-3<"));
    assert_eq!(
        run(
            &tx,
            ENDPOINT,
            &format!("NextToken={token}&Filter.1.Name=tag-key&Filter.1.Value.1=Name")
        )
        .unwrap_err()
        .code,
        "InvalidNextToken"
    );
    assert_eq!(run(&tx, ENDPOINT, "DryRun=true").unwrap_err().status, 412);
    assert_eq!(
        run(&tx, ENDPOINT, "DryRun=true&VpcEndpointId.1=missing")
            .unwrap_err()
            .code,
        "InvalidVpcEndpointId.NotFound"
    );
    assert_eq!(
        run(&tx, TRANSIT, "MaxResults=1").unwrap_err().message,
        "DescribeTransitGatewayVpcAttachmentsRequest.MaxResults must be at least 5."
    );
    Ok(())
}

#[test]
fn hidden_transit_rows_still_require_valid_tags() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    insert(
        &tx,
        TRANSIT,
        1,
        "attach",
        json!({"ResourceType":"direct-connect-gateway"}),
    )?;
    tx.execute("UPDATE aws_catalog_resources SET tags='null'", [])?;
    let error = run(&tx, TRANSIT, "").unwrap_err();
    assert_eq!(error.status, 500);
    assert_eq!(error.message, "Simulator catalog state operation failed.");
    Ok(())
}

const RULES: &str = "DescribeSecurityGroupRules";

#[test]
fn security_group_rules_by_group_id_and_page() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    for seq in 1..=6 {
        let id = format!("sgr-0000000{seq}");
        let group = if seq == 6 {
            "sg-00000002"
        } else {
            "sg-00000001"
        };
        insert(
            &tx,
            RULES,
            seq,
            &id,
            json!({"SecurityGroupRuleId":id,"GroupId":group,"IsEgress":false,"IpProtocol":"tcp","FromPort":80,"ToPort":80,"CidrIpv4":"192.0.2.0/24"}),
        )?;
        tx.execute(
            "UPDATE aws_catalog_resources SET parent=? WHERE id=?",
            [group, &id],
        )?;
    }
    let own = "Filter.1.Name=group-id&Filter.1.Value.1=sg-00000002";
    let result = run(&tx, RULES, own)?;
    assert!(
        result.starts_with("<securityGroupRuleSet><item>")
            && result.contains(">sgr-00000006<")
            && result.contains(">192.0.2.0/24<")
            && result.contains("<isEgress>false</isEgress>")
            && !result.contains(">sgr-00000001<")
    );
    let first = run(&tx, RULES, "MaxResults=5")?;
    let token = first
        .split_once("<nextToken>")
        .and_then(|(_, rest)| rest.split_once('<'))
        .unwrap()
        .0;
    assert!(token.ends_with("0000000000000005") && !first.contains(">sgr-00000006<"));
    let next = run(&tx, RULES, &format!("MaxResults=5&NextToken={token}"))?;
    assert!(next.contains(">sgr-00000006<") && !next.contains(">sgr-00000005<"));
    for (query, status, code) in [
        (
            "SecurityGroupRuleId.1=x",
            400,
            "InvalidSecurityGroupRuleId.Malformed",
        ),
        (
            "SecurityGroupRuleId.1=sgr-00000009",
            400,
            "InvalidSecurityGroupRuleId.NotFound",
        ),
        (
            "SecurityGroupRuleId.1=sgr-00000006&MaxResults=5",
            400,
            "InvalidParameterCombination",
        ),
        ("MaxResults=4", 400, "InvalidParameterValue"),
        (
            "Filter.1.Name=nope&Filter.1.Value.1=x",
            400,
            "InvalidParameterValue",
        ),
        ("DryRun=true", 412, "DryRunOperation"),
    ] {
        let error = run(&tx, RULES, query).unwrap_err();
        assert_eq!(
            (error.status, error.code.as_str()),
            (status, code),
            "{query}"
        );
    }
    Ok(())
}

#[test]
fn addresses_join_interfaces_and_every_store_lends_its_tags() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    insert(
        &tx,
        "DescribeNetworkInterfaces",
        1,
        "eni-00000001",
        json!({"NetworkInterfaceId":"eni-00000001","PrivateIpAddresses":[{"Primary":true,"PrivateIpAddress":"10.0.0.4"}]}),
    )?;
    insert(
        &tx,
        "DescribeAddresses",
        2,
        "eipalloc-1",
        json!({"AllocationId":"eipalloc-1","AssociationId":"eipassoc-1","PublicIp":"198.51.100.7","NetworkInterfaceId":"eni-00000001","PrivateIpAddress":"10.0.0.4"}),
    )?;
    let filter = "Filter.1.Name=association.public-ip&Filter.1.Value.1=198.51.100.*";
    let result = run(&tx, "DescribeNetworkInterfaces", filter)?;
    assert!(
        result.contains("<tagSet><item><key>Name</key>")
            && result.matches("<publicIp>198.51.100.7</publicIp>").count() == 2
    );
    assert!(run(&tx, "DescribeAddresses", "PublicIp.1=198.51.100.7")?.contains(">eipalloc-1<"));
    assert_eq!(
        run(&tx, "DescribeAddresses", "PublicIp.1=198.51.100.8")
            .unwrap_err()
            .code,
        "InvalidAddress.NotFound"
    );
    tx.execute(
        "INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,'vpc-00000001','s','AWS::EC2::VPC',?,1)",
        [REGION, r#"{"Tags":{"Team":"alpha"}}"#],
    )?;
    let tags = |query: &str| run(&tx, "DescribeTags", query);
    assert_eq!(
        tags("Filter.1.Name=resource-type&Filter.1.Value.1=vpc")?,
        "<tagSet><item><key>Team</key><resourceId>vpc-00000001</resourceId><resourceType>vpc</resourceType><value>alpha</value></item></tagSet>"
    );
    assert_eq!(tags("")?.matches("<item>").count(), 3);
    for query in [
        "Filter.1.Name=tag-key&Filter.1.Value.1=Team",
        "MaxResults=4",
    ] {
        assert_eq!(tags(query).unwrap_err().code, "InvalidParameterValue");
    }
    Ok(())
}
