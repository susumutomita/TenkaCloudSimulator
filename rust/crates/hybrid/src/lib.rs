pub const COMPONENT: &str = "hybrid";

mod universe;
use std::{
    collections::BTreeSet,
    io::{self, Write},
};
use universe::{BROWSER, DEFAULT, NAMESPACES, OPERATIONS, SERVICES};

struct Rule(bool, &'static str, &'static str, &'static str);

/// Only for the two bundled policies. A forbid takes precedence, and
/// ambiguous or missing owners stop startup.
pub fn write_default(mut out: impl Write, browser: bool) -> io::Result<()> {
    let rules: Vec<_> = DEFAULT
        .iter()
        .chain(if browser { BROWSER } else { &[] })
        .collect();
    let mut write = |action: &str, resource: &str| -> io::Result<()> {
        let mut owners = ["aws", "tenka"].into_iter().filter(|owner| {
            let mut permitted = false;
            for &&Rule(allow, who, verb, target) in &rules {
                if *owner == who && action == verb && (target == "*" || target == resource) {
                    if !allow {
                        return false;
                    }
                    permitted = true;
                }
            }
            permitted
        });
        let Some(owner) = owners.next().filter(|_| owners.next().is_none()) else {
            return Err(io::Error::other(format!(
                "expected one owner for {action} {resource}"
            )));
        };
        writeln!(out, "{action:<10} {resource:<34} {owner}")
    };
    write("serve", "*")?;
    for service in SERVICES {
        write("serve", service)?;
        for op in OPERATIONS
            .iter()
            .filter(|op| op.split_once(':').is_some_and(|(name, _)| name == *service))
        {
            write("serve", op)?;
        }
    }
    write("provision", "*")?;
    for namespace in NAMESPACES {
        write("provision", &format!("{namespace}::*"))?
    }
    for action in ["provision", "expose"] {
        let names: BTreeSet<_> = rules
            .iter()
            .filter(|rule| rule.2 == action && rule.3 != "*")
            .map(|rule| rule.3)
            .collect();
        for name in names {
            write(action, name)?;
        }
    }
    Ok(())
}
