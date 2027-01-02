//! The registered operations of AWS Budgets, every one on plain JSON.
use super::{Context, Fault, Identity, execute_with_targets};
use rusqlite::OptionalExtension;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, refuse},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::{Canonical, Failure},
};

pub(crate) const HOOKS: &[Attachment] = &[
    ("budgets.CreateBudget", Hook::Handle(serve)),
    ("budgets.DescribeBudget", Hook::Handle(serve)),
    ("budgets.DescribeBudgets", Hook::Handle(serve)),
    ("budgets.UpdateBudget", Hook::Handle(serve)),
    ("budgets.DeleteBudget", Hook::Handle(serve)),
    ("budgets.CreateNotification", Hook::Handle(serve)),
    ("budgets.UpdateNotification", Hook::Handle(serve)),
    ("budgets.DeleteNotification", Hook::Handle(serve)),
    (
        "budgets.DescribeNotificationsForBudget",
        Hook::Handle(serve),
    ),
    ("budgets.CreateSubscriber", Hook::Handle(serve)),
    ("budgets.UpdateSubscriber", Hook::Handle(serve)),
    ("budgets.DeleteSubscriber", Hook::Handle(serve)),
    (
        "budgets.DescribeSubscribersForNotification",
        Hook::Handle(serve),
    ),
    ("budgets.CreateBudgetAction", Hook::Handle(serve)),
    ("budgets.UpdateBudgetAction", Hook::Handle(serve)),
    ("budgets.DeleteBudgetAction", Hook::Handle(serve)),
    ("budgets.DescribeBudgetAction", Hook::Handle(serve)),
    (
        "budgets.DescribeBudgetActionsForBudget",
        Hook::Handle(serve),
    ),
    ("budgets.DescribeBudgetActionHistories", Hook::Handle(serve)),
    ("budgets.TagResource", Hook::Handle(serve)),
    ("budgets.UntagResource", Hook::Handle(serve)),
    ("budgets.ListTagsForResource", Hook::Handle(serve)),
];

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let operation = q.call.name;
    let account = q.env.account;
    attach::plainly(
        q,
        input,
        |call| {
            let name = ["Budget", "NewBudget"]
                .iter()
                .find_map(|member| call.input[member]["BudgetName"].as_str())
                .or_else(|| call.input["BudgetName"].as_str())
                .unwrap_or_default();
            let selected = call
                .tx
                .query_row(
                    "SELECT seq FROM aws_catalog_resources WHERE service='budgets' AND kind='budget' AND name=?",
                    [name],
                    |row| row.get(0),
                )
                .optional()?;
            let ctx = Context {
                account: call.account,
                now: call.now,
                selected,
            };
            execute_with_targets(
                call.tx,
                &ctx,
                call.operation,
                call.input,
                call.allow,
                &|tx, execution, role, policy| {
                    let [execution, target, policy] = call
                        .platform
                        .budget_targets(tx, execution, role, policy)
                        .map_err(|_| Fault::Invalid)?;
                    Ok(Identity {
                        execution,
                        target,
                        policy,
                    })
                },
            )
        },
        |fault| refusal(operation, input, account, &fault),
    )
}

fn refusal(operation: &str, input: &Input, account: &str, fault: &Fault) -> Option<Failure> {
    let budget = match (operation, input.get("Budget")) {
        ("CreateBudget", Some(Canonical::Object(budget))) => Some(budget),
        ("DescribeBudget", _) => Some(input),
        _ => None,
    };
    if let Some(budget) = budget
        && let Some(Canonical::String(name)) = budget.get("BudgetName")
    {
        match (operation, fault) {
            ("CreateBudget", Fault::Duplicate) => {
                return Some(refuse(
                    "DuplicateRecordException",
                    format!("The budget {name} already exists."),
                ));
            }
            ("DescribeBudget", Fault::Missing) => {
                return Some(refuse(
                    "NotFoundException",
                    format!("The budget {name} does not exist."),
                ));
            }
            ("CreateBudget", Fault::Invalid)
                if !name.is_empty()
                    && budget.contains_key("CalculatedSpend")
                    && matches!(input.get("AccountId"), Some(Canonical::String(id)) if id == account) =>
            {
                return Some(refuse(
                    "InvalidParameterException",
                    "CalculatedSpend is computed from billing data or billing views and is not supported by the simulator.",
                ));
            }
            _ => {}
        }
    }
    let subject = if operation.contains("Action") {
        "budget action"
    } else if operation.contains("Subscriber") {
        "subscriber"
    } else if operation.contains("Notification") {
        "budget notification"
    } else {
        "budget"
    };
    let (code, message) = match fault {
        Fault::Missing => (
            "NotFoundException",
            format!("The {subject} does not exist."),
        ),
        Fault::DuplicateThreshold => (
            "DuplicateRecordException",
            "The threshold already exists.".into(),
        ),
        Fault::DuplicateSubscriber => (
            "DuplicateRecordException",
            "The subscriber already exists.".into(),
        ),
        Fault::Duplicate => (
            "DuplicateRecordException",
            format!("The {subject} already exists."),
        ),
        Fault::Limit => (
            "CreationLimitExceededException",
            format!("The request passes a limit of the simulator for a {subject}."),
        ),
        Fault::InvalidToken => (
            "InvalidNextTokenException",
            "The page token does not match this budget result.".into(),
        ),
        Fault::Invalid | Fault::Unsupported | Fault::Unavailable => (
            "InvalidParameterException",
            format!(
                "A member of the {subject} is missing, invalid or not supported by the simulator."
            ),
        ),
        Fault::Denied | Fault::Storage => return None,
    };
    Some(refuse(code, message))
}

#[test]
fn budget_errors_name_the_requested_budget_and_computed_field() {
    let mut budget = Input::from([("BudgetName".into(), Canonical::String("monthly".into()))]);
    let message = |op, input: &Input, fault| {
        refusal(op, input, "000000000000", &fault)
            .unwrap()
            .fault
            .message
    };
    assert_eq!(
        message("DescribeBudget", &budget, Fault::Missing),
        "The budget monthly does not exist."
    );
    let create = |doc| {
        Input::from([
            ("Budget".into(), Canonical::Object(doc)),
            ("AccountId".into(), Canonical::String("000000000000".into())),
        ])
    };
    assert_eq!(
        message("CreateBudget", &create(budget.clone()), Fault::Duplicate),
        "The budget monthly already exists."
    );
    for (fault, expected) in [
        (Fault::DuplicateThreshold, "The threshold already exists."),
        (Fault::DuplicateSubscriber, "The subscriber already exists."),
    ] {
        let failure = refusal(
            "CreateBudget",
            &create(budget.clone()),
            "000000000000",
            &fault,
        )
        .unwrap();
        assert_eq!(failure.code.as_deref(), Some("DuplicateRecordException"));
        assert_eq!(failure.fault.message, expected);
    }
    budget.insert("CalculatedSpend".into(), Canonical::Object(Input::new()));
    assert_eq!(
        message("CreateBudget", &create(budget), Fault::Invalid),
        "CalculatedSpend is computed from billing data or billing views and is not supported by the simulator."
    );
}
