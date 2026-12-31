#!/usr/bin/env python3
"""sysos_backup 救援介质构建辅助（由 mkrescue-iso.sh 调用，两阶段）。

  extract  —— 从依赖包抽取内核/busybox/musl/内核模块/isolinux 到 initramfs 树，
              并按 modules.dep 计算模块依赖闭包与拓扑加载顺序
  finalize —— applet 符号链接（Windows 侧用 SYMLINK: 占位文件）、MBR 种子、
              syslinux.cfg、cpio newc 打包、El Torito ISO 构建（pycdlib）

依赖：python3 + pycdlib（ISO 读写）。构建宿主：Linux 或 Git Bash 均可。
"""
import argparse
import gzip
import hashlib
import os
import struct
import sys
import tarfile

# 模块种子（内建的 ahci/libata/virtio 总线等无需列）；闭包按 modules.dep 计算。
SEED_MODULES = [
    "sd_mod", "t10-pi", "crc64", "crc64-rocksoft", "sr_mod", "cdrom",
    "ext4", "jbd2", "mbcache", "crc16",
    "vfat", "fat", "nls_cp437", "nls_ascii",
    "usb-storage", "usb-common", "usbcore",
    "uhci-hcd", "ehci-pci", "xhci-hcd", "xhci-pci",
    "virtio_blk",
]

# busybox applet 符号链接（rescue-init.sh 与救援 shell 会用到的全部命令）。
APPLETS = [
    "sh", "mount", "umount", "mkdir", "mknod", "insmod", "lsmod", "gunzip",
    "dd", "cmp", "poweroff", "reboot", "sleep", "sync", "ls", "cat", "echo",
    "ip", "hostname", "head", "tail", "yes", "kill", "date", "grep", "rm",
    "printf", "find", "sort", "fdisk", "blockdev", "losetup", "tar", "vi",
    "od", "df", "dmesg", "wc", "cut", "tr", "sed", "awk", "du", "stat",
]

# 可执行位清单（Windows 文件系统没有 unix mode，打包时按此设置）。
EXEC_MODES = {
    "init": 0o755,
    "bin/busybox": 0o755,
    "bin/sysos_backup": 0o755,
    "lib/ld-musl-x86_64.so.1": 0o755,
}

ISO_FILES = [
    # (树内/工作目录路径, ISO 路径)
    ("initrd.gz", "/BOOT/INITRD.GZ"),
    ("vmlinuz", "/BOOT/VMLINUZ"),
    ("isolinux.bin", "/BOOT/SYSLINUX/ISOLINUX.BIN"),
    ("syslinux.cfg", "/BOOT/SYSLINUX/SYSLINUX.CFG"),
    ("ldlinux.c32", "/BOOT/SYSLINUX/LDLINUX.C32"),
    ("libcom32.c32", "/BOOT/SYSLINUX/LIBCOM32.C32"),
    ("libutil.c32", "/BOOT/SYSLINUX/LIBUTIL.C32"),
]


def _apk_members(apk):
    t = tarfile.open(apk)
    return t


def _write_member(t, name, dest):
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    with t.extractfile(name) as f, open(dest, "wb") as o:
        o.write(f.read())


def _stem(path):
    return os.path.basename(path).replace(".ko.gz", "")


def extract_modules(apk, root):
    """从 linux-virt apk 抽取模块闭包：返回 (topo_order_stems, 抽取文件数)。"""
    t = _apk_members(apk)
    dep_member = None
    for n in t.getnames():
        if n.endswith("modules.dep"):
            dep_member = n
            break
    if dep_member is None:
        raise SystemExit("apk 内未找到 modules.dep")
    rel_prefix = dep_member[: -len("modules.dep")]  # lib/modules/<release>/
    dep_text = t.extractfile(dep_member).read().decode()

    deps = {}     # stem -> [stem...]
    member_of = {}  # stem -> apk 成员路径
    for line in dep_text.splitlines():
        line = line.strip()
        if not line:
            continue
        mod, _, rest = line.partition(":")
        stem = _stem(mod)
        member_of[stem] = rel_prefix + mod
        deps[stem] = [_stem(x) for x in rest.split()]

    order, seen = [], set()

    def visit(m):
        if m in seen:
            return
        if m not in member_of:
            print(f"  [warn] 模块不存在，跳过: {m}")
            seen.add(m)
            return
        for d in deps.get(m, []):
            visit(d)
        seen.add(m)
        order.append(m)

    for s in SEED_MODULES:
        visit(s)

    count = 0
    for stem in order:
        dest = os.path.join(root, "modules", stem + ".ko.gz")
        _write_member(t, member_of[stem], dest)
        count += 1
    order_path = os.path.join(root, "modules", "order")
    # 二进制写：Windows 文本模式会把 \n 转成 \r\n，busybox read 会把 \r
    # 读进变量导致文件名拼接错误（全部“缺失”）。
    with open(order_path, "wb") as f:
        f.write(("\n".join(order) + "\n").encode())
    return order, count


