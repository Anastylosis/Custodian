#!/bin/sh
# Run Custodian's Cove integration tests against the rig, each from a fresh
# reset. With no arguments, all of them; or name some:
#
#   dev/cove/run-tests.sh [seeded] [reclaim] [commands] [refresh] [disk] [fuzz]
#
# COVE_PORT (default 5081) is the host port; FUZZ_SEEDS and FUZZ_STEPS
# (default 10 and 15) size the fuzz cross-check.
set -eu

cd "$(dirname "$0")"
HERE=$PWD
[ $# -gt 0 ] || set -- seeded reclaim commands refresh disk fuzz
trap './stop-helpers.sh' EXIT

gotest() { # gotest TIMEOUT NAME
	(cd "$HERE/../.." && go test -count=1 -v -timeout "$1" -run "^$2\$" ./internal/cli/)
}
reset() {
	./reset.sh "$1"
	set -a
	. ./credentials.env
	set +a
}

for t in "$@"; do
	echo "=== $t"
	case "$t" in
	seeded)
		reset seeded
		CUSTODIAN_INT_COVE_URL=$COVE_URL CUSTODIAN_INT_COVE_USER=$COVE_USER CUSTODIAN_INT_COVE_PASSWORD=$COVE_PASSWORD \
			CUSTODIAN_INT_COVE_SEEDED=1 gotest 10m TestIntegrationCoveSyncAndScan
		;;
	reclaim)
		reset reclaim
		CUSTODIAN_INT_COVE_RW_URL=$COVE_URL CUSTODIAN_INT_COVE_RW_USER=$COVE_USER CUSTODIAN_INT_COVE_RW_PASSWORD=$COVE_PASSWORD \
			gotest 10m TestIntegrationCoveApplyPruneUndo
		;;
	commands)
		reset commands
		. ./_run/commands.env
		CUSTODIAN_INT_COVE_CMD_URL=$COVE_URL CUSTODIAN_INT_COVE_CMD_USER=$COVE_USER CUSTODIAN_INT_COVE_CMD_PASSWORD=$COVE_PASSWORD \
			CUSTODIAN_INT_COVE_CMD_MEDIA=$HERE/media CUSTODIAN_INT_COVE_CMD_BOX=$BOX CUSTODIAN_INT_COVE_CMD_BOXDB=$BOXDB \
			CUSTODIAN_INT_COVE_CMD_SITE=$SITE gotest 10m TestIntegrationCoveCommands
		./stop-helpers.sh
		;;
	refresh)
		reset commands
		. ./_run/commands.env
		CUSTODIAN_INT_REFRESH_URL=$COVE_URL CUSTODIAN_INT_REFRESH_USER=$COVE_USER CUSTODIAN_INT_REFRESH_PASSWORD=$COVE_PASSWORD \
			CUSTODIAN_INT_REFRESH_BOX=$BOX CUSTODIAN_INT_REFRESH_BOXDB=$BOXDB gotest 10m TestIntegrationRefresh
		./stop-helpers.sh
		;;
	disk)
		reset empty
		CUSTODIAN_INT_COVE_DISK_URL=$COVE_URL CUSTODIAN_INT_COVE_DISK_USER=$COVE_USER CUSTODIAN_INT_COVE_DISK_PASSWORD=$COVE_PASSWORD \
			CUSTODIAN_INT_COVE_DISK_MEDIA=$HERE/media CUSTODIAN_INT_COVE_DISK_CLIPS=$HERE/clips gotest 10m TestIntegrationCoveFileOnDisk
		;;
	fuzz)
		reset empty
		CUSTODIAN_INT_COVE_FUZZ_URL=$COVE_URL CUSTODIAN_INT_COVE_FUZZ_TOKEN=$COVE_API_TOKEN \
			CUSTODIAN_INT_COVE_FUZZ_MEDIA=$HERE/media CUSTODIAN_INT_COVE_FUZZ_CLIPS=$HERE/clips \
			CUSTODIAN_INT_COVE_FUZZ_SEEDS=${FUZZ_SEEDS:-10} CUSTODIAN_INT_COVE_FUZZ_STEPS=${FUZZ_STEPS:-15} \
			gotest 40m TestIntegrationCoveFuzz
		;;
	*) echo "unknown test $t" >&2; exit 2 ;;
	esac
done
