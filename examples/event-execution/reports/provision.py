"""Synthetic report application, reviewed deployment and scoped identities."""

import hashlib
import json
import os
import shutil
import subprocess
import uuid
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace

from wasmtime import wat2wasm

HERE = Path(__file__).parent
START = "2026-01-01T08:00:00Z"
LARGE = "2026-01-03T08:00:00Z"


def schema(work, root):
    app = work / "app"
    shutil.copytree(root / "docker/atom", app, ignore=shutil.ignore_patterns("migrations", "*.tests.toml"))
    folder = app / "schema"
    platform = folder / "platform.cedarschema"
    roles = "checker reader runner writer scheduler requester recipient controller meter"
    platform.write_text(
        platform.read_text().replace("  propeller: Role,", "\n".join(f"  {role}: Role," for role in roles.split()))
    )
    for ext in ("cedar", "cedarschema"):
        shutil.copyfile(HERE / f"reports.{ext}", folder / f"propeller.{ext}")
    subprocess.run([os.environ["PROTON_BIN"], "migrate", app, "--name", "reports"], check=True)
    return app


def seed(auth, url, admin, tenant, definition):
    def row(period, offset, wh, delay=0):
        measured = int(datetime.fromisoformat(period.replace("Z", "+00:00")).timestamp()) + offset
        values = {
            "definition": definition,
            "period": period,
            "measured": measured,
            "arrived": measured + delay,
            "energy": wh,
        }
        return {"op": "create", "model": "Reading", "values": values}

    # Two populated hours. Exclude both edges outside the window and a late arrival.
    rows = [
        row(START, 0, 3),
        row(START, 29, 7),
        row(START, 3600, 11),
        row(START, -1, 19),
        row(START, 86400, 23),
        row(START, 86399, 101, 2),
    ]
    rows += [row(LARGE, n, 2) for n in range(1025)]
    for i in range(0, len(rows), 64):
        chunk = rows[i : i + 64]
        result = auth.request(url, "/app/write", {"tenant_id": tenant, "writes": chunk}, admin)
        assert len(result["items"]) == len(chunk)


def provision(auth, work, url, secret):
    admin = auth.request(url, "/auth/login", {"identifier": "admin", "secret": secret})["token"]
    tenant, other = str(uuid.uuid4()), str(uuid.uuid4())
    for tid, name in [(tenant, "warehouse"), (other, "neighbor")]:
        auth.gql(url, admin, "($id:ID!,$name:String!){createTenant(input:{id:$id,name:$name}){id}}", id=tid, name=name)

    ids, accounts = {}, {}

    def account(role, grants, kind="service", tid=tenant):
        label = role if tid == tenant else "neighbor"
        ids[label] = auth.entity(url, admin, tid, role, kind)
        scopes = [
            {"tenantId": tid, "model": model, "action": op} for model, ops in grants.items() for op in ops.split()
        ]
        args = {"name": label, "subjectId": ids[label], "scoped": bool(scopes)}
        if scopes:
            args["scopes"] = scopes
        issue = "($i:CreateAccessTokenInput!){createAccessToken(input:$i){token}}"
        token = auth.gql(url, admin, issue, i=args)["token"]
        path = work / (label + ".token")
        path.write_text(token)
        accounts[label] = {"subject": ids[label], "tokenFile": str(path)}
        return token

    read = {"ReportDefinition": "read"}
    web = {
        "ReportDefinition": "read requestReport scheduleReport download",
        "ReportRequest": "create read",
        "ScheduledRequest": "read",
        "Progress": "read",
        "ReportFile": "read",
    }
    account("checker", {})
    account("scheduler", read)
    account("runner", read)
    account("reader", dict(**read, ReportRequest="read"))
    account("meter", dict(**read, Reading="read"))
    account("writer", dict(**read, ScheduledRequest="create read", Progress="create read", ReportFile="create read"))
    account("requester", web, "human")
    account("requester", web, "human", other)
    account("recipient", {"ReportDefinition": "receive download", "ReportFile": "read"}, "human")
    controller = account("controller", {"Rights": "create update"}, "human")
    flags = {"dataAllowed": True, "mailAllowed": True, "downloadAllowed": True}
    rights = auth.request(
        url, "/app/create", {"tenant_id": tenant, "model": "Rights", "values": flags}, controller, 201
    )["id"]
    wasm = wat2wasm((HERE / "energy.wat").read_text())
    digest = "sha256:" + hashlib.sha256(wasm).hexdigest()
    # Rebuild with the pinned Python Wasmtime before reviewing a new edition.
    assert digest == "sha256:3df4585e57bdab4d5f7967840d521bf1eccf7ae7a2f47ae2942bf0b1b0117c6f"
    (work / "worker").mkdir()
    (work / "worker/energy.wasm").write_bytes(wasm)
    values = {
        "edition": "energy-v1",
        "owner": ids["requester"],
        "recipient": ids["recipient"],
        "rights": rights,
        "principal": ids["runner"],
        "component": digest,
    }
    definition = auth.request(
        url, "/app/create", {"tenant_id": tenant, "model": "ReportDefinition", "values": values}, admin, 201
    )["id"]
    seed(auth, url, admin, tenant, definition)
    (work / "fixture.json").write_text(
        json.dumps(
            {
                "tenant": tenant,
                "other": other,
                "url": url,
                "rights": rights,
                "definition": definition,
                "digest": digest,
                "ids": ids,
            }
        )
    )
    return SimpleNamespace(
        auth=auth,
        dir=work,
        tenant=tenant,
        ids=ids,
        accounts=accounts,
        name="reports",
        channel=definition,
        url=url,
        digest=digest,
    )


