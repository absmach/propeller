"""Independent, subscribe-only consumers of the same retained FluxMQ input."""

import hashlib
import json
import secrets
import sqlite3
import ssl
import threading
import time
from contextlib import closing, contextmanager, nullcontext

import pika
from evidence import record
from pika.compat import long as amqp_long
from psycopg import sql
from wasmtime import Engine, Store
from wasmtime.component import Component, Linker


def route(site, stream, mode="live", start=0, group="initial"):
    label = f"{site.name}-{mode}"
    return dict(
        mode=mode,
        address=f"127.0.0.1:{stream}",
        service=label,
        caFile="ca.crt",
        certFile=f"{label}.crt",
        keyFile=f"{label}.key",
        secretFile=f"{label}.secret",
        streamId="telemetry",
        queue=site.name,
        group=group,
        startOffset=start,
        tenant=site.tenant,
        binding="readings",
        channel=site.channel,
        subtopic="readings/temperature",
        publishers=[site.sensor["entity_id"]],
        batchSize=16,
        maxBytes=65536,
        maxFanOut=8,
        maxPending=256,
        retries=8,
    )


@contextmanager
def consume(site, stream, purpose, group, start):
    work = site.dir.parent
    label = f"{site.name}-{purpose}"
    tls = ssl.create_default_context(cafile=str(work / "ca.crt"))
    tls.load_cert_chain(work / f"{label}.crt", work / f"{label}.key")
    params = pika.ConnectionParameters(
        "127.0.0.1",
        stream,
        ssl_options=pika.SSLOptions(tls, "127.0.0.1"),
        credentials=pika.PlainCredentials(label, (work / f"{label}.secret").read_text()),
        heartbeat=120,
    )
    with pika.BlockingConnection(params) as conn:
        ch = conn.channel()
        # Pika otherwise encodes small offsets as signed int32, which
        # the pinned broker does not recognize as a numeric stream seek.
        messages = ch.consume(
            "$queue/" + site.name,
            inactivity_timeout=0.25,
            arguments={"x-consumer-group": group, "x-stream-offset": amqp_long(start), "x-auto-commit": False},
        )

        def deliveries():
            offset = start
            for method, props, body in messages:
                if not method:
                    yield None
                    continue
                headers = props.headers
                assert headers["x-stream-offset"] == offset and headers["group-id"] == group, (
                    offset,
                    headers["x-stream-offset"],
                    group,
                    headers["group-id"],
                )
                assert headers["x-source-topic"] == site.topic and headers["protocol"] == "mqtt"
                assert headers["external_id"] == site.sensor["entity_id"]
                yield offset, body, method.delivery_tag, ch
                offset += 1

        yield deliveries()
        ch.cancel()


@contextmanager
def telemetry(site, stream):
    # Separate per-workspace durable store and connection. No dependency on
    # rule selection, Manager availability, worker results or alarm writes.
    stop = threading.Event()
    errors = []

    def forward():
        db = sqlite3.connect(site.dir / "telemetry.db", isolation_level=None)
        try:
            db.execute("create table readings (offset integer primary key, payload blob not null)")
            with consume(site, stream, "store", "storage-" + site.name, 0) as messages:
                for message in messages:
                    if message:
                        offset, body, tag, channel = message
                        db.execute("insert into readings values (?,?)", (offset, body))
                        channel.basic_ack(tag)
                    if stop.is_set():
                        break
        except Exception as exc:
            errors.append(exc)
        finally:
            db.close()

    thread = threading.Thread(target=forward, daemon=True)
    thread.start()
    try:
        yield
    finally:
        stop.set()
        thread.join(10)
        assert not thread.is_alive()
        if errors:
            raise errors[0]


def saved(site):
    db = sqlite3.connect(site.dir / "telemetry.db")
    try:
        rows = db.execute("select offset, payload from readings order by offset").fetchall()
        if len(rows) < len(site.inputs):
            return False
        assert rows == [(i, event["body"]) for i, event in enumerate(site.inputs)]
        return rows
    finally:
        db.close()


def publish(site, mqtt, values, case, unit="C"):
    offsets = []
    with site.auth.mqtt_connect(mqtt, site.sensor) as sock:
        for mid, value in enumerate(values, 1):
            body = json.dumps(dict(value=value, unit=unit)).encode()
            offsets.append(len(site.inputs))
            event = dict(case=case, value=value, body=body, revision=site.revision, limit=site.limit)
            site.inputs.append(event)
            event["sent"] = time.time_ns()
            site.auth.publish(sock, site.topic, body, mid)
            event["ack"] = time.time_ns()
    return offsets


def journal(site):
    db = sqlite3.connect(site.dir / "legacy.db", isolation_level=None)
    db.execute("create table if not exists actions (offset integer primary key, key text unique, state text not null)")
    return db


