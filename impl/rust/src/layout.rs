//! Layout classes (spec/design/layout-classes.md §3): the hand-written questions the engine asks of
//! a scalar type's class. The class set and each built-in type's class are shared data
//! (spec/types/layout_classes.toml, scalars.toml → `layout_gen.rs`); nothing here lists type names.
//! Where a capability's consumer still admits fewer types than its class rule, the exception is
//! written by CLASS at that consumer, with the §3 row that would lift it. Mirrors impl/go/layout.go.

use crate::layout_gen::{
    LAYOUT_CLASSES, LayoutClass, LayoutClassInfo, RULE_CLASS, RULE_NONE, SCALAR_LAYOUTS,
    ScalarLayoutRow, WIDTH_PARAM, WIDTH_VARIABLE,
};
use crate::types::ScalarType;

/// How many scalars there are, the class carriers included (a table indexed by discriminant).
const N: usize = ScalarType::COUNT;

/// Whether two strings are equal (a `const fn`, for building the tables below at compile time).
const fn str_eq(a: &str, b: &str) -> bool {
    let (a, b) = (a.as_bytes(), b.as_bytes());
    if a.len() != b.len() {
        return false;
    }
    let mut i = 0;
    while i < a.len() {
        if a[i] != b[i] {
            return false;
        }
        i += 1;
    }
    true
}

/// The class carriers' layout rows (builtin-registration.md §3.6 item 5): each is its class's own,
/// with the class's rules and no type, family, alias or catalog token. `bytes(n)`'s answers
/// `bytes(16)`'s widths ([`crate::types::CARRIER_BYTES_WIDTH`]); a use of another width reads its
/// own.
const CARRIER_ROWS: &[ScalarLayoutRow] = &[
    ScalarLayoutRow {
        id: "bytes",
        class: LayoutClass::Bytes,
        param: crate::types::CARRIER_BYTES_WIDTH as u8,
        equality: RULE_CLASS,
        order: RULE_CLASS,
        key: RULE_CLASS,
        category: b'U',
        preferred: false,
        family: "",
        role: false,
        aliases: &[],
    },
    ScalarLayoutRow {
        id: "varbytes",
        class: LayoutClass::Varbytes,
        param: 0,
        equality: RULE_CLASS,
        order: RULE_CLASS,
        key: RULE_CLASS,
        category: b'U',
        preferred: false,
        family: "",
        role: false,
        aliases: &[],
    },
    ScalarLayoutRow {
        id: "jsonb",
        class: LayoutClass::Jsonb,
        param: 0,
        equality: RULE_CLASS,
        order: RULE_CLASS,
        key: RULE_CLASS,
        category: b'U',
        preferred: false,
        family: "",
        role: false,
        aliases: &[],
    },
    ScalarLayoutRow {
        id: "interval",
        class: LayoutClass::Interval,
        param: 0,
        equality: RULE_CLASS,
        order: RULE_CLASS,
        key: RULE_CLASS,
        category: b'T',
        preferred: false,
        family: "",
        role: false,
        aliases: &[],
    },
];

/// Each scalar's layout row, by the scalar's discriminant: a scalar member's scalars.toml row,
/// matched by canonical name, and a class carrier's [`CARRIER_ROWS`] row. A scalar member without
/// a row fails the build; a row naming no scalar member is a built-in type with no scalar member
/// (`uuid`, `bytea`), its registered entry the type (builtin-registration.md §3.6 item 5).
const fn rows_of() -> [&'static ScalarLayoutRow; N] {
    let all = ScalarType::all();
    let mut out = [&CARRIER_ROWS[0]; N];
    let mut found = [false; N];
    let mut i = 0;
    while i < all.len() {
        let name = all[i].canonical_name();
        let mut j = 0;
        while j < SCALAR_LAYOUTS.len() {
            if str_eq(SCALAR_LAYOUTS[j].id, name) {
                out[all[i] as usize] = &SCALAR_LAYOUTS[j];
                found[all[i] as usize] = true;
            }
            j += 1;
        }
        if !found[all[i] as usize] {
            panic!("a built-in scalar has no layout row in layout_gen.rs");
        }
        i += 1;
    }
    out[ScalarType::CarrierBytes as usize] = &CARRIER_ROWS[0];
    out[ScalarType::CarrierVarbytes as usize] = &CARRIER_ROWS[1];
    out[ScalarType::CarrierJsonb as usize] = &CARRIER_ROWS[2];
    out[ScalarType::CarrierInterval as usize] = &CARRIER_ROWS[3];
    out
}

