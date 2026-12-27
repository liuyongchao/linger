"""Fetch the pinned Kit modules and runtime data for native Computer tests."""

import hashlib
import io
import json
import pathlib
import re
import sys
import tarfile
import tempfile
import urllib.request


def unpack(source, archive, destination):
    if (
        len(archive) != source["bytes"]
        or hashlib.sha256(archive).hexdigest() != source["sha256"]
    ):
        raise ValueError("LocalModels test Kit archive does not match the Desktop pin")
    package = pathlib.PurePosixPath("package/modules/localmodels")
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as kit:
        for entry in kit:
            path = pathlib.PurePosixPath(entry.name)
            if not entry.isfile() or not path.is_relative_to(package):
                continue
            relative = path.relative_to(package)
            if not all(part.isidentifier() for part in relative.parent.parts):
                continue
            # The server imports subpackages and reads catalog data and chat
            # templates relative to its modules when computing library status.
            if not (
                (relative.suffix == ".py" and relative.stem.isidentifier())
                or re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*\.(json|jinja)", relative.name)
            ):
                continue
            target = destination / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            with kit.extractfile(entry) as data:
                target.write_bytes(data.read())


def prepare(source, cache):
    # Keep complete runtimes separate from flat module caches for the same pin.
    root = cache / ("runtime-" + source["sha256"])
    if root.is_dir():
        return root
    for url in [source["url"], *source.get("mirrors", [])]:
        try:
            with urllib.request.urlopen(url, timeout=45) as response:
                archive = response.read(source["bytes"] + 1)
            with tempfile.TemporaryDirectory(dir=cache) as temp:
                staging = pathlib.Path(temp) / "modules"
                package = staging / "localmodels"
                package.mkdir(parents=True)
                unpack(source, archive, package)
                staging.rename(root)
            return root
        except (OSError, ValueError, tarfile.TarError) as error:
            last_error = error
    raise RuntimeError("Cannot fetch the pinned LocalModels test Kit") from last_error


def main():
    target = {"win32": "win32-x64", "darwin": "darwin-arm64"}.get(sys.platform, "linux-x64")
    distribution = (
        pathlib.Path(__file__).resolve().parents[4] / "desktop" / "distribution"
    )
    source = json.loads((distribution / f"{target}.json").read_text(encoding="utf-8"))[
        "localmodelsTool"
    ]
    print(prepare(source, pathlib.Path(sys.argv[1])))


if __name__ == "__main__":
    main()