def legacy(site, stream, group, offsets, evaluate, *, comparison=False):
    """A single-threaded old-path consumer with its own numeric position."""
    with (
        consume(site, stream, "legacy", group, offsets[0]) as messages,
        nullcontext() if comparison else closing(journal(site)) as db,
    ):
        deadline = time.monotonic() + 30
        results = []
        for message in messages:
            assert time.monotonic() < deadline, "legacy consumer timeout"
            if not message:
                continue
            offset, body, tag, channel = message
            assert offset == offsets[len(results)] and body == site.inputs[offset]["body"]
            if db is not None:
                assert site.writer_active == "legacy"
                previous = db.execute("select max(offset) from actions").fetchone()[0]
                assert previous is None or previous + 1 == offset
                db.execute("insert into actions values (?, ?, 'pending')", (offset, site.key(offset)))
            result = evaluate(offset, json.loads(body)["value"])
            if db is not None:
                db.execute(
                    "update actions set state=? where offset=?",
                    ("uncertain" if result == "uncertain" else "confirmed", offset),
                )
            channel.basic_ack(tag)
            results.append(result)
            if len(results) == len(offsets):
                return results


def comparison_role(h, tenant):
    # A projection, not a grant on the underlying tables. Remove the output
    # binding and expose neither the other tenant nor any execution ledger.
    password = secrets.token_hex(24)
    h.sql(sql.SQL("create role comparison login password {}").format(sql.Literal(password)))
    h.sql("alter role comparison set default_transaction_read_only = on")
    h.sql("alter role comparison set search_path = comparison")
    h.sql("create schema comparison")
    for table in (
        "execution_stream_epochs",
        "execution_functions",
        "execution_triggers",
        "execution_trigger_versions",
        "execution_atom_bindings",
    ):
        columns = (
            "*"
            if table != "execution_trigger_versions"
            else (
                "tenant,trigger_id,revision,function_version,task_id,verified,(definition::jsonb - 'onTrue')::json as definition"
            )
        )
        if table == "execution_atom_bindings":
            columns = "tenant,trigger_id,failure"
        h.sql(
            sql.SQL("create view comparison.{0} as select {1} from public.{0} where tenant={2}").format(
                sql.Identifier(table), sql.SQL(columns), sql.Literal(tenant)
            )
        )
    h.sql("grant usage on schema comparison to comparison")
    h.sql("grant select on all tables in schema comparison to comparison")
    return f"postgres://comparison:{password}@127.0.0.1:{h.env['MANAGER_POSTGRES_PORT']}/manager"


def shadow(h, site, offsets, helper):
    work = h.work
    (work / "shadow.json").write_text(json.dumps(route(site, h.stream, "shadow", offsets[0], "compare")))
    policy = dict(atomURL=site.url, tenants=[site.policy(shadow=True)])
    (work / "comparison.json").write_text(json.dumps(policy))
    out = helper(
        "Shadow",
        ALARM_SHADOW_DIR=work,
        ALARM_COUNT=str(len(offsets)),
        ALARM_READONLY_DSN=comparison_role(h, site.tenant),
    )
    decisions = json.loads(next(line.split("decisions=", 1)[1] for line in out.splitlines() if "decisions=" in line))
    original = site.auth.request(
        site.url, "/app/get", dict(tenant_id=site.tenant, model="Rule", id=site.rule), site.token("reader")
    )
    old = legacy(
        site,
        h.stream,
        "legacy-compare",
        offsets,
        lambda _, value: original["enabled"] and value > original["threshold"],
        comparison=True,
    )
    manifest, definition = h.sql(
        """select manifest, definition from comparison.execution_trigger_versions
        join comparison.execution_functions on function_version=version and execution_trigger_versions.tenant=execution_functions.tenant
        where revision=%s""",
        (original["version"],),
    ).fetchone()
    data = (site.dir / "code.wasm").read_bytes()
    assert manifest["digest"] == "sha256:" + hashlib.sha256(data).hexdigest()
    assert "onTrue" not in definition and definition["inputs"]["reading"] == {"from": "event.value"}
    # No host imports, action adapter or live broker output. Join the real
    # matches to independent telemetry and run the exact approved component.
    engine = Engine()
    store = Store(engine)
    fn = Linker(engine).instantiate(store, Component(engine, data)).get_func(store, manifest["export"])
    rows = dict(saved(site))
    new = []
    for n, decision in zip(offsets, decisions, strict=True):
        assert (decision["Tenant"], decision["Channel"], decision["Binding"], decision["EventID"]) == (
            site.tenant,
            site.channel,
            "readings",
            site.event(n),
        )
        assert decision["Offset"] == n and not decision["Reason"]
        assert decision["Matches"] == [{"TriggerID": "reading", "Revision": original["version"]}]
        value = json.loads(rows[n])["value"]
        new.append(fn(store, float(value), float(definition["inputs"]["limit"]["value"])))
        fn.post_return(store)
    assert old == new == [False, False, True]
    for n, decision in zip(offsets, new, strict=True):
        record(site, n, "legacy", 1, "comparison-" + str(decision))
        record(site, n, "shadow", 1, "comparison-" + str(decision))
    for table in ("execution_stream_positions", "execution_receipts", "execution_runs", "execution_actions"):
        assert h.sql(sql.SQL("select count(*) from {}").format(sql.Identifier(table))).fetchone() == (0,)
    site.reconcile([])
    print("PASS independent read-only comparison", old, new)
