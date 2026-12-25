"""Bounded reference calculation and local test PDF renderer. No Atom credentials."""

import csv
import hashlib
import json
import sys
import time
from datetime import datetime, timezone
from pathlib import Path


def calculate(digest, start, end):
    from wasmtime import Config, Engine, Store
    from wasmtime.component import Component, Linker

    wasm = Path("energy.wasm").read_bytes()
    if "sha256:" + hashlib.sha256(wasm).hexdigest() != digest:
        raise ValueError("unreviewed component")
    cfg = Config()
    cfg.consume_fuel = True
    engine = Engine(cfg)
    store = Store(engine)
    store.set_limits(memory_size=65536, instances=4)
    store.set_fuel(200000)
    instance = Linker(engine).instantiate(store, Component(engine, wasm))
    credit, add = (instance.get_func(store, name) for name in ("credit", "add"))

    def call(fn, *args):
        value = fn(store, *map(float, args))
        fn.post_return(store)
        return int(value)

    start, end = int(start), int(end)
    hours = {}
    count = total = 0
    for chunk in sys.stdin:
        for measured, arrived, energy in json.loads(chunk):
            wh = call(credit, start, end, measured, arrived, energy)
            if wh:
                hour = measured - measured % 3600
                n, subtotal = hours.get(hour, (0, 0))
                hours[hour] = n + 1, call(add, subtotal, wh)
                count += 1
                total = call(add, total, wh)
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow(("hour_utc", "readings", "Wh"))
    for hour, values in sorted(hours.items()):
        writer.writerow((datetime.fromtimestamp(hour, timezone.utc).strftime("%Y-%m-%dT%H:00Z"), *values))
    writer.writerow(("total", count, total))


def render(fault=""):
    """A single test page with built-in Helvetica and a real PDF cross-reference table."""
    rows = list(csv.reader(sys.stdin))
    out = sys.stdout.buffer
    out.write(b"%PDF-1.4\n")
    out.flush()
    if fault == "block":
        time.sleep(60)
    if fault == "error":
        sys.exit(3)
    lines = ["BT /F1 12 Tf 60 750 Td 20 TL (Meter energy) Tj"]
    for row in rows:
        # Only the trusted numeric CSV is accepted, never arbitrary PDF syntax.
        text = "    ".join(row)
        if not text.isascii() or any(c in text for c in "()\\\n\r"):
            raise ValueError("invalid cell")
        lines.append(f"T* ({text}) Tj")
    stream = "\n".join(lines) + "\nET\n"
    objects = [
        "<< /Type /Catalog /Pages 2 0 R >>",
        "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        (
            "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
            "/Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>"
        ),
        "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
        f"<< /Length {len(stream)} >>\nstream\n{stream}endstream",
    ]
    data = bytearray()
    offsets = []
    for i, obj in enumerate(objects, 1):
        offsets.append(len(data) + 9)
        data.extend(f"{i} 0 obj\n{obj}\nendobj\n".encode())
    start = len(data) + 9
    data.extend(b"xref\n0 6\n0000000000 65535 f \n")
    for off in offsets:
        data.extend(f"{off:010d} 00000 n \n".encode())
    data.extend(f"trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n{start}\n%%EOF\n".encode())
    out.write(data)


if __name__ == "__main__":
    if sys.argv[1] == "csv":
        calculate(*sys.argv[2:])
    else:
        render(*sys.argv[2:])
