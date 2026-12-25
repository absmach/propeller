"""Real application saves, stream admission, Wasmtime and recovery."""

import json
import os
import subprocess
import time
from contextlib import ExitStack, closing, contextmanager
from pathlib import Path

import psycopg
from app import Site
from evidence import record, verify
from faults import atom_proxy, worker_proxy
from measure import benchmark
from streams import journal, legacy, publish, route, saved, shadow, telemetry


def wait(check, description, timeout=25):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        result = check()
        if result:
            return result
        time.sleep(0.05)
    raise AssertionError(f"timed out waiting for {description}")


def helper(name, **kwargs):
    return subprocess.check_output(
        [os.environ["ALARM_HELPER"], "-test.run=^TestAlarm" + name + "$", "-test.v"],
        cwd=Path(__file__).resolve().parents[3] / "manager/runner",
        env=dict(PATH=os.environ["PATH"], **kwargs),
        text=True,
        timeout=30,
    )


def deploy(site, stack):
    port = site.auth.port()
    address = f"127.0.0.1:{port}"
    helper(
        "Deployment",
        ALARM_DEPLOYMENT_DIR=site.dir,
        ALARM_TENANT=site.tenant,
        ALARM_ADDRESS=address,
        ALARM_WORKER=site.name,
        ALARM_RUNNER=site.ids["runner"],
        ALARM_CHANNEL=site.channel,
    )
    config = json.loads((site.dir / "deployment.json").read_text())
    entry = config["tenants"][0]
    (route,) = entry["workers"]
    (grant,) = entry["approvals"]
    site.function = grant["function"]
    site.address = address
    for field in ("caFile", "keyFile", "certFile"):
        route[field] = str(site.dir / route[field])
    grant["artifactFile"] = str(site.dir / grant["artifactFile"])
    env = dict(
        PROPLET_TENANT_ID="ordinary",
        PROPLET_ENTITY_ID=site.name,
        PROPLET_CHANNEL_ID="ordinary",
        PROPLET_API_KEY="unused",
        PROPLET_MQTT_ADDRESS="tcp://127.0.0.1:1",
        PROPLET_TEE_ENABLED="false",
        PROPLET_METRICS_ENABLED="false",
        PROPLET_ENABLE_MONITORING="false",
        PROPLET_EXECUTION_LISTEN=address,
        PROPLET_EXECUTION_POOL=route["pool"],
        PROPLET_EXECUTION_TENANT=site.tenant,
        PROPLET_EXECUTION_CA="ca.pem",
        PROPLET_EXECUTION_CERT="worker.pem",
        PROPLET_EXECUTION_KEY="worker.key",
        PROPLET_EXECUTION_MANAGER_SHA256=(site.dir / "client.pin").read_text(),
    )
    site.worker = stack.enter_context(ExitStack())
    site.start = lambda: site.worker.enter_context(
        site.auth.server([os.environ["PROPELLER_EXECUTION_TEST_PROPLET"]], site.dir, env, "worker.log", port)
    )
    site.start()
    if site.name == "north":
        site.relay = worker_proxy(stack, site, port)
        route["address"] = site.relay.address
    return entry


