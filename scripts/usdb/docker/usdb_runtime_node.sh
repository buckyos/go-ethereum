#!/usr/bin/env bash
set -euo pipefail

data_dir="${USDB_CHAIN_DATA_DIR:-/data/usdb-chain}"
genesis_file="${USDB_GENESIS_FILE:-/network/usdb-genesis.json}"
manifest_file="${USDB_GENESIS_MANIFEST_FILE:-/network/usdb-genesis.manifest.json}"
chain_id="${USDB_CHAIN_ID:?USDB_CHAIN_ID is required}"
network_id="${USDB_NETWORK_ID:?USDB_NETWORK_ID is required}"
indexer_url="${USDB_INDEXER_RPC_URL:?USDB_INDEXER_RPC_URL is required}"
role="${USDB_NODE_ROLE:-full}"
marker_path="${data_dir}/bootstrap/usdb-init.done.json"
genesis_validator="${USDB_GENESIS_VALIDATOR:-/opt/usdb/scripts/validate_usdb_genesis.py}"
geth_bin="${USDB_GETH_BIN:-geth}"
nodekey="${data_dir}/geth/nodekey"

if [[ ! -f "${nodekey}" || -L "${nodekey}" || -L "${data_dir}/geth" ]]; then
  echo "P2P_IDENTITY_REQUIRED: inspect usdb-node identity status; startup never creates or replaces nodekey" >&2
  exit 1
fi

"${genesis_validator}" \
  --genesis "${genesis_file}" \
  --manifest "${manifest_file}" \
  --chain-id "${chain_id}" \
  --network-id "${network_id}" >/dev/null

genesis_sha256="$(sha256sum "${genesis_file}" | awk '{print $1}')"
if [[ ! -f "${data_dir}/geth/chaindata/CURRENT" || ! -f "${marker_path}" ]]; then
  echo "USDB chain data is not initialized" >&2
  exit 1
fi
if ! grep -Fq "\"genesis_sha256\": \"${genesis_sha256}\"" "${marker_path}"; then
  echo "USDB chain init marker does not match the mounted genesis" >&2
  exit 1
fi
if ! grep -Fq "\"chain_id\": ${chain_id}," "${marker_path}" || ! grep -Fq "\"network_id\": ${network_id}," "${marker_path}"; then
  echo "USDB chain init marker does not match the configured chain/network identity" >&2
  exit 1
fi

case "${role}" in
  bootnode|full|miner)
    ;;
  *)
    echo "Unsupported USDB_NODE_ROLE=${role}; expected bootnode, full, or miner" >&2
    exit 1
    ;;
esac

# Query policy is independent of mining and network identity. Preserve legacy
# --gcmode only when it agrees with the explicit setting (or none was set).
state_mode="${USDB_CHAIN_GCMODE:-}"
tracing="${USDB_CHAIN_TRACING:-0}"
case "${state_mode}" in
  ""|full|archive) ;;
  *) echo "USDB_CHAIN_GCMODE must be full or archive" >&2; exit 1 ;;
esac
case "${tracing}" in
  0|1) ;;
  *) echo "USDB_CHAIN_TRACING must be 0 or 1" >&2; exit 1 ;;
esac
extra_args=()
remaining_args=()
legacy_mode=""
read -r -a extra_args <<<"${USDB_CHAIN_EXTRA_ARGS:-}"
for ((i=0; i<${#extra_args[@]}; i++)); do
  argument="${extra_args[i]}"
  case "${argument}" in
    --gcmode|--gcmode=*)
      if [[ -n "${legacy_mode}" ]]; then
        echo "USDB_CHAIN_EXTRA_ARGS contains duplicate --gcmode" >&2; exit 1
      fi
      if [[ "${argument}" == "--gcmode" ]]; then
        i=$((i + 1))
        legacy_mode="${extra_args[i]:-}"
      else
        legacy_mode="${argument#*=}"
      fi
      case "${legacy_mode}" in
        full|archive) ;;
        *) echo "--gcmode must be full or archive" >&2; exit 1 ;;
      esac
      ;;
    *) remaining_args+=("${argument}") ;;
  esac
done
if [[ -n "${state_mode}" && -n "${legacy_mode}" && "${state_mode}" != "${legacy_mode}" ]]; then
  echo "USDB_CHAIN_GCMODE conflicts with legacy --gcmode; remove the legacy argument" >&2
  exit 1
fi
state_mode="${state_mode:-${legacy_mode:-full}}"
http_apis="${USDB_HTTP_APIS:-eth,net,web3,admin,miner,txpool}"
ws_apis="${USDB_WS_APIS:-eth,net,web3}"
# Geth drops empty module names; an empty allowlist registers every namespace.
for api_list in "${http_apis}" "${ws_apis}"; do
  if [[ -z "${api_list//[[:space:],]/}" ]]; then
    echo "HTTP and WS API lists must contain an explicit namespace" >&2; exit 1
  fi
