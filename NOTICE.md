# NOTICE & Attribution (AGPL-3.0 Compliance)

## Upstream Project Attribution

**GeZi-Web** ([https://github.com/east90/gezi-download-webui](https://github.com/east90/gezi-download-webui)) is a cross-platform port and clean-room architectural rewrite derived from and aligned to the **v2.4.4** baseline of the open-source project:

- **This Repository**: [gezi-download-webui](https://github.com/east90/gezi-download-webui) (`v2.4.4`)
- **Upstream Project**: [GeZi-downloader](https://github.com/huaotem-bot/GeZi-downloader) (`v2.4.4` baseline)
- **Original Copyright**: `Copyright (C) 2026 Yi Yuan`
- **Original License**: GNU Affero General Public License v3.0 (`AGPL-3.0-or-later`)

All original copyright notices and license obligations from the upstream project are preserved under the terms of the GNU Affero General Public License v3.0 (see [`LICENSE`](LICENSE)).

---

## Prominent Notice of Modifications (AGPL-3.0 Section 5)

- **Modification Date**: `2026-11`
- **Maintainers**: GeZi-Web contributors
- **Summary of Architectural & Functional Changes**:
  1. **Complete Cross-Platform Rewrite in Pure Go**: Rewritten from C# / .NET Framework 4.8 + WPF into pure **Go 1.27 standard library** (`CGO_ENABLED=0`, zero third-party Go dependencies), removing all Windows-specific Win32, WPF, WebView2, and bundled OpenSSL native DLL dependencies.
  2. **Offline Embedded WebUI**: Replaced the Windows desktop WPF UI with a zero-dependency, zero-CDN embedded HTML/CSS/ES6 WebUI served locally over HTTP/SSE, featuring a 64-lane download visualizer, four-drive account & browser management, and loopback DNS Rebinding + same-origin CSRF protection.
  3. **macOS Native & Linux / Synology NAS Docker Deployment**: Added native macOS desktop integration (Finder reveal, VLC play-while-downloading, `caffeinate` sleep guard) alongside minimal `FROM scratch` `linux/amd64` static Docker packaging with embedded IANA `tzdata` and CA root certificates.
  4. **Full Four-Drive Protocol Parity & Security Hardening**: Implemented Quark, UC Drive, Aliyun Drive (pure-Go RFC 6979 `secp256k1` device signing + OAuth singleflight rotation + official web QR login), and Xunlei Cloud Drive (native SMS/password login, dual-channel token refresh, 10x boost links), with per-drive AES-256-GCM (`0600`) encrypted credential isolation and automatic log redaction.

---

## Third-Party Dependencies Statement

- **Go Dependencies**: None (100% Go standard library; `src/go.mod` contains zero external `require` modules).
- **Frontend Dependencies**: None (zero `node_modules`, zero external CDNs, zero third-party JS/CSS frameworks).
- **Bundled Third-Party Binaries**: None (no bundled OpenSSL, aria2, or native shared libraries).

---

## License & Disclaimer

This program is free software: you can redistribute it and/or modify it under the terms of the **GNU Affero General Public License** as published by the Free Software Foundation, either version 3 of the License, or (at your option) any later version.

This program is distributed in the hope that it will be useful, **but WITHOUT ANY WARRANTY**; without even the implied warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the [`LICENSE`](LICENSE) file or <https://www.gnu.org/licenses/agpl-3.0.html> for full details.

**Disclaimer**: This project is provided strictly for personal study, technical research, and lawful personal cloud data backup. Users must comply with the terms of service of each cloud storage provider and all applicable local laws and regulations. Commercial or unlawful use is strictly prohibited.
