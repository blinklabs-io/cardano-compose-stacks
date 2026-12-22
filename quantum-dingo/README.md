# Quantum Dingo testnet

This stack runs a Dingo relay on the Quantum Dingo post-quantum testnet
(network magic 165, <https://quantum-dingo.uplc.dev>). The network's keys,
signatures and VRF proofs use post-quantum schemes that released Dingo images
cannot validate, so the stack builds Dingo from its `pq-prototype` branch.

`config/` holds the network's public config and genesis files and a topology
that lists the network's public relays. Ledger peers and peer sharing are on.

## Run

```sh
docker compose up -d --build
docker compose logs -f dingo
```

The first build takes several minutes. Rebuild with `--build` to pick up new
commits on the branch. The node syncs from genesis.

| Variable | Default | Purpose |
|---|---|---|
| `DINGO_REF` | `pq-prototype` | Branch, tag or commit of Dingo to build |
| `DINGO_IMAGE` | `quantum-dingo:pq-prototype` | Image name to build, or a prebuilt image to run with `--no-build` |
| `DINGO_ADVERTISE_ADDRESS` | empty | `host:port` other nodes reach this relay at; set it when the relay accepts inbound connections |
| `DINGO_NODE_PORT` | `3001` | Host port for node-to-node connections |
| `DINGO_METRICS_PORT` | `12798` | Host port for Prometheus metrics, bound to localhost |

## Check

```sh
curl -s http://127.0.0.1:12798/metrics | grep -E '^cardano_node_metrics_(blockNum|slotNum)_int '
docker inspect --format '{{.State.Health.Status}}' quantum-dingo
```

## Stop

```sh
docker compose down       # keep the chain database
docker compose down -v    # also delete it
```
