//! Deterministic expression values and shared work limits. The enclosing
//! adapter supplies cancellation and deadline checks, never a request function.
use super::{Dialect, Node, Value, excerpt};
use alloc::{
    collections::BTreeMap,
    format,
    string::{String, ToString},
    vec::Vec,
};

#[derive(Debug, PartialEq)]
pub enum Data {
    Null,
    Boolean(bool),
    Integer(i64),
    Decimal(f64),
    Text(String),
    Array(Vec<Data>),
    Object(BTreeMap<String, Data>),
}
use Data::*;

impl Data {
    fn kind(&self) -> &'static str {
        match self {
            Null => "a null value",
            Boolean(_) => "a boolean",
            Integer(_) => "an integer",
            Decimal(_) => "a number",
            Text(_) => "a string",
            Array(_) => "an array",
            Object(_) => "an object",
        }
    }
    fn number(&self) -> Option<f64> {
        match self {
            Integer(n) => Some(*n as f64),
            Decimal(n) => Some(*n),
            _ => None,
        }
    }
    fn index(&self) -> Option<i64> {
        match self {
            Integer(n) => Some(*n),
            Decimal(n) if n.abs() < 9_007_199_254_740_992.0 && *n == (*n as i64) as f64 => {
                Some(*n as i64)
            }
            _ => None,
        }
    }
}

pub struct Budget<'a> {
    steps: usize,
    text: usize,
    ticks: u8,
    spent: Option<String>,
    check: &'a mut dyn FnMut() -> Result<(), String>,
}

impl<'a> Budget<'a> {
    /// Check on the first charge and every 64 charges thereafter, as in Go.
    pub fn new(
        steps: usize,
        text: usize,
        check: &'a mut dyn FnMut() -> Result<(), String>,
    ) -> Self {
        Self {
            steps,
            text,
            ticks: 0,
            spent: None,
            check,
        }
    }

    pub fn spent(&self) -> Option<&str> {
        self.spent.as_deref()
    }

    fn end(&mut self, error: String) -> String {
        self.spent = Some(error.clone());
        error
    }

    fn step(&mut self, count: usize) -> Result<(), String> {
        if let Some(error) = &self.spent {
            return Err(error.clone());
        }
        self.steps = self.steps.checked_sub(count).ok_or_else(|| {
            self.end("The expressions need more evaluation steps than the simulator allows.".into())
        })?;
        if self.ticks == 0 {
            (self.check)().map_err(|e| self.end(e))?;
        }
        self.ticks = (self.ticks + 1) % 64;
        Ok(())
    }

    fn grow(&mut self, bytes: usize) -> Result<(), String> {
        self.step(0)?;
        self.text = self.text.checked_sub(bytes).ok_or_else(|| {
            self.end("The expressions produce more text than the simulator allows.".into())
        })?;
        Ok(())
    }

    pub fn measure(&mut self, value: &Data) -> Result<(), String> {
        self.measure_at(value, 0)
    }

