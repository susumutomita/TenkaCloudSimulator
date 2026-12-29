use std::collections::BTreeMap;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use base64::prelude::*;
use rusqlite::{Connection, OpenFlags};
use serde_json::{Value, json};

use super::super::{
    http::{self, Exchange, Reply},
    redact::Bytes,
};
use super::{Check, Live};

pub(super) fn text(b: &Bytes) -> Result<&str> {
    match b {
        Bytes::Text(s) => Ok(s),
        _ => bail!("expected text in fixture"),
    }
}

pub(super) fn header<'a>(e: &'a Exchange, key: &str) -> Result<Option<&'a str>> {
    e.request
        .headers
        .iter()
        .find(|(k, _)| k.eq_ignore_ascii_case(key))
        .map(|(_, v)| text(v))
        .transpose()
}

// Only a compare --unit process can install routes. Their source is the local
// SDK model used by our fixture, never a supplied recording.
#[derive(serde::Deserialize)]
struct Route {
    service: String,
    signing_name: String,
    operation: String,
    method: String,
    path: String,
    target: String,
}
static LISTS: std::sync::OnceLock<Vec<Route>> = std::sync::OnceLock::new();
pub(super) fn register_lists(path: &std::path::Path, selected: &[String]) -> Result<()> {
    let routes: Vec<Route> = serde_json::from_slice(&std::fs::read(path)?)?;
    let mut keys = std::collections::BTreeSet::new();
    for Route {
        service,
        signing_name,
        operation: op,
        method,
        path,
        target,
    } in &routes
    {
        ensure!(
            selected.contains(service)
                && (op.starts_with("List") || (service == "athena" && op == "CreateWorkGroup"))
                && matches!(method.as_str(), "GET" | "POST")
                && !signing_name.is_empty()
                && signing_name
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || c == b'-')
                && keys.insert((signing_name, method, path, target)),
            "invalid or ambiguous list route"
        );
    }
    ensure!(
        !routes.is_empty() && LISTS.set(routes).is_ok(),
        "invalid list suite"
    );
    Ok(())
}

pub(super) fn workgroup_time(path: &str) -> bool {
    LISTS.get().is_some_and(|routes| {
        routes
            .iter()
            .any(|route| route.service == "athena" && route.operation == "CreateWorkGroup")
    }) && (path.ends_with("/body/WorkGroups/0/CreationTime")
        && path.starts_with("athena:ListWorkGroups ")
        || path.ends_with("/sqlite/aws_catalog_resources/0/document/CreationTime"))
}

fn scope(auth: &str) -> Result<(&str, &str, &str)> {
    let (credential, rest) = auth
        .strip_prefix("AWS4-HMAC-SHA256 Credential=[redacted:")
        .context("expected redacted SigV4")?
        .split_once("]/")
        .context("invalid credential marker")?;
    ensure!(credential.len() == 64, "invalid key marker");
    let (scope, rest) = rest
        .split_once(", SignedHeaders=")
        .context("missing signed headers")?;
    let signed = rest
        .strip_suffix(", Signature=[redacted]")
        .context("expected signature marker")?;
    let parts = scope.split('/').collect::<Vec<_>>();
    let [_, region, service, "aws4_request"] = parts.as_slice() else {
        bail!("invalid scope")
    };
    ensure!(
        matches!(
            *service,
            "sns"
                | "sqs"
                | "ssm"
                | "s3"
                | "iam"
                | "sts"
                | "dynamodb"
                | "acm"
                | "acm-pca"
                | "route53"
                | "elasticloadbalancing"
                | "cloudformation"
                | "ec2"
                | "monitoring"
                | "logs"
                | "autoscaling-plans"
                | "wafv2"
                | "apigateway"
        ) || (*service == "lambda" && super::lambda::active())
            || LISTS
                .get()
                .is_some_and(|routes| routes.iter().any(|r| r.signing_name == *service)),
        "unsupported signing service"
    );
    ensure!(
        !region.is_empty()
            && region
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-'),
        "unsupported signing scope"
    );
    Ok((region, service, signed))
}

