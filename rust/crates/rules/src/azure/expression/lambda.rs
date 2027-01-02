//! Template-only lexical bindings. The lambda body is an expression node,
//! never a caller-provided function. All invocations use the same budget.
use super::*;
use Dialect::Template;

struct Lambda<'a> {
    names: Vec<Arc<str>>,
    body: &'a Node,
}

impl<'a> Lambda<'a> {
    fn parse(node: &'a Node, low: usize, high: usize) -> Result<Self, String> {
        let invalid = || {
            format!(
                "The template function expects a lambda function with {low} to {high} variables."
            )
        };
        let Value::Call { name, args } = &node.value else {
            return Err(invalid());
        };
        if name != "lambda" || !node.path.is_empty() || !(low + 1..=high + 1).contains(&args.len())
        {
            return Err(invalid());
        }
        let (body, vars) = args.split_last().ok_or_else(invalid)?;
        let mut names = Vec::new();
        for var in vars {
            if let Value::Text(text) = &var.value
                && var.path.is_empty()
            {
                names.push(Arc::from(text.as_str()));
            } else {
                return Err(
                    "The template function 'lambda' declares its variables as strings.".into(),
                );
            }
        }
        Ok(Self { names, body })
    }

    fn apply(
        &self,
        b: &mut Budget<'_>,
        host: &mut dyn Host,
        values: &[Data],
    ) -> Result<Data, String> {
        let outer = b.bindings.len();
        b.bindings
            .extend(self.names.iter().cloned().zip(values.iter().cloned()));
        // A lambda takes the stack of two levels: its function and its body.
        let result = b.deeper(|b| b.eval_with(self.body, Template, host));
        b.bindings.truncate(outer);
        result
    }
    fn truth(
        &self,
        b: &mut Budget<'_>,
        host: &mut dyn Host,
        values: &[Data],
    ) -> Result<bool, String> {
        match self.apply(b, host, values)? {
            Boolean(v) => Ok(v),
            _ => Err(
                "The template function expects a lambda function that returns a boolean.".into(),
            ),
        }
    }
    fn key(&self, b: &mut Budget<'_>, host: &mut dyn Host, item: &Data) -> Result<String, String> {
        match self.apply(b, host, core::slice::from_ref(item))? {
            Text(s) => Ok(s.to_string()),
            _ => {
                Err("The template function expects a lambda function that returns a string.".into())
            }
        }
    }
}