done
# The node kit publishes HTTP only to host loopback. Never add debug to WS,
# and require the explicit opt-in even for custom HTTP namespace lists.
if [[ ",${ws_apis//[[:space:]]/}," == *,debug,* ]]; then
  echo "Private tracing is HTTP-only; USDB_WS_APIS cannot contain debug" >&2; exit 1
fi
if [[ ",${http_apis//[[:space:]]/}," == *,debug,* ]]; then
  if [[ "${tracing}" != "1" ]]; then
    echo "HTTP debug requires USDB_CHAIN_TRACING=1" >&2; exit 1
  fi
elif [[ "${tracing}" == "1" ]]; then
  http_apis+=",debug"
fi

# This local mining preference is independent of chain/network identity.
anchor_gap="${USDB_MINER_ANCHOR_GAP-2}"
if [[ ! "${anchor_gap}" =~ ^(0|[1-9][0-9]{0,9})$ ]] || (( anchor_gap > 4294967295 )); then
  echo "USDB_MINER_ANCHOR_GAP must be an integer from 0 to 4294967295" >&2
  exit 1
fi

args=(
  --miner.usdb-anchor-gap "${anchor_gap}"
  --datadir "${data_dir}"
  --nodekey "${nodekey}"
  --networkid "${network_id}"
  --syncmode full
  --gcmode "${state_mode}"
  --port "${USDB_P2P_PORT:-31303}"
  --discovery.port "${USDB_DISCOVERY_PORT:-${USDB_P2P_PORT:-31303}}"
  --maxpeers "${USDB_MAX_PEERS:-50}"
  --bootnodes "${USDB_BOOTNODES:-}"
  --discovery.dns ""
  --log.json
  --http
  --http.addr "${USDB_HTTP_ADDR:-0.0.0.0}"
  --http.port "${USDB_HTTP_PORT:-8545}"
  --http.api "${http_apis}"
  --http.vhosts "${USDB_HTTP_VHOSTS:-localhost,127.0.0.1,usdb-chain}"
  --ws
  --ws.addr "${USDB_WS_ADDR:-0.0.0.0}"
  --ws.port "${USDB_WS_PORT:-8546}"
  --ws.api "${ws_apis}"
  --ws.origins "${USDB_WS_ORIGINS:-http://localhost}"
  --authrpc.addr "${USDB_AUTHRPC_ADDR:-127.0.0.1}"
  --authrpc.port "${USDB_AUTHRPC_PORT:-8551}"
  --ethash.usdb-indexer.rpcurl "${indexer_url}"
  --ethash.usdb-indexer.timeout "${USDB_INDEXER_QUERY_TIMEOUT:-5s}"
)

case "${USDB_MINER_DURABLE_HEAD-0}" in
  0) ;;
  1)
    if [[ "${role}" != miner || "${state_mode}" != archive ]]; then
      echo "USDB_MINER_DURABLE_HEAD requires an archive miner" >&2
      exit 1
    fi
    args+=(--miner.usdb-durable-head)
    ;;
  *) echo "USDB_MINER_DURABLE_HEAD must be 0 or 1" >&2; exit 1 ;;
esac

if [[ -n "${USDB_NAT:-}" ]]; then
  args+=(--nat "${USDB_NAT}")
fi

if [[ "${role}" == "miner" ]]; then
  miner_address="${USDB_MINER_ADDRESS:?USDB_MINER_ADDRESS is required for miner role}"
  if [[ ! "${USDB_MINER_THREADS:-1}" =~ ^[1-9][0-9]*$ ]]; then
    echo "USDB_MINER_THREADS must be positive; the testnet default is 1 CPU worker" >&2
    exit 1
  fi
  args+=(
    --mine
    --miner.threads "${USDB_MINER_THREADS:-1}"
    --miner.etherbase "${miner_address}"
    --miner.usdb-indexer.rpcurl "${indexer_url}"
    --miner.usdb-indexer.timeout "${USDB_INDEXER_QUERY_TIMEOUT:-5s}"
  )
fi

