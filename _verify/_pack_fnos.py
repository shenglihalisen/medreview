"""打飞牛 fnOS 安装包（.fpk）：可复现地从源码 + packaging/fnos 模板组装。

用法：
    python _verify/_pack_fnos.py 1.6.2
    python _verify/_pack_fnos.py 1.6.2 --changelog "v1.6.2: ..."

结构（与 fnpack 1.2.1 输出兼容）：
    .fpk = gzip(tar)
      ├─ app.tgz   = gzip(tar): medreview (slim) + tools/ffmpeg/{ffmpeg,ffprobe} + config/ui
      ├─ manifest  = UTF-8 CRLF，version / changelog / checksum
      ├─ cmd/*, config/*, wizard/*, ICON.PNG, ICON_256.PNG  （来自 packaging/fnos/）

checksum 算法：md5(app.tgz)。

前置：
    ./build-linux.sh --slim     # 生成 dist/medreview-linux-amd64-slim
    tools/ffmpeg-linux/{ffmpeg,ffprobe} 存在（不入库，需自行放置）
"""
import argparse
import gzip
import hashlib
import io
import os
import sys
import tarfile
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TPL = os.path.join(ROOT, "packaging", "fnos")
DIST = os.path.join(ROOT, "dist")


def add_dir(tar, name, mtime):
    ti = tarfile.TarInfo(name)
    ti.type = tarfile.DIRTYPE
    ti.mode = 0o755
    ti.mtime = mtime
    tar.addfile(ti)


def add_file(tar, name, data, mtime, mode=0o644):
    ti = tarfile.TarInfo(name)
    ti.size = len(data)
    ti.mode = mode
    ti.mtime = mtime
    tar.addfile(ti, io.BytesIO(data))


def read(path):
    with open(path, "rb") as f:
        return f.read()


def build_app_tgz(slim_bin, mtime):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz", compresslevel=6) as t:
        add_dir(t, "config", mtime)
        add_file(t, "config/privilege", read(os.path.join(TPL, "config", "privilege")), mtime)
        add_file(t, "config/resource", read(os.path.join(TPL, "config", "resource")), mtime)
        add_file(t, "medreview", read(slim_bin), mtime, 0o755)
        add_dir(t, "server", mtime)
        add_dir(t, "tools", mtime)
        add_dir(t, "tools/ffmpeg", mtime)
        add_file(t, "tools/ffmpeg/ffmpeg", read(os.path.join(ROOT, "tools", "ffmpeg-linux", "ffmpeg")), mtime, 0o755)
        add_file(t, "tools/ffmpeg/ffprobe", read(os.path.join(ROOT, "tools", "ffmpeg-linux", "ffprobe")), mtime, 0o755)
        add_dir(t, "ui", mtime)
        add_file(t, "ui/config", read(os.path.join(TPL, "ui", "config")), mtime)
        add_dir(t, "ui/images", mtime)
        add_file(t, "ui/images/icon_256.png", read(os.path.join(TPL, "ICON_256.PNG")), mtime)
        add_file(t, "ui/images/icon_64.png", read(os.path.join(TPL, "ICON.PNG")), mtime)
        add_dir(t, "www", mtime)
    return buf.getvalue()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("version", help="version without leading v, e.g. 1.6.2")
    ap.add_argument("--changelog", default=None, help="changelog text (default: auto)")
    ap.add_argument("--slim", default=os.path.join(DIST, "medreview-linux-amd64-slim"))
    ap.add_argument("--out", default=None)
    args = ap.parse_args()

    ver = args.version.lstrip("v")
    slim = args.slim
    out = args.out or os.path.join(DIST, "medreview-%s-fnos-x86_64.fpk" % ver)
    changelog = args.changelog or ("v%s: 全平台构建与审查修复版，详见 GitHub Releases。" % ver)

    if not os.path.isfile(slim):
        raise SystemExit("ERROR: slim binary not found: %s (run ./build-linux.sh --slim first)" % slim)

    mtime = int(time.time())
    app_tgz = build_app_tgz(slim, mtime)
    checksum = hashlib.md5(app_tgz).hexdigest()

    # manifest: UTF-8 + CRLF
    tpl = read(os.path.join(TPL, "manifest.template")).decode("utf-8")
    lines = []
    for line in tpl.splitlines():
        if line.startswith("version"):
            lines.append("version               = %s" % ver)
        elif line.startswith("changelog"):
            lines.append("changelog             = %s" % changelog)
        else:
            lines.append(line)
    lines.append("checksum              = %s" % checksum)
    manifest = ("\r\n".join(lines) + "\r\n").encode("utf-8")

    # outer tar: all template files + app.tgz + manifest
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as t:
        add_file(t, "app.tgz", app_tgz, mtime)
        for dirpath, dirnames, filenames in os.walk(TPL):
            for name in dirnames + filenames:
                full = os.path.join(dirpath, name)
                rel = os.path.relpath(full, TPL).replace("\\", "/")
                if rel in ("manifest.template",):
                    continue
                if os.path.isdir(full):
                    add_dir(t, rel, mtime)
                else:
                    add_file(t, rel, read(full), mtime)
        add_file(t, "manifest", manifest, mtime)

    os.makedirs(os.path.dirname(out), exist_ok=True)
    with gzip.open(out, "wb", compresslevel=6) as g:
        g.write(buf.getvalue())

    # self-check
    with tarfile.open(fileobj=io.BytesIO(gzip.open(out, "rb").read())) as t:
        got_app = t.extractfile("app.tgz").read()
        got_manifest = t.extractfile("manifest").read().decode("utf-8")
        assert hashlib.md5(got_app).hexdigest() == checksum, "checksum mismatch"
        assert ("version               = %s" % ver) in got_manifest, "version mismatch"
        with tarfile.open(fileobj=io.BytesIO(got_app)) as t2:
            assert t2.extractfile("medreview").read() == read(slim), "binary mismatch"
    print("packaged -> %s (%d bytes)" % (out, os.path.getsize(out)))
    print("  version=%s  checksum=%s" % (ver, checksum))


if __name__ == "__main__":
    main()
