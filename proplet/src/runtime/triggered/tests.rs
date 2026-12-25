use super::*;
use crate::runtime::Runtime;
use crate::runtime::wasmtime_runtime::WasmtimeRuntime;
use futures_util::poll;
use profile::ValueType;
use ring::digest::{SHA256, digest};
use serde_json::{Value, json};

const BUDGET: Duration = Duration::from_secs(2);
const EVALUATE: &str = include_str!("../../../../tools/ci/evaluate/evaluate.wat");
const ARGS: &[u8] =
    br#"[{"name":"reading","type":"f64","value":97},{"name":"limit","type":"f64","value":90}]"#;

fn full_runtime() -> WasmtimeRuntime {
    // Match main() when running these tests alone.
    let _ = rustls::crypto::ring::default_provider().install_default();
    WasmtimeRuntime::new_with_options(true, true, true, vec!["/tmp".into()], 8222, None, false)
        .unwrap()
}

fn deployment(source: &str) -> (Deployment, Vec<u8>) {
    let bytes = wat::parse_str(source).unwrap();
    let example: Value =
        serde_json::from_str(include_str!("../../../../pkg/execution/example.json")).unwrap();
    let mut d: Deployment = serde_json::from_value(json!({
        "tenant": example["trigger"]["tenant"], "taskId": example["taskId"], "function": example["function"]
    })).unwrap();
    d.function.digest = format!("sha256:{}", hex::encode(digest(&SHA256, &bytes)));
    (d, bytes)
}

fn simple(module: &str, body: &str) -> (Deployment, Vec<u8>) {
    let (mut d, bytes) = deployment(&format!(
        r#"(component
        (core module $m {module}
            (func (export "run") (result i32) {body} i32.const 1))
        (core instance $i (instantiate $m))
        (func (export "evaluate") (result bool) (canon lift (core func $i "run"))))"#
    ));
    d.function.inputs.clear();
    (d, bytes)
}

fn looping() -> (Deployment, Vec<u8>) {
    deployment(
        r#"(component
        (core module $m
            (global $used (mut i32) (i32.const 0))
            (func (export "run") (param f64 f64) (result i32)
                (if (f64.lt (local.get 0) (local.get 1)) (then (loop $l (br $l))))
                (if (global.get $used) (then unreachable))
                (global.set $used (i32.const 1))
                i32.const 1))
        (core instance $i (instantiate $m))
        (func (export "evaluate") (param "reading" f64) (param "limit" f64) (result bool)
            (canon lift (core func $i "run"))))"#,
    )
}

fn spin() -> Vec<u8> {
    br#"[{"name":"reading","type":"f64","value":0},{"name":"limit","type":"f64","value":90}]"#
        .to_vec()
}

