#!/usr/bin/env python3
"""Build luci-app-nikki-mcp-bundle ipk.

Pipeline:
  1. Fetch the Nikki official feed Packages index, resolve the four
     official packages (mihomo-meta, nikki, luci-app-nikki,
     luci-i18n-nikki-zh-cn), download them and verify SHA256.
     Also fetch yq from the ImmortalWrt feed: nikki needs it at
     runtime but self-built firmware feeds may not carry it, so it
     is bundled into the package instead of being a Depends.
  2. Cross-compile Nikki MCP (Go, arm64) and assemble its ipk.
  3. Merge the five ipks into one bundle ipk (files + control +
     maintainer scripts). Upstream scripts/binaries are only
     unpacked and merged as text/files, never executed here.
  4. Verify: payload file list equals the union of the five inputs,
     control fields sane, maintainer scripts pass `sh -n`.

Usage:
  python3 scripts/build-bundle.py              # full build into dist/
  python3 scripts/build-bundle.py --check-only # print version combo only

Environment:
  GO       path to go binary (default: go from PATH)
  UPX_BIN  path to upx binary (optional; compresses the MCP binary)
  FEED_URL Nikki feed base (default below)
  YQ_FEED_URL ImmortalWrt packages feed base for yq (default below)
"""
import argparse
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FEED_URL = os.environ.get(
    "FEED_URL",
    "https://nikkinikki.pages.dev/openwrt-24.10/aarch64_cortex-a53/nikki")
YQ_FEED_URL = os.environ.get(
    "YQ_FEED_URL",
    "https://downloads.immortalwrt.org/releases/24.10-SNAPSHOT"
    "/packages/aarch64_cortex-a53/packages")
ARCH = "aarch64_cortex-a53"
OFFICIAL = ["mihomo-meta", "nikki", "luci-app-nikki",
            "luci-i18n-nikki-zh-cn"]
INTERNAL = {"nikki", "luci-app-nikki", "mihomo", "mihomo-meta",
            "luci-app-nikki-mcp", "luci-i18n-nikki-zh-cn", "yq"}
DIST = os.path.join(REPO, "dist")
CACHE = os.path.join(REPO, ".cache")


def mcp_version():
    with open(os.path.join(REPO, "mcp", "src", "main.go")) as f:
        m = re.search(r'const version = "([^"]+)"', f.read())
    if not m:
        raise SystemExit("cannot find MCP version in mcp/src/main.go")
    return m.group(1)


def fetch(url):
    req = urllib.request.Request(url, headers={"User-Agent": "nikki-mcp-bundle"})
    with urllib.request.urlopen(req, timeout=120) as r:
        return r.read()


def parse_packages(text):
    pkgs = {}
    for stanza in text.split("\n\n"):
        fields = {}
        key = None
        for line in stanza.splitlines():
            if line[:1] in (" ", "\t") and key:
                fields[key] += "\n" + line
            elif ":" in line:
                key, _, val = line.partition(":")
                fields[key.strip()] = val.strip()
        if "Package" in fields:
            pkgs[fields["Package"]] = fields
    return pkgs


def upstream():
    index = parse_packages(fetch(FEED_URL + "/Packages").decode())
    out = {}
    for name in OFFICIAL:
        if name not in index:
            raise SystemExit(f"{name} not found in feed index {FEED_URL}")
        out[name] = index[name]
    return out


def version_combo(up):
    """Stable string identifying the bundle contents."""
    luci = up["luci-app-nikki"]["Version"].split("-")[0]
    return {
        "nikki_luci": luci,
        "nikki": up["nikki"]["Version"],
        "mihomo_meta": up["mihomo-meta"]["Version"],
        "i18n_zh_cn": up["luci-i18n-nikki-zh-cn"]["Version"],
        "mcp": mcp_version(),
        "tag": f"v{luci}-mcp{mcp_version()}",
    }


