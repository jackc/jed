//! The SQL functions, ported from PostgreSQL's `network.c`. Every function is strict (jed never
//! passes a NULL to a host kernel), immutable and cross-core.

use super::addr::{Addr, FAMILY_V4, bitncmp, bitncommon, cidr_ntop, decode, mask_bytes, net_ntop};
use crate::{EngineError, HostKernel, HostTypeHandle, Result, SqlState, Value};

pub(super) struct Function {
    pub(super) name: &'static str,
    pub(super) args: Vec<&'static str>,
    pub(super) result: &'static str,
    pub(super) kernel: HostKernel,
}

/// The handles the kernels build their results from (spec/design/host-types.md §3 "Building a
/// value").
#[derive(Clone)]
pub(super) struct Types {
    pub(super) inet: HostTypeHandle,
    pub(super) cidr: HostTypeHandle,
}

pub(super) fn functions(types: &Types) -> Vec<Function> {
    let mut fs = Vec::new();
    let mut add =
        |name: &'static str, args: Vec<&'static str>, result: &'static str, k: HostKernel| {
            fs.push(Function {
                name,
                args,
                result,
                kernel: k,
            });
        };
    for t in ["inet", "cidr"] {
        let cidr = t == "cidr";
        add(
            "abbrev",
            vec![t],
            "text",
            Box::new(move |_ctx, args| {
                let a = arg(&args[0]);
                Ok(Value::Text(if cidr {
                    cidr_ntop(a.family, a.bytes(), a.bits)
                } else {
                    net_ntop(a.family, a.bytes(), a.bits)
                }))
            }),
        );
        // text: network_show — the whole address, always with /bits.
        add(
            "text",
            vec![t],
            "text",
            Box::new(|_ctx, args| {
                let a = arg(&args[0]);
                let s = net_ntop(a.family, a.bytes(), a.maxbits());
                Ok(Value::Text(format!("{s}/{}", a.bits)))
            }),
        );
        let ty = types.clone();
        add(
            "set_masklen",
            vec![t, "i32"],
            t,
            Box::new(move |_ctx, args| {
                let mut a = arg(&args[0]);
                let mut bits = int_arg(&args[1]);
                if bits == -1 {
                    bits = a.maxbits() as i64;
                }
                if bits < 0 || bits > a.maxbits() as i64 {
                    return Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        format!("invalid mask length: {bits}"),
                    ));
                }
                let bits = bits as i32;
                if cidr {
                    return Ok(host_value(&ty.cidr, &set_masklen(&a, bits)));
                }
                a.bits = bits;
                Ok(host_value(&ty.inet, &a))
            }),
        );
    }
    let ty = types.clone();
    add(
        "broadcast",
        vec!["inet"],
        "inet",
        Box::new(move |_ctx, args| {
            let mut a = arg(&args[0]);
            let mut bits = a.bits;
            for k in 0..a.size() {
                let mask: u8 = if bits >= 8 {
                    bits -= 8;
                    0
                } else if bits == 0 {
                    0xff
                } else {
                    let m = 0xffu8 >> bits as u32;
                    bits = 0;
                    m
                };
                a.ip[k] |= mask;
            }
            Ok(host_value(&ty.inet, &a))
        }),
    );
    add(
        "family",
        vec!["inet"],
        "i32",
        Box::new(|_ctx, args| {
            Ok(Value::Int(if arg(&args[0]).family == FAMILY_V4 {
                4
            } else {
                6
            }))
        }),
    );
    // host: the whole address, never a mask.
    add(
        "host",
        vec!["inet"],
        "text",
        Box::new(|_ctx, args| {
            let a = arg(&args[0]);
            Ok(Value::Text(net_ntop(a.family, a.bytes(), a.maxbits())))
        }),
    );
    let ty = types.clone();
    add(
        "hostmask",
        vec!["inet"],
        "inet",
        Box::new(move |_ctx, args| {
            let a = arg(&args[0]);
            let mut d = Addr {
                family: a.family,
                ..Addr::default()
            };
            let mut bits = a.maxbits() - a.bits;
            let mut k = a.size() as i32 - 1;
            while bits > 0 {
                if bits >= 8 {
                    d.ip[k as usize] = 0xff;
                    bits -= 8;
                } else {
                    d.ip[k as usize] = 0xffu8 >> (8 - bits) as u32;
                    bits = 0;
                }
                k -= 1;
            }
            d.bits = a.maxbits();
            Ok(host_value(&ty.inet, &d))
        }),
    );
    let ty = types.clone();
    add(
        "netmask",
        vec!["inet"],
        "inet",
        Box::new(move |_ctx, args| {
            let a = arg(&args[0]);
            let mut d = Addr {
                family: a.family,
                ..Addr::default()
            };
            let mut bits = a.bits;
            let mut k = 0usize;
            while bits > 0 {
                if bits >= 8 {
                    d.ip[k] = 0xff;
                    bits -= 8;
                } else {
                    d.ip[k] = (0xffu32 << (8 - bits)) as u8;
                    bits = 0;
                }
                k += 1;
            }
            d.bits = a.maxbits();
            Ok(host_value(&ty.inet, &d))
        }),
    );
    add(
        "masklen",
        vec!["inet"],
        "i32",
        Box::new(|_ctx, args| Ok(Value::Int(arg(&args[0]).bits as i64))),
    );
    let ty = types.clone();
    add(
        "network",
        vec!["inet"],
        "cidr",
        Box::new(move |_ctx, args| {
            let a = arg(&args[0]);
            Ok(host_value(&ty.cidr, &set_masklen(&a, a.bits)))
        }),
    );
    let ty = types.clone();
    add(
        "inet_merge",
        vec!["inet", "inet"],
        "cidr",
        Box::new(move |_ctx, args| {
            let (a, b) = (arg(&args[0]), arg(&args[1]));
            if a.family != b.family {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "cannot merge addresses from different families",
                ));
            }
            let n = a.bits.min(b.bits);
            Ok(host_value(
                &ty.cidr,
                &set_masklen(&a, bitncommon(a.bytes(), b.bytes(), n)),
            ))
        }),
    );
    add(
        "inet_same_family",
        vec!["inet", "inet"],
        "bool",
        Box::new(|_ctx, args| Ok(Value::Bool(arg(&args[0]).family == arg(&args[1]).family))),
    );
    // The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels (PostgreSQL's binary
    // coercion), since a cidr's body is already a valid inet body.
    let ty = types.clone();
    add(
        "cidr",
        vec!["inet"],
        "cidr",
        Box::new(move |_ctx, args| {
            let a = arg(&args[0]);
            Ok(host_value(&ty.cidr, &set_masklen(&a, a.bits)))
        }),
    );
    let ty = types.clone();
    add(
        "inet",
        vec!["cidr"],
        "inet",
        Box::new(move |_ctx, args| Ok(ty.inet.value(args[0].host_body().unwrap_or_default()))),
    );
    // The operator functions, over every inet/cidr operand pair so a cidr column is indexable
    // without a cast.
    for l in ["inet", "cidr"] {
        for r in ["inet", "cidr"] {
            add(
                "network_sub",
                vec![l, r],
                "bool",
                bool_op(|a, b| a.bits > b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0),
            );
            add(
                "network_subeq",
                vec![l, r],
                "bool",
                bool_op(|a, b| a.bits >= b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0),
            );
            add(
                "network_sup",
                vec![l, r],
                "bool",
                bool_op(|a, b| a.bits < b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0),
            );
            add(
                "network_supeq",
                vec![l, r],
                "bool",
                bool_op(|a, b| a.bits <= b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0),
            );
            add(
                "network_overlap",
                vec![l, r],
                "bool",
                bool_op(|a, b| bitncmp(a.bytes(), b.bytes(), a.bits.min(b.bits)) == 0),
            );
        }
    }
    let ty = types.clone();
    add(
        "inetpl",
        vec!["inet", "i64"],
        "inet",
        Box::new(move |_ctx, args| inetpl(&ty.inet, &arg(&args[0]), int_arg(&args[1]))),
    );
    let ty = types.clone();
    add(
        "int8pl_inet",
        vec!["i64", "inet"],
        "inet",
        Box::new(move |_ctx, args| inetpl(&ty.inet, &arg(&args[1]), int_arg(&args[0]))),
    );
    let ty = types.clone();
    add(
        "inetmi_int8",
        vec!["inet", "i64"],
        "inet",
        // PostgreSQL negates in two's complement: -minimum is minimum.
        Box::new(move |_ctx, args| {
            inetpl(&ty.inet, &arg(&args[0]), int_arg(&args[1]).wrapping_neg())
        }),
    );
    add(
        "inetmi",
        vec!["inet", "inet"],
        "i64",
        Box::new(|_ctx, args| inetmi(&arg(&args[0]), &arg(&args[1]))),
    );
    fs
}

