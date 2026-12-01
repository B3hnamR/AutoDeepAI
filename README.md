<div align="center">

<img src="assets/logo.png" alt="AutoDeepAI" width="96" height="96">

# AutoDeepAI

**Self-hosted OpenAI & Anthropic compatible gateway for DeepAI Code models — with a native Windows desktop app, account pooling, quota governance, and an embedded real-time console.**

[![Version](https://img.shields.io/badge/version-v1.0.0-3b82f6?style=for-the-badge)](https://github.com/B3hnamR/AutoDeepAI/releases)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://go.dev/)
[![APIs](https://img.shields.io/badge/API-OpenAI%20%C2%B7%20Anthropic-10b981?style=for-the-badge)](#api-reference)
[![Desktop](https://img.shields.io/badge/Windows-Native%20WebView2%20App-6366f1?style=for-the-badge&logo=windows&logoColor=white)](#windows-desktop-app)
[![License](https://img.shields.io/badge/license-MIT-64748b?style=for-the-badge)](LICENSE)

<br>

[Features](#features) &nbsp;·&nbsp;
[Windows Desktop App](#windows-desktop-app) &nbsp;·&nbsp;
[Quick Start](#quick-start) &nbsp;·&nbsp;
[API Reference](#api-reference) &nbsp;·&nbsp;
[Console UI](#console-ui) &nbsp;·&nbsp;
[Configuration](#configuration) &nbsp;·&nbsp;
[Security](#security--privacy)

</div>

---

> **Disclaimer:** AutoDeepAI is an independent, unofficial project and is not affiliated with or endorsed by DeepAI.

## Architecture

```mermaid
flowchart LR
    C["AI Clients & SDKs\n(OpenAI · Anthropic · Claude Code · Cursor)"] -->|Bearer sk-...| GW

    subgraph GW["AutoDeepAI Gateway (127.0.0.1:10087)"]
        direction TB
        API["Protocol Layer\n/v1/chat/completions · /v1/responses · /v1/messages"]
        POOL["Account Pool & Scheduler\nSession Affinity · Failover · Quota Probes · Proxy Binding"]
        UI["Embedded Web Console / Native WebView2 App\nOverview · Accounts · API Keys · Logs · Settings"]
        API --> POOL
    end

    POOL -->|Per-account egress & fingerprint| UP["DeepAI Upstream API"]
```

---

## Features

| Area | Capabilities |
| :--- | :--- |
| **OpenAI & Anthropic APIs** | Drop-in `/v1/chat/completions`, `/v1/responses` (passthrough + synthesized replay & history compaction), `/v1/messages`, `/v1/messages/count_tokens`, `/v1/models`, and `/v1/audio/transcriptions`. |
| **Native Windows Desktop App** | Double-click `AutoDeepAI-Desktop.exe` to open a native WebView2 window with no terminal window, system tray icon, **Close to tray**, single-instance restore, and clean gateway shutdown on quit. |
| **Embedded Web Console** | Zero-build single-binary dashboard across **Overview**, **Accounts**, **API Keys**, **Logs**, and **Settings** with dark/light themes, custom dropdowns, live log tailing, and keyboard shortcuts. |
| **Account Pool & Governance** | Account groups, per-account proxy binding & machine fingerprints, automatic Theos quota probes, session prefix-cache affinity, cooldowns, and failover. |
| **Clean Account Onboarding** | Sign in via **Browser OAuth (PKCE)**, **Import desktop creds** from the local DeepAI Code client, or **Add account manually** with an existing DeepAI UUID key. |
| **Observability** | Per-endpoint latency quantiles (`p50`/`p95`), prefix-cache hit ratios, structured JSONL request metadata logs (no conversation content), and Prometheus `/metrics`. |
| **Security & Zero Dependencies** | Single static Go binary, SQLite-free, optional AES-256-GCM state sealing (`AUTODEEP_MASTER_KEY`), strict CSP, origin checks, per-key RPS/concurrency limits, and Docker support. |

---

## Windows Desktop App

AutoDeepAI ships with a dedicated Windows GUI launcher powered by the Microsoft Edge WebView2 Runtime (no Electron bloat, no terminal window, no browser extensions).

- **No console window** — compiles with `-H windowsgui` and an app-only WebView2 profile (`--disable-extensions`).
- **System tray & Close to tray** — enable **Show in system tray** and **Close to tray** in **Settings → Desktop & system tray** (applies live with no restart).
- **Tray menu** — left-click to restore/focus; right-click for **Show/Open**, **Hide to tray**, **Close to tray** toggle, **Open in browser**, and **Quit AutoDeepAI**.
- **Single-instance restore** — relaunching while hidden in the tray immediately brings the existing window back to the front.

```powershell
# Build AutoDeepAI-Desktop.exe (Windows amd64, requires WebView2 Runtime)
$env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w -H windowsgui -X main.desktopDefault=true" -o bin\AutoDeepAI-Desktop.exe ./cmd/autodeepai
```

Or with Make:

```bash
make desktop
```

---

## Quick Start

### 1. Run Locally (CLI / Server)

```bash
git clone https://github.com/B3hnamR/AutoDeepAI.git
cd AutoDeepAI
cp .env.example .env      # optional: configure password, master key, or proxy pool
go build -o bin/autodeepai ./cmd/autodeepai
./bin/autodeepai
```

Open **http://127.0.0.1:10087/** in your browser (or launch `bin\AutoDeepAI-Desktop.exe` on Windows).

### 2. Add an Account

Open the **Accounts** tab and choose any supported method:

1. **Browser sign-in** — PKCE sign-in with your DeepAI / Google / Apple account.
2. **Import desktop creds** — automatically reads local DeepAI Code desktop credentials.
3. **Add account manually** — paste an existing DeepAI UUID API key.

### 3. Issue a Key & Connect Your Client

Open **API Keys**, create a gateway key, and point any OpenAI or Anthropic client at `http://127.0.0.1:10087/v1`:

```bash
# OpenAI Chat Completions
curl -sS http://127.0.0.1:10087/v1/chat/completions \
  -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Hello!"}]}'
```

```bash
# Anthropic Messages
curl -sS http://127.0.0.1:10087/v1/messages \
  -H "x-api-key: $KEY" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"glm-5.3-flash","max_tokens":256,"messages":[{"role":"user","content":"Hello!"}]}'
```

### 4. Run with Docker Compose

```bash
cp .env.example /etc/autodeepai.env   # set AUTODEEP_ADMIN_PASSWORD, AUTODEEP_MASTER_KEY, DEEPAI_MACHINE_ID
chmod 600 /etc/autodeepai.env
VERSION=1.0.0 docker compose up -d --build
```

---

## API Reference

| Endpoint | Protocol | Description |
| :--- | :--- | :--- |
| `GET /v1/models` | OpenAI / Anthropic | Merged upstream catalog + custom model aliases |
| `POST /v1/chat/completions` | OpenAI | Streaming & non-streaming chat, tools, vision, reasoning effort |
| `POST /v1/responses` | OpenAI | Passthrough for `openai-responses` models + synthesized stateful replay |
| `POST /v1/messages` | Anthropic | Messages API with tools, thinking blocks, and Anthropic SSE events |
| `POST /v1/messages/count_tokens` | Anthropic | Local token estimation |
| `POST /v1/audio/transcriptions` | OpenAI | Audio transcription forwarding |
| `POST /v1/deepai/web_search` | Extension | Upstream web search |
| `GET /v1/deepai/theos` · `/usage` | Extension | Account quota and usage inspection |
| `GET /health` · `/healthz` | Ops | Liveness, version, account readiness, and model count |
| `GET /metrics` | Prometheus | Request counts, latency histograms, cache hits, upstream errors |

---

## Console UI

The embedded console at `http://127.0.0.1:10087/` is divided into five views:

| Tab | Shortcut | Highlights |
| :--- | :---: | :--- |
| **Overview** | `1` | Pool KPIs, prefix-cache hit rate, runtime latency cards, searchable & filterable model catalog |
| **Accounts** | `2` | Browser PKCE sign-in, desktop import, manual entry, quota probes, group/status filters, proxy & machine-ID management |
| **API Keys** | `3` | Issue/revoke keys, bind keys to account groups, masked-by-default with on-demand reveal & copy |
| **Logs** | `4` | Live 5s tailing, endpoint/status/keyword/time filters, latency & cache telemetry inspector |
| **Settings** | `5` | Model aliases (with JSON validation & formatter), timeout/context budgets, rate limits, **Desktop & system tray**, admin password |

Additional shortcuts: press `/` to focus the active tab's search box, `R` to refresh data, and `Esc` to close any open menu or dialog.

---

## Configuration

Copy `.env.example` to `.env` or set process environment variables (environment variables always take precedence over `.env`).

<details>
<summary><strong>Environment variables &amp; CLI flags</strong></summary>

<br>

| Variable | Flag | Default | Purpose |
| :--- | :--- | :--- | :--- |
| `AUTODEEP_HOST` | `-host` | `127.0.0.1` | Listen address (non-loopback requires an admin password) |
| `AUTODEEP_PORT` | `-port` | `10087` | Listen port |
| `AUTODEEP_DATA_PATH` | `-data` | auto | Path to state JSON (defaults next to binary or `%AppData%`/`~/.config`) |
| `AUTODEEP_ADMIN_PASSWORD` | `-admin-password` | *(empty)* | Password for `/login` and `/admin/*` (empty = loopback-only passwordless) |
| `AUTODEEP_MASTER_KEY` | — | *(empty)* | 32-byte hex/base64 key enabling AES-256-GCM sealing of state, stats, and logs |
| `AUTODEEP_DESKTOP` | `-desktop` | `false` (`true` in GUI build) | Launch in the native Windows WebView2 window |
| `DEEPAI_MACHINE_ID` | — | auto | Machine UUID override (required inside containers without SMBIOS) |
| `PROXY_POOL` / `PROXY_POOL_FILE` | — | *(empty)* | Round-robin per-account egress proxy pool |
| `AUTODEEP_EGRESS_PROXY` | — | *(empty)* | Optional upstream egress hop |
| `AUTODEEP_ALLOW_INSECURE` | `-allow-insecure` | `false` | Explicitly allow non-loopback listen without an admin password |
| — | `-seal -yes` | — | Encrypt existing plaintext state, stats, sticky sessions, and logs in place |
| — | `-import` / `-no-import` | — | Import desktop credentials once and exit / skip startup auto-import |
| — | `-version` | — | Print build version and exit |

</details>

---

## Security & Privacy

- **Local-first by default:** Desktop mode restricts binding to loopback (`127.0.0.1`). Non-loopback binds refuse to start without an admin password and automatically bootstrap a gateway API key.
- **State encryption at rest:** Set `AUTODEEP_MASTER_KEY` (32 random bytes) and run `autodeepai -seal -yes` to seal account keys, stats, sticky sessions, and request logs with AES-256-GCM.
- **Strict console CSP:** `default-src 'self'`, no inline scripts or inline styles, `frame-ancestors 'none'`, `form-action 'self'`, and same-origin checks on all admin mutations.
- **Metadata-only logging:** Request logs track latency, tokens, cache hits, status codes, and errors — never conversation prompts or completions.

---

## Project Structure

```text
AutoDeepAI/
├── assets/                   # Application logo & multi-size Windows icon (logo.png, logo.ico)
├── cmd/
│   ├── autodeepai/           # Gateway entrypoint, Windows WebView2 desktop app & tray icon
│   └── probe/                # Diagnostic CLI for probing credentials, catalog & inference
├── internal/
│   ├── core/                 # Account pool, store, scheduling, registry, credimport, views
│   ├── platform/             # HTTP helpers, logging, JSON utils, env/config, machine ID
│   ├── protocol/             # OpenAI/Anthropic translation, Responses state replay, SSE
│   ├── security/             # Admin auth guard, CORS, rate limiter, Prometheus metrics
│   ├── server/               # HTTP gateway, admin API & embedded web console (web/)
│   └── upstream/             # DeepAI API client, OAuth/PKCE, proxy & proxy-chain transport
├── scripts/
│   ├── ci/                   # Lint, coverage gate, console DOM smoke & E2E checks
│   ├── ops/                  # Release packaging & deployment helpers
│   └── bench/                # Load testing, startup timing & cache-hit analysis
├── Dockerfile
├── docker-compose.yml
└── Makefile
```

---

## Development & Testing

```bash
# Format, vet, and run the full Go test suite
gofmt -l .
go vet ./...
go test -count=1 ./...

# Run the frontend console DOM smoke suite (Node.js)
node scripts/ci/console-smoke.mjs

# Regenerate Windows icon resources from assets/logo.ico
go generate -run go-winres ./cmd/autodeepai

# Build CLI or Windows desktop executable
make build
make desktop
```

---

<div align="center">
  <sub>Licensed under the <a href="LICENSE">MIT License</a>.</sub>
</div>
