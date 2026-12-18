#!/bin/sh
# Encode the test clips into dev/cove/clips (once), with the ffmpeg inside the
# pinned Cove image. reset.sh copies them into the library per fixture.
set -eu
cd "$(dirname "$0")"
mkdir -p clips
IMAGE=$(sed -n 's/^ *image: *//p' docker-compose.yml)
ff() {
	out=$1
	shift
	[ -f "clips/$out" ] && return 0
	docker run --rm --user "$(id -u):$(id -g)" --entrypoint ffmpeg -v "$PWD/clips:/out" "$IMAGE" -loglevel error -y "$@" "/out/$out"
}
V="-c:v libx264 -pix_fmt yuv420p"
# shellcheck disable=SC2086
{
	ff alpha.mp4 -f lavfi -i testsrc=duration=20:size=640x360:rate=25 $V
	ff alpha-low.mp4 -i /out/alpha.mp4 -vf scale=320:180 -c:v libx264 -crf 30
	ff alpha-cut.mp4 -i /out/alpha.mp4 -t 19.6 -c:v libx264 -crf 23
	ff bravo.mp4 -f lavfi -i testsrc2=duration=12:size=640x360:rate=25 $V
	ff charlie.mp4 -f lavfi -i smptebars=duration=10:size=640x360:rate=25 $V
	ff charlie-low.mp4 -i /out/charlie.mp4 -vf scale=320:180 -c:v libx264 -crf 30
	ff delta.mp4 -f lavfi -i mandelbrot=size=640x360:rate=25 -t 10 $V
	ff echo.mp4 -f lavfi -i rgbtestsrc=duration=8:size=640x360:rate=25 $V
	ff foxtrot.mp4 -f lavfi -i cellauto=size=640x360:rate=25 -t 9 $V
	ff golf-720p.mp4 -f lavfi -i life=size=640x360:rate=25 -t 11 $V
	ff golf-1080p.mp4 -f lavfi -i sierpinski=size=640x360:rate=25 -t 11 $V
}
ls -l clips
