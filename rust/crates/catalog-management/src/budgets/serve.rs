//! The registered operations of AWS Budgets, every one on plain JSON.
use super::{Context, Fault, Identity, execute_with_targets};
use rusqlite::OptionalExtension;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, refuse},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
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
        |fault| refusal(operation, &fault),
    )
}

fn refusal(operation: &str, fault: &Fault) -> Option<Failure> {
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
