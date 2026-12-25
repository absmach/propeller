#!/usr/bin/env python3
"""Provision an isolated FL inventory with the same Atom V2 CLI as Compose."""
import os
from pathlib import Path
import subprocess
import uuid

try:
    import tomllib
except ImportError:
    import tomli as tomllib

root = Path(__file__).resolve().parents[2]
inventory = root / "docker/fl.toml"
cli = os.getenv("PROPELLER_CLI", root / "build/cli")
os.umask(0o077)
env = dict(os.environ, PROPELLER_PROPLET_COUNT="3", PROPELLER_CHANNEL_NAME="fl")
subprocess.run([cli, "--atom-url", env.get("ATOM_URL", "http://localhost:8080"),
                "provision", "--with-coordinator", "-f", inventory],
               env=env, check=True)

# The dataset service needs public participant UUIDs only.
state = tomllib.loads(inventory.read_text())
ids = {c["label"]: uuid.UUID(c["entity_id"]) for c in state["components"]
       if c["phase"] == "ready"}
participants = inventory.parent / "fl.toml.d/participants.env"
participants.write_text(
    f"PROPLET_ENTITY_ID={ids['proplet-1']}\n"
    f"PROPLET_2_ENTITY_ID={ids['proplet-2']}\n"
    f"PROPLET_3_ENTITY_ID={ids['proplet-3']}\n"
)