#[tokio::test]
async fn checked_reference_export_and_exact_cache_identity() {
    let runtime = full_runtime();
    let rt = runtime.triggered().unwrap();
    let (d, bytes) = deployment(EVALUATE);
    assert_eq!(rt.ready(&d), Err(MissingCode));
    assert_eq!(rt.load(&d, vec![1]).await, Err(DigestMismatch));
    for change in [
        |f: &mut FunctionVersion| f.export = "other".into(),
        |f: &mut FunctionVersion| f.inputs.reverse(),
        |f: &mut FunctionVersion| f.inputs[0].ty = ValueType::Bool,
        |f: &mut FunctionVersion| f.result = ValueType::F64,
    ] {
        let mut wrong = d.clone();
        change(&mut wrong.function);
        assert_eq!(rt.load(&wrong, bytes.clone()).await, Err(SignatureMismatch));
    }
    assert_eq!(rt.ready(&d), Err(MissingCode));
    rt.load(&d, bytes.clone()).await.unwrap();
    assert_eq!(rt.load(&d, vec![0]).await, Err(DigestMismatch));
    assert_eq!(
        rt.invoke(&d, "expired", Duration::ZERO, ARGS.to_vec())
            .await,
        Err(Deadline)
    );
    assert_eq!(
        rt.invoke(&d, "one", BUDGET, ARGS.to_vec()).await.unwrap(),
        b"true"
    );
    assert_eq!(
        rt.invoke(&d, "two", BUDGET, spin()).await.unwrap(),
        b"false"
    );
    let image = rt.lookup(&d).unwrap().pre.component().image_range();
    rt.load(&d, bytes.clone()).await.unwrap();
    assert_eq!(rt.lookup(&d).unwrap().pre.component().image_range(), image);
    let mut changed = d.clone();
    changed.function.limits.deadline_ms += 1;
    assert_eq!(
        rt.invoke(&changed, "three", BUDGET, ARGS.to_vec()).await,
        Err(DeploymentMismatch)
    );
    assert!(!rt.unload(&changed));
    changed.function.limits.host_call_ms = 0;
    assert_eq!(
        rt.invoke(&changed, "three", BUDGET, ARGS.to_vec()).await,
        Err(InvalidProfile)
    );
    let mut foreign = d.clone();
    foreign.tenant = "warehouse-b".into();
    assert_eq!(rt.ready(&foreign), Err(MissingCode));
    assert!(rt.unload(&d));
    assert_eq!(
        rt.invoke(&d, "lost", BUDGET, ARGS.to_vec()).await,
        Err(MissingCode)
    );
    rt.load(&d, bytes).await.unwrap();
    assert!(rt.ready(&d).is_ok());
}