class Harness:
    def __init__(self, auth, work, manager, mqtt, url, stream, db, sites, stack):
        self.auth, self.work, self.stream, self.sites = auth, work, stream, sites
        self.port = auth.port()
        self.base = f"http://127.0.0.1:{self.port}"
        self.pg = {}
        for name in ("manager", "application", "postgres"):
            conn = psycopg.connect(
                dbname=name,
                host="127.0.0.1",
                port=db["PGPORT"],
                user=db["PGUSER"],
                password=db["PGPASSWORD"],
                autocommit=True,
            )
            stack.callback(conn.close)
            self.pg[name] = conn
        self.sql = self.pg["manager"].execute
        self.pg["postgres"].execute("create extension pg_stat_statements")
        deployment = dict(pollMs=20, leaseSeconds=60, concurrency=2, tenants=[])
        actions = dict(version=1, templates=[], cedarPolicies=[])
        source = dict(
            urlFile="broker",
            exchange="fixture",
            queue="manager",
            routingKey="atom.change",
            intervalSeconds=2,
            pageSize=10,
            pages=2,
            mappings=[],
        )
        self.proxy = atom_proxy(stack, url)
        policy = dict(atomURL=self.proxy.url, tenants=[s.policy() for s in sites])
        for site in sites:
            entry = deploy(site, stack)
            deployment["tenants"].append(entry)
            site.configure(actions, source, entry)
        for key, value in (("deployment", deployment), ("actions", actions), ("policy", policy), ("source", source)):
            (work / f"{key}.json").write_text(json.dumps(value))
        self.env = dict(
            PATH=os.environ["PATH"],
            HOME=str(work),
            MANAGER_TENANT_ID=manager["tenant_id"],
            MANAGER_ENTITY_ID=manager["entity_id"],
            MANAGER_CHANNEL_ID=manager["channel_id"],
            MANAGER_API_KEY=manager["api_key"],
            MANAGER_MQTT_ADDRESS=f"tcp://127.0.0.1:{mqtt}",
            MANAGER_HTTP_HOST="127.0.0.1",
            MANAGER_HTTP_PORT=str(self.port),
            MANAGER_STORAGE_TYPE="postgres",
            MANAGER_DURABLE_EXECUTION="true",
            MANAGER_POSTGRES_HOST="127.0.0.1",
            MANAGER_POSTGRES_PORT=db["PGPORT"],
            MANAGER_POSTGRES_USER=db["PGUSER"],
            MANAGER_POSTGRES_PASS=db["PGPASSWORD"],
            MANAGER_POSTGRES_DB="manager",
            MANAGER_EXECUTION_AUTH_FILE=str(work / "policy.json"),
            MANAGER_EXECUTION_FILE=str(work / "runtime.json"),
        )

    @contextmanager
    def manager(self, group=None, start=0):
        assert all(s.writer_active == "writer" for s in self.sites)
        streams = []
        if group:
            for site in self.sites:
                path = self.work / f"{site.name}.json"
                cfg = route(site, self.stream, group=group, start=start if site.name == "north" else len(site.inputs))
                path.write_text(json.dumps(cfg))
                streams.append(path.name)
        app = dict(
            version=1,
            deploymentFile="deployment.json",
            actionsFile="actions.json",
            atomSourceFile="source.json",
            streamFiles=streams,
        )
        (self.work / "runtime.json").write_text(json.dumps(app))
        with self.auth.server([os.environ["MANAGER_BIN"]], self.work, self.env, "manager.log", self.port):
            for site in self.sites:
                self.active(site)
            self.group = group
            yield

    def direct(self):
        # Remove the fault injection hops for measurements. The approved
        # function, TLS pins, queue identity and application stay unchanged.
        path = self.work / "source.json"
        config = json.loads(path.read_text())
        config["intervalSeconds"] = 10
        path.write_text(json.dumps(config))
        path = self.work / "deployment.json"
        deployment = json.loads(path.read_text())
        deployment["tenants"][0]["workers"][0]["address"] = self.sites[0].address
        path.write_text(json.dumps(deployment))
        policy = dict(atomURL=self.sites[0].url, tenants=[s.policy() for s in self.sites])
        (self.work / "policy.json").write_text(json.dumps(policy))

    def active(self, site, failure=""):
        def check():
            row = self.sql(
                """select b.failure, t.active_revision, t.atom_until > now()
                from execution_atom_bindings b left join execution_triggers t using (tenant, trigger_id)
                where b.tenant=%s""",
                (site.tenant,),
            ).fetchone()
            return row and (row[0] == failure and (not row[2] if failure else row[2] and row[1] == site.revision))

        wait(check, f"{site.name} activation of {site.revision} or hold {failure}")

    def result(self, site, offset, state="succeeded"):
        def row():
            return self.sql(
                """select r.run_id::text, r.revision, r.generation, r.reason,
                    convert_from(r.result,'UTF8'), a.state, a.action_key::text
                from execution_receipts i join execution_runs r using (tenant,receipt_id)
                left join execution_actions a using (tenant,run_id)
                where i.tenant=%s and i.event_id=%s and r.state=%s""",
                (site.tenant, site.event(offset), state),
            ).fetchone()

        return wait(row, f"{site.name} offset {offset} {state}")

    def caught_up(self, site):
        wait(
            lambda: (
                self.sql(
                    """select next_offset from execution_stream_positions
            where tenant=%s and group_name=%s""",
                    (site.tenant, "propeller-live-" + self.group),
                ).fetchone()
                == (len(site.inputs),)
            ),
            f"{site.name} cursor {self.group}",
        )


