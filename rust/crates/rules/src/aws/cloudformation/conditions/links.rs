use super::*;
use crate::cfn::{intrinsics::attribute, sub_parts};

fn supports(kind: &str, field: &str) -> bool {
    match kind {
        "AWS::IAM::Role"
        | "AWS::IAM::InstanceProfile"
        | "AWS::S3::Bucket"
        | "AWS::Lambda::Function"
        | "AWS::Logs::LogGroup" => field == "Arn",
        "AWS::SSM::Parameter" => field == "Value",
        "AWS::ApiGateway::RestApi" => field == "RootResourceId",
        "AWS::WAFv2::WebACL" => matches!(field, "Arn" | "Id" | "Capacity" | "LabelNamespace"),
        "AWS::CloudFront::VpcOrigin" => matches!(field, "Arn" | "Id"),
        "AWS::ECS::TaskDefinition" => field == "TaskDefinitionArn",
        "AWS::ECR::Repository" => matches!(field, "Arn" | "RepositoryUri"),
        "AWS::IAM::ManagedPolicy" => field == "PolicyArn",
        "AWS::Lambda::Url" => matches!(field, "FunctionUrl" | "FunctionArn"),
        "AWS::EC2::Instance" => field == "PublicDnsName",
        "AWS::EC2::VPC" => matches!(field, "VpcId" | "CidrBlock"),
        "AWS::EC2::Subnet" => matches!(field, "SubnetId" | "VpcId" | "AvailabilityZone"),
        "AWS::EC2::InternetGateway" => field == "InternetGatewayId",
        "AWS::EC2::RouteTable" => field == "RouteTableId",
        "AWS::EC2::SecurityGroup" => matches!(field, "GroupId" | "VpcId"),
        "AWS::EC2::SubnetRouteTableAssociation" => field == "Id",
        "AWS::ElasticLoadBalancingV2::LoadBalancer" => matches!(
            field,
            "DNSName" | "LoadBalancerArn" | "LoadBalancerFullName" | "LoadBalancerName"
        ),
        "AWS::ElasticLoadBalancingV2::TargetGroup" => matches!(
            field,
            "TargetGroupArn" | "TargetGroupFullName" | "TargetGroupName"
        ),
        "AWS::ElasticLoadBalancingV2::Listener" => field == "ListenerArn",
        "AWS::RDS::DBInstance" => matches!(
            field,
            "Endpoint.Address" | "Endpoint.Port" | "DBInstanceArn"
        ),
        "AWS::CloudFormation::CustomResource" => true,
        _ => {
            kind.len() <= 60
                && kind.strip_prefix("Custom::").is_some_and(|s| {
                    !s.is_empty()
                        && s.bytes()
                            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'@' | b'-'))
                })
        }
    }
}

/// Call on the original value after select() checks its shape, then on
/// the projected value with selected set for active resources and outputs.
pub fn links(
    value: &Value,
    resources: &Object,
    refs: &Strings,
    enabled: &Flags,
    selected: bool,
) -> Result<()> {
    let reference = |name: &str, is_attr: bool| -> Result<()> {
        let logical = if is_attr {
            let (logical, field) = name
                .split_once('.')
                .filter(|(a, b)| !a.is_empty() && !b.is_empty())
                .ok_or("invalid attribute reference")?;
            let resource = resources.get(logical).ok_or("unknown attribute resource")?;
            let kind = resource
                .object()
                .and_then(|r| r.get("Type"))
                .map_or("", Value::text);
            if !supports(kind, field) {
                return Err("unsupported resource attribute reference".into());
            }
            logical
        } else {
            if name == "AWS::NoValue" {
                return Ok(());
            }
            if name.contains('.') {
                return Err("Ref requires a logical ID, not an attribute".into());
            }
            if !resources.contains_key(name) {
                return if refs.contains_key(name) {
                    Ok(())
                } else {
                    Err("unknown template reference".into())
                };
            }
            name
        };
        if selected && !enabled.get(logical).copied().unwrap_or(false) {
            return Err("active declaration references a disabled resource".into());
        }
        Ok(())
    };
    let mut stack = alloc::vec![value];
    while let Some(item) = stack.pop() {
        match item {
            Value::Array(items) => stack.extend(items.iter().rev()),
            Value::Object(obj) => {
                if let Some(raw) = obj.get("Ref") {
                    reference(raw.text(), false)?
                } else if let Some(raw) = obj.get("Fn::GetAtt") {
                    reference(&attribute(raw), true)?
                } else if let Some(raw) = obj.get("Fn::Sub") {
                    for part in sub_parts(raw.text())? {
                        if !part.name.is_empty() && !part.escaped {
                            reference(part.name, part.name.contains('.'))?
                        }
                    }
                } else {
                    stack.extend(obj.values().rev())
                }
            }
            _ => (),
        }
    }
    Ok(())
}
pub fn dependency(value: &Value, resources: &Object, enabled: &Flags, active: bool) -> Result<()> {
    let items = match value {
        Value::Null => return Ok(()),
        Value::String(_) => core::slice::from_ref(value),
        Value::Array(items) => items.as_slice(),
        _ => return Err("invalid DependsOn".into()),
    };
    if items.is_empty() {
        return Err("empty DependsOn".into());
    }
    for item in items {
        let Value::String(name) = item else {
            return Err("invalid DependsOn logical ID".into());
        };
        if !resources.contains_key(name) {
            return Err("unknown DependsOn logical ID".into());
        }
        if active && !enabled.get(name).copied().unwrap_or(false) {
            return Err("active declaration depends on a disabled resource".into());
        }
    }
    Ok(())
}