/// A class width sentinel resolved against the type's class parameter: a positive constant, or 0
/// when variable (or set by the column's typmod).
const fn layout_width(w: i32, param: u8) -> u8 {
    if w > 0 {
        w as u8
    } else if w == WIDTH_PARAM {
        param
    } else {
        0
    }
}

/// Which width of a class [`widths`] resolves.
#[derive(Clone, Copy)]
enum Which {
    Body,
    Key,
}

/// One width per scalar, by discriminant, resolved once at compile time.
const fn widths(which: Which) -> [u8; N] {
    let mut out = [0u8; N];
    let mut i = 0;
    while i < N {
        let row = ROW_OF[i];
        let class = &LAYOUT_CLASSES[row.class as usize];
        out[i] = match which {
            Which::Body => layout_width(class.body_width, row.param),
            Which::Key => layout_width(class.key_width, row.param),
        };
        i += 1;
    }
    out
}

/// Each built-in scalar's layout row index, and the widths, by discriminant. Flat arrays: the value
/// codec reads these widths per value.
const ROW_OF: [&ScalarLayoutRow; N] = rows_of();
static BODY_WIDTH: [u8; N] = widths(Which::Body);
static KEY_WIDTH: [u8; N] = widths(Which::Key);

impl ScalarType {
    /// This scalar's layout row (spec/types/scalars.toml).
    pub(crate) fn layout(self) -> &'static ScalarLayoutRow {
        ROW_OF[self as usize]
    }

    /// The properties of this scalar's layout class.
    pub(crate) fn class_info(self) -> &'static LayoutClassInfo {
        &LAYOUT_CLASSES[self.layout().class as usize]
    }

    /// The stored body's constant width in bytes, 0 when the class is variable-width (a decimal's
    /// fixed slot is the column's, not the type's — `ColType::FixedDecimal`).
    pub(crate) fn class_body_width(self) -> usize {
        BODY_WIDTH[self as usize] as usize
    }

    /// The key image's constant width in bytes, 0 when variable.
    pub(crate) fn class_key_width(self) -> usize {
        KEY_WIDTH[self as usize] as usize
    }

    /// A class whose key bytes ARE the stored body at a constant width (bool, int*, bytes(n)): a
    /// key column is derivable from the key (the elided primary-key column).
    pub(crate) fn key_is_body_fixed(self) -> bool {
        self.class_info().key_is_body && self.class_key_width() > 0
    }

    /// An integer class (int16/int32/int64 — the integers, date, time and the two timestamps):
    /// the base-plus-offset regions read the body as an integer.
    pub(crate) fn class_integer(self) -> bool {
        self.class_info().integer
    }

    /// A class whose values histogram interpolation treats as points on a line (statistics.md
    /// §6.2): the integer classes and decimal.
    pub(crate) fn class_numeric(self) -> bool {
        self.class_info().numeric
    }

    /// A class whose values are byte strings (varbytes): the dictionary region and the
    /// variable-width span directory serve it.
    pub(crate) fn class_string(self) -> bool {
        self.class_info().string
    }

    /// A variable-width body (large values may overflow and compress): the RESOLVED body width is 0
    /// (a bytes(n) class's parameter sentinel resolves to n, so uuid is fixed). A decimal is
    /// variable here; its column's fixed slot, when it has one, is the caller's to check.
    pub(crate) fn class_variable(self) -> bool {
        self.class_body_width() == 0
    }

    /// A type with an equality at all (json and jsonpath have none).
    pub(crate) fn has_equality(self) -> bool {
        self.layout().equality != RULE_NONE
    }

    /// A type whose equality is its class's own: for a class with byte equality, byte identity of
    /// the stored body (the stored-bytes `=` predicate).
    pub(crate) fn uses_class_equality(self) -> bool {
        self.layout().equality == RULE_CLASS
    }

    /// Whether this scalar is of class `c`.
    pub(crate) fn is_class(self, c: LayoutClass) -> bool {
        self.layout().class == c
    }
}

