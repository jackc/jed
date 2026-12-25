//! Validate each inline span once. Compare only the positions that
//! actually reach a test, sharing the borrowed bytes between bounds.
use super::*;

enum Kind {
    Compare(CmpOp),
    Prefix(bool),
}

pub(super) struct Predicate {
    kind: Kind,
    key: String,
    width: usize,
}

// Only literal characters followed by one or more unescaped percent
// signs. The resolver has already normalized a custom ESCAPE.
fn like_prefix(pattern: &str) -> Option<String> {
    let mut chars = pattern.chars();
    let mut prefix = String::new();
    while let Some(ch) = chars.next() {
        match ch {
            '%' => return chars.all(|ch| ch == '%').then_some(prefix),
            '_' => return None,
            '\\' => prefix.push(chars.next()?),
            _ => prefix.push(ch),
        }
    }
    None
}

fn constant<'a>(expr: &'a RExpr, params: &'a [Value]) -> Option<&'a str> {
    let s = match expr {
        RExpr::ConstText(s) => s,
        RExpr::Param(i) => match params.get(*i)? {
            Value::Text(s) => s,
            _ => return None,
        },
        _ => return None,
    };
    // Bound the owned copy in the compiled predicate to a single page.
    (s.len() <= u16::MAX as usize).then_some(s)
}

impl Predicate {
    pub(super) fn bind(expr: &RExpr, params: &[Value]) -> Option<(usize, Self, i64)> {
        let (c, kind, key, width, unit) = match expr {
            RExpr::Compare {
                op,
                lhs,
                rhs,
                collation: None,
                kreg: None,
            } => {
                let (c, op_col, value) = match (&**lhs, &**rhs) {
                    (RExpr::Column(c), k) => (*c, *op, constant(k, params)?),
                    (k, RExpr::Column(c)) => (*c, flip_cmp(*op), constant(k, params)?),
                    _ => return None,
                };
                (
                    c,
                    Kind::Compare(op_col),
                    value.to_owned(),
                    value.chars().count(),
                    operator_cost(op.op_name()),
                )
            }
            RExpr::Like {
                lhs,
                rhs,
                negated,
                insensitive: false,
                kreg: None,
            } => {
                let RExpr::Column(c) = **lhs else { return None };
                let prefix = like_prefix(constant(rhs, params)?)?;
                (c, Kind::Prefix(*negated), prefix, 0, COSTS.operator_eval)
            }
            _ => return None,
        };
        Some((c, Self { kind, key, width }, unit))
    }

    fn passes(&self, s: &str) -> bool {
        let key = self.key.as_str();
        match self.kind {
            Kind::Compare(op) => match op {
                CmpOp::Eq => s == key,
                CmpOp::Ne => s != key,
                CmpOp::Lt => s < key,
                CmpOp::Le => s <= key,
                CmpOp::Gt => s > key,
                CmpOp::Ge => s >= key,
            },
            Kind::Prefix(negated) => s.starts_with(key) != negated,
        }
    }
}

#[derive(Default)]
pub(super) struct Window {
    tests: Vec<Predicate>,
    max_width: usize,
    slots: Vec<usize>,
}

#[derive(Clone, Copy)]
pub(super) struct Entry<'a> {
    s: &'a str,
    width: usize,
}

impl Window {
    pub(super) fn add(&mut self, test: Predicate, bound: &mut i64) -> usize {
        *bound += predicate::compare_charge(test.width, test.width);
        self.max_width = self.max_width.max(test.width);
        if self.slots.is_empty() {
            self.slots.resize(INTEGER_BATCH, 0);
        }
        self.tests.push(test);
        self.tests.len() - 1
    }

    pub(super) fn load<'a>(
        &mut self,
        node: &'a Node,
        col: usize,
        span: Range<usize>,
        entries: &mut Vec<Entry<'a>>,
    ) -> Option<Mask> {
        // A dirty leaf needs the ordinary disposition plan for spill
        // charges. A packed field must be inline or NULL throughout.
        let packed = node.packed.as_ref()?;
        let mut nulls = [0; 4];
        if self.tests.is_empty() {
            for (j, i) in span.enumerate() {
                if let Some(bytes) = packed.chain_span(col, i) {
                    crate::format::inline_string_payload(bytes)?;
                } else {
                    nulls[j / 64] |= 1 << (j % 64);
                }
            }
            return Some(nulls);
        }
        let codes = packed.dictionary_codes(col);
        // A repeated long value must not multiply the validation work
        // on branches skipped by OR. A dictionary has one-byte codes.
        let mut cache = [usize::MAX; 256];
        entries.reserve(span.len());
        for (j, i) in span.enumerate() {
            if let Some(codes) = codes {
                let index = cache[usize::from(codes[i])];
                if index != usize::MAX {
                    self.slots[j] = index;
                    continue;
                }
            }
            let Some(s) = node.text_at(i, col).ok()? else {
                nulls[j / 64] |= 1 << (j % 64);
                continue;
            };
            // Four bytes require at least one Unicode scalar. An ASCII
            // prefix as long as the bound also settles the charge.
            let capped_bytes = s.len().min(self.max_width);
            let width = if self.max_width <= 1 || s.len() >= self.max_width * 4 {
                self.max_width
            } else if s.as_bytes()[..capped_bytes].is_ascii() {
                capped_bytes
            } else {
                s.chars().count().min(self.max_width)
            };
            self.slots[j] = entries.len();
            if let Some(codes) = codes {
                cache[usize::from(codes[i])] = entries.len();
            }
            entries.push(Entry { s, width });
        }
        Some(nulls)
    }

    pub(super) fn evaluate(
        &self,
        i: usize,
        entries: &[Entry<'_>],
        active: Mask,
        nulls: Mask,
        cost: &mut i64,
    ) -> Truth {
        let test = &self.tests[i];
        let mut out = Truth::default();
        for j in 0..4 {
            let known = active[j] & !nulls[j];
            let mut pending = known;
            while pending != 0 {
                let bit = pending.trailing_zeros();
                let entry = entries[self.slots[64 * j + bit as usize]];
                *cost += predicate::compare_charge(entry.width, test.width);
                out.yes[j] |= u64::from(test.passes(entry.s)) << bit;
                pending &= pending - 1;
            }
            out.no[j] = known & !out.yes[j];
        }
        out
    }
}
