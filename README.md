# ee-tunnel

Open-source CLI that connects the model engines of your machine — or of your
local network — to your [Entity Enricher](https://entityenricher.ai)
organization: Ollama, llama.cpp, vLLM, SGLang, LM Studio and Docker Model
Runner.

A tunnel lets the multi-tenant platform call the engines you run as if they
were regular LLM providers: models you already have, GPU servers of your own,
offline embedding models, data that stays on your premises. Each engine
becomes a provider of your organization, with its chat and embedding models
imported and kept in step with what it serves.

- **Source:** https://github.com/TOT-Concept/ee-tunnel  *(this directory is
  maintained as a subtree of the main monorepo and synced here)*
- **License:** MIT
- **Docs:** https://entityenricher.ai/docs/integrations/tunnels

## How it works

```
┌────────── Entity Enricher ───────────────────────┐
│  enrichment job → custom httpx transport         │
│  host <engine>.<your-org>.tunnel                 │
│           ↓                                      │
│  in-process WebSocket bridge ───────────┐        │
└─────────────────────────────────────────┼────────┘
                                          │ WSS over :443
                                  ┌───────┴────────┐
                                  │ ee-tunnel CLI  │──→ Ollama    :11434
                                  │ (this binary)  │──→ vLLM      :8000
                                  └────────────────┘──→ gpu-01:8000 (--engine)
```

The CLI looks for engines every 30 seconds: on their default ports of this
machine, and wherever `--engine KIND=URL` points. An engine counts only when
it answers its own signature, never because a port is open. The server only
ever names an engine by its id (`vllm`, `vllm-2`, …): its URL stays on your
machine, and the CLI forwards nothing to an address it did not find itself.

| Engine | Kind | Default port |
|---|---|---|
| Ollama | `ollama` | 11434 |
| llama.cpp (`llama-server`) | `llamacpp` | 9931, 8080 |
| vLLM | `vllm` | 8000 |
| SGLang | `sglang` | 30000 |
| LM Studio | `lmstudio` | 1234 |
| Docker Model Runner (host TCP enabled) | `dmr` | 12434 |

No new public ports. Everything goes through the existing HTTPS endpoint.
Authentication is per-tunnel JWT (refresh + 15-min access tokens), bound to
your organization. Revoke instantly from the Entity Enricher UI.

## Install

```sh
curl -fsSL https://entityenricher.ai/install.sh | sh
```

(Windows: `iwr -useb https://entityenricher.ai/install.ps1 | iex`. Both URLs
are 302 aliases of [`install.sh`](install.sh) / [`install.ps1`](install.ps1)
at the root of this repo.)

The installer prints what it's about to do (download URL, signature method,
install path), pauses 5 seconds, and verifies the binary's **Sigstore keyless
signature** before making it executable: releases are signed in CI by this
repo's `release.yml` GitHub OIDC identity and logged in the public
[Rekor](https://search.sigstore.dev) transparency log — there is no long-lived
signing key anywhere. Source `https://entityenricher.ai/install.sh` in `less`
(or read [`install.sh`](install.sh) here) to audit it before running.

## Usage

```sh
# 1. Pair this device — opens the browser to confirm (owner role):
ee-tunnel pair --server https://entityenricher.ai
#    or paste a token created in API Keys › Tunnels › New tunnel:
ee-tunnel pair --server https://entityenricher.ai <refresh-token>
#    an engine on another port or machine is declared at pairing (repeatable):
ee-tunnel pair --server https://entityenricher.ai --engine vllm=http://gpu-01:8000

# 2. Connect, and leave it running:
ee-tunnel
#   connected ✓ tunnel ready
#     serving ollama 0.13.1 at http://localhost:11434
#     serving vllm 0.12.0 at http://gpu-01:8000

# Other commands:
ee-tunnel status         # pairing state, and the engines that answer now
ee-tunnel unpair         # forget the pairing on this device (does NOT revoke server-side)
ee-tunnel version        # print version
```

An engine started or stopped later, or given another model, reaches Entity
Enricher at the next scan, without a reconnect. An engine keeps its id — and
so its provider — across restarts.

## Environment

| Variable            | Effect                                                         |
|---                  |---                                                             |
| `EE_TUNNEL_ENGINES` | `KIND=URL,KIND=URL` — replaces the paired `--engine` list at connect time |

An engine started with an API key (vLLM `--api-key`, LM Studio
authentication) is not reachable: the tunnel sends none.

## Build from source

Requires Go 1.23+.

```sh
go build -o ee-tunnel .
./ee-tunnel version
```

For an **editable install** while hacking on the CLI, symlink the build output
onto your `PATH` so every rebuild is instantly live:

```sh
mkdir -p ~/.local/bin
go build -o tmp/ee-tunnel .
ln -sfn "$PWD/tmp/ee-tunnel" ~/.local/bin/ee-tunnel   # ensure ~/.local/bin is on PATH
```

## Reporting issues

https://github.com/TOT-Concept/ee-tunnel/issues
