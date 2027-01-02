//! Copies of the AWS managed policies that the emulator lacks.
use super::Preparation;
use crate::{
    clock::Ctx,
    roles::read::policy_document,
    stacks::{iam_form, text_at, xml},
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use serde_json::Value;
use std::sync::PoisonError;

const PATH: &str = "/tenka/aws-managed/";

/// The AWS managed policies that Tenka knows: their ARN and document.
const BUILTIN: [(&str, &str); 3] = [
    (
        "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore",
        r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ssm:DescribeAssociation","ssm:GetDeployablePatchSnapshotForInstance","ssm:GetDocument","ssm:DescribeDocument","ssm:GetManifest","ssm:GetParameter","ssm:GetParameters","ssm:ListAssociations","ssm:ListInstanceAssociations","ssm:PutInventory","ssm:PutComplianceItems","ssm:PutConfigurePackageResult","ssm:UpdateAssociationStatus","ssm:UpdateInstanceAssociationStatus","ssm:UpdateInstanceInformation"],"Resource":"*"},{"Effect":"Allow","Action":["ssmmessages:CreateControlChannel","ssmmessages:CreateDataChannel","ssmmessages:OpenControlChannel","ssmmessages:OpenDataChannel"],"Resource":"*"},{"Effect":"Allow","Action":["ec2messages:AcknowledgeMessage","ec2messages:DeleteMessage","ec2messages:FailMessage","ec2messages:GetEndpoint","ec2messages:GetMessages","ec2messages:SendReply"],"Resource":"*"}]}"#,
    ),
    (
        "arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy",
        r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"logs:CreateLogGroup","Resource":"*"},{"Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/lambda-insights:*"}]}"#,
    ),
    (
        "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole",
        r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:PutLogEvents"],"Resource":"*"}]}"#,
    ),
];

/// Whether two policy documents say the same. IAM reads a list of one item like the
/// item.
fn same(left: &str, right: &str) -> bool {
    fn single(value: Value) -> Value {
        match value {
            Value::Array(mut items) if items.len() == 1 => single(items.remove(0)),
            Value::Array(items) => items.into_iter().map(single).collect(),
            Value::Object(members) => {
                let members = members.into_iter();
                Value::Object(members.map(|(name, value)| (name, single(value))).collect())
            }
            value => value,
        }
    }
    let read = |text| serde_json::from_str(text).map(single);
    matches!((read(left), read(right)), (Ok(left), Ok(right)) if left == right)
}

impl Preparation {
    /// Whether the emulator has a managed policy.
    fn has_policy(&self, ctx: &Ctx, region: &str, arn: &str) -> Result<bool> {
        let mut form = iam_form("GetPolicy");
        form.set("PolicyArn", arn);
        let (data, status) = self.emulator.query(ctx, region, "iam", &form)?;
        let named = || {
            xml(&data, |root| {
                text_at(root, "GetPolicyResult>Policy>Arn") == arn
            })
        };
        match status {
            404 => Ok(false),
            200 if named().unwrap_or_default() => Ok(true),
            _ => bail!("cannot look up {arn} in the AWS Emulator (HTTP {status})"),
        }
    }

    pub(super) fn supply_policy(
        &self,
        ctx: &Ctx,
        region: &str,
        arn: &str,
    ) -> Result<Option<String>> {
        if self.has_policy(ctx, region, arn)? {
            return Ok(None);
        }
        let known = BUILTIN.iter().find(|(known, _)| *known == arn);
        let (_, document) =
            known.ok_or_else(|| anyhow!("neither emulator has the AWS managed policy {arn}"))?;
        // Policy names are unique in an account whatever their path, so the copy needs a
        // name that a team would not choose.
        let name = format!("tenka.{}", arn.rsplit('/').next().unwrap_or(arn));
        let id = format!("{region} {arn}");
        let copies = || self.copies.lock().unwrap_or_else(PoisonError::into_inner);
        let present = copies().get(&id).cloned();
        if let Some(local) = present {
            // Somebody can have changed or deleted the copy. The steps below find out.
            let present = policy_document(&self.emulator, ctx, region, &local);
            if present.is_ok_and(|present| same(&present, document)) {
                return Ok(Some(local));
            }
        }
        let account = self.emulator.account(ctx, region)?;
        let local = format!("arn:aws:iam::{account}:policy{PATH}{name}");
        let mut form = iam_form("CreatePolicy");
        form.set("Path", PATH);
        form.set("PolicyName", name);
        form.set("PolicyDocument", *document);
        form.set("Description", format!("Local copy of {arn}"));
        let (data, status) = self.emulator.query(ctx, region, "iam", &form)?;
        match status {
            200 => {
                let made = xml(&data, |root| text_at(root, "CreatePolicyResult>Policy>Arn"));
                ensure!(
                    made.is_ok_and(|made| made == local),
                    "cannot copy {arn} to the AWS Emulator"
                );
            }
            409 => {
                // An earlier process made the copy. Confirm it before using its ARN.
                let present = policy_document(&self.emulator, ctx, region, &local)
                    .with_context(|| format!("cannot compare {local}"))?;
                ensure!(
                    same(&present, document),
                    "{local} exists with different permissions. Delete it and retry"
                );
            }
            _ => bail!("cannot copy {arn} to the AWS Emulator"),
        }
        copies().insert(id, local.clone());
        Ok(Some(local))
    }
}

#[test]
fn a_list_of_one_item_is_the_item() {
    let list = r#"{"Statement":[{"Action":["a:B"],"Resource":["x","y"]}]}"#;
    let plain = r#"{"Statement":{"Action":"a:B","Resource":["x","y"]}}"#;
    assert!(same(list, plain) && same(plain, list));
    assert!(!same(
        list,
        r#"{"Statement":{"Action":"a:B","Resource":["y","x"]}}"#
    ));
    assert!(!same("", ""));
    assert!(BUILTIN.iter().all(|(_, document)| same(document, document)));
}
