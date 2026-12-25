"""Reconcile every synthetic offset, its authenticated origin and durable outcome."""

import json


def record(site, offset, phase, attempts, result, action=None, output=False):
    item = site.inputs[offset]
    print(
        "CASE",
        json.dumps(
            dict(
                workspace=site.name,
                case=item["case"],
                phase=phase,
                function=site.function["id"] if phase != "legacy" else "legacy-python-v1",
                digest=site.function["digest"] if phase != "legacy" else None,
                revision=item["revision"],
                event=site.event(offset),
                origin=site.sensor["entity_id"],
                channel=site.channel,
                attempts=attempts,
                result=result,
                actionKey=action,
                businessKey=site.key(offset) if output else None,
            )
        ),
    )


def verify(h, site, expected):
    rows = h.sql(
        """select o.stream_offset, i.event_id, i.actor, i.channel, i.payload, i.open_runs,
            o.protocol, o.queue_name, o.subtopic, r.run_id, r.revision, r.principal, r.state, r.reason,
            convert_from(r.result,'UTF8'), a.state, a.action_key::text, v.function_version, f.manifest->>'digest',
            (select count(*) from execution_attempts t where t.tenant=r.tenant and t.run_id=r.run_id)
        from execution_receipts i join execution_stream_origins o using (tenant,receipt_id)
        left join execution_runs r using (tenant,receipt_id)
        left join execution_actions a using (tenant,run_id)
        left join execution_trigger_versions v using (tenant,trigger_id,revision)
        left join execution_functions f on f.tenant=i.tenant and f.version=v.function_version
        where i.tenant=%s order by o.stream_offset""",
        (site.tenant,),
    ).fetchall()
    rejected = h.sql(
        "select stream_offset,reason from execution_stream_rejections where tenant=%s", (site.tenant,)
    ).fetchall()
    assert rejected == [(n, "payload") for n, event in enumerate(site.inputs) if event["case"] == "invalid"]
    accepted = {n for n, item in enumerate(site.inputs) if item["case"] not in ("invalid", "legacy")}
    assert len(rows) == len(accepted) and {row[0] for row in rows} == accepted
    assert h.sql("select count(*) from execution_receipts where tenant=%s", (site.tenant,)).fetchone() == (len(rows),)
    for row in rows:
        n = row[0]
        event = site.inputs[n]
        assert row[1:9] == (
            site.event(n),
            site.sensor["entity_id"],
            site.channel,
            event["body"],
            0,
            "mqtt",
            site.name,
            "readings/temperature",
        )
        run, rev, principal, state, reason, result, action, key, version, digest, attempts = row[9:]
        case = event["case"]
        if case in ("disabled", "deleted", "filtered"):
            assert run is None and key is None and attempts == 0
            record(site, n, "admission", 0, case)
            continue
        assert (rev, principal, version, digest) == (
            event["revision"],
            site.ids["runner"],
            site.function["id"],
            site.function["digest"],
        )
        if case == "trap":
            assert (state, reason, action, result) == ("failed", "rejected", None, None)
        elif case in ("late", "revoked"):
            assert (state, action, result) == ("failed", "failed", "true")
            assert reason == ("refused" if case == "late" else "denied")
        elif n in expected:
            assert (state, action, result) == ("succeeded", "confirmed", "true")
        else:
            assert (state, action, result) == ("succeeded", None, "false")
        assert attempts == (2 if key else 1)
        record(site, n, "manager", attempts, reason or action or result, key, bool(key))
    for n, item in enumerate(site.inputs):
        if item["case"] == "invalid":
            record(site, n, "admission", 0, "payload")
        if item["case"] in ("legacy", "forward-boundary"):
            assert n in expected
            record(site, n, "legacy", 1, "confirmed", output=True)
    site.reconcile(expected)
    print(
        f"PASS {site.name}: {len(site.inputs)} telemetry, {len(rows)} receipts, "
        f"{len(rejected)} rejections, {len(expected)} distinct alarms, transitions and deliveries"
    )
