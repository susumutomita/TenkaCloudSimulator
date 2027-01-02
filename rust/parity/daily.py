"""Measure main without write credentials. Only publish the resulting summary."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

REPO = "susumutomita/TenkaCloudSimulator"
ISSUE = f"repos/{REPO}/issues/1261"
MARKER = "<!-- tenka-parity:main "
CLEAN = MARKER + "clean -->"
FAILURE_TITLE = "### Go 版の変更と再生結果（要確認）"
PARITY = Path(__file__).resolve().parent
RELEASE = PARITY.parent / "target/release"
TOOL = RELEASE / "tenka-parity"
GO_SERVICES = "s3,ssm,iam,dynamodb,acm"
# A snapshot is attributed to the last operation before shutdown. Keep the
# schema location in the job log, never body keys, header values or row data.
LOCATION = re.compile(
    r"[a-zA-Z0-9.-]+:[a-zA-Z0-9]+(?: launch [0-9]+ request [0-9]+)?/"
    r"(?:sqlite/(?:table-count|[a-zA-Z0-9_]+/(?:schema|row-count|[0-9]+/[a-zA-Z0-9_]+))"
    r"|body|headers|status|trailers)(?=[/ ]|$)"
)


def output(*args, cwd=None):
    return subprocess.check_output(args, cwd=cwd, text=True).strip()


def items(data):
    return {f"{kind} {name}" for kind, names in data.items() for name in names}


def totals(fixtures):
    counts = {}
    for fixture in fixtures.values():
        for name, count in fixture["right"]["operations"].items():
            pair = counts.setdefault(name, [0, 0])
            pair[0] += count["success"]
            pair[1] += count["failure"]
    return {key: pair for key, pair in counts.items() if any(pair)}


def comparison(repo, go, right, selector, baseline, changes, receipts):
    args = [TOOL, "compare", *selector, "--left", go, "--right", right]
    if right != go:
        args.extend(["--rust-repo", PARITY.parent.parent, "--out", receipts / baseline.name])
    run = subprocess.run(args, cwd=repo, text=True, stdout=subprocess.PIPE)
    label = "Go 同士" if right == go else selector[1]
    if not run.stdout:
        raise RuntimeError(f"{label} の記録・再生を完了できませんでした")
    fixtures = json.loads(run.stdout)
    current = totals(fixtures)
    previous = totals(json.loads(baseline.read_text())["fixtures"])
    for name in sorted(current.keys() | previous.keys()):
        if current.get(name) != previous.get(name):
            changes.append(f"{label} の一致件数（成功、失敗） {name} "
                           f"{previous.get(name, [0, 0])} → {current.get(name, [0, 0])}")
    # Never send request/response data, diagnostics or state to the issue.
    if run.returncode:
        names = set()
        for suite, trials in fixtures.items():
            for direction, trial in trials.items():
                for path in trial["differences"]:
                    names.add(path.split("/", 1)[0].split(" ", 1)[0])
                    if location := LOCATION.match(path):
                        print(f"{suite}/{direction} difference at {location[0]}")
        for name in sorted(names):
            if re.fullmatch(r"[a-zA-Z0-9.-]+:[a-zA-Z0-9]+", name):
                changes.append(f"{label} の再生差分 {name}")
        raise RuntimeError(f"{label} の比較が一致しませんでした")


def render(sha, changes, failed, source_diff):
    target = f"[main の {sha[:10]}](https://github.com/{REPO}/commit/{sha})"
    if not changes:
        if failed:
            raise ValueError("a failed measurement must include diagnostics")
        return (f"{CLEAN}\n### Go 版の変更と再生結果（比較完了）\n\n"
                f"{target} で前回の比較エラーは解消しました。今回の差分はありません。\n")
    lines = "\n".join(changes)
    digest = hashlib.sha256((source_diff + "\n" + lines).encode()).hexdigest()
    title = FAILURE_TITLE if failed else "### Go 版の変更と再生結果（比較完了）"
    # One fenced block, with no executable Markdown or mentions from file names.
    body = lines.replace("`", "｀").replace("@", "＠")
    if len(body) > 58000:
        body = body[:58000].rsplit("\n", 1)[0] + "\n（続きは実行ログを参照）"
    return (f"{MARKER}{digest} -->\n{title}\n\n"
            f"対象は {target} です。"
            "一覧は移植側の基準との差、Go ファイルは分岐後の変更です。"
            "Go 同士の再生結果は移植件数に含めません。\n\n"
            f"```text\n{body}\n```\n")


def measure(repo, report):
    sha = output("git", "rev-parse", "HEAD", cwd=repo)
    go = repo / "dist/tenkacloud-simulator"
    rust = RELEASE / "tenkacloud-simulator"
    changes = []
    errors = []
    # Include the blob IDs so another edit of the same file changes the digest.
    raw = output("git", "diff", "--raw", "--no-abbrev", "--no-renames", f"HEAD...{sha}", "--", "*.go",
                 "internal/aws/cloudshell_setup.sh", "internal/aws/catalog/models/*.json",
                 "tools/awsmodels/versions.json")
    sources = [" ".join(line.split(maxsplit=4)[4].split("\t", 1)) for line in raw.splitlines()]
    if sources:
        changes.append("Go ファイル（A 追加、M 変更、D 削除）")
        changes.extend(sources)
    with tempfile.TemporaryDirectory() as tmp:
        inventory = Path(tmp) / "inventory.json"
        try:
            subprocess.run([TOOL, "inventory", "--repo", repo, "--binary", go,
                            "--out", inventory], check=True)
            old = items(json.loads((PARITY / "inventory.json").read_text()))
            new = items(json.loads(inventory.read_text()))
            changes.extend(f"+ {key}" for key in sorted(new - old))
            changes.extend(f"- {key}" for key in sorted(old - new))
        except subprocess.CalledProcessError:
            errors.append("一覧・所属・進捗の再生成に失敗しました。実行ログを確認してください。")

        # A checked-in receipt selects the suite. Only this run's fresh Rust
        # receipts can establish API/schema coverage for the current candidate.
        results = PARITY / "results"
        current = Path(tmp) / "current"
        current.mkdir()
        if (results / "checks.json").is_file():
            shutil.copyfile(results / "checks.json", current / "checks.json")
        if rust.is_file():
            whole = subprocess.run([TOOL, "whole", "--left", go, "--right", rust,
                                    "--rust-repo", PARITY.parent.parent,
                                    "--out", current / "whole.json"])
            if whole.returncode:
                errors.append("Rust 版の全体比較が一致しませんでした。")
        elif (results / "whole.json").exists():
            errors.append("全体比較に使う Rust 実行ファイルがありません。")
        runs = [(go, ["--services", GO_SERVICES], results / "S0-3.json")]
        for unit in json.loads((PARITY / "units.json").read_text()):
            baseline = results / (unit["id"] + ".json")
            if baseline.exists():
                runs.append((rust, ["--unit", unit["id"]], baseline))
        for right, selector, baseline in runs:
            if not right.is_file():
                errors.append(f"{selector[1]} の Rust 実行ファイルが見つかりません。")
                continue
            try:
                comparison(repo, go, right, selector, baseline, changes, current)
            except RuntimeError as error:
                errors.append(str(error))
            except (ValueError, KeyError):
                errors.append(f"{selector[1]} の比較結果を読み取れませんでした。")

        if inventory.is_file():
            try:
                table = output(TOOL, "status", "--repo", repo, "--inventory", inventory,
                               "--rust-repo", PARITY.parent.parent, "--results", current, "--markdown")
                if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
                    with open(summary, "a", encoding="utf-8") as f:
                        print(table, file=f)
                else:
                    print(table)
            except subprocess.CalledProcessError:
                errors.append("所属・進捗の再計算に失敗しました。実行ログを確認してください。")

    changes.extend(errors)
    print(*changes, sep="\n")
    report.write_text(render(sha, changes, bool(errors), raw))
    if errors:
        raise SystemExit(1)


def publish(report):
    body = report.read_text()
    if not body:
        return
    if not body.startswith(MARKER):
        raise ValueError("unexpected report")
    author = output("gh", "api", ISSUE, "--jq", ".user.login")
    pages = json.loads(output("gh", "api", "--paginate", "--slurp", ISSUE + "/comments"))
    matches = [c for page in pages for c in page if c["body"].startswith(MARKER)
               and c["user"]["login"] in (author, "github-actions[bot]")]
    if len(matches) > 1:
        raise ValueError("ambiguous tracking comment")
    # A clean run only clears a previously published failure. Never create
    # a comment for it, or rewrite a successful report on quiet days.
    if body.startswith(CLEAN) and (
        not matches or matches[0]["body"].splitlines()[1:2] != [FAILURE_TITLE]
    ):
        return
    if matches:
        comment, = matches
        if comment["body"].splitlines()[0] == body.splitlines()[0]:
            return
        method, endpoint = "PATCH", f"repos/{REPO}/issues/comments/{comment['id']}"
    else:
        method, endpoint = "POST", ISSUE + "/comments"
    subprocess.run(["gh", "api", "--method", method, endpoint, "--input", "-",
                    "--jq", ".html_url"], input=json.dumps({"body": body}), text=True, check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(required=True, dest="command")
    compare = commands.add_parser("measure")
    compare.add_argument("repo", type=Path)
    compare.add_argument("report", type=Path)
    commands.add_parser("publish").add_argument("report", type=Path)
    args = parser.parse_args()
    if args.command == "measure":
        measure(args.repo.resolve(), args.report)
    else:
        publish(args.report)
