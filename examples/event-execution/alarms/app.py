"""Synthetic, tenant-scoped application and approved Manager mappings."""

import hashlib
import json
import os
import shutil
import subprocess
from pathlib import Path

HERE = Path(__file__).parent
MODELS = ("Alarm", "Transition", "Delivery")


def schema(auth, work):
    app = work / "app"
    shutil.copytree(auth.fixture.ROOT / "docker/atom", app, ignore=shutil.ignore_patterns("migrations", "*.tests.toml"))
    folder = app / "schema"
    platform = folder / "platform.cedarschema"
    roles = "checker reader runner editor writer sensor consumer responder viewer audit legacy"
    platform.write_text(
        platform.read_text().replace("  propeller: Role,", "\n".join(f"  {role}: Role," for role in roles.split()))
    )
    for ext in ("cedar", "cedarschema"):
        shutil.copyfile(HERE / f"alarms.{ext}", folder / f"propeller.{ext}")
    subprocess.run([os.environ["PROTON_BIN"], "migrate", app, "--name", "alarms"], check=True)
    return app


class Site:
    def __init__(self, auth, work, url, admin, tenant, name):
        self.auth, self.url, self.tenant, self.name = auth, url, tenant, name
        self.dir = work / name
        self.dir.mkdir()
        self.ids, self.credentials, self.accounts = {}, {}, {}
        self.inputs = []
        self.writer_active = None
        auth.gql(
            url, admin, "($id:ID!,$name:String!){createTenant(input:{id:$id,name:$name}){id}}", id=tenant, name=name
        )
        self.channel = auth.request(
            url, "/app/create", dict(tenant_id=tenant, model="Telemetry", values=dict(name="temperature")), admin, 201
        )["id"]
        self.sensor = auth.mqtt_account(url, admin, tenant, "sensor", "device")
        self.topic = f"m/{tenant}/c/{self.channel}/readings/temperature"

        def account(label, grants, kind="service"):
            subject = auth.entity(url, admin, tenant, label, kind)
            self.ids[label] = subject
            scopes = [
                dict(model=model, tenantId=tenant, action=action, **({"recordId": record} if record else {}))
                for model, actions, record in grants
                for action in actions.split()
            ]
            args = dict(name=label, subjectId=subject, scoped=bool(scopes))
            if scopes:
                args["scopes"] = scopes
            issue = "($i:CreateAccessTokenInput!){createAccessToken(input:$i){credentialId token}}"
            self.credentials[label] = auth.gql(url, admin, issue, i=args)
            path = self.dir / f"{label}.token"
            path.write_text(self.token(label))
            self.accounts[label] = dict(subject=subject, tokenFile=str(path))

        account("editor", [("Rule", "create read update delete", None)])
        self.revision = 0
        self.edit(enabled=True, threshold=90)
        read = [("Rule", "read", self.rule)]
        account("checker", [])
        account("runner", read)
        account("reader", read + [("Telemetry", "read", self.channel)])
        account("consumer", [("Telemetry", "subscribe", self.channel)])
        self.ids["writer"] = auth.entity(url, admin, tenant, "writer")
        self.accounts["writer"] = dict(subject=self.ids["writer"], tokenFile=str(self.dir / "writer.token"))
        self.open_writer(admin, "writer", comparison=True)
        account("audit", [(model, "read", None) for model in MODELS])
        for role in ("responder", "viewer"):
            # Give both identical scopes. Cedar must distinguish the two humans.
            account(role, [("Alarm", "read", None), ("Acknowledgement", "read create", None)], kind="human")

    def open_writer(self, admin, role, comparison=False):
        assert self.writer_active is None
        if role not in self.ids:
            self.ids[role] = self.auth.entity(self.url, admin, self.tenant, role)
        scopes = [dict(model="Rule", action="read", tenantId=self.tenant, recordId=self.rule)]
        permitted = ("read",) if comparison else ("read", "create")
        scopes.extend(dict(model=model, action=op, tenantId=self.tenant) for model in MODELS for op in permitted)
        issue = "($i:CreateAccessTokenInput!){createAccessToken(input:$i){credentialId token}}"
        label = "comparison" if comparison else f"{role}-{self.revision}"
        args = dict(subjectId=self.ids[role], name=label, scoped=True, scopes=scopes)
        self.credentials[role] = self.auth.gql(self.url, admin, issue, i=args)
        if role == "writer":
            (self.dir / "writer.token").write_text(self.token(role))
        self.writer_active = role

    def stop_writer(self, admin, role):
        assert self.writer_active == role
        revoke = "($id:ID!){revokeAccessToken(credentialId:$id)}"
        assert self.auth.gql(self.url, admin, revoke, id=self.credentials[role]["credentialId"])
        self.auth.request(self.url, "/app/list", dict(tenant_id=self.tenant, model="Alarm"), self.token(role), 401)
        self.writer_active = None

    def token(self, role):
        return self.credentials[role]["token"]

    def write(self, role, writes, status=200):
        return self.auth.request(
            self.url, "/app/write", dict(tenant_id=self.tenant, writes=writes), self.token(role), status
        )

    def edit(self, delete=False, **values):
        op = dict(model="Rule", op="create", values=values)
        if self.revision:
            op.update(op="delete" if delete else "update", id=self.rule, expected_revision=self.revision)
            if delete:
                del op["values"]
        else:
            values["owner"] = self.ids["editor"]
        # Each save is one HTTP request. No editor session stays connected.
        row = self.write("editor", [op])["items"][0]
        if not delete:
            self.rule = row["id"]
            self.revision += 1
            assert row["revision"] == self.revision
            if "threshold" in values:
                self.limit = values["threshold"]

    def records(self, model, role="writer"):
        result = self.auth.request(
            self.url, "/app/list", dict(tenant_id=self.tenant, model=model, limit=100), self.token(role)
        )
        assert len(result["items"]) < 100
        return result["items"]

    def state(self, role):
        acknowledged = {ack["alarm"] for ack in self.records("Acknowledgement", role)}
        return {
            row["id"]: "acknowledged" if row["id"] in acknowledged else "active" for row in self.records("Alarm", role)
        }

    def acknowledge(self):
        (alarm,) = self.records("Alarm", "responder")
        assert alarm["reading"] == 97 and alarm["threshold"] == 90
        assert self.state("viewer") == {alarm["id"]: "active"}
        for actor, subject, status in (
            ("viewer", "viewer", 403),
            ("responder", "viewer", 403),
            ("responder", "responder", 200),
        ):
            values = dict(businessKey=alarm["businessKey"], alarm=alarm["id"], acknowledgedBy=self.ids[subject])
            self.write(actor, [dict(op="create", model="Acknowledgement", values=values)], status)
        assert self.state("viewer") == {alarm["id"]: "acknowledged"}
        (ack,) = self.records("Acknowledgement", "viewer")
        assert ack["alarm"] == alarm["id"] and ack["acknowledgedBy"] == self.ids["responder"]

    def policy(self, shadow=False):
        read = dict(model="Rule", record=self.rule, action="read")
        subscribe = dict(model="Telemetry", record=self.channel, action="subscribe")
        origin = dict(id="reading", actor=dict(subscribe, action="publish"), runAs=self.ids["runner"], principal=read)
        rules = [
            dict(
                origin,
                op="invoke",
                workers=[self.name],
                task="compute",
                source=dict(type="stream", binding="readings", channel=self.channel),
            ),
            dict(op="consume", id="readings", service=self.ids["consumer"], permission=subscribe),
        ]
        roles = ["runner", "consumer"]
        if not shadow:
            roles.extend(["reader", "writer"])
            rules.extend(
                [
                    dict(
                        origin,
                        op="apply",
                        template="open-v1",
                        output="alarm",
                        service=self.ids["writer"],
                        permission=read,
                    ),
                    dict(
                        op="readConfig",
                        id="settings",
                        service=self.ids["reader"],
                        permission=dict(subscribe, action="read"),
                    ),
                    dict(op="list", id=self.tenant, actor=read),
                    dict(op="history", id="reading", actor=read),
                ]
            )
            rules.extend(dict(op=op, id="reading", actor=dict(read, action="update")) for op in ("edit", "activate"))
        return dict(
            id=self.tenant,
            checkerRole="checker",
            checker=self.accounts["checker"],
            services=[self.accounts[r] for r in roles],
            rules=rules,
        )

    def configure(self, actions, source, deployment):
        grant = deployment["approvals"][0]
        binding = dict(tenant=self.tenant, triggerId="reading")
        snapshot = dict(
            function=grant["function"],
            taskId="compute",
            trigger=dict(
                binding,
                revision=1,
                source=grant["source"],
                functionVersion=grant["function"]["id"],
                runAs=grant["runAs"],
                filter={"event.unit": "C"},
                inputs=dict(reading={"from": "event.value"}, limit={"value": 0}),
                onTrue=grant["actions"][0],
            ),
        )
        path = self.dir / "snapshot.json"
        path.write_text(json.dumps(snapshot))
        source["mappings"].append(
            dict(
                binding,
                binding="settings",
                model="Rule",
                actorField="owner",
                fields=dict(limit="threshold"),
                rule=dict(recordId=self.rule, snapshotFile=str(path), enabledField="enabled", revisionField="version"),
            )
        )
        actions["templates"].append(
            dict(
                binding,
                **grant["actions"][0],
                runAs=grant["runAs"],
                result="bool",
                versionPolicy="active",
                writes=json.loads((HERE / "writes.json").read_text()),
            )
        )
        actions["cedarPolicies"].append(
            dict(binding, model="Alarm", rule=self.rule, referenceField="rule", observedField="observed")
        )

    def event(self, offset):
        return f"telemetry:{self.name}:0:{offset}"

    def key(self, offset):
        identity = [
            "propeller-action-v1",
            self.tenant,
            "stream",
            "readings",
            self.channel,
            self.event(offset),
            "reading",
            "alarm",
        ]
        return hashlib.sha256(json.dumps(identity, separators=(",", ":")).encode()).hexdigest()

    def group(self, offset, reading, revision, limit):
        # Independent implementation of the legacy writer's destination contract.
        common = dict(businessKey=self.key(offset))
        return [
            dict(
                op="create",
                model="Alarm",
                values=dict(
                    common,
                    rule=self.rule,
                    observed=revision,
                    reading=reading,
                    threshold=limit,
                    eventId=self.event(offset),
                    actor=self.sensor["entity_id"],
                    principal=self.ids["runner"],
                ),
            ),
            dict(op="create", model="Transition", values=dict(common, alarm=dict(created=0), kind="opened")),
            dict(op="create", model="Delivery", values=dict(common, alarm=dict(created=0), approved=True)),
        ]

    def reconcile(self, offsets, role="audit"):
        expected = {self.key(n) for n in offsets}
        records = {}
        for model in MODELS:
            rows = self.records(model, role)
            records[model] = {r["businessKey"]: r for r in rows}
            assert len(rows) == len(expected) and records[model].keys() == expected, (model, len(rows), len(expected))
        for n in offsets:
            item = self.inputs[n]
            key = self.key(n)
            for op in self.group(n, item["value"], item["revision"], item["limit"]):
                row = records[op["model"]][key]
                values = op["values"]
                if "alarm" in values:
                    values["alarm"] = records["Alarm"][key]["id"]
                assert row["tenant"] == self.tenant and values.items() <= row.items()
