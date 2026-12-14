#!/usr/bin/env python3
"""Software bill of materials for an AgentOven product, built from what the product ships.

Writes, into --out:
  sbom.cdx.json                  CycloneDX 1.5: every third-party component, its version, licence and package URL
  third-party-licenses.json      the same, compact, with notices, for the dashboard's licences page
  THIRD-PARTY-LICENSES.txt       the licence and NOTICE texts that MIT, BSD and Apache require us to pass on
  sbom-report.md                 what needs a person: unknown licences, copyleft, GPL packages in images

Sources, all read locally (no network):
  --go-binary BIN      modules compiled into a Go binary (its build information), licences from the module cache
  --npm-dir DIR        production dependencies of a package-lock (npm sbom), licence texts from node_modules
  --cargo-dir DIR      normal and build dependencies of a Cargo workspace (cargo metadata --offline)
  --image REF          OS packages (apk or dpkg) and Python packages inside a container image already pulled
  --extra FILE         components listed by hand (models, binaries copied from another image), JSON list

Usage:
  sbom.py --name agentoven --version 0.11.1 --out DIR [--go-binary B ...] [--npm-dir D ...] ...
"""
import argparse
import datetime
import hashlib
import json
import os
import re
import subprocess
import sys
import uuid

LICENSE_FILES = re.compile(r"^(LICEN[CS]E|COPYING|COPYRIGHT|UNLICENSE)([-._].*)?$", re.I)
NOTICE_FILES = re.compile(r"^NOTICE([-._].*)?$", re.I)
COPYLEFT = re.compile(r"\b(A?GPL|LGPL|MPL|EPL|CDDL|SSPL|BUSL|CC-BY-SA|EUPL|OSL|CPAL)", re.I)
MAX_TEXT = 40_000

# Python trove classifiers to SPDX.
CLASSIFIERS = {
    "MIT License": "MIT", "BSD License": "BSD-3-Clause", "Apache Software License": "Apache-2.0",
    "ISC License (ISCL)": "ISC", "Mozilla Public License 2.0 (MPL 2.0)": "MPL-2.0",
    "Python Software Foundation License": "PSF-2.0", "The Unlicense (Unlicense)": "Unlicense",
    "GNU Lesser General Public License v3 (LGPLv3)": "LGPL-3.0-only",
    "GNU General Public License v3 (GPLv3)": "GPL-3.0-only", "GNU General Public License v2 (GPLv2)": "GPL-2.0-only",
    "Historical Permission Notice and Disclaimer (HPND)": "HPND", "Zope Public License": "ZPL-2.1",
}
# Free-text licence names seen in package metadata, to SPDX.
NAMES = {
    "mit": "MIT", "mit license": "MIT", "apache 2.0": "Apache-2.0", "apache-2.0": "Apache-2.0", "apache 2": "Apache-2.0",
    "apache license 2.0": "Apache-2.0", "apache software license": "Apache-2.0", "apache license, version 2.0": "Apache-2.0",
    "bsd": "BSD-3-Clause", "bsd license": "BSD-3-Clause", "new bsd": "BSD-3-Clause", "bsd-3-clause": "BSD-3-Clause",
    "3-clause bsd license": "BSD-3-Clause", "bsd-2-clause": "BSD-2-Clause", "isc": "ISC", "psf": "PSF-2.0",
    "psf-2.0": "PSF-2.0", "mpl-2.0": "MPL-2.0", "mpl 2.0": "MPL-2.0", "lgpl": "LGPL-2.1-or-later", "unlicense": "Unlicense",
}


def run(cmd, cwd=None, check=True):
    r = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True)
    if check and r.returncode != 0:
        sys.exit(f"{' '.join(cmd)} failed: {r.stderr.strip()[:500]}")
    return r.stdout