    fn measure_at(&mut self, value: &Data, depth: usize) -> Result<(), String> {
        self.step(1)?;
        if depth > 64 {
            return Err(
                self.end("The expressions produce a value that nests more than 64 levels.".into())
            );
        }
        match value {
            Text(s) => self.grow(s.len())?,
            Array(items) => {
                for item in items {
                    self.measure_at(item, depth + 1)?;
                }
            }
            Object(items) => {
                for (name, item) in items {
                    self.grow(name.len())?;
                    self.measure_at(item, depth + 1)?;
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn property<'b>(
        &mut self,
        object: &'b BTreeMap<String, Data>,
        key: &str,
    ) -> Result<Option<&'b str>, String> {
        if let Some((name, _)) = object.get_key_value(key) {
            return Ok(Some(name));
        }
        self.step(1 + object.len() / 8)?;
        let fold = |c: char| unicode_case_mapping::case_folded(c).map_or(c as u32, |v| v.get());
        Ok(object
            .keys()
            .find(|k| k.chars().map(fold).eq(key.chars().map(fold)))
            .map(String::as_str))
    }

    fn equal(&mut self, a: &Data, b: &Data) -> Result<bool, String> {
        self.step(1)?;
        match (a, b) {
            (Array(x), Array(y)) if x.len() == y.len() => {
                for (l, r) in x.iter().zip(y) {
                    if !self.equal(l, r)? {
                        return Ok(false);
                    }
                }
                Ok(true)
            }
            (Object(x), Object(y)) if x.len() == y.len() => {
                for (name, v) in x {
                    let Some(k) = self.property(y, name)? else {
                        return Ok(false);
                    };
                    if !self.equal(v, &y[k])? {
                        return Ok(false);
                    }
                }
                Ok(true)
            }
            (Text(x), Text(y)) if x.len() == y.len() => {
                self.step(x.len() / 256)?;
                Ok(x == y)
            }
            (Integer(x), Integer(y)) => Ok(x == y),
            (Null, Null) => Ok(true),
            (Boolean(x), Boolean(y)) => Ok(x == y),
            _ => Ok(matches!((a.number(),b.number()),(Some(x),Some(y)) if x==y)),
        }
    }

    pub fn eval(&mut self, node: &Node, dialect: Dialect) -> Result<Data, String> {
        self.step(1)?;
        let mut data = match &node.value {
            Value::Integer(n) => Integer(*n),
            Value::Decimal(n) => Decimal(*n),
            Value::Boolean(b) => Boolean(*b),
            Value::Text(s) => Text(s.clone()),
            Value::Null => Null,
            Value::Call { name, args } => self.call(name, args, dialect)?,
        };
        for access in &node.path {
            let key = self.eval(&access.key, dialect)?;
            let shown = access.key.shown();
            let item = match &mut data {
                Object(map) => {
                    let Text(name) = key else {
                        return Err(format!(
                            "An object property is read by its name, not by {}.",
                            key.kind()
                        ));
                    };
                    let name = self.property(map, &name)?.map(String::from);
                    name.and_then(|k| map.remove(&k))
                }
                Array(items) => {
                    let n = key.index().ok_or_else(|| {
                        format!(
                            "An array element is read by an integer index, not by {}.",
                            key.kind()
                        )
                    })?;
                    usize::try_from(n)
                        .ok()
                        .filter(|&i| i < items.len())
                        .map(|i| items.swap_remove(i))
                }
                Null if access.safe => None,
                _ => {
                    return Err(format!(
                        "The property '{shown}' cannot be read from {}.",
                        data.kind()
                    ));
                }
            };
            data = match item {
                Some(v) => v,
                None if access.safe => Null,
                None if matches!(data, Object(_)) => {
                    return Err(format!(
                        "The language expression property '{shown}' doesn't exist."
                    ));
                }
                None => {
                    return Err(format!(
                        "The language expression property array index '{shown}' is out of bounds."
                    ));
                }
            };
        }
        Ok(data)
    }

    fn condition(&mut self, n: &Node, dialect: Dialect) -> Result<bool, String> {
        match self.eval(n, dialect)? {
            Boolean(b) => Ok(b),
            other => Err(format!(
                "The template function expects a boolean condition, got {}.",
                other.kind()
            )),
        }
    }

    fn call(&mut self, name: &str, args: &[Node], dialect: Dialect) -> Result<Data, String> {
        let valid = match name {
            "if" => args.len() == 3,
            "and" | "or" | "coalesce" | "concat" => !args.is_empty(),
            "length" | "array" | "not" => args.len() == 1,
            "createarray" => true,
            "createobject" if dialect == Dialect::Template => true,
            "equals" | "add" | "sub" | "mul" | "div" | "mod" => args.len() == 2,
            _ => {
                return Err(format!(
                    "The template function '{}' is not valid or is not supported by the simulator.",
                    excerpt(name)
                ));
            }
        };
        if !valid {
            return Err(format!(
                "The template function '{name}' does not accept {} arguments.",
                args.len()
            ));
        }
        match name {
            "if" => {
                let chosen = if self.condition(&args[0], dialect)? {
                    1
                } else {
                    2
                };
                return self.eval(&args[chosen], dialect);
            }
            "and" | "or" => {
                let stop = name == "or";
                for arg in args {
                    if self.condition(arg, dialect)? == stop {
                        return Ok(Boolean(stop));
                    }
                }
                return Ok(Boolean(!stop));
            }
            "coalesce" => {
                for arg in args {
                    let value = self.eval(arg, dialect)?;
                    if value != Null {
                        return Ok(value);
                    }
                }
                return Ok(Null);
            }
            _ => {}
        }
        let values = args
            .iter()
            .map(|arg| self.eval(arg, dialect))
            .collect::<Result<Vec<_>, _>>()?;
        self.apply(name, values)
            .map_err(|e| format!("The template function '{name}' failed: {e}"))
    }

    fn apply(&mut self, name: &str, mut args: Vec<Data>) -> Result<Data, String> {
        match name {
            "not" => match &args[0] {
                Boolean(v) => Ok(Boolean(!v)),
                v => Err(format!("expected a boolean, got {}.", v.kind())),
            },
            "equals" => Ok(Boolean(self.equal(&args[0], &args[1])?)),
            "array" if matches!(args[0], Array(_)) => Ok(args.swap_remove(0)),
            "array" | "createarray" => Ok(Array(args)),
            "createobject" => {
                if !args.len().is_multiple_of(2) {
                    return Err("expected pairs of a name and a value.".into());
                }
                let mut map = BTreeMap::new();
                let mut items = args.into_iter();
                while let (Some(key), Some(value)) = (items.next(), items.next()) {
                    let Text(key) = key else {
                        return Err(format!("expected a string, got {}.", key.kind()));
                    };
                    map.insert(key, value);
                }
                Ok(Object(map))
            }
            "length" => Ok(Integer(match &args[0] {
                Text(s) => {
                    self.grow(s.len())?;
                    s.chars().count()
                }
                Array(v) => v.len(),
                Object(v) => v.len(),
                v => {
                    return Err(format!(
                        "expected an array, an object or a string, got {}.",
                        v.kind()
                    ));
                }
            } as i64)),
            "concat" if matches!(args[0], Array(_)) => {
                let mut all = Vec::new();
                for arg in args {
                    let Array(items) = arg else {
                        return Err(format!("expected an array, got {}.", arg.kind()));
                    };
                    self.step(items.len())?;
                    all.extend(items);
                }
                Ok(Array(all))
            }
            "concat" => {
                let mut parts = Vec::new();
                for arg in args {
                    parts.push(match arg {
                        Text(s) => s,
                        Boolean(true) => "True".into(),
                        Boolean(false) => "False".into(),
                        Integer(n) => n.to_string(),
                        Decimal(n) => decimal_text(n),
                        v => return Err(format!("expected strings or arrays, got {}.", v.kind())),
                    });
                }
                self.grow(parts.iter().map(String::len).sum())?;
                Ok(Text(parts.concat()))
            }
            _ => arithmetic(name, &args[0], &args[1]),
        }
    }
}

fn decimal_text(n: f64) -> String {
    if n == 0.0 || (1e-4..1e6).contains(&n.abs()) {
        return n.to_string();
    }
    let scientific = format!("{n:e}");
    if let Some((base, exponent)) = scientific.split_once('e')
        && let Ok(power) = exponent.parse::<i32>()
    {
        return format!("{base}e{power:+03}");
    }
    scientific
}

fn arithmetic(name: &str, l: &Data, r: &Data) -> Result<Data, String> {
    if let (Integer(a), Integer(b)) = (l, r) {
        return match name {
            "add" => a.checked_add(*b),
            "sub" => a.checked_sub(*b),
            "mul" => a.checked_mul(*b),
            "div" => a.checked_div(*b),
            "mod" if *b == -1 => Some(0),
            "mod" => a.checked_rem(*b),
            _ => None,
        }
        .map(Integer)
        .ok_or_else(|| "the result is undefined or outside the range of integers.".into());
    }
    let (Some(a), Some(b)) = (l.number(), r.number()) else {
        return Err(format!(
            "expected two numbers, got {} and {}.",
            l.kind(),
            r.kind()
        ));
    };
    let n = match name {
        "add" => a + b,
        "sub" => a - b,
        "mul" => a * b,
        "div" => a / b,
        "mod" => a % b,
        _ => unreachable!(),
    };
    if n.is_finite() {
        Ok(Decimal(n))
    } else {
        Err("the result is undefined.".into())
    }
}

#[cfg(test)]
mod tests {
    use super::super::parse;
    use super::*;

    #[test]
    fn lazy_and_checked_evaluation() {
        let mut check = || Ok(());
        let mut b = Budget::new(2000, 10000, &mut check);
        let mut run = |s, d| b.eval(&parse(s, d).unwrap(), d);
        for (input, want) in [
            (
                "concat('prefix','-',5,'it''s')",
                Text("prefix-5it's".into()),
            ),
            ("if(equals(1,1),'yes',div(1,0))", Text("yes".into())),
            (
                "createObject('Items',createArray(3,8)).items[1]",
                Integer(8),
            ),
            ("mod(-9223372036854775808,-1)", Integer(0)),
            ("length('日本語')", Integer(3)),
            ("or(equals(2,2),missing())", Boolean(true)),
        ] {
            assert_eq!(run(input, Dialect::Template), Ok(want));
        }
        assert_eq!(
            run(
                "coalesce(null?.x,createArray(1)?[2],2.5)",
                Dialect::Workflow
            ),
            Ok(Decimal(2.5))
        );
        assert_eq!(
            run("add(9223372036854775807,1)", Dialect::Template).unwrap_err(),
            "The template function 'add' failed: the result is undefined or outside the range of integers."
        );
        assert_eq!(
            run("createObject()[concat('pri','vate')]", Dialect::Template).unwrap_err(),
            "The language expression property '(computed)' doesn't exist."
        );
        assert!(run("1?.x", Dialect::Workflow).is_err());
    }

    #[test]
    fn exhaustion_is_sticky_and_cannot_be_hidden_by_safe_access() {
        let mut check = || Ok(());
        let mut b = Budget::new(3, 1, &mut check);
        let input = parse("concat('é')", Dialect::Template).unwrap();
        assert!(b.eval(&input, Dialect::Template).is_err());
        let spent = b.spent().unwrap().to_string();
        assert_eq!(b.measure(&Null), Err(spent));
        let mut b = Budget::new(2, 20, &mut check);
        let n = parse("null?[add(1,2)]", Dialect::Workflow).unwrap();
        assert!(b.eval(&n, Dialect::Workflow).is_err());
        assert!(b.spent().is_some());
        let mut count = 0;
        let mut cancel = || {
            count += 1;
            if count > 1 {
                Err("cancelled".into())
            } else {
                Ok(())
            }
        };
        let mut b = Budget::new(200, 100, &mut cancel);
        for _ in 0..64 {
            b.measure(&Null).unwrap();
        }
        assert_eq!(b.measure(&Null), Err("cancelled".into()));
    }
}
