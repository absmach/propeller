"""Disposable Atom V2, PostgreSQL, Manager and dual FluxMQ authorization test."""

import base64
import importlib.util
import json
import os
from pathlib import Path
import secrets
import shutil
import socket
import ssl
import subprocess
import tempfile
import urllib.error
import urllib.request
import uuid

import pika
import yaml

spec = importlib.util.spec_from_file_location("fixture", Path(__file__).with_name("test-atom-v2.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)
port, server, field, exchange = fixture.port, fixture.server, fixture.field, fixture.exchange


def request(base, path, body=None, token=None, status=200, extra=None):
    headers = {"Content-Type": "application/json", **(extra or {})}
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(base + path, data=json.dumps(body).encode() if body else None, headers=headers)
    try:
        r = urllib.request.urlopen(req, timeout=10)
    except urllib.error.HTTPError as e:
        r = e
    with r:
        assert r.status == status, (path, r.status, status)
        if status in (200,201):
            return json.load(r)


def gql(url, token, query, **variables):
    out = request(url, "/graphql", dict(query="mutation" + query, variables=variables), token)
    assert not out.get("errors"), query
    return next(iter(out["data"].values()))


def entity(url, admin, tenant, role, kind="service"):
    eid = str(uuid.uuid4())
    created = gql(url, admin, "($i:CreateEntityInput!){createEntity(input:$i){id}}",
                  i=dict(id=eid, tenantId=tenant, name=role, kind=kind, externalId=eid))
    assert created["id"] == eid
    assert gql(url, admin, "($t:ID!,$e:ID!,$roles:[String!]!){addTenantMember(tenantId:$t,entityId:$e,roles:$roles)}",
               t=tenant, e=eid, roles=[role])
    return eid


def mqtt_account(url, admin, tenant, role, kind):
    eid = entity(url, admin, tenant, role, kind)
    key = secrets.token_urlsafe(32)
    gql(url, admin, "($id:ID!,$key:String!){createSharedKey(entityId:$id,input:{key:$key}){credentialId}}",
        id=eid, key=key)
    return dict(entity_id=eid, api_key=key)


def mqtt_connect(mqtt, account):
    sock = socket.create_connection(("127.0.0.1", mqtt), 10)
    body = field("MQTT") + bytes([5, 194, 0, 30, 0]) + field(str(uuid.uuid4()))
    flags, data = exchange(sock, 0x10, body + field(account["entity_id"]) + field(account["api_key"]))
    assert flags == 0x20 and data[1] == 0
    return sock


def publish(sock, topic, payload, mid):
    flags, data = exchange(sock, 0x32, field(topic) + bytes([0, mid, 0]) + payload)
    assert flags == 0x40 and data[2] == 0


def application_broker(work, grpc, mqtt, stream):
    for name, san in [("reader", "URI:spiffe://test.local/reader"), ("server", "IP:127.0.0.1")]:
        (work / "ext").write_text(f"subjectAltName={san}\n")
        for line in [f"req -new -newkey rsa:2048 -nodes -keyout {name}.key -out {name}.csr -subj /CN={name}",
                     f"x509 -req -in {name}.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out {name}.crt -extfile ext -days 1"]:
            subprocess.run(["openssl"] + line.split(), cwd=work, stderr=subprocess.DEVNULL, check=True)
    (work / "reader.secret").write_text(secrets.token_hex(32))
    cfg = yaml.safe_load((work / "flux.yaml").read_text())
    s = cfg["server"]
    assert not s["amqp"]["plain"]["addr"] and not s["amqp091"]["plain"]["addr"] and not s["admin_api_addr"]
    # Use independent listeners, data and Atom trust domains. Leave both
    # plain AMQP addresses explicitly empty or default listeners reappear.
    for group in [s["mqtt"]["tcp"], s["mqtt"]["websocket"], s["http"], s["coap"]]:
        for item in group.values():
            item["addr"] = f"127.0.0.1:{port()}"
    s["mqtt"]["tcp"]["v5"]["addr"] = f"127.0.0.1:{mqtt}"
    s["health_addr"] = f"127.0.0.1:{port()}"
    s["amqp091"]["local"] = dict(addr=f"127.0.0.1:{stream}", max_connections=8,
                                 cert_file=str(work / "server.crt"), key_file=str(work / "server.key"),
                                 ca_file=str(work / "ca.crt"), client_auth="require", min_version="TLS1.2")
    cfg["storage"]["badger_dir"] = str(work / "telemetry")
    cfg["auth"]["external"]["url"] = f"https://localhost:{grpc}"
    cfg["auth"]["external"]["protocols"]["amqp091"] = False
    cfg["auth"]["local_principals"] = [dict(role="service", name="reader",
        certificate_uri_san="spiffe://test.local/reader", current_secret_file=str(work / "reader.secret"),
        permissions=dict(subscribe=["readings"], publish=[]))]
    # Intentionally broad in the test so even an accidental control publish
    # on another subtopic would show up between the two device readings.
    cfg["queues"].append(dict(name="readings", topics=["m/+/c/+/#"], type="stream",
                              retention={"max_age": "24h", "max_length_bytes": 10485760}))
    (work / "application.yaml").write_text(yaml.safe_dump(cfg))


def check_stream(work, stream, topic, readings, publisher):
    tls = ssl.create_default_context(cafile=str(work / "ca.crt"))
    tls.load_cert_chain(work / "reader.crt", work / "reader.key")
    params = pika.ConnectionParameters("127.0.0.1", stream, ssl_options=pika.SSLOptions(tls, "127.0.0.1"),
        credentials=pika.PlainCredentials("reader", (work / "reader.secret").read_text()))
    with pika.BlockingConnection(params) as conn:
        ch = conn.channel()
        messages = ch.consume("$queue/readings", inactivity_timeout=8, arguments={
            "x-consumer-group": "shadow", "x-stream-offset": "first", "x-auto-commit": False})
        for i, expected in enumerate(readings):
            method, props, body = next(messages)
            assert method and body == expected and props.headers["x-source-topic"] == topic
            assert props.headers["protocol"] == "mqtt" and props.headers["external_id"] == publisher
            assert int(props.headers["x-stream-offset"]) == i
            ch.basic_ack(method.delivery_tag)
        ch.cancel()
        (work / "publisher-id").write_text(props.headers["external_id"])
        (work / "channel-id").write_text(props.headers["x-source-topic"].split("/")[3])


def schema(work):
    app = work / "app"
    shutil.copytree(fixture.ROOT / "docker/atom", app, ignore=shutil.ignore_patterns("migrations", "*.tests.toml"))
    folder = app / "schema"
    platform = folder / "platform.cedarschema"
    roles = ["checker", "reader", "writer", "runner", "operator", "sensor", "observer", "scheduler", "consumer"]
    platform.write_text(platform.read_text().replace("  propeller: Role,", "  propeller: Role,\n" +
                        "".join(f"  {role}: Role,\n" for role in roles)))
    (folder / "propeller.cedarschema").write_text("""
entity Telemetry in [Tenant] { tenant: Tenant, name: String };
action "publish", "subscribe" appliesTo { principal: [Device, ServiceAccount], resource: [Telemetry] };
entity AppRule in [Tenant] { tenant: Tenant, name: String };
entity Alarm in [Tenant] { tenant: Tenant, name: String };
entity WorkRequest in [Tenant] { tenant: Tenant, creator: ServiceAccount };
""")
    (folder / "propeller.cedar").write_text("""
permit (principal is Human, action in [Action::"create",Action::"read"], resource is AppRule)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"create",Action::"read"], resource is Telemetry)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"read",Action::"update",Action::"manage_credentials"], resource is Device)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Device, action == Action::"publish", resource is Telemetry)
when { principal in resource.tenant.sensor };
permit (principal is Device, action == Action::"subscribe", resource is Telemetry)
when { principal in resource.tenant.observer };
permit (principal is ServiceAccount, action == Action::"subscribe", resource is Telemetry)
when { principal in resource.tenant.consumer };
permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };
permit (principal is ServiceAccount, action == Action::"read", resource is AppRule)
when { principal in resource.tenant.operator || principal in resource.tenant.reader || principal in resource.tenant.runner || principal in resource.tenant.scheduler };
permit (principal is ServiceAccount, action == Action::"update", resource is AppRule)
when { principal in resource.tenant.operator || principal in resource.tenant.writer };
permit (principal is ServiceAccount, action == Action::"create", resource is WorkRequest)
when { principal in resource.tenant.operator && resource.creator == principal };
permit (principal is ServiceAccount, action == Action::"read", resource is WorkRequest)
when { principal in resource.tenant.reader };
permit (principal is ServiceAccount, action in [Action::"create",Action::"read"], resource is Alarm)
when { principal in resource.tenant.writer };
""")
    subprocess.run([os.environ["PROTON_BIN"], "migrate", app, "--name", "authority"], check=True)
    return app


def exercise(work, control, control_admin, mqtt, mqtt5, manager, app_url, admin, telemetry, stream, db):
    tid, other = manager["tenant_id"], str(uuid.uuid4())
    tokens, subjects, tenants = {}, {}, []
    for number, tenant in enumerate((tid, other)):
        assert gql(app_url, admin, "($id:ID!,$name:String!){createTenant(input:{id:$id,name:$name}){id}}",
                   id=tenant, name=f"site-{number}")["id"] == tenant
        record = request(app_url, "/app/create", dict(tenant_id=tenant, model="AppRule", values={"name":"rule"}), admin, 201)["id"]
        read = dict(model="AppRule", record=record, action="read")
        update = dict(read, action="update")
        rules = [dict(op="admin", id=tenant, actor=update), dict(op="list", id=tenant, actor=read)]
        for op in ["edit", "activate", "pause", "retry", "cancel", "history"]:
            rules.append(dict(op=op, id="trigger", actor=read if op in ("history", "edit", "retry") else update))
        if not number:
            channel = request(app_url, "/app/create", dict(tenant_id=tid, model="Telemetry",
                              values={"name":"sensor"}), admin, 201)["id"]
        cfg = dict(id=tenant, checkerRole="checker", services=[], rules=rules)
        for role in (["checker", "operator"] if number else ["checker", "operator", "runner", "reader", "writer", "scheduler", "consumer"]):
            name = role + str(number)
            eid = entity(app_url, admin, tenant, role)
            subjects[name] = eid
            scopes = [dict(model="AppRule", action=op, tenantId=tenant, recordId=record)
                      for op in {"reader":["read"],"runner":["read"],"scheduler":["read"],"writer":["update"],
                                 "operator":["read","update"],"checker":[], "consumer":[]}[role]]
            if role in ("reader", "operator"):
                scopes.append(dict(model="WorkRequest", action="read" if role == "reader" else "create", tenantId=tenant))
            if role == "consumer":
                scopes.append(dict(model="Telemetry", action="subscribe", tenantId=tenant, recordId=channel))
            if role == "writer":
                scopes.extend(dict(model="Alarm", action=op, tenantId=tenant) for op in ["read", "create"])
            create = "($i:CreateAccessTokenInput!){createAccessToken(input:$i){credentialId token}}"
            args = dict(name=name, subjectId=eid, scoped=bool(scopes))
            if scopes:
                args["scopes"] = scopes
            tokens[name] = gql(app_url, admin, create, i=args)
            path = work / name
            path.write_text(tokens[name]["token"])
            account = dict(subject=eid, tokenFile=str(path))
            if role == "checker":
                cfg["checker"] = account
            elif role == "operator":
                if not number:
                    tokens["limited"] = gql(app_url, admin, create, i=dict(args, name="limited", scopes=scopes[:1]))
            else:
                cfg["services"].append(account)
        if not number:
            (work / "limited").write_text(tokens["limited"]["token"])
            pair = dict(actor=update, runAs=subjects["runner0"], principal=read)
            for key, origin in [("trigger", dict(schedule="daily")),
                                ("command", dict(source=dict(type="atom", binding="requests")))]:
                rules.extend([dict(pair, id=key, op="invoke", workers=["worker"], task="compute", **origin),
                              dict(pair, id=key, op="apply", template="output-v1", output="event",
                                   service=subjects["writer0"], permission=update)])
            rules.extend([dict(op="invoke", id="reading", workers=["worker"], task="compute",
                               source=dict(type="stream", binding="readings", channel=channel),
                               actor=dict(model="Telemetry", action="publish", record=channel),
                               runAs=subjects["runner0"], principal=read),
                          dict(op="consume", id="readings", service=subjects["consumer0"],
                               permission=dict(model="Telemetry", action="subscribe", record=channel)),
                          dict(op="configureSchedule", id="daily", actor=read),
                          dict(op="poll", id=tenant, service=subjects["scheduler0"], permission=read),
                          dict(op="readConfig", id="requests", service=subjects["reader0"], permission=read)])
        tenants.append(cfg)

    (work / "actor-id").write_text(subjects["operator0"])
    policy = work / "policy.json"
    policy.write_text(json.dumps(dict(atomURL=app_url, tenants=tenants)))
    # Original regression. The subject may update but the limited token may
    # only read. There can be no path from a read admission to an update effect.
    unsafe = json.loads(policy.read_text())
    invocation = next(r for r in unsafe["tenants"][0]["rules"] if r["op"] == "invoke")
    invocation["actor"]["action"] = "read"
    (work / "unsafe.json").write_text(json.dumps(unsafe))
    http = port()
    env = dict(PATH=os.environ["PATH"], HOME=str(work), MANAGER_TENANT_ID=tid, MANAGER_ENTITY_ID=manager["entity_id"],
               MANAGER_CHANNEL_ID=manager["channel_id"], MANAGER_API_KEY=manager["api_key"],
               MANAGER_MQTT_ADDRESS=f"tcp://127.0.0.1:{mqtt}", MANAGER_HTTP_HOST="127.0.0.1", MANAGER_HTTP_PORT=str(http),
               MANAGER_STORAGE_TYPE="postgres", MANAGER_DURABLE_EXECUTION="true", MANAGER_POSTGRES_HOST="127.0.0.1",
               MANAGER_POSTGRES_PORT=db["PGPORT"], MANAGER_POSTGRES_USER=db["PGUSER"],
               MANAGER_POSTGRES_PASS=db["PGPASSWORD"], MANAGER_POSTGRES_DB="manager")
    cmd = [os.environ["MANAGER_BIN"]]
    result = subprocess.run(cmd, cwd=work, env=env, capture_output=True, timeout=10)
    assert result.returncode and b"MANAGER_EXECUTION_AUTH_FILE" in result.stdout
    env["MANAGER_EXECUTION_AUTH_FILE"] = str(policy)
    with server(cmd, work, env, "manager.log", http):
        base = f"http://127.0.0.1:{http}"
        request(base, "/health")
        request(base, "/tasks", status=401)
        operator = tokens["operator0"]["token"]
        request(base, "/tasks", token=operator, extra={"X-User-ID":subjects["operator0"]}, status=401)
        request(base, "/tasks", token=tokens["operator1"]["token"], status=403)
        request(base, "/tasks", token=tokens["limited"]["token"], status=403)
        request(base, "/tasks", token=operator)
        print("PASS actual Manager startup gate, private admin, spoofing, tenant and token scope")

        group = dict(tenant_id=tid, writes=[dict(op="create", model="Alarm", values={"name": "forbidden"})])
        request(app_url, "/app/write", group, tokens["reader0"]["token"], status=403)
        # No AMQP envelope. The application records the authenticated creator
        # immutably. The scoped reader can recover that identity after loss.
        command = dict(tenant_id=tid, model="WorkRequest", values={"creator":subjects["operator0"]})
        request(app_url, "/app/create", command, tokens["limited"]["token"], status=403)
        forged = dict(command, values={"creator":subjects["runner0"]})
        request(app_url, "/app/create", forged, operator, status=403)
        request(app_url, "/app/create", command, operator, status=201)
        sensor = mqtt_account(app_url, admin, tid, "sensor","device")
        observer = mqtt_account(app_url, admin, tid, "observer", "device")
        topic = f"m/{tid}/c/{channel}/readings/temperature"
        control_topic = f"m/{tid}/c/{manager['channel_id']}/control/invoke"
        outsider = mqtt_account(control, control_admin, tid, "member","service")
        fixture.check(work, mqtt5, dict(manager, **sensor), revoked=True)
        fixture.check(work, mqtt5, dict(manager, **outsider), allowed=False)
        readings = [b'{"temperature":97}', b'{"temperature":98}']
        with mqtt_connect(telemetry, sensor) as dev, mqtt_connect(mqtt5, manager) as mgr, \
             mqtt_connect(telemetry, observer) as sub:
            flags, data = exchange(sub, 0x82, b"\0\1\0" + field(topic) + b"\0")
            assert flags == 0x90 and data[-1] == 0
            publish(dev, topic, readings[0], 1)
            publish(mgr, control_topic, b"control-only", 1)
            publish(dev, topic, readings[1], 2)
            for reading in readings:
                # Small QoS 0 MQTT 5 frames have a one-byte remaining length.
                header = sub.recv(2, socket.MSG_WAITALL)
                assert header[0] == 0x30 and header[1] < 128
                frame = sub.recv(header[1], socket.MSG_WAITALL)
                assert frame.startswith(field(topic)) and frame.endswith(reading)
        check_stream(work, stream, topic, readings, sensor["entity_id"])
        print("PASS application device denied control CONNECT, nonparticipant denied PUB/SUB, telemetry isolated")

        live = dict(os.environ, PROPELLER_AUTH_TEST_DIR=str(work),
                    PROPELLER_EXECUTION_TEST_DSN=f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{db['PGPORT']}/manager")
        live.pop("PROPELLER_AUTH_TEST_REVOKED", None)
        check = ["go", "test", "-count=1", "-run"]
        subprocess.run([*check, "^Test(LiveAuthority|ScheduleAuthorizationRecovery)$", "./pkg/execution/authz"],
                       env=live, cwd=fixture.ROOT, check=True, timeout=120)
        print("PASS scheduler defers checker outages and records a denied gap for a revoked runner")
        for subject in [subjects["operator0"], sensor["entity_id"]]:
            assert gql(app_url, admin, "($id:ID!){disableEntity(id:$id){id status}}",
                       id=subject)["status"] == "inactive"
        subprocess.run([*check, "^TestLiveAuthority$", "./pkg/execution/authz"],
                       env=dict(live, PROPELLER_AUTH_TEST_REVOKED="1"), cwd=fixture.ROOT, check=True, timeout=120)
        request(base, "/tasks", token=operator, status=401)
        alarms = request(app_url, "/app/list", dict(tenant_id=tid, model="Alarm"), tokens["writer0"]["token"])
        assert len(alarms["items"]) == 1
        assert gql(app_url, admin, "($id:ID!){revokeAccessToken(credentialId:$id)}",
                   id=tokens["writer0"]["credentialId"])
        request(app_url, "/app/write", group, tokens["writer0"]["token"], status=401)
        print("PASS scoped tokens for one actor, direct admission, retry and schedule scope")
        print("PASS immutable command creator, broker-verified publisher, revocation and service separation")

    log = (work / "manager.log").read_text()
    assert not any(item["token"] in log for item in tokens.values())


def test(work, http, mqtt, secret, db):
    control = f"http://127.0.0.1:{http}"
    subprocess.run([os.environ["CI_CLI"], "-a", control, "provision", "--without-proxy", "-f", work / "inventory.toml"],
                   env={"PROPELLER_ATOM_IDENTIFIER":"admin","PROPELLER_ATOM_SECRET":secret},
                   capture_output=True, check=True, timeout=90)
    manager = fixture.tomllib.loads((work / "inventory.toml.d/manager.toml").read_text())["manager"]
    control_admin = request(control, "/auth/login", dict(identifier="admin", secret=secret))["token"]
    config = yaml.safe_load((work / "flux.yaml").read_text())
    mqtt3 = int(config["server"]["mqtt"]["tcp"]["v3"]["addr"].split(":")[-1])
    for name in ("application", "manager"):
        subprocess.run([fixture.PG / "createdb", name], env=db, check=True)
    app_http, grpc, telemetry, stream = (port() for _ in range(4))
    app = schema(work)
    application_broker(work, grpc, telemetry, stream)
    env = dict(PATH=os.environ["PATH"], HOME=str(work))
    app_secret = secrets.token_urlsafe(32)
    atom = dict(env, ADMIN_SECRET=app_secret, ATOM_APP_DIR=str(app), ATOM_APP_STRICT="true",
        ATOM_HTTP_RATE_LIMIT_GRAPHQL="1000", ATOM_HTTP_RATE_LIMIT_AUTH_ROUTES="1000",
        ATOM_APP_WITHOUT="files", ATOM_BOOTSTRAP_FILE=str(app / "atom-bootstrap.yaml"),
        ATOM_KEY_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
        DATABASE_URL=f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{db['PGPORT']}/application",
        LISTEN_ADDR=f"127.0.0.1:{app_http}", GRPC_ADDR=f"127.0.0.1:{grpc}",
        ATOM_BROKER_AUTH_ENABLED="true", ATOM_BROKER_CREDENTIAL_KIND="shared_key",
        ATOM_BROKER_TOPIC_MODEL="Telemetry", ATOM_BROKER_TOPIC_TEMPLATE="m/{tenant}/c/{resource}/{subtopic}",
        ATOM_GRPC_TLS_CERT_PATH="atom-grpc-server.crt", ATOM_GRPC_TLS_KEY_PATH="atom-grpc-server.key",
        ATOM_GRPC_TLS_CLIENT_CA_PATH="ca.crt")
    with server([os.environ["ATOM_BIN"]], work, atom, "app.log", app_http), \
         server([os.environ["APPLICATION_FLUXMQ_BIN"], "-config", "application.yaml"], work, env, "app-flux.log", telemetry):
        url = f"http://127.0.0.1:{app_http}"
        admin = request(url, "/auth/login", dict(identifier="admin", secret=app_secret))["token"]
        exercise(work, control, control_admin, mqtt3, mqtt, manager, url, admin, telemetry, stream, db)


if __name__ == "__main__":
    os.umask(0o077)
    fixture.test = test
    with tempfile.TemporaryDirectory() as temp:
        fixture.main(Path(temp))