#[tokio::test]
async fn deadline_interrupts_compute_without_blocking_another_store() {
    let rt = TriggeredRuntime::new().unwrap();
    let (d, bytes) = looping();
    rt.load(&d, bytes).await.unwrap();
    let image = rt.lookup(&d).unwrap().pre.component().image_range();
    let start = Instant::now();
    let (expensive, healthy) = tokio::join!(
        biased;
        rt.invoke(&d, "spin", Duration::from_millis(80), spin()),
        async {
            tokio::task::yield_now().await;
            let result = rt.invoke(&d, "healthy", BUDGET, ARGS.to_vec()).await;
            assert_eq!(rt.admission.counts(), (1, 0));
            result
        }
    );
    assert_eq!(healthy.unwrap(), b"true");
    assert_eq!(expensive, Err(Deadline));
    let elapsed = start.elapsed();
    assert!(
        elapsed >= Duration::from_millis(75) && elapsed < Duration::from_millis(500),
        "{elapsed:?}"
    );
    assert_eq!(
        rt.invoke(&d, "fresh", BUDGET, ARGS.to_vec()).await.unwrap(),
        b"true"
    );
    assert_eq!(rt.lookup(&d).unwrap().pre.component().image_range(), image);
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn bounded_probe_rejects_start_loop_and_excess_initial_resources() {
    let rt = TriggeredRuntime::new().unwrap();
    let (mut d, bytes) = simple("(func $start (loop $l (br $l))) (start $start)", "");
    d.function.limits.deadline_ms = 50;
    d.function.limits.host_call_ms = 25;
    assert_eq!(rt.load(&d, bytes).await, Err(Deadline));
    assert_eq!(rt.ready(&d), Err(MissingCode));
    let (mut d, bytes) = simple("(memory 1) (memory 1)", "");
    d.function.limits.memory_bytes = 65536;
    assert_eq!(rt.load(&d, bytes).await, Err(MemoryLimit));
    let (mut d, bytes) = simple("(memory 1)", "");
    d.function.limits.memory_bytes = 512 << 20;
    assert_eq!(rt.load(&d, bytes).await, Err(MemoryLimit));
    let (mut d, bytes) = deployment(&EVALUATE.replace(
        "(core instance $instance",
        "(core instance $other (instantiate $rule)) (core instance $instance",
    ));
    d.function.limits.instances = 1;
    assert_eq!(rt.load(&d, bytes).await, Err(ResourceLimit));
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn growth_denials_trap_even_when_guest_ignores_failure() {
    let rt = TriggeredRuntime::new().unwrap();
    for (module, body, expected) in [
        ("(memory 1)", "i32.const 1 memory.grow drop", MemoryLimit),
        (
            "(table 1 funcref)",
            "ref.null func i32.const 1 table.grow drop",
            TableLimit,
        ),
        ("", "unreachable", Trap),
    ] {
        let (mut d, bytes) = simple(module, body);
        d.function.limits.memory_bytes = 65536;
        d.function.limits.table_elements = 1;
        rt.load(&d, bytes).await.unwrap();
        assert_eq!(
            rt.invoke(&d, "growth", BUDGET, b"[]".to_vec()).await,
            Err(expected)
        );
        assert_eq!(rt.admission.counts(), (0, 0));
        assert!(rt.unload(&d));
    }
}

fn timer() -> (Deployment, Vec<u8>) {
    let (mut d, bytes) = deployment(
        r#"(component
        (import "sleep-ms" (func $wait (param "ms" u32)))
        (core func $sleep (canon lower (func $wait)))
        (core module $m
            (import "" "sleep" (func $sleep (param i32)))
            (func (export "run") (param f64 f64) (result i32)
                (call $sleep (select (i32.const 30000) (i32.const 10) (f64.lt (local.get 0) (local.get 1))))
                i32.const 1))
        (core instance $i (instantiate $m (with "" (instance (export "sleep" (func $sleep))))))
        (func (export "evaluate") (param "reading" f64) (param "limit" f64) (result bool)
            (canon lift (core func $i "run"))))"#,
    );
    d.function.allowed_imports.push("sleep-ms".into());
    (d, bytes)
}

#[tokio::test]
async fn stalled_host_and_cancellation_are_isolated() {
    let rt = TriggeredRuntime::new().unwrap();
    let (d, bytes) = timer();
    let mut denied = d.clone();
    denied.function.allowed_imports.clear();
    assert_eq!(rt.load(&denied, bytes.clone()).await, Err(Denied));
    rt.load(&d, bytes).await.unwrap();
    let start = Instant::now();
    assert_eq!(
        rt.invoke(&d, "stalled", BUDGET, spin()).await,
        Err(HostTimeout)
    );
    assert!(start.elapsed() < Duration::from_millis(600));
    let mut stalled = Box::pin(rt.invoke(&d, "cancel", BUDGET, spin()));
    let mut healthy = Box::pin(rt.invoke(&d, "healthy", BUDGET, ARGS.to_vec()));
    assert!(poll!(&mut stalled).is_pending());
    assert!(poll!(&mut healthy).is_pending());
    assert_eq!(rt.admission.counts(), (2, 0));
    assert_eq!(
        rt.invoke(&d, "cancel", BUDGET, spin()).await,
        Err(Duplicate)
    );
    assert!(!rt.cancel(&denied, "cancel"));
    assert!(rt.cancel(&d, "cancel"));
    assert!(!rt.cancel(&d, "cancel"));
    assert_eq!(stalled.await, Err(Cancelled));
    assert_eq!(healthy.await.unwrap(), b"true");
    assert_eq!(rt.admission.counts(), (0, 0));
    assert!(!rt.cancel(&d, "healthy"));
    assert!(rt.ready(&d).is_ok());
}

#[tokio::test]
async fn missing_caps_and_invalid_manifests_fail_closed() {
    let runtime = full_runtime();
    let rt = runtime.triggered().unwrap();
    for name in [
        "wasi:filesystem/preopens@0.2.0",
        "wasi:sockets/tcp@0.2.0",
        "wasi:http/outgoing-handler@0.2.0",
        "wasi:cli/environment@0.2.0",
        "wasi:usb/devices@0.2.0",
        "elastic:hal/storage@0.1.0",
    ] {
        let source = EVALUATE.replace(
            "(component",
            &format!(r#"(component (import "{name}" (instance))"#),
        );
        let (mut d, bytes) = deployment(&source);
        assert_eq!(rt.load(&d, bytes.clone()).await, Err(Denied));
        d.function.allowed_imports.push(name.into());
        assert_eq!(rt.load(&d, bytes).await, Err(Denied));
    }
    let (mut d, bytes) = deployment(EVALUATE);
    let profile = serde_json::to_value(&d).unwrap();
    for key in [
        "deadlineMs",
        "hostCallMs",
        "memoryBytes",
        "tableElements",
        "instances",
        "inputBytes",
        "resultBytes",
    ] {
        let mut invalid = profile.clone();
        invalid["function"]["limits"][key] = json!(0);
        let candidate = serde_json::from_value(invalid.clone()).unwrap();
        assert_eq!(
            rt.load(&candidate, bytes.clone()).await,
            Err(InvalidProfile)
        );
        invalid["function"]["limits"]
            .as_object_mut()
            .unwrap()
            .remove(key);
        assert!(serde_json::from_value::<Deployment>(invalid).is_err());
    }
    d.function.inputs[0].secret = true;
    assert_eq!(rt.load(&d, bytes).await, Err(Denied));
}

#[tokio::test]
async fn rejects_malformed_or_oversized_ordered_arguments_before_guest_call() {
    let rt = TriggeredRuntime::new().unwrap();
    let (mut d, bytes) = deployment(EVALUATE);
    d.function.limits.input_bytes = ARGS.len();
    rt.load(&d, bytes).await.unwrap();
    assert_eq!(
        rt.invoke(&d, "ok", BUDGET, ARGS.to_vec()).await.unwrap(),
        b"true"
    );
    assert_eq!(
        rt.invoke(&d, "large", BUDGET, [ARGS, b" "].concat()).await,
        Err(InputLimit)
    );
    for raw in [
        r#"[]"#,
        r#"[{"name":"reading","type":"f64","value":{}},{"name":"limit","type":"f64","value":0}]"#,
        r#"[{"name":"x","type":"f64","value":0},{"name":"limit","type":"f64","value":0}]"#,
        r#"[{"name":"reading","type":"f64","value":0},{"name":"limit","type":"f64","value":0},0]"#,
        r#"[{"name":"reading","type":"f64","value":0},{"name":"limit","type":"f64","value":0}]x"#,
        r#"[{"name":"reading","type":"f64","value":0},{"name":"limit","type":"f64","value":[]}]"#,
        r#"[{"name":"reading","type":"f64","value":0},{"name":"limit","type":"f64","value":""}]"#,
    ] {
        assert_eq!(
            rt.invoke(&d, "bad", BUDGET, raw.as_bytes().to_vec()).await,
            Err(InvalidInput)
        );
    }
    assert_eq!(rt.admission.counts(), (0, 0));
}

fn secret_result() -> (Deployment, Vec<u8>) {
    let (mut d, bytes) = deployment(
        r#"(component
        (core module $m
            (memory (export "mem") 1)
            (data (i32.const 8) "private-result")
            (func (export "alloc") (param i32 i32 i32 i32) (result i32) i32.const 1024)
            (func (export "run") (param i32 i32) (result i32)
                (i32.store (i32.const 0) (i32.const 8))
                (i32.store (i32.const 4) (i32.const 14))
                i32.const 0))
        (core instance $i (instantiate $m))
        (func (export "evaluate") (param "reading" string) (result string)
            (canon lift (core func $i "run") (memory (core memory $i "mem")) (realloc (core func $i "alloc")))))"#,
    );
    d.function.inputs.truncate(1);
    d.function.inputs[0].ty = ValueType::String;
    d.function.result = ValueType::String;
    (d, bytes)
}

#[tokio::test]
async fn bounded_json_and_sanitized_diagnostics() {
    struct Writer(Arc<Mutex<Vec<u8>>>);
    impl std::io::Write for Writer {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let logs = Arc::new(Mutex::new(Vec::new()));
    let buffer = logs.clone();
    let subscriber = tracing_subscriber::fmt()
        .without_time()
        .with_ansi(false)
        .with_max_level(tracing::Level::TRACE)
        .with_writer(move || Writer(buffer.clone()))
        .finish();
    // Other tests can hit the same callsites first with no subscriber. Keep
    // both dispatchers registered so tracing considers both when caching
    // interest, while capture stays local to this test's Tokio thread.
    let _silent = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
    let _guard = tracing::subscriber::set_default(subscriber);
    let rt = TriggeredRuntime::new().unwrap();
    let (mut d, bytes) = secret_result();
    let input = br#"[{"name":"reading","type":"string","value":"private-argument"}]"#;
    for size in [4, 15, 16] {
        d.function.limits.result_bytes = size;
        rt.load(&d, bytes.clone()).await.unwrap();
        let result = rt
            .invoke(&d, "private-attempt", BUDGET, input.to_vec())
            .await;
        if size == 16 {
            assert_eq!(result.unwrap(), br#""private-result""#);
        } else {
            assert_eq!(result, Err(ResultLimit));
        }
        let secret = br#"[{"name":"reading","type":"string","secretRef":"private-secret"}]"#;
        assert_eq!(
            rt.invoke(&d, "private-attempt", BUDGET, secret.to_vec())
                .await,
            Err(InvalidInput)
        );
        assert!(rt.unload(&d));
    }
    let captured = String::from_utf8(logs.lock().unwrap().clone()).unwrap();
    assert!(captured.contains("result_limit") && captured.contains("invalid_input"));
    assert!(!captured.contains("private-"));
    assert!(
        captured
            .lines()
            .filter(|s| s.contains("triggered invocation failed"))
            .all(|s| s.len() < 180)
    );
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn quotas_bound_running_and_waiting_calls_and_drop_releases_slots() {
    let rt = TriggeredRuntime::new().unwrap();
    let (a, bytes) = looping();
    let mut b = a.clone();
    b.tenant = "b".into();
    let mut c = a.clone();
    c.tenant = "c".into();
    for d in [&a, &b, &c] {
        rt.load(d, bytes.clone()).await.unwrap();
    }
    let ids: Vec<_> = (0..12).map(|i| format!("run-{i}")).collect();
    let mut calls = Vec::new();
    for d in [&a, &b] {
        for id in &ids {
            let mut call = Box::pin(rt.invoke(d, id, BUDGET, spin()));
            assert!(poll!(&mut call).is_pending());
            calls.push(call);
        }
        assert_eq!(rt.invoke(d, "overflow", BUDGET, spin()).await, Err(Busy));
    }
    assert_eq!(rt.admission.counts(), (8, 16));
    assert_eq!(rt.invoke(&c, "overflow", BUDGET, spin()).await, Err(Busy));
    assert!(rt.cancel(&a, "run-11"));
    assert_eq!(calls.remove(11).await, Err(Cancelled));
    assert_eq!(
        rt.invoke(&c, "expired", Duration::from_millis(20), ARGS.to_vec())
            .await,
        Err(Deadline)
    );
    let mut waiting = Box::pin(rt.invoke(&c, "next", BUDGET, ARGS.to_vec()));
    assert!(poll!(&mut waiting).is_pending());
    drop(calls.remove(0));
    assert_eq!(waiting.await.unwrap(), b"true");
    assert!(rt.cancel(&a, "run-1"));
    assert_eq!(calls.remove(0).await, Err(Cancelled));
    drop(calls);
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn worker_and_tenant_memory_reservations_span_deployments() {
    let rt = TriggeredRuntime::new().unwrap();
    let (mut a, bytes) = looping();
    a.function.limits.memory_bytes = 180 << 20;
    let mut b = a.clone();
    b.tenant = "b".into();
    let mut c = a.clone();
    c.tenant = "c".into();
    let mut other = a.clone();
    other.task_id = "another-task".into();
    for d in [&a, &b, &c, &other] {
        rt.load(d, bytes.clone()).await.unwrap();
    }
    let mut first = Box::pin(rt.invoke(&a, "first", BUDGET, spin()));
    let mut second = Box::pin(rt.invoke(&b, "second", BUDGET, spin()));
    assert!(poll!(&mut first).is_pending());
    let mut tenant_wait = Box::pin(rt.invoke(&other, "tenant", BUDGET, ARGS.to_vec()));
    assert!(poll!(&mut tenant_wait).is_pending());
    assert_eq!(rt.admission.counts(), (1, 1));
    assert!(poll!(&mut second).is_pending());
    let mut worker_wait = Box::pin(rt.invoke(&c, "worker", BUDGET, ARGS.to_vec()));
    assert!(poll!(&mut worker_wait).is_pending());
    assert_eq!(rt.admission.counts(), (2, 2));
    assert!(rt.unload(&other));
    drop(first);
    assert_eq!(tenant_wait.await, Err(MissingCode));
    assert_eq!(worker_wait.await.unwrap(), b"true");
    drop(second);
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test(start_paused = true)]
async fn late_host_poll_cannot_turn_a_timeout_into_success() {
    let rt = TriggeredRuntime::new().unwrap();
    let (mut d, bytes) = timer();
    for host_call_ms in [5, 20] {
        d.function.limits.host_call_ms = host_call_ms;
        rt.load(&d, bytes.clone()).await.unwrap();
        // The guest requests 10 ms. Resume only after both timers are due,
        // still well before the attempt deadline.
        let mut call = Box::pin(rt.invoke(&d, "late", BUDGET, ARGS.to_vec()));
        assert!(poll!(&mut call).is_pending());
        tokio::time::advance(Duration::from_millis(30)).await;
        assert_eq!(call.await, Err(HostTimeout));
        assert_eq!(rt.admission.counts(), (0, 0));
        assert!(rt.unload(&d));
    }
}

#[tokio::test(start_paused = true)]
async fn late_probe_cannot_publish_after_profile_or_load_deadline() {
    let rt = TriggeredRuntime::new().unwrap();
    let (occupied, bytes) = deployment(EVALUATE);
    let mut candidate = occupied.clone();
    candidate.task_id = "new-task".into();
    // Exercise both the profile timeout and the independent 30 s load cap.
    for (deadline_ms, elapsed_ms) in [(100, 110), (60_000, 30_010)] {
        candidate.function.limits.deadline_ms = deadline_ms;
        let mut slots: Vec<_> = ["a", "b", "c", "d"]
            .into_iter()
            .map(|id| rt.admission.register(&occupied, id, 0).unwrap())
            .collect();
        let mut load = Box::pin(rt.load(&candidate, bytes.clone()));
        while rt.admission.counts() != (4, 1) {
            assert!(poll!(&mut load).is_pending());
            tokio::task::yield_now().await;
        }
        tokio::time::advance(Duration::from_millis(elapsed_ms)).await;
        drop(slots.pop());
        assert_eq!(load.await, Err(Deadline));
        assert_eq!(rt.ready(&candidate), Err(MissingCode));
        drop(slots);
        assert_eq!(rt.admission.counts(), (0, 0));
    }
}

#[tokio::test]
async fn argument_entries_require_objects_and_string_type_names() {
    let rt = TriggeredRuntime::new().unwrap();
    let (d, bytes) = deployment(EVALUATE);
    rt.load(&d, bytes).await.unwrap();
    for invalid in [
        r#"[["reading","f64",97],["limit","f64",90]]"#,
        r#"[{"name":"reading","type":{"f64":null},"value":97},{"name":"limit","type":"f64","value":90}]"#,
        r#"[{"name":"reading","type":"f64","value":97},["limit","f64",90]]"#,
        r#"[{"name":"reading","type":"f64","value":97,"value":0},{"name":"limit","type":"f64","value":90}]"#,
    ] {
        assert_eq!(
            rt.invoke(&d, "bad-shape", BUDGET, invalid.as_bytes().to_vec())
                .await,
            Err(InvalidInput)
        );
    }
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn spare_input_capacity_is_charged_while_queued_and_running() {
    let rt = TriggeredRuntime::new().unwrap();
    let (d, bytes) = deployment(EVALUATE);
    let mut large = d.clone();
    large.task_id = "large-task".into();
    large.function.limits.memory_bytes = 250 << 20;
    rt.load(&d, bytes.clone()).await.unwrap();
    rt.load(&large, bytes).await.unwrap();
    let padded = || {
        let mut v = Vec::with_capacity(8 << 20);
        v.extend_from_slice(ARGS);
        v
    };
    // The small JSON body fits. Its allocation plus the store would exceed 256 MiB.
    assert_eq!(
        rt.invoke(&large, "big", BUDGET, padded()).await,
        Err(MemoryLimit)
    );
    assert_eq!(
        rt.invoke(&large, "compact", BUDGET, ARGS.to_vec())
            .await
            .unwrap(),
        b"true"
    );

    let held = rt.admission.register(&large, "held", 0).unwrap();
    let mut first = Box::pin(rt.invoke(&d, "first", BUDGET, padded()));
    let mut second = Box::pin(rt.invoke(&d, "second", BUDGET, padded()));
    assert!(poll!(&mut first).is_pending());
    assert!(poll!(&mut second).is_pending());
    assert_eq!(rt.admission.counts(), (1, 2));
    // Two 8 MiB allocations consume the full tenant queue allowance.
    assert_eq!(
        rt.invoke(&d, "third", BUDGET, ARGS.to_vec()).await,
        Err(Busy)
    );
    drop(held);
    assert_eq!(first.await.unwrap(), b"true");
    assert_eq!(second.await.unwrap(), b"true");
    assert_eq!(rt.admission.counts(), (0, 0));
}

#[tokio::test]
async fn unloaded_image_remains_charged_until_its_last_invocation_drops() {
    let rt = TriggeredRuntime::new().unwrap();
    let (a, bytes) = looping();
    rt.load(&a, bytes.clone()).await.unwrap();
    // Test with the real image size instead of constructing huge components.
    {
        let mut cache = rt.cache.lock().unwrap();
        let size = cache.ready[0].size();
        assert!(size > 0);
        cache.tenant_bytes = size;
        cache.worker_bytes = 2 * size;
    }
    let mut first = Box::pin(rt.invoke(&a, "first", BUDGET, spin()));
    let mut last = Box::pin(rt.invoke(&a, "last", BUDGET, spin()));
    assert!(poll!(&mut first).is_pending());
    assert!(poll!(&mut last).is_pending());
    assert!(rt.unload(&a));
    assert_eq!(rt.ready(&a), Err(MissingCode));
    drop(first);
    // The old image still consumes A's quota, but only once across calls.
    assert_eq!(rt.load(&a, bytes.clone()).await, Err(Busy));
    let mut b = a.clone();
    b.tenant = "b".into();
    rt.load(&b, bytes.clone()).await.unwrap();
    let mut c = a.clone();
    c.tenant = "c".into();
    assert_eq!(rt.load(&c, bytes.clone()).await, Err(Busy));
    assert!(rt.cancel(&a, "last"));
    assert_eq!(last.await, Err(Cancelled));
    // Replacing A now fits both limits exactly.
    rt.load(&a, bytes).await.unwrap();
    assert!(rt.ready(&a).is_ok() && rt.ready(&b).is_ok());
    assert_eq!(rt.admission.counts(), (0, 0));
}
