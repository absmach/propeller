"""Run the synthetic action contract against disposable Atom V2 and PostgreSQL."""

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

spec = importlib.util.spec_from_file_location("authority", Path(__file__).with_name("test-execution-authority.py"))
auth = importlib.util.module_from_spec(spec)
spec.loader.exec_module(auth)
fixture = auth.fixture
DATA = fixture.ROOT / "pkg/execution/actions/testdata"


def schema(work):
    app = work / "app"
    shutil.copytree(fixture.ROOT / "docker/atom", app, ignore=shutil.ignore_patterns("migrations", "*.tests.toml"))
    folder = app / "schema"
    platform = folder / "platform.cedarschema"
    roles = ["checker", "operator", "runner", "writer"]
    platform.write_text(platform.read_text().replace("  propeller: Role,", "  propeller: Role,\n" +
                        "".join(f"  {role}: Role,\n" for role in roles)))
    for ext in ["cedar", "cedarschema"]:
        shutil.copyfile(DATA / f"actions.{ext}", folder / f"propeller.{ext}")
    subprocess.run([os.environ["PROTON_BIN"], "migrate", app, "--name", "actions"], check=True)
    return app


def exercise(work, url, admin, tenant, dsn):
    def seed(tid, name):
        assert auth.gql(url, admin, "($id:ID!,$name:String!){createTenant(input:{id:$id,name:$name}){id}}",
                        id=tid, name=name)["id"] == tid
        return auth.request(url, "/app/create", dict(tenant_id=tid, model="AppRule",
                            values=dict(enabled=True, threshold=90)), admin, 201)["id"]

    rule = seed(tenant, "site-a")
    foreign = seed(str(uuid.uuid4()), "site-b")
    state = auth.request(url, "/app/create", dict(tenant_id=tenant, model="AppState",
                         values=dict(enabled=True, marker="initial")), admin, 201)["id"]
    actor = auth.entity(url, admin, tenant, "operator")
    accounts = {}
    for role in ["checker", "runner", "writer"]:
        subject = auth.entity(url, admin, tenant, role)
        args = dict(name=role, subjectId=subject, scoped=role != "checker")
        if role != "checker":
            args["scopes"] = [dict(model="AppRule", action="read", tenantId=tenant, recordId=rule)]
        if role == "writer":
            for model in ["Alarm", "AlarmHistory", "PendingDelivery", "AppState"]:
                args["scopes"].extend(dict(model=model, action=op, tenantId=tenant)
                                      for op in ["read", "update" if model == "AppState" else "create"])
        token = auth.gql(url, admin, "($i:CreateAccessTokenInput!){createAccessToken(input:$i){credentialId token}}",
                         i=args)
        path = work / role
        path.write_text(token["token"])
        if role != "checker":
            (work / f"{role}-credential").write_text(token["credentialId"])
            rotated = auth.gql(url, admin, "($i:CreateAccessTokenInput!){createAccessToken(input:$i){token}}",
                               i=dict(args, name=f"rotated-{role}"))
            (work / f"rotated-{role}").write_text(rotated["token"])
        accounts[role] = dict(subject=subject, tokenFile=str(path))
    read = dict(model="AppRule", action="read", record=rule)
    runner = accounts["runner"]["subject"]
    pair = dict(id="rule-42", actor=read, principal=read, runAs=runner)
    rules = [dict(pair, op="invoke", task="compute", workers=["worker"]),
             dict(pair, op="apply", template="open-incident-v1", output="alarm-1",
                  service=accounts["writer"]["subject"], permission=read)]
    policy = dict(atomURL=url, tenants=[dict(id=tenant, rules=rules, checkerRole="checker",
                  checker=accounts["checker"], services=[accounts["runner"], accounts["writer"]])])
    (work / "policy.json").write_text(json.dumps(policy))
    (work / "admin").write_text(admin)
    (work / "fixture.json").write_text(json.dumps(dict(tenant=tenant, rule=rule, foreign=foreign, state=state,
                                          actor=actor, runner=runner, url=url)))
    live = dict(os.environ, PROPELLER_ACTION_TEST_DIR=str(work), PROPELLER_EXECUTION_TEST_DSN=dsn)
    subprocess.run(["go", "test", "-race", "-v", "-count=1", "-run", "^TestLiveActions$", "./pkg/execution/actions"],
                   env=live, cwd=fixture.ROOT, check=True, timeout=180)


def test(work, http, mqtt, secret, db):
    control = f"http://127.0.0.1:{http}"
    subprocess.run([os.environ["CI_CLI"], "-a", control, "provision", "--without-proxy", "-f", work / "inventory.toml"],
                   env={"PROPELLER_ATOM_IDENTIFIER": "admin", "PROPELLER_ATOM_SECRET": secret},
                   capture_output=True, check=True, timeout=90)
    tid = fixture.tomllib.loads((work / "inventory.toml").read_text())["tenant_id"]
    app = schema(work)
    for name in ["application", "manager"]:
        subprocess.run([fixture.PG / "createdb", name], env=db, check=True)
    base = f"postgres://propeller:{db['PGPASSWORD']}@127.0.0.1:{db['PGPORT']}/"
    port = fixture.port()
    password = secrets.token_urlsafe(32)
    env = dict(PATH=os.environ["PATH"], HOME=str(work), ADMIN_SECRET=password, ATOM_APP_DIR=str(app),
               ATOM_APP_STRICT="true", ATOM_HTTP_RATE_LIMIT_GRAPHQL="5000", ATOM_HTTP_RATE_LIMIT_AUTH_ROUTES="5000",
               ATOM_HTTP_RATE_LIMIT_ADMIN_ROUTES="5000", ATOM_APP_WITHOUT="files", ATOM_BOOTSTRAP_FILE=str(app / "atom-bootstrap.yaml"),
               ATOM_KEY_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
               DATABASE_URL=base+"application", LISTEN_ADDR=f"127.0.0.1:{port}", GRPC_ADDR=f"127.0.0.1:{fixture.port()}",
               ATOM_GRPC_TLS_CERT_PATH="atom-grpc-server.crt", ATOM_GRPC_TLS_KEY_PATH="atom-grpc-server.key",
               ATOM_GRPC_TLS_CLIENT_CA_PATH="ca.crt")
    with fixture.server([os.environ["ATOM_BIN"]], work, env, "application.log", port):
        url = f"http://127.0.0.1:{port}"
        admin = auth.request(url, "/auth/login", dict(identifier="admin", secret=password))["token"]
        exercise(work, url, admin, tid, base+"manager")


if __name__ == "__main__":
    os.umask(0o077)
    fixture.test = test
    with tempfile.TemporaryDirectory() as tmp:
        fixture.main(Path(tmp))
