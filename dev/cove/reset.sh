#!/bin/sh
# Rebuild the rig from nothing: wipe Cove's data and the library, stage the
# fixture, create the owner, add /media as the library, turn auth on, mint an
# API token, scan, and write credentials.env. Everything in _cove-data and
# media is lost.
#
#   dev/cove/reset.sh seeded    11 videos for the read-only test
#   dev/cove/reset.sh reclaim   apply/prune/undo fixture
#   dev/cove/reset.sh commands  reclaim, plus a fake stash-box and scrape site
#   dev/cove/reset.sh empty     nothing, for the fuzz cross-check
#
# COVE_PORT (default 5081) is the host port Cove answers on.
set -eu

cd "$(dirname "$0")"
FIXTURE=${1:?usage: reset.sh seeded|reclaim|commands|empty}
case "$FIXTURE" in seeded | reclaim | commands | empty) ;; *) echo "unknown fixture $FIXTURE" >&2; exit 2 ;; esac

export COVE_PORT=${COVE_PORT:-5081}
URL=http://127.0.0.1:$COVE_PORT
CREDS=credentials.env
IMAGE=$(sed -n 's/^ *image: *//p' docker-compose.yml)
BOX_PORT=${BOX_PORT:-18766}
SITE_PORT=${SITE_PORT:-18765}

json() { python3 -I -c "import json,sys; print(json.load(sys.stdin)$1)"; }

./stop-helpers.sh
docker compose down
./make-media.sh >/dev/null
# The container runs as root and owns what it writes, so only a container can empty these.
mkdir -p _cove-data media _run
docker run --rm --entrypoint sh -v "$PWD/_cove-data:/d" -v "$PWD/media:/m" "$IMAGE" \
	-c 'rm -rf /d/* /d/.[!.]* /m/* /m/.[!.]*'

stage() { # stage DIR CLIP [NAME]: copy a clip into the library
	mkdir -p "media/$1"
	cp "clips/$2" "media/$1/${3:-$2}"
}
srt() { printf '1\n00:00:01,000 --> 00:00:02,000\n%s\n' "$2" >"media/b/$1"; }
settle() { # settle [DIR...]: Cove defers files modified in the last minute
	[ $# -gt 0 ] || set -- .
	for d in "$@"; do find "media/$d" -type f -exec touch -d '2 minutes ago' {} +; done
	chmod -R a+rwX media
}

case "$FIXTURE" in
seeded)
	for c in alpha bravo charlie delta echo foxtrot; do stage a $c.mp4; done
	stage b alpha.mp4
	stage c alpha-low.mp4 alpha-small.mp4
	settle
	;;
reclaim | commands)
	for c in alpha charlie bravo; do stage a $c.mp4; done
	stage b alpha-low.mp4
	stage b charlie-low.mp4
	srt alpha-low.en.srt "alpha low"
	srt charlie-low.en.srt "charlie low"
	mkdir -p media/q
	printf 'keep\n' >media/q/.keep
	settle
	;;
empty) mkdir -p media/q media/lib/a media/lib/b; chmod -R a+rwX media ;;
esac

docker compose up -d

i=0
until curl -sf -o /dev/null "$URL/health"; do
	i=$((i + 1))
	[ "$i" -lt 90 ] || { echo "Cove did not come up" >&2; exit 1; }
	sleep 2
done

PW=$(openssl rand -base64 18 | tr -d '/+=')
curl -sf -X POST "$URL/api/auth/bootstrap-owner" -H 'Content-Type: application/json' \
	-d "{\"username\":\"admin\",\"password\":\"$PW\"}" >/dev/null

curl -sf "$URL/api/system/config" |
	python3 -I -c 'import json,sys; c=json.load(sys.stdin); c["covePaths"]=[{"path":"/media"}]; c["security"]["enabled"]=True; print(json.dumps(c))' |
	curl -sf -X PUT "$URL/api/system/config" -H 'Content-Type: application/json' --data @- >/dev/null

SESSION=$(curl -sf -X POST "$URL/api/auth/login" -H 'Content-Type: application/json' \
	-d "{\"username\":\"admin\",\"password\":\"$PW\"}" | json '["token"]')
