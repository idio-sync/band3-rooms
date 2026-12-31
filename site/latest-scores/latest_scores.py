#!/usr/bin/env python3
"""Writes the status page's "Latest scores" (recent.json) from GoCentral's database.

GoCentral keeps each player's best score per song and part, without a date for when
it was last beaten. So this compares the scores with the ones it saw last time, and
notes when a new or higher one turned up. band3-latest-scores.timer runs it.

It only reads the database (mongoexport), and writes two files in the state
directory: state.json, its own memory, and recent.json, which Caddy serves as
/api/recent. When the database can't be read, both stay as they were.
"""
import json
import os
import re
import subprocess
import sys
import tempfile
import time

KEEP = 60      # scores remembered for the list
SHOW = 8       # plays in recent.json
TOGETHER = 600 # seconds: parts of one song a player's upload is spread over


def uri_from_env(text):
    m = re.search(r"""^MONGOCONNECTIONSTRING=(['"]?)(.+?)\1\s*$""", text, re.M)
    if not m:
        raise ValueError("no MONGOCONNECTIONSTRING in the .env file")
    return m[2]


def export(uri, collection, fields=None):
    """A collection's documents. The URI goes in a file, so it stays out of ps."""
    with tempfile.TemporaryDirectory() as d:
        config = os.path.join(d, "mongo.yaml")
        with open(os.open(config, os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
            f.write("uri: %s\n" % json.dumps(uri))
        cmd = ["mongoexport", "--quiet", "--config", config,
               "--db", "gocentral", "--collection", collection]
        if fields:
            cmd += ["--fields", ",".join(fields)]
        # stderr could name the URI, so it's not passed on
        got = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=60)
    if got.returncode:
        raise RuntimeError("mongoexport %s failed (%d)" % (collection, got.returncode))
    return [json.loads(line) for line in got.stdout.decode("utf-8").splitlines() if line.strip()]


def row_key(row):
    return "%d/%d/%d" % (row["pid"], row["song_id"], row["role_id"])


def created(row):
    """When the row was first saved: a Mongo ObjectId starts with its time."""
    return int(row["_id"]["$oid"][:8], 16)


def update(state, rows, now):
    """The state after seeing rows: {"scores": {key: score}, "events": [[time, key]]}."""
    # Battle scores have no song, and aren't shown here
    rows = {row_key(r): r for r in rows if r.get("song_id") and "pid" in r and "role_id" in r}
    old = state.get("scores") if state else None
    # rows deleted since (an admin's, say) leave the list too
    events = [e for e in (state or {}).get("events", []) if e[1] in rows]
    for key, row in rows.items():
        if old is not None and key in old and row["score"] <= old[key]:
            continue
        # one never seen is as old as its row; one beaten was beaten since last time
        when = now if old and key in old else min(created(row), now)
        events = [e for e in events if e[1] != key]
        events.append([when, key])
    events.sort(key=lambda e: (-e[0], e[1]))
    return {"scores": {k: r["score"] for k, r in rows.items()}, "events": events[:KEEP]}


def recent(state, rows, names):
    """The newest plays, a player's parts of one song together."""
    rows = {row_key(r): r for r in rows if r.get("song_id") and "pid" in r and "role_id" in r}
    plays = []
    for when, key in state["events"]:
        r = rows[key]
        part = {"role": r["role_id"], "diff": r.get("diff_id"), "pct": r.get("notespct"),
                "stars": r.get("stars"), "score": r["score"]}
        for p in plays:
            if p["pid"] == r["pid"] and p["song_id"] == r["song_id"] and p["time"] - when <= TOGETHER:
                p["parts"].append(part)
                break
        else:
            plays.append({"time": when, "pid": r["pid"], "song_id": r["song_id"], "parts": [part]})
    for p in plays:
        p["name"] = names.get(p.pop("pid")) or "Unnamed Player"
        p["parts"].sort(key=lambda x: x["role"])
    return plays[:SHOW]


def write(path, value, mode):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(value, f, ensure_ascii=False, separators=(",", ":"))
    os.chmod(tmp, mode)
    os.replace(tmp, path)


def main():
    env = os.environ.get("GOCENTRAL_ENV", "/opt/gocentral/.env")
    out = os.environ.get("STATE_DIRECTORY", "/var/lib/band3-latest-scores")
    with open(env, encoding="utf-8") as f:
        uri = uri_from_env(f.read())
    rows = export(uri, "scores")
    names = {u.get("pid"): u.get("username") for u in export(uri, "users", ["pid", "username"])}
    path = os.path.join(out, "state.json")
    try:
        with open(path, encoding="utf-8") as f:
            state = json.load(f)
    except (FileNotFoundError, ValueError):
        state = None  # the first run, or a file cut short: start from the rows' own times
    state = update(state, rows, int(time.time()))
    write(os.path.join(out, "recent.json"), {"plays": recent(state, rows, names)}, 0o644)
    write(path, state, 0o600)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as e:
        # TimeoutExpired and CalledProcessError print the command, which has no URI in it
        sys.exit("latest scores: %s" % e)