if [[ ${#remaining_args[@]} -gt 0 ]]; then
  for argument in "${remaining_args[@]}"; do
    case "${argument}" in
      --mine|--mine=*|--miner.*|--datadir*|--config*|--networkid*|--usdb*|--mainnet*|--testnet*|--goerli*|--sepolia*|--ropsten*|--rinkeby*|--kiln*|--dev*|--bootnodes*|--discovery*|--nodiscover*|--nodekey*|--nat*|--port*|--maxpeers*|--ethash.usdb-indexer*|--http*|--ws*|--syncmode*|--fakepow*|--override*)
        echo "USDB_CHAIN_EXTRA_ARGS cannot override managed identity, discovery, mining or RPC: ${argument%%=*}" >&2
        exit 1
        ;;
    esac
  done
  args+=("${remaining_args[@]}")
fi

echo "Starting USDB node role=${role}, chain_id=${chain_id}, network_id=${network_id}, state_mode=${state_mode}, private_http_tracing=${tracing}"
if [[ "${USDB_DEEP_REORG_GUARD_ENABLED:-0}" != "1" ]]; then
  exec "${geth_bin}" "${args[@]}"
fi

guard_script="${USDB_DEEP_REORG_GUARD_SCRIPT:-/opt/usdb/scripts/usdb_deep_reorg_guard.py}"
guard_state_dir="${USDB_DEEP_REORG_GUARD_STATE_DIR:-${data_dir}/recovery/deep-btc-reorg}"
guard_poll_interval="${USDB_DEEP_REORG_GUARD_POLL_INTERVAL_SECS:-5}"
guard_request_timeout="${USDB_DEEP_REORG_GUARD_REQUEST_TIMEOUT_SECS:-5}"
guard_max_errors="${USDB_DEEP_REORG_GUARD_MAX_CONSECUTIVE_ERRORS:-3}"
guard_args=(
  --state-dir "${guard_state_dir}"
  --indexer-rpc-url "${indexer_url}"
  --chain-rpc-url "http://127.0.0.1:${USDB_HTTP_PORT:-8545}"
  --poll-interval-secs "${guard_poll_interval}"
  --request-timeout-secs "${guard_request_timeout}"
  --max-consecutive-errors "${guard_max_errors}"
)

geth_pid=""
guard_pid=""
sleep_pid=""
# shellcheck disable=SC2317  # Invoked indirectly by the signal trap below.
stop_children() {
  local child_pid
  # A signal can arrive after fork but before the next *_pid=$! assignment.
  # Bash already tracks that child as a job, so include it in shutdown too.
  for child_pid in $(jobs -p); do
    kill -TERM "${child_pid}" 2>/dev/null || true
  done
}
# Repeated stop signals must not interrupt reaping or signal geth twice.
trap 'trap "" TERM INT; stop_children; wait || true; exit 0' TERM INT

# Track every child so Docker SIGTERM also interrupts checks and retry delays.
guard_sleep() {
  sleep "$1" &
  sleep_pid=$!
  wait "${sleep_pid}" || true
  sleep_pid=""
}

hold_halted() {
  echo "USDB node remains halted; preserve ${guard_state_dir} and replace this network generation before clearing chain data" >&2
  while true; do
    guard_sleep 3600
  done
}

# Guard exit codes are shared with usdb_deep_reorg_guard.py. Only a persisted
# incident (42) latches the node. Monitoring failures (43) keep geth stopped
# until a fresh check succeeds against the same baseline, without a controller.
handle_guard_failure() {
  local guard_status="$1"
  case "${guard_status}" in
    42)
      hold_halted
      ;;
    43)
      echo "USDB chain waiting for upstream guard recovery; geth is stopped, retry_delay_secs=${guard_poll_interval}" >&2
      guard_sleep "${guard_poll_interval}"
      ;;
    *)
      echo "USDB deep-reorg guard exited unexpectedly: status=${guard_status}; stopping container" >&2
      # A monitor that exits successfully is also no longer protecting geth.
      if [[ "${guard_status}" == "0" ]]; then
        guard_status=1
      fi
      exit "${guard_status}"
      ;;
  esac
}

while true; do
  python3 "${guard_script}" check "${guard_args[@]}" &
  guard_pid=$!
  guard_status=0
  wait "${guard_pid}" || guard_status=$?
  guard_pid=""
  if [[ "${guard_status}" != "0" ]]; then
    handle_guard_failure "${guard_status}"
    continue
  fi

  echo "USDB upstream guard check passed; starting chain role=${role}"
  "${geth_bin}" "${args[@]}" &
  geth_pid=$!
  python3 "${guard_script}" watch "${guard_args[@]}" &
  guard_pid=$!

  while kill -0 "${geth_pid}" 2>/dev/null && kill -0 "${guard_pid}" 2>/dev/null; do
    guard_sleep 1
  done

  if ! kill -0 "${guard_pid}" 2>/dev/null; then
    guard_status=0
    wait "${guard_pid}" || guard_status=$?
    guard_pid=""
    echo "USDB deep-reorg guard stopped the chain process: status=${guard_status}" >&2
    kill -TERM "${geth_pid}" 2>/dev/null || true
    # Reap the old writer before retrying; never overlap two geth processes.
    wait "${geth_pid}" 2>/dev/null || true
    geth_pid=""
    handle_guard_failure "${guard_status}"
    continue
  fi

  geth_status=0
  wait "${geth_pid}" || geth_status=$?
  geth_pid=""
  kill -TERM "${guard_pid}" 2>/dev/null || true
  wait "${guard_pid}" 2>/dev/null || true
  guard_pid=""
  exit "${geth_status}"
done
