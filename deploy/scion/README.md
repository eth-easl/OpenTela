# SCION Transport Testbed (Euler ↔ local)

This guide sets up the opt-in native SCION transport
(`/scion/<isd-as>/ip4/<ip>/udp/<port>/scion-quic`, QUIC over SCION) between a
local dev machine and an Euler (ETH Zurich) node.

The transport is pure userspace: no TUN device, no root, `CGO_ENABLED=0`.
The only host-side dependency is **sciond** (the SCION daemon) plus SCION
underlay connectivity to a border router.

## How it works

```
libp2p (TLS identity, yamux-over-quic-streams)
  └── QUIC v1 (quic-go, 1200-byte packets, PMTUD disabled)
        └── snet.SCIONConn (scionproto/scion v0.15)
              └── plain UDP socket  ──▶  SCION border router  ──▶  peer AS
```

- sciond at `127.0.0.1:30255` provides the local ISD-AS, topology and path
  resolution; paths are cached for `scion.path_cache_ttl` (default 30s) and
  dropped on SCMP revocations.
- Peer identity/authentication reuse the standard libp2p TLS certificate
  chain — identical guarantees to the built-in QUIC transport. No
  WireGuard layer.
- Addresses are announced via libp2p identify like any other transport; the
  node table and routing layer are unaware of SCION.

## Prerequisites (both endpoints)

1. **SCION connectivity.** Join [SCIONLab](https://www.scionlab.org)
   (quickest, works from any network, gives you an ISD-AS such as
   `20-ffaa:1:abcd`) or attach via your institution's SCION AS
   (SWITCH/ETH have production deployments; Euler nodes need to ask).
2. **sciond.** Install from the
   [SCION releases](https://github.com/scionproto/scion/releases/latest)
   (Debian packages `scion-daemon`, or the `daemon` binary) and enable:

   ```bash
   sudo systemctl enable --now sciond
   scion show-topology   # sanity check: prints local IA and interfaces
   ```

   On SLURM/Apptainer workers without systemd, run `sciond` in the
   container entrypoint (it is an unprivileged userspace daemon writing to
   `$XDG_CONFIG_HOME/sciond`).

## Node configuration

`~/.config/opentela/cfg.yaml` on each node:

```yaml
scion:
  enabled: true
  # daemon: 127.0.0.1:30255     # default
  # ia: 20-ffaa:1:abcd          # optional; discovered from sciond when empty
  # bind_ip: 192.0.2.10         # optional; auto-detected when empty
  # port: 31001                 # optional; keep inside 31000-32767 unless
                                # your AS widens the dispatched port range
```

Env-var equivalents follow the normal `OF_` prefix (`OF_SCION_ENABLED=true`,
`OF_SCION_DAEMON`, `OF_SCION_IA`, `OF_SCION_PORT`, ...).

Start the node as usual (`otela start`). Success looks like:

```
SCION transport initialized (local IA: 20-ffaa:1:abcd, port range: 31000-32767)
SCION transport enabled, listening on /scion/20-ffaa:1:abcd/ip4/192.0.2.10/udp/31001/scion-quic
```

Bootstrap one side from the other by adding the listener's SCION multiaddr
to the bootstrap list — it is a regular libp2p multiaddr:

```yaml
bootstrap:
  - /scion/20-ffaa:1:abcd/ip4/192.0.2.10/udp/31001/scion-quic/p2p/<peer-id>
```

## Port-range and MTU notes

- **Ports.** SCION border routers deliver packets whose destination port
  lies in the AS's directly-dispatched range (default 31000–32767) straight
  to the application socket. Ports outside the range only receive traffic
  when a shim dispatcher listens on UDP 30041 — avoid that by keeping
  `scion.port` (or 0 = auto-pick) inside the range.
- **MTU.** QUIC packets are capped at the 1200-byte minimum and path MTU
  discovery is disabled, so every deployed SCION underlay MTU works.

## Quick smoke test

With sciond on both sides:

```bash
# on A: show announced address
otela start --component server 2>&1 | grep "SCION transport enabled"

# on B: verify paths to A's AS exist
scion showpaths 20-ffaa:1:abcd

# then bootstrap B from A's /scion/.../p2p/<id> multiaddr as above; check
otela peer list   # (or the node table API) shows the peer connected
```

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `connecting to daemon 127.0.0.1:30255: ...` at startup | sciond not running (`systemctl status sciond`) |
| `configured ISD-AS ... does not match daemon ISD-AS` | stale `scion.ia` override; leave empty to autodetect |
| Dials fail with `no path available to <ia>` | `scion showpaths <ia>` — if empty, your AS has no path (attachment/peering issue) |
| Listener never receives | port outside dispatched range without shim dispatcher; set `scion.port` inside 31000–32767 |
| High latency over SCIONLab | SCIONLab overlays SCION over the public internet; compare against plain QUIC before drawing conclusions |
