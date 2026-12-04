#!/usr/bin/env bash
# 一键交叉打包 Windows 原生桌面客户端（纯 Go CGO_ENABLED=0 + 原生 Win32/WebView2 + 嵌入多分辨率图标/DPI 清单/版本信息）
# 支持在 macOS / Linux / Windows 宿主机零额外编译器直接打包，且严格不污染 src/ 目录。
set -euo pipefail

# shellcheck source=env.sh
source "$(cd "$(dirname "$0")" && pwd)/env.sh"

DEFAULT_VERSION="$(sed -nE 's/^(var|const) Version = "([^"]*)"/\2/p' "${GEZI_ROOT}/desktop/cmd/gezi-desktop/main.go" | head -n 1)"
VERSION="${GEZI_VERSION:-${DEFAULT_VERSION:-2.4.6}}"
VERSION="${VERSION#v}"
GOARCH_TARGET="${GOARCH_TARGET:-amd64}"
case "${GOARCH_TARGET}" in
  amd64) ZIP_ARCH="x64" ;;
  arm64) ZIP_ARCH="arm64" ;;
  386)   ZIP_ARCH="x86" ;;
  *)     ZIP_ARCH="${GOARCH_TARGET}" ;;
esac

PKG_NAME="gezi-windows-${GOARCH_TARGET}"
OUT_DIR="${GEZI_WIN_OUT_DIR:-${GEZI_ROOT}/dist/${PKG_NAME}}"
ZIP_PATH="${GEZI_WIN_ZIP_PATH:-${GEZI_ROOT}/dist/GeZi-v${VERSION}-win-${ZIP_ARCH}.zip}"
LOGO_PNG="${GEZI_ROOT}/src/webui/assets/logo.png"
DESKTOP_CMD_DIR="${GEZI_ROOT}/desktop/cmd/gezi-desktop"
SYSO_PATH="${DESKTOP_CMD_DIR}/zz_gezi_rsrc_windows_${GOARCH_TARGET}.syso"

cleanup() {
  rm -f "${SYSO_PATH}"
}
trap cleanup EXIT

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}" "$(dirname "${ZIP_PATH}")"

echo "1/3 生成 Windows COFF 资源对象（多分辨率图标 + PerMonitorV2/ComCtl32 v6 清单 + 版本信息）..."
python3 - "${LOGO_PNG}" "${SYSO_PATH}" "${GOARCH_TARGET}" "${VERSION}" <<'PY'
import struct
import sys
import zlib

logo_png_path, out_syso_path, goarch, version_str = sys.argv[1:5]


def decode_rgba_png(png_bytes: bytes):
    if png_bytes[:8] != b"\x89PNG\r\n\x1a\n":
        raise ValueError("not a PNG file")
    pos = 8
    width = height = bit_depth = color_type = 0
    idat = bytearray()
    while pos + 8 <= len(png_bytes):
        length, ctype = struct.unpack(">I4s", png_bytes[pos : pos + 8])
        chunk = png_bytes[pos + 8 : pos + 8 + length]
        pos += 12 + length
        if ctype == b"IHDR":
            width, height, bit_depth, color_type, comp, filt, interlace = struct.unpack(">IIBBBBB", chunk)
            if bit_depth != 8 or color_type not in (2, 6) or comp != 0 or filt != 0 or interlace != 0:
                raise ValueError(f"unsupported PNG format: depth={bit_depth} color={color_type} interlace={interlace}")
        elif ctype == b"IDAT":
            idat += chunk
        elif ctype == b"IEND":
            break

    bpp = 4 if color_type == 6 else 3
    raw = zlib.decompress(bytes(idat))
    stride = width * bpp
    recon = bytearray(height * stride)

    def paeth(a, b, c):
        p = a + b - c
        pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
        if pa <= pb and pa <= pc:
            return a
        if pb <= pc:
            return b
        return c

    src = 0
    for y in range(height):
        ftype = raw[src]
        src += 1
        row_off = y * stride
        prev_off = (y - 1) * stride
        for x in range(stride):
            v = raw[src]
            src += 1
            a = recon[row_off + x - bpp] if x >= bpp else 0
            b = recon[prev_off + x] if y > 0 else 0
            c = recon[prev_off + x - bpp] if (y > 0 and x >= bpp) else 0
            if ftype == 0:
                val = v
            elif ftype == 1:
                val = (v + a) & 0xFF
            elif ftype == 2:
                val = (v + b) & 0xFF
            elif ftype == 3:
                val = (v + ((a + b) >> 1)) & 0xFF
            elif ftype == 4:
                val = (v + paeth(a, b, c)) & 0xFF
            else:
                raise ValueError(f"unsupported PNG filter {ftype}")
            recon[row_off + x] = val

    if color_type == 6:
        return width, height, bytes(recon)
    rgba = bytearray(width * height * 4)
    for i in range(width * height):
        rgba[i * 4 + 0] = recon[i * 3 + 0]
        rgba[i * 4 + 1] = recon[i * 3 + 1]
        rgba[i * 4 + 2] = recon[i * 3 + 2]
        rgba[i * 4 + 3] = 255
    return width, height, bytes(rgba)


