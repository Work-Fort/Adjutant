# Adjutant — ACP + Browser & Media Runner

Image: `ghcr.io/work-fort/adjutant-acp-media`

Extends the `adjutant-acp` Fedora 45 runtime with headless Chromium, Playwright system libraries, and a media build toolchain for UI and creative automation agents while keeping `adjutant-acp` lean for backend VMs.

## Included Extras (beyond `adjutant-acp`)

- **Browser & Playwright deps:** `chromium-headless` (`/usr/bin/chromium` -> `/usr/lib64/chromium-browser/headless_shell`, `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium`), `nss`, `nspr`, `mesa-libgbm`, `cups-libs`, `atk`, `at-spi2-atk`, `pango`, `cairo`, `alsa-lib`, `liberation-sans-fonts`.
- **Media & Python tooling:** `ffmpeg-free` + Fedora `openh264` (`BSD-2-Clause`, no RPMFusion/`x264`), supporting `loudnorm`, `ass`, `ffv1`, `flac`, `libopenh264`, and `libvpx-vp9`, plus `python3-cairo`, `uv`, and SHA-256-verified `linebender/resvg` `v0.51.0` (`/usr/local/bin/resvg`).

## Building

```sh
mise run acp-media:build
```

See [../acp/README.md](../acp/README.md) for all runtime environment variables (`ADJUTANT_ACP_MODE`, `HIVE_URL`, `SHARKFIN_*`, `ADJUTANT_STATE_DIR`).
