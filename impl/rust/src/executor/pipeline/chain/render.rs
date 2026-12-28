//! A computed text key keeps the typed projection of its cast operand.
//! Decimal integer output, with fixed affixes, is injective. Other casts
//! group the actual text, so e.g. float -0 and 0 remain separate.
use super::*;

pub(super) enum Render {
    Integer(Box<IntegerFormat>),
    Word(Word),
}

#[derive(Default)]
pub(super) struct IntegerFormat {
    prefix: String,
    suffix: String,
    // Each strict concat charges its own intermediate output length.
    fixed_growth: i64,
    copies: i64,
}

impl Render {
    pub fn bind<'a>(
        mut key: &'a RExpr,
        types: &[ColType],
        db: &Engine,
    ) -> Option<(Self, &'a RExpr, i64)> {
        let case = match key {
            RExpr::Casing {
                upper,
                arg,
                kreg: None,
            } => {
                key = arg;
                Some(*upper)
            }
            _ => None,
        };
        let mut format = IntegerFormat::default();
        let mut unit = COSTS.operator_eval * (1 + i64::from(case.is_some()));
        // Walk from outside in. A literal contributes its bytes to its
        // own concatenation and every enclosing concatenation.
        while let RExpr::ScalarFunc {
            func: ScalarFunc::TextConcat,
            args,
            volatile: false,
            kreg: None,
            ..
        } = key
        {
            let (s, inner, prefix) = match args.as_slice() {
                [RExpr::ConstText(s), inner] => (s, inner, true),
                [inner, RExpr::ConstText(s)] => (s, inner, false),
                _ => return None,
            };
            // Keep the work between batch checkpoints small. Large
            // literals stay with the ordinary guarded growth evaluator.
            if format.copies >= 8 || format.prefix.len() + format.suffix.len() + s.len() > 256 {
                return None;
            }
            if prefix {
                format.prefix.push_str(s);
            } else {
                format.suffix.insert_str(0, s);
            }
            format.copies += 1;
            format.fixed_growth += format.copies * s.len() as i64;
            unit += COSTS.operator_eval;
            key = inner;
        }
        let RExpr::Cast {
            inner,
            target,
            typmod: None,
            varchar_len: None,
            temporal: None,
            kreg: None,
            to_entry: None,
            ..
        } = key
        else {
            return None;
        };
        if !target.is_text() || rexpr_is_constant(inner) {
            return None;
        }
        if let Some(p) = WordProjection::bind(inner, types) {
            return (case.is_none() && format.copies == 0).then_some((
                Self::Word(p.ty),
                inner,
                unit,
            ));
        }
        if IntegerProjection::bind(inner, types).is_none() {
            Branch::bind(inner, types)?;
        }
        if let Some(upper) = case {
            // SQL case conversion maps code points independently. Verify
            // that the selected property table preserves the numeric part.
            let fold = |s: &str| crate::collation::fold_case(s, upper, db.session.env.property());
            if fold("-0123456789") != "-0123456789" {
                return None;
            }
            format.prefix = fold(&format.prefix);
            format.suffix = fold(&format.suffix);
        }
        Some((Self::Integer(Box::new(format)), inner, unit))
    }
}

impl IntegerFormat {
    pub fn measure(&self, n: i64, pending: &mut i64) -> i64 {
        let digits =
            i64::from(n.unsigned_abs().checked_ilog10().unwrap_or(0)) + 1 + i64::from(n < 0);
        *pending += COSTS.scalar_byte * (self.fixed_growth + self.copies * digits);
        digits + (self.prefix.len() + self.suffix.len()) as i64
    }

    pub fn render(&self, n: i64) -> String {
        if self.prefix.is_empty() && self.suffix.is_empty() {
            n.to_string()
        } else {
            format!("{}{n}{}", self.prefix, self.suffix)
        }
    }
}
