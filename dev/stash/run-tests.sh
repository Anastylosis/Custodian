#!/bin/sh
# Run `custodian refresh` against a real Stash and the fake stash-box: start a
# Stash that keeps nothing, set it up, scan the clips of dev/cove, test, and
# take it down again. STASH_PORT (default 9997) is the host port.
set -eu
cd "$(dirname "$0")"
STASH_PORT=${STASH_PORT:-9997}
BOX_PORT=${BOX_PORT:-18767}
export STASH_PORT
URL=http://127.0.0.1:$STASH_PORT
RUN=$(mktemp -d)
BOX_PID=

finish() {
	[ -z "$BOX_PID" ] || kill "$BOX_PID" 2>/dev/null || true
	docker compose down >/dev/null 2>&1
	rm -f "$RUN/box.json" "$RUN/box.json.submitted" "$RUN/box.out"
	rmdir "$RUN"
}
trap finish EXIT

gql() { # QUERY [VARIABLES]
	python3 -I -c 'import json,sys; print(json.dumps({"query": sys.argv[1], "variables": json.loads(sys.argv[2])}))' "$1" "${2:-{\}}" |
		curl -sS -m 60 -H 'Content-Type: application/json' --data-binary @- "$URL/graphql"
}
await() { # WHAT TEXT QUERY
	i=0
	until gql "$3" 2>/dev/null | grep -q "$2"; do
		i=$((i + 1))
		[ "$i" -lt 240 ] || { echo "$1: no $2 after 2 minutes" >&2; docker compose logs --tail 50 >&2; exit 1; }
		sleep 0.5
	done
}

../cove/make-media.sh >/dev/null
docker compose down >/dev/null 2>&1
docker compose up -d
await start '"status"' '{ systemStatus { status } }'
gql 'mutation($i: SetupInput!) { setup(input: $i) }' '{"i": {"configLocation": "/data/config.yml",
	"stashes": [{"path": "/media", "excludeVideo": false, "excludeImage": true}],
	"databaseFile": "/data/stash.sqlite", "generatedLocation": "/data/generated", "cacheLocation": "/data/cache",
	"blobsLocation": "/data/blobs", "storeBlobsInDatabase": false}}' >/dev/null
await setup '"OK"' '{ systemStatus { status } }'

GW=$(docker network inspect custodian-ci-stash_default -f '{{(index .IPAM.Config 0).Gateway}}')
printf '[]\n' >"$RUN/box.json"
timeout 900 python3 -I ../cove/fakebox.py "$GW" "$BOX_PORT" "$RUN/box.json" >"$RUN/box.out" 2>&1 &
BOX_PID=$!
BOX=http://$GW:$BOX_PORT/graphql
gql 'mutation($i: ConfigGeneralInput!) { configureGeneral(input: $i) { stashBoxes { name } } }' \
	"{\"i\": {\"stashBoxes\": [{\"endpoint\": \"$BOX\", \"api_key\": \"k\", \"name\": \"FakeBox\", \"max_requests_per_minute\": 0}]}}" | grep -q FakeBox
gql 'mutation { metadataScan(input: {scanGeneratePhashes: false}) }' >/dev/null
await scan '"count":11' '{ findScenes { count } }'
await scan '"jobQueue":null' '{ jobQueue { id } }'

(cd ../.. && CUSTODIAN_INT_REFRESH_URL=$URL CUSTODIAN_INT_REFRESH_BOX=$BOX CUSTODIAN_INT_REFRESH_BOXDB=$RUN/box.json \
	go test -count=1 -v -timeout 5m -run '^TestIntegrationRefresh$' ./internal/cli/) || { cat "$RUN/box.out" >&2; exit 1; }
