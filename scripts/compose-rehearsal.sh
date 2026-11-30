#!/usr/bin/env bash
set -euo pipefail

# Container-level new-install rehearsal: builds the image, boots the shipped
# docker-compose.production.yml on SQLite exactly as a self-hoster does, and
# checks data lands in the mounted volume as uid 1000 and survives a restart.
#
# Run it by hand before a release. It is deliberately absent from .gitlab-ci.yml:
# the runners use docker-in-docker, where a bind mount named by this script would
# be created inside the daemon container rather than shared with the job, so the
# volume and uid-1000 asserts would inspect an empty directory. See the guard on
# DOCKER_HOST below.

usage() {
  echo "usage: $0" >&2
  exit 2
}
[[ $# -eq 0 ]] || usage

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
port=${FUTO_COMPOSE_REHEARSAL_PORT:-3205}
wait_timeout=${FUTO_COMPOSE_WAIT_TIMEOUT:-180}
image=futo-notes-rehearsal:build
password=compose-rehearsal-password
project="futo-notes-compose-$(date +%s)_$$"
scratch=$(mktemp -d "${TMPDIR:-/tmp}/futo-notes-compose.XXXXXX")
data_dir="$scratch/data"
env_file="$scratch/rehearsal.env"
response_file="$scratch/response"
base_compose="$repo_root/docker-compose.production.yml"
project_started=false
current_container=
RESPONSE=

compose() {
  docker compose -p "$project" -f "$base_compose" --env-file "$env_file" "$@"
}

cleanup() {
  status=$?
  trap - EXIT INT TERM
  if [[ $status -ne 0 && "$project_started" == true ]]; then
    echo "compose rehearsal failed; last server log:" >&2
    compose logs --no-color --tail 150 server >&2 2>/dev/null || true
  fi
  if [[ "$project_started" == true ]]; then
    compose down -v --remove-orphans --timeout 20 >/dev/null 2>&1 || true
  fi
  # The container writes the data dir as uid 1000, which this user may not be.
  if [[ -d "$data_dir" ]]; then
    docker run --rm --user 0:0 --entrypoint rm --volume "$scratch:/scratch" "$image" \
      -rf /scratch/data >/dev/null 2>&1 || true
  fi
  rm -rf -- "$scratch" 2>/dev/null || echo "could not remove scratch dir $scratch" >&2
  exit "$status"
}
trap cleanup EXIT INT TERM

for command in curl docker jq stat; do
  if ! command -v "$command" >/dev/null; then
    echo "required command not found: $command" >&2
    exit 1
  fi
done
if ! docker compose version >/dev/null 2>&1; then
  echo "docker compose v2 is required" >&2
  exit 1
fi
if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
  exec 3>&-
  echo "port $port is already in use; free it or set FUTO_COMPOSE_REHEARSAL_PORT" >&2
  exit 1
fi
# Needs a daemon on this machine. Against a remote daemon (docker-in-docker, a
# Docker context over SSH) the bind mount resolves in the daemon's filesystem, so
# the volume and uid-1000 asserts would read an empty directory here, and the
# published port would not be on 127.0.0.1 either.
if [[ -n "${DOCKER_HOST:-}" && "${DOCKER_HOST}" != unix://* ]]; then
  echo "this rehearsal asserts on host paths and 127.0.0.1, so it needs a local daemon; DOCKER_HOST is $DOCKER_HOST" >&2
  exit 1
fi

pass() {
  echo "PASS  $1"
}

assert_eq() {
  local label=$1
  local got=$2
  local want=$3
  if [[ "$got" != "$want" ]]; then
    echo "FAIL  $label: got '$got', want '$want'" >&2
    exit 1
  fi
  pass "$label"
}

json_request() {
  local method=$1
  local path=$2
  local want=$3
  local token=${4:-}
  local body=${5:-}
  local mutation_id=${6:-}
  local args=(--silent --show-error --output "$response_file" --write-out '%{http_code}' --request "$method")
  args+=(--header 'Content-Type: application/json')
  if [[ -n "$token" ]]; then
    args+=(--header "Authorization: Bearer $token")
  fi
  if [[ -n "$mutation_id" ]]; then
    args+=(--header "Mutation-Id: $mutation_id")
  fi
  if [[ -n "$body" ]]; then
    args+=(--data "$body")
  fi
  local status
  status=$(curl "${args[@]}" "http://127.0.0.1:$port$path")
  RESPONSE=$(<"$response_file")
  if [[ "$status" != "$want" ]]; then
    echo "FAIL  $method $path: got HTTP $status, want $want; body: $RESPONSE" >&2
    exit 1
  fi
}

upload_blob() {
  local token=$1
  local payload=$2
  local status
  status=$(curl --silent --show-error --output "$response_file" --write-out '%{http_code}' \
    --request POST --header "Authorization: Bearer $token" \
    --header 'Content-Type: application/octet-stream' --data-binary "$payload" \
    "http://127.0.0.1:$port/api/blobs")
  RESPONSE=$(<"$response_file")
  if [[ "$status" != 201 ]]; then
    echo "FAIL  blob upload: got HTTP $status, want 201; body: $RESPONSE" >&2
    exit 1
  fi
}

assert_blob() {
  local label=$1
  local token=$2
  local key=$3
  local want=$4
  local status
  status=$(curl --silent --show-error --output "$response_file" --write-out '%{http_code}' \
    --header "Authorization: Bearer $token" "http://127.0.0.1:$port/api/blobs/$key")
  if [[ "$status" != 200 ]]; then
    echo "FAIL  $label: got HTTP $status, want 200" >&2
    exit 1
  fi
  assert_eq "$label" "$(<"$response_file")" "$want"
}

assert_health() {
  local label=$1
  local status
  status=$(curl --silent --output /dev/null --write-out '%{http_code}' --max-time 5 \
    "http://127.0.0.1:$port/health")
  assert_eq "$label mapped host port $port serves /health" "$status" 200
  assert_eq "$label container healthcheck" \
    "$(docker inspect --format '{{.State.Health.Status}}' "$current_container")" healthy
}

echo "== build image =="
docker build --tag "$image" "$repo_root" >/dev/null
echo "built $image"

mkdir -p "$data_dir"
cat >"$env_file" <<ENV
FUTO_NOTES_PASSWORD=$password
FUTO_NOTES_IMAGE=$image
FUTO_NOTES_PORT=$port
FUTO_NOTES_DATA_DIR=$data_dir
ENV

echo
echo "== boot a shipped SQLite new install in project $project =="
project_started=true
compose up -d --wait --wait-timeout "$wait_timeout" >/dev/null
current_container=$(compose ps -q server)
if [[ -z "$current_container" ]]; then
  echo "FAIL  no server container after compose up" >&2
  exit 1
fi
assert_health "SQLite new install"
assert_eq "new install image selects SQLite" \
  "$(docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$current_container" | grep '^DATABASE_URL=' | cut -d= -f2-)" \
  sqlite:/data/db/notes.db

json_request POST /api/auth/password/login 200 '' "{\"password\":\"$password\"}"
token=$(jq -er '.token' <<<"$RESPONSE")
json_request POST /api/collections 201 "$token"
collection=$(jq -er '.collection.id' <<<"$RESPONSE")
bytes='sqlite new-install bytes'
upload_blob "$token" "$bytes"
key=$(jq -er '.key' <<<"$RESPONSE")
json_request POST "/api/collections/$collection/objects" 201 "$token" \
  "{\"blob_key\":\"$key\",\"size_bytes\":${#bytes}}" compose-sqlite-create
object=$(jq -er '.object.id' <<<"$RESPONSE")

assert_eq "SQLite database landed in the mounted /data volume" \
  "$([[ -s "$data_dir/db/notes.db" ]] && echo yes || echo no)" yes
assert_eq "SQLite blob landed in the mounted /data volume" \
  "$([[ -f "$data_dir/blobs/$key" ]] && echo yes || echo no)" yes
assert_eq "SQLite database file is owned by uid 1000" \
  "$(stat -c '%u' "$data_dir/db/notes.db")" 1000

echo
echo "== restart =="
compose restart --timeout 20 server >/dev/null
compose up -d --wait --wait-timeout "$wait_timeout" >/dev/null
current_container=$(compose ps -q server)
assert_health "SQLite restart"
json_request GET /api/auth 200 "$token"
json_request GET "/api/collections/$collection/objects/$object" 200 "$token"
assert_eq "SQLite metadata survives restart" "$(jq -er '.object.id' <<<"$RESPONSE")" "$object"
assert_blob "SQLite blob survives restart" "$token" "$key" "$bytes"

echo
echo "compose rehearsal passed: SQLite new install"
