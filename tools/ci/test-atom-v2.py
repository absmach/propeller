"""Isolated integration test. Requires ATOM_BIN, FLUXMQ_BIN, PostgreSQL and build/cli."""

import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import socket
import struct
import subprocess
import tempfile
import time
import urllib.request
import uuid
from contextlib import contextmanager

try:
    import tomllib
except ImportError:
    import tomli as tomllib

ROOT = Path(__file__).resolve().parents[2]
PG = Path(os.getenv("PG_BIN") or subprocess.check_output(["pg_config", "--bindir"], text=True).strip())
CLI = ROOT / "build/cli"
PORTS = set()


def port():
    while True:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            n = sock.getsockname()[1]
        if n not in PORTS:
            PORTS.add(n)
            return n


@contextmanager
def server(command, work, env, name, listen):
    with (work / name).open("wb") as log:
        process = subprocess.Popen(command, cwd=work, env=env, stdout=log, stderr=log)
        try:
            for _ in range(300):
                if process.poll() is not None:
                    raise RuntimeError(f"{name} exited during startup")
                try:
                    socket.create_connection(("127.0.0.1", listen), 0.5).close()
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                raise RuntimeError(f"{name} startup timed out")
            yield
        finally:
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=40)


def field(text):
    data = text.encode()
    return struct.pack(">H", len(data)) + data


def exchange(sock, flags, body):
    # MQTT 5 lets us distinguish a topic denial (0x87) from a failed CONNECT.
    size = bytearray()
    n = len(body)
    while n >= 128:
        size.append(n % 128 + 128)
        n //= 128
    size.append(n)
    sock.sendall(bytes([flags]) + size + body)
    header = sock.recv(1)
    if not header:
        return None, None
    n = 0
    for shift in range(0, 28, 7):
        byte = sock.recv(1)[0]
        n |= (byte & 127) << shift
        if byte < 128:
            break
    data = sock.recv(n, socket.MSG_WAITALL)
    assert len(data) == n
    return header[0], data


def check(work, mqtt, config, allowed=True, revoked=False):
    topic = f"m/{config['tenant_id']}/c/{config['channel_id']}"
    client = str(uuid.uuid4())
    with socket.create_connection(("127.0.0.1", mqtt), 15) as sock:
        connect = field("MQTT") + bytes([5, 194, 0, 30, 0]) + field(client)
        connect += field(config["entity_id"]) + field(config["api_key"])
        flags, data = exchange(sock, 0x10, connect)
        if revoked:
            # FluxMQ v1 closes without a CONNACK. Require the matching negative
            # auth callout as well so an unavailable broker can never pass.
            assert flags is None or (flags == 0x20 and data[1] in (0x86, 0x87))
            assert any("auth_callout_authenticate" in line and client in line
                       and "authenticated=false" in line and "status=ok" in line
                       for line in (work / "flux.log").read_text().splitlines())
            return
        assert flags == 0x20 and data[1] == 0, "expected successful CONNECT"
        # Publish before subscribing so a matching message cannot mask PUBACK.
        flags, data = exchange(sock, 0x32, field(topic + "/control/probe") + b"\0\2\0probe")
        assert flags == 0x40 and data[2] == (0 if allowed else 0x87), "PUBACK"
        flags, data = exchange(sock, 0x82, b"\0\1\0" + field(topic + "/#") + b"\1")
        assert flags == 0x90 and data[-1] == (1 if allowed else 0x87), "SUBACK"


