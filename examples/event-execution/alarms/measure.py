"""Measure the disposable stack, including application commit timestamps."""

import json
import math
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import psutil
from streams import legacy, publish


class Resources:
    """Sample this harness and its own local children. Exclude the Docker daemon."""

    def __init__(self):
        self.stop = threading.Event()
        self.root = psutil.Process()
        self.cpu = {}
        self.peak = 0

    def sample(self):
        rss = 0
        for proc in [self.root, *self.root.children(recursive=True)]:
            try:
                t = proc.cpu_times()
                rss += proc.memory_info().rss
                self.cpu[proc] = t.user + t.system
            except psutil.NoSuchProcess:
                pass
        self.peak = max(self.peak, rss)
        return sum(self.cpu.values())

    def watch(self):
        while not self.stop.wait(0.05):
            self.sample()


def statements(h):
    rows = h.pg["postgres"].execute("""select d.datname,sum(s.calls)
        from pg_stat_statements s join pg_database d on d.oid=s.dbid
        where d.datname in ('manager','application') and s.userid='propeller'::regrole
        group by d.datname""")
    return {name: int(n) for name, n in rows}


def legacy_writer(site, offset, value):
    if value > site.limit:
        site.write("legacy", site.group(offset, value, site.revision, site.limit))
        return True
    return False


def benchmark(h, mqtt, mode):
    site, neighbor = h.sites
    count = 1 if mode == "cold" else 12
    indices = list(range(len(site.inputs), len(site.inputs) + count))
    keys = [site.key(i) for i in indices]
    if mode == "cold":
        site.worker.close()
        site.start()
    resources = Resources()
    before = statements(h)
    cpu = resources.sample()
    watcher = threading.Thread(target=resources.watch)
    watcher.start()
    start = time.monotonic()
    try:
        with ThreadPoolExecutor(max_workers=1) as pool:
            if mode == "legacy":
                task = pool.submit(
                    legacy, site, h.stream, "old-baseline", indices, lambda n, value: legacy_writer(site, n, value)
                )
            elif mode == "busy":
                task = pool.submit(publish, neighbor, mqtt, [89] * 24, "neighbor")
            assert publish(site, mqtt, [101] * count, mode) == indices
            if mode == "legacy":
                assert all(task.result())
            else:
                for i in indices:
                    assert h.result(site, i)[5] == "confirmed"
                if mode == "busy":
                    for i in task.result():
                        assert h.result(neighbor, i)[4:] == ("false", None, None)
    finally:
        resources.stop.set()
        watcher.join()
    elapsed = time.monotonic() - start
    delta = resources.sample() - cpu
    after = statements(h)
    commits = dict(
        h.pg["application"].execute(
            """select business_key,
        (extract(epoch from pg_xact_commit_timestamp(xmin)) * 1000000000)::bigint
        from alarm where tenant_id=%s and business_key=any(%s)""",
            (site.tenant, keys),
        )
    )
    assert commits.keys() == set(keys)
    inputs = [site.inputs[i] for i in indices]
    latencies = sorted((commits[k] - row["sent"]) / 1e6 for k, row in zip(keys, inputs, strict=True))
    assert latencies[0] >= 0
    last = max(commits.values())
    ack = inputs[-1]["ack"]
    n = count + (24 if mode == "busy" else 0)
    result = dict(
        mode=mode,
        alarms=count,
        inputs=n,
        alarms_per_s=round(count * 1e9 / (last - inputs[0]["sent"]), 2),
        latency_ms=[round(latencies[math.ceil(p * count) - 1], 2) for p in (0.5, 0.95, 0.99)],
        backlog=sum(t > ack for t in commits.values()),
        catch_up_ms=round(max(0, last - ack) / 1e6, 2),
        sql_calls_per_input={k: round((after[k] - before[k]) / n, 2) for k in after},
        cpu_cores=round(delta / elapsed, 2),
        peak_rss_mib=round(resources.peak / 2**20, 1),
    )
    print("MEASURE", json.dumps(result), flush=True)
    return indices