pub(super) fn operation(e: &Exchange) -> Result<String> {
    let Some(auth) = header(e, "authorization")? else {
        // SimpleDB uses SigV2 form fields, without an Authorization header.
        if e.method == "POST" && e.target == "/" && header(e, "x-simulator-service")? == Some("sdb")
        {
            let mut actions = text(&e.request.body)?
                .split('&')
                .filter_map(|v| v.strip_prefix("Action="));
            let action = actions.next().context("missing SimpleDB action")?;
            ensure!(
                actions.next().is_none()
                    && matches!(
                        action,
                        "CreateDomain"
                            | "ListDomains"
                            | "DeleteDomain"
                            | "DomainMetadata"
                            | "GetAttributes"
                            | "PutAttributes"
                            | "DeleteAttributes"
                            | "Select"
                    ),
                "invalid SimpleDB operation"
            );
            return Ok(format!("simpledb:{action}"));
        }
        let path = e.target.split('?').next().unwrap_or_default();
        let name = match path {
            _ if super::lambda::active()
                && e.method == "GET"
                && super::lambda::visit(&e.target) =>
            {
                "FunctionUrl"
            }
            "/_simulator/health" => "Health",
            "/_simulator/v1/access" => "Access",
            "/_simulator/v1/capabilities" => "Capabilities",
            "/_simulator/docs/openapi.json" => "OpenAPI",
            "/_simulator/v1/catalog/aws" => "Catalog",
            _ if path.starts_with("/_simulator/v1/iam/principals/")
                && path.ends_with("/policy") =>
            {
                "Policy"
            }
            _ => bail!("unsupported unsigned fixture path"),
        };
        return Ok(format!("simulator:{name}"));
    };
    let (_, service, _) = scope(auth)?;
    let path = e
        .target
        .strip_prefix("/_simulator/providers/aws")
        .unwrap_or(&e.target);
    let method = e.method.as_str();
    let target = header(e, "x-amz-target")?.unwrap_or_default();
    if let Some(routes) = LISTS.get() {
        let route = routes
            .iter()
            .find(|r| {
                r.signing_name == service
                    && r.method == method
                    && r.path == path
                    && r.target == target
            })
            .context("unregistered list request")?;
        return Ok(format!("{}:{}", route.service, route.operation));
    }
    if service == "sns" {
        ensure!(
            method == "POST" && path == "/" && target.is_empty(),
            "unsupported SNS route"
        );
    }
    if service == "sqs" {
        ensure!(
            method == "POST" && path == "/" && target.starts_with("AmazonSQS."),
            "unsupported SQS route"
        );
    }
    let (path, query) = path.split_once('?').unwrap_or((path, ""));
    let name = match service {
        "monitoring" | "logs" | "autoscaling-plans" => {
            ensure!(
                method == "POST" && path == "/" && query.is_empty(),
                "unexpected monitoring target"
            );
            let (service, action) = match service {
                "monitoring" => {
                    let body = text(&e.request.body)?;
                    let mut actions = body.split('&').filter_map(|f| f.strip_prefix("Action="));
                    let op = actions.next().context("missing CloudWatch action")?;
                    ensure!(
                        actions.next().is_none()
                            && body
                                .split('&')
                                .filter(|v| v.starts_with("Version="))
                                .eq(["Version=2010-08-01"]),
                        "unexpected CloudWatch Query"
                    );
                    ("cloudwatch", op)
                }
                "logs" => (
                    service,
                    target
                        .strip_prefix("Logs_20140328.")
                        .context("unknown Logs target")?,
                ),
                _ => (
                    service,
                    target
                        .strip_prefix("AnyScaleScalingPlannerFrontendService.")
                        .context("unknown Auto Scaling Plans target")?,
                ),
            };
            ensure!(
                matches!(
                    (service, action),
                    (
                        "cloudwatch",
                        "PutMetricData"
                            | "GetMetricStatistics"
                            | "PutMetricAlarm"
                            | "DescribeAlarms"
                            | "DeleteAlarms"
                    ) | (
                        "logs",
                        "CreateLogGroup"
                            | "DeleteLogGroup"
                            | "CreateLogStream"
                            | "DeleteLogStream"
                            | "DescribeLogGroups"
                            | "DescribeLogStreams"
                            | "PutLogEvents"
                            | "GetLogEvents"
                    ) | (
                        "autoscaling-plans",
                        "CreateScalingPlan"
                            | "UpdateScalingPlan"
                            | "DeleteScalingPlan"
                            | "DescribeScalingPlans"
                            | "DescribeScalingPlanResources"
                    )
                ),
                "unsupported monitoring operation"
            );
            return Ok(format!("{service}:{action}"));
        }
        "wafv2" => {
            ensure!(
                method == "POST" && path == "/" && query.is_empty(),
                "unexpected WAF route"
            );
            let action = target
                .strip_prefix("AWSWAF_20190729.")
                .context("unknown WAF request")?;
            ensure!(
                matches!(
                    action,
                    "AssociateWebACL"
                        | "CreateWebACL"
                        | "DeleteWebACL"
                        | "DisassociateWebACL"
                        | "GetWebACL"
                        | "GetWebACLForResource"
                        | "ListResourcesForWebACL"
                        | "ListTagsForResource"
                        | "ListWebACLs"
                        | "UpdateWebACL"
                        | "GetRateBasedStatementManagedKeys"
                ),
                "unknown WAF operation"
            );
            action
        }
        "apigateway" => {
            ensure!(
                query.is_empty() && target.is_empty(),
                "unexpected REST parameters"
            );
            super::gateway::operation(method, path)?
        }
        "lambda" => super::lambda::operation(method, path, query)?,
        "elasticloadbalancing" | "ec2" | "cloudformation" => {
            ensure!(
                service != "cloudformation" || super::cloudformation::active(),
                "unregistered stack fixture"
            );
            ensure!(
                method == "POST" && path == "/" && query.is_empty(),
                "unexpected Query target"
            );
            let body = text(&e.request.body)?;
            let version = match service {
                "ec2" => "Version=2016-11-15",
                "cloudformation" => "Version=2010-05-15",
                _ => "Version=2015-12-01",
            };
            ensure!(
                body.split('&')
                    .filter(|v| v.starts_with("Version="))
                    .eq([version]),
                "unexpected Query version"
            );
            let mut actions = body.split('&').filter_map(|v| v.strip_prefix("Action="));
            let op = actions.next().context("missing Query Action")?;
            ensure!(
                actions.next().is_none()
                    && matches!(
                        (service, op),
                        (
                            "cloudformation",
                            "CreateStack"
                                | "DeleteStack"
                                | "DescribeStacks"
                                | "DescribeStackEvents"
                                | "GetTemplate"
                                | "ValidateTemplate"
                        ) | (
                            "ec2",
                            "AssociateRouteTable"
                                | "AttachInternetGateway"
                                | "CopySnapshot"
                                | "CreateInternetGateway"
                                | "CreateNetworkAcl"
                                | "CreateNetworkAclEntry"
                                | "CreateRoute"
                                | "CreateRouteTable"
                                | "CreateSecurityGroup"
                                | "CreateSnapshot"
                                | "CreateSubnet"
                                | "CreateTags"
                                | "CreateVolume"
                                | "CreateVpc"
                                | "DeleteInternetGateway"
                                | "DeleteNetworkAcl"
                                | "DeleteNetworkAclEntry"
                                | "DeleteRoute"
                                | "DeleteRouteTable"
                                | "DeleteSecurityGroup"
                                | "DeleteSnapshot"
                                | "DeleteSubnet"
                                | "DeleteTags"
                                | "DeleteVolume"
                                | "DeleteVpc"
                                | "DescribeInstances"
                                | "DescribeInternetGateways"
                                | "DescribeNetworkAcls"
                                | "DescribeRouteTables"
                                | "DescribeSecurityGroups"
                                | "DescribeSnapshots"
                                | "DescribeSubnets"
                                | "DescribeVolumes"
                                | "DescribeVpcAttribute"
                                | "DescribeVpcs"
                                | "DetachInternetGateway"
                                | "DisassociateRouteTable"
                                | "ModifySubnetAttribute"
                                | "ModifyVolume"
                                | "ModifyVpcAttribute"
                                | "ReplaceNetworkAclAssociation"
                                | "ReplaceNetworkAclEntry"
                                | "ReplaceRoute"
                                | "ReplaceRouteTableAssociation"
                        ) | (
                            "elasticloadbalancing",
                            "CreateLoadBalancer"
                                | "DeleteLoadBalancer"
                                | "DescribeLoadBalancers"
                                | "CreateListener"
                                | "DescribeListeners"
                                | "DeleteListener"
                                | "CreateTargetGroup"
                                | "ModifyTargetGroup"
                                | "DescribeTargetGroups"
                                | "DeleteTargetGroup"
                                | "RegisterTargets"
                                | "DeregisterTargets"
                                | "DescribeTargetHealth"
                        )
                    ),
                "unregistered Query action"
            );
            op
        }
        "iam" | "sts" | "sns" => text(&e.request.body)?
            .split('&')
            .find_map(|v| v.strip_prefix("Action="))
            .context("missing Query action")?,
        "s3" => match (
            method,
            path.trim_start_matches('/').contains('/'),
            query
                .split('&')
                .next()
                .unwrap_or("")
                .split('=')
                .next()
                .unwrap_or(""),
        ) {
            ("GET", false, "" | "max-buckets") if path == "/" => "ListBuckets",
            ("GET", false, "location") => "GetBucketLocation",
            ("HEAD", false, "") => "HeadBucket",
            ("GET", false, "versioning") => "GetBucketVersioning",
            ("GET", false, "default-storage-class") => "GetBucketDefaultStorageClass",
            ("PUT", false, "default-storage-class") => "PutBucketDefaultStorageClass",
            ("GET", false, "tagging") => "GetBucketTagging",
            ("PUT", false, "tagging") => "PutBucketTagging",
            ("DELETE", false, "tagging") => "DeleteBucketTagging",
            ("GET", false, "publicAccessBlock") => "GetPublicAccessBlock",
            ("DELETE", false, "publicAccessBlock") => "DeletePublicAccessBlock",
            ("GET", false, "uploads") => "ListMultipartUploads",
            ("GET", false, "" | "encoding-type") => "ListObjects",
            ("GET", false, "list-type") => "ListObjectsV2",
            ("POST", false, "delete") => "DeleteObjects",
            ("POST", true, "uploads") => "CreateMultipartUpload",
            ("POST", true, "uploadId") => "CompleteMultipartUpload",
            ("DELETE", true, "uploadId") => "AbortMultipartUpload",
            ("GET", true, "uploadId") => "ListParts",
            ("PUT", true, "uploadId" | "partNumber") => "UploadPart",
            ("PUT", true, "") if header(e, "x-amz-copy-source")?.is_some_and(|v| !v.is_empty()) => {
                "CopyObject"
            }
            ("PUT", false, "publicAccessBlock") => "PutPublicAccessBlock",
            ("GET", false, "versions") => "ListObjectVersions",
            ("PUT", false, "versioning") => "PutBucketVersioning",
            ("PUT", false, "") => "CreateBucket",
            ("DELETE", false, "") => "DeleteBucket",
            ("PUT", true, "") => "PutObject",
            ("DELETE", true, "versionId" | "") => "DeleteObject",
            ("GET", true, "versionId" | "") => "GetObject",
            ("HEAD", true, "versionId" | "") => "HeadObject",
            _ => bail!("unsupported S3 fixture operation"),
        },
        "route53" => match method {
            "GET" if path == "/2013-04-01/hostedzone" => "ListHostedZones",
            "GET" if path == "/2013-04-01/testdnsanswer" => "TestDNSAnswer",
            "GET" if path.starts_with("/2013-04-01/change/") => "GetChange",
            "GET" if path.starts_with("/2013-04-01/hostedzone/") && path.ends_with("/rrset") => {
                "ListResourceRecordSets"
            }
            "GET" if path.starts_with("/2013-04-01/hostedzone/") => "GetHostedZone",
            "POST" if path.ends_with("/hostedzone") => "CreateHostedZone",
            "POST" if path.ends_with("/rrset/") => "ChangeResourceRecordSets",
            "DELETE" => "DeleteHostedZone",
            _ => bail!("unsupported Route 53 fixture operation"),
        },
        _ => {
            header(e, "x-amz-target")?
                .and_then(|x| x.split_once('.'))
                .context("missing operation")?
                .1
        }
    };
    ensure!(
        !name.is_empty() && name.bytes().all(|b| b.is_ascii_alphanumeric()),
        "invalid operation name"
    );
    Ok(format!("{service}:{name}"))
}