def extract_busybox_musl(busybox_apk, musl_apk, root):
    t = _apk_members(busybox_apk)
    names = t.getnames()
    bb = next((n for n in names if n.endswith("bin/busybox")), None)
    if bb is None:
        raise SystemExit("busybox apk 内未找到 bin/busybox")
    _write_member(t, bb, os.path.join(root, "bin", "busybox"))
    if os.path.exists(musl_apk):
        t2 = _apk_members(musl_apk)
        for n in t2.getnames():
            if n.endswith("ld-musl-x86_64.so.1"):
                _write_member(t2, n, os.path.join(root, "lib", "ld-musl-x86_64.so.1"))
            elif n.endswith("libc.musl-x86_64.so.1"):
                # musl 的 libc.musl 是指向 ld-musl 的符号链接：写成 SYMLINK: 占位
                dest = os.path.join(root, "lib", "libc.musl-x86_64.so.1")
                os.makedirs(os.path.dirname(dest), exist_ok=True)
                with open(dest, "w") as f:
                    f.write("SYMLINK:ld-musl-x86_64.so.1")


def extract_kernel(kernel_apk, root):
    t = _apk_members(kernel_apk)
    km = next((n for n in t.getnames() if n.endswith("boot/vmlinuz-virt")), None)
    if km is None:
        raise SystemExit("linux-virt apk 内未找到 boot/vmlinuz-virt")
    _write_member(t, km, os.path.join(root, "vmlinuz"))


def extract_isolinux(alpine_iso, work):
    import warnings
    warnings.filterwarnings("ignore", category=DeprecationWarning)
    import pycdlib
    iso = pycdlib.PyCdlib()
    iso.open(alpine_iso)
    pairs = [
        ("/BOOT/SYSLINUX/ISOLINUX.BIN;1", "isolinux.bin"),
        ("/BOOT/SYSLINUX/LDLINUX.C32;1", "ldlinux.c32"),
        ("/BOOT/SYSLINUX/LIBCOM32.C32;1", "libcom32.c32"),
        ("/BOOT/SYSLINUX/LIBUTIL.C32;1", "libutil.c32"),
    ]
    for src, dst in pairs:
        iso.get_and_write(src, os.path.join(work, dst))
    iso.close()


def make_mbr(path):
    """512 字节 MBR：两个 0x83 主分区（与自检种子盘布局一致），CHS 置零 + 55AA。"""
    m = bytearray(512)

    def pentry(off, ptype, lba, n):
        m[off] = 0x00
        m[off + 4] = ptype
        struct.pack_into("<I", m, off + 8, lba)
        struct.pack_into("<I", m, off + 12, n)

    pentry(446, 0x83, 2048, 100000)
    pentry(462, 0x83, 262144, 100000)
    m[510], m[511] = 0x55, 0xAA
    with open(path, "wb") as f:
        f.write(bytes(m))


def _n_align(n):
    return ((n + 1) & ~3) + 2


def pack_cpio(rootdir, out_gz):
    """目录树 → cpio newc + gzip。SYMLINK: 前缀占位文件还原为符号链接条目。"""
    entries = []
    for dirpath, dirnames, filenames in os.walk(rootdir):
        rel = os.path.relpath(dirpath, rootdir).replace(os.sep, "/")
        if rel == ".":
            rel = ""
        for d in sorted(dirnames):
            arc = (rel + "/" + d) if rel else d
            entries.append((arc, "dir", None, 0o755))
        for f in sorted(filenames):
            arc = (rel + "/" + f) if rel else f
            full = os.path.join(dirpath, f)
            with open(full, "rb") as fh:
                content = fh.read()
            if os.path.islink(full):
                entries.append((arc, "link", os.readlink(full), 0o777))
            elif content.startswith(b"SYMLINK:"):
                entries.append((arc, "link", content[len(b"SYMLINK:"):].decode(), 0o777))
            else:
                entries.append((arc, "file", content, EXEC_MODES.get(arc, 0o644)))

    import time
    out = bytearray()

    def emit(name, kind, payload, mode):
        name_b = (name + "/").encode() if kind == "dir" else name.encode()
        if kind == "link":
            m = 0o120000 | mode
            body = payload.encode()
        elif kind == "dir":
            m = 0o040000 | mode
            body = b""
        else:
            m = 0o100000 | mode
            body = payload
        fields = [0x213A4113, m, 0, 0, 1, int(time.time()), len(body),
                  0, 0, 0, 0, len(name_b) + 1, 0]
        hdr = b"070701" + b"".join(f"{int(v):08x}".encode() for v in fields)
        name_part = name_b + b"\0"
        name_pad = (-(110 + len(name_part))) % 4
        data_pad = (-len(body)) % 4
        out.extend(hdr + name_part + b"\0" * name_pad + body + b"\0" * data_pad)

    for arc, kind, payload, mode in entries:
        emit(arc, kind, payload, mode)
    emit("TRAILER!!!", "file", b"", 0)
    with gzip.open(out_gz, "wb", compresslevel=6) as gz:
        gz.write(bytes(out))
    return len(entries)


