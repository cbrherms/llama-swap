---
title: Wake a suspended llama-swap server with wol-proxy
summary: wol-proxy sits in front of llama-swap, sends a Wake-on-LAN packet or runs a command when a request arrives and the server is asleep, and holds the request until the server is back.
category: guides
tags: [wol-proxy, wake-on-lan, wol, suspend, power, energy, tools]
updated: 2026-12-10
---

# Wake a suspended llama-swap server with wol-proxy

GPU machines can draw hundreds of watts while idle. `wol-proxy` lets you
suspend the llama-swap machine and still use it: clients talk to wol-proxy,
which runs on an always-on machine that can reach the llama-swap server (and on
the same LAN if using Wake-on-LAN). When a request arrives and llama-swap is not
reachable, wol-proxy sends a Wake-on-LAN packet or runs a wake command and holds
the request until llama-swap is up, then forwards it.

Build it from the repository root:

```bash
go build -o wol-proxy ./cmd/wol-proxy
```

## Run it

```bash
./wol-proxy -mac BA:DC:0F:FE:E0:00 -upstream http://192.168.1.13:8080
# Or use an executable script or shell command instead of -mac:
./wol-proxy -wake-command '/path/to/wake-server.sh' -upstream http://192.168.1.13:8080
```

| flag | default | meaning |
| --- | --- | --- |
| `-mac` | none | MAC address of the llama-swap machine; use instead of `-wake-command` |
| `-wake-command` | none | command to wake the server; use instead of `-mac` |
| `-upstream` | required | llama-swap URL |
| `-listen` | `:8080` | where wol-proxy listens |
| `-timeout` | `60` | seconds a request waits for the server before failing with `408`; also the timeout for a wake command |
| `-api-key` | none | key for llama-swap's `apiKeys`; also read from `LLAMA_SWAP_API_KEY` |
| `-rewrite-host` | off | use the upstream URL's host in forwarded requests; also settable with `LLAMA_SWAP_REWRITE_HOST` |
| `-require-confirm` | off | ask before waking (below) |
| `-log` | `info` | `debug`, `info`, `warn` or `error` |

Specify exactly one of `-mac` or `-wake-command`. The command runs through
`sh -c` with wol-proxy's permissions and environment; it can run repeatedly
while the server is down. Its command line may be visible in process listings,
so avoid putting secrets there. Neither the command nor its output is logged.

## How it knows the server is up

wol-proxy keeps a server-sent-events connection open to llama-swap's
`/api/events`. Connected means ready; any failure or disconnect means not ready.
It also checks `/wol-health` every 10 seconds, so a machine that suspended without
closing the connection is noticed. `GET /status` on wol-proxy shows the current
state.

## Browsers and confirmation

Requests for `/` and `/ui/` get a loading page with a progress bar instead of
being held. With `-require-confirm`, nothing wakes the server automatically:
browsers see a "Start server" button, and API calls fail at once with
`503 Service Unavailable`. Use it if background clients (health monitors, editor
plugins) would otherwise keep waking the machine.

## What goes wrong

- **Upstream reverse proxy returns `404`.** If it routes by hostname and expects the upstream URL's host, use `-rewrite-host` or `LLAMA_SWAP_REWRITE_HOST=true`. The flag overrides the environment variable.
- **Server never wakes.** Wake-on-LAN must be enabled in the BIOS and on the
  network card. The packet is a UDP broadcast, so wol-proxy must be on the same
  network segment; it will not cross a router.
- **Wake command returns `502`.** The command could not start, exited nonzero,
  or exceeded `-timeout`. Check that `sh` is on `PATH` and the script is
  executable; inspect the command separately because its output is discarded.
- **Always "not ready", requests time out (`408`).** If llama-swap sets
  `apiKeys`, pass `-api-key`. Without it wol-proxy cannot read `/api/events`.
- **Request fails after `-timeout`.** The machine took longer than the timeout to
  resume and for llama-swap to start. Raise `-timeout`, and make sure llama-swap
  starts at boot.
- **Clients still see errors on the first request.** Clients with their own short
  timeouts give up before the server is awake. Raise the client timeout or use
  `-require-confirm` and wake the server from the browser first.
