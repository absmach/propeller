"""Bring up the private alarm fixture using the same Atom/FluxMQ fixtures as CI."""

import importlib.util
import json
import os
import secrets
import subprocess
import sys
import tempfile
import uuid
from contextlib import contextmanager
from pathlib import Path

import yaml

CI = Path(__file__).resolve().parent
sys.path.insert(0, str(CI.parents[1] / "examples/event-execution/alarms"))


def load(name):
    spec = importlib.util.spec_from_file_location(name, CI / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


rabbit = load("test-atom-source")
auth, fixture = rabbit.auth, rabbit.fixture
broker, server = auth.application_broker, fixture.server


def configure_broker(work, grpc, mqtt, stream):
    broker(work, grpc, mqtt, stream)
    inventory = fixture.tomllib.loads((work / "inventory.toml").read_text())
    tenants = {"north": inventory["tenant_id"], "south": str(uuid.uuid4())}
    (work / "tenants.json").write_text(json.dumps(tenants))
    path = work / "application.yaml"
    cfg = yaml.safe_load(path.read_text())
    cfg["queues"].pop()  # Replace the authority test's wildcard stream.
    cfg["auth"]["local_principals"] = []
    for name, tenant in tenants.items():
        cfg["queues"].append(
            dict(
                name=name,
                topics=[f"m/{tenant}/c/+/#"],
                type="stream",
                retention=dict(max_age="24h", max_length_bytes=10485760),
            )
        )
        for purpose in ("live", "store", "legacy", "shadow"):
            if name == "south" and purpose in ("legacy", "shadow"):
                continue
            label = f"{name}-{purpose}"
            san = f"spiffe://test.local/{label}"
            (work / "ext").write_text(f"subjectAltName=URI:{san}\n")
            for args in [
                f"req -new -newkey rsa:2048 -nodes -keyout {label}.key -out {label}.csr -subj /CN={label}",
                f"x509 -req -in {label}.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out {label}.crt -extfile ext -days 1",
            ]:
                subprocess.run(["openssl", *args.split()], cwd=work, stderr=subprocess.DEVNULL, check=True)
            secret = work / f"{label}.secret"
            secret.write_text(secrets.token_hex(32))
            cfg["auth"]["local_principals"].append(
                dict(
                    role="service",
                    name=label,
                    certificate_uri_san=san,
                    current_secret_file=str(secret),
                    permissions=dict(subscribe=[name], publish=[]),
                )
            )
    path.write_text(yaml.safe_dump(cfg))


def run(work, publisher):
    from app import schema
    from exercise import journey

    @contextmanager
    def launch(command, directory, env, log, listen):
        if log == "app.log":
            env = dict(
                env,
                ATOM_HTTP_RATE_LIMIT_ADMIN_ROUTES="20000",
                ATOM_HTTP_RATE_LIMIT_GRAPHQL="20000",
                ATOM_EVENTS_AMQP_URL=publisher,
                ATOM_EVENTS_AMQP_EXCHANGE="fixture",
                ATOM_EVENTS_AMQP_ROUTING_KEY="atom.change",
                ATOM_EVENTS_OUTBOX_POLL_INTERVAL_SECS="1",
            )
        if log == "pg.log":
            command = [*command, "-c", "track_commit_timestamp=on", "-c", "shared_preload_libraries=pg_stat_statements"]
        with server(command, directory, env, log, listen):
            yield

    auth.server = fixture.server = launch
    auth.schema = lambda directory: schema(auth, directory)
    auth.application_broker = configure_broker
    auth.exercise = lambda *args: journey(auth, *args)
    fixture.test = auth.test
    fixture.main(work)


if __name__ == "__main__":
    os.umask(0o077)
    rabbit.exercise = run
    with tempfile.TemporaryDirectory() as temp:
        rabbit.run(Path(temp))
