use super::*;
use alloc::{collections::BTreeSet, format};

#[derive(Clone, Copy)]
struct Truth {
    value: bool,
    height: usize,
}

struct Evaluator<'a> {
    refs: &'a Strings,
    definitions: Option<&'a Object>,
    cache: BTreeMap<String, Truth>,
    visiting: BTreeSet<String>,
    nodes: usize,
}
impl<'a> Evaluator<'a> {
    fn new(refs: &'a Strings, definitions: Option<&'a Object>) -> Self {
        Self {
            refs,
            definitions,
            cache: BTreeMap::new(),
            visiting: BTreeSet::new(),
            nodes: 0,
        }
    }
    fn named(&mut self, name: &str, depth: usize) -> Result<Truth> {
        if depth > DEPTH {
            return Err("condition depth exceeds 32".into());
        }
        if !valid_name(name) {
            return Err("invalid condition name".into());
        }
        if let Some(saved) = self.cache.get(name) {
            // A cached alias still contributes its full height to this path.
            if depth + saved.height - 1 > DEPTH {
                return Err("condition depth exceeds 32".into());
            }
            return Ok(*saved);
        }
        if !self.visiting.insert(name.into()) {
            return Err("condition cycle".into());
        }
        let expr = self
            .definitions
            .and_then(|defs| defs.get(name))
            .ok_or("unknown condition")?;
        let result = self.eval(expr, depth)?;
        self.visiting.remove(name);
        self.cache.insert(name.into(), result);
        Ok(result)
    }
    fn operand<'b>(&'b self, raw: &'b Value) -> Result<&'b str> {
        if let Some(s) = raw.scalar_text() {
            if s.len() > STRING_BYTES {
                return Err("condition operand exceeds local byte bound".into());
            }
            return Ok(s);
        }
        let expr = raw
            .object()
            .filter(|x| x.len() == 1)
            .ok_or("condition operand must be scalar or parameter Ref")?;
        let Some(Value::String(name)) = expr.get("Ref") else {
            return Err("invalid condition Ref".into());
        };
        if name == "AWS::NoValue" {
            return Err("invalid condition Ref".into());
        }
        self.refs
            .get(name)
            .map(String::as_str)
            .ok_or_else(|| "unknown condition Ref".into())
    }
    fn eval(&mut self, raw: &Value, depth: usize) -> Result<Truth> {
        self.nodes += 1;
        if depth > DEPTH {
            return Err("condition depth exceeds 32".into());
        }
        if self.nodes > NODES {
            return Err("condition node limit exceeded".into());
        }
        let (key, raw) = raw
            .object()
            .filter(|o| o.len() == 1)
            .and_then(Object::first_key_value)
            .ok_or("condition requires one supported expression")?;
        match key.as_str() {
            "Condition" => {
                let Value::String(name) = raw else {
                    return Err("invalid condition alias".into());
                };
                if self.definitions.is_none() {
                    return Err("invalid condition alias".into());
                }
                let mut result = self.named(name, depth + 1)?;
                result.height += 1;
                Ok(result)
            }
            "Fn::Equals" => {
                let Some([left, right]) = raw.array() else {
                    return Err("Equals requires exactly two operands".into());
                };
                Ok(Truth {
                    value: self.operand(left)? == self.operand(right)?,
                    height: 1,
                })
            }
            "Fn::Not" | "Fn::And" => {
                let args = raw.array().unwrap_or_default();
                let invert = key == "Fn::Not";
                if invert && args.len() != 1 {
                    return Err("Not requires exactly one condition".into());
                }
                if !invert && !(2..=10).contains(&args.len()) {
                    return Err("And requires 2–10 conditions".into());
                }
                let mut result = Truth {
                    value: true,
                    height: 1,
                };
                for arg in args {
                    let part = self.eval(arg, depth + 1)?;
                    result.height = result.height.max(1 + part.height);
                    result.value &= part.value;
                }
                result.value ^= invert;
                Ok(result)
            }
            _ => Err("unsupported condition expression".into()),
        }
    }
}

pub fn values(definitions: &Object, references: &Strings) -> Result<Flags> {
    if definitions.len() > LIMIT {
        return Err("local condition count exceeds 100".into());
    }
    let mut evaluator = Evaluator::new(references, Some(definitions));
    for name in definitions.keys() {
        evaluator.named(name, 1)?;
    }
    Ok(evaluator
        .cache
        .into_iter()
        .map(|(k, v)| (k, v.value))
        .collect())
}

pub fn check_rules(
    rules: &Object,
    definitions: &Object,
    values: &Strings,
    enforce: bool,
) -> Result<()> {
    if rules.is_empty() {
        return Ok(());
    }
    if rules.len() > LIMIT {
        return Err("local rule count exceeds 100".into());
    }
    // An SSM lookup key is not the resolved parameter value.
    let refs = definitions
        .iter()
        .filter(|(_, d)| {
            matches!(
                d.object().and_then(|o| o.get("Type")).map(Value::text),
                Some("Number" | "String")
            )
        })
        .map(|(k, _)| (k.clone(), values.get(k).cloned().unwrap_or_default()))
        .collect();
    let mut evaluator = Evaluator::new(&refs, None);
    for (name, rule) in rules {
        let rule = rule
            .object()
            .filter(|_| valid_name(name))
            .ok_or("invalid rule declaration")?;
        if rule
            .keys()
            .any(|k| !matches!(k.as_str(), "RuleCondition" | "Assertions"))
        {
            return Err(format!("unsupported rule field in {name}"));
        }
        let enabled = match rule.get("RuleCondition") {
            Some(expr) => evaluator.eval(expr, 1)?.value,
            None => true,
        };
        let assertions = rule
            .get("Assertions")
            .and_then(Value::array)
            .filter(|a| (1..=LIMIT).contains(&a.len()))
            .ok_or_else(|| format!("rule {name} requires 1–100 assertions"))?;
        for (i, raw) in assertions.iter().enumerate() {
            let assertion = raw
                .object()
                .ok_or("condition requires one supported expression")?;
            if assertion
                .keys()
                .any(|k| !matches!(k.as_str(), "Assert" | "AssertDescription"))
            {
                return Err(format!("unsupported assertion field in rule {name}"));
            }
            if assertion
                .get("AssertDescription")
                .is_some_and(|s| !matches!(s, Value::String(_)))
            {
                return Err(format!("invalid assertion description in rule {name}"));
            }
            let ok = evaluator
                .eval(assertion.get("Assert").unwrap_or(&Value::Null), 1)?
                .value;
            if enforce && enabled && !ok {
                return Err(format!("rule {name} assertion {} failed", i + 1));
            }
        }
    }
    Ok(())
}