def test(work, http, mqtt, secret, db):
    inventory = work / "config.toml"
    directory = work / "config.toml.d"
    url = f"http://127.0.0.1:{http}"
    env = {"PROPELLER_ATOM_IDENTIFIER": "admin", "PROPELLER_ATOM_SECRET": secret}

    def provision(*args, refused=False):
        result = subprocess.run([os.getenv("CI_CLI", CLI), "-a", url, "provision",
                                 "-f", inventory, *args], env=env, capture_output=True,
                                text=True, timeout=90)
        assert (result.returncode != 0) == refused, f"unexpected outcome for provision {args}"
        assert secret not in result.stdout + result.stderr
        for file in directory.glob("*.toml"):
            info = tomllib.loads(file.read_text())
            assert len(info) == 1 and file.stat().st_mode & 0o777 == 0o600
            key = next(iter(info.values()))["api_key"]
            for value in [secret, key]:
                assert value and value not in result.stdout + result.stderr + inventory.read_text()

    def credentials(slot):
        return tomllib.loads((directory / f"{slot}.toml").read_text())[slot.split("-")[0]]

    def count(table):
        return int(subprocess.check_output([PG / "psql", "-XAt", "-c",
                   f"SELECT count(*) FROM {table}"], env=db))

    provision("--without-proxy")
    assert not (directory / "proxy.toml").exists()
    provision("add-proxy")
    provision("add-proplets", "--total", "2")
    before = inventory.read_text()
    state = tomllib.loads(before)
    assert len(state["components"]) == 4
    accounts = {c["label"]: credentials(c["label"]) for c in state["components"]}
    assert len({c["api_key"] for c in accounts.values()}) == 4
    assert len({c["entity_id"] for c in accounts.values()}) == 4
    assert count("propeller_channel") == 1 and count("propeller_channel_participants") == 4
    # Rewind the journal to simulate loss of the appCreate and key replies.
    lost = before.replace(state["channel_id"], "").replace(state["components"][-1]["credential_id"], "")

    def interrupted(text, phase, password):
        digest = hashlib.sha256(password.encode()).digest()
        fingerprint = base64.urlsafe_b64encode(digest).decode().rstrip("=")
        intent = f'phase = "{phase}"\n  issue_hash = "{fingerprint}"'
        return intent.join(text.rsplit('phase = "ready"', 1))

    inventory.write_text(interrupted(lost, "pending", accounts["proplet-2"]["api_key"]))
    (directory / "proplet-2.toml").unlink()
    provision()
    provision("add-proxy")
    provision("add-proplets", "--total", "2")
    assert inventory.read_text() == before
    assert count("propeller_channel") == 1 and count("propeller_channel_participants") == 4
    for name, account in accounts.items():
        assert credentials(name) == account
        check(work, mqtt, account)
    print("PASS fresh deployment, additions, lost replies and idempotent reruns")

    def post(path, body, token=None):
        req = urllib.request.Request(url + path, data=json.dumps(body).encode(),
                                     headers={"Content-Type": "application/json"})
        if token:
            req.add_header("Authorization", "Bearer " + token)
        with urllib.request.urlopen(req, timeout=15) as response:
            return json.load(response)

    token = post("/auth/login", {"identifier": "admin", "secret": secret})["token"]
    member = {"tenant_id": state["tenant_id"], "model": "PropellerChannel",
              "id": state["channel_id"], "field": "participants",
              "member": accounts["proxy"]["entity_id"], "remove": True}
    query = "mutation($i:JSON!){appMembers(input:$i)}"
    assert post("/graphql", {"query": query, "variables": {"i": member}}, token)["data"]["appMembers"]
    check(work, mqtt, accounts["proxy"], allowed=False)
    provision(refused=True)
    provision("rotate", "proxy", refused=True)
    assert inventory.read_text() == before
    assert credentials("proxy") == accounts["proxy"]
    assert count("propeller_channel_participants") == 3
    check(work, mqtt, accounts["proxy"], allowed=False)
    print("PASS removed access blocks verification and rotation without restoring grants")

    # An unrelated key must never be adopted, even by a resumed rotation.
    worker = accounts["proplet-2"]["entity_id"]

    def extra_key():
        create = 'mutation($id:ID!){createSharedKey(entityId:$id,input:{description:"other"}){credentialId}}'
        data = post("/graphql", {"query": create, "variables": {"id": worker}}, token)
        return data["data"]["createSharedKey"]["credentialId"]

    def remove_extra(key_id):
        revoke = 'mutation($id:ID!,$cid:ID!){revokeCredential(entityId:$id,credentialId:$cid)}'
        data = post("/graphql", {"query": revoke, "variables": {"id": worker, "cid": key_id}}, token)
        assert data["data"]["revokeCredential"]

    # Resume an incomplete enrollment with an extra key and a previously
    # committed grant. Neither credential may reach the control channel.
    other = extra_key()
    enrolling = before.replace(state["components"][-1]["credential_id"], "")
    inventory.write_text(interrupted(enrolling, "pending", accounts["proplet-2"]["api_key"]))
    provision(refused=True)
    assert not (directory / "proplet-2.toml").exists()
    assert count("propeller_channel_participants") == 2
    check(work, mqtt, accounts["proplet-2"], allowed=False)
    remove_extra(other)
    provision()
    assert inventory.read_text() == before
    check(work, mqtt, accounts["proplet-2"])
    print("PASS incomplete enrollment removes access until credential drift is resolved")

    other = extra_key()
    provision("rotate", "proplet-2", refused=True)
    assert inventory.read_text() == before
    inventory.write_text(interrupted(before, "rotate", secrets.token_urlsafe(32)))
    provision(refused=True)
    assert credentials("proplet-2") == accounts["proplet-2"]
    remove_extra(other)
    # A still-unconfirmed create must not automatically mint another key.
    provision(refused=True)
    # The one-slot recovery must leave another pending operation untouched.
    pending_manager = inventory.read_text().replace('phase = "ready"', 'phase = "revoke"', 1)
    inventory.write_text(pending_manager)
    provision("--retry-issuance", "proplet-2")
    manager_slot = tomllib.loads(inventory.read_text())["components"][0]
    assert manager_slot["label"] == "manager" and manager_slot["phase"] == "revoke"
    assert credentials("manager") == accounts["manager"]
    check(work, mqtt, accounts["manager"])
    current = credentials("proplet-2")
    # Rewind after revoking the old credential but before saving ready.
    inventory.write_text(interrupted(before, "rotate", current["api_key"]))
    provision("rotate", "proplet-2")
    assert credentials("proplet-2") == current
    assert current["api_key"] != accounts["proplet-2"]["api_key"]
    check(work, mqtt, accounts["proplet-2"], revoked=True)
    check(work, mqtt, current)
    other = extra_key()
    provision("revoke", "proplet-2", refused=True)
    assert tomllib.loads(inventory.read_text())["components"][-1]["phase"] == "revoke"
    assert count("propeller_channel_participants") == 2
    provision("revoke", "proplet-2", refused=True)
    remove_extra(other)
    provision("revoke", "proplet-2")
    provision("revoke", "proplet-2")
    provision(refused=True)  # The Proxy is still unassigned.
    member["remove"] = False
    assert post("/graphql", {"query": query, "variables": {"i": member}}, token)["data"]["appMembers"]
    provision()
    print("PASS unexpected credential, interrupted issuance and revocation drift")
    assert not (directory / "proplet-2.toml").exists()
    check(work, mqtt, current, revoked=True)
    assert count("propeller_channel_participants") == 3
    for name in ["manager", "proplet-1", "proxy"]:
        assert credentials(name) == accounts[name]
        check(work, mqtt, accounts[name])
    print("PASS selective rotation and revocation on fresh connections")

    # A removed assignment must not strand an interrupted rotation. Model
    # lost replies both before and after the old credential was retired.
    for number in [3, 4, 5]:
        label = f"proplet-{number}"
        provision("add-proplets", "--total", str(number))
        original = credentials(label)
        worker = original["entity_id"]
        checkpoint = inventory.read_text()
        slot = tomllib.loads(checkpoint)["components"][-1]
        assert slot["label"] == label
        replacement = secrets.token_urlsafe(32)
        create = "mutation($id:ID!,$key:String!){createSharedKey(entityId:$id,input:{key:$key}){credentialId}}"
        issued = post("/graphql", {"query": create, "variables": {"id": worker, "key": replacement}}, token)
        replacement_id = issued["data"]["createSharedKey"]["credentialId"]
        inventory.write_text(interrupted(checkpoint, "rotate", replacement))
        member.update(member=worker, remove=True)
        assert post("/graphql", {"query": query, "variables": {"i": member}}, token)["data"]["appMembers"]
        if number >= 4:
            remove_extra(slot["credential_id"])
        if number == 5:
            remove_extra(replacement_id)
        provision("rotate", label, refused=True)
        provision("revoke", label)
        assert tomllib.loads(inventory.read_text())["components"][-1]["phase"] == "revoked"
        assert not (directory / f"{label}.toml").exists()
        check(work, mqtt, original, revoked=True)
        check(work, mqtt, dict(original, api_key=replacement), revoked=True)
    assert count("propeller_channel_participants") == 3
    print("PASS interrupted rotation can retire without regranting access or blocking additions")

    disable = "mutation($id:ID!){disableEntity(id:$id){id status}}"
    for number in [6, 7]:
        label = f"proplet-{number}"
        provision("add-proplets", "--total", str(number))
        original = credentials(label)
        worker = original["entity_id"]
        checkpoint = inventory.read_text()
        slot = tomllib.loads(checkpoint)["components"][-1]
        if number == 7:
            replacement = secrets.token_urlsafe(32)
            issued = post("/graphql", {"query": create, "variables": {"id": worker, "key": replacement}}, token)
            replacement_id = issued["data"]["createSharedKey"]["credentialId"]
            checkpoint = interrupted(checkpoint, "rotate", replacement)
            inventory.write_text(checkpoint)
        result = post("/graphql", {"query": disable, "variables": {"id": worker}}, token)
        assert result["data"]["disableEntity"] == {"id": worker, "status": "inactive"}
        provision("rotate", label, refused=True)
        assert credentials(label) == original
        inventory.write_text(checkpoint.replace(slot["name"], "wrong-account"))
        provision("revoke", label, refused=True)
        assert credentials(label) == original and count("propeller_channel_participants") == 4
        inventory.write_text(checkpoint)
        if number == 7:
            # Atom will not reveal a disabled service's unconfirmed replacement.
            provision("revoke", label, refused=True)
            assert count("propeller_channel_participants") == 3
            remove_extra(replacement_id)
        provision("revoke", label)
        assert tomllib.loads(inventory.read_text())["components"][-1]["phase"] == "revoked"
        assert not (directory / f"{label}.toml").exists()
        assert count("propeller_channel_participants") == 3
    provision("add-proplets", "--total", "8")
    provision()
    check(work, mqtt, credentials("proplet-8"))
    print("PASS disabled services retire after verified cleanup and allow replacements")

    record = {"tenant_id": state["tenant_id"], "model": "PropellerChannel", "id": state["channel_id"]}
    delete = "mutation($i:JSON!){appDelete(input:$i)}"
    assert post("/graphql", {"query": delete, "variables": {"i": record}}, token)["data"]["appDelete"]
    assert count("propeller_channel") == count("propeller_channel_participants") == 0
    print("PASS app record cleanup removes its assignments")


