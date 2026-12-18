#!/bin/sh
# Stop the fake stash-box and scrape-site helpers reset.sh commands started.
cd "$(dirname "$0")"
for f in _run/fakebox.pid _run/site.pid; do
	[ -f "$f" ] || continue
	kill "$(cat "$f")" 2>/dev/null || true
	rm -f "$f"
done
