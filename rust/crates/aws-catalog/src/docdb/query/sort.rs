use super::*;

// Keep references while expanding. Adjacent paths can share a large field
// thousands of times until the index or the sort accounts for its bytes.
pub fn tuples<'a>(w: &mut Work, d: &'a Doc, paths: &[Vec<String>]) -> Result<Vec<Vec<&'a B>>> {
    let mut out = Vec::new();
    let mut state = Vec::new();
    charge(w, PUT * paths.len())?;
    for path in paths {
        w.spend(d.len());
        let name = path.first().ok_or_else(|| {
            Error(
                40352,
                "FieldPath cannot be constructed with empty string".into(),
            )
        })?;
        state.push((bson::get(d, name), Some(1)));
    }
    expand(w, paths, state, &mut out)?;
    Ok(out)
}

fn expand<'a>(
    w: &mut Work,
    paths: &[Vec<String>],
    mut state: Vec<(&'a B, Option<usize>)>,
    out: &mut Vec<Vec<&'a B>>,
) -> Result<()> {
    let mut first: Option<(&[String], &[B])> = None;
    let mut through = Vec::new();
    for (i, (path, (v, part))) in paths.iter().zip(&mut state).enumerate() {
        while let Some(at) = *part {
            match *v {
                B::Array(list) => {
                    if let Some(item) = path
                        .get(at)
                        .and_then(|p| position(p))
                        .and_then(|n| list.get(n))
                    {
                        *v = item;
                        *part = Some(at + 1);
                        continue;
                    }
                    let prefix = &path[..at];
                    if let Some((prev, _)) = first
                        && prev != prefix
                    {
                        return Err(Error(
                            171,
                            format!(
                                "cannot index parallel arrays [{:.128}] [{:.128}]",
                                prefix[at - 1],
                                prev[prev.len() - 1]
                            ),
                        ));
                    }
                    first.get_or_insert((prefix, list));
                    through.push((i, at));
                    break;
                }
                _ if at == path.len() => *part = None,
                B::Doc(d) => {
                    w.spend(d.len());
                    *v = bson::get(d, &path[at]);
                    *part = Some(at + 1);
                }
                _ => {
                    *v = &B::None;
                    *part = None;
                }
            }
        }
    }
    let Some((_, list)) = first else {
        out.push(state.into_iter().map(|(v, _)| v).collect());
        return Ok(());
    };
    let items = if list.is_empty() {
        &[B::Empty][..]
    } else {
        list
    };
    for item in items {
        charge(w, PUT * paths.len())?;
        let mut next = state.clone();
        for &(i, at) in &through {
            next[i] = if at == paths[i].len() {
                (item, None)
            } else if matches!(item, B::Doc(_)) {
                (item, Some(at))
            } else {
                (&B::None, None)
            };
        }
        expand(w, paths, next, out)?;
    }
    Ok(())
}

pub struct Sort {
    paths: Vec<Vec<String>>,
    descending: Vec<bool>,
}

impl Sort {
    pub fn new(d: &Doc) -> Result<Option<Self>> {
        if d.is_empty() {
            return Ok(None);
        }
        if d.len() > 32 {
            return Err(Error(2, "The simulator sorts by at most 32 fields.".into()));
        }
        let mut out = Self {
            paths: Vec::new(),
            descending: Vec::new(),
        };
        for (name, value) in d {
            if matches!(value, B::Doc(_)) || name.starts_with('$') {
                return Err(Error(
                    303,
                    format!("Feature not supported: sort by '{name:.128}' with an operator"),
                ));
            }
            let Some(sign @ (1 | -1)) = whole(value) else {
                return Err(Error(
                    15975,
                    "$sort key ordering must be 1 (for ascending) or -1 (for descending)".into(),
                ));
            };
            if name.is_empty() {
                return Err(Error(
                    40352,
                    "FieldPath cannot be constructed with empty string".into(),
                ));
            }
            if name.ends_with('.') {
                return Err(Error(40353, "FieldPath must not end with a '.'.".into()));
            }
            if name.starts_with('.') || name.contains("..") {
                return Err(Error(
                    15998,
                    "FieldPath field names may not be empty strings.".into(),
                ));
            }
            out.paths.push(name.split('.').map(str::to_owned).collect());
            out.descending.push(sign < 0);
        }
        Ok(Some(out))
    }