def write_syslinux_cfg(path, selftest):
    append = "console=ttyS0,115200"
    if selftest:
        append += " rescue.selftest=1"
    text = (
        "# sysos_backup rescue media (built by deploy/rescue/mkrescue-iso.sh)\n"
        "SERIAL 0 115200\n"
        "TIMEOUT 100\n"
        "DEFAULT rescue\n"
        "LABEL rescue\n"
        "  MENU LABEL sysos_backup rescue environment\n"
        "  KERNEL /boot/vmlinuz\n"
        "  INITRD /boot/initrd.gz\n"
        f"  APPEND {append}\n"
    )
    with open(path, "wb") as f:  # 二进制写，避免 Windows CRLF
        f.write(text.encode())


def build_iso(work, out_iso, selftest):
    import pycdlib
    iso = pycdlib.PyCdlib()
    iso.new(interchange_level=1, vol_ident="SYSOS_RESCUE")
    iso.add_directory("/BOOT")
    iso.add_directory("/BOOT/SYSLINUX")
    write_syslinux_cfg(os.path.join(work, "syslinux.cfg"), selftest)
    for src, dst in ISO_FILES:
        path = os.path.join(work, src)
        if not os.path.exists(path):
            raise SystemExit(f"missing input: {path}")
        iso.add_file(path, iso_path=dst)
    # boot_info_table=True 必须保留：isolinux.bin 内嵌自指 Boot Info Table，
    # 按实际布局重写，否则引导块读错“主镜像”位置而静默失败。
    iso.add_eltorito(bootfile_path="/BOOT/SYSLINUX/ISOLINUX.BIN", boot_info_table=True)
    iso.write(out_iso, blocksize=2048)


def cmd_extract(args):
    root = os.path.join(args.work, "root")
    os.makedirs(root, exist_ok=True)
    # proc/sys/dev/tmp/etc 是 rescue-init 的挂载点，必须预建（否则 mount 失败）。
    for sub in ("bin", "lib", "modules", "seed", "proc", "sys", "dev", "tmp", "etc"):
        os.makedirs(os.path.join(root, sub), exist_ok=True)

    print("[extract] kernel ...")
    # vmlinuz 属于 ISO 引导文件（不是 initramfs 树内容），直接放工作目录。
    extract_kernel(args.linux_virt_apk, args.work)
    print("[extract] busybox + musl ...")
    extract_busybox_musl(args.busybox_apk, args.musl_apk, root)
    print("[extract] modules closure ...")
    order, count = extract_modules(args.linux_virt_apk, root)
    print(f"  模块闭包: {count} 个，加载顺序: {' '.join(order)}")
    print("[extract] isolinux ...")
    if args.alpine_iso:
        extract_isolinux(args.alpine_iso, args.work)
    else:
        for name in ("isolinux.bin", "ldlinux.c32", "libcom32.c32", "libutil.c32"):
            p = os.path.join(args.work, name)
            if not os.path.exists(p):
                raise SystemExit(f"缺少 {p}（--alpine-iso 或直接放置该文件）")
    print("[extract] rescue-init + MBR ...")
    with open(args.rescue_init, "rb") as f, \
            open(os.path.join(root, "init"), "wb") as o:
        o.write(f.read())
    make_mbr(os.path.join(root, "seed", "mbr.bin"))
    print("[extract] 完成 →", root)


def cmd_finalize(args):
    root = os.path.join(args.work, "root")
    # applet 符号链接（占位文件；打包时还原为链接条目）
    for a in APPLETS:
        dest = os.path.join(root, "bin", a)
        if not os.path.exists(dest):
            with open(dest, "w") as f:
                f.write("SYMLINK:/bin/busybox")
    # initramfs 打包
    initrd = os.path.join(args.work, "initrd.gz")
    n = pack_cpio(root, initrd)
    print(f"[finalize] initrd.gz: {n} entries, {os.path.getsize(initrd)} bytes")
    # ISO
    build_iso(args.work, args.out, args.selftest)
    digest = hashlib.sha256(open(args.out, "rb").read()).hexdigest()
    print(f"[finalize] ISO: {args.out}")
    print(f"[finalize] size: {os.path.getsize(args.out)} bytes")
    print(f"[finalize] sha256: {digest}")


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    sub = ap.add_subparsers(dest="cmd", required=True)

    e = sub.add_parser("extract")
    e.add_argument("--work", required=True)
    e.add_argument("--linux-virt-apk", required=True)
    e.add_argument("--busybox-apk", required=True)
    e.add_argument("--musl-apk", required=True)
    e.add_argument("--alpine-iso", default=None)
    e.add_argument("--rescue-init", required=True)
    e.set_defaults(func=cmd_extract)

    f = sub.add_parser("finalize")
    f.add_argument("--work", required=True)
    f.add_argument("--out", required=True)
    f.add_argument("--selftest", action="store_true")
    f.set_defaults(func=cmd_finalize)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()