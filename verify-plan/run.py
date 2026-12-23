"""Run one shard of the checks and of the breaks in plan.json. A break must turn its command red."""
import json, os, re, subprocess, sys

shard, shards = int(sys.argv[1]), int(sys.argv[2])
plan = json.load(open("verify-plan/plan.json"))
lines, bad = [], False


def run(cmd):
    r = subprocess.run(["bash", "-o", "pipefail", "-c", cmd], capture_output=True, text=True)
    return r.returncode, r.stdout + r.stderr


def say(line):
    lines.append(line)
    print(line, flush=True)


for c in [c for i, c in enumerate(plan.get("checks", [])) if i % shards == shard]:
    code, out = run(c["cmd"])
    say(f"CHECK {c['id']}: {'ok' if code == 0 else 'FAILED'}")
    if code:
        bad = True
        failures = [l for l in out.splitlines() if re.search(r"--- FAIL|^FAIL|panic:|\.go:\d+:|not ok|Error", l)]
        print("\n".join(failures[:80]) + "\n--- end of the output\n" + out[-5000:], flush=True)

known = {}
for b in [b for i, b in enumerate(plan.get("breaks", [])) if i % shards == shard]:
    cmd = b["cmd"]
    if cmd not in known:
        code, out = run(cmd)
        known[cmd] = code == 0 and "no tests to run" not in out
        if not known[cmd]:
            print(out[-5000:], flush=True)
    if not known[cmd]:
        say(f"BREAK {b['id']}: NO BASELINE (the command fails or runs no test without the break)")
        bad = True
        continue
    before = open(b["file"], encoding="utf-8").read()
    if before.count(b["old"]) != 1:
        say(f"BREAK {b['id']}: TEXT OCCURS {before.count(b['old'])} TIMES")
        bad = True
        continue
    try:
        open(b["file"], "w", encoding="utf-8").write(before.replace(b["old"], b["new"]))
        code, out = run(cmd)
    finally:
        open(b["file"], "w", encoding="utf-8").write(before)
    if re.search(r"\[(build|setup) failed\]", out):
        say(f"BREAK {b['id']}: DOES NOT COMPILE")
        print(out[:1500], flush=True)
        bad = True
    elif code == 0:
        say(f"BREAK {b['id']}: GREEN (no test notices it)")
        bad = True
    else:
        names = re.findall(r"--- FAIL: (\S+)", out)
        say(f"BREAK {b['id']}: red ({', '.join(dict.fromkeys(names)) or out.strip().splitlines()[-1][:160]})")

with open(os.environ.get("GITHUB_STEP_SUMMARY", os.devnull), "a") as f:
    f.write("\n".join("- " + l for l in lines) + "\n")
sys.exit(bad)
