#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
fixture="upnp-fixture-$$"
proxy="upnp-traefik-$$"
network="upnp-test-net-$$"
reconnect=${RECONNECT:-0}
created=0
work=$(mktemp -d "$PWD/.integration.XXXXXX")
module=$(awk '/^module / {print $2}' go.mod)
cleanup() {
    docker logs "$proxy" 2>&1 || true
    docker logs "$fixture" 2>&1 || true
    docker rm -f "$proxy" "$fixture" >/dev/null 2>&1 || true
    if [ "$created" = 1 ]; then docker network rm "$network" >/dev/null; fi
    rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$work/plugins-local/src/$module" "$work/routes"
cp .traefik.yml go.mod provider.go gateway.go "$work/plugins-local/src/$module/"
if [ "$reconnect" = 1 ]; then
    docker network create --internal --subnet 10.203.197.0/28 "$network" >/dev/null
    created=1
    sed 's|http://127.0.0.1:9095|http://10.203.197.2:9095|' tests/traefik.yml > "$work/traefik.yml"
    set -- --network "$network" --ip 10.203.197.2
elif [ "${PREVIEW:-0}" = 1 ]; then
    sed '/dryRun: false/d' tests/traefik.yml > "$work/traefik.yml"
    set -- --network none
else
    cp tests/traefik.yml "$work/traefik.yml"
    set -- --network none
fi
docker run -d "$@" --name "$fixture" -v "$work/routes:/routes" -e RECONNECT="$reconnect" \
    -e PREVIEW="${PREVIEW:-0}" -v "$PWD/tests:/tests:ro" python:3.12-slim python -u /tests/gateway.py >/dev/null
if [ "$reconnect" = 1 ]; then
    set -- --network "$network" --ip 10.203.197.3
else
    set -- --network "container:$fixture"
fi
docker run -d "$@" --name "$proxy" -w /lab \
    -v "$work:/lab:ro" "${TRAEFIK_IMAGE:-traefik:v3.5.4}" --configFile=/lab/traefik.yml >/dev/null
if [ "$reconnect" = 1 ]; then
    for attempt in $(seq 1 15); do
        if docker logs "$fixture" 2>&1 | grep -q 'READY'; then break; fi
        sleep 1
    done
    docker logs "$fixture" 2>&1 | grep -q 'READY'
    docker network disconnect "$network" "$proxy"
    sleep 3
    docker network connect --ip 10.203.197.4 "$network" "$proxy"
fi
for attempt in $(seq 1 65); do
    if [ "$(docker inspect -f '{{.State.Running}}' "$proxy")" != true ]; then exit 1; fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$fixture")" != true ]; then
        docker wait "$fixture" | grep -x 0
        exit 0
    fi
    sleep 1
done
exit 1