def journey(auth, work, _control, _admin, mqtt, _mqtt5, manager, url, admin, devices, stream, db):
    sites = [
        Site(auth, work, url, admin, tenant, name)
        for name, tenant in json.loads((work / "tenants.json").read_text()).items()
    ]
    a, b = sites
    with ExitStack() as stack:
        h = Harness(auth, work, manager, mqtt, url, stream, db, sites, stack)
        for site in sites:
            stack.enter_context(telemetry(site, stream))
        with h.manager():
            print("PASS saved 90 C, editor disconnected, both Atom rules activated")
            with auth.mqtt_connect(devices, a.sensor) as dev:
                flags, ack = auth.exchange(dev, 0x32, auth.field(b.topic) + b'\0\1\0{"value":97}')
                assert flags == 0x40 and ack[2] == 0x87
            inputs = publish(a, devices, [21.5, 90, 97], "comparison")
            wait(lambda: saved(a), "independent telemetry")
            # Even a valid application write is forbidden while comparing.
            a.write("writer", a.group(2, 97, 1, 90), 403)
            shadow(h, a, inputs, helper)
        for site in sites:
            site.stop_writer(admin, "writer")
            site.open_writer(admin, "writer")

        h.proxy.drop = a.key(2)
        with h.manager("initial"):
            for n in (0, 1):
                assert h.result(a, n)[4:] == ("false", None, None)
            first = h.result(a, 2, "uncertain")
            assert first[1:3] == (1, 2) and first[4:6] == ("true", "uncertain")
            assert h.proxy.hidden and h.proxy.posts == [(a.key(2), 200)]
            h.caught_up(a)
            a.reconcile([2])
            record(a, 2, "initial", first[2], "uncertain", first[6], True)
            a.acknowledge()
            auth.request(h.base, "/runs/" + first[0], token=b.token("editor"), status=404)
            auth.request(h.base, "/runs/" + first[0], token=a.token("editor"))
            assert auth.request(h.base, "/runs", token=b.token("editor"))["runs"] == []
            print("PASS one visible alarm, protected human acknowledgement, lost response and uncertainty")
        h.proxy.hidden = False
        with h.manager("replay", 2):
            h.caught_up(a)
            recovered = h.result(a, 2)
            assert recovered[:3] == first[:3] and recovered[5:] == ("confirmed", first[6])
            assert h.proxy.posts == [(a.key(2), 200)]
            a.reconcile([2])
            assert len(a.records("Acknowledgement", "responder")) == 1
            print("PASS restarted Manager reconciled the same key and replayed offset 2")
            a.relay.delay = True
            (stale,) = publish(a, devices, [97], "late")
            assert a.relay.waiting.wait(10)
            a.edit(threshold=100)
            h.active(a)
            a.relay.release.set()
            refused = h.result(a, stale, "failed")
            assert refused[:6] == (a.relay.run, 1, 2, "refused", "true", "failed")
            # The Manager must reject the stale effect before the Atom write.
            assert all(key != a.key(stale) for key, _ in h.proxy.posts)
            a.write("writer", a.group(stale, 97, 1, 90), 403)
            (fresh,) = publish(a, devices, [97], "edited")
            assert h.result(a, fresh)[1:6] == (2, 1, "", "false", None)
            a.reconcile([2])
            print("PASS held real revision 1 reply refused after hot edit, fresh 97 below 100")
            expected, boundary = [2], len(a.inputs)
            h.proxy.drop = a.key(boundary)
            publish(a, devices, [101], "rollback-boundary")
            pending = h.result(a, boundary, "uncertain")
            assert h.proxy.hidden
            h.caught_up(a)
            expected.append(boundary)

        # Drain only. No input group is mounted while the engine reconciles.
        h.proxy.hidden = False
        with h.manager():
            assert h.result(a, boundary)[6] == pending[6]
            assert h.sql("select count(*) from execution_receipts where open_runs>0").fetchone() == (0,)
        a.stop_writer(admin, "writer")
        a.reconcile(expected)
        assert h.proxy.posts.count((a.key(boundary), 200)) == 1
        print("HANDOFF Manager stopped and fenced; next", boundary + 1, "confirmed", a.key(boundary))

        h.sql("create role observer")
        h.sql("grant select on all tables in schema public to observer")
        h.sql("set role observer")
        # Rehearse a conservative overlap of one key in each direction.
        a.open_writer(admin, "legacy")

        def overlap(n, value):
            assert value > a.limit
            a.write("legacy", a.group(n, value, a.revision, a.limit), 409)
            a.reconcile(expected)
            return True

        assert legacy(a, stream, "old-resume", [boundary], overlap) == [True]
        expected.extend(benchmark(h, devices, "legacy"))
        (last,) = publish(a, devices, [101], "forward-boundary")
        h.proxy.drop = a.key(last)

        def lose_receipt(n, value):
            from http.client import RemoteDisconnected

            group = a.group(n, value, a.revision, a.limit)
            try:
                auth.request(h.proxy.url, "/app/write", dict(tenant_id=a.tenant, writes=group), a.token("legacy"))
            except RemoteDisconnected:
                assert h.proxy.hidden and h.proxy.posts[-1] == (a.key(n), 200)
                return "uncertain"
            raise AssertionError("expected a lost receipt")

        assert legacy(a, stream, "old-last", [last], lose_receipt) == ["uncertain"]
        a.stop_writer(admin, "legacy")
        expected.append(last)
        with closing(journal(a)) as ledger:
            assert ledger.execute("select offset,key from actions where state!='confirmed'").fetchall() == [
                (last, a.key(last))
            ]
            a.reconcile(expected)
            ledger.execute("update actions set state='confirmed' where key=?", (a.key(last),))
            assert ledger.execute("select count(*) from actions where state!='confirmed'").fetchone() == (0,)
        wait(lambda: saved(a), "all inputs during rollback")
        print("HANDOFF legacy stopped and fenced; next", last + 1, "confirmed", a.key(last))
        a.open_writer(admin, "writer")
        h.direct()
        with h.manager("forward", last):
            assert h.result(a, last)[5] == "confirmed"
            h.caught_up(a)
            a.reconcile(expected)
            print("PASS both exclusive handoffs including committed replies lost at both boundaries")
            for mode in ("cold", "warm", "busy"):
                expected.extend(benchmark(h, devices, mode))
            a.reconcile(expected)
            b.reconcile([])
            h.caught_up(a)
            a.worker.close()
            h.active(a, "not_ready")
            (held,) = publish(a, devices, [101], "worker-outage")
            wait(lambda: saved(a), "telemetry during worker outage")
            assert h.sql(
                "select next_offset from execution_stream_positions where tenant=%s and group_name=%s",
                (a.tenant, "propeller-live-" + h.group),
            ).fetchone() == (held,)
            a.start()
            h.active(a)
            assert h.result(a, held)[5] == "confirmed"
            expected.append(held)
            a.reconcile(expected)
            print("PASS worker outage held the cursor, telemetry continued and recovery committed one alarm")
            (broken,) = publish(a, devices, [-999], "trap")
            assert h.result(a, broken, "failed")[2:] == (1, "rejected", None, None, None)
            publish(a, devices, [101], "filtered", unit="F")
            publish(a, devices, ["offline"], "invalid")
            h.caught_up(a)
            b.stop_writer(admin, "writer")
            (revoked,) = publish(b, devices, [97], "revoked")
            assert h.result(b, revoked, "failed")[3:6] == ("denied", "true", "failed")
            south_page = auth.request(h.base, "/runs?limit=5", token=b.token("editor"))["runs"]
            assert len(south_page) == 5 and all(item["id"] != first[0] for item in south_page)
            auth.request(h.base, "/runs/" + first[0], token=b.token("editor"), status=404)
            a.edit(enabled=False)
            h.active(a, "disabled")
            (disabled,) = publish(a, devices, [101], "disabled")
            a.write("writer", a.group(disabled, 101, a.revision, a.limit), 403)
            b.edit(delete=True)
            h.active(b, "missing_or_hidden")
            publish(b, devices, [97], "deleted")
            for site in sites:
                h.caught_up(site)
                wait(lambda: saved(site), "all telemetry")
            a.reconcile(expected)
            b.reconcile([])
            verify(h, a, expected)
            verify(h, b, [])
            print("PASS denied revoked writer, disabled and deleted rules, isolated complete telemetry")
