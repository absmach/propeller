//! The reviewed subset of pkg/execution.FunctionVersion. No defaults for grants or limits.

use super::ExecutionError::{self, *};
use serde::de::{
    self, DeserializeSeed, MapAccess, SeqAccess, Visitor, value::MapAccessDeserializer,
};
use serde::{Deserialize, Deserializer, Serialize};
use std::fmt;
use wasmtime::component::{Type, Val};

pub(super) const TIMER: &str = "sleep-ms";
const MAX_PAYLOAD: usize = 16 << 20;

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Deployment {
    pub tenant: String,
    pub task_id: String,
    pub function: FunctionVersion,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct FunctionVersion {
    pub id: String,
    pub digest: String,
    pub export: String,
    pub interface_version: String,
    pub inputs: Vec<Parameter>,
    pub result: ValueType,
    pub allowed_imports: Vec<String>,
    pub pool: String,
    pub limits: Limits,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Parameter {
    pub name: String,
    #[serde(rename = "type")]
    pub ty: ValueType,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub secret: bool,
}

#[derive(Clone, Copy, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase", try_from = "String")]
pub enum ValueType {
    F64,
    Bool,
    String,
}

// Derived enum deserialization would also accept tags such as {"f64":null}.
impl TryFrom<String> for ValueType {
    type Error = &'static str;

    fn try_from(name: String) -> Result<Self, Self::Error> {
        match name.as_str() {
            "f64" => Ok(Self::F64),
            "bool" => Ok(Self::Bool),
            "string" => Ok(Self::String),
            _ => Err("unknown scalar type"),
        }
    }
}

impl ValueType {
    pub(super) fn wit(self) -> Type {
        match self {
            Self::F64 => Type::Float64,
            Self::Bool => Type::Bool,
            Self::String => Type::String,
        }
    }
}

#[derive(Clone, Copy, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Limits {
    pub deadline_ms: u64,
    pub host_call_ms: u64,
    pub memory_bytes: usize,
    pub table_elements: usize,
    pub instances: usize,
    pub input_bytes: usize,
    pub result_bytes: usize,
}

pub(super) fn identifier(s: &str) -> bool {
    valid_name(s, 128, b"_.-")
}

fn valid_name(s: &str, max: usize, extra: &[u8]) -> bool {
    s.len() <= max
        && s.as_bytes().first().is_some_and(u8::is_ascii_alphanumeric)
        && s.bytes()
            .all(|c| c.is_ascii_alphanumeric() || extra.contains(&c))
}

impl Deployment {
    pub(super) fn validate(&self) -> Result<(), ExecutionError> {
        let f = &self.function;
        let l = f.limits;
        if !identifier(&self.tenant)
            || !identifier(&self.task_id)
            || !identifier(&f.id)
            || !identifier(&f.pool)
            || !valid_name(&f.export, 256, b"_./:@-")
            || !valid_name(&f.interface_version, 256, b"_./:@-")
            || !f.digest.strip_prefix("sha256:").is_some_and(|s| {
                s.len() == 64
                    && s.bytes()
                        .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())
            })
            || f.inputs.len() > 64
            || f.inputs.iter().enumerate().any(|(i, p)| {
                !identifier(&p.name) || f.inputs[..i].iter().any(|prev| prev.name == p.name)
            })
            || !(1..=3_600_000).contains(&l.deadline_ms)
            || !(1..=l.deadline_ms).contains(&l.host_call_ms)
            || !(1..=4_u64 << 30).contains(&(l.memory_bytes as u64))
            || !(1..=1 << 20).contains(&l.table_elements)
            || !(1..=1024).contains(&l.instances)
            || !(1..=MAX_PAYLOAD).contains(&l.input_bytes)
            || !(1..=MAX_PAYLOAD).contains(&l.result_bytes)
            || (f.result == ValueType::Bool && l.result_bytes < 5)
            || (f.result == ValueType::String && l.result_bytes < 2)
        {
            return Err(InvalidProfile);
        }
        if f.inputs.iter().any(|p| p.secret)
            || f.allowed_imports.len() > 1
            || f.allowed_imports.iter().any(|name| name != TIMER)
        {
            return Err(Denied);
        }
        Ok(())
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Argument {
    name: String,
    #[serde(rename = "type")]
    ty: ValueType,
    #[serde(deserialize_with = "scalar")]
    value: Val,
}

// Require an object before delegating field, duplicate and unknown-key checks
// to serde. deserialize_struct alone also accepts positional JSON arrays.
struct ArgumentObject;

impl<'de> DeserializeSeed<'de> for ArgumentObject {
    type Value = Argument;

    fn deserialize<D: Deserializer<'de>>(self, de: D) -> Result<Argument, D::Error> {
        de.deserialize_map(self)
    }
}

impl<'de> Visitor<'de> for ArgumentObject {
    type Value = Argument;

    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("an argument object")
    }

    fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Argument, A::Error> {
        Argument::deserialize(MapAccessDeserializer::new(map))
    }
}

