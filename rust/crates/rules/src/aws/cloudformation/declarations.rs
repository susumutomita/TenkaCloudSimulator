//! Declarations are checked before resolving resource values. ValidateTemplate
//! never provisions a resource or reads a live parameter.
use super::{Object, Result, Value};
use alloc::{format, string::String, vec::Vec};

pub fn custom(kind: &str) -> bool {
    kind == "AWS::CloudFormation::CustomResource"
        || kind.len() <= 60
            && kind.strip_prefix("Custom::").is_some_and(|s| {
                !s.is_empty()
                    && s.bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"_@-".contains(&b))
            })
}

pub fn supported(kind: &str) -> bool {
    custom(kind)
        || kind.starts_with("AWS::ApiGateway::")
        || matches!(
            kind,
            "AWS::WAFv2::WebACL"
                | "AWS::WAFv2::WebACLAssociation"
                | "AWS::ECR::Repository"
                | "AWS::ECS::TaskDefinition"
                | "AWS::CloudFront::VpcOrigin"
                | "AWS::SSM::Parameter"
                | "AWS::IAM::Role"
                | "AWS::IAM::InstanceProfile"
                | "AWS::IAM::ManagedPolicy"
                | "AWS::Logs::LogGroup"
                | "AWS::S3::Bucket"
                | "AWS::Lambda::Function"
                | "AWS::Lambda::Permission"
                | "AWS::Lambda::Url"
                | "AWS::EC2::Instance"
                | "AWS::ElasticLoadBalancingV2::LoadBalancer"
                | "AWS::ElasticLoadBalancingV2::TargetGroup"
                | "AWS::ElasticLoadBalancingV2::Listener"
                | "AWS::RDS::DBInstance"
                | "AWS::RDS::DBSubnetGroup"
                | "AWS::EC2::VPC"
                | "AWS::EC2::Subnet"
                | "AWS::EC2::InternetGateway"
                | "AWS::EC2::VPCGatewayAttachment"
                | "AWS::EC2::RouteTable"
                | "AWS::EC2::Route"
                | "AWS::EC2::SubnetRouteTableAssociation"
                | "AWS::EC2::SecurityGroup"
        )
}

pub fn check(t: &Object) -> Result<()> {
    for key in t.keys() {
        if !matches!(
            key.as_str(),
            "AWSTemplateFormatVersion"
                | "Description"
                | "Metadata"
                | "Parameters"
                | "Rules"
                | "Conditions"
                | "Resources"
                | "Outputs"
        ) {
            return Err(format!("Unsupported template section: {key}"));
        }
    }
    if let Some(v) = t.get("Description")
        && !matches!(v, Value::String(s) if s.len()<=1024)
    {
        return Err("Description must be a string of at most 1024 bytes.".into());
    }
    for key in ["Metadata", "Parameters", "Rules", "Conditions", "Outputs"] {
        if t.get(key).is_some_and(|v| v.object().is_none()) {
            return Err(format!("{key} must be an object."));
        }
    }
    if t.get("Outputs")
        .and_then(Value::object)
        .is_some_and(|o| o.len() > 200)
    {
        return Err("Outputs can declare at most 200 outputs.".into());
    }
    let resources = t
        .get("Resources")
        .and_then(Value::object)
        .filter(|r| (1..=100).contains(&r.len()))
        .ok_or("Require 1–100 supported resources.")?;
    for (id, item) in resources {
        if !super::conditions::valid_name(id) {
            return Err("Invalid resource logical ID.".into());
        }
        let entry = item.object().ok_or("Unsupported resource type: ")?;
        let kind = entry.get("Type").map_or("", Value::text);
        if !supported(kind) {
            return Err(format!("Unsupported resource type: {kind}"));
        }
        for (k, v) in entry {
            match k.as_str() {
                "DeletionPolicy" | "UpdateReplacePolicy"
                    if custom(kind) || kind == "AWS::ECS::TaskDefinition" =>
                {
                    if !matches!(v.text(), "Retain" | "Delete") {
                        return Err(format!(
                            "Task definitions and custom resources support only Retain or Delete for {k}"
                        ));
                    }
                }
                "DeletionPolicy" | "UpdateReplacePolicy" if kind.starts_with("AWS::RDS::") => {
                    if v.text() != "Delete" {
                        return Err(format!(
                            "{k} of {id} supports only Delete: the simulator takes no snapshot of a database."
                        ));
                    }
                }
                "Version" if custom(kind) => {
                    if v.text() != "1.0" {
                        return Err("Custom resources support only Version 1.0.".into());
                    }
                }
                "Type" | "Properties" | "DependsOn" | "Condition" => {}
                _ => return Err(format!("Unsupported resource attribute: {k}")),
            }
        }
        if kind == "AWS::RDS::DBInstance" && !entry.contains_key("DeletionPolicy") {
            return Err(format!(
                "{id} needs DeletionPolicy: Delete. Without it AWS takes a snapshot of the database, which the simulator cannot."
            ));
        }
        if entry
            .get("Properties")
            .is_some_and(|v| v.object().is_none())
        {
            return Err("Resource Properties must be an object.".into());
        }
    }
    Ok(())
}

pub fn capability(resources: &Object) -> (&'static str, Vec<&String>) {
    let mut capability = "CAPABILITY_IAM";
    let mut logical = Vec::new();
    for (id, r) in resources {
        let Some(entry) = r.object() else { continue };
        let field = match entry.get("Type").map(Value::text) {
            Some("AWS::IAM::Role") => "RoleName",
            Some("AWS::IAM::InstanceProfile") => "InstanceProfileName",
            Some("AWS::IAM::ManagedPolicy") => "ManagedPolicyName",
            _ => continue,
        };
        logical.push(id);
        if entry
            .get("Properties")
            .and_then(Value::object)
            .is_some_and(|p| p.contains_key(field))
        {
            capability = "CAPABILITY_NAMED_IAM"
        }
    }
    (capability, logical)
}