impl Budget<'_> {
    pub(super) fn variable(&mut self, arg: &Node, host: &mut dyn Host) -> Result<Data, String> {
        let value = self.eval_with(arg, Template, host)?;
        let name = value.text_arg()?;
        self.bindings
            .iter()
            .rev()
            .find(|(k, _)| same_name(k, name))
            .map(|(_, v)| v.clone())
            .ok_or_else(|| format!("The lambda variable '{}' is not declared.", arg.shown()))
    }

    pub(super) fn over(
        &mut self,
        name: &str,
        args: &[Node],
        host: &mut dyn Host,
    ) -> Result<Data, String> {
        let lambda = match name {
            "reduce" => Lambda::parse(&args[2], 2, 3)?,
            "sort" => Lambda::parse(&args[1], 2, 2)?,
            "map" | "filter" => Lambda::parse(&args[1], 1, 2)?,
            _ => Lambda::parse(&args[1], 1, 1)?,
        };
        let source = self.eval_with(&args[0], Template, host)?;
        if name == "mapvalues" {
            let mut out = BTreeMap::new();
            for (key, v) in source.into_object()? {
                out.insert(key, lambda.apply(self, host, &[v])?);
            }
            return Ok(Data::object(out));
        }
        let Array(items) = source else {
            return Err(format!(
                "The template function expects an array, got {}.",
                source.kind()
            ));
        };
        match name {
            "map" | "filter" => {
                let mut out = Vec::new();
                for (i, item) in items.iter().enumerate() {
                    let values = [item.clone(), Integer(i as i64)];
                    if name == "map" {
                        out.push(lambda.apply(self, host, &values)?);
                    } else if lambda.truth(self, host, &values)? {
                        out.push(item.clone());
                    }
                }
                Ok(Data::array(out))
            }
            "reduce" => {
                let mut total = self.eval_with(&args[1], Template, host)?;
                for (i, item) in items.iter().enumerate() {
                    total = lambda.apply(self, host, &[total, item.clone(), Integer(i as i64)])?;
                }
                Ok(total)
            }
            "sort" => {
                let mut out = items.owned();
                stable(&mut out, &mut |a, b| {
                    lambda.truth(self, host, &[a.clone(), b.clone()])
                })?;
                Ok(Data::array(out))
            }
            "groupby" => {
                let mut groups: BTreeMap<String, Vec<Data>> = BTreeMap::new();
                for item in items.iter() {
                    groups
                        .entry(lambda.key(self, host, item)?)
                        .or_default()
                        .push(item.clone());
                }
                Ok(Data::object(
                    groups
                        .into_iter()
                        .map(|(k, v)| (k, Data::array(v)))
                        .collect(),
                ))
            }
            "toobject" => {
                let mut out = BTreeMap::new();
                let mut transform = None;
                for item in items.iter() {
                    let key = lambda.key(self, host, item)?;
                    // Go validates the optional value lambda only after the
                    // first key succeeds, never for an empty collection.
                    if args.len() == 3 && transform.is_none() {
                        transform = Some(Lambda::parse(&args[2], 1, 1)?);
                    }
                    let value = match &transform {
                        Some(f) => f.apply(self, host, core::slice::from_ref(item))?,
                        None => item.clone(),
                    };
                    out.insert(key, value);
                }
                Ok(Data::object(out))
            }
            _ => unreachable!(),
        }
    }
}

// Comparator calls consume steps. Use the same run size and symmetric merge
// order as Go sort.SliceStable, including tie placement and early errors.
type Less<'a> = dyn FnMut(&Data, &Data) -> Result<bool, String> + 'a;
fn stable(items: &mut [Data], less: &mut Less<'_>) -> Result<(), String> {
    let mut width = 20;
    for run in items.chunks_mut(width) {
        for i in 1..run.len() {
            let mut j = i;
            while j > 0 && less(&run[j], &run[j - 1])? {
                run.swap(j, j - 1);
                j -= 1;
            }
        }
    }
    while width < items.len() {
        for pair in items.chunks_mut(2 * width) {
            if pair.len() > width {
                merge(pair, width, less)?;
            }
        }
        width *= 2;
    }
    Ok(())
}

fn boundary(
    mut lo: usize,
    mut hi: usize,
    mut before: impl FnMut(usize) -> Result<bool, String>,
) -> Result<usize, String> {
    while lo < hi {
        let mid = lo + (hi - lo) / 2;
        if before(mid)? { lo = mid + 1 } else { hi = mid }
    }
    Ok(lo)
}