def resize_rgba_box(src_w: int, src_h: int, src_rgba: bytes, dst_w: int, dst_h: int) -> bytes:
    out = bytearray(dst_w * dst_h * 4)
    sx_ratio = src_w / dst_w
    sy_ratio = src_h / dst_h
    for dy in range(dst_h):
        y0 = int(dy * sy_ratio)
        y1 = max(y0 + 1, min(src_h, int((dy + 1) * sy_ratio + 0.999999)))
        for dx in range(dst_w):
            x0 = int(dx * sx_ratio)
            x1 = max(x0 + 1, min(src_w, int((dx + 1) * sx_ratio + 0.999999)))
            r_acc = g_acc = b_acc = a_acc = 0.0
            cnt = 0
            for sy in range(y0, y1):
                row = sy * src_w * 4
                for sx in range(x0, x1):
                    idx = row + sx * 4
                    a = src_rgba[idx + 3]
                    r_acc += src_rgba[idx + 0] * a
                    g_acc += src_rgba[idx + 1] * a
                    b_acc += src_rgba[idx + 2] * a
                    a_acc += a
                    cnt += 1
            di = (dy * dst_w + dx) * 4
            if a_acc > 0:
                out[di + 0] = min(255, int(round(r_acc / a_acc)))
                out[di + 1] = min(255, int(round(g_acc / a_acc)))
                out[di + 2] = min(255, int(round(b_acc / a_acc)))
                out[di + 3] = min(255, int(round(a_acc / cnt)))
            else:
                out[di : di + 4] = b"\x00\x00\x00\x00"
    return bytes(out)