    fn compare<T: std::borrow::Borrow<B>>(&self, a: &[T], b: &[T]) -> Ordering {
        for ((x, y), desc) in a.iter().zip(b).zip(&self.descending) {
            let cmp = bson::compare(x.borrow(), y.borrow());
            if cmp.is_ne() {
                return if *desc { cmp.reverse() } else { cmp };
            }
        }
        Ordering::Equal
    }

    pub fn key(&self, w: &mut Work, d: &Doc) -> Result<Vec<B>> {
        let mut choices = tuples(w, d, &self.paths)?;
        let multiple = choices.len() > 1;
        for tuple in &mut choices {
            if multiple {
                charge(w, 1)?;
            }
            for item in tuple {
                if matches!(item, B::None) {
                    *item = &B::Null;
                }
                if multiple && !w.weigh(item) {
                    return Err(work_error());
                }
            }
        }
        let selected = choices
            .into_iter()
            .min_by(|a, b| self.compare(a, b))
            .ok_or_else(work_error)?;
        Ok(selected.into_iter().cloned().collect())
    }

    pub fn in_order<T>(&self, w: &mut Work, items: Vec<(Vec<B>, T)>) -> Result<Vec<T>> {
        let mut ranked = Vec::with_capacity(items.len());
        for (key, item) in items {
            let wrapped = B::Array(key);
            let size = 1 + bson::key(&wrapped).len();
            charge(w, size)?;
            if let B::Array(key) = wrapped {
                ranked.push((key, size, item));
            }
        }
        stable(&mut ranked, &mut |a, b| {
            charge(w, a.1.min(b.1))?;
            Ok(self.compare(&a.0, &b.0).is_lt())
        })?;
        if w.exhausted() {
            return Err(work_error());
        }
        Ok(ranked.into_iter().map(|(_, _, value)| value).collect())
    }
}

// Comparisons are metered, so the block size and merge comparisons must
// follow slices.SortStableFunc. Use insertion runs and Kim/Kutzner SymMerge.
fn stable<T>(items: &mut [T], less: &mut impl FnMut(&T, &T) -> Result<bool>) -> Result<()> {
    let mut width = 20;
    for part in items.chunks_mut(width) {
        for i in 1..part.len() {
            let mut j = i;
            while j > 0 && less(&part[j], &part[j - 1])? {
                part.swap(j, j - 1);
                j -= 1;
            }
        }
    }
    while width < items.len() {
        for part in items.chunks_mut(width * 2) {
            if part.len() > width {
                merge(part, width, less)?;
            }
        }
        width *= 2;
    }
    Ok(())
}

fn merge<T>(
    items: &mut [T],
    split: usize,
    less: &mut impl FnMut(&T, &T) -> Result<bool>,
) -> Result<()> {
    let len = items.len();
    if split == 1 || split + 1 == len {
        let left = split == 1;
        let (mut low, mut high) = if left { (1, len) } else { (0, split) };
        while low < high {
            let mid = low + (high - low) / 2;
            let before = if left {
                less(&items[mid], &items[0])?
            } else {
                !less(&items[split], &items[mid])?
            };
            if before {
                low = mid + 1;
            } else {
                high = mid;
            }
        }
        if left {
            items[..low].rotate_left(1);
        } else {
            items[low..].rotate_right(1);
        }
        return Ok(());
    }
    let mid = len / 2;
    let sum = mid + split;
    let mut low = sum.saturating_sub(len);
    let mut high = mid.min(split);
    while low < high {
        let at = low + (high - low) / 2;
        if less(&items[sum - at - 1], &items[at])? {
            high = at;
        } else {
            low = at + 1;
        }
    }
    let end = sum - low;
    if low < split && split < end {
        items[low..end].rotate_left(split - low);
    }
    if low > 0 && low < mid {
        merge(&mut items[..mid], low, less)?;
    }
    if end > mid && end < len {
        merge(&mut items[mid..], end - mid, less)?;
    }
    Ok(())
}
