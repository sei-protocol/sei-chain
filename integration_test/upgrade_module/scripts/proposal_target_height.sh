#!/bin/bash

# Number of seconds passed as an argument
NUMBER_OF_SECONDS=$1

# Measure the actual block interval by sampling two heights a few seconds
# apart, instead of assuming a fixed value (the chain may run at ~300ms
# under CometBFT or ~400ms under Autobahn, and either can drift).
#
# This matters because the script returns
# `current_height + (seconds * 1000 / block_ms)`, used as the
# upgrade-height in a software-upgrade proposal. If block_ms is
# over-estimated, the target_height ends up too close to now: the
# voting period elapses, the proposal tallies, and ScheduleUpgrade
# rejects with "upgrade cannot be scheduled in the past".
SAMPLE_WINDOW_SECONDS=3

# Each sample pairs a height with that block's own timestamp from the same
# status response, so a slow `seid status` cannot stretch the measured
# interval the way a wall-clock read taken after the call does.
sample() {
    seid status | jq -r '.SyncInfo | "\(.latest_block_height) \(.latest_block_time)"'
}

# block_time_ms prints a block timestamp in Unix milliseconds, or nothing when
# it is missing, unparsable or the zero time.
block_time_ms() {
    local ms
    [ -n "$1" ] || return
    ms=$(date -d "$1" +%s%3N 2>/dev/null) || return
    if [[ "$ms" =~ ^[0-9]+$ ]] && [ "$ms" -gt 0 ]; then
        echo "$ms"
    fi
}

read -r H1 BLOCK_TIME1 <<<"$(sample)"
sleep "$SAMPLE_WINDOW_SECONDS"
read -r H2 BLOCK_TIME2 <<<"$(sample)"

if ! [[ "$H2" =~ ^[0-9]+$ ]]; then
    echo "cannot read the latest block height" >&2
    exit 1
fi

T1=$(block_time_ms "$BLOCK_TIME1")
T2=$(block_time_ms "$BLOCK_TIME2")

if [[ "$H1" =~ ^[0-9]+$ && -n "$T1" && -n "$T2" ]] && [ "$H2" -gt "$H1" ] && [ "$T2" -gt "$T1" ]; then
    BLOCK_MS=$(((T2 - T1) / (H2 - H1)))
else
    # Fallback if either sample is unusable or the chain made no progress
    BLOCK_MS=400
fi

NUMBER_OF_BLOCKS=$((NUMBER_OF_SECONDS * 1000 / BLOCK_MS))

HEIGHT=$((H2 + NUMBER_OF_BLOCKS))

echo $HEIGHT