def download_official(up):
    os.makedirs(CACHE, exist_ok=True)
    paths = {}
    for name in OFFICIAL:
        info = up[name]
        dest = os.path.join(CACHE, info["Filename"])
        if not (os.path.exists(dest)
                and hashlib.sha256(open(dest, "rb").read()).hexdigest()
                == info.get("SHA256sum")):
            print(f"download {info['Filename']}")
            data = fetch(FEED_URL + "/" + info["Filename"])
            digest = hashlib.sha256(data).hexdigest()
            if info.get("SHA256sum") and digest != info["SHA256sum"]:
                raise SystemExit(
                    f"sha256 mismatch for {info['Filename']}: "
                    f"{digest} != {info['SHA256sum']}")
            with open(dest, "wb") as f:
                f.write(data)
        paths[name] = dest
    return paths


def download_yq():
    """Resolve yq from the ImmortalWrt feed index, download + verify."""
    index = parse_packages(fetch(YQ_FEED_URL + "/Packages").decode())
    if "yq" not in index:
        raise SystemExit(f"yq not found in feed index {YQ_FEED_URL}")
    info = index["yq"]
    os.makedirs(CACHE, exist_ok=True)
    dest = os.path.join(CACHE, info["Filename"])
    if not (os.path.exists(dest)
            and hashlib.sha256(open(dest, "rb").read()).hexdigest()
            == info.get("SHA256sum")):
        print(f"download {info['Filename']}")
        data = fetch(YQ_FEED_URL + "/" + info["Filename"])
        digest = hashlib.sha256(data).hexdigest()
        if info.get("SHA256sum") and digest != info["SHA256sum"]:
            raise SystemExit(
                f"sha256 mismatch for {info['Filename']}: "
                f"{digest} != {info['SHA256sum']}")
        with open(dest, "wb") as f:
            f.write(data)
    print(f"yq {info['Version']} from {YQ_FEED_URL}")
    return dest, info["Version"]


def make_tar(src_dir, out_path):
    # GNU_FORMAT, not the default PAX_FORMAT: opkg's tar rejects pax
    # extended headers ("Unknown typeflag: 0x78") and then reports
    # the package as unknown / wrong architecture.
    with tarfile.open(out_path, "w:gz", format=tarfile.GNU_FORMAT) as tar:
        for dirpath, dirnames, filenames in os.walk(src_dir):
            dirnames.sort()
            for dn in list(dirnames):
                full = os.path.join(dirpath, dn)
                arc = "./" + os.path.relpath(full, src_dir)
                ti = tar.gettarinfo(full, arc)
                ti.uid = ti.gid = 0
                ti.uname = ti.gname = "root"
                tar.addfile(ti)
                if os.path.islink(full):
                    dirnames.remove(dn)
            for fn in sorted(filenames):
                full = os.path.join(dirpath, fn)
                arc = "./" + os.path.relpath(full, src_dir)
                ti = tar.gettarinfo(full, arc)
                ti.uid = ti.gid = 0
                ti.uname = ti.gname = "root"
                if ti.isfile():
                    with open(full, "rb") as f:
                        tar.addfile(ti, f)
                else:
                    tar.addfile(ti)


def assemble_ipk(root, ctrl, out_path):
    stage = out_path + ".stage"
    os.makedirs(stage, exist_ok=True)
    data_tgz = os.path.join(stage, "data.tar.gz")
    ctrl_tgz = os.path.join(stage, "control.tar.gz")
    make_tar(root, data_tgz)
    make_tar(ctrl, ctrl_tgz)
    with tarfile.open(out_path, "w:gz", format=tarfile.GNU_FORMAT) as tar:
        ti = tarfile.TarInfo("./debian-binary")
        ti.size = 4
        ti.mode = 0o644
        tar.addfile(ti, io.BytesIO(b"2.0\n"))
        for name, path in [("./control.tar.gz", ctrl_tgz),
                           ("./data.tar.gz", data_tgz)]:
            ti = tar.gettarinfo(path, name)
            ti.uid = ti.gid = 0
            ti.uname = ti.gname = "root"
            with open(path, "rb") as f:
                tar.addfile(ti, f)
    shutil.rmtree(stage)


