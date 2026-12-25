"""Run with the same pinned binaries as test-execution-authority.py, minus MANAGER_BIN."""

import importlib.util
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import tempfile
import time
import uuid

import pika
import yaml

spec = importlib.util.spec_from_file_location("authority", Path(__file__).with_name("test-execution-authority.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)
gap = os.getenv("STREAM_RETENTION_TEST") == "1"


def source(work, url, admin, tenant, stream):
    assert fixture.gql(url, admin, "($id:ID!){createTenant(input:{id:$id,name:\"stream\"}){id}}",
                       id=tenant)["id"] == tenant

    def create(model):
        return fixture.request(url, "/app/create", dict(tenant_id=tenant, model=model,
                               values={"name": "fixture"}), admin, 201)["id"]

    channel, rule = create("Telemetry"), create("AppRule")

    def account(role, permission=None):
        subject = fixture.entity(url, admin, tenant, role)
        args = dict(name=role, subjectId=subject, scoped=bool(permission))
        if permission:
            args["scopes"] = [dict(tenantId=tenant, model=permission["model"],
                                   action=permission["action"], recordId=permission["record"])]
        token = fixture.gql(url, admin, "($i:CreateAccessTokenInput!){createAccessToken(input:$i){token}}", i=args)
        (work / role).write_text(token["token"])
        return dict(subject=subject, tokenFile=str(work / role))

    read = dict(model="AppRule", record=rule, action="read")
    subscribe = dict(model="Telemetry", record=channel, action="subscribe")
    runner, consumer = account("runner", read), account("consumer", subscribe)
    binding = dict(type="stream", binding="readings", channel=channel)
    rules = [dict(op="invoke", id="reading", workers=["worker"], task="compute", source=binding,
                  actor=dict(subscribe, action="publish"), runAs=runner["subject"], principal=read),
             dict(op="consume", id="readings", service=consumer["subject"], permission=subscribe)]
    policy = dict(id=tenant, checkerRole="checker", checker=account("checker"),
                  services=[runner, consumer], rules=rules)
    (work / "policy.json").write_text(json.dumps(dict(atomURL=url, tenants=[policy])))
    sensor = fixture.mqtt_account(url, admin, tenant, "sensor", "device")
    cfg = dict(mode="live", address=f"127.0.0.1:{stream}", service="reader", caFile="ca.crt",
               certFile="reader.crt", keyFile="reader.key", secretFile="reader.secret", streamId=str(uuid.uuid4()),
               queue="readings", group="integration", startOffset=0, tenant=tenant, binding="readings",
               channel=channel, subtopic="readings/test", publishers=[sensor["entity_id"]],
               batchSize=16, maxBytes=1024, maxFanOut=4, maxPending=100, retries=2)
    (work / "source.json").write_text(json.dumps(cfg))
    (work / "principal").write_text(runner["subject"])
    return sensor, f"m/{tenant}/c/{channel}/readings/test"


def exercise(work, _control, _admin, _mqtt3, _mqtt5, manager, url, admin, mqtt, stream, db):
    tenant = manager["tenant_id"]
    sensor, topic = source(work, url, admin, tenant, stream)
    env = dict(os.environ, PROPELLER_STREAM_TEST_DIR=str(work),
               PROPELLER_EXECUTION_TEST_DSN=f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{db['PGPORT']}/manager")

    def check():
        subprocess.run(["go", "test", "-race", "-count=1", "-v", "-run", "^TestFluxMQ$", "./manager/streamsource"],
                       env=env, cwd=fixture.fixture.ROOT, check=True, timeout=120)

    if gap:
        with fixture.mqtt_connect(mqtt, sensor) as dev:
            for mid in range(1, 129):
                fixture.publish(dev, topic, os.urandom(512 * 1024), mid)
            fixture.publish(dev, topic, b"next segment", 129)
        print("Waiting for whole-segment eviction at the pinned five-minute interval", flush=True)
        time.sleep(307)
        check()
        return

    observer = fixture.mqtt_account(url, admin, tenant, "observer", "device")
    tls = ssl.create_default_context(cafile=str(work / "ca.crt"))
    tls.load_cert_chain(work / "original.crt", work / "original.key")
    params = pika.ConnectionParameters("127.0.0.1", stream, ssl_options=pika.SSLOptions(tls, "127.0.0.1"),
        credentials=pika.PlainCredentials("original", (work / "original.secret").read_text()), heartbeat=120)
    with fixture.mqtt_connect(mqtt, sensor) as dev, fixture.mqtt_connect(mqtt, observer) as sub, \
         pika.BlockingConnection(params) as conn:
        flags, data = fixture.exchange(sub, 0x82, b"\0\1\0" + fixture.field(topic) + b"\0")
        assert flags == 0x90 and data[-1] == 0
        ch = conn.channel()
        original = ch.consume("$queue/readings", inactivity_timeout=10, arguments={
            "x-consumer-group": "original", "x-stream-offset": 0, "x-auto-commit": False})

        def telemetry(mid, body):
            fixture.publish(dev, topic, body, mid)
            header = sub.recv(2, socket.MSG_WAITALL)
            assert header[0] == 0x30 and header[1] < 128
            frame = sub.recv(header[1], socket.MSG_WAITALL)
            assert frame.startswith(fixture.field(topic)) and frame.endswith(body)

        def consume(offset, body):
            method, props, received = next(original)
            assert method and received == body and props.headers["x-stream-offset"] == offset
            ch.basic_ack(method.delivery_tag)

        first, last = b'{"temperature":97,"unit":"C"}', b'{"temperature":98,"unit":"C"}'
        telemetry(1, first)
        consume(0, first)
        telemetry(2, b"invalid")
        fixture.publish(dev, topic.split("/readings")[0] + "/control/manager/start", b"control", 3)
        telemetry(4, last)
        check()
        consume(1, b"invalid")
        consume(2, b"control")
        consume(3, last)
        telemetry(5, b"after")
        consume(4, b"after")
        ch.cancel()
        print("PASS original stream group resumes at 1, ordinary MQTT delivery before and after Manager restart")


def configure_queue(work, grpc, mqtt, stream):
    application_broker(work, grpc, mqtt, stream)
    path = work / "application.yaml"
    cfg = yaml.safe_load(path.read_text())
    if gap:
        cfg["queues"][-1]["retention"] = dict(max_age="24h", max_length_messages=1)
    else:
        for name in ("original", "comparison"):
            san = f"spiffe://test.local/{name}"
            (work / "ext").write_text(f"subjectAltName=URI:{san}\n")
            for line in [f"req -new -newkey rsa:2048 -nodes -keyout {name}.key -out {name}.csr -subj /CN={name}",
                         f"x509 -req -in {name}.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out {name}.crt -extfile ext -days 1"]:
                subprocess.run(["openssl"] + line.split(), cwd=work, stderr=subprocess.DEVNULL, check=True)
            secret = work / f"{name}.secret"
            secret.write_text(secrets.token_hex(32))
            cfg["auth"]["local_principals"].append(dict(role="service", name=name,
                certificate_uri_san=san, current_secret_file=str(secret), permissions=dict(subscribe=["readings"], publish=[])))
    path.write_text(yaml.safe_dump(cfg))


if __name__ == "__main__":
    os.umask(0o077)
    application_broker = fixture.application_broker
    fixture.application_broker = configure_queue
    fixture.exercise = exercise
    fixture.fixture.test = fixture.test
    with tempfile.TemporaryDirectory() as tmp:
        fixture.fixture.main(Path(tmp))
