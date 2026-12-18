"""Compare the release-1.7 ART bundle with the committed upstream bundle."""

import re
import shutil
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory

PACKAGE = "multicluster-global-hub-operator"
ART_PACKAGE = f"{PACKAGE}-rh"
ART_REGISTRY = "image-registry.openshift-image-registry.svc:5000/multicluster-global-hub"
CSV = Path(f"manifests/{PACKAGE}.clusterserviceversion.yaml")
ANNOTATIONS = Path("metadata/annotations.yaml")

# The image substitutions introduced by bundle PR #2708, in ART CSV order.
IMAGES = {
    "multicluster-globalhub-agent-rhel9": "quay.io/stolostron/multicluster-global-hub-agent:latest",
    "multicluster-globalhub-grafana-rhel9": "quay.io/stolostron/grafana:2.12.0-SNAPSHOT-2024-09-03-21-11-25",
    "multicluster-globalhub-manager-rhel9": "quay.io/stolostron/multicluster-global-hub-manager:latest",
    "multicluster-globalhub-postgres-exporter-rhel9": "quay.io/prometheuscommunity/postgres-exporter:v0.15.0",
    "multicluster-globalhub-rhel9-operator": "quay.io/stolostron/multicluster-global-hub-operator:latest",
    "postgresql-16": "quay.io/stolostron/postgresql-16:9.5-1732622748",
}


def art_image(name):
    return f"{ART_REGISTRY}/{name}:latest"


def replace_line(text, old, new):
    text, count = re.subn(rf"(?m)^{re.escape(old)}$", lambda _: new, text)
    if count != 1:
        raise ValueError(f"expected exactly one upstream line: {old}")
    return text


def apply_art_overlay(expected, downstream):
    csv_path = expected / CSV
    csv = csv_path.read_text(encoding="utf-8")
    version = re.search(r"(?m)^  version: (1\.7\.[0-9]+)$", csv)
    if not version:
        raise ValueError("expected a release-1.7 CSV version")
    version = version[1]
    csv = replace_line(csv, f"  name: {PACKAGE}.v{version}", f"  name: {ART_PACKAGE}.v{version}")
    for name, upstream_image in IMAGES.items():
        image_pattern = re.escape(upstream_image)
        csv, count = re.subn(
            rf"(?m)^( +(?:containerImage|image|value): ){image_pattern}$",
            lambda match: match[1] + art_image(name),
            csv,
        )
        if not count:
            raise ValueError(f"expected upstream image: {upstream_image}")
        if re.search(rf"(?<![\w./:@-]){image_pattern}(?![\w./:@-])", csv):
            raise ValueError(f"upstream image remains after ART substitution: {upstream_image}")
    related_images = "".join(f"\n  - name: {name}\n    image: {art_image(name)}" for name in IMAGES)
    csv = replace_line(csv, "spec:", "spec:\n  relatedImages:" + related_images)
    csv_path.write_text(csv, encoding="utf-8")

    annotations_path = expected / ANNOTATIONS
    key = "  operators.operatorframework.io.bundle.package.v1: "
    annotations_path.write_text(
        replace_line(annotations_path.read_text(encoding="utf-8"), key + PACKAGE, key + ART_PACKAGE),
        encoding="utf-8",
    )

    # Compare the package descriptor too, so a stale currentCSV fails the check.
    (expected / f"{ART_PACKAGE}.package.yaml").write_text(
        f"packageName: {ART_PACKAGE}\n"
        "channels:\n"
        "- name: release-1.7\n"
        f"  currentCSV: {ART_PACKAGE}.v{version}\n"
        "defaultChannel: release-1.7\n",
        encoding="utf-8",
    )

    # ART owns these two files; they have no upstream equivalents.
    for filename in ("art.yaml", "image-references"):
        shutil.copyfile(downstream / filename, expected / filename)


def main(upstream, downstream):
    with TemporaryDirectory(prefix="verify-art-bundle-") as temporary:
        expected = Path(temporary) / "expected-art-bundle"
        shutil.copytree(upstream, expected)
        apply_art_overlay(expected, downstream)
        return subprocess.call(["diff", "-ru", "-I", r"^    createdAt:", str(expected), str(downstream)])


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit("usage: verify-art-bundle.py UPSTREAM_BUNDLE DOWNSTREAM_BUNDLE")
    try:
        sys.exit(main(*map(Path, sys.argv[1:])))
    except (OSError, ValueError) as exc:
        sys.exit(f"verify ART bundle: {exc}")
