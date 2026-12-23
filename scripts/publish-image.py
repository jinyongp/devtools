#!/usr/bin/env python3
"""Publish accepted Docker mode images under one version tag.

Takes the OCI archives the image workflow built and the acceptance records
naming the image each platform accepted. Nothing is pushed unless every
archive holds exactly the accepted image. Platform images are pushed by digest
and one index is tagged with the version. A tag that already names another
index stops the run; the same index continues, so a run can be repeated. The
published tag is then read back anonymously.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile

PLATFORMS = ("amd64", "arm64")
INDEX = "application/vnd.oci.image.index.v1+json"


class Stop(Exception):
    pass


def skopeo(*args, check=True, env=None):
    result = subprocess.run(["skopeo", *args], capture_output=True, text=True, env=env)
    if check and result.returncode != 0:
        raise Stop(f"skopeo {args[0]} failed: {result.stderr.strip()}")
    return result


def archive_image(path, arch):
    """Return the manifest descriptor and config digest of one archive."""
    with tarfile.open(path) as tar:
        read = lambda digest: json.load(tar.extractfile("blobs/" + digest.replace(":", "/")))
        manifests = json.load(tar.extractfile("index.json"))["manifests"]
        if len(manifests) != 1:
            raise Stop(f"{path} holds {len(manifests)} images")
        descriptor = manifests[0]
        manifest = read(descriptor["digest"])
        if "config" not in manifest:
            raise Stop(f"{path} holds an index; build without attestations")
        config = read(manifest["config"]["digest"])
    if (config["os"], config["architecture"]) != ("linux", arch):
        raise Stop(f"{path} is for {config['os']}/{config['architecture']}, not linux/{arch}")
    return {"mediaType": descriptor["mediaType"], "digest": descriptor["digest"], "size": descriptor["size"], "platform": {"architecture": arch, "os": "linux"}}, manifest["config"]["digest"]


def write_index(root, descriptors):
    """Lay out the index alone; its digest depends only on the images."""
    body = json.dumps({"schemaVersion": 2, "mediaType": INDEX, "manifests": descriptors}, separators=(",", ":")).encode()
    (root / "manifest.json").write_bytes(body)
    (root / "version").write_text("Directory Transport Version: 1.1\n")
    return "sha256:" + hashlib.sha256(body).hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True, help="Image repository, such as ghcr.io/jinyongp/devtools")
    parser.add_argument("--version", required=True)
    parser.add_argument("--input", required=True, type=Path, help="Directory with image-ARCH.oci.tar and accepted-ARCH.json")
    parser.add_argument("--plain-http", action="store_true", help="Use a local test registry without TLS")
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?", args.version):
        raise Stop(f"{args.version} is not a version")
    tag = f"docker://{args.repository}:{args.version}"
    to = ["--dest-tls-verify=false"] if args.plain_http else []
    at = ["--tls-verify=false"] if args.plain_http else []

    descriptors = []
    for arch in PLATFORMS:
        descriptor, config = archive_image(args.input / f"image-{arch}.oci.tar", arch)
        accepted = json.loads((args.input / f"accepted-{arch}.json").read_text())
        if accepted != {"version": args.version, "image": accepted.get("image")} or accepted["image"] not in (config, descriptor["digest"]):
            raise Stop(f"{arch} was accepted as {accepted}, but the archive holds {config}")
        descriptors.append(descriptor)

    with tempfile.TemporaryDirectory() as work:
        index = Path(work) / "index"
        index.mkdir()
        digest = write_index(index, descriptors)
        existing = skopeo("inspect", *at, "--raw", tag, check=False)
        if existing.returncode == 0:
            found = "sha256:" + hashlib.sha256(existing.stdout.encode()).hexdigest()
            if found != digest:
                raise Stop(f"{args.repository}:{args.version} already names {found}, not {digest}; publish under a new version")
        elif not re.search(r"manifest unknown|name unknown|NAME_UNKNOWN|MANIFEST_UNKNOWN|not found", existing.stderr):
            # An unreadable tag may exist; never overwrite on a guess.
            raise Stop(f"cannot tell whether {args.repository}:{args.version} exists: {existing.stderr.strip()}")
        else:
            for arch, descriptor in zip(PLATFORMS, descriptors):
                skopeo("copy", *to, "--preserve-digests", f"oci-archive:{args.input}/image-{arch}.oci.tar", f"docker://{args.repository}@{descriptor['digest']}")
            skopeo("copy", *to, "--preserve-digests", "--multi-arch", "index-only", f"dir:{index}", tag)

        # A reader without credentials, as a new user is.
        (Path(work) / "auth.json").write_text("{}")
        anonymous = skopeo("inspect", *at, "--raw", tag, check=False, env={**os.environ, "REGISTRY_AUTH_FILE": str(Path(work) / "auth.json")})
        if anonymous.returncode != 0:
            raise Stop(f"{args.repository}:{args.version} is published but not readable without signing in; make the package public, then run this job again: {anonymous.stderr.strip()}")
        if "sha256:" + hashlib.sha256(anonymous.stdout.encode()).hexdigest() != digest:
            raise Stop("the published tag does not name the accepted images")
    print(json.dumps({"result": "pass", "image": f"{args.repository}:{args.version}", "digest": digest, "platforms": {d["platform"]["architecture"]: d["digest"] for d in descriptors}}))


if __name__ == "__main__":
    try:
        main()
    except Stop as stop:
        sys.exit(f"publish-image: {stop}")