/// Decode a host argument (always a well-formed inet or cidr body).
fn arg(v: &Value) -> Addr {
    v.host_body().and_then(decode).unwrap_or_default()
}

/// Read an integer argument.
fn int_arg(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

/// `a` as a value of type `t`, built from the type's handle (spec/design/host-types.md §3
/// "Building a value"): no type name is resolved per value.
fn host_value(t: &HostTypeHandle, a: &Addr) -> Value {
    t.value(a.body())
}

/// Wrap a family-checked binary predicate: different families are never related.
fn bool_op(f: fn(&Addr, &Addr) -> bool) -> HostKernel {
    Box::new(move |_ctx, args| {
        let (a, b) = (arg(&args[0]), arg(&args[1]));
        if a.family != b.family {
            return Ok(Value::Bool(false));
        }
        Ok(Value::Bool(f(&a, &b)))
    })
}

/// `cidr_set_masklen_internal`: the address masked to `bits`.
fn set_masklen(a: &Addr, bits: i32) -> Addr {
    let mut d = Addr {
        family: a.family,
        bits,
        ..Addr::default()
    };
    let m = mask_bytes(a.bytes(), bits);
    d.ip[..m.len()].copy_from_slice(&m);
    d
}

fn out_of_range() -> EngineError {
    EngineError::new(SqlState::NumericValueOutOfRange, "result is out of range")
}

/// `internal_inetpl`: the address plus `addend`, keeping the mask length.
fn inetpl(inet: &HostTypeHandle, a: &Addr, mut addend: i64) -> Result<Value> {
    let mut d = *a;
    let mut carry: i64 = 0;
    for k in (0..a.size()).rev() {
        carry = a.ip[k] as i64 + (addend & 0xff) + carry;
        d.ip[k] = carry as u8;
        carry >>= 8;
        addend &= !0xff;
        addend /= 0x100;
    }
    if !((addend == 0 && carry == 0) || (addend == -1 && carry == 1)) {
        return Err(out_of_range());
    }
    Ok(host_value(inet, &d))
}

/// `network.c`'s `inetmi`: the difference of two addresses as an i64.
fn inetmi(a: &Addr, b: &Addr) -> Result<Value> {
    if a.family != b.family {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            "cannot subtract inet values of different sizes",
        ));
    }
    let mut res: i64 = 0;
    let mut carry: i64 = 1;
    let mut byte_n: u32 = 0;
    for k in (0..a.size()).rev() {
        carry = a.ip[k] as i64 + (!(b.ip[k] as i64) & 0xff) + carry;
        let lobyte = carry & 0xff;
        if byte_n < 8 {
            res |= lobyte << (byte_n * 8);
        } else if (res < 0 && lobyte != 0xff) || (res >= 0 && lobyte != 0) {
            return Err(out_of_range());
        }
        carry >>= 8;
        byte_n += 1;
    }
    if carry == 0 && byte_n < 8 {
        res |= -1i64 << (byte_n * 8);
    }
    Ok(Value::Int(res))
}