def build_mcp_ipk(work):
    ver = mcp_version()
    go = os.environ.get("GO", "go")
    root = os.path.join(work, "mcp-root")
    ctrl = os.path.join(work, "mcp-control")
    shutil.copytree(os.path.join(REPO, "mcp", "package", "root"), root)
    view = os.path.join(root, "www", "luci-static", "resources", "view")
    os.makedirs(view)
    shutil.copytree(
        os.path.join(REPO, "mcp", "package", "htdocs", "luci-static",
                     "resources", "view", "nikki_mcp"),
        os.path.join(view, "nikki_mcp"))
    binary = os.path.join(root, "usr", "bin", "nikki-mcp")
    os.makedirs(os.path.dirname(binary), exist_ok=True)
    env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="arm64")
    subprocess.run([go, "build", "-trimpath", "-ldflags=-s -w",
                    "-o", binary, "."],
                   cwd=os.path.join(REPO, "mcp", "src"), env=env,
                   check=True)
    upx = os.environ.get("UPX_BIN", "")
    if upx:
        subprocess.run([upx, "--best", "--lzma", "-q", binary], check=True)
    for rel in ["usr/bin/nikki-mcp", "etc/init.d/nikki-mcp",
                "etc/uci-defaults/99_nikki_mcp",
                "usr/libexec/rpcd/luci.nikki_mcp"]:
        os.chmod(os.path.join(root, rel), 0o755)
    for dirpath, dirnames, filenames in os.walk(root):
        os.chmod(dirpath, 0o755)
        for fn in filenames:
            p = os.path.join(dirpath, fn)
            if not os.access(p, os.X_OK):
                os.chmod(p, 0o644)
    installed = int(subprocess.check_output(
        ["du", "-sk", root]).split()[0])
    os.makedirs(ctrl)
    with open(os.path.join(ctrl, "control"), "w") as f:
        f.write(f"""Package: luci-app-nikki-mcp
Version: {ver}-1
Architecture: {ARCH}
Maintainer: nikki-mcp
Section: luci
Priority: optional
Depends: libc, luci-base, rpcd
Installed-Size: {installed}
Description: MCP server for Nikki/mihomo on OpenWrt.
 Lets an AI agent manage Nikki through the Model Context Protocol
 over HTTP. Read-only by default; Bearer token auth.
""")
    with open(os.path.join(ctrl, "conffiles"), "w") as f:
        f.write("/etc/config/nikki-mcp\n")
    postinst = """#!/bin/sh
[ -n "$IPKG_INSTROOT" ] && exit 0
/etc/init.d/nikki-mcp enable 2>/dev/null || true
if pidof nikki-mcp >/dev/null 2>&1; then
\t/etc/init.d/nikki-mcp restart 2>/dev/null || true
else
\t/etc/init.d/nikki-mcp start 2>/dev/null || true
fi
rm -f /tmp/luci-indexcache /tmp/luci-modulecache 2>/dev/null
/etc/init.d/rpcd restart 2>/dev/null || true
exit 0
"""
    prerm = """#!/bin/sh
[ -n "$IPKG_INSTROOT" ] && exit 0
/etc/init.d/nikki-mcp stop 2>/dev/null || true
/etc/init.d/nikki-mcp disable 2>/dev/null || true
exit 0
"""
    for name, text in [("postinst", postinst), ("prerm", prerm)]:
        p = os.path.join(ctrl, name)
        with open(p, "w") as f:
            f.write(text)
        os.chmod(p, 0o755)
    out = os.path.join(work, f"luci-app-nikki-mcp_{ver}-1_{ARCH}.ipk")
    assemble_ipk(root, ctrl, out)
    print(f"built MCP ipk {out}")
    return out


def read_ipk(path):
    with tarfile.open(path, "r:gz") as outer:
        names = outer.getnames()
        ctrl_tar = outer.extractfile(
            next(n for n in names if n.endswith("control.tar.gz"))).read()
        data_tar = outer.extractfile(
            next(n for n in names if n.endswith("data.tar.gz"))).read()
    control = {}
    with tarfile.open(fileobj=io.BytesIO(ctrl_tar), mode="r:gz") as ct:
        for m in ct.getmembers():
            if m.isfile():
                control[os.path.basename(m.name)] = ct.extractfile(m).read()
    return control, data_tar


def parse_control(text):
    fields, key = {}, None
    for line in text.splitlines():
        if line[:1] in (" ", "\t") and key:
            fields[key] += "\n" + line
        elif ":" in line:
            key, _, val = line.partition(":")
            fields[key.strip()] = val.strip()
    return fields