def classify(text):
    """An SPDX id for a licence text, from phrases each licence always contains."""
    t = re.sub(r"\s+", " ", text)
    if "Apache License" in t and ("Version 2.0" in t or "version 2.0" in t):
        return "Apache-2.0"
    if "Mozilla Public License" in t and "2.0" in t:
        return "MPL-2.0"
    if "GNU LESSER GENERAL PUBLIC LICENSE" in t.upper():
        return "LGPL-3.0-or-later" if "Version 3" in t else "LGPL-2.1-or-later"
    if "GNU AFFERO GENERAL PUBLIC LICENSE" in t.upper():
        return "AGPL-3.0-or-later"
    if "GNU GENERAL PUBLIC LICENSE" in t.upper():
        return "GPL-3.0-or-later" if "Version 3" in t else "GPL-2.0-or-later"
    if "Permission is hereby granted, free of charge" in t:
        return "MIT"
    if "Redistribution and use in source and binary forms" in t:
        return "BSD-3-Clause" if ("Neither the name" in t or "neither the name" in t) else "BSD-2-Clause"
    if ("Permission to use, copy, modify, and/or distribute this software" in t or "ISC License" in t
            or "Permission to use, copy, modify, and distribute this software for any purpose" in t):
        return "ISC"
    if "This is free and unencumbered software released into the public domain" in t:
        return "Unlicense"
    if "CC0" in t or "Creative Commons Zero" in t:
        return "CC0-1.0"
    if "Boost Software License" in t:
        return "BSL-1.0"
    if "zlib" in t.lower() and "This software is provided 'as-is'" in t:
        return "Zlib"
    return None


def read_files(directory, pattern, depth=1):
    """Licence-like files at the top of a package directory: [(file name, text)]."""
    out = []
    if not directory or not os.path.isdir(directory):
        return out
    for name in sorted(os.listdir(directory)):
        p = os.path.join(directory, name)
        if os.path.isfile(p) and pattern.match(name):
            try:
                with open(p, encoding="utf-8", errors="replace") as f:
                    out.append((name, f.read(MAX_TEXT)))
            except OSError:
                pass
    return out


def tidy(lic):
    return re.sub(r"\s+", " ", lic).strip() if lic else lic


def expression(ids):
    ids = sorted({tidy(i) for i in ids if i})
    if not ids:
        return None
    return ids[0] if len(ids) == 1 else " AND ".join(ids)