def main(work):
    if not __debug__:
        raise RuntimeError("test assertions require Python without -O")
    atom, flux = (Path(os.environ[k]).resolve() for k in ("ATOM_BIN", "FLUXMQ_BIN"))
    http, grpc, pg, mqtt = (port() for _ in range(4))
    secret = secrets.token_urlsafe(32)
    # No inherited Atom config, notification services or database settings.
    env = {"PATH": os.environ["PATH"], "HOME": str(work)}
    db = dict(env, PGHOST="127.0.0.1", PGPORT=str(pg), PGUSER="propeller",
              PGPASSWORD=secrets.token_hex(24), PGDATABASE="postgres")
    (work / "pgpass").write_text(db["PGPASSWORD"] + "\n")
    subprocess.run([PG / "initdb", "-D", "pg", "--locale=C", "-E", "UTF8", "-U",
                    db["PGUSER"], "--auth=scram-sha-256", "--pwfile=pgpass"],
                   cwd=work, env=env, check=True, stdout=subprocess.DEVNULL)
    subprocess.run(["make", "-s", "-C", ROOT / "docker/ssl", f"CRT_LOCATION={work}",
                    "ca", "atom_grpc_certs"], check=True, stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL)
    app = ROOT / "docker/atom"
    atom_env = dict(env, ADMIN_SECRET=secret, ATOM_APP_DIR=str(app), ATOM_APP_STRICT="true",
                    # This isolated fixture exercises many complete operator sessions in a minute.
                    ATOM_HTTP_RATE_LIMIT_GRAPHQL="1000", ATOM_HTTP_RATE_LIMIT_AUTH_ROUTES="100",
                    ATOM_APP_WITHOUT="files", ATOM_BOOTSTRAP_FILE=str(app / "atom-bootstrap.yaml"),
                    ATOM_KEY_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
                    DATABASE_URL=f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{pg}/postgres",
                    LISTEN_ADDR=f"127.0.0.1:{http}", GRPC_ADDR=f"127.0.0.1:{grpc}",
                    ATOM_BROKER_AUTH_ENABLED="true", ATOM_BROKER_CREDENTIAL_KIND="shared_key",
                    ATOM_BROKER_TOPIC_MODEL="PropellerChannel",
                    ATOM_BROKER_TOPIC_TEMPLATE="m/{tenant}/c/{resource}/{subtopic}",
                    ATOM_GRPC_TLS_CERT_PATH="atom-grpc-server.crt",
                    ATOM_GRPC_TLS_KEY_PATH="atom-grpc-server.key", ATOM_GRPC_TLS_CLIENT_CA_PATH="ca.crt")
    config = (ROOT / "docker/fluxmq/node1.yaml").read_text()
    config = config.replace("server:\n", 'server:\n  admin_api_addr: "0.0.0.0:8082"\n', 1)
    config = re.sub(r"0\.0\.0\.0:(\d+)", lambda m: "127.0.0.1:" + str(
        mqtt if m[1] == "1884" else port()), config)
    config = config.replace("/etc/fluxmq/certs/", str(work) + "/").replace(
        "/tmp/fluxmq/data", str(work / "data")).replace("https://atom:8081", f"https://localhost:{grpc}")
    (work / "flux.yaml").write_text(config)
    with server([PG / "postgres", "-D", "pg", "-p", str(pg), "-h", "127.0.0.1",
                 "-k", work], work, env, "pg.log", pg), \
         server([atom], work, atom_env, "atom.log", http), \
         server([flux, "-config", "flux.yaml"], work, env, "flux.log", mqtt):
        test(work, http, mqtt, secret, db)


if __name__ == "__main__":
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        main(Path(tmp))
