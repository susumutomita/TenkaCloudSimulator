//! Collection functions for ARM expressions. Set membership is structural:
//! object member names are case-sensitive, unlike property lookup.
use super::*;
use alloc::collections::BTreeSet;

#[derive(PartialEq, Eq, PartialOrd, Ord)]
enum Key {
    Null,
    Bool(bool),
    Number(String),
    Text(String),
    List(Vec<Key>),
    Map(BTreeMap<String, Key>),
    Later(usize),
}

impl Key {
    fn of(item: &Data) -> Self {
        match item {
            Null => Self::Null,
            Boolean(b) => Self::Bool(*b),
            Integer(n) => Self::Number(n.to_string()),
            Decimal(n) => Self::Number(n.to_string()),
            Text(s) => Self::Text(s.to_string()),
            Array(a) => Self::List(a.iter().map(Self::of).collect()),
            Deferred(n) => Self::Later(*n),
            Object(o) => Self::Map(o.iter().map(|(k, v)| (k.clone(), Self::of(v))).collect()),
        }
    }
}

impl Budget<'_> {
    fn identity(&mut self, item: &Data) -> Result<Key, String> {
        self.measure(item)?;
        // Go normalizes integral decimals at the root only (including -0).
        if let Decimal(_) = item
            && let Some(n) = item.index()
        {
            return Ok(Key::Number(n.to_string()));
        }
        Ok(Key::of(item))
    }

    fn lists(&mut self, lists: Vec<Vec<Data>>, intersect: bool) -> Result<Data, String> {
        let mut out = Vec::new();
        let mut seen = BTreeSet::new();
        for (i, list) in lists.into_iter().enumerate() {
            if !intersect || i == 0 {
                for item in list {
                    if seen.insert(self.identity(&item)?) {
                        out.push(item);
                    }
                }
            } else {
                seen.clear();
                for item in list {
                    seen.insert(self.identity(&item)?);
                }
                let mut kept = Vec::new();
                for item in out {
                    // Revisit the survivors for every list, charging each visit.
                    if seen.contains(&self.identity(&item)?) {
                        kept.push(item);
                    }
                }
                out = kept;
            }
        }
        Ok(Data::array(out))
    }

    fn overlay(
        &mut self,
        dest: &mut BTreeMap<String, Data>,
        src: BTreeMap<String, Data>,
    ) -> Result<(), String> {
        self.step(src.len())?;
        for (key, value) in src {
            match (dest.remove(&key), value) {
                (Some(Object(prior)), Object(next)) => {
                    // The original members also count when rebuilding a merged object.
                    self.step(prior.len())?;
                    let mut merged = prior.owned();
                    self.overlay(&mut merged, next.owned())?;
                    dest.insert(key, Data::object(merged));
                }
                (_, value) => {
                    dest.insert(key, value);
                }
            }
        }
        Ok(())
    }

    pub(super) fn sets(&mut self, args: Vec<Data>, intersect: bool) -> Result<Data, String> {
        let mut lists = Vec::new();
        let mut maps = Vec::new();
        for arg in args {
            match arg {
                Array(list) => lists.push(list.owned()),
                Object(map) => maps.push(map.owned()),
                v => return Err(format!("expected arrays or objects, got {}.", v.kind())),
            }
        }
        if maps.is_empty() {
            return self.lists(lists, intersect);
        }
        if !lists.is_empty() {
            return Err("arrays and objects cannot be combined.".into());
        }
        let mut out = BTreeMap::new();
        if intersect {
            let mut maps = maps.into_iter();
            let first = maps.next().unwrap();
            self.step(first.len())?;
            'key: for (key, value) in first {
                for map in maps.as_slice() {
                    self.step(1)?;
                    let Some(other) = map.get(&key) else {
                        continue 'key;
                    };
                    if !self.equal(&value, other)? {
                        continue 'key;
                    }
                }
                out.insert(key, value);
            }
        } else {
            for map in maps {
                self.overlay(&mut out, map)?;
            }
        }
        Ok(Data::object(out))
    }

    pub(super) fn members(&mut self, name: &str, arg: Data) -> Result<Data, String> {
        match name {
            "distinct" => self.lists(alloc::vec![arg.into_array()?], false),
            "shallowmerge" => {
                let mut out = BTreeMap::new();
                for item in arg.into_array()? {
                    let map = item.into_object()?;
                    self.step(map.len())?;
                    out.extend(map);
                }
                Ok(Data::object(out))
            }
            _ => {
                let map = arg.into_object()?;
                self.step(map.len())?;
                Ok(Data::array(
                    map.into_iter()
                        .map(|(k, v)| {
                            if name == "objectkeys" {
                                Text(k.into())
                            } else {
                                Data::object(BTreeMap::from([
                                    ("key".into(), Text(k.into())),
                                    ("value".into(), v),
                                ]))
                            }
                        })
                        .collect(),
                ))
            }
        }
    }
}

impl Data {
    pub(super) fn into_array(self) -> Result<Vec<Self>, String> {
        if let Array(v) = self {
            Ok(v.owned())
        } else {
            Err(format!("expected an array, got {}.", self.kind()))
        }
    }
    pub(super) fn into_object(self) -> Result<BTreeMap<String, Self>, String> {
        if let Object(v) = self {
            Ok(v.owned())
        } else {
            Err(format!("expected an object, got {}.", self.kind()))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::super::super::parse;
    use super::*;

    #[test]
    fn ordered_membership_and_object_merging() {
        let mut check = || Ok(());
        let mut budget = Budget::new(1000, 1000, &mut check);
        let run = |b: &mut Budget<'_>, src: &str| {
            b.eval(&parse(src, Dialect::Template).unwrap(), Dialect::Template)
        };
        for (src, want) in [
            (
                "union(createArray(2,1,2),createArray(3,2))",
                Data::array(alloc::vec![Integer(2), Integer(1), Integer(3)]),
            ),
            (
                "intersection(createArray(2,1,2),range(1,3),createArray(2,2))",
                Data::array(alloc::vec![Integer(2)]),
            ),
            (
                "length(distinct(createArray(1,float(1),'1',true())))",
                Integer(3),
            ),
            (
                "length(union(createObject('x',createObject('a',1)),createObject('x',createObject('b',2))).x)",
                Integer(2),
            ),
            (
                "length(shallowMerge(createArray(createObject('x',createObject('a',1)),createObject('x',createObject('b',2)))).x)",
                Integer(1),
            ),
            (
                "empty(intersection(createObject('X',1),createObject('x',1)))",
                Boolean(true),
            ),
            ("tryGet(createObject('KEY',range(0,2)),'key',1)", Integer(1)),
            (
                "join(createArray(bool('true'),int('-2'),null()),':')",
                Text("True:-2:".into()),
            ),
        ] {
            assert_eq!(run(&mut budget, src), Ok(want), "{src}");
        }
        assert!(run(&mut budget, "union(createArray(),createObject())").is_err());
        let mut limited = Budget::new(100, 1, &mut check);
        assert!(run(&mut limited, "distinct(createArray('a','a'))").is_err());
        assert!(limited.spent().is_some());
    }
}
