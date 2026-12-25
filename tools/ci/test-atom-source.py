"""Isolated PG15, pinned Atom V2 and RabbitMQ for TestLiveAtomSource."""

import base64
import importlib.util
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import uuid

import pika

spec = importlib.util.spec_from_file_location("authority", Path(__file__).with_name("test-execution-authority.py"))
auth = importlib.util.module_from_spec(spec)
spec.loader.exec_module(auth)
fixture, gql, request = auth.fixture, auth.gql, auth.request


def schema(work):
    app = work / "app"
    shutil.copytree(fixture.ROOT / "docker/atom", app, ignore=shutil.ignore_patterns("migrations", "*.tests.toml"))
    folder = app / "schema"
    platform = folder / "platform.cedarschema"
    platform.write_text(platform.read_text().replace("  propeller: Role,", """
  propeller: Role, checker: Role, reader: Role, editor: Role, runner: Role, observer: Role,"""))
    (folder / "propeller.cedarschema").write_text("""
entity Gate in [Tenant] { tenant: Tenant, name: String };
entity Setting in [Tenant] { tenant: Tenant, @revision version: Long, @unique ruleKey: String, owner: ServiceAccount, enabled: Bool, amount: Long };
entity Job in [Tenant] { tenant: Tenant, @revision version: Long, creator: ServiceAccount,
    @unique requestKey: String, state: String, amount: Long };
""")
    (folder / "propeller.cedar").write_text("""
permit (principal is Human, action == Action::"create", resource is Gate)
when { context.platform_roles.contains("atom-admin") };
permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };
permit (principal is ServiceAccount, action == Action::"read", resource is Gate)
when { principal in resource.tenant.reader || principal in resource.tenant.runner || principal in resource.tenant.editor };
permit (principal is ServiceAccount, action == Action::"read", resource is Setting)
when { principal in resource.tenant.reader };
permit (principal is ServiceAccount, action in [Action::"create",Action::"update",Action::"delete"], resource is Setting)
when { principal in resource.tenant.editor && principal == resource.owner };
permit (principal is ServiceAccount, action == Action::"create", resource is Job)
when { principal in resource.tenant.editor && principal == resource.creator };
permit (principal is ServiceAccount, action == Action::"read", resource is Job)
when { principal in resource.tenant.reader };
""")
    subprocess.run([os.environ["PROTON_BIN"], "migrate", app, "--name", "source"], check=True)
    return app