/// The class a host type descriptor's class byte names, when a host may claim it
/// (layout_classes.toml `code` and `host`; host-types.md §8): a descriptor is read only after this
/// admits its byte.
pub(crate) fn host_class_of_code(code: u8) -> Option<LayoutClass> {
    HOST_CLASS_BY_CODE[code as usize]
}

/// The class a class byte names, every class answered (layout_classes.toml `code`): a preloaded
/// type's entry records its class's code even where no host may claim it (the floats',
/// layout-classes.md §13.7 7f). Whether a host may claim it is [`host_class_of_code`]'s question.
pub(crate) fn class_of_code(code: u8) -> Option<LayoutClass> {
    CLASS_BY_CODE[code as usize]
}

/// [`class_of_code`] as a table indexed by the code, built once from [`LAYOUT_CLASSES`] (asked per
/// value on hot paths through [`crate::host_type::HostLayout::class`]). The first class claiming a
/// code wins, as a search in declaration order would find.
const CLASS_BY_CODE: [Option<LayoutClass>; 256] = {
    let mut table = [None; 256];
    let mut i = 0;
    while i < LAYOUT_CLASSES.len() {
        let c = &LAYOUT_CLASSES[i];
        if table[c.code as usize].is_none() {
            table[c.code as usize] = Some(c.class);
        }
        i += 1;
    }
    table
};

/// [`host_class_of_code`] as a table indexed by the code, built once from [`LAYOUT_CLASSES`]: a host
/// value's class is asked per value on hot paths, so the lookup is a load, not a search. The first
/// class claiming a code wins, as a search in declaration order would find.
const HOST_CLASS_BY_CODE: [Option<LayoutClass>; 256] = {
    let mut table = [None; 256];
    let mut i = 0;
    while i < LAYOUT_CLASSES.len() {
        let c = &LAYOUT_CLASSES[i];
        if c.host && table[c.code as usize].is_none() {
            table[c.code as usize] = Some(c.class);
        }
        i += 1;
    }
    table
};

/// The stored body width of a host column whose descriptor names class `code` with parameter
/// `width` (host-types.md §8): a `bytes(n)` class's `n`, an integer class's, `bool`'s or (its one
/// type the preloaded interval's) `interval`'s constant width, `None` (variable) for every other
/// class. A column's width is asked per stored value (a
/// leaf's slot or span), so it is one load from a table built from [`LAYOUT_CLASSES`].
pub(crate) fn host_fixed_width(code: u8, width: u8) -> Option<usize> {
    match HOST_FIXED_WIDTH_BY_CODE[code as usize] {
        WIDTH_PARAM => Some(width as usize),
        WIDTH_VARIABLE => None,
        w => Some(w as usize),
    }
}

/// [`host_fixed_width`]'s table: per code, its class's (the [`CLASS_BY_CODE`] one)
/// [`WIDTH_PARAM`] for `bytes(n)`, its body width for an integer class, `bool` or `interval`, else
/// [`WIDTH_VARIABLE`].
const HOST_FIXED_WIDTH_BY_CODE: [i32; 256] = {
    let mut table = [WIDTH_VARIABLE; 256];
    let mut code = 0;
    while code < 256 {
        if let Some(class) = CLASS_BY_CODE[code] {
            let info = &LAYOUT_CLASSES[class as usize];
            if matches!(class, LayoutClass::Bytes) {
                table[code] = WIDTH_PARAM;
            } else if info.integer
                || matches!(
                    class,
                    LayoutClass::Bool
                        | LayoutClass::Interval
                        | LayoutClass::Float32
                        | LayoutClass::Float64
                )
            {
                table[code] = info.body_width;
            }
        }
        code += 1;
    }
    table
};

/// A class's properties.
pub(crate) fn class_info(c: LayoutClass) -> &'static LayoutClassInfo {
    &LAYOUT_CLASSES[c as usize]
}