def rgba_to_ico_dib(w: int, h: int, rgba: bytes) -> bytes:
    # BITMAPINFOHEADER (40B): biHeight = 2*h (XOR + AND)
    xor_bytes = bytearray(w * h * 4)
    and_stride = ((w + 31) // 32) * 4
    and_bytes = bytearray(and_stride * h)
    for y in range(h):
        src_y = h - 1 - y  # bottom-up DIB
        for x in range(w):
            si = (src_y * w + x) * 4
            r, g, b, a = rgba[si], rgba[si + 1], rgba[si + 2], rgba[si + 3]
            di = (y * w + x) * 4
            xor_bytes[di + 0] = b
            xor_bytes[di + 1] = g
            xor_bytes[di + 2] = r
            xor_bytes[di + 3] = a
            if a < 128:
                and_bytes[y * and_stride + (x >> 3)] |= 0x80 >> (x & 7)
    hdr = struct.pack(
        "<IiiHHIIiiII",
        40,
        w,
        h * 2,
        1,
        32,
        0,
        len(xor_bytes) + len(and_bytes),
        0,
        0,
        0,
        0,
    )
    return hdr + bytes(xor_bytes) + bytes(and_bytes)


def pad4(b: bytes) -> bytes:
    rem = len(b) & 3
    return b if rem == 0 else b + b"\x00" * (4 - rem)


def make_vs_node(key: str, val_type: int, value_bytes: bytes, children: list[bytes]) -> bytes:
    key_u16 = (key + "\x00").encode("utf-16le")
    header_len = 6 + len(key_u16)
    body = bytearray()
    body += key_u16
    while (6 + len(body)) & 3:
        body += b"\x00"
    val_len = len(value_bytes) // 2 if val_type == 1 else len(value_bytes)
    if value_bytes:
        body += value_bytes
    for child in children:
        while (6 + len(body)) & 3:
            body += b"\x00"
        body += child
    total_len = 6 + len(body)
    return struct.pack("<HHH", total_len, val_len, val_type) + bytes(body)


def parse_numeric_ver4(ver_str: str) -> tuple[int, int, int, int]:
    core = ver_str.split("-", 1)[0].split("+", 1)[0]
    parts = [int(p) for p in core.split(".") if p.isdigit()]
    while len(parts) < 4:
        parts.append(0)
    return parts[0], parts[1], parts[2], parts[3]


def build_version_info(ver_str: str) -> bytes:
    maj, min_, pat, bld = parse_numeric_ver4(ver_str)
    ver_ms = (maj << 16) | min_
    ver_ls = (pat << 16) | bld
    fixed = struct.pack(
        "<13I",
        0xFEEF04BD,  # dwSignature
        0x00010000,  # dwStrucVersion
        ver_ms,      # dwFileVersionMS
        ver_ls,      # dwFileVersionLS
        ver_ms,      # dwProductVersionMS
        ver_ls,      # dwProductVersionLS
        0x3F,        # dwFileFlagsMask
        0x0,         # dwFileFlags
        0x00040004,  # VOS_NT_WINDOWS32
        0x00000001,  # VFT_APP
        0x0,         # VFT2_UNKNOWN
        0x0,         # dwFileDateMS
        0x0,         # dwFileDateLS
    )
    kv = [
        ("CompanyName", "GeZi Contributors"),
        ("FileDescription", "鸽子下载 (GeZi) - 跨平台四网盘高并发下载器"),
        ("FileVersion", f"{maj}.{min_}.{pat}.{bld}"),
        ("InternalName", "GeZi"),
        ("LegalCopyright", "Copyright (C) 2026 Yi Yuan & GeZi Contributors (AGPL-3.0)"),
        ("OriginalFilename", "GeZi.exe"),
        ("ProductName", "鸽子下载 (GeZi)"),
        ("ProductVersion", ver_str),
    ]
    str_nodes = [make_vs_node(k, 1, (v + "\x00").encode("utf-16le"), []) for k, v in kv]
    lang_table = make_vs_node("040904B0", 1, b"", str_nodes)
    sfi = make_vs_node("StringFileInfo", 1, b"", [lang_table])
    trans = make_vs_node("Translation", 0, struct.pack("<HH", 0x0409, 0x04B0), [])
    vfi = make_vs_node("VarFileInfo", 1, b"", [trans])
    return make_vs_node("VS_VERSION_INFO", 0, fixed, [sfi, vfi])


def build_manifest(ver_str: str) -> bytes:
    maj, min_, pat, bld = parse_numeric_ver4(ver_str)
    ver4 = f"{maj}.{min_}.{pat}.{bld}"
    xml = f"""<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity version="{ver4}" processorArchitecture="*" name="io.github.east90.gezi" type="win32"/>
  <description>GeZi Multi-Cloud Downloader</description>
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}}"/>
      <supportedOS Id="{{1f676c76-80e1-4239-95bb-83d0f6d0da78}}"/>
      <supportedOS Id="{{4a2f28e3-53b9-4441-ba9c-d69d4a4a6e38}}"/>
    </application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
      <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
      <longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware>
    </windowsSettings>
  </application>
</assembly>
"""
    return xml.encode("utf-8")


def build_rsrc_coff(resources: dict[int, dict[int, bytes]], arch: str) -> bytes:
    """构建标准 Windows COFF .rsrc 目标文件（支持 amd64 / arm64 / 386）。"""
    arch_map = {
        "amd64": (0x8664, 3),  # IMAGE_FILE_MACHINE_AMD64, IMAGE_REL_AMD64_ADDR32NB
        "arm64": (0xAA64, 2),  # IMAGE_FILE_MACHINE_ARM64, IMAGE_REL_ARM64_ADDR32NB
        "386":   (0x014C, 7),  # IMAGE_FILE_MACHINE_I386,  IMAGE_REL_I386_DIR32NB
    }
    if arch not in arch_map:
        raise ValueError(f"unsupported arch for COFF .syso: {arch}")
    machine, reloc_type = arch_map[arch]

    types_sorted = sorted(resources.keys())
    # 布局顺序：
    #   [Root Dir]
    #   [Type Dirs...]
    #   [Name/Lang Dirs...]
    #   [Data Entries...]
    #   [Payload Data Blobs (4-byte aligned)...]
    def dir_size(n_entries: int) -> int:
        return 16 + n_entries * 8

    offset = dir_size(len(types_sorted))
    type_dir_off = {}
    for t in types_sorted:
        type_dir_off[t] = offset
        offset += dir_size(len(resources[t]))

    lang_dir_off = {}
    for t in types_sorted:
        for rid in sorted(resources[t].keys()):
            lang_dir_off[(t, rid)] = offset
            offset += dir_size(1)

    data_entry_off = {}
    for t in types_sorted:
        for rid in sorted(resources[t].keys()):
            data_entry_off[(t, rid)] = offset
            offset += 16

    data_blob_off = {}
    payload_blobs = bytearray()
    for t in types_sorted:
        for rid in sorted(resources[t].keys()):
            blob = resources[t][rid]
            data_blob_off[(t, rid)] = offset + len(payload_blobs)
            payload_blobs += pad4(blob)

    rsrc = bytearray()
    # Root directory
    rsrc += struct.pack("<IIHHHH", 0, 0, 0, 0, 0, len(types_sorted))
    for t in types_sorted:
        rsrc += struct.pack("<II", t, 0x80000000 | type_dir_off[t])

    # Level 2: ID directories
    for t in types_sorted:
        ids_sorted = sorted(resources[t].keys())
        rsrc += struct.pack("<IIHHHH", 0, 0, 0, 0, 0, len(ids_sorted))
        for rid in ids_sorted:
            rsrc += struct.pack("<II", rid, 0x80000000 | lang_dir_off[(t, rid)])

    # Level 3: Language directories (0x0409)
    for t in types_sorted:
        for rid in sorted(resources[t].keys()):
            rsrc += struct.pack("<IIHHHH", 0, 0, 0, 0, 0, 1)
            rsrc += struct.pack("<II", 0x0409, data_entry_off[(t, rid)])

    # IMAGE_RESOURCE_DATA_ENTRY + ADDR32NB relocations
    relocs = []
    for t in types_sorted:
        for rid in sorted(resources[t].keys()):
            entry_pos = len(rsrc)
            blob = resources[t][rid]
            rsrc += struct.pack("<IIII", data_blob_off[(t, rid)], len(blob), 0, 0)
            relocs.append((entry_pos, 0, reloc_type))

    rsrc += payload_blobs

    raw_data_ptr = 20 + 40
    reloc_ptr = raw_data_ptr + len(rsrc)
    symtab_ptr = reloc_ptr + len(relocs) * 10

    coff = bytearray()
    # COFF File Header (20B)
    coff += struct.pack("<HHIIIHH", machine, 1, 0, symtab_ptr, 1, 0, 0)
    # Section Header .rsrc (40B)
    coff += struct.pack(
        "<8sIIIIIIHHI",
        b".rsrc\x00\x00\x00",
        0,
        0,
        len(rsrc),
        raw_data_ptr,
        reloc_ptr,
        0,
        len(relocs),
        0,
        0x40000040,  # IMAGE_SCN_CNT_INITIALIZED_DATA | IMAGE_SCN_MEM_READ
    )
    coff += rsrc
    # Relocations (10B each)
    for va, sym_idx, rtype in relocs:
        coff += struct.pack("<IIH", va, sym_idx, rtype)
    # Symbol Table: 1 section symbol ".rsrc" (18B)
    coff += struct.pack("<8sIhHBB", b".rsrc\x00\x00\x00", 0, 1, 0, 3, 0)
    # Empty String Table (4B)
    coff += struct.pack("<I", 4)
    return bytes(coff)


with open(logo_png_path, "rb") as f:
    png_256 = f.read()

src_w, src_h, src_rgba = decode_rgba_png(png_256)

icon_entries = []  # (id, w, h, data)
rt_icons = {}
next_id = 1
for sz in (16, 24, 32, 48, 64):
    resized = resize_rgba_box(src_w, src_h, src_rgba, sz, sz)
    dib = rgba_to_ico_dib(sz, sz, resized)
    rt_icons[next_id] = dib
    icon_entries.append((next_id, sz, sz, dib))
    next_id += 1

# 256x256 图标按 Vista+ 规范直嵌原始 PNG
rt_icons[next_id] = png_256
icon_entries.append((next_id, 256, 256, png_256))

# GRPICONDIR + GRPICONDIRENTRY (14B each)
grp_icon = bytearray(struct.pack("<HHH", 0, 1, len(icon_entries)))
for rid, w, h, data in icon_entries:
    bw = 0 if w >= 256 else w
    bh = 0 if h >= 256 else h
    grp_icon += struct.pack("<BBBBHHIH", bw, bh, 0, 0, 1, 32, len(data), rid)

resources = {
    3: rt_icons,                         # RT_ICON
    14: {1: bytes(grp_icon)},            # RT_GROUP_ICON
    16: {1: build_version_info(version_str)},  # RT_VERSION
    24: {1: build_manifest(version_str)},      # RT_MANIFEST
}

coff_bytes = build_rsrc_coff(resources, goarch)
with open(out_syso_path, "wb") as f:
    f.write(coff_bytes)
print(f"Generated COFF resource: {out_syso_path} ({len(coff_bytes)} bytes, {len(icon_entries)} icon frames)")
PY

echo "2/3 交叉编译 Windows 原生桌面客户端 GeZi.exe (v${VERSION}, GOOS=windows GOARCH=${GOARCH_TARGET} CGO_ENABLED=0, -H=windowsgui)..."
(
  cd "${GEZI_ROOT}/desktop"
  export CGO_ENABLED=0
  export GOOS=windows
  export GOARCH="${GOARCH_TARGET}"
  if [[ "${GOARCH_TARGET}" == "amd64" ]]; then
    export GOAMD64=v1
  fi
  go build -trimpath -ldflags="-s -w -H=windowsgui -X main.Version=${VERSION}" -o "${OUT_DIR}/GeZi.exe" ./cmd/gezi-desktop
)

# 立即清理临时 .syso，确保 desktop/ 与 src/ 零残留
rm -f "${SYSO_PATH}"

echo "3/3 装配发布文件、生成 SHA256SUMS.txt 与离线压缩包..."
cp "${GEZI_ROOT}/LICENSE" "${OUT_DIR}/LICENSE"
cp "${GEZI_ROOT}/NOTICE.md" "${OUT_DIR}/NOTICE.md"
cp "${GEZI_ROOT}/README.md" "${OUT_DIR}/README.md"

(
  cd "${OUT_DIR}"
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 GeZi.exe LICENSE NOTICE.md README.md > SHA256SUMS.txt
  else
    sha256sum GeZi.exe LICENSE NOTICE.md README.md > SHA256SUMS.txt
  fi
)

rm -f "${ZIP_PATH}"
python3 - "${OUT_DIR}" "${ZIP_PATH}" <<'PY'
import os
import sys
import zipfile

out_dir, zip_path = sys.argv[1:3]
with zipfile.ZipFile(zip_path, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as zf:
    for name in ("GeZi.exe", "LICENSE", "NOTICE.md", "README.md", "SHA256SUMS.txt"):
        full = os.path.join(out_dir, name)
        zf.write(full, arcname=name)
PY

echo "Packaged Windows Desktop Client:"
echo "  Directory: ${OUT_DIR}"
echo "  Archive  : ${ZIP_PATH}"
ls -lh "${OUT_DIR}" "${ZIP_PATH}"