def provision(work, url, secret):
    admin = request(url, "/auth/login", dict(identifier="admin", secret=secret))["token"]
    tenant = str(uuid.uuid4())
    gql(url, admin, "($id:ID!){createTenant(input:{id:$id,name:\"fixture\"}){id}}", id=tenant)
    gate = request(url, "/app/create", dict(tenant_id=tenant, model="Gate", values={"name": "synthetic"}), admin, 201)["id"]
    policy = dict(id=tenant, checkerRole="checker", services=[], rules=[])
    identities = {}
    for role in ("checker", "reader", "runner", "editor", "observer"):
        subject = auth.entity(url, admin, tenant, role)
        identities[role] = subject
        scopes = []
        if role in ("reader", "runner"):
            scopes.append(dict(tenantId=tenant, model="Gate", recordId=gate, action="read"))
        if role in ("reader", "editor", "observer"):
            for model in ("Setting", "Job"):
                for action in (["read"] if role == "reader" else ["create", "update", "delete"]):
                    scopes.append(dict(tenantId=tenant, model=model, action=action))
        args = dict(name=role, subjectId=subject, scoped=bool(scopes))
        if scopes:
            args["scopes"] = scopes
        token = gql(url, admin, "($i:CreateAccessTokenInput!){createAccessToken(input:$i){token}}", i=args)["token"]
        if role == "reader":
            revoked = gql(url, admin, "($i:CreateAccessTokenInput!){createAccessToken(input:$i){token credentialId}}",
                          i=dict(args, name="revoked"))
            assert gql(url, admin, "($id:ID!){revokeAccessToken(credentialId:$id)}", id=revoked["credentialId"])
            (work / "revoked").write_text(revoked["token"])
        path = work / role
        path.write_text(token)
        account = dict(subject=subject, tokenFile=str(path))
        if role == "checker":
            policy["checker"] = account
        elif role in ("reader", "runner"):
            policy["services"].append(account)
    values = dict(ruleKey="rule", owner=identities["editor"], enabled=True, amount=90)
    row = request(url, "/app/write", dict(tenant_id=tenant, writes=[dict(op="create", model="Setting", values=values)]),
                  (work / "editor").read_text())["items"][0]
    permission = dict(model="Gate", record=gate, action="read")
    policy["rules"] = [dict(op="readConfig", id=binding, service=identities["reader"], permission=permission)
                       for binding in ["settings", "jobs"]]
    policy["rules"] += [dict(op=op, id=key, actor=permission) for op in ["edit", "activate"] for key in ("rule", "second")]
    policy["rules"].append(dict(op="invoke", id="job", actor=permission, runAs=identities["runner"], principal=permission,
                                workers=["worker"], task="compute", source=dict(type="atom", binding="jobs")))
    (work / "policy").write_text(json.dumps(dict(atomURL=url, tenants=[policy])))
    snap = json.loads((fixture.ROOT / "pkg/execution/example.json").read_text())
    snap["trigger"].update(tenant=tenant, triggerId="rule", runAs=identities["runner"], revision=1)
    snap["taskId"] = "compute"
    (work / "snapshot").write_text(json.dumps(snap))
    snap["trigger"]["triggerId"] = "second"
    (work / "second").write_text(json.dumps(snap))
    mappings = [
        dict(tenant=tenant, triggerId="rule", binding="settings", model="Setting", actorField="owner",
             fields=dict(limit="amount"), rule=dict(keyField="ruleKey", snapshotFile="snapshot",
                                                   enabledField="enabled", revisionField="version")),
        dict(tenant=tenant, triggerId="job", binding="jobs", model="Job", actorField="creator",
             fields=dict(temperature="amount"), command=dict(keyField="requestKey", stateField="state", pending="pending")),
        dict(tenant=tenant, triggerId="second", binding="settings", model="Setting", actorField="owner",
             fields=dict(limit="amount"), rule=dict(keyField="ruleKey", snapshotFile="second",
                                                   enabledField="enabled", revisionField="version"))]
    (work / "config").write_text(json.dumps(dict(urlFile="broker", exchange="fixture", queue="manager",
        routingKey="atom.change", intervalSeconds=3, pageSize=2, pages=2, mappings=mappings)))
    (work / "fixture").write_text(json.dumps(dict(url=url, first=row["id"], **identities)))