// Reject containers at their first token instead of allocating an arbitrary tree.
fn scalar<'de, D: Deserializer<'de>>(de: D) -> Result<Val, D::Error> {
    struct Scalar;
    impl Visitor<'_> for Scalar {
        type Value = Val;

        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("a scalar")
        }
        fn visit_bool<E>(self, b: bool) -> Result<Val, E> {
            Ok(Val::Bool(b))
        }
        fn visit_i64<E>(self, n: i64) -> Result<Val, E> {
            Ok(Val::Float64(n as f64))
        }
        fn visit_u64<E>(self, n: u64) -> Result<Val, E> {
            Ok(Val::Float64(n as f64))
        }
        fn visit_f64<E>(self, n: f64) -> Result<Val, E> {
            Ok(Val::Float64(n))
        }
        fn visit_str<E>(self, s: &str) -> Result<Val, E> {
            Ok(Val::String(s.to_owned()))
        }
    }
    de.deserialize_any(Scalar)
}

impl<'de> Visitor<'de> for &FunctionVersion {
    type Value = Vec<Val>;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("ordered arguments")
    }
    fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<Vec<Val>, A::Error> {
        let mut args = Vec::with_capacity(self.inputs.len());
        for p in &self.inputs {
            let Some(arg) = seq.next_element_seed(ArgumentObject)? else {
                return Err(de::Error::custom("missing argument"));
            };
            let valid = match (&arg.value, p.ty) {
                (Val::Bool(_), ValueType::Bool) => true,
                (Val::Float64(n), ValueType::F64) => n.is_finite(),
                (Val::String(s), ValueType::String) => !s.contains('\0'),
                _ => false,
            };
            if arg.name != p.name || arg.ty != p.ty || !valid {
                return Err(de::Error::custom("invalid argument"));
            }
            args.push(arg.value);
        }
        // serde_json requires the closing bracket immediately after visit_seq.
        Ok(args)
    }
}

impl FunctionVersion {
    pub(super) fn arguments(&self, bytes: &[u8]) -> Result<Vec<Val>, ExecutionError> {
        let mut de = serde_json::Deserializer::from_slice(bytes);
        let args = de.deserialize_seq(self).map_err(|_| InvalidInput)?;
        de.end().map_err(|_| InvalidInput)?;
        Ok(args)
    }

    pub(super) fn encode(&self, value: &Val) -> Result<Vec<u8>, ExecutionError> {
        let max = self.limits.result_bytes;
        let out = match value {
            Val::Bool(b) => serde_json::to_vec(b),
            Val::Float64(n) if n.is_finite() => serde_json::to_vec(n),
            Val::String(s) if !s.contains('\0') => {
                // Bound the destination even when every character needs JSON escaping.
                let mut out = vec![0; max.min(2 + 6 * s.len())];
                let mut writer = out.as_mut_slice();
                serde_json::to_writer(&mut writer, s).map_err(|_| ResultLimit)?;
                let remaining = writer.len();
                out.truncate(out.len() - remaining);
                return Ok(out);
            }
            _ => return Err(InvalidResult),
        }
        .map_err(|_| InvalidResult)?;
        if out.len() > max {
            return Err(ResultLimit);
        }
        Ok(out)
    }
}