class Bom:
    def __init__(self, name, version):
        self.name, self.version = name, version
        self.components = {}  # key: (ecosystem, name, version)
        self.texts = {}       # sha -> (title, text)
        self.distros = {}     # image -> (distribution id, version)

    def add(self, ecosystem, name, version, licence, purl, part, licence_texts=(), notices=(), note=None):
        key = (ecosystem, name, version)
        c = self.components.get(key)
        if c is None:
            c = {"ecosystem": ecosystem, "name": name, "version": version or "", "licence": tidy(licence),
                 "purl": purl, "parts": set(), "texts": [], "notices": [], "note": note}
            self.components[key] = c
        c["parts"].add(part)
        licence = tidy(licence)
        if licence and not c["licence"]:
            c["licence"] = licence
        for title, text in licence_texts:
            c["texts"].append(self._text(f"{name} {version} — {title}", text))
        for title, text in notices:
            c["notices"].append(self._text(f"{name} {version} — {title}", text))
        return c

    def _text(self, title, text):
        sha = hashlib.sha256(text.strip().encode()).hexdigest()[:16]
        self.texts.setdefault(sha, (title, text.strip()))
        return sha

    # ── Go ──────────────────────────────────────────────────────────
    def go_binary(self, binary, main_dir):
        modcache = run(["go", "env", "GOMODCACHE"]).strip()
        lines = run(["go", "version", "-m", binary]).splitlines()
        part = os.path.basename(binary)
        gover = lines[0].split(":", 1)[1].strip() if lines else ""
        self.add("golang", "go (standard library)", gover.removeprefix("go"), "BSD-3-Clause",
                 f"pkg:golang/stdlib@{gover.removeprefix('go')}", part,
                 notices=(), licence_texts=read_files(os.path.join(run(["go", "env", "GOROOT"]).strip()), LICENSE_FILES))
        deps = []
        for line in lines:
            f = line.strip().split("\t")
            if f[0] == "dep":
                deps.append([f[1], f[2], None])
            elif f[0] == "=>" and deps:
                deps[-1][2] = (f[1], f[2] if len(f) > 2 else "")
        for path, version, repl in deps:
            local = False
            if repl and (repl[0].startswith(".") or repl[0].startswith("/")):
                d = os.path.normpath(os.path.join(main_dir, repl[0]))
                # A local replacement is our own code (the community control plane inside Pro).
                while d != "/" and not read_files(d, LICENSE_FILES) and not os.path.exists(os.path.join(d, ".git")):
                    d = os.path.dirname(d)
                version = "(local)"
                local = True
            else:
                if repl:
                    path_dir, version = repl[0], repl[1]
                else:
                    path_dir = path
                esc = re.sub(r"[A-Z]", lambda m: "!" + m.group().lower(), path_dir)
                d = os.path.join(modcache, f"{esc}@{version}")
            texts = read_files(d, LICENSE_FILES)
            if not texts:  # a module inside a repository: the licence is at the repository root
                up = d
                for _ in range(3):
                    up = os.path.dirname(up)
                    if "@" in os.path.basename(up) or up == modcache:
                        break
                    texts = read_files(up, LICENSE_FILES)
                    if texts:
                        break
            ids = [classify(t) for _, t in texts]
            lic = expression(ids)
            if local and not lic:  # our own module, built from a sibling checkout, with no open licence
                lic = "LicenseRef-AgentOven-Proprietary"
            self.add("golang", path, version, lic, f"pkg:golang/{path}@{version}", part,
                     licence_texts=texts, notices=read_files(d, NOTICE_FILES))

    # ── npm ─────────────────────────────────────────────────────────
    def npm(self, directory, part):
        doc = json.loads(run(["npm", "sbom", "--omit", "dev", "--sbom-format", "cyclonedx"], cwd=directory))
        for comp in doc.get("components", []):
            ids = []
            for l in comp.get("licenses", []):
                if "license" in l:
                    ids.append(l["license"].get("id") or NAMES.get((l["license"].get("name") or "").lower()) or l["license"].get("name"))
                elif "expression" in l:
                    ids.append(l["expression"])
            name = (comp.get("group") + "/" if comp.get("group") else "") + comp["name"]
            pkgdir = os.path.join(directory, "node_modules", name)
            self.add("npm", name, comp.get("version", ""), expression(ids), comp.get("purl"), part,
                     licence_texts=read_files(pkgdir, LICENSE_FILES), notices=read_files(pkgdir, NOTICE_FILES))

    # ── Cargo ───────────────────────────────────────────────────────
    def cargo(self, directory, part, target=None):
        cmd = ["cargo", "metadata", "--format-version", "1", "--offline", "--locked"]
        if target:  # only what is compiled for that platform (an image's crates, not every platform's)
            cmd += ["--filter-platform", target]
        meta = json.loads(run(cmd, cwd=directory))
        pkgs = {p["id"]: p for p in meta["packages"]}
        nodes = {n["id"]: n for n in meta["resolve"]["nodes"]}
        members = set(meta["workspace_members"])
        seen, todo = set(), list(members)
        while todo:
            i = todo.pop()
            if i in seen:
                continue
            seen.add(i)
            for dep in nodes[i]["deps"]:
                if any(k["kind"] in (None, "build") for k in dep["dep_kinds"]):
                    todo.append(dep["pkg"])
        for i in sorted(seen - members):
            p = pkgs[i]
            d = os.path.dirname(p["manifest_path"])
            lic = p.get("license") or expression([classify(t) for _, t in read_files(d, LICENSE_FILES)])
            if lic:
                lic = lic.replace("/", " OR ")
            self.add("cargo", p["name"], p["version"], lic, f"pkg:cargo/{p['name']}@{p['version']}", part,
                     licence_texts=read_files(d, LICENSE_FILES), notices=read_files(d, NOTICE_FILES))

    # ── container images ────────────────────────────────────────────
    def image(self, ref):
        part = ref
        rel = subprocess.run(["docker", "run", "--rm", "--entrypoint", "cat", ref, "/etc/os-release"],
                             capture_output=True, text=True).stdout
        distro = dict(l.split("=", 1) for l in rel.splitlines() if "=" in l)
        dist_id = distro.get("ID", "").strip('"')
        dist_ver = distro.get("VERSION_ID", "").strip('"')
        self.distros[ref] = (dist_id, dist_ver)
        apk = subprocess.run(["docker", "run", "--rm", "--entrypoint", "cat", ref, "/lib/apk/db/installed"],
                             capture_output=True, text=True)
        if apk.returncode == 0 and apk.stdout.strip():
            for block in apk.stdout.split("\n\n"):
                f = dict(l.split(":", 1) for l in block.splitlines() if len(l) > 2 and l[1] == ":")
                if "P" in f:
                    lic = f.get("L", "").replace(" AND ", " AND ").strip() or None
                    self.add("apk", f["P"], f.get("V", ""), lic, f"pkg:apk/alpine/{f['P']}@{f.get('V', '')}", part,
                             note="licence text in the image under /usr/share/licenses or the package")
        else:
            script = ('for s in /var/lib/dpkg/status; do [ -f $s ] || exit 0; done; '
                      'dpkg-query -W -f=\'${Package}\\t${Version}\\n\' 2>/dev/null | while IFS="$(printf \'\\t\')" read p v; do '
                      'c=/usr/share/doc/$p/copyright; '
                      'l=$(grep -h -m5 "^License:" $c 2>/dev/null | sed "s/^License: *//" | sort -u | tr "\\n" "|"); '
                      '[ -n "$l" ] || l="TEXT:$(head -c 6000 $c 2>/dev/null | base64 | tr -d "\\n")"; '
                      'printf "%s\\t%s\\t%s\\n" "$p" "$v" "$l"; done')
            deb = subprocess.run(["docker", "run", "--rm", "--entrypoint", "sh", ref, "-c", script],
                                 capture_output=True, text=True)
            for line in deb.stdout.splitlines():
                p, v, l = (line.split("\t") + ["", "", ""])[:3]
                if l.startswith("TEXT:"):  # a copyright file that is not machine-readable: read the text
                    import base64
                    text = base64.b64decode(l[5:] or b"").decode("utf-8", "replace")
                    l = classify(text) or ""
                ids = [x.strip() for x in l.split("|") if x.strip()]
                lic = " AND ".join(sorted(set(ids))) if ids else None
                self.add("deb", p, v, lic, f"pkg:deb/{dist_id or 'debian'}/{p}@{v}", part,
                         note="licence text in the image under /usr/share/doc/<package>/copyright")
        py = ("import json,importlib.metadata as m\n"
              "out=[]\n"
              "for d in m.distributions():\n"
              "  md=d.metadata\n"
              "  cl=[c.split(' :: ')[-1] for c in (md.get_all('Classifier') or []) if c.startswith('License ::')]\n"
              "  out.append([md['Name'],d.version,md.get('License-Expression') or '',(md.get('License') or '')[:200],cl])\n"
              "print(json.dumps(out))")
        r = subprocess.run(["docker", "run", "--rm", "--entrypoint", "python", ref, "-c", py], capture_output=True, text=True)
        if r.returncode == 0:
            for name, version, expr, free, cls in json.loads(r.stdout):
                lic = expr or NAMES.get(free.strip().lower()) or expression([CLASSIFIERS.get(c) for c in cls]) \
                    or (free.strip() if free and len(free) < 60 and "\n" not in free else None)
                self.add("pypi", name, version, lic, f"pkg:pypi/{name.lower()}@{version}", part,
                         note="licence text in the image, in the package's dist-info")

    # ── by hand ─────────────────────────────────────────────────────
    def extra(self, path):
        for e in json.load(open(path)):
            texts = []
            if e.get("license_file") and os.path.exists(e["license_file"]):
                texts = [(os.path.basename(e["license_file"]), open(e["license_file"], encoding="utf-8", errors="replace").read(MAX_TEXT))]
            self.add(e["ecosystem"], e["name"], e.get("version", ""), e["licence"], e.get("purl"), e["part"],
                     licence_texts=texts, note=e.get("note"))

    # ── output ──────────────────────────────────────────────────────
    def write(self, out):
        os.makedirs(out, exist_ok=True)
        now = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0).isoformat()
        comps = sorted(self.components.values(), key=lambda c: (c["ecosystem"], c["name"].lower(), c["version"]))
        cdx = {
            "bomFormat": "CycloneDX", "specVersion": "1.5", "serialNumber": f"urn:uuid:{uuid.uuid4()}", "version": 1,
            "metadata": {"timestamp": now, "tools": [{"name": "agentoven scripts/sbom/sbom.py"}],
                         "component": {"type": "application", "name": self.name, "version": self.version}},
            "components": [],
        }
        for c in comps:
            item = {"type": "library", "name": c["name"], "version": c["version"],
                    "properties": [{"name": "agentoven:ecosystem", "value": c["ecosystem"]}] +
                                  [{"name": "agentoven:part", "value": p} for p in sorted(c["parts"])]}
            if c["purl"]:
                item["purl"] = c["purl"]
                item["bom-ref"] = c["purl"]
            if c["licence"]:
                lic = c["licence"]
                simple = re.fullmatch(r"[A-Za-z0-9.+-]+", lic) is not None
                item["licenses"] = [{"license": {"id": lic}}] if simple else [{"expression": lic}]
            cdx["components"].append(item)
        with open(os.path.join(out, "sbom.cdx.json"), "w") as f:
            json.dump(cdx, f, indent=1)

        notices = {}
        for c in comps:
            for sha in c["notices"]:
                notices[sha] = {"title": self.texts[sha][0], "text": self.texts[sha][1]}
        compact = {
            "product": self.name, "version": self.version, "generated": now,
            "components": [{"n": c["name"], "v": c["version"], "l": c["licence"] or "unknown", "e": c["ecosystem"],
                            "p": sorted(c["parts"])} for c in comps],
            "notices": list(notices.values()),
        }
        with open(os.path.join(out, "third-party-licenses.json"), "w") as f:
            json.dump(compact, f, separators=(",", ":"))

        with open(os.path.join(out, "THIRD-PARTY-LICENSES.txt"), "w") as f:
            f.write(f"{self.name} {self.version}: third-party software\nGenerated {now} by scripts/sbom/sbom.py.\n\n"
                    "Each component below is listed with its licence. The full licence and NOTICE texts that come "
                    "with the components follow the list. Operating-system and Python packages inside container "
                    "images carry their own licence texts in the image.\n\n")
            for c in comps:
                f.write(f"{c['ecosystem']:<7} {c['name']} {c['version']}  {c['licence'] or 'licence not stated'}\n")
            done = set()
            for c in comps:
                for sha in c["texts"] + c["notices"]:
                    if sha in done:
                        continue
                    done.add(sha)
                    title, text = self.texts[sha]
                    f.write("\n" + "=" * 78 + f"\n{title}\n" + "=" * 78 + f"\n{text}\n")

        gpl_os = [c for c in comps if c["ecosystem"] in ("apk", "deb") and c["licence"] and re.search(r"GPL", c["licence"])]
        if gpl_os:
            with open(os.path.join(out, "THIRD-PARTY-LICENSES.txt"), "a") as f:
                f.write("\n" + "=" * 78 + "\nSource code of GPL and LGPL packages in the container images\n" + "=" * 78 + "\n"
                        "These operating-system packages are included unmodified, as built by their distribution. Their "
                        "complete corresponding source code is published by the distribution at the addresses below.\n\n")
                for c in gpl_os:
                    for img in sorted(c["parts"]):
                        did, dver = self.distros.get(img, ("", ""))
                        f.write(f"{c['name']} {c['version']} ({c['licence']}), image {img}: {source_url(c, did, dver)}\n")
        unknown = [c for c in comps if not c["licence"]]
        os_pkgs = ("apk", "deb")
        copyleft = [c for c in comps if c["ecosystem"] not in os_pkgs and c["licence"] and COPYLEFT.search(c["licence"])]
        by = {}
        for c in comps:
            by[c["licence"] or "unknown"] = by.get(c["licence"] or "unknown", 0) + 1
        with open(os.path.join(out, "sbom-report.md"), "w") as f:
            f.write(f"# {self.name} {self.version}: SBOM report\n\nGenerated {now}. {len(comps)} components.\n\n")
            f.write("## By licence\n\n| Licence | Components |\n|---|---|\n")
            for k, v in sorted(by.items(), key=lambda kv: -kv[1]):
                f.write(f"| {k} | {v} |\n")
            f.write(f"\n## Licence not found ({len(unknown)})\n\n")
            for c in unknown:
                f.write(f"- {c['ecosystem']} `{c['name']}` {c['version']} ({', '.join(sorted(c['parts']))})\n")
            f.write(f"\n## GPL packages inside the images ({len(gpl_os)})\n\nShipping an image distributes these. "
                    "THIRD-PARTY-LICENSES.txt names where their source is published; whether to add a written offer "
                    "of the source is a legal decision.\n\n")
            for c in gpl_os:
                f.write(f"- {c['ecosystem']} `{c['name']}` {c['version']}: {c['licence']}\n")
            f.write(f"\n## Copyleft or weak copyleft in application dependencies ({len(copyleft)})\n\n"
                    "Operating-system packages are listed in the section above instead.\n\n")
            for c in copyleft:
                f.write(f"- {c['ecosystem']} `{c['name']}` {c['version']}: {c['licence']} ({', '.join(sorted(c['parts']))})\n")
        return len(comps), len(unknown), len(copyleft), len(notices)