def exercise(work, publisher):
    pg, http, grpc = (fixture.port() for _ in range(3))
    env = dict(HOME=str(work), PATH=os.environ["PATH"])
    db = dict(env, PGHOST="127.0.0.1", PGPORT=str(pg), PGUSER="propeller", PGPASSWORD=secrets.token_hex(24))
    (work / "pgpass").write_text(db["PGPASSWORD"] + "\n")
    app = schema(work)
    pg_bin = fixture.PG
    subprocess.run([pg_bin / "initdb", "-D", "pg", "--locale=C", "-E", "UTF8", "-U", "propeller",
                    "--auth=scram-sha-256", "--pwfile=pgpass"], cwd=work, env=env, check=True, stdout=subprocess.DEVNULL)
    dsn = f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{pg}/"
    secret = secrets.token_urlsafe(32)
    atom = dict(env, ADMIN_SECRET=secret, ATOM_APP_DIR=str(app), ATOM_APP_STRICT="true", ATOM_APP_WITHOUT="files",
                # Two rapid reconcilers revalidate editor grants and introspect
                # credentials on every check. Introspection uses the admin bucket.
                ATOM_HTTP_RATE_LIMIT_ADMIN_ROUTES="5000", ATOM_HTTP_RATE_LIMIT_GRAPHQL="5000",
                ATOM_HTTP_RATE_LIMIT_AUTH_ROUTES="5000",
                ATOM_BOOTSTRAP_FILE=str(app / "atom-bootstrap.yaml"), ATOM_KEY_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
                DATABASE_URL=dsn+"postgres", LISTEN_ADDR=f"127.0.0.1:{http}", GRPC_ADDR=f"127.0.0.1:{grpc}",
                ATOM_EVENTS_AMQP_URL=publisher, ATOM_EVENTS_AMQP_EXCHANGE="fixture",
                ATOM_EVENTS_AMQP_ROUTING_KEY="atom.change", ATOM_EVENTS_OUTBOX_POLL_INTERVAL_SECS="1")
    with fixture.server([pg_bin / "postgres", "-D", "pg", "-p", str(pg), "-h", "127.0.0.1", "-k", work], work, env, "pg.log", pg):
        subprocess.run([pg_bin / "createdb", "manager"], env=db, check=True)
        with fixture.server([os.environ["ATOM_BIN"]], work, atom, "atom.log", http):
            provision(work, f"http://127.0.0.1:{http}", secret)
            live = dict(os.environ, PROPELLER_ATOM_SOURCE_TEST=str(work), PROPELLER_EXECUTION_TEST_DSN=dsn+"manager")
            subprocess.run(["go", "test", "-race", "-count=1", "-v", "-run", "^TestLiveAtomSource$", "./manager/atomsource"],
                           cwd=fixture.ROOT, env=live, check=True, timeout=180)


def run(work):
    password = secrets.token_hex(24)
    env = dict(os.environ, RABBITMQ_DEFAULT_USER="fixture", RABBITMQ_DEFAULT_PASS=password,
               RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS="+S 2:2")
    cid = subprocess.check_output(["docker", "run", "--rm", "-d", "--tmpfs", "/var/lib/rabbitmq", "-p", "127.0.0.1::5672",
        "-e", "RABBITMQ_DEFAULT_USER", "-e", "RABBITMQ_DEFAULT_PASS", "-e", "RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS",
        "rabbitmq:4-alpine"], env=env, text=True).strip()
    try:
        addr = subprocess.check_output(["docker", "port", cid, "5672/tcp"], text=True).strip()
        assert addr.startswith("127.0.0.1:")
        admin = f"amqp://fixture:{password}@{addr}/%2f"
        params = pika.URLParameters(admin)
        params.connection_attempts, params.retry_delay = 30, 1
        with pika.BlockingConnection(params) as conn:
            ch = conn.channel()
            ch.exchange_declare("fixture", exchange_type="topic", durable=True)
            for q in ("manager", "independent"):
                ch.queue_declare(q, durable=True)
                ch.queue_bind(q, "fixture", "atom.change")
        (work / "broker-admin").write_text(admin)
        def account(user, configure, write, read):
            secret = secrets.token_hex(24)
            ctl = ["docker", "exec", "-i", cid, "rabbitmqctl", "-q"]
            subprocess.run([*ctl, "add_user", user], input=(secret+"\n").encode(), check=True, stdout=subprocess.DEVNULL)
            subprocess.run([*ctl, "set_permissions", user, configure, write, read], check=True)
            return f"amqp://{user}:{secret}@{addr}/%2f"
        (work / "broker").write_text(account("listener", "^$", "^$", "^manager$"))
        exercise(work, account("publisher", "^fixture$", "^fixture$", "^$"))
    finally:
        subprocess.run(["docker", "stop", "-t", "10", cid], check=True, stdout=subprocess.DEVNULL)


if __name__ == "__main__":
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        run(Path(tmp))