auth() { curl -sf -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' "$@"; }

TOKEN=$(auth -X POST "$URL/api/apitokens" -d '{"name":"custodian-ci"}' | json '["plaintextToken"]')

umask 077
printf 'COVE_URL=%s\nCOVE_USER=admin\nCOVE_PASSWORD=%s\nCOVE_API_TOKEN=%s\n' "$URL" "$PW" "$TOKEN" >"$CREDS"
umask 022

if [ "$FIXTURE" != empty ]; then
	JOB=$(auth -X POST "$URL/api/metadata/scan" \
		-d '{"paths":["/media"],"scanGenerateCovers":true,"scanGeneratePhashes":true,"scanGenerateMd5":true}' | json '["jobId"]')
	i=0
	while :; do
		STATUS=$(auth "$URL/api/jobs/$JOB" | json '["status"]')
		case "$STATUS" in
		completed) break ;;
		failed | cancelled) echo "scan $STATUS" >&2; exit 1 ;;
		esac
		i=$((i + 1))
		[ "$i" -lt 150 ] || { echo "scan still $STATUS after 5 minutes" >&2; exit 1; }
		sleep 2
	done
fi

# Files scanned later become a second file of an existing video, or new videos.
case "$FIXTURE" in
seeded)
	stage d bravo.mp4
	stage e alpha-cut.mp4
	stage f golf-720p.mp4 2024-05-06_Ann-Golf.Scene_720p.mp4
	stage g golf-1080p.mp4 2024-05-06_Ann-Golf.Scene_1080p.mp4
	settle d e f g
	python3 -I setup.py "$CREDS" seeded
	;;
reclaim | commands)
	stage m bravo.mp4
	settle m
	python3 -I setup.py "$CREDS" reclaim
	;;
esac

if [ "$FIXTURE" = commands ]; then
	# Cove reaches the helpers through its network's gateway on the host.
	GW=$(docker network inspect custodian-ci-cove_default -f '{{(index .IPAM.Config 0).Gateway}}')
	printf '[]\n' >_run/fakebox.json
	rm -f _run/fakebox.json.submitted
	(timeout 3600 python3 -I fakebox.py "$GW" "$BOX_PORT" "$PWD/_run/fakebox.json" >_run/fakebox.out 2>&1 &
		echo $! >_run/fakebox.pid)
	(timeout 3600 python3 -I -m http.server "$SITE_PORT" --bind "$GW" --directory "$PWD/site" >_run/site.out 2>&1 &
		echo $! >_run/site.pid)
	for p in "$BOX_PORT" "$SITE_PORT"; do
		i=0
		until curl -s -o /dev/null "http://$GW:$p/"; do
			i=$((i + 1))
			[ "$i" -lt 20 ] || { echo "helper on port $p did not start" >&2; exit 1; }
			sleep 0.5
		done
	done
	sed "s#__HOST__#$GW:$SITE_PORT#" testsite.tmpl >_run/testsite.yml
	docker compose exec -T cove mkdir -p /config/scrapers
	docker compose cp _run/testsite.yml cove:/config/scrapers/testsite.yml
	auth -X POST "$URL/api/system/scrapers/reload" >/dev/null
	auth "$URL/api/system/config" | python3 -I -c "
import json,sys; c=json.load(sys.stdin)
c['scraping']['metadataServers']=[{'endpoint':'http://$GW:$BOX_PORT/graphql','apiKey':'k','name':'FakeBox','maxRequestsPerMinute':600}]
c['scraping']['identifyDefaults']['autoApplyMinFingerprintMatches']=1
print(json.dumps(c))" | curl -sf -X PUT -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' "$URL/api/system/config" --data @- >/dev/null
	sleep 1
	printf 'BOX=http://%s:%s/graphql\nBOXDB=%s\nSITE=http://%s:%s/scene1.html\n' "$GW" "$BOX_PORT" "$PWD/_run/fakebox.json" "$GW" "$SITE_PORT" >_run/commands.env
fi

COUNT=$(curl -sf -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$URL/api/videos/find" -d '{}' | json '["totalCount"]')
echo "rig ready ($FIXTURE): $COUNT videos"
