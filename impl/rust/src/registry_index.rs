//! The host registry's name indexes (spec/design/builtin-registration.md §7 step 6c item 2): a
//! registry's functions and aggregates by name and its operators by symbol, so every lookup a
//! call's resolution makes is a map probe rather than a scan of every registration. Kept current as
//! each registration is added (a builder's registry is the environment's, frozen when built), and
//! rebuilt wherever a list is replaced whole (a database's view with its definitions,
//! executor/funcdef.rs and executor/opdef.rs). Mirrors impl/go/registry_index.go.

use std::collections::HashMap;
use std::hash::{BuildHasherDefault, DefaultHasher};

/// One name index: the ids of each name's registrations (indexes into the registry's own list),
/// each in registration order. Only probed, never iterated, so the map's order leaks nowhere. Its
/// hasher is unkeyed, so an empty index (every registry with no host registrations) costs no
/// per-process random state to build; the names are the host's own registrations.
#[derive(Clone, Default)]
pub(crate) struct NameIndex(HashMap<String, Vec<usize>, BuildHasherDefault<DefaultHasher>>);

impl NameIndex {
    /// The index of `keys`, each one's position its id.
    pub(crate) fn of<'a>(keys: impl Iterator<Item = &'a str>) -> NameIndex {
        let mut ix = NameIndex::default();
        for (id, k) in keys.enumerate() {
            ix.add(k, id);
        }
        ix
    }

    /// Record registration `id` (the list's newest) under `key`.
    pub(crate) fn add(&mut self, key: &str, id: usize) {
        match self.0.get_mut(key) {
            Some(ids) => ids.push(id),
            None => {
                self.0.insert(key.to_string(), vec![id]);
            }
        }
    }

    /// The ids of `key`'s registrations, in registration order; empty for none. An empty index
    /// (a registry with no host registration of the kind) answers without hashing.
    #[inline]
    pub(crate) fn get(&self, key: &str) -> &[usize] {
        if self.0.is_empty() {
            return &[];
        }
        self.0.get(key).map_or(&[], Vec::as_slice)
    }
}

#[cfg(test)]
mod tests {
    use crate::extension::ExtensionRegistry;
    use crate::{
        EnvironmentBuilder, HostAggregate, HostFunction, HostOperator, MemoryOptions, Volatility,
    };

    /// A registry's name indexes hold exactly the functions and aggregates of each name and the
    /// operators of each symbol, in registration order, on the environment's registry and on a
    /// database's view with its definitions.
    #[test]
    fn registry_name_indexes() {
        let kernel =
            |_: &mut crate::HostContext<'_>, args: &[crate::value::Value]| Ok(args[0].clone());
        let step = |_: &mut crate::HostContext<'_>,
                    state: &crate::value::Value,
                    _: &[crate::value::Value]| Ok(state.clone());
        let mut b = EnvironmentBuilder::default();
        for (name, args, result) in [
            ("ix_f", vec!["i64"], "i64"),
            ("ix_g", vec!["text"], "text"),
            ("ix_f", vec!["text"], "text"),
            ("ix_f", vec!["i64", "i64"], "i64"),
        ] {
            b = b
                .register_function(
                    HostFunction::new(name, args, result, Box::new(kernel))
                        .volatility(Volatility::Immutable),
                )
                .unwrap();
        }
        b = b
            .register_operator(HostOperator::new("<#>", "ix_f", "i64", "i64"))
            .unwrap();
        b = b
            .register_aggregate(HostAggregate::new(
                "ix_agg",
                vec!["i64"],
                "i64",
                "i64",
                Box::new(step),
            ))
            .unwrap();
        let env = b.build();
        let check = |r: &ExtensionRegistry| {
            for name in ["ix_f", "ix_g", "ix_none", "ix_agg"] {
                let fns: Vec<usize> = (0..r.functions.len())
                    .filter(|&i| r.functions[i].name == name)
                    .collect();
                let aggs: Vec<usize> = (0..r.aggregates.len())
                    .filter(|&i| r.aggregates[i].name == name)
                    .collect();
                assert_eq!(r.functions_named(name), fns.as_slice(), "{name}");
                assert_eq!(r.aggregates_named(name), aggs.as_slice(), "{name}");
            }
            let ops: Vec<usize> = (0..r.hosts.operators.len())
                .filter(|&i| r.hosts.operators[i].symbol == "<#>")
                .collect();
            assert!(!ops.is_empty());
            assert_eq!(r.hosts.operators_spelled("<#>"), ops.as_slice());
        };
        check(env.functions());
        assert_eq!(env.functions().functions_named("ix_f").len(), 3);
        // A database's view with its own function, operator and aggregate definitions.
        let db = crate::Database::create_memory(MemoryOptions {
            environment: env,
            ..Default::default()
        })
        .unwrap();
        let mut s = db.session(crate::SessionOptions::default()).unwrap();
        for sql in [
            "CREATE FUNCTION ix_f(i32) RETURNS i32 LANGUAGE internal AS 'int32_abs'",
            "CREATE FUNCTION ix_h(i32, i32) RETURNS i32 LANGUAGE internal AS 'int32_add'",
            "CREATE OPERATOR <#> (LEFTARG = i32, RIGHTARG = i32, FUNCTION = ix_h)",
            "CREATE AGGREGATE ix_agg(i32) (SFUNC = ix_h, STYPE = i32)",
        ] {
            s.query_outcome(sql, &[])
                .unwrap_or_else(|e| panic!("{sql}: {}", e.message()));
        }
        let r = s.test_engine().host_registry();
        check(r);
        assert_eq!(r.functions_named("ix_f").len(), 4);
        assert_eq!(r.aggregates_named("ix_agg").len(), 2);
        assert_eq!(r.hosts.operators_spelled("<#>").len(), 2);
    }
}
