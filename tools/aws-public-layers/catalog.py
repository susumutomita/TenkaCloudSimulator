"""Write the catalog of public Lambda layers that the simulator can prepare.

A layer version never changes, but AWS shows its content only to a signed
request. The publisher of the layers below builds them with pip from public
packages, so the catalog names the same packages: the files that pip chose when
the version was published, each with its SHA-256.

Run from the repository root with pip 26.0 or later:

    python3 tools/aws-public-layers/catalog.py internal/aws/publiclayer/layers.json

To add a version, add a row to RELEASES. The publisher releases a version and
then changes the layer version in its documentation, so the tag of a release
still names the layer of the release before. Take the layer version and the time
from the commit "layer docs update" that follows the release.
"""
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile

PUBLISHER = "017000801446"
# Layer version, release of aws-lambda-powertools, time of publication.
RELEASES = [
    (44, "3.41.0", "2026-11-18T12:37:33Z"),
    (45, "3.42.0", "2026-12-13T21:58:04Z"),
    (46, "3.42.1", "2026-12-16T14:14:59Z"),
]
# The publisher also has a layer for Python 3.15. The interpreter of the AWS
# Emulator lacks the built-in frozendict, which that layer imports.
PYTHONS = ["3.10", "3.11", "3.12", "3.13", "3.14"]
MACHINES = {"x86_64": "x86_64", "arm64": "aarch64"}
# The publisher removes what the Lambda runtime has.
REMOVED = re.compile(r"(boto|s3transfer|.*dateutil|urllib3|six|jmespath)")


def resolve(release, moment, python, machine):
    """Return what pip installs for one runtime, as of a moment."""
    glibc = ["2_34", "2_28"] if python >= "3.12" else ["2_26"]
    platforms = [f"manylinux_{version}_{machine}" for version in glibc] + [f"manylinux2014_{machine}"]
    with tempfile.TemporaryDirectory() as work:
        report = Path(work, "report.json")
        command = [sys.executable, "-m", "pip", "install", "--quiet", "--dry-run", "--ignore-installed", "--only-binary", ":all:",
                   "--implementation", "cp", "--python-version", python, "--uploaded-prior-to", moment,
                   "--target", str(Path(work, "none")), "--report", str(report)]
        for platform in platforms:
            command += ["--platform", platform]
        subprocess.run([*command, f"aws-lambda-powertools[all]=={release}"], check=True)
        return [entry["download_info"] for entry in json.loads(report.read_text())["install"]]


def catalog():
    files, layers = {}, []
    for version, release, moment in RELEASES:
        for python in PYTHONS:
            for name, machine in MACHINES.items():
                chosen = []
                for download in resolve(release, moment, python, machine):
                    url, digest = download["url"], download["archive_info"]["hashes"]["sha256"]
                    file = url.rsplit("/", 1)[1]
                    if not url.startswith("https://files.pythonhosted.org/packages/") or not file.endswith(".whl"):
                        raise SystemExit("unexpected source " + url)
                    if REMOVED.match(file):
                        continue
                    chosen.append(file)
                    if files.setdefault(file, {"url": url, "sha256": digest})["sha256"] != digest:
                        raise SystemExit("two files are named " + file)
                layers.append({"name": f"{PUBLISHER}:layer:AWSLambdaPowertoolsPythonV3-python{python.replace('.', '')}-{name}:{version}",
                               "files": sorted(chosen)})
    return {"layers": sorted(layers, key=lambda layer: layer["name"]), "files": dict(sorted(files.items()))}


if __name__ == "__main__":
    Path(sys.argv[1]).write_text(json.dumps(catalog(), indent=1) + "\n")
