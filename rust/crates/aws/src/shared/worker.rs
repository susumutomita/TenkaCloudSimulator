//! The AWS operations that the isolated worker of a running build can call, and
//! who answers them. The worker only transports the requests. Those of S3 and
//! DynamoDB need the AWS Emulator, so the start refuses them without one.
use super::{Principal, members};
use crate::ssm;
use http::{HeaderValue, Request};
use rusqlite::Connection;
use tenka_sim_core::{Host, policy::Policy};

/// Who answers an operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Owner {
    /// The parameters of this crate.
    Parameters,
    /// The builds of the catalog, with the members that a build may state. It
    /// selects a project and sets plain variables. It never changes the buildspec,
    /// the source, the role or the runtime of a project.
    Builds(&'static [&'static str]),
    /// The AWS Emulator, for single items of DynamoDB and whole objects of S3.
    Emulator,
}

/// One operation with its IAM action.
#[derive(Clone, Copy, Debug)]
pub struct Operation {
    pub action: &'static str,
    owner: Owner,
}

/// A call of a build, as the worker transported it.
pub struct Call<'a> {
    pub target: &'a str,
    pub region: &'a str,
    pub payload: &'a [u8],
}

impl Operation {
    pub fn of(target: &str) -> Option<Self> {
        let (action, owner) = match target {
            "AmazonSSM.GetParameter" => ("ssm:GetParameter", Owner::Parameters),
            "CodeBuild_20161006.StartBuild" => (
                "codebuild:StartBuild",
                Owner::Builds(&["projectName", "environmentVariablesOverride"]),
            ),
            "CodeBuild_20161006.BatchGetBuilds" => {
                ("codebuild:BatchGetBuilds", Owner::Builds(&["ids"]))
            }
            "DynamoDB_20120810.GetItem" => ("dynamodb:GetItem", Owner::Emulator),
            "DynamoDB_20120810.PutItem" => ("dynamodb:PutItem", Owner::Emulator),
            // HeadObject has the permission of GetObject.
            "S3.GetObject" | "S3.HeadObject" => ("s3:GetObject", Owner::Emulator),
            "S3.PutObject" => ("s3:PutObject", Owner::Emulator),
            _ => return None,
        };
        Some(Self { action, owner })
    }

    /// Whether the AWS Emulator has to own the service of an action.
    pub fn external_action(action: &str) -> bool {
        matches!(action.split_once(':'), Some(("dynamodb" | "s3", _)))
    }

    /// The signing name of the service.
    pub fn service(&self) -> &'static str {
        self.action.split_once(':').map_or("", |(name, _)| name)
    }

    /// Whether this crate answers for the role without another service.
    pub fn direct(&self) -> bool {
        self.owner == Owner::Parameters
    }

    /// Whether the AWS Emulator answers, which checks what the call states.
    pub fn external(&self) -> bool {
        self.owner == Owner::Emulator
    }

    /// Whether a build may state what the call states.
    pub fn admits(&self, payload: &[u8]) -> bool {
        match self.owner {
            Owner::Parameters | Owner::Emulator => true,
            Owner::Builds(names) => members(payload, names),
        }
    }
}

impl Call<'_> {
    /// The request as an AWS client sends it.
    pub fn request(&self) -> Option<Request<Vec<u8>>> {
        Request::post("http://simulator.invalid/")
            .header("content-type", "application/x-amz-json-1.1")
            .header("x-amz-target", self.target)
            .header("x-simulator-region", self.region)
            .body(self.payload.to_vec())
            .ok()
    }

    /// Answers a direct operation for a role. `policy` is the one of a role that this
    /// simulator does not have.
    pub fn answer(
        &self,
        db: &mut Connection,
        host: &dyn Host,
        key: Option<&[u8; 32]>,
        role: &str,
        policy: Option<&Policy>,
    ) -> Option<(u16, Vec<u8>)> {
        let mut request = self.request()?;
        let principal = match policy {
            None => Principal::Local(role),
            Some(policy) => {
                let name = HeaderValue::from_str(role).ok()?;
                request.headers_mut().insert("x-simulator-principal", name);
                Principal::Role {
                    policy,
                    user_id: "",
                    scope: None,
                }
            }
        };
        let reply = ssm::handle(db, host, key, principal, &request);
        Some((reply.status().as_u16(), reply.into_body()))
    }
}

#[test]
fn an_operation_has_one_owner_and_bounded_members() {
    let start = Operation::of("CodeBuild_20161006.StartBuild").unwrap();
    assert_eq!((start.service(), start.direct()), ("codebuild", false));
    assert!(start.admits(br#"{"projectName":"a"}"#));
    assert!(!start.admits(br#"{"projectName":"a","buildspecOverride":"b"}"#));
    assert!(Operation::of("AmazonSSM.GetParameter").unwrap().direct());
    for target in ["S3.GetObject", "S3.HeadObject", "DynamoDB_20120810.PutItem"] {
        let operation = Operation::of(target).unwrap();
        assert!(operation.external() && !operation.direct());
        assert!(Operation::external_action(operation.action), "{target}");
    }
    assert!(!start.external() && !Operation::external_action(start.action));
    for target in ["AmazonSSM.PutParameter", "ssm:GetParameter", ""] {
        assert!(Operation::of(target).is_none(), "{target}");
    }
}