fn body(e: &Exchange, op: &str, check: &mut Check, server: &Live, host: &str) -> Result<Vec<u8>> {
    let mut body = match &e.request.body {
        Bytes::Binary { base64 } => return Ok(BASE64_STANDARD.decode(base64)?),
        Bytes::Text(v) => check.replace(v),
    };
    if matches!(
        op,
        "ec2:CreateVolume" | "ec2:CreateRouteTable" | "ec2:CreateNetworkAcl"
    ) {
        body = check.ec2.token(op, &body)?;
    }
    if op == "iam:UpdateAccessKey" {
        // SIMK is public metadata, never an SDK signing credential. Bind the
        // form field to both the earlier XML response and the live SQLite row.
        ensure!(
            server.sts_operator.is_some(),
            "expected registered IAM lifecycle"
        );
        let marker = body
            .split('&')
            .find_map(|s| s.strip_prefix("AccessKeyId="))
            .context("missing IAM key identifier")?;
        let db = Connection::open_with_flags(&server.db, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
        let id: String = db.query_row(
            "SELECT key_id FROM aws_iam_access_keys WHERE user_name='ParityUser'",
            [],
            |row| row.get(0),
        )?;
        ensure!(
            check.matches_metadata_id(marker, &id),
            "unknown IAM metadata identifier"
        );
        body = body.replacen(
            &format!("AccessKeyId={marker}"),
            &format!("AccessKeyId={id}"),
            1,
        );
        ensure!(!body.contains("[redacted:"), "unbound IAM input marker");
    }
    if op.starts_with("sns:") {
        body = check.sqs.sns.rebind(&body);
    }
    if op.starts_with("sqs:") {
        body = check.sqs.rebind(&body);
    }
    if op.starts_with("simpledb:") {
        let value = check
            .sdk
            .call(json!({"action":"simpledb","body":body,"host":host}))?;
        let signed = value.as_str().context("missing SimpleDB Query body")?;
        ensure!(!signed.contains("[redacted:"), "unbound SimpleDB field");
        return Ok(signed.as_bytes().to_vec());
    }
    if op.starts_with("wafv2:") {
        body = check.waf.rebind(op, &body)?;
    }
    if body.contains("[redacted:") {
        let mut data: Value = serde_json::from_str(&body)?;
        match op {
            "acm:PutAccountConfiguration" => data["IdempotencyToken"] = json!("fixture1"),
            "acm:ExportCertificate" => {
                data["Passphrase"] = json!(BASE64_STANDARD.encode("passphrase"))
            }
            "acm:ImportCertificate" => {
                let fresh = check.sdk.call(json!({"action":"import"}))?;
                data["Certificate"] = fresh["Certificate"].clone();
                data["PrivateKey"] = fresh["PrivateKey"].clone();
            }
            _ => bail!("missing synthetic fixture for redacted input"),
        }
        body = serde_json::to_string(&data)?;
        ensure!(!body.contains("[redacted:"), "unbound input marker");
    }
    Ok(body.into_bytes())
}

fn encoded(
    e: &Exchange,
    server: &Live,
    host: String,
    check: &mut Check,
    body: &[u8],
) -> Result<Vec<u8>> {
    let req = &e.request;
    ensure!(
        req.missing_bytes == 0
            && req.trailers.is_empty()
            && header(e, "transfer-encoding")?.is_none(),
        "fixture requires unsupported request framing"
    );
    let target = check.replace(&e.target);
    ensure!(
        target.starts_with('/')
            && !target.starts_with("//")
            && !target.contains("[redacted:")
            && target.bytes().all(|b| b.is_ascii_graphic()),
        "invalid origin-form target"
    );
    ensure!(
        matches!(
            e.method.as_str(),
            "GET" | "HEAD" | "POST" | "PUT" | "DELETE"
        ),
        "unsupported request method"
    );
    let mut fields = BTreeMap::new();
    for (name, b) in &req.headers {
        let key = name.to_ascii_lowercase();
        ensure!(
            key.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'-'),
            "invalid header name"
        );
        let source = text(b)?;
        let value = match key.as_str() {
            "host" => host.clone(),
            "content-length" => body.len().to_string(),
            "x-simulator-token" if !source.is_empty() => check.token(source)?.to_owned(),
            "authorization" => continue,
            _ => check.replace(source),
        };
        ensure!(
            !value.contains(['\r', '\n']) && !value.contains("[redacted:"),
            "invalid or unbound request header"
        );
        ensure!(
            fields.insert(key, value).is_none(),
            "duplicate request header"
        );
    }
    ensure!(
        fields.contains_key("host") && (body.is_empty() || fields.contains_key("content-length")),
        "invalid HTTP framing"
    );
    if let Some(auth) = header(e, "authorization")? {
        let (region, service, signed) = scope(auth)?;
        let mut selected = BTreeMap::new();
        for key in signed.split(';') {
            selected.insert(key, fields.get(key).context("missing signed field")?);
        }
        let mut args = json!({"action":"sign","service":service,"region":region,
            "method":e.method,"url":format!("http://{host}{target}"),"headers":selected,
            "body":BASE64_STANDARD.encode(body)});
        if service == "sts" {
            ensure!(
                target == "/"
                    && e.method == "POST"
                    && region == "us-east-1"
                    && matches!(
                        operation(e)?.as_str(),
                        "sts:GetCallerIdentity" | "sts:AssumeRole"
                    )
                    && !fields.contains_key("x-simulator-token")
                    && !fields.contains_key("x-amz-security-token"),
                "unexpected STS Query fixture"
            );
            args["local_operator"] = json!(
                server
                    .sts_operator
                    .as_deref()
                    .context("STS requires the registered IAM fixture")?
            );
        }
        let out = check.sdk.call(args)?;
        ensure!(
            out["authorization"]
                .as_str()
                .is_some_and(|v| v.contains(&format!("SignedHeaders={signed},"))),
            "signed fields changed"
        );
        for (name, v) in out.as_object().context("SDK headers")? {
            fields.insert(name.clone(), v.as_str().context("SDK value")?.to_owned());
        }
    }
    let mut wire = format!("{} {target} HTTP/1.1\r\n", e.method).into_bytes();
    for (name, _) in &req.headers {
        write!(wire, "{name}: {}\r\n", fields[&name.to_ascii_lowercase()])?;
    }
    wire.extend(b"\r\n");
    wire.extend(body);
    Ok(wire)
}