def merge(packages, combo, work):
    """packages: ordered list of (name, ipk_path). Returns bundle path."""
    root = os.path.join(work, "bundle-root")
    ctrl = os.path.join(work, "bundle-control")
    os.makedirs(root)
    os.makedirs(ctrl)
    depends, conffiles, seen, conflicts = [], [], {}, []
    for pkg, path in packages:
        control, data_tar = read_ipk(path)
        fields = parse_control(control["control"].decode())
        print(f"== {pkg} {fields.get('Version')}")
        for dep in fields.get("Depends", "").split(","):
            dep = dep.strip()
            # strip version constraints like "libc (>= 1.0)" if present
            dep_name = dep.split()[0] if dep else ""
            # Drop firewall4/kmod-*: self-built firmware feeds often
            # have no kmod packages (separate kmods archive), and
            # listing them makes opkg refuse the whole bundle.
            if dep_name == "firewall4" or dep_name.startswith("kmod-"):
                continue
            if dep and dep_name not in INTERNAL and dep not in depends:
                depends.append(dep)
        if "conffiles" in control:
            for line in control["conffiles"].decode().splitlines():
                line = line.strip()
                if line and line not in conffiles:
                    conffiles.append(line)
        with tarfile.open(fileobj=io.BytesIO(data_tar), mode="r:gz") as dt:
            for m in dt.getmembers():
                name = m.name[2:] if m.name.startswith("./") else m.name
                if not name or name == ".":
                    continue
                if name.startswith("/") or ".." in name.split("/"):
                    raise SystemExit(f"unsafe path {m.name} in {pkg}")
                digest = None
                if m.isfile():
                    digest = hashlib.sha256(
                        dt.extractfile(m).read()).hexdigest()
                info = (pkg, m.size, digest, oct(m.mode), m.type,
                        m.linkname if (m.issym() or m.islnk()) else None)
                if name in seen:
                    if seen[name][1:] != info[1:]:
                        conflicts.append((name, seen[name], info))
                    continue
                seen[name] = info
                dest = os.path.join(root, name)
                os.makedirs(os.path.dirname(dest), exist_ok=True)
                if m.isdir():
                    os.makedirs(dest, exist_ok=True)
                    os.chmod(dest, m.mode)
                elif m.issym():
                    if os.path.lexists(dest):
                        os.unlink(dest)
                    os.symlink(m.linkname, dest)
                elif m.isfile():
                    with open(dest, "wb") as f:
                        shutil.copyfileobj(dt.extractfile(m), f)
                    os.chmod(dest, m.mode)
    if conflicts:
        for c in conflicts:
            print("CONFLICT", c)
        raise SystemExit(f"{len(conflicts)} conflicting paths, aborting")

    # One menu entry: move the MCP page under the Nikki menu as a
    # sub-page (tab) instead of a second top-level "Nikki MCP" entry.
    # Nikki's parent is firstchild with children order 10..60
    # (config/profile/mixin/proxy/editor/log), so MCP goes at 70.
    # Only the bundle transforms this; the standalone MCP package
    # keeps its own top-level entry.
    menu_rel = "usr/share/luci/menu.d/luci-app-nikki-mcp.json"
    menu_path = os.path.join(root, menu_rel)
    with open(menu_path) as f:
        mcp_menu = json.load(f)
    entry = mcp_menu.pop("admin/services/nikki_mcp")
    entry["title"] = "MCP"
    entry["order"] = 70
    mcp_menu["admin/services/nikki/mcp"] = entry
    with open(menu_path, "w") as f:
        json.dump(mcp_menu, f, indent=4)
        f.write("\n")
    print("menu: MCP page moved to admin/services/nikki/mcp (order 70)")

    # App version display: luci.nikki's version method queries the
    # installed package by the name "luci-app-nikki", which does not
    # exist under the bundle (Provides does not match list-installed),
    # so the LuCI status page showed a blank plugin version. Fall
    # back to the bundle package name. Assert the upstream text so a
    # future upstream restructure fails the build instead of silently
    # shipping a blank version again.
    rpcd_rel = "usr/share/rpcd/ucode/luci.nikki"
    rpcd_path = os.path.join(root, rpcd_rel)
    with open(rpcd_path) as f:
        rpcd_text = f.read()
    version_queries = [
        ("opkg list-installed luci-app-nikki | cut -d \" \" -f 3",
         "{ opkg list-installed luci-app-nikki; "
         "opkg list-installed luci-app-nikki-mcp-bundle; } "
         "| head -n 1 | cut -d \" \" -f 3"),
        ("apk list -I luci-app-nikki | cut -d \" \" -f 1 "
         "| cut -d \"-\" -f 4",
         "{ apk list -I luci-app-nikki; "
         "apk list -I luci-app-nikki-mcp-bundle; } "
         "| head -n 1 | cut -d \" \" -f 1 "
         "| sed -e \"s/^luci-app-nikki-mcp-bundle-//\" "
         "-e \"s/^luci-app-nikki-//\""),
    ]
    for old_query, new_query in version_queries:
        if rpcd_text.count(old_query) != 1:
            raise SystemExit(
                "luci.nikki version query not found exactly once, "
                f"upstream structure changed: {old_query!r}")
        rpcd_text = rpcd_text.replace(old_query, new_query)
        if new_query not in rpcd_text or old_query in rpcd_text:
            raise SystemExit(
                f"luci.nikki version query transform failed: {old_query!r}")
    with open(rpcd_path, "w") as f:
        f.write(rpcd_text)
    print("rpcd: version query falls back to bundle package name")

    installed = int(subprocess.check_output(
        ["du", "-sb", root]).split()[0])
    luci_ver = combo["nikki_luci"]
    control_text = f"""Package: luci-app-nikki-mcp-bundle
Version: {luci_ver}-6
Architecture: {ARCH}
Maintainer: nikki-mcp bundle (Nikki by nikkinikki-org)
Section: luci
Priority: optional
Depends: {", ".join(depends)}
Provides: nikki, luci-app-nikki, mihomo, mihomo-meta, luci-app-nikki-mcp, luci-i18n-nikki-zh-cn, yq
Conflicts: nikki, luci-app-nikki, mihomo-meta, mihomo-alpha, luci-app-nikki-mcp, luci-i18n-nikki-zh-cn, yq
Alternatives: 300:/usr/bin/mihomo:/usr/libexec/mihomo
License: GPL3.0+
Installed-Size: {installed}
Description: Nikki {luci_ver} with Nikki MCP {combo['mcp']} in one package.
 Contains nikki {combo['nikki']}, mihomo-meta {combo['mihomo_meta']},
 luci-app-nikki {luci_ver}, luci-i18n-nikki-zh-cn,
 luci-app-nikki-mcp {combo['mcp']} (MCP server for AI agents)
 and yq (bundled; remove a separately installed yq first).
 MCP is read-only by default; its Bearer token is generated
 on first start and shown in LuCI > Services > Nikki > MCP.
 Transparent proxy needs nft tproxy/socket/dummy/tun kernel
 modules; if not built into the firmware, install the matching
 kmod packages from the firmware kmods archive. Check with:
 lsmod | grep -E "nft_tproxy|nft_socket|dummy|tun"
"""
    with open(os.path.join(ctrl, "control"), "w") as f:
        f.write(control_text)
    with open(os.path.join(ctrl, "conffiles"), "w") as f:
        f.write("\n".join(conffiles) + "\n")

    postinst = """#!/bin/sh
# Merged postinst: the four official packages all use
# default_postinst (uci-defaults, init enable/start, alternatives
# symlink for /usr/bin/mihomo), called once for the bundle;
# luci-app-nikki's postinst-pkg (LuCI cache) and nikki-mcp's
# postinst logic are merged below.
[ "${IPKG_NO_SCRIPT}" = "1" ] && exit 0
[ -n "$IPKG_INSTROOT" ] && exit 0
if [ -s /lib/functions.sh ]; then
\t. /lib/functions.sh
\tdefault_postinst $0 $@
fi
/etc/init.d/nikki-mcp enable 2>/dev/null || true
if pidof nikki-mcp >/dev/null 2>&1; then
\t/etc/init.d/nikki-mcp restart 2>/dev/null || true
else
\t/etc/init.d/nikki-mcp start 2>/dev/null || true
fi
rm -f /tmp/luci-indexcache /tmp/luci-indexcache.* 2>/dev/null
rm -rf /tmp/luci-modulecache 2>/dev/null
/etc/init.d/rpcd restart 2>/dev/null || true
exit 0
"""
    prerm = """#!/bin/sh
[ -n "$IPKG_INSTROOT" ] && exit 0
/etc/init.d/nikki-mcp stop 2>/dev/null || true
/etc/init.d/nikki-mcp disable 2>/dev/null || true
if [ -s /lib/functions.sh ]; then
\t. /lib/functions.sh
\tdefault_prerm $0 $@
fi
exit 0
"""
    postrm = """#!/bin/sh
# From nikki postrm: drop the firewall section nikki created.
if [ -z ${IPKG_INSTROOT} ]; then
\tuci -q batch <<-EOF > /dev/null
\t\tdel firewall.nikki
\t\tcommit firewall
\tEOF
fi
exit 0
"""
    for name, text in [("postinst", postinst), ("prerm", prerm),
                       ("postrm", postrm)]:
        p = os.path.join(ctrl, name)
        with open(p, "w") as f:
            f.write(text)
        os.chmod(p, 0o755)
        subprocess.run(["sh", "-n", p], check=True)
    os.chmod(os.path.join(ctrl, "control"), 0o644)
    os.chmod(os.path.join(ctrl, "conffiles"), 0o644)

    os.makedirs(DIST, exist_ok=True)
    out = os.path.join(
        DIST, f"luci-app-nikki-mcp-bundle_{luci_ver}-6_{ARCH}.ipk")
    assemble_ipk(root, ctrl, out)

    # verify payload == union of inputs
    _, data_tar = read_ipk(out)
    with tarfile.open(fileobj=io.BytesIO(data_tar), mode="r:gz") as dt:
        got = {}
        for m in dt.getmembers():
            name = m.name[2:] if m.name.startswith("./") else m.name
            if not name or name == ".":
                continue
            digest = None
            if m.isfile():
                digest = hashlib.sha256(
                    dt.extractfile(m).read()).hexdigest()
            got[name] = (m.size, digest)
    want = {k: (v[1], v[2]) for k, v in seen.items()}
    # the MCP menu JSON (sub-page move) and the luci.nikki rpcd
    # script (version query fallback) are intentionally transformed
    want.pop(menu_rel, None)
    got.pop(menu_rel, None)
    want.pop(rpcd_rel, None)
    got.pop(rpcd_rel, None)
    # directories synthesized as parents may appear in got but not want
    extra = {k: v for k, v in got.items()
             if k not in want and v[1] is not None}
    missing = {k: v for k, v in want.items() if got.get(k) != v}
    if extra or missing:
        raise SystemExit(f"payload mismatch extra={list(extra)} "
                         f"missing={list(missing)}")
    sha = hashlib.sha256(open(out, "rb").read()).hexdigest()
    print(f"built {out}\nsize={os.path.getsize(out)} sha256={sha}")
    print(f"payload entries: {len(seen)} (union verified)")
    return out, sha


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--check-only", action="store_true",
                    help="only print the upstream version combo as JSON")
    args = ap.parse_args()
    up = upstream()
    combo = version_combo(up)
    if args.check_only:
        print(json.dumps(combo))
        return 0
    paths = download_official(up)
    work = os.path.join(REPO, ".work")
    if os.path.isdir(work):
        shutil.rmtree(work)
    os.makedirs(work)
    mcp_ipk = build_mcp_ipk(work)
    packages = [(name, paths[name]) for name in OFFICIAL]
    packages.append(("luci-app-nikki-mcp", mcp_ipk))
    yq_ipk, yq_ver = download_yq()
    packages.append(("yq", yq_ipk))
    out, sha = merge(packages, combo, work)
    info = dict(combo, yq=yq_ver, ipk=os.path.basename(out), sha256=sha,
                size=os.path.getsize(out))
    with open(os.path.join(DIST, "build-info.json"), "w") as f:
        json.dump(info, f, indent=2)
    with open(os.path.join(DIST, os.path.basename(out) + ".sha256"),
              "w") as f:
        f.write(f"{sha}  {os.path.basename(out)}\n")
    print(json.dumps(info, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