def source_url(c, dist_id, dist_ver):
    if c["ecosystem"] == "apk":
        branch = "v" + ".".join(dist_ver.split(".")[:2]) if dist_ver else "master"
        return f"https://gitlab.alpinelinux.org/alpine/aports (branch {branch}-stable), package {c['name']}"
    if dist_id == "ubuntu":
        return f"https://launchpad.net/ubuntu/+source/{c['name']}"
    return f"https://sources.debian.org/src/{c['name']}/"


def main():
    a = argparse.ArgumentParser()
    a.add_argument("--name", required=True)
    a.add_argument("--version", required=True)
    a.add_argument("--out", required=True)
    a.add_argument("--go-binary", action="append", default=[], help="BIN=MAIN_MODULE_DIR")
    a.add_argument("--npm-dir", action="append", default=[], help="DIR=PART")
    a.add_argument("--cargo-dir", action="append", default=[], help="DIR=PART[=TARGET TRIPLE]")
    a.add_argument("--image", action="append", default=[])
    a.add_argument("--extra", action="append", default=[])
    args = a.parse_args()
    bom = Bom(args.name, args.version)
    for spec in args.go_binary:
        b, d = spec.split("=", 1)
        bom.go_binary(b, d)
    for spec in args.npm_dir:
        d, part = spec.split("=", 1)
        bom.npm(d, part)
    for spec in args.cargo_dir:
        d, part, *target = spec.split("=")
        bom.cargo(d, part, target[0] if target else None)
    for ref in args.image:
        bom.image(ref)
    for e in args.extra:
        bom.extra(e)
    n, unknown, copyleft, notices = bom.write(args.out)
    print(f"{args.name} {args.version}: {n} components, {unknown} without a licence found, {copyleft} copyleft (application), "
          f"{notices} NOTICE texts -> {args.out}")


if __name__ == "__main__":
    main()