pub(super) fn send(server: &Live, e: &Exchange, op: &str, check: &mut Check) -> Result<Reply> {
    // The recording proxy passed the public Host to a different private
    // port. A number of console capabilities depend on that distinction.
    let addr = header(e, "host")?
        .context("no Host")?
        .parse::<SocketAddr>()?;
    ensure!(addr.ip().is_loopback(), "not a local fixture");
    let host = if addr.port() == server.port {
        format!("127.0.0.1:{}", if server.port == 1 { 2 } else { 1 })
    } else {
        addr.to_string()
    };
    let body = body(e, op, check, server, &host)?;
    let wire = encoded(e, server, host, check, &body)?;
    // ssm_batch_delete installs a temporary abort trigger between requests.
    // Recreate the first of its two identical calls, independent of its result.
    let fault = op == "ssm:DeleteParameters"
        && !check.fault
        && serde_json::from_slice::<Value>(&body)?["Names"]
            == json!(["/batch/fault-a", "/batch/fault-b"]);
    let db = if fault {
        let db = Connection::open_with_flags(&server.db, OpenFlags::SQLITE_OPEN_READ_WRITE)?;
        db.execute_batch("CREATE TRIGGER ssm_batch_fixture_abort BEFORE DELETE ON aws_ssm_parameters WHEN old.name='/batch/fault-b' BEGIN SELECT RAISE(ABORT, 'synthetic fault'); END")?;
        check.fault = true;
        Some(db)
    } else {
        None
    };
    let batch = if op == "sqs:DeleteMessageBatch" {
        check.sqs.inject(&server.db, &body)?
    } else {
        None
    };
    let mut conn = TcpStream::connect_timeout(
        &([127, 0, 0, 1], server.port).into(),
        Duration::from_secs(5),
    )?;
    conn.set_read_timeout(Some(Duration::from_secs(30)))?;
    conn.set_write_timeout(Some(Duration::from_secs(30)))?;
    conn.write_all(&wire)?;
    let data = read_response(conn, &e.method)?;
    if let Some(db) = db {
        db.execute_batch("DROP TRIGGER ssm_batch_fixture_abort")?;
    }
    if let Some(batch) = batch {
        batch.verify()?
    }
    http::reply(&e.method, &data)
}