fn merge(items: &mut [Data], split: usize, less: &mut Less<'_>) -> Result<(), String> {
    let len = items.len();
    if split == 1 {
        let at = boundary(1, len, |i| less(&items[i], &items[0]))?;
        items[..at].rotate_left(1);
    } else if split + 1 == len {
        let at = boundary(0, split, |i| Ok(!less(&items[split], &items[i])?))?;
        items[at..].rotate_right(1);
    } else {
        // Kim & Kutzner's SymMerge: exchange the two central blocks, then
        // recurse only on halves that still contain two nonempty runs.
        let half = len / 2;
        let sum = half + split;
        let left = boundary(sum.saturating_sub(len), half.min(split), |i| {
            Ok(!less(&items[sum - i - 1], &items[i])?)
        })?;
        let right = sum - left;
        if left < split && split < right {
            items[left..right].rotate_left(split - left);
        }
        let (a, b) = items.split_at_mut(half);
        if left > 0 && left < half {
            merge(a, left, less)?;
        }
        if right > half && right < len {
            merge(b, right - half, less)?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::super::super::parse;
    use super::*;

    fn run(b: &mut Budget<'_>, source: &str) -> Result<Data, String> {
        b.eval(&parse(source, Template).unwrap(), Template)
    }

    #[test]
    fn lexical_scope_and_data_only_copy_indices() {
        let mut check = || Ok(());
        let copies = BTreeMap::from([("net".into(), 7), ("servers".into(), 3)]);
        let mut b = Budget::new(2000, 3000, &mut check);
        assert!(run(&mut b, "copyIndex()").is_err());
        let mut b = b.with_copies("servers", &copies);
        for (expr, want) in [
            (
                "map(range(0,3),lambda('x',copyIndex('NET',lambdaVariables('X'))))[2]",
                9,
            ),
            (
                "map(range(3,1),lambda('x',map(range(1,1),lambda('i',add(lambdaVariables('x'),lambdaVariables('i'))))))[0][0]",
                4,
            ),
            (
                "map(range(3,1),lambda('x',map(range(1,1),lambda('X',lambdaVariables('x')))))[0][0]",
                1,
            ),
            (
                "reduce(range(0,4),0,lambda('sum','x','i',add(lambdaVariables('sum'),lambdaVariables('i'))))",
                6,
            ),
            (
                "length(groupBy(createArray('ab','ac','b'),lambda('x',first(lambdaVariables('x')))).a)",
                2,
            ),
            (
                "mapValues(toObject(createArray('a','b'),lambda('x',lambdaVariables('x')),lambda('v',1)),lambda('n',add(lambdaVariables('n'),1))).b",
                2,
            ),
            (
                "length(filter(range(0,4),lambda('x','i',greater(lambdaVariables('i'),1))))",
                2,
            ),
        ] {
            assert_eq!(run(&mut b, expr), Ok(Integer(want)), "{expr}");
        }
        assert!(run(&mut b, "map(range(1,1),lambda('x',missing()))").is_err());
        assert_eq!(
            run(&mut b, "lambdaVariables('x')").unwrap_err(),
            "The lambda variable 'x' is not declared."
        );
        assert_eq!(
            run(&mut b, "lambdaVariables(concat('a','b'))").unwrap_err(),
            "The lambda variable '(computed)' is not declared."
        );
        assert!(b.bindings.is_empty() && b.literals.is_empty());
        assert_eq!(
            run(&mut b, "copyIndex(-1)").unwrap_err(),
            "The template function 'copyindex' failed: The offset of the template function 'copyIndex' must be a non-negative integer."
        );
        assert_eq!(run(&mut b, "copyIndex()"), Ok(Integer(3)));
        let wf = Dialect::Workflow;
        assert!(b.eval(&parse("copyIndex()", wf).unwrap(), wf).is_err());
    }

    #[test]
    fn stable_order_and_shared_budget() {
        let mut check = || Ok(());
        let mut b = Budget::new(20000, 100000, &mut check);
        let result = run(
            &mut b,
            "sort(range(0,45),lambda('a','b',less(mod(lambdaVariables('a'),3),mod(lambdaVariables('b'),3))))",
        );
        let expected = (0..3)
            .flat_map(|i| (i..45).step_by(3).map(Integer))
            .collect();
        assert_eq!(result, Ok(Data::array(expected)));
        assert!(run(&mut b, "sort(range(1,2),lambda('x','y',1))").is_err());
        let shared=run(&mut b,"reduce(range(0,60),'x',lambda('a','b',createArray(lambdaVariables('a'),lambdaVariables('a'))))").unwrap();
        assert!(b.measure(&shared).is_err());
        let spent = b.spent().unwrap().to_string();
        assert_eq!(run(&mut b, "1"), Err(spent));
        let mut b = Budget::new(20, 100, &mut check);
        assert!(run(&mut b, "map(range(0,10),lambda('x',lambdaVariables('x')))").is_err());
        assert!(b.spent().is_some() && b.bindings.is_empty());
    }
}