def configure(site, deployment):
    work, tenant, ids = site.dir, site.tenant, site.ids

    def save(name, value):
        (work / (name + ".json")).write_text(json.dumps(value))

    read = {"model": "ReportDefinition", "record": site.channel, "action": "read"}
    origin = {"actor": dict(read, action="requestReport"), "runAs": ids["runner"], "principal": read}
    schedule = dict(read, action="scheduleReport")
    rules = [
        {"op": "readConfig", "id": "requests", "service": ids["reader"], "permission": read},
        {"op": "readConfig", "id": "energy", "service": ids["meter"], "permission": read},
        {"op": "poll", "id": tenant, "service": ids["scheduler"], "permission": read},
        *[{"op": op, "id": "morning", "actor": schedule} for op in ("configureSchedule", "inspectSchedule")],
        *[{"op": op, "id": "daily", "actor": schedule} for op in ("edit", "pause")],
    ]
    grant = deployment["approvals"].pop()
    fn = grant["function"]
    args = {"start": "windowStart", "end": "windowEnd", "definition": "definition"}
    fn.update(
        id="energy-v1",
        digest=site.digest,
        export="valid",
        interfaceVersion="energy@1.0.0",
        inputs=[{"name": k, "type": "string"} for k in args],
    )
    action = {"actionTemplate": "energy-v1", "outputId": "report"}
    templates = []
    for trigger, source in [
        ("demand", {"type": "atom", "binding": "requests"}),
        ("daily", {"type": "schedule", "binding": "morning"}),
    ]:
        key = {"tenant": tenant, "triggerId": trigger}
        inputs = {k: {"from": "event." + v} for k, v in args.items()}
        if trigger == "daily":
            inputs["definition"] = {"value": site.channel}
        fields = {m["from"]: "string" for m in inputs.values() if "from" in m}
        deployment["approvals"].append(
            dict(
                grant,
                triggerId=trigger,
                source=source,
                fields=fields,
                artifactFile="worker/energy.wasm",
                actions=[action],
            )
        )
        save(
            trigger,
            {
                "function": fn,
                "taskId": "compute",
                "trigger": dict(
                    **key,
                    revision=1,
                    source=source,
                    functionVersion=fn["id"],
                    inputs=inputs,
                    runAs=ids["runner"],
                    onTrue=action,
                ),
            },
        )
        ingress = {"source": source} if trigger == "demand" else {"schedule": "morning"}
        rules += [
            dict(origin, op="invoke", id=trigger, workers=[site.name], task="compute", **ingress),
            dict(
                origin,
                op="apply",
                id=trigger,
                template="energy-v1",
                output="report",
                service=ids["writer"],
                permission=read,
            ),
        ]
        templates.append(
            dict(
                **key,
                **action,
                runAs=ids["runner"],
                result="bool",
                versionPolicy="pinned",
                destination=trigger,
                payload={k: {"from": "argument." + k} for k in args},
            )
        )
    save(
        "policy",
        {
            "atomURL": site.url,
            "tenants": [
                {
                    "id": tenant,
                    "checkerRole": "checker",
                    "checker": site.accounts["checker"],
                    "services": [site.accounts[r] for r in ("reader", "runner", "scheduler", "writer", "meter")],
                    "rules": rules,
                }
            ],
        },
    )
    save("deployment", {"pollMs": 50, "leaseSeconds": 40, "concurrency": 1, "tenants": [deployment]})
    save("actions", {"version": 1, "templates": templates})
    mapping = {
        "tenant": tenant,
        "triggerId": "demand",
        "binding": "requests",
        "model": "ReportRequest",
        "actorField": "creator",
        "fields": {name: name for name in args.values()},
        "command": {"keyField": "requestKey", "stateField": "state", "pending": "pending"},
    }
    save(
        "source",
        {
            "urlFile": "broker",
            "exchange": "fixture",
            "queue": "manager",
            "routingKey": "atom.change",
            "intervalSeconds": 30,
            "pageSize": 10,
            "pages": 2,
            "mappings": [mapping],
        },
    )
    save(
        "engine",
        {
            "version": 1,
            "deploymentFile": "deployment.json",
            "actionsFile": "actions.json",
            "atomSourceFile": "source.json",
        },
    )
