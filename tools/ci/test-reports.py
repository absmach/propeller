"""Reuse the alarm fixture's RabbitMQ, mTLS Proplet and resource sampler."""

import base64
import importlib.util
import json
import os
import secrets
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import ExitStack
from pathlib import Path

from pika.exceptions import AMQPConnectionError

ci = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("alarms", ci / "test-alarms.py")
alarms = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alarms)
auth, fixture = alarms.auth, alarms.fixture
sys.path.insert(0, str(fixture.ROOT / "examples/event-execution/reports"))

from exercise import deploy
from measure import Resources
from provision import configure, provision, schema


def run(work, publisher):
    pg, http, grpc = (fixture.port() for _ in range(3))
    env = {"HOME": str(work), "PATH": os.environ["PATH"]}
    password, secret = secrets.token_hex(24), secrets.token_urlsafe(32)
    (work / "pgpass").write_text(password + "\n")
    pg_bin = fixture.PG
    subprocess.run(
        [
            pg_bin / "initdb",
            "-D",
            "pg",
            "--locale=C",
            "-E",
            "UTF8",
            "-U",
            "propeller",
            "--auth=scram-sha-256",
            "--pwfile=pgpass",
        ],
        cwd=work,
        env=env,
        check=True,
        stdout=subprocess.DEVNULL,
    )
    dsn = f"postgres://propeller:{password}@127.0.0.1:{pg}/"
    app = schema(work, fixture.ROOT)
    atom = dict(
        env,
        ADMIN_SECRET=secret,
        ATOM_APP_DIR=str(app),
        ATOM_APP_STRICT="true",
        ATOM_APP_WITHOUT="files",
        ATOM_HTTP_RATE_LIMIT_ADMIN_ROUTES="20000",
        ATOM_HTTP_RATE_LIMIT_GRAPHQL="20000",
        ATOM_HTTP_RATE_LIMIT_AUTH_ROUTES="20000",
        ATOM_BOOTSTRAP_FILE=str(app / "atom-bootstrap.yaml"),
        ATOM_KEY_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
        DATABASE_URL=dsn + "postgres",
        LISTEN_ADDR=f"127.0.0.1:{http}",
        GRPC_ADDR=f"127.0.0.1:{grpc}",
        ATOM_EVENTS_AMQP_URL=publisher,
        ATOM_EVENTS_AMQP_EXCHANGE="fixture",
        ATOM_EVENTS_AMQP_ROUTING_KEY="atom.change",
        ATOM_EVENTS_OUTBOX_POLL_INTERVAL_SECS="1",
    )
    with ExitStack() as stack:
        stack.enter_context(
            fixture.server(
                [pg_bin / "postgres", "-D", "pg", "-p", str(pg), "-h", "127.0.0.1", "-k", ""], work, env, "pg.log", pg
            )
        )
        subprocess.run(
            [pg_bin / "createdb", "manager"],
            check=True,
            env=dict(env, PGHOST="127.0.0.1", PGPORT=str(pg), PGUSER="propeller", PGPASSWORD=password),
        )
        stack.enter_context(fixture.server([os.environ["ATOM_BIN"]], work, atom, "atom.log", http))
        site = provision(auth, work, f"http://127.0.0.1:{http}", secret)
        configure(site, deploy(site, stack))
        resources = Resources()
        watcher = threading.Thread(target=resources.watch)
        watcher.start()
        start = time.monotonic()
        try:
            subprocess.run(
                [os.environ["REPORT_TEST"], "-test.v", "-test.run=^TestReports$", "-test.timeout=180s"],
                cwd=ci.parents[1] / "examples/event-execution/reports",
                check=True,
                timeout=195,
                env=dict(env, REPORT_DIR=str(work), REPORT_DSN=dsn + "manager", TMPDIR=str(work)),
            )
        finally:
            resources.stop.set()
            watcher.join()
        print(
            "MEASURE",
            json.dumps({"seconds": round(time.monotonic() - start, 2), "peakMiB": round(resources.peak / 2**20, 1)}),
        )


if __name__ == "__main__":
    os.umask(0o077)
    if not __debug__:
        raise RuntimeError("Python assertions must be enabled")
    alarms.rabbit.exercise = run
    # On a busy host the container may still be starting when pika exhausts
    # its connection budget. Retry only the disposable broker bootstrap once.
    for attempt in range(2):
        try:
            with tempfile.TemporaryDirectory() as directory:
                alarms.rabbit.run(Path(directory))
            break
        except AMQPConnectionError:
            if attempt:
                raise
            print("RabbitMQ unavailable at startup, retrying with a fresh fixture", file=sys.stderr)