// Do not half-close the socket to delimit a request. Go treats early EOF
// as a client disconnect and may cancel a transaction still in progress.
fn read_response(conn: TcpStream, method: &str) -> Result<Vec<u8>> {
    const LIMIT: u64 = 128 * 1024 * 1024;
    let mut reader = BufReader::new(conn.take(LIMIT + 1));
    let mut data = Vec::new();
    let line = |input: &mut BufReader<_>, data: &mut Vec<u8>| -> Result<usize> {
        let n = input.read_until(b'\n', data)?;
        ensure!(n >= 2 && data.ends_with(b"\r\n"), "incomplete HTTP line");
        Ok(n)
    };
    loop {
        let start = data.len();
        while line(&mut reader, &mut data)? > 2 {
            ensure!(
                data.len() - start < 128 * 1024,
                "oversized response headers"
            );
        }
        let mut buf = [httparse::EMPTY_HEADER; 128];
        let mut res = httparse::Response::new(&mut buf);
        ensure!(
            res.parse(&data[start..])?.is_complete(),
            "incomplete headers"
        );
        let code = res.code.context("missing status")?;
        if code < 200 {
            continue;
        }
        if method == "HEAD" || matches!(code, 204 | 304) {
            break;
        }
        let find = |k: &str| {
            res.headers
                .iter()
                .find(|h| h.name.eq_ignore_ascii_case(k))
                .map(|h| h.value)
        };
        if let Some(te) = find("transfer-encoding") {
            ensure!(
                te.eq_ignore_ascii_case(b"chunked"),
                "unknown transfer encoding"
            );
            loop {
                let pos = data.len();
                line(&mut reader, &mut data)?;
                let httparse::Status::Complete((_, n)) =
                    httparse::parse_chunk_size(&data[pos..])
                        .map_err(|_| anyhow::anyhow!("chunk size"))?
                else {
                    bail!("partial chunk")
                };
                if n == 0 {
                    while line(&mut reader, &mut data)? > 2 {}
                    break;
                }
                ensure!(
                    n <= LIMIT
                        && reader.by_ref().take(n + 2).read_to_end(&mut data)? as u64 == n + 2,
                    "short chunk"
                );
            }
        } else if let Some(len) = find("content-length") {
            let n = std::str::from_utf8(len)?.parse::<u64>()?;
            ensure!(
                n <= LIMIT && reader.take(n).read_to_end(&mut data)? as u64 == n,
                "short response"
            );
        } else {
            reader.read_to_end(&mut data)?;
        }
        break;
    }
    ensure!(data.len() <= LIMIT as usize, "response too large");
    Ok(data)
}
