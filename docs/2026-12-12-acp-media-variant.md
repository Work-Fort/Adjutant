<!-- SPDX-License-Identifier: Apache-2.0 -->

> **Removed:** the `acp-media` variant no longer exists; `v0.37.1` is the last release with it. See [Agents that need extra tools](deployment.md#agents-that-need-extra-tools).

# Adjutant `acp-media` Variant & CLI Bumps (`v0.8.1`)

**Date:** 2026-12-12
**Scope:** `openai/`, `acp/`, `tools-updater/`, `acp-media/`

## Summary

1. **WorkFort CLI updates across `openai/`, `acp/`, and `acp-media/`:**
   - `ghcr.io/work-fort/sharkfin:v0.44.0`
   - `ghcr.io/work-fort/combine:v0.2.1`
   - `ghcr.io/work-fort/hive:v0.11.4`
   - `ghcr.io/work-fort/flow:v0.11.0`
2. **New multi-arch `acp-media/` variant (`ghcr.io/work-fort/adjutant-acp-media`):**
   - Keeps `adjutant-acp` lean (`~932 MB`) for backend/infra workloads while giving UI and media agents (Playwright/Voidable suites, SVG rasterization, audio/video processing) a shared-cache multi-arch (`linux/amd64` + `linux/arm64`) Fedora 45 runtime.
   - Adds `chromium-headless` + Playwright system libs (`nss`, `nspr`, `mesa-libgbm`, `cups-libs`, `atk`, `at-spi2-atk`, `pango`, `cairo`, `alsa-lib`, `liberation-sans-fonts`) with `/usr/bin/chromium` symlinked to `/usr/lib64/chromium-browser/headless_shell`.
   - Adds `ffmpeg-free` + Cisco BSD-2-Clause `openh264` (`libopenh264`, `libvpx-vp9`, `ffv1`, `flac`, `loudnorm`, `ass` filters), `python3-cairo`, `uv`, and SHA-256-verified `linebender/resvg` `v0.51.0` (`Apache-2.0`/`MIT`) from official Fedora repos only (no RPMFusion/x264).
